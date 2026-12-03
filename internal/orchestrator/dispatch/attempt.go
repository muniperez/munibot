package dispatch

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/sandbox/launchguard"
	"github.com/muniperez/munibot/internal/workers"
)

type disposition struct {
	run  domain.RunStatus
	task domain.TaskState
	code string
}

func (d *Dispatcher) execute(j *jobRun, a attempt) error {
	ctx, release := d.keepLease(j.workers, a.lease)
	defer release()
	owner := ports.ResourceOwner{
		WorkspaceID: a.job.WorkspaceID, JobID: a.job.ID, SubtaskID: a.task.ID, RunID: a.run.ID,
	}
	var sandbox ports.Sandbox
	var session workers.Session
	var events <-chan workers.Event
	var sandboxAttempted bool
	var fin *finalizer
	log := d.Logger.With("job", a.job.ID.String(), "task", a.task.ID.String(), "run", a.run.ID.String(), "attempt", a.run.Attempt)
	log.Info("task attempt claimed", "provider", a.run.Selected.Provider, "transport", a.run.Selected.Transport)
	startErr := func() error {
		if err := d.authorize(ctx, j, &a, false); err != nil {
			return err
		}
		if err := d.ensureJobBranch(ctx, a); err != nil {
			return err
		}
		if err := d.authorize(ctx, j, &a, false); err != nil {
			return err
		}
		if err := d.prepareRetry(ctx, a); err != nil {
			return err
		}
		if err := d.authorize(ctx, j, &a, false); err != nil {
			return err
		}
		treeCtx := launchguard.WithCheck(ctx, func(ctx context.Context) error {
			return d.authorize(ctx, j, &a, false)
		})
		tree, err := d.Worktrees.CreateWorktree(treeCtx, ports.WorktreeSpec{
			Owner: owner, Repository: a.project.Repository, Branch: a.run.Branch, StartSHA: a.task.ParentSHA,
		})
		if err != nil {
			return fmt.Errorf("create task worktree: %w", err)
		}
		if tree.Owner != owner || tree.Branch != a.run.Branch || tree.HeadSHA != a.task.ParentSHA || !filepath.IsAbs(tree.Path) {
			return configError("task worktree attribution or revision did not match intent")
		}
		if err := d.updateRun(ctx, &a, func(r *domain.Run) { r.WorktreePath = tree.Path }); err != nil {
			return err
		}
		if err := d.authorize(ctx, j, &a, true); err != nil {
			return err
		}
		spec := a.route.Sandbox
		spec.Owner, spec.WorktreePath, spec.ReadOnly = owner, tree.Path, false
		spec.Provider, spec.CredentialRef = a.run.Selected.Provider, a.run.Selected.AccountRef
		sandboxAttempted = true
		sandboxCtx := launchguard.WithCheck(ctx, func(ctx context.Context) error {
			return d.authorize(ctx, j, &a, true)
		})
		sandbox, err = d.Sandboxes.CreateSandbox(sandboxCtx, spec)
		if err != nil {
			return fmt.Errorf("create task sandbox: %w", err)
		}
		if sandbox.ID == "" || sandbox.Owner != owner {
			return configError("task sandbox attribution did not match intent")
		}
		if err := d.updateRun(ctx, &a, func(r *domain.Run) { r.SandboxID = sandbox.ID }); err != nil {
			return err
		}
		w, err := d.Routing.Bind(ctx, a.chosen, sandbox)
		if err != nil {
			return fmt.Errorf("bind worker to sandbox: %w", err)
		}
		if w == nil || w.ID() != a.chosen.Provider {
			return configError("sandbox binding did not return the selected worker")
		}
		req := workers.StartRequest{
			Provider: a.chosen.Provider, Transport: a.chosen.Transport, Model: a.chosen.Model,
			WorkspaceID: workers.WorkspaceID(a.job.WorkspaceID.String()), TaskID: workers.TaskID(a.task.ID.String()),
			AttemptID: workers.AttemptID(a.run.ID.String()), WorkingDir: a.route.WorkingDir,
			RepositoryScope: a.task.Spec.OwnedPaths, RepositoryRevision: a.task.ParentSHA,
			Prompt: implementerPrompt(a.task.Spec.Instructions), AcceptanceCriteria: a.task.Spec.Acceptance,
			EnvAllowlist: a.route.EnvAllowlist, Limits: a.route.Limits,
			CredentialRef: a.route.Selection.CredentialRef, Policy: a.route.Selection.Policy,
		}
		fin = newFinalizer(d, sandbox, a.route.WorkingDir, a.run.Branch, a.task.Spec.Title)
		req.Finalize = fin.run
		if err := req.Validate(); err != nil {
			return err
		}
		if err := d.authorize(ctx, j, &a, true); err != nil {
			return err
		}
		session, err = w.Start(ctx, req)
		if session != nil {
			events = session.Events()
		}
		if err != nil {
			return fmt.Errorf("start task worker: %w", err)
		}
		if session == nil || events == nil || session.ID() == "" {
			return configError("selected worker returned no session")
		}
		return d.updateRun(ctx, &a, func(r *domain.Run) {
			r.Status = domain.RunRunning
			if a.chosen.Capabilities.Features[workers.FeatureResume] == workers.Supported {
				r.SessionRef = string(session.ID())
			}
		})
	}()

	var success bool
	if startErr == nil {
		success, startErr = d.consume(ctx, j, &a, session, events)
	} else if errors.Is(startErr, workers.ErrQuotaExhausted) && ctx.Err() == nil && a.run.LastEventSeq == 0 {
		if err := d.persistEvent(ctx, &a, workers.Event{Kind: workers.EventQuota, Sequence: 1}, nil); err != nil {
			startErr = fmt.Errorf("persist startup quota: %w", err)
		}
	}
	// Adapters whose teardown stops the sandbox finalize through the hook;
	// otherwise the sandbox is still running here.
	var finalizeErr error
	if fin != nil && (success || fin.started.Load()) {
		finalizeErr = fin.run(ctx)
	}
	cleanup, cancel := d.cleanupContext(ctx)
	defer cancel()
	if finalizeErr != nil && ctx.Err() != nil {
		// Cancelled mid-finalize: wait at most the stop grace, within the
		// cleanup deadline, so stopping the sandbox keeps its budget.
		grace, cancelGrace := context.WithTimeout(cleanup, d.opts.StopGrace)
		finalizeErr = fin.wait(grace)
		cancelGrace()
	}
	if err := d.stopAttempt(cleanup, owner, sandbox, sandboxAttempted, session, events, !success); err != nil {
		log.Warn("task stop requires reconciliation")
		return err
	}
	// A fenced-out worker can stop its own process but cannot finalize (or
	// release a durable slot). Recovery will settle the abandoned attempt.
	if errors.Is(startErr, errLeaseLost) || errors.Is(startErr, errCleanup) {
		return startErr
	}
	if ctx.Err() != nil && !errors.Is(context.Cause(ctx), errStop) {
		return context.Cause(ctx)
	}
	if errors.Is(startErr, errStop) || errors.Is(context.Cause(ctx), errStop) {
		log.Info("task stopped locally", "provider_stop_verified", false)
		return d.finish(j.ctx, j, &a, disposition{domain.RunCancelled, domain.TaskCancelled, "dispatch_stopped"}, "")
	}
	if finalizeErr != nil && !errors.Is(startErr, errDurability) {
		return d.finish(j.ctx, j, &a, disposition{domain.RunFailed, domain.TaskFailed, "task_finalize_failed"}, "")
	}
	if startErr != nil {
		if errors.Is(startErr, errDurability) {
			return startErr
		}
		if errors.Is(startErr, errQuotaCheck) {
			return d.finish(j.ctx, j, &a, disposition{domain.RunIncomplete, domain.TaskPending, "quota_check_unavailable"}, "")
		}
		return d.finish(j.ctx, j, &a, classify(startErr, a.retries), "")
	}
	if !success {
		return d.finish(j.ctx, j, &a, disposition{domain.RunFailed, domain.TaskFailed, "worker_result_missing"}, "")
	}
	result, err := d.Worktrees.ResolveRef(j.ctx, a.project.Repository, a.run.Branch)
	if err != nil || !commitSHA(result) {
		return d.finish(j.ctx, j, &a, disposition{domain.RunFailed, domain.TaskFailed, "task_commit_unavailable"}, "")
	}
	return d.finish(j.ctx, j, &a, disposition{domain.RunSucceeded, domain.TaskSucceeded, ""}, result)
}

