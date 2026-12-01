package hosts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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
		Role: workers.RoleManager, ApprovalMode: workers.ApprovalMode(approval(in.Job)), RequirePermissionMediation: true,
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
	// The first run owns the planning checkout for the whole cycle, so
	// recovery retires it with that run.
	w.owner = &session{h: h, stage: s, run: first, ctx: ctx}
	w.pending = w.owner
	w.sessions = append(w.sessions, w.owner)
	defer func() {
		if r := recover(); r != nil {
			_ = w.close(ctx, fmt.Errorf("planning panicked: %v", r))
			panic(r)
		}
	}()

	var res planner.Result
	var planErr error
	w.tree, planErr = h.checkout(ctx, s, in.Project.Repository, w.owner.owner(), "plan")
	if planErr == nil {
		w.owner.tree, w.owner.treeOwned = w.tree, true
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
// durable planner run (the first is claimed before the checkout exists and
// owns it), creates its sandbox and starts the selected worker bound to it.
// Closing a session finalizes its run, except the owner's: its sandbox and
// slot are released, and the run is finalized with the checkout's removal
// when the cycle ends.
type planWorker struct {
	h     *Hosts
	stage stage
	sel   workers.Selection
	tree  ports.Worktree
	owner *session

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
	if s != w.owner {
		s.tree = w.tree
	}
	sess, err := w.start(s, req)
	if err != nil {
		s.startErr = err
		clean, cancel := w.h.cleanupContext(ctx)
		defer cancel()
		if cleanErr := w.end(clean, s); cleanErr != nil {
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
	if err := s.sandbox(w.sel); err != nil {
		return nil, err
	}
	return s.start(w.sel, req)
}

// end ends one attempt. The owner's run keeps the checkout, so only its
// sandbox and work slot are released, freeing the slot for a correction.
func (w *planWorker) end(ctx context.Context, s *session) error {
	if s != w.owner {
		return s.finalize(ctx)
	}
	if err := s.releaseSandbox(ctx); err != nil {
		return err
	}
	if err := w.h.d.Store.Capacity().ReleaseSlot(ctx, s.run.ID); err != nil {
		return fmt.Errorf("%w: release planner slot: %w", errCleanup, err)
	}
	return nil
}

// close finalizes every attempt, including a claimed attempt that never
// started. The owner is finalized last, removing the planning checkout,
// and only once every other attempt's sandbox is confirmed gone.
func (w *planWorker) close(ctx context.Context, planErr error) error {
	clean, cancel := w.h.cleanupContext(ctx)
	defer cancel()
	w.mu.Lock()
	defer w.mu.Unlock()
	var errs []error
	for _, s := range slices.Backward(w.sessions) {
		if s.hosted == nil && s.startErr == nil {
			s.startErr = planErr
			if s.startErr == nil {
				s.startErr = precondition("planner_attempt_unused", "planner attempt was not started")
			}
		}
		if s == w.owner && len(errs) > 0 {
			// Keep the checkout and its run for recovery while another
			// sandbox may still mount it.
			w.h.d.Logger.Warn("planning checkout left for recovery", "run_id", s.run.ID.String())
			break
		}
		if err := s.finalize(clean); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// planSession ends its attempt when the planner closes it.
type planSession struct {
	*hostedSession
	w *planWorker
	s *session
}

func (p *planSession) Close() error {
	clean, cancel := p.w.h.cleanupContext(p.s.ctx)
	defer cancel()
	p.w.mu.Lock()
	defer p.w.mu.Unlock()
	if err := p.w.end(clean, p.s); err != nil {
		p.w.failed = err
		return err
	}
	return nil
}
