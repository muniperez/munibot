// Package lifecycle implements the job lifecycle service: authorized,
// idempotent intake, approval gates, cancel and retry, and the persisted
// state transitions that phase executors use. Every accepted change commits
// the job update, its versioned events, any audit record, the inbound
// receipt, and the wake-ups in one transaction. Stage execution lives
// elsewhere (docs/specs/orchestration.md Lifecycle and gates).
package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// maxCASAttempts bounds retries after a version conflict.
const maxCASAttempts = 3

// ResolvedBinding is the workspace a trusted binding maps to.
type ResolvedBinding struct {
	WorkspaceID domain.WorkspaceID
	// DefaultProject is the binding's unambiguous project, zero if none.
	DefaultProject domain.ProjectID
}

// BindingResolver maps a trusted adapter binding to a workspace from
// configuration. Adapters never supply a workspace ID.
type BindingResolver interface {
	ResolveBinding(ctx context.Context, b ports.Binding) (ResolvedBinding, error)
}

// Deps are the collaborators of a [Service].
type Deps struct {
	Store      ports.Store
	Queue      ports.Queue
	Bindings   BindingResolver
	Principals ports.PrincipalResolver
	Authorizer ports.Authorizer
	Clock      ports.Clock
	IDs        ports.IDGenerator
	Logger     *slog.Logger
}

// Service owns job intake and lifecycle changes. It implements the job
// actions of [ports.ControlPlane] (everything except Chat).
type Service struct {
	Deps
}

