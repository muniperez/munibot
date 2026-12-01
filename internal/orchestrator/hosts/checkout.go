package hosts

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/validate"
	"github.com/muniperez/munibot/internal/ports"
)

var _ validate.Checkout = (*Hosts)(nil)

// checkout creates a fresh checkout of the stage's pinned commit attributed
// to owner, on a branch "munibot/<kind>/<job>/<run>".
func (h *Hosts) checkout(ctx context.Context, s stage, repo domain.Repository, owner ports.ResourceOwner, kind string) (ports.Worktree, error) {
	sha := s.sha(s.job)
	tree, err := h.d.Worktrees.CreateWorktree(h.guard(ctx, s), ports.WorktreeSpec{
		Owner: owner, Repository: repo, StartSHA: sha,
		Branch: "munibot/" + kind + "/" + owner.JobID.String() + "/" + owner.RunID.String(),
	})
	if err != nil {
		return ports.Worktree{}, fmt.Errorf("create %s checkout: %w", kind, err)
	}
	if tree.Owner != owner || tree.HeadSHA != sha || !filepath.IsAbs(tree.Path) {
		err := precondition("checkout_mismatch", "checkout attribution or revision did not match intent")
		if tree.Path != "" {
			clean, cancel := h.cleanupContext(ctx)
			defer cancel()
			if rmErr := h.d.Worktrees.RemoveWorktree(clean, tree.Path, true); rmErr != nil && !errors.Is(rmErr, domain.ErrNotFound) {
				err = errors.Join(err, fmt.Errorf("%w: remove mismatched checkout: %w", errCleanup, rmErr))
			}
		}
		return ports.Worktree{}, err
	}
	return tree, nil
}

// Open implements validate.Checkout. It creates a fresh writable checkout of
// the job's exact candidate for one check, attributed to a new resource ID
// that has no run record, so recovery retires it by the job's state. Check
// outputs are disposable: cleanup force-removes the checkout and must be
// called only after the check sandbox is confirmed stopped.
func (h *Hosts) Open(ctx context.Context, run validate.CheckRun) (ports.Worktree, func(context.Context) error, error) {
	s := stage{job: run.Job, fence: run.Fence, state: domain.JobValidating, sha: headSHA}
	if run.Project.ID != run.Job.ProjectID || run.Project.WorkspaceID != run.Job.WorkspaceID {
		return ports.Worktree{}, nil, precondition("checkout_target_mismatch", "check project does not belong to the job")
	}
	if err := h.verify(ctx, s); err != nil {
		return ports.Worktree{}, nil, err
	}
	owner := ports.ResourceOwner{WorkspaceID: run.Job.WorkspaceID, JobID: run.Job.ID, RunID: ports.NewID[domain.RunID](h.d.IDs)}
	tree, err := h.checkout(ctx, s, run.Project.Repository, owner, "check")
	if err != nil {
		return ports.Worktree{}, nil, err
	}
	cleanup := func(ctx context.Context) error {
		if err := h.d.Worktrees.RemoveWorktree(ctx, tree.Path, true); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("remove check checkout: %w", err)
		}
		return nil
	}
	return tree, cleanup, nil
}

// CheckSandbox wraps the validation check sandbox manager so check sandbox
// creations are registered with [Hosts.ConfirmStopped]: while one is in
// flight the job's stop is not confirmed, and a creation for a job whose
// cancellation is already durable is refused. Pass the result as
// validate.SandboxChecks.Sandbox.
func (h *Hosts) CheckSandbox(inner validate.CheckSandbox) validate.CheckSandbox {
	return checkSandbox{CheckSandbox: inner, h: h}
}

type checkSandbox struct {
	validate.CheckSandbox
	h *Hosts
}

func (c checkSandbox) CreateSandbox(ctx context.Context, spec ports.SandboxSpec) (ports.Sandbox, error) {
	o := spec.Owner
	if o.WorkspaceID.IsZero() || o.JobID.IsZero() {
		return ports.Sandbox{}, precondition("sandbox_unattributed", "check sandbox must be attributed to a job")
	}
	// Register before the durable check, so a cancellation committed after
	// the check finds this launch in flight.
	end, err := c.h.beginLaunch(ctx, o)
	if err != nil {
		return ports.Sandbox{}, fmt.Errorf("record launch intent: %w", err)
	}
	settled := false
	defer func() { end(settled) }()
	job, err := c.h.d.Store.Jobs().GetJob(ctx, o.WorkspaceID, o.JobID)
	if err != nil {
		return ports.Sandbox{}, fmt.Errorf("reload job: %w", err)
	}
	if job.CancellationPending() {
		settled = true
		return ports.Sandbox{}, precondition("cancellation_pending", "cancelled work cannot start a check sandbox")
	}
	box, err := c.CheckSandbox.CreateSandbox(ctx, spec)
	settled = err == nil
	return box, err
}
