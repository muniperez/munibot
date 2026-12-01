package recovery

import (
	"context"
	"errors"
	"fmt"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

var errUnconfirmed = errors.New("run stop cannot be confirmed")

// maxStopRounds bounds list-and-stop rounds while confirming a run stopped.
const maxStopRounds = 3

// recoverRuns finalizes open runs whose holders are gone.
func (p *pass) recoverRuns(ctx context.Context) error {
	var errs []error
	// Expired leases name the holders a takeover replaces.
	p.expired = make(map[domain.LeaseKey]domain.Lease)
	if leases, err := p.r.Scanner.ScanExpiredLeases(ctx, maxLeasePages*p.r.opts.PageSize); err != nil {
		errs = append(errs, fmt.Errorf("scan expired leases: %w", err))
	} else {
		for _, l := range leases {
			p.expired[l.Key] = l
		}
	}
	visited := make(map[domain.RunID]bool)
	defer func() {
		for id := range p.r.observed {
			if !visited[id] {
				delete(p.r.observed, id)
			}
		}
	}()
	var after domain.RunID
	for {
		page, err := p.r.Scanner.ScanActiveRuns(ctx, after, p.r.opts.PageSize)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("scan active runs: %w", err))...)
		}
		for _, run := range page {
			visited[run.ID] = true
			if err := p.recoverRun(ctx, run); err != nil {
				errs = append(errs, fmt.Errorf("recover run %s: %w", run.ID, err))
			}
		}
		if len(page) < p.r.opts.PageSize {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}

// heldLeases are the leases recovery holds while reconciling one record.
type heldLeases []domain.Lease

// renew extends every lease so cleanup steps never outlive the fence; a
// lost lease aborts the reconciliation.
func (p *pass) renew(ctx context.Context, held heldLeases) error {
	for i, l := range held {
		next, err := p.r.Store.Leases().RenewLease(ctx, l.Key, l.Token, p.r.opts.LeaseTTL)
		if err != nil {
			return fmt.Errorf("renew %s lease: %w", l.Key.Kind, err)
		}
		held[i] = next
	}
	return nil
}

func (p *pass) recoverRun(ctx context.Context, scanned domain.Run) error {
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
	acquired, release, err := p.leases(ctx, scanned.OwnerID, keys...)
	if isConflict(err) {
		delete(p.r.observed, scanned.ID)
		p.rep.RunsActive++
		return nil
	}
	if err != nil {
		return fmt.Errorf("take over run leases: %w", err)
	}
	defer release()
	held := heldLeases(acquired)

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
	if ok, err := p.quiescent(ctx, run, keys); err != nil || !ok {
		// A previous holder may still be launching; reclaim nothing yet.
		p.rep.RunsQuiescing++
		if err != nil {
			log.Warn("orphaned run kept open: quiescence unknown", "error", err)
		}
		return nil
	}
	// Every step below may be slow; leases are renewed between steps and the
	// run is finalized (and its slot released) only after all succeed.
	if err := p.confirmStopped(ctx, run, held); err != nil {
		// Keep the run open and its slot held; the next pass retries.
		p.rep.RunsUncertain++
		log.Warn("orphaned run kept open: stop not confirmed", "error", err)
		return nil
	}
	if err := p.retireWorktrees(ctx, run, held); err != nil {
		p.rep.RunsUncertain++
		log.Warn("orphaned run kept open: attempt checkout not retired", "error", err)
		return nil
	}
	if err := p.renew(ctx, held); err != nil {
		p.rep.RunsUncertain++
		log.Warn("orphaned run kept open: recovery lease lost", "error", err)
		return nil
	}
	var wakes []ports.Wakeup
	var requeued bool
	if err := p.r.Store.InTx(ctx, func(tx context.Context) (err error) {
		wakes, requeued, err = p.finalizeRun(tx, run, held[0].Fence(), held[len(held)-1].Fence())
		return err
	}); err != nil {
		return fmt.Errorf("finalize abandoned run: %w", err)
	}
	delete(p.r.observed, run.ID)
	p.rep.RunsAbandoned++
	p.rep.WakeupsRestored += len(wakes)
	if requeued {
		p.rep.JobsRequeued++
	}
	log.Info("orphaned run abandoned after confirmed stop", "job", run.JobID.String(), "attempt", run.Attempt)
	return nil
}

