package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/quota"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/fake"
)

var baseSHA = strings.Repeat("a", 40)

type fixture struct {
	ctx   context.Context
	clock *portstest.Clock
	ids   *portstest.IDs
	store *portstest.Store
	job   domain.Job
	tasks map[string]domain.SubtaskID
	d     *Dispatcher
	f     *adapters
}

func setup(t *testing.T, specs ...domain.PlanTask) *fixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	clock := portstest.NewClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	f := &fixture{ctx: ctx, clock: clock, store: portstest.NewStore(clock), ids: &portstest.IDs{}, tasks: make(map[string]domain.SubtaskID)}
	owner := domain.Ownership{WorkspaceID: ports.NewID[domain.WorkspaceID](f.ids), OwnerID: ports.NewID[domain.UserID](f.ids)}
	project := domain.Project{
		ID: ports.NewID[domain.ProjectID](f.ids), Ownership: owner, BaseRef: "main",
		Repository: domain.Repository{ID: 1, Owner: "example", Name: "dispatcher-tests"},
	}
	f.job = domain.Job{
		ID: ports.NewID[domain.JobID](f.ids), Ownership: owner, ProjectID: project.ID,
		RequestID: ports.NewID[domain.RequestID](f.ids), RepositoryID: project.Repository.ID,
		BaseSHA: baseSHA, PlanRevision: 1, State: domain.JobRunning, Version: 1, CreatedAt: clock.Now(),
	}
	must(t, f.store.CreateProject(ctx, project))
	_, _, err := f.store.CreateRequest(ctx, domain.Request{
		ID: f.job.RequestID, Ownership: owner, ProjectID: project.ID,
		Source: domain.SourceRef{Source: domain.SourceSystem, Key: "test-request"},
	})
	must(t, err)
	must(t, f.store.CreateJob(ctx, f.job))
	for _, spec := range specs {
		id := ports.NewID[domain.SubtaskID](f.ids)
		f.tasks[spec.ID] = id
		must(t, f.store.CreateSubtasks(ctx, domain.Subtask{
			ID: id, Ownership: owner, JobID: f.job.ID, Key: spec.ID, Spec: spec,
			PlanRevision: 1, State: domain.TaskPending, Version: 1,
		}))
	}
	caps := fake.DefaultCapabilities(workers.ACP)
	caps.CredentialRef = "test-account"
	w := fake.New(fake.Options{Transport: workers.ACP, Capabilities: &caps})
	registry, err := workers.NewRegistry(workers.Registration{Transport: workers.ACP, Worker: w})
	must(t, err)
	dir, err := os.Getwd()
	must(t, err)
	f.f = &adapters{
		dir: dir, refs: make(map[string]string), trees: make(map[string]ports.Worktree), sandboxes: make(map[string]ports.Sandbox),
		accountCapacity: 2, provider: fake.Provider,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracker, err := quota.New(f.store, f.clock, f.ids, quota.Config{}, nil, logger)
	must(t, err)
	f.d, err = New(Dependencies{
		Store: f.store, Worktrees: f.f, Sandboxes: f.f, Selector: registry, Routing: f.f,
		Signals: QuotaSignals{Tracker: tracker}, Clock: f.clock, IDs: f.ids, Logger: logger,
	}, Options{
		Holder: "test", LeaseTTL: time.Minute, Heartbeat: 40 * time.Millisecond, PollInterval: 5 * time.Millisecond,
		Capacity: config.Capacity{
			Work: config.Pool{Global: 4, Workspace: 2, Provider: 4, Account: 2},
			Chat: config.Pool{Global: 1, Workspace: 1, Provider: 1, Account: 1},
		},
	})
	must(t, err)
	return f
}

func spec(id, owned string, deps ...string) domain.PlanTask {
	return domain.PlanTask{ID: id, OwnedPaths: []string{owned}, DependsOn: deps}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type pass struct {
	result []Result
	err    error
}

func (f *fixture) async() <-chan pass {
	out := make(chan pass, 1)
	go func() {
		result, err := f.d.Dispatch(f.ctx, JobRef{WorkspaceID: f.job.WorkspaceID, JobID: f.job.ID})
		out <- pass{result, err}
	}()
	return out
}

func recv[T any](t *testing.T, f *fixture, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
		var zero T
		return zero
	}
}

