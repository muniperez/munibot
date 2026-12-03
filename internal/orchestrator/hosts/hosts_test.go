package hosts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/pipeline"
	"github.com/muniperez/munibot/internal/orchestrator/planner"
	"github.com/muniperez/munibot/internal/orchestrator/validate"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
	"github.com/muniperez/munibot/internal/sandbox/launchguard"
	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/fake"
)

const (
	base    = "0123456789abcdef0123456789abcdef01234567"
	head    = "89abcdef0123456789abcdef0123456789abcdef"
	account = workers.CredentialRef("acct-1")
)

type fakeTrees struct {
	root    string
	mu      sync.Mutex
	trees   map[string]ports.Worktree
	created []ports.WorktreeSpec
	forced  map[string]bool
	headSHA string
	rmErr   error
}

func (f *fakeTrees) CreateWorktree(ctx context.Context, spec ports.WorktreeSpec) (ports.Worktree, error) {
	if err := launchguard.Check(ctx); err != nil {
		return ports.Worktree{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p := filepath.Join(f.root, fmt.Sprintf("tree-%d", len(f.created)))
	if err := os.MkdirAll(p, 0o755); err != nil {
		return ports.Worktree{}, err
	}
	sha := spec.StartSHA
	if f.headSHA != "" {
		sha = f.headSHA
	}
	t := ports.Worktree{Path: p, Owner: spec.Owner, Branch: spec.Branch, HeadSHA: sha}
	f.created = append(f.created, spec)
	f.trees[p] = t
	return t, nil
}

func (f *fakeTrees) RemoveWorktree(_ context.Context, path string, force bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rmErr != nil {
		return f.rmErr
	}
	if _, ok := f.trees[path]; !ok {
		return domain.Permanent(domain.KindNotFound, "not_found", "no worktree", nil)
	}
	delete(f.trees, path)
	f.forced[path] = force
	return nil
}

func (f *fakeTrees) ListWorktrees(context.Context) ([]ports.Worktree, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ports.Worktree
	for _, t := range f.trees {
		out = append(out, t)
	}
	return out, nil
}

func (f *fakeTrees) live() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.trees)
}

type fakeBoxes struct {
	mu      sync.Mutex
	specs   map[string]ports.SandboxSpec
	boxes   map[string]ports.Sandbox
	stopped map[string]bool
	stopErr error
	// createErr, when set, fails CreateSandbox after the launch guard.
	createErr error
	// creating, when set, is called after the launch guard passes, while
	// the creation is in flight.
	creating func()
	// removed, when set, is called after a sandbox is removed.
	removed func()
}

func (f *fakeBoxes) CreateSandbox(ctx context.Context, spec ports.SandboxSpec) (ports.Sandbox, error) {
	if err := launchguard.Check(ctx); err != nil {
		return ports.Sandbox{}, err
	}
	if f.creating != nil {
		f.creating()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return ports.Sandbox{}, f.createErr
	}
	b := ports.Sandbox{ID: fmt.Sprintf("box-%d", len(f.specs)), Owner: spec.Owner}
	f.specs[b.ID], f.boxes[b.ID] = spec, b
	return b, nil
}

func (f *fakeBoxes) StopSandbox(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopErr != nil {
		return f.stopErr
	}
	f.stopped[id] = true
	return nil
}

func (f *fakeBoxes) RemoveSandbox(_ context.Context, id string) error {
	f.mu.Lock()
	if !f.stopped[id] {
		f.mu.Unlock()
		return errors.New("remove before stop")
	}
	delete(f.boxes, id)
	f.mu.Unlock()
	if f.removed != nil {
		f.removed()
	}
	return nil
}

func (f *fakeBoxes) Exec(context.Context, string, ports.ExecSpec) (ports.ExecResult, error) {
	return ports.ExecResult{}, nil
}

func (f *fakeBoxes) ListSandboxes(context.Context) ([]ports.Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ports.Sandbox
	for _, b := range f.boxes {
		out = append(out, b)
	}
	return out, nil
}

func (f *fakeBoxes) live() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.boxes)
}

type fakeRouter struct{ route planner.Route }

func (r fakeRouter) Route(context.Context, domain.Job, domain.Project) (planner.Route, error) {
	return r.route, nil
}

func (r fakeRouter) SelectPinned(_ context.Context, route domain.WorkerRoute, _ workers.PolicyContext) (workers.Selection, error) {
	return selection(), nil
}

func capabilities() workers.Capabilities {
	c := fake.DefaultCapabilities(fake.Headless)
	c.CredentialRef = account
	return c
}

func selection() workers.Selection {
	return workers.Selection{
		RequestedProvider: fake.Provider, Provider: fake.Provider, Transport: fake.Headless, Model: "test-model",
		Reason: "pinned", Capabilities: capabilities(),
	}
}

// recordingWorker runs a scripted fake and records what the host sent it.
type recordingWorker struct {
	*fake.Worker
	b *fakeBinder
}

func (w recordingWorker) Start(ctx context.Context, req workers.StartRequest) (workers.Session, error) {
	w.b.mu.Lock()
	w.b.reqs = append(w.b.reqs, req)
	w.b.mu.Unlock()
	return w.Worker.Start(ctx, req)
}

func (w recordingWorker) Resume(context.Context, workers.ResumeRequest) (workers.Session, error) {
	w.b.mu.Lock()
	w.b.resumed = true
	w.b.mu.Unlock()
	return nil, errors.New("resume must not be called")
}

type fakeBinder struct {
	mu      sync.Mutex
	scripts [][]workers.Event
	bound   []ports.Sandbox
	reqs    []workers.StartRequest
	resumed bool
	// worker, when set, replaces the scripted worker.
	worker func() workers.Worker
}

func (b *fakeBinder) Bind(_ context.Context, _ workers.Selection, box ports.Sandbox) (workers.Worker, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.worker != nil {
		b.bound = append(b.bound, box)
		return b.worker(), nil
	}
	script := b.scripts[len(b.bound)]
	b.bound = append(b.bound, box)
	caps := capabilities()
	return recordingWorker{Worker: fake.New(fake.Options{Capabilities: &caps, Script: script}), b: b}, nil
}