func (d *Dispatcher) authorize(ctx context.Context, j *jobRun, a *attempt, start bool) error {
	for range 4 {
		err := d.Store.InTx(ctx, func(tx context.Context) error {
			job, err := d.Store.Jobs().GetJob(tx, a.job.WorkspaceID, a.job.ID)
			if err != nil {
				return err
			}
			if job.State != domain.JobRunning || job.CancellationPending() {
				return errStop
			}
			if err := d.claimEffect(tx, job, j.lease); err != nil {
				return err
			}
			if err := d.renew(tx, a.lease); err != nil {
				return err
			}
			if start {
				hold, err := d.Signals.Hold(tx, a.run.Ownership, a.run.Selected)
				if err != nil {
					return fmt.Errorf("%w: %w", errQuotaCheck, err)
				}
				if hold.Active {
					return errReportedLimit
				}
			}
			return nil
		})
		if versionConflict(err) {
			continue
		}
		switch {
		case err == nil, errors.Is(err, errStop), errors.Is(err, errLeaseLost), errors.Is(err, errReportedLimit), errors.Is(err, errQuotaCheck):
			return err
		case domain.CodeOf(err) == "lease_lost":
			return fmt.Errorf("%w: %w", errLeaseLost, err)
		default:
			return fmt.Errorf("%w: authorize worker effect: %w", errDurability, err)
		}
	}
	return fmt.Errorf("%w: concurrent job changes", errDurability)
}