func (f *fixture) dispatch(t *testing.T) Result {
	t.Helper()
	p := recv(t, f, f.async())
	must(t, p.err)
	if len(p.result) != 1 {
		t.Fatalf("dispatch results: %+v", p.result)
	}
	return p.result[0]
}

func (f *fixture) task(t *testing.T, key string) domain.Subtask {
	t.Helper()
	task, err := f.store.GetSubtask(f.ctx, f.job.WorkspaceID, f.tasks[key])
	must(t, err)
	return task
}

func (f *fixture) advance(t *testing.T, mutate func(*domain.Job, domain.Fence) []domain.JobEvent) {
	t.Helper()
	job, err := f.store.GetJob(f.ctx, f.job.WorkspaceID, f.job.ID)
	must(t, err)
	key := domain.LeaseKey{WorkspaceID: job.WorkspaceID, Kind: "job", ID: job.ID.String()}
	l, err := f.store.AcquireLease(f.ctx, key, job.OwnerID, "next-stage", time.Minute)
	must(t, err)
	defer func() { must(t, f.store.ReleaseLease(f.ctx, key, l.Token)) }()
	v := job.Version
	events := mutate(&job, l.Fence())
	must(t, f.store.UpdateJob(f.ctx, job, v, l.Fence(), events...))
}

func (f *fixture) resume(t *testing.T, at time.Time) {
	t.Helper()
	f.clock.Set(at)
	f.advance(t, func(j *domain.Job, _ domain.Fence) []domain.JobEvent {
		event, err := j.Transition(domain.JobRunning, at, "", domain.UserID{})
		must(t, err)
		return []domain.JobEvent{event}
	})
}

func TestDispatchSerializesOwnershipAndWaitsForIntegration(t *testing.T) {
	f := setup(t, spec("e", "infra/"), spec("d", "docs/", "a"), spec("c", "net/"), spec("b", "src/a.go"), spec("a", "src/"))
	started := make(chan workers.StartRequest, 5)
	release := make(chan struct{})
	f.f.start = func(ctx context.Context, w workers.Worker, req workers.StartRequest) (workers.Session, error) {
		started <- req
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
		}
		return w.Start(ctx, req)
	}
	out := f.async()
	batch := []workers.TaskID{recv(t, f, started).TaskID, recv(t, f, started).TaskID}
	expected := []workers.TaskID{workers.TaskID(f.tasks["a"].String()), workers.TaskID(f.tasks["c"].String())}
	slices.Sort(batch)
	slices.Sort(expected)
	if !slices.Equal(batch, expected) {
		t.Fatalf("first batch %v, want %v", batch, expected)
	}
	if f.task(t, "b").Attempts != 0 || f.task(t, "d").Attempts != 0 || f.task(t, "e").Attempts != 0 {
		t.Fatal("ineligible task consumed an attempt")
	}
	ok, err := f.store.ReserveSlot(f.ctx, ports.SlotRequest{
		Pool: ports.PoolChat, WorkspaceID: f.job.WorkspaceID, Provider: string(fake.Provider), AccountRef: "test-account",
		Holder: ports.NewID[domain.RunID](f.ids),
	}, ports.SlotLimits{Global: 1, Workspace: 1, Provider: 1, Account: 1})
	must(t, err)
	if !ok {
		t.Fatal("work borrowed chat capacity")
	}
	close(release)
	p := recv(t, f, out)
	must(t, p.err)
	if !p.result[0].NeedsIntegration || f.task(t, "b").State != domain.TaskSucceeded || f.task(t, "d").Attempts != 0 {
		t.Fatalf("unexpected result %+v", p)
	}

	newHead := strings.Repeat("b", 40)
	f.advance(t, func(j *domain.Job, fence domain.Fence) []domain.JobEvent {
		a := f.task(t, "a")
		v := a.Version
		must(t, a.Transition(domain.TaskIntegrated, f.clock.Now(), "integrated"))
		must(t, f.store.UpdateSubtask(f.ctx, a, v, fence))
		must(t, f.f.UpdateRef(f.ctx, domain.Repository{}, "refs/heads/munibot/job/"+j.ID.String(), j.HeadSHA, newHead))
		j.HeadSHA = newHead
		j.Version++
		return nil
	})
	f.dispatch(t)
	d := f.task(t, "d")
	if d.State != domain.TaskSucceeded || d.ParentSHA != newHead {
		t.Fatalf("dependent task did not start at integrated head: %+v", d)
	}
}