type fixture struct {
	t       *testing.T
	ctx     context.Context
	store   *portstest.Store
	clock   *portstest.Clock
	ids     *portstest.IDs
	job     domain.Job
	project domain.Project
	request domain.Request
	fence   domain.Fence
	trees   *fakeTrees
	boxes   *fakeBoxes
	binder  *fakeBinder
	h       *Hosts
	// beforeClaim, when set, runs as each claim resolves its slot limits.
	beforeClaim func()
}

func newFixture(t *testing.T, state domain.JobState, scripts ...[]workers.Event) *fixture {
	t.Helper()
	ctx := t.Context()
	clock := portstest.NewClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	store := portstest.NewStore(clock)
	ids := &portstest.IDs{}
	own := domain.Ownership{WorkspaceID: ports.NewID[domain.WorkspaceID](ids), OwnerID: ports.NewID[domain.UserID](ids)}
	project := domain.Project{
		ID: ports.NewID[domain.ProjectID](ids), Ownership: own, Name: "project",
		Repository: domain.Repository{ID: 1, Owner: "example", Name: "repo"}, BaseRef: "main",
		Policy: domain.PolicySnapshot{Approval: domain.PolicyNone},
	}
	request := domain.Request{
		ID: ports.NewID[domain.RequestID](ids), Ownership: own, ProjectID: project.ID,
		Source: domain.SourceRef{Source: domain.SourceDiscord, Key: "msg"}, Text: "synthetic",
	}
	job := domain.Job{
		ID: ports.NewID[domain.JobID](ids), Ownership: own, RequestID: request.ID, ProjectID: project.ID,
		State: state, Version: 3, RepositoryID: 1, BaseRef: "main", BaseSHA: base, HeadSHA: head, Policy: project.Policy,
	}
	f := &fixture{t: t, ctx: ctx, store: store, clock: clock, ids: ids, job: job, project: project, request: request}
	f.must(store.CreateProject(ctx, project))
	_, _, err := store.CreateRequest(ctx, request)
	f.must(err)
	f.must(store.CreateJob(ctx, job))
	lease, err := store.AcquireLease(ctx, domain.LeaseKey{WorkspaceID: own.WorkspaceID, Kind: "job", ID: job.ID.String()}, own.OwnerID, "pipeline", time.Minute)
	f.must(err)
	f.fence = lease.Fence()
	f.trees = &fakeTrees{root: t.TempDir(), trees: map[string]ports.Worktree{}, forced: map[string]bool{}}
	f.boxes = &fakeBoxes{specs: map[string]ports.SandboxSpec{}, boxes: map[string]ports.Sandbox{}, stopped: map[string]bool{}}
	f.binder = &fakeBinder{scripts: scripts}
	f.h, err = New(Dependencies{
		Store: store, Worktrees: f.trees, Sandboxes: f.boxes, Binder: f.binder,
		Router: fakeRouter{route: planner.Route{Provider: fake.Provider, Transport: fake.Headless, Model: "test-model", CredentialRef: account}},
		Limits: func(domain.WorkerRoute) (ports.SlotLimits, error) {
			if f.beforeClaim != nil {
				f.beforeClaim()
			}
			return ports.SlotLimits{Global: 1, Workspace: 1, Provider: 1, Account: 1}, nil
		},
		Clock: clock, IDs: ids, Logger: slog.New(slog.DiscardHandler),
	}, Options{Sandbox: ports.SandboxSpec{Image: "munibot/session:test"}, CleanupTimeout: 5 * time.Second})
	f.must(err)
	return f
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) runs() []domain.Run {
	f.t.Helper()
	runs, err := f.store.ListRuns(f.ctx, f.job.WorkspaceID, f.job.ID)
	f.must(err)
	return runs
}

// slotFree reports whether the single work slot is free, without keeping it.
func (f *fixture) slotFree() bool {
	f.t.Helper()
	probe := ports.NewID[domain.RunID](f.ids)
	ok := f.occupy(probe)
	f.must(f.store.ReleaseSlot(f.ctx, probe))
	return ok
}

// occupy reserves the single work slot for holder.
func (f *fixture) occupy(holder domain.RunID) bool {
	f.t.Helper()
	ok, err := f.store.ReserveSlot(f.ctx, ports.SlotRequest{
		Pool: ports.PoolWork, WorkspaceID: f.job.WorkspaceID, Provider: string(fake.Provider), AccountRef: string(account), Holder: holder,
	}, ports.SlotLimits{Global: 1, Workspace: 1, Provider: 1, Account: 1})
	f.must(err)
	return ok
}

func (f *fixture) planInput() planner.Input {
	return planner.Input{
		Job: f.job, Project: f.project, Request: f.request,
		Route: planner.Route{Provider: fake.Provider, Transport: fake.Headless, Model: "test-model", CredentialRef: account},
	}
}

func answer(t *testing.T, v any) []workers.Event {
	text, ok := v.(string)
	if !ok {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		text = string(b)
	}
	return []workers.Event{{Kind: workers.EventAssistantMessage, Text: text}}
}

func validPlan() domain.PlanDocument {
	return domain.PlanDocument{SchemaVersion: 1, Summary: "Add feature", Acceptance: []string{"feature works"},
		Subtasks: []domain.PlanTask{{ID: "api", Title: "Do api", Instructions: "Implement api",
			OwnedPaths: []string{"internal/api/"}, DependsOn: []string{}, Acceptance: []string{"api works"}}}}
}

