// Package lifecycle implements the job lifecycle service: authorized,
// idempotent intake, approval gates, cancel and retry, and the persisted
// state transitions that phase executors use. Every accepted change commits
// the job update, its versioned events, any audit record, the inbound
// receipt, and the wake-ups in one transaction. Stage execution lives
// elsewhere (docs/specs/orchestration.md Lifecycle and gates).
//
// Gate deadlines, eligibility, and expiry all read the one injected
// [ports.Clock]. v1 assumes a single host, so there is no clock skew between
// deciders; multi-host deployments must move these reads to database time.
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

// unrecorded marks an error that must not be receipted, because a receipt
// for the event already exists.
type unrecorded struct{ error }

func (u unrecorded) Unwrap() error { return u.error }

// raceLost reports that a concurrent transaction receipted the same event
// first; its receipt is the authoritative result.
type raceLost struct{ rec domain.Receipt }

func (*raceLost) Error() string { return "event receipted concurrently" }

var errLost = errors.New("receipt exists")

var receiptActions = map[string]domain.Action{
	actionSubmit: domain.ActionSubmitWork,
	actionGate:   domain.ActionDecideGate,
	actionCancel: domain.ActionCancelJob,
	actionRetry:  domain.ActionRetryJob,
}

// begin resolves the binding and principal, then answers replays. The
// returned caller is populated as far as resolution got, even on error. When
// the returned receipt is non-nil the caller returns its recorded result;
// begin has already bound it to the same actor and re-authorized the action
// against current grants. An empty action skips replay handling, for reads.
func (s *Service) begin(ctx context.Context, in ports.Inbound, action string) (caller, *domain.Receipt, error) {
	c := caller{event: in.Event}
	if action != "" {
		if err := in.Event.Validate(); err != nil {
			return c, nil, err
		}
	}
	rb, err := s.Bindings.ResolveBinding(ctx, in.Binding)
	if err != nil {
		return c, nil, fmt.Errorf("resolve binding: %w", err)
	}
	c.ws, c.binding = rb.WorkspaceID, rb
	rp, err := s.Principals.ResolvePrincipal(ctx, in.Identity)
	if err != nil {
		return c, nil, err
	}
	c.actor = domain.Actor{UserID: rp.User.ID, PrincipalID: rp.Principal.ID, WorkspaceID: rb.WorkspaceID}
	if action == "" {
		return c, nil, nil
	}
	rec, err := s.Store.Receipts().ReceiptBySource(ctx, c.ws, in.Event.Source, in.Event.Key)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return c, nil, nil
	case err != nil:
		return c, nil, fmt.Errorf("lookup receipt: %w", err)
	}
	if rec.Action != action {
		return c, nil, unrecorded{domain.Permanent(domain.KindConflict, "event_key_reused", "event key was used for another action", nil)}
	}
	if rec.ActorUserID != c.actor.UserID {
		return c, nil, unrecorded{domain.Permanent(domain.KindPermissionDenied, "denied", "access denied", nil)}
	}
	if rec.Outcome != domain.ReceiptDenied {
		if err := s.authorize(ctx, c, receiptActions[action], rec.TargetType, rec.TargetID); err != nil {
			return c, nil, unrecorded{err}
		}
	}
	return c, &rec, nil
}

// authorize checks the current grant for the action. A definitive denial is
// returned as is; callers pass it to [settle].
func (s *Service) authorize(ctx context.Context, c caller, action domain.Action, targetType, targetID string) error {
	err := s.Authorizer.Authorize(ctx, ports.AuthzRequest{
		UserID: c.actor.UserID, WorkspaceID: c.ws, Action: action,
		TargetType: targetType, TargetID: targetID, Source: c.event,
	})
	if err != nil && !definitive(err) {
		return fmt.Errorf("authorize %s: %w", action, err)
	}
	return err
}

// settle finishes a failed action. A definitive denial is durably recorded
// (receipt and audit, as its only write) and returned. If a concurrent
// transaction receipted the same event first, that receipt wins: its result
// is replayed for the same actor and no second denial or audit is written.
func settle[T any](s *Service, ctx context.Context, c caller, action, targetType, targetID string, err error, replay func(domain.Receipt) (T, error)) (T, error) {
	var zero T
	var skip unrecorded
	if err == nil || !definitive(err) || errors.As(err, &skip) {
		return zero, err
	}
	derr := s.deny(ctx, c, action, targetType, targetID, err)
	var lost *raceLost
	if !errors.As(derr, &lost) {
		return zero, derr
	}
	if lost.rec.ActorUserID != c.actor.UserID {
		return zero, domain.Permanent(domain.KindPermissionDenied, "denied", "access denied", nil)
	}
	return replay(lost.rec)
}

func (s *Service) deny(ctx context.Context, c caller, action, targetType, targetID string, cause error) error {
	code := domain.CodeOf(cause)
	if code == "" {
		code = string(domain.KindOf(cause))
	}
	now := s.Clock.Now()
	var winner domain.Receipt
	err := s.Store.InTx(ctx, func(ctx context.Context) error {
		r, created, err := s.Store.Receipts().RecordReceipt(ctx, domain.Receipt{
			ID: newID[domain.ReceiptID](s), WorkspaceID: c.ws, Source: c.event, Action: action,
			ActorUserID: c.actor.UserID, Outcome: domain.ReceiptDenied, Code: code,
			// The error kind is kept so replay returns the same class of error.
			TargetType: "error_kind", TargetID: string(domain.KindOf(cause)),
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		if !created {
			winner = r
			return errLost
		}
		return s.Store.Audit().AppendAudit(ctx, domain.AuditEvent{
			ID: newID[domain.AuditEventID](s), WorkspaceID: c.ws, ActorUserID: c.actor.UserID,
			Action: action, TargetType: targetType, TargetID: targetID,
			Decision: domain.DecisionDeny, ReasonCode: code, Source: c.event, OccurredAt: now,
		})
	})
	switch {
	case errors.Is(err, errLost):
		return &raceLost{winner}
	case err != nil:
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
// transaction. If the event was already receipted the transaction is rolled
// back with a conflict, so the caller re-reads and replays the winner.
// snap, when set, is stored so replay returns the original status.
func (s *Service) receipt(ctx context.Context, c caller, action string, out domain.ReceiptOutcome, targetType, targetID string, seq int64, snap *ports.JobStatus) error {
	r := domain.Receipt{
		ID: newID[domain.ReceiptID](s), WorkspaceID: c.ws, Source: c.event, Action: action,
		ActorUserID: c.actor.UserID, Outcome: out, TargetType: targetType, TargetID: targetID,
		JobEventSeq: seq, CreatedAt: s.Clock.Now(),
	}
	if snap != nil {
		r.Code = encodeSnapshot(*snap)
	}
	_, created, err := s.Store.Receipts().RecordReceipt(ctx, r)
	if err != nil {
		return fmt.Errorf("record receipt: %w", err)
	}
	if !created {
		return domain.Permanent(domain.KindConflict, "receipt_exists", "event already receipted", nil)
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