func TestDispatchRetriesFreshAttemptsOnSameRoute(t *testing.T) {
	f := setup(t, spec("a", "src/"))
	f.f.start = func(context.Context, workers.Worker, workers.StartRequest) (workers.Session, error) {
		return nil, &workers.Error{Kind: workers.ErrNetworkFailure}
	}
	for _, delay := range []time.Duration{5 * time.Second, 30 * time.Second} {
		result := f.dispatch(t)
		if result.State != domain.JobQueued || !result.WakeAt.Equal(f.clock.Now().Add(delay)) {
			t.Fatalf("retry result: %+v", result)
		}
		f.resume(t, result.WakeAt)
	}
	if result := f.dispatch(t); result.State != domain.JobFailed {
		t.Fatalf("required task did not fail after retry exhaustion: %+v", result)
	}
	runs, err := f.store.ListRuns(f.ctx, f.job.WorkspaceID, f.job.ID)
	must(t, err)
	if len(runs) != 3 || runs[2].FailureCategory != "retry_exhausted" {
		t.Fatalf("attempt history: %+v", runs)
	}
	for i, r := range runs {
		if r.Attempt != i+1 || r.Selected != runs[0].Selected || r.Branch != runs[0].Branch ||
			r.CheckpointSHA != baseSHA || r.SessionRef != "" {
			t.Fatalf("unexpected retry identity: %+v", r)
		}
	}
}

func TestDispatchRetriesPostgresJobVersionRaceBeforeCreatingResources(t *testing.T) {
	f := setup(t, spec("a", "src/"))
	jobs := &racingJobWrites{JobRepository: f.store}
	f.d.Store = replacedJobs{Store: f.store, jobs: jobs}
	if result := f.dispatch(t); !result.NeedsIntegration || !jobs.raced.Load() || f.task(t, "a").Attempts != 1 {
		t.Fatalf("job CAS race interrupted dispatch: %+v", result)
	}
}

type replacedJobs struct {
	Store
	jobs ports.JobRepository
}

func (s replacedJobs) Jobs() ports.JobRepository { return s.jobs }

type racingJobWrites struct {
	ports.JobRepository
	raced atomic.Bool
}

func (r *racingJobWrites) UpdateJob(ctx context.Context, job domain.Job, v int64, fence domain.Fence, e ...domain.JobEvent) error {
	if v == 2 && r.raced.CompareAndSwap(false, true) {
		return domain.Permanent(domain.KindConflict, "version_mismatch", "concurrent job change", nil)
	}
	return r.JobRepository.UpdateJob(ctx, job, v, fence, e...)
}

func TestDispatchWaitsForTypedQuotaDeadline(t *testing.T) {
	f := setup(t, spec("a", "src/"))
	deadline := f.clock.Now().Add(time.Hour)
	f.f.start = func(ctx context.Context, _ workers.Worker, req workers.StartRequest) (workers.Session, error) {
		caps := fake.DefaultCapabilities(workers.ACP)
		caps.CredentialRef = req.CredentialRef
		return fake.New(fake.Options{Transport: workers.ACP, Capabilities: &caps, Script: []workers.Event{
			{Kind: workers.EventQuota, Limit: &workers.Limit{ResetAt: &deadline}},
		}}).Start(ctx, req)
	}
	result := f.dispatch(t)
	task := f.task(t, "a")
	if result.State != domain.JobQueued || !result.WakeAt.Equal(deadline) || task.State != domain.TaskWaiting || task.Attempts != 1 {
		t.Fatalf("quota did not park without charging a replacement attempt: %+v, %+v", result, task)
	}
}