func TestPlanHostsEachAttemptInItsOwnSandbox(t *testing.T) {
	f := newFixture(t, domain.JobPlanning, answer(t, "not a plan"), answer(t, validPlan()))
	prior := domain.Run{
		ID: ports.NewID[domain.RunID](f.ids), Ownership: f.job.Ownership, JobID: f.job.ID, Kind: domain.RunPlanner,
		Attempt: 4, Version: 1, Status: domain.RunFailed,
	}
	f.must(f.store.CreateRun(f.ctx, prior))

	res, err := f.h.Plan(f.ctx, f.fence, f.planInput())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if res.CleanupUncertain || res.Plan.PlannerAttempt != 6 || len(res.Outcomes) != 2 || !res.Outcomes[1].Accepted {
		t.Fatalf("result = %+v", res)
	}
	var planned []domain.Run
	for _, r := range f.runs() {
		if r.ID != prior.ID {
			planned = append(planned, r)
		}
	}
	if len(planned) != 2 {
		t.Fatalf("planner runs = %+v", planned)
	}
	byAttempt := map[int]domain.Run{}
	for _, r := range planned {
		if r.Kind != domain.RunPlanner || r.Status != domain.RunSucceeded || r.SandboxID == "" ||
			r.Selected.AccountRef != string(account) || r.FinishedAt.IsZero() {
			t.Fatalf("run not finalized: %+v", r)
		}
		byAttempt[r.Attempt] = r
	}
	if len(byAttempt) != 2 || byAttempt[5].ID.IsZero() || byAttempt[6].ID.IsZero() {
		t.Fatalf("attempt numbers = %v", byAttempt)
	}
	if !f.slotFree() || f.boxes.live() != 0 || f.trees.live() != 0 {
		t.Fatalf("resources leaked: slot free=%v boxes=%d trees=%d", f.slotFree(), f.boxes.live(), f.trees.live())
	}
	// A host-only checkout with no run record for plan validation, then
	// one checkout per attempt, owned and recorded by that attempt's run.
	if len(f.trees.created) != 3 {
		t.Fatalf("checkouts = %+v", f.trees.created)
	}
	for _, c := range f.trees.created {
		if c.StartSHA != base {
			t.Fatalf("checkout = %+v", c)
		}
	}
	shared := f.trees.created[0].Owner.RunID
	if shared == byAttempt[5].ID || shared == byAttempt[6].ID {
		t.Fatal("validation checkout is attributed to an attempt")
	}
	for i, box := range f.binder.bound {
		spec := f.boxes.specs[box.ID]
		run := byAttempt[5+i]
		tree := f.trees.created[1+i]
		if !spec.ReadOnly || spec.Provider != string(fake.Provider) || spec.CredentialRef != string(account) ||
			spec.Network != ports.NetworkNone || spec.Owner.RunID != run.ID || run.SandboxID != box.ID ||
			tree.Owner.RunID != run.ID || run.WorktreePath == "" || spec.WorktreePath != run.WorktreePath {
			t.Fatalf("sandbox %d = %+v for run %+v", i, spec, run)
		}
		req := f.binder.reqs[i]
		if req.WorkingDir != "/workspace" || string(req.AttemptID) != fmt.Sprintf("%s:plan:%d", f.job.ID, 5+i) {
			t.Fatalf("start request %d = %+v", i, req)
		}
	}
	if f.binder.resumed {
		t.Fatal("planner session was resumed")
	}
}

func TestPlanRefusesWithoutFenceOrAfterCancellation(t *testing.T) {
	t.Run("lost lease", func(t *testing.T) {
		f := newFixture(t, domain.JobPlanning, answer(t, validPlan()))
		f.fence.Token++
		if _, err := f.h.Plan(f.ctx, f.fence, f.planInput()); domain.CodeOf(err) != "lease_lost" {
			t.Fatalf("err = %v", err)
		}
		if len(f.runs()) != 0 || len(f.trees.created) != 0 || len(f.boxes.specs) != 0 {
			t.Fatal("resources created without the lease")
		}
	})
	t.Run("cancellation pending", func(t *testing.T) {
		f := newFixture(t, domain.JobPlanning, answer(t, validPlan()))
		j := f.job
		j.Cancellation = &domain.CancellationIntent{Reason: "stop"}
		j.Version++
		f.must(f.store.UpdateJob(f.ctx, j, f.job.Version, f.fence))
		f.job = j
		if _, err := f.h.Plan(f.ctx, f.fence, f.planInput()); domain.CodeOf(err) != "cancellation_pending" {
			t.Fatalf("err = %v", err)
		}
		if len(f.runs()) != 0 || len(f.trees.created) != 0 || len(f.boxes.specs) != 0 {
			t.Fatal("resources created for cancelled work")
		}
	})
	t.Run("unresolved attempt", func(t *testing.T) {
		f := newFixture(t, domain.JobPlanning, answer(t, validPlan()))
		f.must(f.store.CreateRun(f.ctx, domain.Run{
			ID: ports.NewID[domain.RunID](f.ids), Ownership: f.job.Ownership, JobID: f.job.ID, Kind: domain.RunReviewer,
			Attempt: 1, Version: 1, Status: domain.RunRunning,
		}))
		if _, err := f.h.Plan(f.ctx, f.fence, f.planInput()); domain.CodeOf(err) != "run_reconciliation_required" {
			t.Fatalf("err = %v", err)
		}
		if len(f.trees.created) != 0 {
			t.Fatal("checkout created while an attempt is unresolved")
		}
	})
}

func TestPlanWaitsForCapacity(t *testing.T) {
	f := newFixture(t, domain.JobPlanning, answer(t, validPlan()))
	other := ports.NewID[domain.RunID](f.ids)
	ok, err := f.store.ReserveSlot(f.ctx, ports.SlotRequest{
		Pool: ports.PoolWork, WorkspaceID: f.job.WorkspaceID, Provider: string(fake.Provider), AccountRef: string(account), Holder: other,
	}, ports.SlotLimits{Global: 1, Workspace: 1, Provider: 1, Account: 1})
	if err != nil || !ok {
		t.Fatalf("reserve: %v %v", ok, err)
	}
	_, err = f.h.Plan(f.ctx, f.fence, f.planInput())
	var hold *pipeline.Hold
	if !errors.As(err, &hold) || !hold.Capacity || hold.Until.IsZero() {
		t.Fatalf("err = %v", err)
	}
	if len(f.runs()) != 0 || len(f.trees.created) != 0 {
		t.Fatal("capacity wait created an attempt")
	}
}

