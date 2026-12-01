package hosts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/pipeline"
	"github.com/muniperez/munibot/internal/orchestrator/planner"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

var _ pipeline.PlanningHost = (*Hosts)(nil)

// maxGuidanceBytes bounds the repository guidance given to the planner.
const maxGuidanceBytes = 32 << 10

// Route implements pipeline.PlanningHost by delegating to the Router.
func (h *Hosts) Route(ctx context.Context, j domain.Job, p domain.Project) (planner.Route, error) {
	if h.d.Router == nil {
		return planner.Route{}, precondition("planner_unconfigured", "no planning router is configured")
	}
	return h.d.Router.Route(ctx, j, p)
}

// Plan implements pipeline.PlanningHost. It hosts one planning cycle (an
// answer plus at most one correction) on a read-only checkout of the job's
// pinned base, with each planner session in its own sandbox and durable
// planner run. When no work slot is free it returns a *pipeline.Hold.
// Result.CleanupUncertain is set when any session's resources could not be
// confirmed released; those runs stay open for recovery.
func (h *Hosts) Plan(ctx context.Context, f domain.Fence, in planner.Input) (planner.Result, error) {
	if h.d.Router == nil {
		return planner.Result{}, precondition("planner_unconfigured", "no planning router is configured")
	}
	s := stage{job: in.Job, fence: f, state: domain.JobPlanning, sha: baseSHA}
	if in.Project.ID != in.Job.ProjectID || in.Project.WorkspaceID != in.Job.WorkspaceID {
		return planner.Result{}, precondition("planning_target_mismatch", "planning project does not belong to the job")
	}
	if err := h.verify(ctx, s); err != nil {
		return planner.Result{}, err
	}
	attempt, err := h.nextAttempt(ctx, in.Job, domain.RunPlanner)
	if err != nil {
		return planner.Result{}, err
	}
	route := domain.WorkerRoute{
		Provider: string(in.Route.Provider), Transport: string(in.Route.Transport), Model: in.Route.Model,
		AccountRef: string(in.Route.CredentialRef),
	}
	policy := workers.PolicyContext{
		Role: workers.RoleManager, ApprovalMode: workers.ApprovalMode(approval(in.Job)), RequirePermissionMediation: in.Route.RequirePermissionMediation,
	}
	sel, err := h.d.Router.SelectPinned(ctx, route, policy)
	if err != nil {
		return planner.Result{}, fmt.Errorf("select pinned planning route: %w", err)
	}
	if selectedRoute(sel) != route {
		return planner.Result{}, precondition("planning_route_mismatch", "selection does not match the planning route")
	}

	w := &planWorker{h: h, stage: s, sel: sel, next: attempt}
	first := h.newRun(in.Job, domain.RunPlanner, attempt, sel)
	if err := h.claim(ctx, s, first); err != nil {
		return planner.Result{}, err
	}
	w.pending = &session{h: h, stage: s, run: first, ctx: ctx}
	w.sessions = append(w.sessions, w.pending)
	defer func() {
		if r := recover(); r != nil {
			_ = w.close(ctx, fmt.Errorf("planning panicked: %v", r))
			panic(r)
		}
	}()

	var res planner.Result
	var planErr error
	// The planner validates plans against this host-only checkout; no
	// sandbox mounts it. It has no run record, so recovery retires it by
	// the job's state.
	w.repo = in.Project.Repository
	shared := ports.ResourceOwner{WorkspaceID: in.Job.WorkspaceID, JobID: in.Job.ID, RunID: ports.NewID[domain.RunID](h.d.IDs)}
	w.tree, planErr = h.checkout(ctx, s, w.repo, shared, "plan")
	if planErr == nil {
		in.Checkout = w.tree.Path
		in.PriorAttempts = attempt - 1
		in.Limits = h.o.SessionLimits
		in.Guidance = readGuidance(w.tree.Path)
		if h.d.Eligible != nil {
			in.EligibleProviders, planErr = h.d.Eligible(ctx, in.Job, in.Project)
		}
	}
	if planErr == nil {
		res, planErr = (&planner.Planner{Worker: w, Clock: h.d.Clock, Logger: h.d.Logger}).Plan(ctx, in)
	}
	if err := w.close(ctx, planErr); err != nil {
		res.CleanupUncertain = true
	}
	return res, planErr
}

func approval(j domain.Job) domain.ApprovalPolicy {
	if j.Policy.Approval == "" {
		return domain.DefaultApprovalPolicy
	}
	return j.Policy.Approval
}

// readGuidance returns the repository's AGENTS.md if it is a regular file,
// truncated to maxGuidanceBytes. Guidance is optional and untrusted.
func readGuidance(root string) string {
	name := filepath.Join(root, "AGENTS.md")
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxGuidanceBytes))
	if err != nil {
		return ""
	}
	return string(b)
}