func TestDispatchBlocksUnavailableOrUnshareableRoutes(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*adapters)
		code string
	}{
		{"missing-provider", func(a *adapters) { a.provider = workers.ProviderCodex }, "provider_unavailable"},
		{"chat-exhausts-account", func(a *adapters) { a.shareChat, a.accountCapacity = true, 1 }, "dispatch_configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, spec("a", "src/"))
			tc.edit(f.f)
			r := f.dispatch(t)
			job, err := f.store.GetJob(f.ctx, f.job.WorkspaceID, f.job.ID)
			must(t, err)
			if r.State != domain.JobBlocked || job.HoldReason != tc.code || f.task(t, "a").Attempts != 0 {
				t.Fatalf("result %+v, hold=%q", r, job.HoldReason)
			}
		})
	}
}

func TestDispatchStartsSandboxedHeadlessRouteWithoutMediation(t *testing.T) {
	f := setup(t, spec("a", "src/"))
	caps := fake.DefaultCapabilities(fake.Headless)
	caps.CredentialRef = "test-account"
	caps.Features[workers.FeaturePermissionRequests] = workers.Unsupported
	caps.Features[workers.FeaturePermissionPause] = workers.Unsupported
	w := fake.New(fake.Options{Transport: fake.Headless, Capabilities: &caps})
	reg, err := workers.NewRegistry(workers.Registration{Transport: fake.Headless, Worker: w})
	must(t, err)
	f.d.Selector = reg
	f.f.headless = fake.Headless
	start := make(chan workers.StartRequest, 1)
	f.f.start = func(ctx context.Context, w workers.Worker, req workers.StartRequest) (workers.Session, error) {
		start <- req
		return w.Start(ctx, req)
	}
	f.dispatch(t)
	req := recv(t, f, start)
	if req.Transport != fake.Headless || req.Policy.RequirePermissionMediation || req.Policy.Role != workers.RoleDelegated {
		t.Fatalf("start request = %+v", req)
	}
}