func (d *Dispatcher) ensureJobBranch(ctx context.Context, a attempt) error {
	ref := "refs/heads/munibot/job/" + a.job.ID.String()
	head := jobHead(a.job)
	repo := a.project.Repository
	resolved, err := d.Worktrees.ResolveRef(ctx, repo, ref)
	if errors.Is(err, domain.ErrNotFound) && head == a.job.BaseSHA {
		err = d.Worktrees.UpdateRef(ctx, repo, ref, "", head)
		if err == nil {
			return nil
		}
		if errors.Is(err, domain.ErrConflict) {
			resolved, err = d.Worktrees.ResolveRef(ctx, repo, ref)
		}
	}
	if err != nil {
		return fmt.Errorf("resolve job branch: %w", err)
	}
	if resolved != head {
		return configError("job branch does not match the durable checkpoint")
	}
	return nil
}

func (d *Dispatcher) prepareRetry(ctx context.Context, a attempt) error {
	if a.prior.ID.IsZero() {
		return nil
	}
	repo := a.project.Repository
	if d.Retry != nil {
		if err := d.Retry.Prepare(ctx, repo, a.prior, a.task.ParentSHA); err != nil {
			return fmt.Errorf("%w: prepare worktree retry: %w", errCleanup, err)
		}
		return nil
	}
	sha, err := d.Worktrees.ResolveRef(ctx, repo, a.run.Branch)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("%w: verify retry task ref: %w", errCleanup, err)
	}
	move := err == nil && sha != a.task.ParentSHA
	if move && (sha != a.prior.CheckpointSHA || sha != a.previousParent) {
		return fmt.Errorf("%w: retry would replace an attempt checkpoint without preservation", errCleanup)
	}
	if a.prior.WorktreePath != "" {
		if err := d.Worktrees.RemoveWorktree(ctx, a.prior.WorktreePath, false); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("%w: retire clean previous worktree: %w", errCleanup, err)
		}
	}
	if move {
		if err := d.Worktrees.UpdateRef(ctx, repo, a.run.Branch, sha, a.task.ParentSHA); err != nil {
			return fmt.Errorf("%w: move clean retry worktree to current head: %w", errCleanup, err)
		}
	}
	return nil
}

var errDurability = errors.New("attempt state could not be persisted")

func (d *Dispatcher) updateRun(ctx context.Context, a *attempt, mutate func(*domain.Run)) error {
	r := a.run
	mutate(&r)
	r.Version++
	if err := d.Store.Runs().UpdateRun(ctx, r, a.run.Version, a.lease.Fence()); err != nil {
		return fmt.Errorf("%w: update attempt: %w", errDurability, err)
	}
	a.run = r
	return nil
}

func (d *Dispatcher) stopAttempt(ctx context.Context, owner ports.ResourceOwner, s ports.Sandbox, attempted bool, session workers.Session, events <-chan workers.Event, cancelSession bool) error {
	var adapterDone chan struct{}
	var cleanupUncertain bool
	if session != nil {
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			if events == nil {
				return
			}
			for {
				select {
				case <-ctx.Done():
					return
				case event, ok := <-events:
					if !ok {
						return
					}
					if event.Kind == workers.EventSessionFinished && event.Result != nil && event.Result.CleanupUncertain {
						cleanupUncertain = true
					}
				}
			}
		}()
		adapterDone = make(chan struct{})
		go func() {
			defer close(adapterDone)
			if cancelSession {
				_ = session.Cancel(ctx, workers.CancelRequested)
			}
			<-drained
			if err := session.Close(); err != nil {
				d.Logger.Warn("adapter session close was not confirmed")
			}
		}()
	}
	if attempted && (s.ID == "" || s.Owner != owner) {
		list, err := d.Sandboxes.ListSandboxes(ctx)
		if err != nil {
			return fmt.Errorf("%w: inspect attributed sandbox: %w", errCleanup, err)
		}
		s = ports.Sandbox{}
		for _, candidate := range list {
			if candidate.Owner == owner {
				if s.ID != "" || candidate.ID == "" {
					return fmt.Errorf("%w: ambiguous sandbox ownership", errCleanup)
				}
				s = candidate
			}
		}
	}
	if s.ID != "" {
		if err := d.Sandboxes.StopSandbox(ctx, s.ID, d.opts.StopGrace); err != nil {
			return fmt.Errorf("%w: stop task sandbox: %w", errCleanup, err)
		}
	}
	if adapterDone != nil {
		select {
		case <-adapterDone:
		case <-ctx.Done():
			return fmt.Errorf("%w: drain worker session: %w", errCleanup, ctx.Err())
		}
	}
	if s.ID != "" {
		if err := d.Sandboxes.RemoveSandbox(ctx, s.ID); err != nil {
			return fmt.Errorf("%w: remove task sandbox: %w", errCleanup, err)
		}
	}
	if cleanupUncertain {
		return fmt.Errorf("%w: worker reported uncertain cleanup", errCleanup)
	}
	return nil
}