// New returns a Service. Clock, IDs, and Logger default to production values.
func New(d Deps) *Service {
	if d.Clock == nil {
		d.Clock = ports.SystemClock{}
	}
	if d.IDs == nil {
		d.IDs = ports.RandomIDs{}
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	return &Service{Deps: d}
}

// caller is the resolved context of an inbound action.
type caller struct {
	ws      domain.WorkspaceID
	actor   domain.Actor
	event   domain.SourceRef
	binding ResolvedBinding
}

func newID[T domain.AnyID](s *Service) T { return ports.NewID[T](s.IDs) }

func invalid(code, msg string) error { return domain.Permanent(domain.KindInvalid, code, msg, nil) }

// definitive reports whether err is a denial worth receipting: replay must
// return it without re-evaluation. Transient, conflict, not-found, and
// invalid-input failures are never receipted.
func definitive(err error) bool {
	switch domain.KindOf(err) {
	case domain.KindPermissionDenied, domain.KindUnauthenticated, domain.KindFailedPrecondition:
		return true
	}
	return false
}

// begin resolves the binding and principal, then answers replays. When the
// returned receipt is non-nil the caller returns its recorded result. An
// empty action skips replay handling, for reads.
func (s *Service) begin(ctx context.Context, in ports.Inbound, action string) (caller, *domain.Receipt, error) {
	if action != "" {
		if err := in.Event.Validate(); err != nil {
			return caller{}, nil, err
		}
	}
	rb, err := s.Bindings.ResolveBinding(ctx, in.Binding)
	if err != nil {
		return caller{}, nil, fmt.Errorf("resolve binding: %w", err)
	}
	if action != "" {
		rec, err := s.Store.Receipts().ReceiptBySource(ctx, rb.WorkspaceID, in.Event.Source, in.Event.Key)
		switch {
		case err == nil:
			if rec.Action != action {
				return caller{}, nil, domain.Permanent(domain.KindConflict, "event_key_reused", "event key was used for another action", nil)
			}
			return caller{ws: rb.WorkspaceID, event: in.Event}, &rec, nil
		case !errors.Is(err, domain.ErrNotFound):
			return caller{}, nil, fmt.Errorf("lookup receipt: %w", err)
		}
	}
	rp, err := s.Principals.ResolvePrincipal(ctx, in.Identity)
	if err != nil {
		if definitive(err) {
			err = s.deny(ctx, rb.WorkspaceID, domain.UserID{}, action, "", "", in.Event, err)
		}
		return caller{}, nil, err
	}
	return caller{
		ws:      rb.WorkspaceID,
		actor:   domain.Actor{UserID: rp.User.ID, PrincipalID: rp.Principal.ID, WorkspaceID: rb.WorkspaceID},
		event:   in.Event,
		binding: rb,
	}, nil, nil
}

// authorize checks the current grant for the action.
func (s *Service) authorize(ctx context.Context, c caller, action domain.Action, targetType, targetID string) error {
	err := s.Authorizer.Authorize(ctx, ports.AuthzRequest{
		UserID: c.actor.UserID, WorkspaceID: c.ws, Action: action,
		TargetType: targetType, TargetID: targetID, Source: c.event,
	})
	if err != nil {
		if definitive(err) {
			return s.deny(ctx, c.ws, c.actor.UserID, string(action), targetType, targetID, c.event, err)
		}
		return fmt.Errorf("authorize %s: %w", action, err)
	}
	return nil
}

// deny durably records a definitive denial (receipt and audit, as its only
// write) and returns cause for the caller. If recording fails, that failure
// is returned instead so the event can be retried.
func (s *Service) deny(ctx context.Context, ws domain.WorkspaceID, user domain.UserID, action, targetType, targetID string, ev domain.SourceRef, cause error) error {
	code := domain.CodeOf(cause)
	if code == "" {
		code = string(domain.KindOf(cause))
	}
	now := s.Clock.Now()
	err := s.Store.InTx(ctx, func(ctx context.Context) error {
		_, _, err := s.Store.Receipts().RecordReceipt(ctx, domain.Receipt{
			ID: newID[domain.ReceiptID](s), WorkspaceID: ws, Source: ev, Action: action,
			ActorUserID: user, Outcome: domain.ReceiptDenied, Code: code,
			// The error kind is kept so replay returns the same class of error.
			TargetType: "error_kind", TargetID: string(domain.KindOf(cause)),
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		return s.Store.Audit().AppendAudit(ctx, domain.AuditEvent{
			ID: newID[domain.AuditEventID](s), WorkspaceID: ws, ActorUserID: user,
			Action: action, TargetType: targetType, TargetID: targetID,
			Decision: domain.DecisionDeny, ReasonCode: code, Source: ev, OccurredAt: now,
		})
	})
	if err != nil {
		return fmt.Errorf("record denial: %w", err)
	}
	return cause
}

// replayDenied rebuilds the error of a denied receipt.
func replayDenied(r domain.Receipt) error {
	kind := domain.ErrorKind(r.TargetID)
	if r.TargetType != "error_kind" || kind == "" {
		kind = domain.KindPermissionDenied
	}
	return domain.Permanent(kind, r.Code, "replayed denial: "+r.Code, nil)
}

// withCAS runs fn in a transaction, retrying on version conflicts so a
// concurrent change is re-read rather than overwritten.
func (s *Service) withCAS(ctx context.Context, fn func(ctx context.Context) error) error {
	var err error
	for range maxCASAttempts {
		if err = s.Store.InTx(ctx, fn); !errors.Is(err, domain.ErrConflict) {
			return err
		}
	}
	return err
}

// commitJob persists j (changed from expectedVersion by events) and enqueues
// the wake-ups the events imply. It must run inside a transaction.
func (s *Service) commitJob(ctx context.Context, j domain.Job, expectedVersion int64, fence domain.Fence, events ...domain.JobEvent) error {
	if err := s.Store.Jobs().UpdateJob(ctx, j, expectedVersion, fence, events...); err != nil {
		return fmt.Errorf("update job %s: %w", j.ID, err)
	}
	return s.enqueueFor(ctx, j, events...)
}

// enqueueFor emits the wake-ups for newly recorded events: a notification per
// event, a job advance when the job can make progress, and a gate-expiry
// wake-up when a gate with a deadline opened.
func (s *Service) enqueueFor(ctx context.Context, j domain.Job, events ...domain.JobEvent) error {
	if len(events) == 0 {
		return nil
	}
	var ws []ports.Wakeup
	base := ports.Wakeup{WorkspaceID: j.WorkspaceID, OwnerID: j.OwnerID, TargetID: j.ID.String()}
	for _, ev := range events {
		n := base
		n.Kind, n.RunAt = ports.WakeNotify, ev.At
		n.UniqueKey = "notify:" + j.ID.String() + ":" + strconv.FormatInt(ev.Seq, 10)
		ws = append(ws, n)
	}
	last := events[len(events)-1]
	if !j.State.Terminal() && j.State != domain.JobAwaitingApproval {
		a := base
		a.Kind, a.RunAt = ports.WakeJobAdvance, j.EligibleAt
		a.UniqueKey = "advance:" + j.ID.String() + ":" + strconv.FormatInt(last.Seq, 10)
		ws = append(ws, a)
	}
	if j.Gate != nil && !j.Gate.ExpiresAt.IsZero() && last.To == domain.JobAwaitingApproval {
		g := base
		g.Kind, g.RunAt = ports.WakeGateExpire, j.Gate.ExpiresAt
		g.UniqueKey = "gate-expire:" + j.ID.String() + ":" + strconv.FormatInt(last.Seq, 10)
		ws = append(ws, g)
	}
	if err := s.Queue.Enqueue(ctx, ws...); err != nil {
		return fmt.Errorf("enqueue wake-ups: %w", err)
	}
	return nil
}

// receipt records an applied or ignored outcome inside the action's
// transaction.
func (s *Service) receipt(ctx context.Context, c caller, action string, out domain.ReceiptOutcome, targetType, targetID string, seq int64) error {
	_, _, err := s.Store.Receipts().RecordReceipt(ctx, domain.Receipt{
		ID: newID[domain.ReceiptID](s), WorkspaceID: c.ws, Source: c.event, Action: action,
		ActorUserID: c.actor.UserID, Outcome: out, TargetType: targetType, TargetID: targetID,
		JobEventSeq: seq, CreatedAt: s.Clock.Now(),
	})
	if err != nil {
		return fmt.Errorf("record receipt: %w", err)
	}
	return nil
}

func (s *Service) audit(ctx context.Context, c caller, action, targetType, targetID, reason string) error {
	err := s.Store.Audit().AppendAudit(ctx, domain.AuditEvent{
		ID: newID[domain.AuditEventID](s), WorkspaceID: c.ws, ActorUserID: c.actor.UserID,
		Action: action, TargetType: targetType, TargetID: targetID,
		Decision: domain.DecisionAllow, ReasonCode: reason, Source: c.event, OccurredAt: s.Clock.Now(),
	})
	if err != nil {
		return fmt.Errorf("append audit: %w", err)
	}
	return nil
}

func newGateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("gate token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