func TestDispatchStopsBeforeReleasingCapacity(t *testing.T) {
	for _, scenario := range []string{"cancelled", "uncertain-stop", "lease-lost"} {
		t.Run(scenario, func(t *testing.T) {
			f := setup(t, spec("a", "src/"))
			f.d.opts.Capacity.Work.Account = 1
			started := make(chan struct{}, 1)
			f.f.start = func(ctx context.Context, _ workers.Worker, _ workers.StartRequest) (workers.Session, error) {
				started <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			confirmed := make(chan bool, 1)
			f.f.stop = func(ctx context.Context) error {
				free, err := f.reserveProbe(ctx)
				confirmed <- !free && err == nil
				if scenario == "uncertain-stop" {
					return errors.New("stop uncertain")
				}
				return nil
			}
			out := f.async()
			recv(t, f, started)
			if scenario == "lease-lost" {
				f.clock.Advance(2 * time.Minute)
			} else {
				j, err := f.store.GetJob(f.ctx, f.job.WorkspaceID, f.job.ID)
				must(t, err)
				version := j.Version
				event, _ := j.RequestCancel(domain.CancellationIntent{RequestedAt: f.clock.Now(), ActorUserID: j.OwnerID})
				must(t, f.store.UpdateJob(f.ctx, j, version, domain.Fence{}, event))
			}
			if !recv(t, f, confirmed) {
				t.Fatal("attempt's slot was released before process stop")
			}
			p := recv(t, f, out)
			free, err := f.reserveProbe(f.ctx)
			must(t, err)
			switch scenario {
			case "cancelled":
				must(t, p.err)
				if !free || p.result[0].State != domain.JobCancelled || f.task(t, "a").State != domain.TaskCancelled {
					t.Fatalf("cancellation result %+v, slot available %t", p, free)
				}
			case "uncertain-stop":
				if !errors.Is(p.err, errCleanup) || !p.result[0].RecoveryRequired || p.result[0].State != domain.JobBlocked || free {
					t.Fatalf("uncertain cleanup result %+v, slot available %t", p, free)
				}
			case "lease-lost":
				if !errors.Is(p.err, errLeaseLost) || !p.result[0].RecoveryRequired || free || f.task(t, "a").State != domain.TaskRunning {
					t.Fatalf("expired worker finalized state: %+v, slot available %t", p, free)
				}
			}
			f.f.mu.Lock()
			defer f.f.mu.Unlock()
			if len(f.f.trees) != 1 {
				t.Fatal("dispatcher destroyed checkout evidence")
			}
		})
	}
}

func TestWorkerCleanupUncertainRetainsRunAndSlot(t *testing.T) {
	for _, withError := range []bool{false, true} {
		t.Run(fmt.Sprint(withError), func(t *testing.T) {
			f := setup(t, spec("a", "src/"))
			result := &workers.SessionResult{Outcome: workers.OutcomeSuccess, CleanupUncertain: true}
			if withError {
				result.Outcome = workers.OutcomeFailed
				result.Error = &workers.Error{Kind: workers.ErrNetworkFailure, Retryable: true}
			}
			f.f.start = func(ctx context.Context, _ workers.Worker, req workers.StartRequest) (workers.Session, error) {
				caps := fake.DefaultCapabilities(workers.ACP)
				caps.CredentialRef = req.CredentialRef
				return fake.New(fake.Options{Transport: workers.ACP, Capabilities: &caps, Script: []workers.Event{
					{Kind: workers.EventSessionFinished, Result: result},
				}}).Start(ctx, req)
			}
			p := recv(t, f, f.async())
			free, err := f.reserveProbe(f.ctx)
			must(t, err)
			runs, err := f.store.ListRuns(f.ctx, f.job.WorkspaceID, f.job.ID)
			must(t, err)
			if !errors.Is(p.err, errCleanup) || !p.result[0].RecoveryRequired || p.result[0].State != domain.JobBlocked ||
				free || len(runs) != 1 || runs[0].Status != domain.RunRunning || f.task(t, "a").Attempts != 1 {
				t.Fatalf("uncertain cleanup finalized or retried: %+v, runs=%+v, slot available=%t", p, runs, free)
			}
		})
	}
}

func TestAdmissionFailureDoesNotCancelHealthyAttempt(t *testing.T) {
	for _, source := range []string{"route", "quota"} {
		t.Run(source, func(t *testing.T) {
			f := setup(t, spec("a", "src/"), spec("b", "docs/"))
			f.d.opts.Capacity.Work.Account = 1
			started, release := make(chan struct{}), make(chan struct{})
			faultSeen := make(chan struct{}, 1)
			var faultActive atomic.Bool
			f.f.start = func(ctx context.Context, w workers.Worker, req workers.StartRequest) (workers.Session, error) {
				if req.TaskID == workers.TaskID(f.tasks["a"].String()) {
					faultActive.Store(true)
					close(started)
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-release:
					}
				}
				return w.Start(ctx, req)
			}
			markFault := func() error {
				select {
				case faultSeen <- struct{}{}:
				default:
				}
				return domain.Transient(domain.KindUnavailable, "probe_unavailable", "probe unavailable", nil)
			}
			if source == "route" {
				f.f.routeError = func(task domain.Subtask) error {
					if task.Key == "b" && faultActive.Load() {
						return markFault()
					}
					return nil
				}
			} else {
				f.d.Signals = faultyHold{Signals: f.d.Signals, failure: func() error {
					if faultActive.Load() {
						return markFault()
					}
					return nil
				}}
			}
			out := f.async()
			recv(t, f, started)
			recv(t, f, faultSeen)
			close(release)
			p := recv(t, f, out)
			must(t, p.err)
			free, err := f.reserveProbe(f.ctx)
			must(t, err)
			if !free || p.result[0].RecoveryRequired || !p.result[0].NeedsIntegration || p.result[0].WakeAt.IsZero() ||
				f.task(t, "a").State != domain.TaskSucceeded || f.task(t, "b").Attempts != 0 {
				t.Fatalf("failed admission disrupted active work: %+v, slot available=%t", p, free)
			}
		})
	}
}