// planWorker is the worker the planner drives. Each Start claims the next
// durable planner run (the first is claimed before any checkout exists),
// creates the run's own read-only checkout and sandbox, and starts the
// selected worker bound to it. Closing a session finalizes its run and
// removes its checkout, so recovery can retire each attempt independently.
type planWorker struct {
	h     *Hosts
	stage stage
	sel   workers.Selection
	repo  domain.Repository
	// tree is the host-only checkout the planner validates against.
	tree ports.Worktree

	mu       sync.Mutex
	next     int
	pending  *session
	sessions []*session
	failed   error
}

var _ workers.Worker = (*planWorker)(nil)

func (w *planWorker) ID() workers.ProviderID { return w.sel.Provider }

func (w *planWorker) Capabilities(context.Context) (workers.Capabilities, error) {
	return w.sel.Capabilities, nil
}

func (w *planWorker) Resume(context.Context, workers.ResumeRequest) (workers.Session, error) {
	return nil, &workers.Error{Kind: workers.ErrResumeUnsupported, Provider: w.sel.Provider, Diagnostic: "planner sessions are never resumed"}
}

func (w *planWorker) Start(ctx context.Context, req workers.StartRequest) (workers.Session, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failed != nil {
		return nil, fmt.Errorf("an earlier planner attempt was not cleaned up: %w", w.failed)
	}
	s := w.pending
	w.pending = nil
	if s == nil {
		run := w.h.newRun(w.stage.job, domain.RunPlanner, w.next, w.sel)
		if err := w.h.claim(ctx, w.stage, run); err != nil {
			return nil, err
		}
		s = &session{h: w.h, stage: w.stage, run: run, ctx: ctx}
		w.sessions = append(w.sessions, s)
	}
	s.ctx = ctx
	w.next++
	sess, err := w.start(s, req)
	if err != nil {
		s.startErr = err
		clean, cancel := w.h.cleanupContext(ctx)
		defer cancel()
		if cleanErr := s.finalize(clean); cleanErr != nil {
			w.failed = cleanErr
			err = errors.Join(err, cleanErr)
		}
		return nil, err
	}
	return &planSession{hostedSession: sess, w: w, s: s}, nil
}

func (w *planWorker) start(s *session, req workers.StartRequest) (*hostedSession, error) {
	want := fmt.Sprintf("%s:plan:%d", w.stage.job.ID, s.run.Attempt)
	if string(req.AttemptID) != want || req.WorkingDir != w.tree.Path || req.RepositoryRevision != w.stage.job.BaseSHA ||
		req.Provider != w.sel.Provider || req.Transport != w.sel.Transport || req.Model != w.sel.Model ||
		req.CredentialRef != w.sel.Capabilities.CredentialRef {
		return nil, precondition("planner_request_mismatch", "planner request does not match the claimed attempt")
	}
	tree, err := w.h.checkout(s.ctx, s.stage, w.repo, s.owner(), "plan")
	if err != nil {
		return nil, err
	}
	s.tree, s.treeOwned = tree, true
	if err := s.sandbox(w.sel); err != nil {
		return nil, err
	}
	return s.start(w.sel, req)
}

// close finalizes every attempt, including a claimed attempt that never
// started, then removes the host-only planning checkout, which no sandbox
// mounts.
func (w *planWorker) close(ctx context.Context, planErr error) error {
	clean, cancel := w.h.cleanupContext(ctx)
	defer cancel()
	w.mu.Lock()
	defer w.mu.Unlock()
	var errs []error
	for _, s := range w.sessions {
		if s.hosted == nil && s.startErr == nil {
			s.startErr = planErr
			if s.startErr == nil {
				s.startErr = precondition("planner_attempt_unused", "planner attempt was not started")
			}
		}
		if err := s.finalize(clean); err != nil {
			errs = append(errs, err)
		}
	}
	if w.tree.Path != "" {
		if err := w.h.d.Worktrees.RemoveWorktree(clean, w.tree.Path, false); err != nil && !errors.Is(err, domain.ErrNotFound) {
			errs = append(errs, fmt.Errorf("%w: remove planning checkout: %w", errCleanup, err))
		}
	}
	return errors.Join(errs...)
}

// planSession finalizes its attempt when the planner closes it.
type planSession struct {
	*hostedSession
	w *planWorker
	s *session
}

func (p *planSession) Close() error {
	clean, cancel := p.w.h.cleanupContext(p.s.ctx)
	defer cancel()
	if err := p.s.finalize(clean); err != nil {
		p.w.mu.Lock()
		p.w.failed = err
		p.w.mu.Unlock()
		return err
	}
	return nil
}