func TestPlanLeavesUnconfirmedStopForRecovery(t *testing.T) {
	f := newFixture(t, domain.JobPlanning, answer(t, validPlan()))
	f.boxes.stopErr = errors.New("engine unavailable")
	res, _ := f.h.Plan(f.ctx, f.fence, f.planInput())
	if !res.CleanupUncertain {
		t.Fatalf("result = %+v", res)
	}
	runs := f.runs()
	if len(runs) != 1 || runs[0].Status.Terminal() || runs[0].SandboxID == "" {
		t.Fatalf("runs = %+v", runs)
	}
	if f.slotFree() || f.boxes.live() != 1 || f.trees.live() != 1 {
		t.Fatalf("resources released before the stop was confirmed: slot free=%v boxes=%d trees=%d", f.slotFree(), f.boxes.live(), f.trees.live())
	}
}

func checkRun(f *fixture) validate.CheckRun {
	return validate.CheckRun{Job: f.job, Fence: f.fence, Project: f.project}
}

func TestOpenChecksOutExactCandidate(t *testing.T) {
	f := newFixture(t, domain.JobValidating)
	tree, cleanup, err := f.h.Open(f.ctx, checkRun(f))
	f.must(err)
	if tree.HeadSHA != head || tree.Owner.JobID != f.job.ID || tree.Owner.WorkspaceID != f.job.WorkspaceID ||
		tree.Owner.RunID.IsZero() || !filepath.IsAbs(tree.Path) {
		t.Fatalf("tree = %+v", tree)
	}
	if len(f.runs()) != 0 {
		t.Fatal("check checkout must not record a run")
	}
	f.must(cleanup(f.ctx))
	if f.trees.live() != 0 || !f.trees.forced[tree.Path] {
		t.Fatal("check checkout was not force-removed")
	}

	f.trees.headSHA = base
	if _, _, err := f.h.Open(f.ctx, checkRun(f)); domain.CodeOf(err) != "checkout_mismatch" {
		t.Fatalf("err = %v", err)
	}
	if f.trees.live() != 0 {
		t.Fatal("mismatched checkout was kept")
	}

	planning := newFixture(t, domain.JobPlanning)
	if _, _, err := planning.h.Open(planning.ctx, checkRun(planning)); domain.CodeOf(err) != "stage_superseded" {
		t.Fatalf("err = %v", err)
	}
}

func reviewRequest(f *fixture) workers.StartRequest {
	return workers.StartRequest{
		Provider: fake.Provider, Transport: fake.Headless, Model: "test-model",
		WorkspaceID: workers.WorkspaceID(f.job.WorkspaceID.String()), TaskID: workers.TaskID(f.job.ID.String() + "/review"),
		RepositoryRevision: head, Prompt: "review", CredentialRef: account,
		Policy: workers.PolicyContext{Role: workers.RoleManager, RequirePermissionMediation: true},
	}
}

func TestStartReviewHostsAndFinalizesAttempt(t *testing.T) {
	f := newFixture(t, domain.JobValidating, answer(t, `{"verdict":"pass","findings":[]}`))
	sess, release, err := f.h.StartReview(f.ctx, checkRun(f), selection(), reviewRequest(f))
	f.must(err)
	var text string
	for ev := range sess.Events() {
		text += ev.Text
	}
	if text == "" {
		t.Fatal("no review answer forwarded")
	}
	f.must(sess.Close())
	f.must(release(f.ctx))
	runs := f.runs()
	if len(runs) != 1 || runs[0].Kind != domain.RunReviewer || runs[0].Status != domain.RunSucceeded || runs[0].Attempt != 1 {
		t.Fatalf("runs = %+v", runs)
	}
	req := f.binder.reqs[0]
	if req.WorkingDir != "/workspace" || string(req.AttemptID) != fmt.Sprintf("%s:review:1", f.job.ID) {
		t.Fatalf("request = %+v", req)
	}
	spec := f.boxes.specs[f.binder.bound[0].ID]
	if !spec.ReadOnly || spec.Owner.RunID != runs[0].ID || f.trees.created[0].StartSHA != head {
		t.Fatalf("sandbox = %+v checkout = %+v", spec, f.trees.created[0])
	}
	if !f.slotFree() || f.boxes.live() != 0 || f.trees.live() != 0 || f.binder.resumed {
		t.Fatal("review resources leaked or session resumed")
	}

	bad := reviewRequest(f)
	bad.RepositoryRevision = base
	if _, _, err := f.h.StartReview(f.ctx, checkRun(f), selection(), bad); domain.CodeOf(err) != "review_request_mismatch" {
		t.Fatalf("err = %v", err)
	}
}

func TestStartReviewReleaseKeepsRunOpenOnStopFailure(t *testing.T) {
	f := newFixture(t, domain.JobValidating, answer(t, `{"verdict":"pass","findings":[]}`))
	sess, release, err := f.h.StartReview(f.ctx, checkRun(f), selection(), reviewRequest(f))
	f.must(err)
	for range sess.Events() {
	}
	f.boxes.stopErr = errors.New("engine unavailable")
	if err := release(f.ctx); !errors.Is(err, errCleanup) {
		t.Fatalf("release err = %v", err)
	}
	if runs := f.runs(); len(runs) != 1 || runs[0].Status.Terminal() || f.slotFree() {
		t.Fatalf("run finalized before stop was confirmed: %+v", runs)
	}
}

