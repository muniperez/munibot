package recovery

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

type fakeSandboxes struct {
	mu      sync.Mutex
	boxes   map[string]ports.Sandbox
	running map[string]bool
	stopErr error
	removed []string
	lists   int
	// onList and onStop run (unlocked) before the operation.
	onList func(n int)
	onStop func(id string)
}

func (f *fakeSandboxes) add(id string, owner ports.ResourceOwner) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boxes[id], f.running[id] = ports.Sandbox{ID: id, Owner: owner}, true
}

func (f *fakeSandboxes) StopSandbox(_ context.Context, id string, _ time.Duration) error {
	if f.onStop != nil {
		f.onStop(id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopErr != nil {
		return f.stopErr
	}
	f.running[id] = false
	return nil
}

func (f *fakeSandboxes) RemoveSandbox(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running[id] {
		return errors.New("remove running sandbox")
	}
	delete(f.boxes, id)
	f.removed = append(f.removed, id)
	return nil
}

func (f *fakeSandboxes) ListSandboxes(context.Context) ([]ports.Sandbox, error) {
	f.lists++
	if f.onList != nil {
		f.onList(f.lists)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ports.Sandbox
	for _, b := range f.boxes {
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b ports.Sandbox) int {
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	return out, nil
}

type fakeWorktrees struct {
	mu        sync.Mutex
	trees     map[string]ports.Worktree
	dirty     map[string]bool
	preserved []string
	forced    bool
}

func (f *fakeWorktrees) add(path string, owner ports.ResourceOwner, dirty bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trees[path], f.dirty[path] = ports.Worktree{Owner: owner, Path: path}, dirty
}

func (f *fakeWorktrees) has(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.trees[path]
	return ok
}

func (f *fakeWorktrees) ListWorktrees(context.Context) ([]ports.Worktree, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ports.Worktree
	for _, t := range f.trees {
		out = append(out, t)
	}
	return out, nil
}

func (f *fakeWorktrees) RemoveWorktree(_ context.Context, path string, force bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if force {
		f.forced = true
	}
	if f.dirty[path] && !force {
		return domain.Permanent(domain.KindFailedPrecondition, "unpreserved_changes", "dirty", nil)
	}
	delete(f.trees, path)
	return nil
}

// preserver saves dirty worktrees, which makes them removable.
type preserver struct {
	w      *fakeWorktrees
	refuse string
}

func (p preserver) PreserveChanges(_ context.Context, path string) (string, error) {
	p.w.mu.Lock()
	defer p.w.mu.Unlock()
	if path == p.refuse {
		return "", errors.New("preserve failed")
	}
	if _, ok := p.w.trees[path]; !ok {
		return "", domain.ErrNotFound
	}
	if !p.w.dirty[path] {
		return "", nil
	}
	p.w.dirty[path] = false
	p.w.preserved = append(p.w.preserved, path)
	return "/preserved/" + path, nil
}

type stopper struct{ err error }

// flakyQueue fails the next fail enqueues.
type flakyQueue struct {
	ports.Queue
	fail int
}

func (q *flakyQueue) Enqueue(ctx context.Context, w ...ports.Wakeup) error {
	if q.fail > 0 {
		q.fail--
		return errors.New("queue unavailable")
	}
	return q.Queue.Enqueue(ctx, w...)
}

// recStore records slot releases.
type recStore struct {
	*portstest.Store
	released []domain.RunID
}

type recCapacity struct {
	ports.CapacityRepository
	s *recStore
}

func (c recCapacity) ReleaseSlot(ctx context.Context, holder domain.RunID) error {
	c.s.released = append(c.s.released, holder)
	return c.CapacityRepository.ReleaseSlot(ctx, holder)
}

func (s *recStore) Capacity() ports.CapacityRepository { return recCapacity{s.Store.Capacity(), s} }

type slotList []SlotHolder

func (l slotList) ScanSlotHolders(_ context.Context, after domain.RunID, limit int) ([]SlotHolder, error) {
	return l, nil
}

func (s stopper) ConfirmStopped(context.Context, domain.Run) error { return s.err }

type fixture struct {
	t     *testing.T
	ctx   context.Context
	clock *portstest.Clock
	ids   *portstest.IDs
	store *portstest.Store
	boxes *fakeSandboxes
	trees *fakeWorktrees
	owner domain.Ownership
	proj  domain.ProjectID
	deps  Dependencies
	opts  Options
	// observed carries grace observations across recoverers built per pass.
	observed map[domain.RunID]observation
}

func setup(t *testing.T) *fixture {
	t.Helper()
	clock := portstest.NewClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	ids := &portstest.IDs{}
	store := portstest.NewStore(clock)
	f := &fixture{
		t: t, ctx: t.Context(), clock: clock, ids: ids, store: store,
		boxes: &fakeSandboxes{boxes: map[string]ports.Sandbox{}, running: map[string]bool{}},
		trees: &fakeWorktrees{trees: map[string]ports.Worktree{}, dirty: map[string]bool{}},
		owner: domain.Ownership{WorkspaceID: ports.NewID[domain.WorkspaceID](ids), OwnerID: ports.NewID[domain.UserID](ids)},
	}
	f.deps = Dependencies{
		Store: store, Scanner: store.Recovery(), Queue: store, Sandboxes: f.boxes, Worktrees: f.trees,
		Clock: clock, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	f.deps.Preserver = preserver{w: f.trees}
	f.opts = Options{Holder: HolderID("recovery", "boot-2"), Boot: "boot-2", Retention: time.Hour, LaunchGrace: -1}
	f.observed = make(map[domain.RunID]observation)
	f.proj = ports.NewID[domain.ProjectID](ids)
	must(t, store.CreateProject(f.ctx, domain.Project{
		ID: f.proj, Ownership: f.owner, BaseRef: "main",
		Repository: domain.Repository{ID: 1, Owner: "example", Name: "recovery-tests"},
	}))
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) pass(startup bool) Report {
	f.t.Helper()
	rep, err := f.passErr(startup)
	must(f.t, err)
	return rep
}

func (f *fixture) passErr(startup bool) (Report, error) {
	f.t.Helper()
	r, err := New(f.deps, f.opts)
	must(f.t, err)
	r.observed = f.observed
	return r.Pass(f.ctx, startup)
}

func (f *fixture) job(state domain.JobState) domain.Job {
	f.t.Helper()
	req := domain.Request{
		ID: ports.NewID[domain.RequestID](f.ids), Ownership: f.owner, ProjectID: f.proj,
		Source: domain.SourceRef{Source: domain.SourceSystem, Key: "req-" + f.ids.NewUUID().String()},
	}
	_, _, err := f.store.CreateRequest(f.ctx, req)
	must(f.t, err)
	j := domain.Job{
		ID: ports.NewID[domain.JobID](f.ids), Ownership: f.owner, ProjectID: f.proj,
		RequestID: req.ID, RepositoryID: 1, PlanRevision: 1, State: state,
		ResumePhase: domain.JobRunning, Version: 1, EventSeq: 3, CreatedAt: f.clock.Now(), UpdatedAt: f.clock.Now(),
	}
	must(f.t, f.store.CreateJob(f.ctx, j))
	return j
}

// attempt records a crashed task attempt: a running subtask and run with a
// held slot, an attributed live sandbox, and job/run leases held by a
// previous daemon instance.
func (f *fixture) attempt(j domain.Job) (domain.Subtask, domain.Run, []domain.Lease) {
	f.t.Helper()
	task := domain.Subtask{
		ID: ports.NewID[domain.SubtaskID](f.ids), Ownership: f.owner, JobID: j.ID, Key: "a", PlanRevision: 1,
		Spec: domain.PlanTask{ID: "a", OwnedPaths: []string{"a"}}, State: domain.TaskPending, Version: 1,
	}
	must(f.t, task.Transition(domain.TaskRunning, f.clock.Now(), ""))
	must(f.t, f.store.CreateSubtasks(f.ctx, task))
	run := domain.Run{
		ID: ports.NewID[domain.RunID](f.ids), Ownership: f.owner, JobID: j.ID, SubtaskID: task.ID,
		Kind: domain.RunWorker, Attempt: task.Attempts, Version: 1, Status: domain.RunRunning,
		SandboxID: "box-" + task.ID.String(), WorktreePath: "/wt/" + task.ID.String(), StartedAt: f.clock.Now(),
	}
	must(f.t, f.store.CreateRun(f.ctx, run))
	f.reserve(run.ID)
	owner := ports.ResourceOwner{WorkspaceID: f.owner.WorkspaceID, JobID: j.ID, SubtaskID: task.ID, RunID: run.ID}
	f.boxes.add(run.SandboxID, owner)
	f.trees.add(run.WorktreePath, owner, true)
	var leases []domain.Lease
	for _, k := range []domain.LeaseKey{
		{WorkspaceID: f.owner.WorkspaceID, Kind: "job", ID: j.ID.String()},
		{WorkspaceID: f.owner.WorkspaceID, Kind: "run", ID: run.ID.String()},
	} {
		l, err := f.store.AcquireLease(f.ctx, k, f.owner.OwnerID, "old-daemon", time.Minute)
		must(f.t, err)
		leases = append(leases, l)
	}
	return task, run, leases
}

// attemptNoLeases records a crashed attempt without taking its leases.
func (f *fixture) attemptNoLeases(j domain.Job) (domain.Subtask, domain.Run, []domain.Lease) {
	f.t.Helper()
	task, run, leases := f.attempt(j)
	for _, l := range leases {
		must(f.t, f.store.ReleaseLease(f.ctx, l.Key, l.Token))
	}
	return task, run, nil
}

var oneSlot = ports.SlotLimits{Global: 1, Workspace: 1, Provider: 1, Account: 1}

func (f *fixture) reserve(holder domain.RunID) bool {
	f.t.Helper()
	ok, err := f.store.ReserveSlot(f.ctx, ports.SlotRequest{
		Pool: ports.PoolWork, WorkspaceID: f.owner.WorkspaceID, Provider: "p", AccountRef: "a", Holder: holder,
	}, oneSlot)
	must(f.t, err)
	return ok
}

func (f *fixture) slotFree() bool { return f.reserve(ports.NewID[domain.RunID](f.ids)) }

func (f *fixture) wakeups(kind ports.WakeupKind) []ports.Wakeup {
	var out []ports.Wakeup
	for _, w := range f.store.Wakeups() {
		if w.Kind == kind {
			out = append(out, w)
		}
	}
	return out
}

func TestCrashedAttemptIsAbandonedAfterConfirmedStop(t *testing.T) {
	f := setup(t)
	j := f.job(domain.JobRunning)
	task, run, old := f.attempt(j)
	f.clock.Advance(2 * time.Minute) // The old daemon's leases expire.

	rep := f.pass(true)
	if rep.RunsAbandoned != 1 || rep.RunsUncertain != 0 {
		t.Fatalf("report: %+v", rep)
	}
	got, err := f.store.GetRun(f.ctx, f.owner.WorkspaceID, run.ID)
	must(t, err)
	if got.Status != domain.RunAbandoned || got.FinishedAt.IsZero() {
		t.Fatalf("run not abandoned: %+v", got)
	}
	gotTask, err := f.store.GetSubtask(f.ctx, f.owner.WorkspaceID, task.ID)
	must(t, err)
	if gotTask.State != domain.TaskPending {
		t.Fatalf("task state %s, want pending for a new attempt", gotTask.State)
	}
	if f.boxes.running[run.SandboxID] {
		t.Fatal("sandbox still running")
	}
	if !slices.Contains(f.trees.preserved, run.WorktreePath) || f.trees.has(run.WorktreePath) || f.trees.forced {
		t.Fatal("abandoned attempt checkout must be preserved and retired without force")
	}
	if !f.slotFree() {
		t.Fatal("slot not released after confirmed stop")
	}
	if w := f.wakeups(ports.WakeJobAdvance); len(w) != 1 || w[0].TargetID != j.ID.String() {
		t.Fatalf("advance wake-ups: %+v", w)
	}
	// The old holder is fenced.
	stale := got
	stale.Version++
	if err := f.store.UpdateRun(f.ctx, stale, got.Version, old[1].Fence()); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("stale holder write: %v", err)
	}
	// A second pass is a no-op for the run.
	if rep := f.pass(false); rep.RunsAbandoned != 0 {
		t.Fatalf("second pass: %+v", rep)
	}
}

func TestLiveRunIsLeftAlone(t *testing.T) {
	f := setup(t)
	j := f.job(domain.JobRunning)
	_, run, _ := f.attempt(j)

	rep := f.pass(false)
	if rep.RunsActive != 1 || rep.RunsAbandoned != 0 || rep.SandboxesStopped != 0 {
		t.Fatalf("report: %+v", rep)
	}
	if !f.boxes.running[run.SandboxID] || f.slotFree() {
		t.Fatal("live attempt resources were touched")
	}
}

func TestUnconfirmedStopKeepsRunAndSlot(t *testing.T) {
	f := setup(t)
	j := f.job(domain.JobRunning)
	_, run, _ := f.attempt(j)
	f.clock.Advance(2 * time.Minute)
	f.boxes.stopErr = errors.New("docker unavailable")

	rep := f.pass(false)
	if rep.RunsUncertain != 1 || rep.RunsAbandoned != 0 {
		t.Fatalf("report: %+v", rep)
	}
	got, err := f.store.GetRun(f.ctx, f.owner.WorkspaceID, run.ID)
	must(t, err)
	if got.Status.Terminal() || f.slotFree() {
		t.Fatal("run closed or slot released without a confirmed stop")
	}

	f.boxes.stopErr = nil
	if rep := f.pass(false); rep.RunsAbandoned != 1 || !f.slotFree() {
		t.Fatalf("retry pass: %+v", rep)
	}
}

func TestChatRunNeedsHostStopConfirmation(t *testing.T) {
	f := setup(t)
	run := domain.Run{
		ID: ports.NewID[domain.RunID](f.ids), Ownership: f.owner, Kind: domain.RunChat, Attempt: 1,
		Version: 1, Status: domain.RunRunning, FailureCategory: "cleanup_uncertain",
	}
	must(t, f.store.CreateRun(f.ctx, run))
	f.reserve(run.ID)

	if rep := f.pass(false); rep.RunsUncertain != 1 || f.slotFree() {
		t.Fatalf("without a stopper: %+v", rep)
	}
	f.deps.Sessions = stopper{errors.New("process still alive")}
	if rep := f.pass(false); rep.RunsUncertain != 1 || f.slotFree() {
		t.Fatalf("unconfirmed host stop: %+v", rep)
	}
	f.deps.Sessions = stopper{}
	if rep := f.pass(false); rep.RunsAbandoned != 1 || !f.slotFree() {
		t.Fatalf("confirmed host stop: %+v", rep)
	}
}

func TestOrphanedChatSandboxIsReclaimed(t *testing.T) {
	f := setup(t)
	f.deps.Sessions = stopper{}
	chatBox := func(run domain.RunID) ports.ResourceOwner {
		return ports.ResourceOwner{WorkspaceID: f.owner.WorkspaceID, RunID: run}
	}
	// An open chat run whose turn crashed: its sandbox is stopped and the run
	// abandoned, then the sandbox is removed without evidence retention.
	open := domain.Run{ID: ports.NewID[domain.RunID](f.ids), Ownership: f.owner, Kind: domain.RunChat, Attempt: 1, Version: 1, Status: domain.RunRunning}
	must(t, f.store.CreateRun(f.ctx, open))
	f.reserve(open.ID)
	f.boxes.add("open", chatBox(open.ID))
	// A chat sandbox whose run record does not exist is an orphan.
	f.boxes.add("unrecorded", chatBox(ports.NewID[domain.RunID](f.ids)))

	rep := f.pass(true)
	if rep.RunsAbandoned != 1 || !f.slotFree() {
		t.Fatalf("report: %+v", rep)
	}
	if got := f.boxes.removed; !slices.Contains(got, "open") || !slices.Contains(got, "unrecorded") || len(f.boxes.boxes) != 0 {
		t.Fatalf("removed = %v, left = %v", got, f.boxes.boxes)
	}
}

type reclaimingSandboxes struct {
	*fakeSandboxes
	calls int
}

func (r *reclaimingSandboxes) ReclaimLeftovers(context.Context) error { r.calls++; return nil }

func TestPassReclaimsSandboxLeftovers(t *testing.T) {
	f := setup(t)
	rs := &reclaimingSandboxes{fakeSandboxes: f.boxes}
	f.deps.Sandboxes = rs
	f.pass(false)
	if rs.calls != 1 {
		t.Fatalf("ReclaimLeftovers calls = %d", rs.calls)
	}
}

func TestLiveChatSandboxIsKept(t *testing.T) {
	f := setup(t)
	f.deps.Sessions = stopper{}
	run := domain.Run{ID: ports.NewID[domain.RunID](f.ids), Ownership: f.owner, Kind: domain.RunChat, Attempt: 1, Version: 1, Status: domain.RunRunning}
	must(t, f.store.CreateRun(f.ctx, run))
	_, err := f.store.AcquireLease(f.ctx, domain.LeaseKey{WorkspaceID: f.owner.WorkspaceID, Kind: "chat", ID: f.owner.OwnerID.String()},
		f.owner.OwnerID, "daemon", time.Minute)
	must(t, err)
	f.boxes.add("live", ports.ResourceOwner{WorkspaceID: f.owner.WorkspaceID, RunID: run.ID})
	if rep := f.pass(true); rep.RunsActive != 1 || len(f.boxes.removed) != 0 || !f.boxes.running["live"] {
		t.Fatalf("report: %+v, removed %v", rep, f.boxes.removed)
	}
}

func TestChatRunWithLiveTurnIsActive(t *testing.T) {
	f := setup(t)
	f.deps.Sessions = stopper{}
	run := domain.Run{ID: ports.NewID[domain.RunID](f.ids), Ownership: f.owner, Kind: domain.RunChat, Attempt: 1, Version: 1, Status: domain.RunRunning}
	must(t, f.store.CreateRun(f.ctx, run))
	_, err := f.store.AcquireLease(f.ctx, domain.LeaseKey{WorkspaceID: f.owner.WorkspaceID, Kind: "chat", ID: f.owner.OwnerID.String()},
		f.owner.OwnerID, "daemon", time.Minute)
	must(t, err)
	if rep := f.pass(false); rep.RunsActive != 1 || rep.RunsAbandoned != 0 {
		t.Fatalf("report: %+v", rep)
	}
}

func TestBlockedJobRequeuedAfterReconciliation(t *testing.T) {
	f := setup(t)
	j := f.job(domain.JobRunning)
	_, _, _ = f.attempt(j)
	// The dispatcher blocked the job because the attempt was not live.
	ev, err := j.Transition(domain.JobBlocked, f.clock.Now(), ReasonRunReconciliation, domain.UserID{})
	must(t, err)
	must(t, f.store.UpdateJob(f.ctx, j, 1, domain.Fence{}, ev))
	f.clock.Advance(2 * time.Minute)

	rep := f.pass(false)
	if rep.RunsAbandoned != 1 || rep.JobsRequeued != 1 {
		t.Fatalf("report: %+v", rep)
	}
	got, err := f.store.GetJob(f.ctx, f.owner.WorkspaceID, j.ID)
	must(t, err)
	if got.State != domain.JobQueued || got.ResumePhase != domain.JobRunning {
		t.Fatalf("job %s resume %s, want queued resuming running", got.State, got.ResumePhase)
	}
	adv := f.wakeups(ports.WakeJobAdvance)
	if len(adv) != 1 || len(f.wakeups(ports.WakeNotify)) != 1 {
		t.Fatalf("wake-ups: %+v", f.store.Wakeups())
	}
}

func TestBlockedJobWithOpenRunStaysBlocked(t *testing.T) {
	f := setup(t)
	j := f.job(domain.JobRunning)
	f.attempt(j)
	ev, err := j.Transition(domain.JobBlocked, f.clock.Now(), ReasonRunReconciliation, domain.UserID{})
	must(t, err)
	must(t, f.store.UpdateJob(f.ctx, j, 1, domain.Fence{}, ev))
	f.boxes.stopErr = errors.New("unconfirmed")
	f.clock.Advance(2 * time.Minute)

	if rep := f.pass(false); rep.JobsRequeued != 0 {
		t.Fatalf("report: %+v", rep)
	}
	got, err := f.store.GetJob(f.ctx, f.owner.WorkspaceID, j.ID)
	must(t, err)
	if got.State != domain.JobBlocked {
		t.Fatalf("job %s, want blocked", got.State)
	}
}

func TestCancellationPendingCancelsTaskAndWakesJob(t *testing.T) {
	f := setup(t)
	j := f.job(domain.JobRunning)
	task, _, _ := f.attempt(j)
	cev, ok := j.RequestCancel(domain.CancellationIntent{Reason: "user", RequestedAt: f.clock.Now()})
	if !ok {
		t.Fatal("cancel not recorded")
	}
	bev, err := j.Transition(domain.JobBlocked, f.clock.Now(), ReasonRunReconciliation, domain.UserID{})
	must(t, err)
	must(t, f.store.UpdateJob(f.ctx, j, 1, domain.Fence{}, cev, bev))
	f.clock.Advance(2 * time.Minute)

	rep := f.pass(false)
	if rep.RunsAbandoned != 1 || rep.JobsRequeued != 0 {
		t.Fatalf("report: %+v", rep)
	}
	gotTask, err := f.store.GetSubtask(f.ctx, f.owner.WorkspaceID, task.ID)
	must(t, err)
	if gotTask.State != domain.TaskCancelled {
		t.Fatalf("task %s, want cancelled", gotTask.State)
	}
	got, err := f.store.GetJob(f.ctx, f.owner.WorkspaceID, j.ID)
	must(t, err)
	if got.State != domain.JobBlocked || len(f.wakeups(ports.WakeJobAdvance)) != 1 {
		t.Fatalf("job %s wake-ups %+v", got.State, f.store.Wakeups())
	}
}

func TestStartupRestoresWakeups(t *testing.T) {
	f := setup(t)
	queued := f.job(domain.JobQueued)
	f.job(domain.JobCompleted)
	gated := f.job(domain.JobAwaitingApproval)
	gated.Gate = &domain.Gate{Kind: domain.GatePlan, Token: "t", OpenedAt: f.clock.Now(), ExpiresAt: f.clock.Now().Add(time.Hour)}
	gated.Version++
	must(t, f.store.UpdateJob(f.ctx, gated, 1, domain.Fence{}))
	f.job(domain.JobAwaitingApproval) // No expiry: never woken.
	publishing := f.job(domain.JobPublishing)
	_, _, err := f.store.CreateDelivery(f.ctx, domain.Delivery{
		ID: ports.NewID[domain.DeliveryID](f.ids), Ownership: f.owner, JobID: publishing.ID,
		Effect: domain.EffectDraftPR, Version: 1, Status: domain.DeliveryUncertain,
	})
	must(t, err)

	if rep := f.pass(false); rep.WakeupsRestored != 1 {
		t.Fatalf("periodic pass restores only uncertain deliveries: %+v", rep)
	}
	f.store.TakeWakeups()
	f.pass(true)
	adv := f.wakeups(ports.WakeJobAdvance)
	targets := []string{}
	for _, w := range adv {
		targets = append(targets, w.TargetID)
	}
	slices.Sort(targets)
	want := []string{queued.ID.String(), publishing.ID.String()}
	slices.Sort(want)
	if !slices.Equal(targets, want) {
		t.Fatalf("advance targets %v, want %v", targets, want)
	}
	gates := f.wakeups(ports.WakeGateExpire)
	if len(gates) != 1 || gates[0].TargetID != gated.ID.String() || !gates[0].RunAt.Equal(gated.Gate.ExpiresAt) {
		t.Fatalf("gate wake-ups: %+v", gates)
	}
	if d := f.wakeups(ports.WakeDeliveryReconcile); len(d) != 1 || d[0].TargetID != publishing.ID.String() {
		t.Fatalf("delivery wake-ups: %+v", d)
	}
}

func TestExpiredJobLeaseWakesJob(t *testing.T) {
	f := setup(t)
	j := f.job(domain.JobValidating)
	_, err := f.store.AcquireLease(f.ctx, domain.LeaseKey{WorkspaceID: f.owner.WorkspaceID, Kind: "job", ID: j.ID.String()},
		f.owner.OwnerID, "old-daemon", time.Minute)
	must(t, err)
	f.clock.Advance(2 * time.Minute)

	f.pass(false)
	if w := f.wakeups(ports.WakeJobAdvance); len(w) != 1 || w[0].TargetID != j.ID.String() {
		t.Fatalf("wake-ups: %+v", f.store.Wakeups())
	}
	expired, err := f.store.Recovery().ScanExpiredLeases(f.ctx, 0)
	must(t, err)
	if len(expired) != 0 {
		t.Fatalf("expired leases not cleared: %+v", expired)
	}
}

func TestOrphanResourceReconciliation(t *testing.T) {
	f := setup(t)
	ws := f.owner.WorkspaceID

	done := f.job(domain.JobRunning)
	_, doneRun, _ := f.attempt(done)
	f.clock.Advance(2 * time.Minute)
	f.pass(false) // Abandon the attempt; the job stays active.
	ev, err := done.Transition(domain.JobFailed, f.clock.Now(), "required_task_failed", domain.UserID{})
	must(t, err)
	must(t, f.store.UpdateJob(f.ctx, done, 1, domain.Fence{}, ev))
	f.boxes.running[doneRun.SandboxID] = true // A stray restart of the container.
	f.trees.add("/wt/done", ports.ResourceOwner{WorkspaceID: ws, JobID: done.ID}, true)

	active := f.job(domain.JobRunning)
	activeOwner := ports.ResourceOwner{WorkspaceID: ws, JobID: active.ID}
	f.trees.add("/wt/active", activeOwner, false)
	f.boxes.add("box-active", activeOwner)
	unknownJob := ports.ResourceOwner{WorkspaceID: ws, JobID: ports.NewID[domain.JobID](f.ids), RunID: ports.NewID[domain.RunID](f.ids)}
	f.trees.add("/wt/unrecorded", unknownJob, false)
	f.boxes.add("box-unrecorded", unknownJob)
	f.trees.add("/wt/unattributed", ports.ResourceOwner{}, false)
	f.boxes.add("box-unattributed", ports.ResourceOwner{})
	dirtyJob := f.job(domain.JobCancelled)
	f.trees.add("/wt/dirty", ports.ResourceOwner{WorkspaceID: ws, JobID: dirtyJob.ID}, true)

	// Within retention: the stray container is stopped but kept as evidence.
	rep := f.pass(false)
	if f.boxes.running[doneRun.SandboxID] || !f.trees.has("/wt/done") || rep.SandboxesRemoved != 0 || rep.WorktreesRemoved != 0 {
		t.Fatalf("within retention: %+v", rep)
	}

	f.clock.Advance(2 * time.Hour)
	f.deps.Preserver = preserver{f.trees, "/wt/dirty"} // The cancelled job's checkout cannot be preserved.
	rep, err = f.passErr(false)
	if err == nil {
		t.Fatal("expected the preservation failure to be reported")
	}
	if _, ok := f.boxes.boxes[doneRun.SandboxID]; ok || f.trees.has("/wt/done") || !slices.Contains(f.trees.preserved, "/wt/done") {
		t.Fatalf("inactive resources not removed: %+v", rep)
	}
	for _, path := range []string{"/wt/active", "/wt/unrecorded", "/wt/unattributed", "/wt/dirty"} {
		if !f.trees.has(path) {
			t.Fatalf("%s was removed", path)
		}
	}
	for _, id := range []string{"box-active", "box-unrecorded", "box-unattributed"} {
		if !f.boxes.running[id] {
			t.Fatalf("%s was stopped", id)
		}
	}
	if f.trees.forced {
		t.Fatal("a worktree removal was forced")
	}
}

func TestNewRequiresDependencies(t *testing.T) {
	f := setup(t)
	if _, err := New(Dependencies{}, f.opts); err == nil {
		t.Fatal("expected configuration error")
	}
	if _, err := New(f.deps, Options{}); err == nil {
		t.Fatal("expected holder error")
	}
}

func TestSandboxCreatedAfterTakeoverIsStopped(t *testing.T) {
	f := setup(t)
	j := f.job(domain.JobRunning)
	task, run, _ := f.attempt(j)
	f.clock.Advance(2 * time.Minute)
	late := ports.ResourceOwner{WorkspaceID: f.owner.WorkspaceID, JobID: j.ID, SubtaskID: task.ID, RunID: run.ID}
	f.boxes.onList = func(n int) {
		if n == 2 { // The old holder created another sandbox before noticing the takeover.
			f.boxes.add("box-late", late)
		}
	}
	lateStopped := false
	f.boxes.onStop = func(id string) {
		if id != "box-late" || lateStopped {
			return
		}
		lateStopped = true
		got, err := f.store.GetRun(f.ctx, f.owner.WorkspaceID, run.ID)
		must(t, err)
		if got.Status.Terminal() {
			t.Error("run finalized before the late sandbox was stopped")
		}
	}
	if rep := f.pass(false); rep.RunsAbandoned != 1 || !lateStopped {
		t.Fatalf("report: %+v", rep)
	}
	if f.boxes.running["box-late"] || f.boxes.running[run.SandboxID] {
		t.Fatal("attributed sandbox left running")
	}
}

func TestLeaseLostDuringCleanupKeepsRunOpen(t *testing.T) {
	f := setup(t)
	j := f.job(domain.JobRunning)
	_, run, _ := f.attempt(j)
	f.clock.Advance(2 * time.Minute)
	f.boxes.onStop = func(string) {
		// Cleanup outlives recovery's lease and another holder takes the job.
		f.clock.Advance(domain.DefaultLeaseTTL + time.Second)
		_, err := f.store.AcquireLease(f.ctx, domain.LeaseKey{WorkspaceID: f.owner.WorkspaceID, Kind: "job", ID: j.ID.String()},
			f.owner.OwnerID, "other", time.Hour)
		must(t, err)
	}
	if rep := f.pass(false); rep.RunsUncertain != 1 || rep.RunsAbandoned != 0 {
		t.Fatalf("report: %+v", rep)
	}
	got, err := f.store.GetRun(f.ctx, f.owner.WorkspaceID, run.ID)
	must(t, err)
	if got.Status.Terminal() || f.slotFree() {
		t.Fatal("run finalized or slot released after the lease was lost")
	}
}

func TestUnrecordedAttemptCheckoutIsRetired(t *testing.T) {
	f := setup(t)
	j := f.job(domain.JobRunning)
	task, run, old := f.attempt(j)
	// The old holder crashed after creating the checkout but before saving
	// WorktreePath.
	got, err := f.store.GetRun(f.ctx, f.owner.WorkspaceID, run.ID)
	must(t, err)
	next := got
	next.WorktreePath, next.Version = "", got.Version+1
	must(t, f.store.UpdateRun(f.ctx, next, got.Version, old[1].Fence()))
	f.clock.Advance(2 * time.Minute)

	f.deps.Preserver = preserver{w: f.trees, refuse: run.WorktreePath}
	if _, err := f.passErr(false); err != nil {
		t.Fatal(err)
	}
	gotTask, err := f.store.GetSubtask(f.ctx, f.owner.WorkspaceID, task.ID)
	must(t, err)
	if !f.trees.has(run.WorktreePath) || gotTask.State != domain.TaskRunning || f.slotFree() {
		t.Fatal("task requeued without retiring its unpreserved checkout")
	}

	f.deps.Preserver = preserver{w: f.trees}
	if rep := f.pass(false); rep.RunsAbandoned != 1 || rep.WorktreesRemoved != 1 {
		t.Fatalf("report: %+v", rep)
	}
	if f.trees.has(run.WorktreePath) || !slices.Contains(f.trees.preserved, run.WorktreePath) || f.trees.forced {
		t.Fatal("checkout not preserved and retired without force")
	}
}

func TestEnqueueFailureDoesNotStrandJob(t *testing.T) {
	f := setup(t)
	q := &flakyQueue{Queue: f.store, fail: 1}
	f.deps.Queue = q
	j := f.job(domain.JobRunning)
	_, run, _ := f.attempt(j)
	f.clock.Advance(2 * time.Minute)

	if _, err := f.passErr(false); err == nil {
		t.Fatal("expected the enqueue failure to be reported")
	}
	got, err := f.store.GetRun(f.ctx, f.owner.WorkspaceID, run.ID)
	must(t, err)
	if got.Status.Terminal() || f.slotFree() {
		t.Fatal("run finalized without its wake-up")
	}
	f.clock.Advance(domain.DefaultLeaseTTL + time.Second) // Recovery's own lease expires.
	if rep := f.pass(false); rep.RunsAbandoned != 1 || len(f.wakeups(ports.WakeJobAdvance)) != 1 {
		t.Fatalf("retry: %+v wake-ups %+v", rep, f.store.Wakeups())
	}
}

func TestExpiredLeaseKeptUntilWakeupEnqueued(t *testing.T) {
	f := setup(t)
	f.deps.Queue = &flakyQueue{Queue: f.store, fail: 1}
	j := f.job(domain.JobValidating)
	_, err := f.store.AcquireLease(f.ctx, domain.LeaseKey{WorkspaceID: f.owner.WorkspaceID, Kind: "job", ID: j.ID.String()},
		f.owner.OwnerID, "old-daemon", time.Minute)
	must(t, err)
	f.clock.Advance(2 * time.Minute)

	if _, err := f.passErr(false); err == nil {
		t.Fatal("expected the enqueue failure to be reported")
	}
	if len(f.store.Wakeups()) != 0 {
		t.Fatal("unexpected wake-up")
	}
	f.clock.Advance(domain.DefaultLeaseTTL + time.Second)
	f.pass(false)
	if w := f.wakeups(ports.WakeJobAdvance); len(w) != 1 || w[0].TargetID != j.ID.String() {
		t.Fatalf("wake-ups after retry: %+v", f.store.Wakeups())
	}
}

func TestFailedStartupRestoreIsRepeated(t *testing.T) {
	f := setup(t)
	q := &flakyQueue{Queue: f.store, fail: 1}
	f.deps.Queue = q
	j := f.job(domain.JobQueued)
	r, err := New(f.deps, f.opts)
	must(t, err)
	if _, err := r.Pass(f.ctx, true); err == nil {
		t.Fatal("expected the enqueue failure to be reported")
	}
	if _, err := r.Pass(f.ctx, false); err != nil {
		t.Fatal(err)
	}
	if w := f.wakeups(ports.WakeJobAdvance); len(w) != 1 || w[0].TargetID != j.ID.String() {
		t.Fatalf("wake-ups: %+v", f.store.Wakeups())
	}
	f.store.TakeWakeups()
	if _, err := r.Pass(f.ctx, false); err != nil || len(f.store.Wakeups()) != 0 {
		t.Fatalf("restore repeated after completing: %v %+v", err, f.store.Wakeups())
	}
}

func TestUncertainDeliveryIsOnlyWokenForReconciliation(t *testing.T) {
	f := setup(t)
	j := f.job(domain.JobPublishing)
	d, _, err := f.store.CreateDelivery(f.ctx, domain.Delivery{
		ID: ports.NewID[domain.DeliveryID](f.ids), Ownership: f.owner, JobID: j.ID,
		Effect: domain.EffectIssueComment, Version: 2, Status: domain.DeliveryUncertain,
	})
	must(t, err)
	for range 2 {
		f.pass(false)
		if w := f.wakeups(ports.WakeDeliveryReconcile); len(w) != 1 {
			t.Fatalf("reconcile wake-ups: %+v", w)
		}
		f.store.TakeWakeups() // The lookup ran but found nothing.
	}
	got, err := f.store.GetDelivery(f.ctx, f.owner.WorkspaceID, j.ID, d.Effect)
	must(t, err)
	if got != d {
		t.Fatalf("recovery modified the delivery: %+v", got)
	}
}

func TestLeakedSlotsReconciledAgainstRuns(t *testing.T) {
	f := setup(t)
	rs := &recStore{Store: f.store}
	f.deps.Store = rs
	ws := f.owner.WorkspaceID
	mk := func(status domain.RunStatus) domain.RunID {
		run := domain.Run{ID: ports.NewID[domain.RunID](f.ids), Ownership: f.owner, Kind: domain.RunChat, Attempt: 1, Version: 1, Status: status}
		must(t, f.store.CreateRun(f.ctx, run))
		return run.ID
	}
	terminal, open := mk(domain.RunSucceeded), mk(domain.RunStarting)
	_, err := f.store.AcquireLease(f.ctx, domain.LeaseKey{WorkspaceID: ws, Kind: "chat", ID: f.owner.OwnerID.String()},
		f.owner.OwnerID, "daemon", time.Hour)
	must(t, err)
	stale, fresh := ports.NewID[domain.RunID](f.ids), ports.NewID[domain.RunID](f.ids)
	now := f.clock.Now()
	f.deps.Slots = slotList{
		{WorkspaceID: ws, Pool: ports.PoolChat, Holder: terminal, ReservedAt: now.Add(-time.Hour)},
		{WorkspaceID: ws, Pool: ports.PoolChat, Holder: open, ReservedAt: now.Add(-time.Hour)},
		{WorkspaceID: ws, Pool: ports.PoolChat, Holder: stale, ReservedAt: now.Add(-time.Hour)},
		{WorkspaceID: ws, Pool: ports.PoolChat, Holder: fresh, ReservedAt: now},
	}
	if rep := f.pass(false); rep.SlotsReleased != 2 {
		t.Fatalf("report: %+v", rep)
	}
	slices.SortFunc(rs.released, func(a, b domain.RunID) int {
		if a.String() < b.String() {
			return -1
		}
		return 1
	})
	want := []domain.RunID{terminal, stale}
	slices.SortFunc(want, func(a, b domain.RunID) int {
		if a.String() < b.String() {
			return -1
		}
		return 1
	})
	if !slices.Equal(rs.released, want) {
		t.Fatalf("released %v, want %v", rs.released, want)
	}
}

func TestPreviousBootHolderReclaimedAtStartup(t *testing.T) {
	f := setup(t)
	f.opts.LaunchGrace = time.Hour
	j := f.job(domain.JobRunning)
	_, run, _ := f.attempt(j) // Leases held by "old-daemon": boot unknown.
	f.clock.Advance(2 * time.Minute)
	if rep := f.pass(true); rep.RunsQuiescing != 1 || rep.RunsAbandoned != 0 || !f.boxes.running[run.SandboxID] {
		t.Fatalf("unknown-boot holder reclaimed at startup: %+v", rep)
	}

	g := setup(t)
	g.opts.LaunchGrace = time.Hour
	j = g.job(domain.JobRunning)
	ws := g.owner.WorkspaceID
	_, run, _ = g.attempt(j)
	for _, k := range []domain.LeaseKey{{WorkspaceID: ws, Kind: "job", ID: j.ID.String()}, {WorkspaceID: ws, Kind: "run", ID: run.ID.String()}} {
		// Re-take the leases under previous-boot identities.
		g.clock.Advance(2 * time.Minute)
		_, err := g.store.AcquireLease(g.ctx, k, g.owner.OwnerID, HolderID("dispatch", "boot-1"), time.Minute)
		must(t, err)
	}
	g.clock.Advance(2 * time.Minute)
	if rep := g.pass(false); rep.RunsQuiescing != 1 || rep.RunsAbandoned != 0 {
		t.Fatalf("periodic pass skipped the grace: %+v", rep)
	}
	if rep := g.pass(true); rep.RunsAbandoned != 1 || g.boxes.running[run.SandboxID] || !g.slotFree() {
		t.Fatalf("previous-boot holder not reclaimed at startup: %+v", rep)
	}
}

func TestSameBootHolderNotReclaimedAtStartup(t *testing.T) {
	f := setup(t)
	f.opts.LaunchGrace = time.Hour
	j := f.job(domain.JobRunning)
	f.attemptNoLeases(j)
	// A component of this boot started launching, then its lease expired.
	_, err := f.store.AcquireLease(f.ctx, domain.LeaseKey{WorkspaceID: f.owner.WorkspaceID, Kind: "job", ID: j.ID.String()},
		f.owner.OwnerID, HolderID("dispatch", "boot-2"), time.Minute)
	must(t, err)
	f.clock.Advance(2 * time.Minute)
	if rep := f.pass(true); rep.RunsQuiescing != 1 || rep.RunsAbandoned != 0 {
		t.Fatalf("same-boot holder reclaimed: %+v", rep)
	}
}

func TestGraceReclaimsOnlyAfterQuietPeriod(t *testing.T) {
	f := setup(t)
	f.opts.LaunchGrace = 10 * time.Minute
	j := f.job(domain.JobRunning)
	task, run, _ := f.attempt(j)
	f.clock.Advance(2 * time.Minute)

	if rep := f.pass(false); rep.RunsQuiescing != 1 || f.boxes.running[run.SandboxID] == false || f.slotFree() {
		t.Fatalf("reclaimed before the grace: %+v", rep)
	}
	f.clock.Advance(6 * time.Minute)
	// The old holder's in-flight create lands during the grace.
	f.boxes.add("box-late", ports.ResourceOwner{WorkspaceID: f.owner.WorkspaceID, JobID: j.ID, SubtaskID: task.ID, RunID: run.ID})
	f.clock.Advance(6 * time.Minute)
	if rep := f.pass(false); rep.RunsQuiescing != 1 || rep.RunsAbandoned != 0 {
		t.Fatalf("new resource did not restart the grace: %+v", rep)
	}
	f.clock.Advance(9 * time.Minute)
	if rep := f.pass(false); rep.RunsQuiescing != 1 {
		t.Fatalf("reclaimed before the restarted grace: %+v", rep)
	}
	f.clock.Advance(2 * time.Minute)
	if rep := f.pass(false); rep.RunsAbandoned != 1 || f.boxes.running["box-late"] || f.boxes.running[run.SandboxID] || !f.slotFree() {
		t.Fatalf("not reclaimed after a quiet grace: %+v", rep)
	}
	if len(f.observed) != 0 {
		t.Fatalf("observation not cleared: %+v", f.observed)
	}
}