type faultyHold struct {
	Signals
	failure func() error
}

func (s faultyHold) Hold(ctx context.Context, owner domain.Ownership, route domain.WorkerRoute) (Hold, error) {
	if err := s.failure(); err != nil {
		return Hold{}, err
	}
	return s.Signals.Hold(ctx, owner, route)
}

func TestQuotaRecheckFailureFinishesUnstartedAttempt(t *testing.T) {
	f := setup(t, spec("a", "src/"))
	var calls atomic.Int32
	f.d.Signals = faultyHold{Signals: f.d.Signals, failure: func() error {
		if calls.Add(1) >= 3 {
			return errors.New("quota read unavailable")
		}
		return nil
	}}
	p := f.dispatch(t)
	free, err := f.reserveProbe(f.ctx)
	must(t, err)
	runs, err := f.store.ListRuns(f.ctx, f.job.WorkspaceID, f.job.ID)
	must(t, err)
	if !free || p.RecoveryRequired || p.WakeAt.IsZero() || len(runs) != 1 || runs[0].Status != domain.RunIncomplete ||
		f.task(t, "a").State != domain.TaskPending {
		t.Fatalf("quota recheck orphaned or failed the attempt: %+v, runs=%+v, slot available=%t", p, runs, free)
	}
}

func TestDispatchAuditsRequiredDenialWithoutPersistingRawPayload(t *testing.T) {
	f := setup(t, spec("a", "src/"))
	f.f.start = func(ctx context.Context, _ workers.Worker, req workers.StartRequest) (workers.Session, error) {
		caps := fake.DefaultCapabilities(workers.ACP)
		caps.CredentialRef = req.CredentialRef
		return fake.New(fake.Options{Transport: workers.ACP, Capabilities: &caps, Script: []workers.Event{
			{Kind: workers.EventProgress, Text: "untrusted fixture content", ProviderEventID: "untrusted-id"},
			{Kind: workers.EventPermissionRequested, Permission: &workers.PermissionRequest{
				ID: "synthetic-request", Operation: "secret.read", Resource: "synthetic-sensitive-path", Required: true,
				ExpiresAt: f.clock.Now().Add(time.Hour),
			}},
		}}).Start(ctx, req)
	}
	if r := f.dispatch(t); r.State != domain.JobFailed {
		t.Fatalf("required denial did not fail dispatch: %+v", r)
	}
	audit, err := f.store.ListAudit(f.ctx, f.job.WorkspaceID, ports.AuditFilter{})
	must(t, err)
	if len(audit) != 1 || audit[0].Decision != domain.DecisionDeny {
		t.Fatalf("audit: %+v", audit)
	}
	runs, err := f.store.ListRuns(f.ctx, f.job.WorkspaceID, f.job.ID)
	must(t, err)
	if len(runs) != 1 || runs[0].FailureCategory != string(workers.ErrPermissionDenied) {
		t.Fatalf("runs: %+v", runs)
	}
	events, err := f.store.ListWorkerEvents(f.ctx, f.job.WorkspaceID, runs[0].ID, 0, 10)
	must(t, err)
	if len(events) < 3 || strings.Contains(fmt.Sprint(events, audit), "untrusted") ||
		strings.Contains(fmt.Sprint(events, audit), "synthetic-sensitive-path") {
		t.Fatalf("raw content reached persistence: %+v %+v", events, audit)
	}
}

func (f *fixture) reserveProbe(ctx context.Context) (bool, error) {
	return f.store.ReserveSlot(ctx, ports.SlotRequest{
		Pool: ports.PoolWork, WorkspaceID: f.job.WorkspaceID, Provider: string(fake.Provider), AccountRef: "test-account",
		Holder: ports.NewID[domain.RunID](f.ids),
	}, ports.SlotLimits{Global: 4, Workspace: 2, Provider: 4, Account: 1})
}

