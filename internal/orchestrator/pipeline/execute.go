package pipeline

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/dispatch"
	"github.com/muniperez/munibot/internal/ports"
)

func (p *Pipeline) integrate(ctx context.Context, j domain.Job, f domain.Fence) (dispatchNeeded bool, err error) {
	runs, err := p.d.Store.Runs().ListRuns(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		return false, fmt.Errorf("load job attempts before integration: %w", err)
	}
	if slices.ContainsFunc(runs, func(r domain.Run) bool { return !r.Status.Terminal() }) {
		return true, nil // dispatch detects and holds unowned attempts
	}
	tasks, err := p.d.Store.Subtasks().ListSubtasks(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		return false, fmt.Errorf("load subtasks for integration: %w", err)
	}
	tasks = slices.DeleteFunc(tasks, func(t domain.Subtask) bool { return t.PlanRevision != j.PlanRevision })
	slices.SortFunc(tasks, func(a, b domain.Subtask) int { return strings.Compare(a.Key, b.Key) })
	allIntegrated := len(tasks) != 0
	for _, task := range tasks {
		if task.State == domain.TaskSucceeded {
			_, err := p.d.Phases.Integrate(ctx, f, task.ID)
			return false, p.phaseError(ctx, j, f, err)
		}
		allIntegrated = allIntegrated && task.State == domain.TaskIntegrated
	}
	if allIntegrated {
		// Recovers a checkpoint whose tasks were committed before a wake-up
		// was consumed. Validate still checks the exact plan and job head.
		j.TransientRetries = 0
		return false, p.transition(ctx, j, f, domain.JobValidating, "tasks_integrated")
	}
	return true, nil
}

func (p *Pipeline) dispatch(ctx context.Context, j domain.Job) error {
	ref := dispatch.JobRef{WorkspaceID: j.WorkspaceID, JobID: j.ID}
	results, err := p.d.Dispatch.Dispatch(context.WithValue(ctx, dispatchContextKey{}, true), ref)
	if errors.Is(err, errDispatchSuperseded) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("dispatch job: %w", err)
	}
	fresh, err := p.d.Store.Jobs().GetJob(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		return fmt.Errorf("reload dispatched job: %w", err)
	}
	if fresh.State != domain.JobRunning || fresh.CancellationPending() {
		// The dispatcher store commits state changes with their wake-ups.
		return nil
	}
	if len(results) != 1 || results[0].JobRef != ref {
		return fmt.Errorf("dispatcher returned no matching job result")
	}
	r := results[0]
	at := r.WakeAt
	if r.NeedsIntegration || r.ReadyForValidation {
		at = time.Time{}
	} else if !at.After(p.d.Clock.Now()) {
		at = p.d.Clock.Now().Add(p.o.Poll)
	}
	return p.schedule(ctx, fresh, ports.WakeJobAdvance, "dispatch", at)
}

const cleanupPoll = 30 * time.Second

func (p *Pipeline) checkPreviousRuns(ctx context.Context, j domain.Job, f domain.Fence) (bool, error) {
	runs, err := p.d.Store.Runs().ListRuns(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		return false, fmt.Errorf("check for unresolved job attempts: %w", err)
	}
	if slices.ContainsFunc(runs, func(r domain.Run) bool { return !r.Status.Terminal() }) {
		return false, p.blockUncertain(ctx, j, f, "run_reconciliation_required")
	}
	return true, nil
}

func (p *Pipeline) cancel(ctx context.Context, j domain.Job, f domain.Fence) error {
	stopped := false
	if p.d.Stop != nil {
		var err error
		stopped, err = p.d.Stop(ctx, j, f)
		if err != nil {
			p.d.Logger.WarnContext(ctx, "local stop not verified", "job_id", j.ID, "code", safeCode(err, "stop_unverified"))
		}
		stopped = stopped && err == nil
	}
	return p.d.Store.InTx(ctx, func(ctx context.Context) error {
		fresh, err := p.d.Store.Jobs().GetJob(ctx, j.WorkspaceID, j.ID)
		if err != nil {
			return fmt.Errorf("reload cancelling job: %w", err)
		}
		if !fresh.CancellationPending() {
			return nil
		}
		runs, err := p.d.Store.Runs().ListRuns(ctx, j.WorkspaceID, j.ID)
		if err != nil {
			return fmt.Errorf("verify local attempts stopped: %w", err)
		}
		if !stopped || slices.ContainsFunc(runs, func(r domain.Run) bool { return !r.Status.Terminal() }) {
			if fresh.State != domain.JobBlocked {
				if err := p.transition(ctx, fresh, f, domain.JobBlocked, "cancel_cleanup_pending"); err != nil {
					return err
				}
			}
			return p.schedule(ctx, fresh, ports.WakeJobAdvance, "cleanup", p.d.Clock.Now().Add(cleanupPoll))
		}
		tasks, err := p.d.Store.Subtasks().ListSubtasks(ctx, j.WorkspaceID, j.ID)
		if err != nil {
			return fmt.Errorf("load cancelling job tasks: %w", err)
		}
		for _, t := range tasks {
			if !domain.CanTransitionTask(t.State, domain.TaskCancelled) {
				continue
			}
			prior := t.Version
			if err := t.Transition(domain.TaskCancelled, p.d.Clock.Now(), "cancel_requested"); err != nil {
				return err
			}
			if err := p.d.Store.Subtasks().UpdateSubtask(ctx, t, prior, f); err != nil {
				return fmt.Errorf("cancel unstarted or stopped task: %w", err)
			}
		}
		return p.transition(ctx, fresh, f, domain.JobCancelled, "cancel_requested")
	})
}

func (p *Pipeline) reconcilePublication(ctx context.Context, j domain.Job, f domain.Fence) error {
	if j.Cancellation == nil {
		return nil
	}
	_, err := p.d.Store.Deliveries().GetDelivery(ctx, j.WorkspaceID, j.ID, domain.EffectPushBranch)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load possible publication effect: %w", err)
	}
	_, err = p.d.Phases.Publish(ctx, f)
	return err
}