func TestConfirmStopped(t *testing.T) {
	f := newFixture(t, domain.JobPlanning)
	mine := ports.ResourceOwner{WorkspaceID: f.job.WorkspaceID, JobID: f.job.ID, RunID: ports.NewID[domain.RunID](f.ids)}
	other := ports.ResourceOwner{WorkspaceID: f.job.WorkspaceID, JobID: ports.NewID[domain.JobID](f.ids), RunID: ports.NewID[domain.RunID](f.ids)}
	a, _ := f.boxes.CreateSandbox(f.ctx, ports.SandboxSpec{Owner: mine})
	b, _ := f.boxes.CreateSandbox(f.ctx, ports.SandboxSpec{Owner: other})

	f.boxes.stopErr = errors.New("engine unavailable")
	if ok, err := f.h.ConfirmStopped(f.ctx, f.job, f.fence); ok || err == nil {
		t.Fatalf("unverified stop confirmed: %v %v", ok, err)
	}
	f.boxes.stopErr = nil
	lost := f.fence
	lost.Token++
	if ok, err := f.h.ConfirmStopped(f.ctx, f.job, lost); ok || err == nil {
		t.Fatalf("stop confirmed without the lease: %v %v", ok, err)
	}
	ok, err := f.h.ConfirmStopped(f.ctx, f.job, f.fence)
	if !ok || err != nil {
		t.Fatalf("ConfirmStopped = %v %v", ok, err)
	}
	if !f.boxes.stopped[a.ID] || f.boxes.stopped[b.ID] {
		t.Fatalf("stopped = %v", f.boxes.stopped)
	}

	run := domain.Run{ID: other.RunID, Ownership: f.job.Ownership, JobID: other.JobID}
	f.must(f.h.Sessions().ConfirmStopped(f.ctx, run))
	if !f.boxes.stopped[b.ID] {
		t.Fatal("session stopper did not stop the run's sandbox")
	}
}