type adapters struct {
	mu              sync.Mutex
	dir             string
	refs            map[string]string
	trees           map[string]ports.Worktree
	sandboxes       map[string]ports.Sandbox
	start           func(context.Context, workers.Worker, workers.StartRequest) (workers.Session, error)
	stop            func(context.Context) error
	exec            func(string, ports.ExecSpec) ports.ExecResult
	execs           [][]string
	routeError      func(domain.Subtask) error
	provider        workers.ProviderID
	headless        workers.Transport
	accountCapacity int
	shareChat       bool
}

func (a *adapters) CreateWorktree(_ context.Context, s ports.WorktreeSpec) (ports.Worktree, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	tree := ports.Worktree{Owner: s.Owner, Path: a.dir + "/" + s.Owner.RunID.String(), Branch: s.Branch, HeadSHA: s.StartSHA}
	a.trees[tree.Path], a.refs[tree.Branch] = tree, tree.HeadSHA
	return tree, nil
}

func (a *adapters) ResolveRef(_ context.Context, _ domain.Repository, ref string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	sha, ok := a.refs[ref]
	if !ok {
		return "", domain.ErrNotFound
	}
	return sha, nil
}

func (a *adapters) UpdateRef(_ context.Context, _ domain.Repository, ref, old, new string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refs[ref] != old {
		return domain.ErrConflict
	}
	a.refs[ref] = new
	return nil
}

func (a *adapters) RemoveWorktree(_ context.Context, path string, force bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if force {
		return errors.New("unexpected force")
	}
	delete(a.trees, path)
	return nil
}

func (a *adapters) CreateSandbox(_ context.Context, s ports.SandboxSpec) (ports.Sandbox, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	sandbox := ports.Sandbox{ID: s.Owner.RunID.String(), Owner: s.Owner}
	a.sandboxes[sandbox.ID] = sandbox
	return sandbox, nil
}

func (a *adapters) ListSandboxes(context.Context) ([]ports.Sandbox, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []ports.Sandbox
	for _, s := range a.sandboxes {
		out = append(out, s)
	}
	return out, nil
}

func (a *adapters) StopSandbox(ctx context.Context, _ string, _ time.Duration) error {
	if a.stop != nil {
		return a.stop(ctx)
	}
	return nil
}

func (a *adapters) Exec(_ context.Context, id string, spec ports.ExecSpec) (ports.ExecResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.sandboxes[id]; !ok {
		return ports.ExecResult{}, domain.ErrNotFound
	}
	a.execs = append(a.execs, spec.Argv)
	if a.exec == nil {
		return ports.ExecResult{}, nil
	}
	return a.exec(id, spec), nil
}

func (a *adapters) RemoveSandbox(_ context.Context, id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sandboxes, id)
	return nil
}

func (a *adapters) Resolve(_ context.Context, _ domain.Job, _ domain.Project, task domain.Subtask, _ domain.WorkerRoute) (Route, error) {
	if a.routeError != nil {
		if err := a.routeError(task); err != nil {
			return Route{}, err
		}
	}
	return Route{
		Selection:  workers.SelectionRequest{Provider: a.provider, CredentialRef: "test-account", Headless: a.headless},
		WorkingDir: "/workspace", VerifiedProvider: 4, VerifiedAccount: a.accountCapacity, SharedChatAccount: a.shareChat,
	}, nil
}

func (a *adapters) Bind(_ context.Context, s workers.Selection, sandbox ports.Sandbox) (workers.Worker, error) {
	if sandbox.ID == "" {
		return nil, errors.New("worker would start outside sandbox")
	}
	if a.start == nil {
		return s.Worker, nil
	}
	return startWorker{Worker: s.Worker, start: a.start}, nil
}

type startWorker struct {
	workers.Worker
	start func(context.Context, workers.Worker, workers.StartRequest) (workers.Session, error)
}

