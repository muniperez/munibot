// Package pipeline wires durable queue wake-ups to the engineering job stages.
// The job row, not the River payload, selects the next stage.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/dispatch"
	"github.com/muniperez/munibot/internal/orchestrator/planner"
	"github.com/muniperez/munibot/internal/orchestrator/quota"
	"github.com/muniperez/munibot/internal/ports"
)

type HandlerFunc func(context.Context, ports.Wakeup) error

func (fn HandlerFunc) Handle(ctx context.Context, w ports.Wakeup) error { return fn(ctx, w) }

type Gates interface {
	OpenGate(context.Context, domain.WorkspaceID, domain.JobID, domain.GateKind, domain.Fence) (domain.Gate, error)
	ExpireGate(context.Context, domain.WorkspaceID, domain.JobID) error
}

type BaseRefs interface {
	FetchBase(context.Context, domain.Repository, string) (string, error)
	ResolveRef(context.Context, domain.Repository, string) (string, error)
}

// PlanningHost selects a verified route and runs the planner in an attributed
// read-only checkout. It owns durable attempt numbering and cleanup, including
// reconciliation before replacing any prior attempt whose stop is unverified.
type PlanningHost interface {
	Route(context.Context, domain.Job, domain.Project) (planner.Route, error)
	Plan(context.Context, domain.Fence, planner.Input) (planner.Result, error)
}

type Dispatcher interface {
	Dispatch(context.Context, ...dispatch.JobRef) ([]dispatch.Result, error)
}

type Phases interface {
	Integrate(context.Context, domain.Fence, domain.SubtaskID) (domain.Job, error)
	Validate(context.Context, domain.Fence) (domain.Job, error)
	Publish(context.Context, domain.Fence) (domain.Job, error)
	SyncIssueStatus(context.Context, domain.Fence) error
	ReconcileDeliveries(context.Context, domain.Fence) (domain.Job, error)
}

type Quota interface {
	Decide(context.Context, quota.Request) (quota.Decision, error)
	Observe(context.Context, quota.Signal) (quota.Decision, error)
}

// ConfirmStopped reconciles local resources for a cancellation-pending job.
// A false result leaves cancellation pending and schedules another check.
// A nil callback fails closed when cancellation requires resource cleanup.
type ConfirmStopped func(context.Context, domain.Job, domain.Fence) (bool, error)

type Dependencies struct {
	Store     ports.Store
	Queue     ports.Queue
	Gates     Gates
	Base      BaseRefs
	Planning  PlanningHost
	Dispatch  Dispatcher
	Phases    Phases
	Quota     Quota
	Stop      ConfirmStopped
	Authorize ports.Authorizer
	Notify    HandlerFunc
	Chat      HandlerFunc
	Clock     ports.Clock
	IDs       ports.IDGenerator
	Logger    *slog.Logger
}

type Options struct {
	Holder                    string
	LeaseTTL, Heartbeat, Poll time.Duration
}

type Pipeline struct {
	d Dependencies
	o Options
}

func New(d Dependencies, o Options) (*Pipeline, error) {
	if d.Store == nil || d.Queue == nil || d.Gates == nil || d.Base == nil || d.Planning == nil ||
		d.Dispatch == nil || d.Phases == nil || d.Quota == nil || d.Authorize == nil || strings.TrimSpace(o.Holder) == "" {
		return nil, domain.Permanent(domain.KindInvalid, "pipeline_configuration", "missing pipeline dependencies or lease holder", nil)
	}
	if d.Clock == nil {
		d.Clock = ports.SystemClock{}
	}
	if d.IDs == nil {
		d.IDs = ports.RandomIDs{}
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if o.LeaseTTL == 0 {
		o.LeaseTTL = domain.DefaultLeaseTTL
	}
	if o.Heartbeat == 0 {
		o.Heartbeat = domain.DefaultLeaseHeartbeat
	}
	if o.Poll == 0 {
		o.Poll = time.Second
	}
	if o.Heartbeat <= 0 || o.LeaseTTL <= o.Heartbeat || o.Poll <= 0 {
		return nil, domain.Permanent(domain.KindInvalid, "pipeline_timing", "invalid lease or polling intervals", nil)
	}
	return &Pipeline{d: d, o: o}, nil
}

// Handle implements queue.Handler. The existing River adapter registers one
// worker per wake-up kind. Job-advance wake-ups run one current stage at a
// time; queue payloads do not grant permission to execute a specific stage.
func (p *Pipeline) Handle(ctx context.Context, w ports.Wakeup) (err error) {
	defer func() {
		if err != nil {
			if errors.Is(err, domain.ErrConflict) {
				err = domain.Transient(domain.KindConflict, "pipeline_checkpoint_conflict", "retry from the current checkpoint", err)
			}
			// River stores errors. Adapter causes remain available to Go
			// callers but their text must not be copied into queue records.
			err = wakeError{err}
		}
	}()
	if w.Kind == ports.WakeChatTurn && p.d.Chat != nil {
		return p.d.Chat(ctx, w)
	}
	switch w.Kind {
	case ports.WakeJobAdvance, ports.WakeGateExpire, ports.WakeDeliveryReconcile, ports.WakeNotify:
	default:
		return domain.Permanent(domain.KindInvalid, "pipeline_wakeup_kind", "unsupported pipeline wake-up", nil)
	}
	id, err := domain.ParseID[domain.JobID](w.TargetID)
	if err != nil || id.IsZero() || w.WorkspaceID.IsZero() {
		return domain.Permanent(domain.KindInvalid, "pipeline_job_ref", "invalid pipeline job reference", err)
	}
	j, err := p.d.Store.Jobs().GetJob(ctx, w.WorkspaceID, id)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load job: %w", err)
	}
	if !w.OwnerID.IsZero() && w.OwnerID != j.OwnerID {
		return nil
	}
	switch w.Kind {
	case ports.WakeGateExpire:
		return p.expireGate(ctx, j)
	case ports.WakeNotify:
		if isIssueStatusWake(w) {
			return p.withLease(ctx, j, w.Kind, func(ctx context.Context, j domain.Job, f domain.Fence) error {
				return p.deliveryError(ctx, j, p.d.Phases.SyncIssueStatus(ctx, f))
			})
		}
		if err := p.schedule(ctx, j, w.Kind, issueStatusWakeReason, time.Time{}); err != nil {
			return err
		}
		if p.d.Notify != nil {
			return p.d.Notify(ctx, w)
		}
		return nil
	case ports.WakeDeliveryReconcile:
		return p.withLease(ctx, j, w.Kind, p.reconcileDeliveries)
	default:
		return p.advance(ctx, j)
	}
}