func (d *Dispatcher) finish(ctx context.Context, j *jobRun, a *attempt, next disposition, result string) error {
	for range 4 {
		err := d.finishTx(ctx, j, a, next, result)
		if versionConflict(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("finalize stopped task attempt: %w", err)
		}
		d.Logger.Info("task attempt finalized", "run", a.run.ID.String(), "status", a.run.Status, "reason", a.run.FailureCategory)
		return nil
	}
	return fmt.Errorf("finalize stopped task attempt: %w", domain.ErrConflict)
}

func (d *Dispatcher) finishTx(ctx context.Context, j *jobRun, a *attempt, next disposition, result string) error {
	previous := a.run
	err := d.Store.InTx(ctx, func(tx context.Context) error {
		job, err := d.Store.Jobs().GetJob(tx, a.job.WorkspaceID, a.job.ID)
		if err != nil {
			return err
		}
		if job.CancellationPending() {
			next = disposition{domain.RunCancelled, domain.TaskCancelled, "cancel_requested"}
			result = ""
		}
		if err := d.claimEffect(tx, job, j.lease); err != nil {
			return err
		}
		now := d.Clock.Now()
		if err := d.updateRun(tx, a, func(r *domain.Run) {
			r.Status, r.FinishedAt, r.FailureCategory = next.run, now, next.code
			if result != "" {
				r.CheckpointSHA = result
			}
		}); err != nil {
			return err
		}
		t := a.task
		if err := t.Transition(next.task, now, next.code); err != nil {
			return err
		}
		t.ResultSHA = result
		if err := d.Store.Subtasks().UpdateSubtask(tx, t, a.task.Version, j.lease.Fence()); err != nil {
			return err
		}
		return d.Store.Capacity().ReleaseSlot(tx, a.run.ID)
	})
	if err != nil {
		a.run = previous
	}
	return err
}

func classify(err error, retries int) disposition {
	if errors.Is(err, workers.ErrQuotaExhausted) || errors.Is(err, errReportedLimit) {
		return disposition{domain.RunIncomplete, domain.TaskWaiting, "worker_limit"}
	}
	if retryable(err) {
		if retries < 2 {
			return disposition{domain.RunFailed, domain.TaskPending, "transient"}
		}
		return disposition{domain.RunFailed, domain.TaskFailed, "retry_exhausted"}
	}
	return disposition{domain.RunFailed, domain.TaskFailed, reason(err, "worker_attempt_failed")}
}

func retryable(err error) bool {
	var w *workers.Error
	return domain.IsRetryable(err) || errors.Is(err, workers.ErrNetworkFailure) || errors.Is(err, workers.ErrStartupTimeout) ||
		errors.Is(err, workers.ErrRateLimited) || (errors.As(err, &w) && w.Retryable &&
		(w.Kind == workers.ErrInternalAdapter || w.Kind == workers.ErrSessionFailed))
}

func reason(err error, fallback string) string {
	var w *workers.Error
	if errors.As(err, &w) {
		switch w.Kind {
		case workers.ErrProviderUnavailable, workers.ErrTransportUnavailable, workers.ErrAuthenticationRequired,
			workers.ErrAuthenticationRejected, workers.ErrConfigurationInvalid, workers.ErrCapabilityUnsupported,
			workers.ErrPermissionDenied, workers.ErrOutputProtocolInvalid:
			return string(w.Kind)
		}
	}
	if domain.CodeOf(err) == "dispatch_configuration" {
		return "dispatch_configuration"
	}
	return fallback
}

func commitSHA(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}
