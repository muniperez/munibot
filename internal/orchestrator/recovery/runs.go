package recovery

import (
	"context"
	"errors"
	"fmt"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

var errUnconfirmed = errors.New("run stop cannot be confirmed")

// recoverRuns finalizes open runs whose holders are gone.
func (p *pass) recoverRuns(ctx context.Context, boxes []ports.Sandbox) error {
	var errs []error
	var after domain.RunID
	for {
		page, err := p.r.Scanner.ScanActiveRuns(ctx, after, p.r.opts.PageSize)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("scan active runs: %w", err))...)
		}
		for _, run := range page {
			if err := p.recoverRun(ctx, run, boxes); err != nil {
				errs = append(errs, fmt.Errorf("recover run %s: %w", run.ID, err))
			}
		}
		if len(page) < p.r.opts.PageSize {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}

func (p *pass) recoverRun(ctx context.Context, scanned domain.Run, boxes []ports.Sandbox) error {
	if scanned.Status.Terminal() {
		return nil
	}
	ws := scanned.WorkspaceID
	// The run's own lease is taken last: the job (or chat conversation)
	// lease proves no phase is driving the run, the run lease fences a
	// stale attempt holder.
	var keys []domain.LeaseKey
	switch {
	case !scanned.JobID.IsZero():
		keys = append(keys, domain.LeaseKey{WorkspaceID: ws, Kind: leaseJob, ID: scanned.JobID.String()})
	case scanned.Kind == domain.RunChat:
		keys = append(keys, domain.LeaseKey{WorkspaceID: ws, Kind: leaseChat, ID: scanned.OwnerID.String()})
	}
	keys = append(keys, domain.LeaseKey{WorkspaceID: ws, Kind: leaseRun, ID: scanned.ID.String()})
	held, release, err := p.leases(ctx, scanned.OwnerID, keys...)
	if isConflict(err) {
		p.rep.RunsActive++
		return nil
	}
	if err != nil {
		return fmt.Errorf("take over run leases: %w", err)
	}
	defer release()
	jobFence, runFence := held[0].Fence(), held[len(held)-1].Fence()

	run, err := p.r.Store.Runs().GetRun(ctx, ws, scanned.ID)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reload run: %w", err)
	}
	if run.Status.Terminal() {
		return nil
	}
	log := p.r.Logger.With("workspace", ws.String(), "run", run.ID.String(), "kind", string(run.Kind))
	if err := p.confirmStopped(ctx, run, boxes); err != nil {
		// Keep the run open and its slot held; the next pass retries.
		p.rep.RunsUncertain++
		log.Warn("orphaned run kept open: stop not confirmed", "error", err)
		return nil
	}
	if p.r.Preserver != nil && run.WorktreePath != "" {
		if dir, err := p.r.Preserver.PreserveChanges(ctx, run.WorktreePath); err != nil && !isNotFound(err) {
			// The checkout is left dirty, so a later non-forced removal keeps it.
			log.Warn("could not preserve abandoned attempt changes", "error", err)
		} else if dir != "" {
			log.Info("preserved abandoned attempt changes", "path", dir)
		}
	}
	if err := p.r.Store.InTx(ctx, func(tx context.Context) error {
		return p.finalizeRun(tx, run, jobFence, runFence)
	}); err != nil {
		return fmt.Errorf("finalize abandoned run: %w", err)
	}
	if !run.JobID.IsZero() {
		p.touched[jobKey{ws, run.JobID}] = true
	}
	p.rep.RunsAbandoned++
	log.Info("orphaned run abandoned after confirmed stop", "job", run.JobID.String(), "attempt", run.Attempt)
	return nil
}

// confirmStopped stops every sandbox attributed to run and, for runs that
// may execute on the host, confirms the host session stopped.
func (p *pass) confirmStopped(ctx context.Context, run domain.Run, boxes []ports.Sandbox) error {
	for _, b := range boxes {
		mine := b.Owner.RunID == run.ID
		if !mine && b.ID != run.SandboxID {
			continue
		}
		if !mine || b.Owner.WorkspaceID != run.WorkspaceID || b.Owner.JobID != run.JobID {
			return fmt.Errorf("%w: sandbox attribution does not match the run", errUnconfirmed)
		}
		if err := p.r.Sandboxes.StopSandbox(ctx, b.ID, p.r.opts.StopGrace); err != nil {
			return fmt.Errorf("%w: stop sandbox: %w", errUnconfirmed, err)
		}
		p.rep.SandboxesStopped++
	}
	// Task workers are bound to a launcher inside their sandbox; other run
	// kinds may own host processes.
	if run.Kind == domain.RunWorker {
		return nil
	}
	if p.r.Sessions == nil {
		return fmt.Errorf("%w: no host session stopper configured", errUnconfirmed)
	}
	if err := p.r.Sessions.ConfirmStopped(ctx, run); err != nil {
		return fmt.Errorf("%w: %w", errUnconfirmed, err)
	}
	return nil
}

// finalizeRun marks run abandoned, returns its subtask for a new attempt
// (or cancels it when cancellation is pending) and releases its slot.
func (p *pass) finalizeRun(tx context.Context, run domain.Run, jobFence, runFence domain.Fence) error {
	cur, err := p.r.Store.Runs().GetRun(tx, run.WorkspaceID, run.ID)
	if err != nil {
		return err
	}
	if cur.Status.Terminal() {
		return nil
	}
	now := p.r.Clock.Now()
	next := cur
	next.Status, next.FinishedAt, next.FailureCategory = domain.RunAbandoned, now, reasonAbandoned
	next.Version++
	if err := p.r.Store.Runs().UpdateRun(tx, next, cur.Version, runFence); err != nil {
		return err
	}
	if !cur.JobID.IsZero() && !cur.SubtaskID.IsZero() {
		job, err := p.r.Store.Jobs().GetJob(tx, cur.WorkspaceID, cur.JobID)
		if err != nil {
			return err
		}
		task, err := p.r.Store.Subtasks().GetSubtask(tx, cur.WorkspaceID, cur.SubtaskID)
		if err != nil {
			return err
		}
		// Only the attempt that still owns the task returns it.
		if task.State == domain.TaskRunning && task.Attempts == cur.Attempt {
			to, reason := domain.TaskPending, reasonTaskRetry
			if job.CancellationPending() {
				to, reason = domain.TaskCancelled, reasonCancelled
			}
			version := task.Version
			if err := task.Transition(to, now, reason); err != nil {
				return err
			}
			if err := p.r.Store.Subtasks().UpdateSubtask(tx, task, version, jobFence); err != nil {
				return err
			}
		}
	}
	return p.r.Store.Capacity().ReleaseSlot(tx, cur.ID)
}