type wakeError struct{ cause error }

func (e wakeError) Error() string {
	return "pipeline wake-up failed: " + safeCode(e.cause, "dependency_error")
}
func (e wakeError) Unwrap() error { return e.cause }

func (p *Pipeline) expireGate(ctx context.Context, j domain.Job) error {
	if j.State != domain.JobAwaitingApproval || j.Gate == nil || j.Gate.ExpiresAt.IsZero() {
		return nil
	}
	if p.d.Clock.Now().Before(j.Gate.ExpiresAt) {
		return p.schedule(ctx, j, ports.WakeGateExpire, "deadline", j.Gate.ExpiresAt)
	}
	return p.d.Gates.ExpireGate(ctx, j.WorkspaceID, j.ID)
}

func (p *Pipeline) advance(ctx context.Context, j domain.Job) error {
	if !runnable(j) {
		return nil
	}
	if j.State == domain.JobQueued && p.d.Clock.Now().Before(j.EligibleAt) {
		return p.schedule(ctx, j, ports.WakeJobAdvance, "eligible", j.EligibleAt)
	}
	shouldDispatch := false
	err := p.withLease(ctx, j, ports.WakeJobAdvance, func(ctx context.Context, j domain.Job, f domain.Fence) error {
		if !runnable(j) {
			return nil
		}
		if j.CancellationPending() {
			return p.cancel(ctx, j, f)
		}
		var err error
		j, err = p.resetRetryBudget(ctx, j, f)
		if err != nil {
			return err
		}
		switch j.State {
		case domain.JobQueued:
			if p.d.Clock.Now().Before(j.EligibleAt) {
				return p.schedule(ctx, j, ports.WakeJobAdvance, "eligible", j.EligibleAt)
			}
			return p.startPhase(ctx, j, f)
		case domain.JobPlanning:
			if proceed, err := p.checkPreviousRuns(ctx, j, f); !proceed {
				return err
			}
			return p.plan(ctx, j, f)
		case domain.JobRunning:
			if j.Policy.Approval.RequiresGate(domain.GatePlan) && (j.PlanRevision == 0 || j.ApprovedPlanRevision != j.PlanRevision) {
				return p.transition(ctx, j, f, domain.JobBlocked, "plan_not_approved")
			}
			shouldDispatch, err = p.integrate(ctx, j, f)
			return err
		case domain.JobValidating:
			if proceed, err := p.checkPreviousRuns(ctx, j, f); !proceed {
				return err
			}
			stageCtx, stop := p.watchCancellation(ctx, j)
			defer stop()
			_, err := p.d.Phases.Validate(stageCtx, f)
			return p.phaseError(ctx, j, f, err)
		case domain.JobPublishing:
			current, err := p.d.Phases.Publish(ctx, f)
			if domain.CodeOf(err) == "delivery_unconfirmed" {
				return p.deliveryError(ctx, current, err)
			}
			return p.phaseError(ctx, j, f, err)
		}
		return nil
	})
	if err != nil || !shouldDispatch {
		return err
	}
	// Dispatch acquires and renews its own job lease.
	return p.dispatch(ctx, j)
}

func runnable(j domain.Job) bool {
	return j.CancellationPending() || j.State == domain.JobQueued || j.State.ActivePhase()
}