func TestHostPathMapsOnlyTheMount(t *testing.T) {
	s := &hostedSession{container: "/workspace", host: "/srv/trees/t1"}
	for in, want := range map[string]string{
		"/workspace":                   "/srv/trees/t1",
		"/workspace/internal/a.go":     filepath.Join("/srv/trees/t1", "internal", "a.go"),
		"/workspace/./a/../b":          outsideMount,
		"/workspace/../srv/trees/t1/x": outsideMount,
		"/workspace/a/../../etc":       outsideMount,
		"/workspace//a/":               filepath.Join("/srv/trees/t1", "a"),
		"/srv/trees/t1/x":              outsideMount,
		"/workspaces/x":                outsideMount,
		"/etc/passwd":                  outsideMount,
		"internal/a.go":                "internal/a.go",
		"../escape":                    "../escape",
	} {
		if got := s.hostPath(in); got != want {
			t.Errorf("hostPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPlanCorrectionWaitsForCapacity(t *testing.T) {
	f := newFixture(t, domain.JobPlanning, answer(t, "not a plan"), answer(t, validPlan()))
	other := ports.NewID[domain.RunID](f.ids)
	claims := 0
	var mid []domain.Run
	f.beforeClaim = func() {
		claims++
		if claims == 2 {
			mid = f.runs()
			if !f.occupy(other) {
				t.Error("first attempt kept the slot after its session closed")
			}
		}
	}
	res, err := f.h.Plan(f.ctx, f.fence, f.planInput())
	var hold *pipeline.Hold
	if !errors.As(err, &hold) || !hold.Capacity || res.CleanupUncertain {
		t.Fatalf("Plan = %+v, %v", res, err)
	}
	if len(mid) != 1 || mid[0].Status != domain.RunSucceeded {
		t.Fatalf("first run between attempts = %+v", mid)
	}
	runs := f.runs()
	if len(runs) != 1 || runs[0].Status != domain.RunSucceeded {
		t.Fatalf("runs = %+v", runs)
	}
	f.must(f.store.ReleaseSlot(f.ctx, other))
	if !f.slotFree() || f.boxes.live() != 0 || f.trees.live() != 0 {
		t.Fatal("resources leaked")
	}
}

func TestStartReviewWaitsForCapacity(t *testing.T) {
	f := newFixture(t, domain.JobValidating, answer(t, `{"verdict":"pass","findings":[]}`))
	if !f.occupy(ports.NewID[domain.RunID](f.ids)) {
		t.Fatal("reserve")
	}
	_, _, err := f.h.StartReview(f.ctx, checkRun(f), selection(), reviewRequest(f))
	var hold *pipeline.Hold
	if !errors.As(err, &hold) || !hold.Capacity || hold.Until.IsZero() {
		t.Fatalf("err = %v", err)
	}
	if len(f.runs()) != 0 || len(f.trees.created) != 0 {
		t.Fatal("capacity wait created an attempt")
	}
}

type panicWorker struct{ workers.Worker }

func (panicWorker) Start(context.Context, workers.StartRequest) (workers.Session, error) {
	panic("adapter bug")
}

func TestStartupPanicReleasesClaimedResources(t *testing.T) {
	check := func(t *testing.T, f *fixture, run func()) {
		t.Helper()
		func() {
			defer func() {
				if r := recover(); r != "adapter bug" {
					t.Fatalf("recovered %v", r)
				}
			}()
			run()
		}()
		runs := f.runs()
		if len(runs) != 1 || runs[0].Status != domain.RunFailed {
			t.Fatalf("runs = %+v", runs)
		}
		if !f.slotFree() || f.boxes.live() != 0 || f.trees.live() != 0 {
			t.Fatal("panic leaked resources")
		}
	}
	panicking := func() workers.Worker {
		caps := capabilities()
		return panicWorker{fake.New(fake.Options{Capabilities: &caps})}
	}
	t.Run("plan", func(t *testing.T) {
		f := newFixture(t, domain.JobPlanning)
		f.binder.worker = panicking
		check(t, f, func() { _, _ = f.h.Plan(f.ctx, f.fence, f.planInput()) })
	})
	t.Run("review", func(t *testing.T) {
		f := newFixture(t, domain.JobValidating)
		f.binder.worker = panicking
		check(t, f, func() { _, _, _ = f.h.StartReview(f.ctx, checkRun(f), selection(), reviewRequest(f)) })
	})
}

// stuckSession never ends on its own and its Close blocks.
type stuckSession struct {
	events  chan workers.Event
	release chan struct{}
}

func (s *stuckSession) ID() workers.SessionID        { return "stuck" }
func (s *stuckSession) Events() <-chan workers.Event { return s.events }
func (s *stuckSession) RespondPermission(context.Context, string, workers.PermissionDecision) error {
	return nil
}
func (s *stuckSession) Cancel(context.Context, workers.CancelReason) error { return nil }
func (s *stuckSession) Close() error {
	<-s.release
	return nil
}

type stuckWorker struct {
	workers.Worker
	s       *stuckSession
	started func()
}

func (w stuckWorker) Start(context.Context, workers.StartRequest) (workers.Session, error) {
	if w.started != nil {
		w.started()
	}
	return w.s, nil
}

func TestBlockedAdapterCloseIsBoundedAndSandboxStillStops(t *testing.T) {
	f := newFixture(t, domain.JobValidating)
	stuck := &stuckSession{events: make(chan workers.Event), release: make(chan struct{})}
	defer close(stuck.release)
	f.binder.worker = func() workers.Worker {
		caps := capabilities()
		return stuckWorker{Worker: fake.New(fake.Options{Capabilities: &caps}), s: stuck}
	}
	f.h.o.CleanupTimeout = 50 * time.Millisecond
	sess, release, err := f.h.StartReview(f.ctx, checkRun(f), selection(), reviewRequest(f))
	f.must(err)
	start := time.Now()
	if err := sess.Close(); err == nil {
		t.Fatal("blocked adapter close reported success")
	}
	ctx, cancel := context.WithTimeout(f.ctx, 50*time.Millisecond)
	defer cancel()
	if err := release(ctx); !errors.Is(err, errCleanup) {
		t.Fatalf("release err = %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("cleanup was not bounded")
	}
	if box := f.binder.bound[0]; !f.boxes.stopped[box.ID] || f.boxes.live() != 0 {
		t.Fatal("sandbox was not stopped while the adapter close blocked")
	}
	if runs := f.runs(); len(runs) != 1 || runs[0].Status.Terminal() || f.slotFree() {
		t.Fatalf("run finalized before the session was confirmed closed: %+v", runs)
	}
}

func TestConfirmStoppedFailsClosedDuringLaunch(t *testing.T) {
	f := newFixture(t, domain.JobValidating, answer(t, `{"verdict":"pass","findings":[]}`))
	entered, proceed := make(chan struct{}), make(chan struct{})
	f.boxes.creating = func() {
		close(entered)
		<-proceed
	}
	type started struct {
		sess    workers.Session
		release func(context.Context) error
		err     error
	}
	done := make(chan started, 1)
	go func() {
		s, r, err := f.h.StartReview(f.ctx, checkRun(f), selection(), reviewRequest(f))
		done <- started{s, r, err}
	}()
	<-entered
	ok, err := f.h.ConfirmStopped(f.ctx, f.job, f.fence)
	close(proceed)
	if ok || err != nil {
		t.Fatalf("ConfirmStopped during an in-flight launch = %v, %v", ok, err)
	}
	r := <-done
	f.must(r.err)
	for range r.sess.Events() {
	}
	f.must(r.sess.Close())
	f.must(r.release(f.ctx))
	f.boxes.creating = nil
	if ok, err := f.h.ConfirmStopped(f.ctx, f.job, f.fence); !ok || err != nil {
		t.Fatalf("ConfirmStopped after launches settled = %v, %v", ok, err)
	}
}

func TestConfirmStoppedSeesCheckSandboxLaunches(t *testing.T) {
	f := newFixture(t, domain.JobValidating)
	checks := f.h.CheckSandbox(f.boxes)
	owner := ports.ResourceOwner{WorkspaceID: f.job.WorkspaceID, JobID: f.job.ID, RunID: ports.NewID[domain.RunID](f.ids)}
	entered, proceed := make(chan struct{}), make(chan struct{})
	f.boxes.creating = func() {
		close(entered)
		<-proceed
	}
	done := make(chan error, 1)
	go func() {
		_, err := checks.CreateSandbox(f.ctx, ports.SandboxSpec{Owner: owner})
		done <- err
	}()
	<-entered
	ok, err := f.h.ConfirmStopped(f.ctx, f.job, f.fence)
	close(proceed)
	if ok || err != nil {
		t.Fatalf("ConfirmStopped during a check launch = %v, %v", ok, err)
	}
	f.must(<-done)
	f.boxes.creating = nil

	j := f.job
	j.Cancellation = &domain.CancellationIntent{Reason: "stop"}
	j.Version++
	f.must(f.store.UpdateJob(f.ctx, j, f.job.Version, f.fence))
	if _, err := checks.CreateSandbox(f.ctx, ports.SandboxSpec{Owner: owner}); domain.CodeOf(err) != "cancellation_pending" {
		t.Fatalf("check launch after cancellation: %v", err)
	}
	if ok, err := f.h.ConfirmStopped(f.ctx, j, f.fence); !ok || err != nil {
		t.Fatalf("ConfirmStopped = %v, %v", ok, err)
	}
	if f.boxes.live() != 1 || !f.boxes.stopped["box-0"] {
		t.Fatal("check sandbox was not stopped")
	}
}

func TestPanicInSandboxCreateUnregistersLaunch(t *testing.T) {
	f := newFixture(t, domain.JobValidating)
	f.boxes.creating = func() { panic("engine bug") }
	func() {
		defer func() {
			if r := recover(); r != "engine bug" {
				t.Fatalf("recovered %v", r)
			}
		}()
		_, _, _ = f.h.StartReview(f.ctx, checkRun(f), selection(), reviewRequest(f))
	}()
	if ok, err := f.h.ConfirmStopped(f.ctx, f.job, f.fence); !ok || err != nil {
		t.Fatalf("ConfirmStopped after a panicked launch = %v, %v", ok, err)
	}
}

func TestPlanStopsWaitingForAStalledSessionOnCancel(t *testing.T) {
	f := newFixture(t, domain.JobPlanning)
	stuck := &stuckSession{events: make(chan workers.Event), release: make(chan struct{})}
	defer close(stuck.release)
	ctx, cancel := context.WithCancel(f.ctx)
	f.binder.worker = func() workers.Worker {
		caps := capabilities()
		return stuckWorker{Worker: fake.New(fake.Options{Capabilities: &caps}), s: stuck,
			started: func() { time.AfterFunc(20*time.Millisecond, cancel) }}
	}
	f.h.o.CleanupTimeout = 50 * time.Millisecond
	done := make(chan planner.Result, 1)
	go func() {
		res, _ := f.h.Plan(ctx, f.fence, f.planInput())
		done <- res
	}()
	select {
	case res := <-done:
		// The stuck adapter never confirms its close, so the attempt is
		// left for recovery, but its sandbox is stopped.
		if !res.CleanupUncertain {
			t.Fatalf("result = %+v", res)
		}
		if box := f.binder.bound[0]; !f.boxes.stopped[box.ID] {
			t.Fatal("sandbox was not stopped")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("planner kept waiting for a stalled session after cancellation")
	}
}

type memIntents struct {
	mu sync.Mutex
	m  map[uuid.UUID]LaunchIntent
}

func (m *memIntents) RecordLaunch(_ context.Context, in LaunchIntent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	o := in.Owner
	if in.ID == uuid.Nil || o.WorkspaceID.IsZero() || (o.JobID.IsZero() && o.RunID.IsZero()) {
		return errors.New("launch intent incomplete")
	}
	if _, dup := m.m[in.ID]; dup {
		return nil // ON CONFLICT DO NOTHING
	}
	m.m[in.ID] = in
	return nil
}

func (m *memIntents) SettleLaunch(_ context.Context, ws domain.WorkspaceID, id uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if in, ok := m.m[id]; ok && in.Owner.WorkspaceID == ws {
		delete(m.m, id)
	}
	return nil
}

func (m *memIntents) ListLaunches(_ context.Context, ws domain.WorkspaceID, job domain.JobID) ([]LaunchIntent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []LaunchIntent
	for _, in := range m.m {
		if in.Owner.WorkspaceID == ws && in.Owner.JobID == job {
			out = append(out, in)
		}
	}
	return out, nil
}

func (m *memIntents) ListChatLaunches(_ context.Context, ws domain.WorkspaceID, run domain.RunID) ([]LaunchIntent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []LaunchIntent
	for _, in := range m.m {
		if in.Owner.WorkspaceID == ws && in.Owner.JobID.IsZero() && in.Owner.RunID == run {
			out = append(out, in)
		}
	}
	return out, nil
}

func (m *memIntents) len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.m)
}

func TestLaunchIntentsReconcileAmbiguousCreateAfterRestart(t *testing.T) {
	f := newFixture(t, domain.JobValidating)
	intents := &memIntents{m: map[uuid.UUID]LaunchIntent{}}
	f.h.d.Intents = intents
	checks := f.h.CheckSandbox(f.boxes)
	owner := ports.ResourceOwner{WorkspaceID: f.job.WorkspaceID, JobID: f.job.ID, RunID: ports.NewID[domain.RunID](f.ids)}

	// A settled create leaves no intent.
	if _, err := checks.CreateSandbox(f.ctx, ports.SandboxSpec{Owner: owner}); err != nil {
		t.Fatal(err)
	}
	if intents.len() != 0 {
		t.Fatalf("intents after a confirmed create = %d", intents.len())
	}

	// The create reaches the engine, but its response is lost.
	lost := &lostResponseBoxes{fakeBoxes: f.boxes}
	if _, err := f.h.CheckSandbox(lost).CreateSandbox(f.ctx, ports.SandboxSpec{Owner: owner}); err == nil {
		t.Fatal("lost response reported success")
	}
	if intents.len() != 1 || f.boxes.live() != 2 {
		t.Fatalf("intents = %d, live = %d", intents.len(), f.boxes.live())
	}

	// A restarted process has no in-memory launch state: only the durable
	// intent says the ambiguous create must be reconciled.
	f.h.launches = map[jobKey]*launchCount{}
	f.h.boot = f.h.d.Clock.Now()
	restarted := f.h
	if ok, err := restarted.ConfirmStopped(f.ctx, f.job, f.fence); ok || domain.CodeOf(err) != "launch_unsettled" {
		t.Fatalf("intent younger than LaunchTimeout since boot reconciled: %v %v", ok, err)
	}
	f.clock.Advance(restarted.o.LaunchTimeout + time.Second)
	lease, err := f.store.AcquireLease(f.ctx, f.fence.Key, f.job.OwnerID, "pipeline", time.Minute)
	f.must(err)
	f.fence = lease.Fence()
	f.boxes.stopErr = errors.New("engine unavailable")
	if ok, err := restarted.ConfirmStopped(f.ctx, f.job, f.fence); ok || err == nil {
		t.Fatalf("unverified stop confirmed: %v %v", ok, err)
	}
	if intents.len() != 1 {
		t.Fatal("intent settled before the stop was confirmed")
	}
	f.boxes.stopErr = nil
	if ok, err := restarted.ConfirmStopped(f.ctx, f.job, f.fence); !ok || err != nil {
		t.Fatalf("ConfirmStopped = %v, %v", ok, err)
	}
	if intents.len() != 0 || len(f.boxes.stopped) != 2 {
		t.Fatalf("intents = %d, stopped = %v", intents.len(), f.boxes.stopped)
	}
}

type lostResponseBoxes struct{ *fakeBoxes }

func (l *lostResponseBoxes) CreateSandbox(ctx context.Context, spec ports.SandboxSpec) (ports.Sandbox, error) {
	if _, err := l.fakeBoxes.CreateSandbox(ctx, spec); err != nil {
		return ports.Sandbox{}, err
	}
	return ports.Sandbox{}, errors.New("connection reset")
}

func TestEventDrainIsBoundedWhenAdapterNeverClosesStream(t *testing.T) {
	var logs bytes.Buffer
	stuck := &stuckSession{events: make(chan workers.Event), release: make(chan struct{})}
	defer close(stuck.release)
	log := slog.New(slog.NewTextHandler(&logs, nil))
	s := newHostedSession(t.Context(), stuck, "/workspace", "/host", 20*time.Millisecond, log)
	_ = s.Close()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("event drain goroutine leaked")
	}
	if err := s.wait(t.Context()); !errors.Is(err, errDrainIncomplete) {
		t.Fatalf("wait after an abandoned drain without a terminal result = %v", err)
	}
	if !strings.Contains(logs.String(), "abandoning adapter event drain") {
		t.Fatalf("drain abandonment not logged: %q", logs.String())
	}
}

func TestLaunchIntentKeptWhileAnInProcessLaunchIsInFlight(t *testing.T) {
	f := newFixture(t, domain.JobValidating)
	intents := &memIntents{m: map[uuid.UUID]LaunchIntent{}}
	f.h.d.Intents = intents
	checks := f.h.CheckSandbox(f.boxes)
	owner := ports.ResourceOwner{WorkspaceID: f.job.WorkspaceID, JobID: f.job.ID, RunID: ports.NewID[domain.RunID](f.ids)}
	entered, proceed := make(chan struct{}), make(chan struct{})
	f.boxes.creating = func() {
		close(entered)
		<-proceed
	}
	done := make(chan error, 1)
	go func() {
		_, err := checks.CreateSandbox(f.ctx, ports.SandboxSpec{Owner: owner})
		done <- err
	}()
	<-entered
	match := func(o ports.ResourceOwner) bool { return o.JobID == f.job.ID }
	if err := f.h.reconcileLaunches(f.ctx, jobKey{ws: f.job.WorkspaceID, job: f.job.ID}, match); domain.CodeOf(err) != "launch_unsettled" {
		t.Fatalf("in-flight launch reconciled: %v", err)
	}
	if intents.len() != 1 {
		t.Fatal("intent of a launch still in flight was settled")
	}
	close(proceed)
	f.must(<-done)
	if intents.len() != 0 {
		t.Fatal("completed launch left its intent")
	}

	// A registered launch keeps its intent however old it is.
	f.boxes.creating = nil
	f.clock.Advance(24 * time.Hour)
	old := LaunchIntent{ID: uuid.New(), Owner: owner, CreatedAt: f.h.d.Clock.Now().Add(-time.Hour)}
	f.must(intents.RecordLaunch(f.ctx, old))
	f.h.launches[jobKey{ws: owner.WorkspaceID, job: owner.JobID}] = &launchCount{inflight: 1, begun: 1}
	if err := f.h.reconcileLaunches(f.ctx, jobKey{ws: f.job.WorkspaceID, job: f.job.ID}, match); domain.CodeOf(err) != "launch_unsettled" || intents.len() != 1 {
		t.Fatalf("registered launch aged out: %v, %d", err, intents.len())
	}
	// Once unregistered, an intent older than LaunchTimeout is reconciled.
	f.h.launches[jobKey{ws: owner.WorkspaceID, job: owner.JobID}].inflight = 0
	f.must(f.h.reconcileLaunches(f.ctx, jobKey{ws: f.job.WorkspaceID, job: f.job.ID}, match))
	if intents.len() != 0 || !f.boxes.stopped["box-0"] {
		t.Fatalf("old intent not reconciled: %d %v", intents.len(), f.boxes.stopped)
	}
}

func TestSessionStopperRetriesWhenALaunchRacesTheScan(t *testing.T) {
	f := newFixture(t, domain.JobValidating)
	f.h.d.Intents = &memIntents{m: map[uuid.UUID]LaunchIntent{}}
	checks := f.h.CheckSandbox(f.boxes)
	owner := ports.ResourceOwner{WorkspaceID: f.job.WorkspaceID, JobID: f.job.ID, RunID: ports.NewID[domain.RunID](f.ids)}
	run := domain.Run{ID: owner.RunID, Ownership: f.job.Ownership, JobID: f.job.ID}

	// The launch starts, completes and deletes its intent while the stop
	// scan runs, after the scan already listed sandboxes.
	f.boxes.stopErr = nil
	scanning := &scanHookBoxes{fakeBoxes: f.boxes, afterList: func() {
		if _, err := checks.CreateSandbox(f.ctx, ports.SandboxSpec{Owner: owner}); err != nil {
			t.Error(err)
		}
	}}
	f.h.d.Sandboxes = scanning
	err := f.h.Sessions().ConfirmStopped(f.ctx, run)
	if domain.CodeOf(err) != "launch_unsettled" {
		t.Fatalf("ConfirmStopped = %v, want launch_unsettled", err)
	}
	scanning.afterList = nil
	f.must(f.h.Sessions().ConfirmStopped(f.ctx, run))
	if !f.boxes.stopped["box-0"] {
		t.Fatal("late sandbox was not stopped on retry")
	}
}

type scanHookBoxes struct {
	*fakeBoxes
	afterList func()
}

func (s *scanHookBoxes) ListSandboxes(ctx context.Context) ([]ports.Sandbox, error) {
	out, err := s.fakeBoxes.ListSandboxes(ctx)
	if s.afterList != nil {
		s.afterList()
	}
	return out, err
}

func TestSessionStopperRetriesWhenALaunchIsAlreadyActive(t *testing.T) {
	f := newFixture(t, domain.JobValidating)
	f.h.d.Intents = &memIntents{m: map[uuid.UUID]LaunchIntent{}}
	end := f.h.launching(f.job.WorkspaceID, f.job.ID)
	run := domain.Run{ID: ports.NewID[domain.RunID](f.ids), Ownership: f.job.Ownership, JobID: f.job.ID}
	if err := f.h.Sessions().ConfirmStopped(f.ctx, run); domain.CodeOf(err) != "launch_unsettled" {
		t.Fatalf("ConfirmStopped = %v, want launch_unsettled", err)
	}
	end()
	f.must(f.h.Sessions().ConfirmStopped(f.ctx, run))
}