// confirmStopped stops every sandbox attributed to run and, for runs that
// may execute on the host, confirms the host session stopped. Sandboxes are
// listed only after the run's leases were taken over, and listed again after
// stopping until no attributed sandbox remains unstopped, so one created by
// the old holder before it noticed the takeover is also caught.
func (p *pass) confirmStopped(ctx context.Context, run domain.Run, held heldLeases) error {
	stopped := make(map[string]bool)
	for round := 0; ; round++ {
		boxes, err := p.r.Sandboxes.ListSandboxes(ctx)
		if err != nil {
			return fmt.Errorf("%w: list sandboxes: %w", errUnconfirmed, err)
		}
		var pending []ports.Sandbox
		for _, b := range boxes {
			mine := b.Owner.RunID == run.ID
			if !mine && b.ID != run.SandboxID {
				continue
			}
			if !mine || b.Owner.WorkspaceID != run.WorkspaceID || b.Owner.JobID != run.JobID {
				return fmt.Errorf("%w: sandbox attribution does not match the run", errUnconfirmed)
			}
			if !stopped[b.ID] {
				pending = append(pending, b)
			}
		}
		if len(pending) == 0 {
			break
		}
		if round == maxStopRounds {
			return fmt.Errorf("%w: attributed sandboxes keep appearing", errUnconfirmed)
		}
		for _, b := range pending {
			if err := p.renew(ctx, held); err != nil {
				return fmt.Errorf("%w: %w", errUnconfirmed, err)
			}
			if err := p.r.Sandboxes.StopSandbox(ctx, b.ID, p.r.opts.StopGrace); err != nil {
				return fmt.Errorf("%w: stop sandbox: %w", errUnconfirmed, err)
			}
			stopped[b.ID] = true
			p.rep.SandboxesStopped++
		}
	}
	// Task workers are bound to a launcher inside their sandbox; other run
	// kinds may own host processes.
	if run.Kind == domain.RunWorker {
		return nil
	}
	if p.r.Sessions == nil {
		return fmt.Errorf("%w: no host session stopper configured", errUnconfirmed)
	}
	if err := p.renew(ctx, held); err != nil {
		return fmt.Errorf("%w: %w", errUnconfirmed, err)
	}
	if err := p.r.Sessions.ConfirmStopped(ctx, run); err != nil {
		return fmt.Errorf("%w: %w", errUnconfirmed, err)
	}
	return nil
}

// retireWorktrees preserves and removes (never forced) every checkout of the
// abandoned attempt before its task is returned for a new attempt. The
// checkout is found by its recorded attribution, so one created before the
// run recorded WorktreePath is retired too. A checkout that cannot be
// retired keeps the run open as evidence.
func (p *pass) retireWorktrees(ctx context.Context, run domain.Run, held heldLeases) error {
	if run.JobID.IsZero() {
		return nil
	}
	trees, err := p.r.Worktrees.ListWorktrees(ctx)
	if err != nil {
		return fmt.Errorf("list worktrees: %w", err)
	}
	for _, t := range trees {
		mine := t.Owner.RunID == run.ID && t.Owner.WorkspaceID == run.WorkspaceID
		if !mine && (run.WorktreePath == "" || t.Path != run.WorktreePath) {
			continue
		}
		if !mine || t.Owner.JobID != run.JobID {
			return fmt.Errorf("worktree %s attribution does not match the run", t.Path)
		}
		if err := p.renew(ctx, held); err != nil {
			return err
		}
		if p.r.Preserver != nil {
			dir, err := p.r.Preserver.PreserveChanges(ctx, t.Path)
			if err != nil && !isNotFound(err) {
				return fmt.Errorf("preserve worktree %s: %w", t.Path, err)
			}
			if dir != "" {
				p.r.Logger.Info("preserved abandoned attempt changes", "run", run.ID.String(), "path", dir)
			}
		}
		if err := p.r.Worktrees.RemoveWorktree(ctx, t.Path, false); err != nil && !isNotFound(err) {
			return fmt.Errorf("remove worktree %s: %w", t.Path, err)
		}
		p.rep.WorktreesRemoved++
	}
	return nil
}

// finalizeRun marks run abandoned, returns its subtask for a new attempt
// (or cancels it when cancellation is pending), releases its slot, and
// enqueues the job's next wake-up, all in tx. A job blocked for run
// reconciliation is requeued in the same transaction when no runs remain.
func (p *pass) finalizeRun(tx context.Context, run domain.Run, jobFence, runFence domain.Fence) ([]ports.Wakeup, bool, error) {
	cur, err := p.r.Store.Runs().GetRun(tx, run.WorkspaceID, run.ID)
	if err != nil {
		return nil, false, err
	}
	if cur.Status.Terminal() {
		return nil, false, nil
	}
	now := p.r.Clock.Now()
	next := cur
	next.Status, next.FinishedAt, next.FailureCategory = domain.RunAbandoned, now, reasonAbandoned
	next.Version++
	if err := p.r.Store.Runs().UpdateRun(tx, next, cur.Version, runFence); err != nil {
		return nil, false, err
	}
	if err := p.r.Store.Capacity().ReleaseSlot(tx, cur.ID); err != nil {
		return nil, false, err
	}
	if cur.JobID.IsZero() {
		return nil, false, nil
	}
	job, err := p.r.Store.Jobs().GetJob(tx, cur.WorkspaceID, cur.JobID)
	if err != nil {
		return nil, false, err
	}
	if !cur.SubtaskID.IsZero() {
		task, err := p.r.Store.Subtasks().GetSubtask(tx, cur.WorkspaceID, cur.SubtaskID)
		if err != nil {
			return nil, false, err
		}
		// Only the attempt that still owns the task returns it.
		if task.State == domain.TaskRunning && task.Attempts == cur.Attempt {
			to, reason := domain.TaskPending, reasonTaskRetry
			if job.CancellationPending() {
				to, reason = domain.TaskCancelled, reasonCancelled
			}
			version := task.Version
			if err := task.Transition(to, now, reason); err != nil {
				return nil, false, err
			}
			if err := p.r.Store.Subtasks().UpdateSubtask(tx, task, version, jobFence); err != nil {
				return nil, false, err
			}
		}
	}
	if job.State == domain.JobBlocked && job.HoldReason == ReasonRunReconciliation {
		return p.requeueInTx(tx, job, jobFence)
	}
	w, ok := jobWakeup(job)
	if !ok {
		return nil, false, nil
	}
	return []ports.Wakeup{w}, false, p.r.Queue.Enqueue(tx, w)
}