func (s startWorker) Start(ctx context.Context, req workers.StartRequest) (workers.Session, error) {
	return s.start(ctx, s.Worker, req)
}

// fakeGit scripts the post-session commit: HEAD is on head, the worktree has
// uncommitted changes when dirty, and a commit advances the task branch (as
// the sandbox import would) to committed.
func (a *adapters) fakeGit(head string, dirty bool, committed string) {
	a.exec = func(_ string, spec ports.ExecSpec) ports.ExecResult {
		args := spec.Argv[5:]
		switch args[0] {
		case "symbolic-ref":
			return ports.ExecResult{Output: head + "\n"}
		case "diff":
			if dirty {
				return ports.ExecResult{ExitCode: 1}
			}
		case "commit":
			a.refs[strings.TrimPrefix(head, "refs/heads/")] = committed
		}
		return ports.ExecResult{}
	}
}

func TestDispatchTellsImplementerToCommitAndCommitsLeftovers(t *testing.T) {
	f := setup(t, domain.PlanTask{ID: "a", Title: "Add feature", Instructions: "Implement it.", OwnedPaths: []string{"src/"}})
	committed := strings.Repeat("c", 40)
	var branch string
	start := make(chan workers.StartRequest, 1)
	f.f.start = func(ctx context.Context, w workers.Worker, req workers.StartRequest) (workers.Session, error) {
		f.f.mu.Lock()
		for b := range f.f.refs {
			if strings.HasPrefix(b, "munibot/task/") {
				branch = b
			}
		}
		f.f.mu.Unlock()
		f.f.fakeGit("refs/heads/"+branch, true, committed)
		start <- req
		return w.Start(ctx, req)
	}
	stopped := false
	f.f.stop = func(context.Context) error { stopped = true; return nil }
	f.dispatch(t)
	req := recv(t, f, start)
	if !strings.HasPrefix(req.Prompt, "Implement it.") || !strings.Contains(req.Prompt, "commit all of your changes to the current Git branch") {
		t.Fatalf("prompt = %q", req.Prompt)
	}
	if !stopped {
		t.Fatal("sandbox was not stopped")
	}
	want := [][]string{
		{"symbolic-ref", "-q", "HEAD"}, {"add", "-A"}, {"diff", "--cached", "--quiet"},
		{"commit", "--no-verify", "-q", "-m", "Commit uncommitted changes: Add feature"},
	}
	if len(f.f.execs) != len(want) {
		t.Fatalf("execs = %v", f.f.execs)
	}
	for i, argv := range f.f.execs {
		if !slices.Equal(argv[5:], want[i]) || argv[0] != "git" {
			t.Fatalf("exec %d = %v, want %v", i, argv, want[i])
		}
	}
	runs, err := f.store.ListRuns(f.ctx, f.job.WorkspaceID, f.job.ID)
	must(t, err)
	if task := f.task(t, "a"); task.State != domain.TaskSucceeded || len(runs) != 1 || runs[0].CheckpointSHA != committed {
		t.Fatalf("task %+v runs %+v", task, runs)
	}
}

func TestDispatchLeavesCleanOrForeignBranchUncommitted(t *testing.T) {
	for name, tc := range map[string]struct {
		head  string
		dirty bool
		steps int
	}{
		"clean tree":     {head: "task", steps: 3},
		"foreign branch": {head: "refs/heads/other", dirty: true, steps: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, spec("a", "src/"))
			f.f.start = func(ctx context.Context, w workers.Worker, req workers.StartRequest) (workers.Session, error) {
				head := tc.head
				if head == "task" {
					f.f.mu.Lock()
					for b := range f.f.refs {
						if strings.HasPrefix(b, "munibot/task/") {
							head = "refs/heads/" + b
						}
					}
					f.f.mu.Unlock()
				}
				f.f.fakeGit(head, tc.dirty, strings.Repeat("c", 40))
				return w.Start(ctx, req)
			}
			f.dispatch(t)
			if len(f.f.execs) != tc.steps {
				t.Fatalf("execs = %v", f.f.execs)
			}
		})
	}
}
