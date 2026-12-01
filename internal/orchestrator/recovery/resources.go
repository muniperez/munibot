package recovery

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// activity classifies the records a resource is attributed to.
type activity int

const (
	// keep: unattributed, unrecorded, or still active. Never touched.
	keep activity = iota
	// inactive: attributed to terminal records; finished is when they ended.
	inactive
)

// attribution resolves owner against durable records. A resource is
// inactive only when its run record (if named) is terminal and, when
// requireJobTerminal is set or no run is named, its job record is terminal.
func (p *pass) attribution(ctx context.Context, owner ports.ResourceOwner, requireJobTerminal bool) (activity, time.Time, error) {
	if owner.WorkspaceID.IsZero() || (owner.RunID.IsZero() && owner.JobID.IsZero()) {
		return keep, time.Time{}, nil
	}
	var finished time.Time
	if !owner.RunID.IsZero() {
		run, err := p.r.Store.Runs().GetRun(ctx, owner.WorkspaceID, owner.RunID)
		switch {
		case isNotFound(err) && chatOwned(owner):
			// A chat sandbox is created only after its run is recorded, so
			// one without a run record is an orphan.
			return inactive, time.Time{}, nil
		case isNotFound(err):
			// The run record may never have been written (e.g. a check
			// sandbox); fall back to the job.
			requireJobTerminal = true
		case err != nil:
			return keep, time.Time{}, fmt.Errorf("load attributed run: %w", err)
		case run.JobID != owner.JobID || !run.Status.Terminal():
			return keep, time.Time{}, nil
		default:
			finished = run.FinishedAt
		}
	}
	if requireJobTerminal || owner.RunID.IsZero() {
		if owner.JobID.IsZero() {
			return keep, time.Time{}, nil
		}
		job, err := p.r.Store.Jobs().GetJob(ctx, owner.WorkspaceID, owner.JobID)
		if isNotFound(err) {
			return keep, time.Time{}, nil
		}
		if err != nil {
			return keep, time.Time{}, fmt.Errorf("load attributed job: %w", err)
		}
		if !job.State.Terminal() {
			return keep, time.Time{}, nil
		}
		if job.UpdatedAt.After(finished) {
			finished = job.UpdatedAt
		}
	}
	return inactive, finished, nil
}

// chatOwned reports whether owner attributes a chat turn's sandbox, which
// belongs to a chat run and no job.
func chatOwned(owner ports.ResourceOwner) bool {
	return owner.JobID.IsZero() && owner.SubtaskID.IsZero() && !owner.RunID.IsZero()
}

func (p *pass) retained(finished time.Time) bool {
	return p.r.Clock.Now().Before(finished.Add(p.r.opts.Retention))
}

// sandboxes stops sandboxes of terminal records and removes them after the
// retention period. Chat sandboxes of terminal or missing chat runs are
// removed at once. Active, unattributed, and other unrecorded sandboxes are
// kept.
func (p *pass) sandboxes(ctx context.Context, boxes []ports.Sandbox) error {
	var errs []error
	for _, b := range boxes {
		state, finished, err := p.attribution(ctx, b.Owner, false)
		if err != nil {
			errs = append(errs, fmt.Errorf("sandbox %s: %w", b.ID, err))
			continue
		}
		if state == keep {
			p.rep.ResourcesKept++
			continue
		}
		// Nothing may keep running for a finished record.
		if err := p.r.Sandboxes.StopSandbox(ctx, b.ID, p.r.opts.StopGrace); err != nil {
			errs = append(errs, fmt.Errorf("stop inactive sandbox %s: %w", b.ID, err))
			continue
		}
		p.rep.SandboxesStopped++
		// A chat sandbox mounts no repository and holds no evidence, so it
		// is removed as soon as it is stopped.
		if !chatOwned(b.Owner) && p.retained(finished) {
			p.rep.ResourcesKept++
			continue
		}
		if err := p.r.Sandboxes.RemoveSandbox(ctx, b.ID); err != nil && !isNotFound(err) {
			errs = append(errs, fmt.Errorf("remove inactive sandbox %s: %w", b.ID, err))
			continue
		}
		p.rep.SandboxesRemoved++
		p.r.Logger.Info("orphaned sandbox removed", "workspace", b.Owner.WorkspaceID.String(),
			"job", b.Owner.JobID.String(), "run", b.Owner.RunID.String())
	}
	return errors.Join(errs...)
}

// worktrees removes worktrees of terminal jobs after the retention period,
// preserving changes first when configured. Removal is never forced: a
// worktree with unpreserved changes is kept. Checkouts of abandoned
// attempts of active jobs are retired by [pass.retireWorktrees].
func (p *pass) worktrees(ctx context.Context, boxes []ports.Sandbox) error {
	trees, err := p.r.Worktrees.ListWorktrees(ctx)
	if err != nil {
		return fmt.Errorf("list worktrees: %w", err)
	}
	var errs []error
	for _, t := range trees {
		if t.Owner.JobID.IsZero() {
			p.rep.ResourcesKept++
			continue
		}
		state, finished, err := p.attribution(ctx, t.Owner, true)
		if err != nil {
			errs = append(errs, fmt.Errorf("worktree %s: %w", t.Path, err))
			continue
		}
		if state == keep || p.retained(finished) || mounted(t.Owner, boxes) {
			p.rep.ResourcesKept++
			continue
		}
		if p.r.Preserver != nil {
			if _, err := p.r.Preserver.PreserveChanges(ctx, t.Path); err != nil && !isNotFound(err) {
				p.rep.ResourcesKept++
				errs = append(errs, fmt.Errorf("preserve worktree %s: %w", t.Path, err))
				continue
			}
		}
		err = p.r.Worktrees.RemoveWorktree(ctx, t.Path, false)
		switch {
		case errors.Is(err, domain.ErrFailedPrecondition):
			p.rep.ResourcesKept++
			p.r.Logger.Warn("orphaned worktree kept: unpreserved changes", "path", t.Path)
		case err != nil && !isNotFound(err):
			errs = append(errs, fmt.Errorf("remove worktree %s: %w", t.Path, err))
		default:
			p.rep.WorktreesRemoved++
			p.r.Logger.Info("orphaned worktree removed", "workspace", t.Owner.WorkspaceID.String(),
				"job", t.Owner.JobID.String(), "run", t.Owner.RunID.String())
		}
	}
	return errors.Join(errs...)
}

// mounted reports whether a sandbox that may mount the worktree still exists.
func mounted(owner ports.ResourceOwner, boxes []ports.Sandbox) bool {
	for _, b := range boxes {
		if b.Owner.WorkspaceID == owner.WorkspaceID && b.Owner.JobID == owner.JobID &&
			(owner.RunID.IsZero() || b.Owner.RunID.IsZero() || b.Owner.RunID == owner.RunID) {
			return true
		}
	}
	return false
}
