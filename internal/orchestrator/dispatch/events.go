package dispatch

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/policy"
	"github.com/muniperez/munibot/internal/workers"
)

var errReportedLimit = errors.New("worker reported a limit")

func (d *Dispatcher) consume(ctx context.Context, j *jobRun, a *attempt, session workers.Session, events <-chan workers.Event) (bool, error) {
	decisions := make(map[uuid.UUID]bool)
	for {
		select {
		case <-ctx.Done():
			return false, context.Cause(ctx)
		case event, open := <-events:
			if !open || event.SessionID != session.ID() || event.Sequence == 0 || event.Sequence > math.MaxInt64 ||
				!validEvent(event.Kind) {
				return false, workers.ErrOutputProtocolInvalid
			}
			if int64(event.Sequence) <= a.run.LastEventSeq {
				continue
			}
			var audit *domain.AuditEvent
			var decision policy.Decision
			if event.Kind == workers.EventPermissionRequested {
				p := event.Permission
				if p == nil || p.ID == "" || len(p.ID) > 1024 {
					return false, workers.ErrOutputProtocolInvalid
				}
				id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(a.run.ID.String()+":"+p.ID))
				if decisions[id] {
					// Reusing a permission ID with a new sequence is not
					// a replay of the same normalized event.
					return false, workers.ErrOutputProtocolInvalid
				}
				if len(decisions) >= 1024 {
					return false, workers.ErrOutputProtocolInvalid
				}
				safeRequest := *p
				safeRequest.ID = id.String()
				decision = (policy.Evaluator{Logger: d.Logger}).Evaluate(policy.Request{
					Permission: safeRequest, Policy: a.route.Selection.Policy, Project: a.route.Policy, Now: d.Clock.Now(),
					Task: policy.TaskScope{AttemptID: a.run.ID.String(), WorktreeRoot: a.run.WorktreePath,
						TaskBranch: a.run.Branch, OwnedPaths: a.task.Spec.OwnedPaths},
				})
				decisions[id] = true
				outcome := domain.DecisionDeny
				if decision.WorkerDecision() == workers.PermissionAllow {
					outcome = domain.DecisionAllow
				}
				audit = &domain.AuditEvent{
					ID: domain.IDFromUUID[domain.AuditEventID](id), WorkspaceID: a.run.WorkspaceID,
					ActorUserID: a.run.OwnerID, Action: "worker.permission." + string(decision.Operation),
					TargetType: "run", TargetID: a.run.ID.String(), Decision: outcome,
					ReasonCode: decision.Reason, OccurredAt: d.Clock.Now(),
					Source: domain.SourceRef{Source: domain.SourceSystem, Key: id.String()},
				}
			}
			err := d.persistEvent(ctx, a, event, audit)
			if event.Kind == workers.EventSessionFinished && event.Result != nil && event.Result.CleanupUncertain {
				return false, errors.Join(errCleanup, err)
			}
			if err != nil {
				return false, err
			}
			switch event.Kind {
			case workers.EventPermissionRequested:
				if err := d.authorize(ctx, j, a, false); err != nil {
					return false, err
				}
				if err := session.RespondPermission(ctx, event.Permission.ID, decision.WorkerDecision()); err != nil {
					return false, fmt.Errorf("respond to worker permission: %w", err)
				}
				if decision.FailsAttempt() {
					return false, workers.ErrPermissionDenied
				}
			case workers.EventQuota:
				return false, errReportedLimit
			case workers.EventRateLimited:
				if event.Limit != nil && (event.Limit.ResetAt != nil || event.Limit.RetryAfter != nil) {
					return false, errReportedLimit
				}
				return false, workers.ErrRateLimited
			case workers.EventSessionFinished:
				if event.Result == nil {
					return false, workers.ErrOutputProtocolInvalid
				}
				if event.Result.Error != nil {
					return false, event.Result.Error
				}
				return event.Result.Outcome == workers.OutcomeSuccess, nil
			}
		}
	}
}

func validEvent(kind workers.EventKind) bool {
	switch kind {
	case workers.EventSessionStarted, workers.EventSessionResumed, workers.EventSessionFinished,
		workers.EventAssistantMessage, workers.EventProgress, workers.EventToolActivity, workers.EventPermissionRequested,
		workers.EventUsage, workers.EventQuota, workers.EventRateLimited, workers.EventDiagnostic, workers.EventHeartbeat:
		return true
	default:
		return false
	}
}

func (d *Dispatcher) persistEvent(ctx context.Context, a *attempt, event workers.Event, audit *domain.AuditEvent) error {
	record := domain.WorkerEvent{
		RunID: a.run.ID, Ownership: a.run.Ownership, Seq: int64(event.Sequence),
		Kind: string(event.Kind), At: d.Clock.Now(),
	}
	err := d.Store.InTx(ctx, func(tx context.Context) error {
		if err := d.updateRun(tx, a, func(r *domain.Run) { r.LastEventSeq = record.Seq }); err != nil {
			return err
		}
		// Do not store provider-controlled prose, tool arguments, IDs, or paths.
		if err := d.Store.WorkerEvents().AppendWorkerEvents(tx, record); err != nil {
			return err
		}
		if audit != nil {
			if err := d.Store.Audit().AppendAudit(tx, *audit); err != nil {
				return err
			}
		}
		signal := workers.Event{Kind: event.Kind, Sequence: event.Sequence, Timestamp: record.At}
		switch event.Kind {
		case workers.EventUsage:
			signal.Usage = event.Usage
		case workers.EventQuota:
			signal.Limit = event.Limit
		case workers.EventRateLimited:
			if event.Limit == nil || (event.Limit.ResetAt == nil && event.Limit.RetryAfter == nil) {
				return nil
			}
			signal.Limit = event.Limit
		case workers.EventSessionFinished:
			if event.Result == nil || event.Result.Error == nil || !errors.Is(event.Result.Error, workers.ErrQuotaExhausted) {
				return nil
			}
			signal.Kind = workers.EventQuota
		default:
			return nil
		}
		return d.Signals.Observe(tx, a.run, signal)
	})
	if err != nil {
		return fmt.Errorf("%w: record worker event: %w", errDurability, err)
	}
	return nil
}
