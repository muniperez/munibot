package pipeline

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/dispatch"
	"github.com/muniperez/munibot/internal/orchestrator/lifecycle"
	"github.com/muniperez/munibot/internal/orchestrator/planner"
	"github.com/muniperez/munibot/internal/orchestrator/quota"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

type fixture struct {
	t       *testing.T
	ctx     context.Context
	clock   *portstest.Clock
	store   *portstest.Store
	life    *lifecycle.Service
	p       *Pipeline
	fakes   *stages
	id      domain.JobID
	binding lifecycle.ResolvedBinding
}

func (f *fixture) ResolveBinding(context.Context, ports.Binding) (lifecycle.ResolvedBinding, error) {
	return f.binding, nil
}

func newFixture(t *testing.T, policy domain.PolicySnapshot) *fixture {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	f := &fixture{t: t, ctx: t.Context(), clock: portstest.NewClock(now)}
	f.store = portstest.NewStore(f.clock)
	ids := &portstest.IDs{}
	user, ws, project := ports.NewID[domain.UserID](ids), ports.NewID[domain.WorkspaceID](ids), ports.NewID[domain.ProjectID](ids)
	principal := domain.Principal{ID: ports.NewID[domain.PrincipalID](ids), UserID: user, Provider: domain.ProviderDiscord, ExternalSubject: "owner", CreatedAt: now}
	f.must(f.store.CreateUser(f.ctx, domain.User{ID: user, CreatedAt: now}))
	f.must(f.store.CreateWorkspace(f.ctx, domain.Workspace{ID: ws, Name: "workspace", CreatedByUserID: user, CreatedAt: now}))
	f.must(f.store.CreatePrincipal(f.ctx, principal))
	f.must(f.store.CreateProject(f.ctx, domain.Project{
		ID: project, Ownership: domain.Ownership{WorkspaceID: ws, OwnerID: user}, Name: "project",
		Repository: domain.Repository{ID: 1, Owner: "example", Name: "repo", InstallationID: 1},
		BaseRef:    "refs/heads/main", Policy: policy,
	}))
	auth := &portstest.Authorizer{}
	auth.Allow(user, ws, domain.ActionSubmitWork, domain.ActionDecideGate, domain.ActionCancelJob, domain.ActionRetryJob)
	f.binding = lifecycle.ResolvedBinding{WorkspaceID: ws, DefaultProject: project}
	log := slog.New(slog.DiscardHandler)
	f.life = lifecycle.New(lifecycle.Deps{
		Store: f.store, Queue: f.store, Bindings: f, Principals: &portstest.PrincipalResolver{Store: f.store},
		Authorizer: auth, Clock: f.clock, IDs: ids, Logger: log,
	})
	f.fakes = &stages{f: f}
	p, err := New(Dependencies{
		Store: f.store, Queue: f.store, Gates: f.life, Base: f.fakes, Planning: f.fakes, Dispatch: f.fakes,
		Phases: f.fakes, Quota: f.fakes, Stop: f.fakes.stop, Clock: f.clock, IDs: ids, Authorize: auth, Logger: log,
	}, Options{Holder: "pipeline-test", Poll: time.Millisecond})
	f.must(err)
	f.p = p
	res, err := f.life.SubmitWork(f.ctx, ports.SubmitWorkInput{Inbound: inbound("submit"), Text: "synthetic job"})
	f.must(err)
	f.id = res.JobID
	return f
}

func inbound(key string) ports.Inbound {
	return ports.Inbound{
		Identity: domain.ExternalIdentity{Provider: domain.ProviderDiscord, Subject: "owner"},
		Binding:  ports.Binding{Source: domain.SourceDiscord, Key: "channel"},
		Event:    domain.SourceRef{Source: domain.SourceDiscord, Key: key},
	}
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) job() domain.Job {
	f.t.Helper()
	j, err := f.store.GetJob(f.ctx, f.binding.WorkspaceID, f.id)
	f.must(err)
	return j
}

func (f *fixture) state(want domain.JobState) domain.Job {
	f.t.Helper()
	j := f.job()
	if j.State != want {
		f.t.Fatalf("job state = %s (%s / %s), want %s", j.State, j.HoldReason, j.FailureCode, want)
	}
	return j
}

func (f *fixture) run() {
	f.t.Helper()
	for range 30 {
		ready := false
		for _, w := range f.store.TakeWakeups() {
			if w.RunAt.After(f.clock.Now()) {
				f.must(f.store.Enqueue(f.ctx, w))
				continue
			}
			ready = true
			f.must(f.p.Handle(f.ctx, w))
		}
		if !ready {
			return
		}
	}
	f.t.Fatal("pipeline did not settle")
}

func (f *fixture) gate(kind domain.GateKind, decision domain.GateDecision) {
	f.t.Helper()
	j := f.state(domain.JobAwaitingApproval)
	if j.Gate == nil || j.Gate.Kind != kind {
		f.t.Fatalf("wrong gate: %v", j.Gate)
	}
	_, err := f.life.DecideGate(f.ctx, ports.GateDecisionInput{
		Inbound: inbound("gate-" + string(kind)), JobID: j.ID, Kind: kind, Token: j.Gate.Token, Decision: decision,
	})
	f.must(err)
}

type stages struct {
	f                     *fixture
	planErr               error
	publishErr            error
	reconcileErr          error
	statusErr             error
	planUncertain         bool
	quota                 quota.Decision
	beforePlan            func(context.Context)
	planCalls, fetchCalls int
	dispatchCalls         int
	publishCalls          int
	reconcileCalls        int
	statusCalls           int
	allowStop             bool
}

var baseSHA = strings.Repeat("a", 40)

func (s *stages) FetchBase(_ context.Context, _ domain.Repository, branch string) (string, error) {
	s.fetchCalls++
	if branch != "main" {
		s.f.t.Fatalf("fetched %q", branch)
	}
	return baseSHA, nil
}

func (s *stages) ResolveRef(_ context.Context, _ domain.Repository, ref string) (string, error) {
	if ref != "refs/remotes/origin/main" {
		s.f.t.Fatalf("resolved %q", ref)
	}
	return baseSHA, nil
}

func (*stages) Route(context.Context, domain.Job, domain.Project) (planner.Route, error) {
	return planner.Route{Provider: "fake", CredentialRef: "dev"}, nil
}

func (s *stages) Plan(ctx context.Context, _ domain.Fence, in planner.Input) (planner.Result, error) {
	s.planCalls++
	if in.Job.BaseSHA != baseSHA {
		s.f.t.Fatal("planning began without pinned base")
	}
	if s.beforePlan != nil {
		s.beforePlan(ctx)
	}
	if s.planErr != nil || s.planUncertain {
		return planner.Result{CleanupUncertain: s.planUncertain}, s.planErr
	}
	return planner.Result{Plan: domain.Plan{
		Ownership: in.Job.Ownership, JobID: in.Job.ID, Revision: in.Job.PlanRevision + 1,
		PlannerAttempt: s.planCalls, BaseSHA: in.Job.BaseSHA, CreatedAt: s.f.clock.Now(),
		Document: domain.PlanDocument{Subtasks: []domain.PlanTask{{ID: "implement"}}},
	}}, ctx.Err()
}

func (s *stages) Dispatch(ctx context.Context, refs ...dispatch.JobRef) ([]dispatch.Result, error) {
	s.dispatchCalls++
	store := DispatchStore(s.f.store, s.f.store)
	j := s.f.state(domain.JobRunning)
	key := domain.LeaseKey{WorkspaceID: j.WorkspaceID, Kind: "job", ID: j.ID.String()}
	l, err := store.Leases().AcquireLease(ctx, key, j.OwnerID, "fake-dispatcher", time.Minute)
	s.f.must(err)
	defer func() { s.f.must(store.Leases().ReleaseLease(ctx, key, l.Token)) }()
	s.f.must(store.InTx(ctx, func(ctx context.Context) error {
		tasks, err := store.Subtasks().ListSubtasks(ctx, j.WorkspaceID, j.ID)
		if err != nil {
			return err
		}
		task := tasks[0]
		for _, state := range []domain.TaskState{domain.TaskRunning, domain.TaskSucceeded} {
			prior := task.Version
			s.f.must(task.Transition(state, s.f.clock.Now(), "fake_dispatch"))
			s.f.must(store.Subtasks().UpdateSubtask(ctx, task, prior, l.Fence()))
		}
		return nil
	}))
	return []dispatch.Result{{JobRef: refs[0], State: j.State, NeedsIntegration: true}}, nil
}

func (s *stages) Integrate(ctx context.Context, f domain.Fence, id domain.SubtaskID) (domain.Job, error) {
	j := s.f.state(domain.JobRunning)
	err := s.f.store.InTx(ctx, func(ctx context.Context) error {
		task, err := s.f.store.GetSubtask(ctx, j.WorkspaceID, id)
		s.f.must(err)
		prior := task.Version
		s.f.must(task.Transition(domain.TaskIntegrated, s.f.clock.Now(), "fake_integrated"))
		s.f.must(s.f.store.UpdateSubtask(ctx, task, prior, f))
		j.HeadSHA = strings.Repeat("b", 40)
		return s.f.p.transition(ctx, j, f, domain.JobValidating, "fake_integrated")
	})
	return j, err
}

func (s *stages) Validate(ctx context.Context, f domain.Fence) (domain.Job, error) {
	j := s.f.state(domain.JobValidating)
	if j.Policy.Approval.RequiresGate(domain.GatePublish) {
		_, err := s.f.life.OpenGate(ctx, j.WorkspaceID, j.ID, domain.GatePublish, f)
		return j, err
	}
	return j, s.f.p.transition(ctx, j, f, domain.JobPublishing, "fake_validated")
}

func (s *stages) Publish(ctx context.Context, f domain.Fence) (domain.Job, error) {
	j := s.f.state(domain.JobPublishing)
	s.publishCalls++
	if s.publishErr != nil {
		return j, s.publishErr
	}
	return j, s.f.p.transition(ctx, j, f, domain.JobCompleted, "draft_verified")
}

func (s *stages) SyncIssueStatus(context.Context, domain.Fence) error {
	s.statusCalls++
	return s.statusErr
}
func (s *stages) ReconcileDeliveries(ctx context.Context, f domain.Fence) (domain.Job, error) {
	s.reconcileCalls++
	if g, ok := ctx.Value(leaseContextKey{}).(leaseGuard); !ok || g.fence != f {
		s.f.t.Fatalf("reconcile handler missing lease for %v", f)
	}
	return s.f.job(), s.reconcileErr
}
func (s *stages) stop(context.Context, domain.Job, domain.Fence) (bool, error) {
	return s.allowStop, nil
}

func TestUncertainPublicationUsesLookupOnlyWakeup(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyPlanAndPublish})
	f.run()
	f.gate(domain.GatePlan, domain.GateApprove)
	f.run()
	f.gate(domain.GatePublish, domain.GateApprove)
	waiting := domain.Transient(domain.KindUnavailable, "delivery_unconfirmed", "not yet visible", nil)
	f.fakes.publishErr, f.fakes.reconcileErr = waiting, waiting
	f.run()
	j := f.state(domain.JobPublishing)
	if j.TransientRetries != 0 || f.fakes.publishCalls != 1 {
		t.Fatalf("uncertain publication charged a job retry: %+v", j)
	}
	wakeups := f.store.TakeWakeups()
	if len(wakeups) != 1 || wakeups[0].Kind != ports.WakeDeliveryReconcile ||
		wakeups[0].TargetID != j.ID.String() || !wakeups[0].RunAt.After(f.clock.Now()) {
		t.Fatalf("expected one delayed lookup: %+v", wakeups)
	}
	statusCalls := f.fakes.statusCalls
	err := f.p.Handle(f.ctx, wakeups[0])
	if !domain.IsRetryable(err) || f.fakes.publishCalls != 1 || f.fakes.reconcileCalls != 1 || f.fakes.statusCalls != statusCalls {
		t.Fatalf("reconcile should only perform a retryable lookup: error=%v fakes=%+v", err, f.fakes)
	}
}

func TestUnconfirmedPushRetriesAdvance(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyPlanAndPublish})
	f.run()
	f.gate(domain.GatePlan, domain.GateApprove)
	f.run()
	f.gate(domain.GatePublish, domain.GateApprove)
	f.fakes.publishErr = domain.Transient(domain.KindUnavailable, "push_unconfirmed", "push not verified", nil)
	f.run()
	if j := f.state(domain.JobQueued); j.ResumePhase != domain.JobPublishing || j.TransientRetries != 1 {
		t.Fatalf("push not scheduled for a publication retry: %+v", j)
	}
	f.fakes.publishErr = nil
	f.clock.Advance(5 * time.Second)
	f.run()
	f.state(domain.JobCompleted)
	if f.fakes.publishCalls != 2 || f.fakes.reconcileCalls != 0 {
		t.Fatalf("expected a second advance, not a lookup-only wake: publish=%d reconcile=%d",
			f.fakes.publishCalls, f.fakes.reconcileCalls)
	}
}

func TestIssueStatusWakeupsNeverRepeatEventNotification(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyPlan})
	f.store.TakeWakeups()
	j := f.job()
	notified := 0
	f.p.d.Notify = func(_ context.Context, w ports.Wakeup) error {
		notified++
		if isIssueStatusWake(w) {
			t.Fatalf("issue-status wake reached event notifier: %+v", w)
		}
		return nil
	}
	held, err := f.store.AcquireLease(f.ctx, domain.LeaseKey{
		Kind: "job", WorkspaceID: j.WorkspaceID, ID: j.ID.String(),
	}, j.OwnerID, "another-worker", time.Minute)
	f.must(err)

	f.must(f.p.Handle(f.ctx, wake(j, ports.WakeNotify, "notify:"+j.ID.String()+":1", time.Time{})))
	takeStatus := func() ports.Wakeup {
		t.Helper()
		w := f.store.TakeWakeups()
		if len(w) != 1 || !isIssueStatusWake(w[0]) {
			t.Fatalf("expected a status-only wake, got %+v", w)
		}
		return w[0]
	}
	f.must(f.p.Handle(f.ctx, takeStatus())) // Busy; only the projection is rescheduled.
	retry := takeStatus()
	if notified != 1 || f.fakes.statusCalls != 0 || !retry.RunAt.After(f.clock.Now()) {
		t.Fatalf("busy status wake notified again or did not defer: notify=%d status=%d wake=%+v", notified, f.fakes.statusCalls, retry)
	}
	f.must(f.store.ReleaseLease(f.ctx, held.Key, held.Token))
	f.fakes.statusErr = domain.Transient(domain.KindUnavailable, "status_unavailable", "status unavailable", nil)
	if err := f.p.Handle(f.ctx, retry); !domain.IsRetryable(err) {
		t.Fatalf("status failure = %v, want River retry", err)
	}
	f.fakes.statusErr = nil
	f.must(f.p.Handle(f.ctx, retry)) // River retries this wake, not the event.

	_, _, err = f.store.Deliveries().CreateDelivery(f.ctx, domain.Delivery{
		ID: ports.NewID[domain.DeliveryID](ports.RandomIDs{}), Ownership: j.Ownership, JobID: j.ID,
		Effect: domain.EffectIssueComment, Status: domain.DeliveryPending, Target: "issue/7",
		Version: 1, CreatedAt: f.clock.Now(), UpdatedAt: f.clock.Now(),
	})
	f.must(err)
	f.must(f.p.Handle(f.ctx, wake(j, ports.WakeDeliveryReconcile, "delivery.reconcile:"+j.ID.String(), time.Time{})))
	f.must(f.p.Handle(f.ctx, takeStatus())) // A reconciled status is another projection, not a notification.
	if notified != 1 || f.fakes.statusCalls != 3 {
		t.Fatalf("notify=%d status=%d; want one event and three projection attempts", notified, f.fakes.statusCalls)
	}
}

func (s *stages) Decide(context.Context, quota.Request) (quota.Decision, error) {
	if s.quota.Action == "" {
		return quota.Decision{Action: quota.ActionProceed}, nil
	}
	return s.quota, nil
}

func (*stages) Observe(context.Context, quota.Signal) (quota.Decision, error) {
	return quota.Decision{Action: quota.ActionBlock}, nil
}

func TestPipelineEndToEnd(t *testing.T) {
	for _, policy := range []domain.ApprovalPolicy{domain.PolicyNone, domain.PolicyPlan, domain.PolicyPlanAndPublish} {
		t.Run(string(policy), func(t *testing.T) {
			f := newFixture(t, domain.PolicySnapshot{Approval: policy})
			f.run()
			if policy.RequiresGate(domain.GatePlan) {
				if f.fakes.dispatchCalls != 0 {
					t.Fatal("dispatched before plan approval")
				}
				f.gate(domain.GatePlan, domain.GateApprove)
				f.run()
			}
			if policy.RequiresGate(domain.GatePublish) {
				if f.fakes.publishCalls != 0 {
					t.Fatal("published before candidate approval")
				}
				f.gate(domain.GatePublish, domain.GateApprove)
				f.run()
			}
			j := f.state(domain.JobCompleted)
			f.must(f.p.Handle(f.ctx, wake(j, ports.WakeJobAdvance, "duplicate", time.Time{})))
			if f.fakes.planCalls != 1 || f.fakes.dispatchCalls != 1 || f.fakes.publishCalls != 1 {
				t.Fatal("repeated or skipped a stage")
			}
		})
	}
}

func TestPipelineRejectionAndExpiry(t *testing.T) {
	t.Run("rejected", func(t *testing.T) {
		f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyPlan})
		f.run()
		f.gate(domain.GatePlan, domain.GateReject)
		f.run()
		f.state(domain.JobRejected)
		if f.fakes.dispatchCalls != 0 {
			t.Fatal("dispatch after rejection")
		}
	})
	t.Run("expires", func(t *testing.T) {
		f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyPlan, GateTimeout: time.Minute})
		f.run()
		f.state(domain.JobAwaitingApproval)
		f.clock.Advance(time.Minute)
		f.run()
		if j := f.state(domain.JobCancelled); j.Cancellation.Reason != "approval_timeout" {
			t.Fatal("missing gate expiry cancellation")
		}
	})
}

func TestPipelineRetryAndQuotaCheckpoint(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	f.fakes.quota = quota.Decision{Action: quota.ActionWait, EligibleAt: f.clock.Now().Add(time.Minute)}
	f.run()
	j := f.state(domain.JobQueued)
	if j.TransientRetries != 0 || f.fakes.planCalls != 0 || !j.EligibleAt.Equal(f.fakes.quota.EligibleAt) {
		t.Fatal("quota hold started work, charged retry budget, or lost its deadline")
	}
	f.fakes.quota = quota.Decision{}
	f.fakes.planErr = domain.Transient(domain.KindUnavailable, "planner_unavailable", "synthetic failure", nil)
	f.clock.Advance(time.Minute)
	f.run()
	j = f.state(domain.JobQueued)
	if j.TransientRetries != 1 || j.ResumePhase != domain.JobPlanning || j.BaseSHA != baseSHA || !j.EligibleAt.Equal(f.clock.Now().Add(5*time.Second)) {
		t.Fatalf("wrong transient retry checkpoint: %+v", j)
	}
	f.fakes.planErr = nil
	f.clock.Advance(5 * time.Second)
	f.run()
	f.state(domain.JobCompleted)
	if f.fakes.planCalls != 2 || f.fakes.fetchCalls != 1 {
		t.Fatal("retry did not reuse the original pin")
	}
}

func TestPipelineCancellationDuringPlanning(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	f.fakes.beforePlan = func(ctx context.Context) {
		_, err := f.life.CancelJob(f.ctx, ports.JobActionInput{Inbound: inbound("cancel"), JobID: f.id})
		f.must(err)
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("planning context was not cancelled")
		}
	}
	f.fakes.planUncertain = true
	f.run()
	j := f.state(domain.JobBlocked)
	if !j.CancellationPending() || j.PlanRevision != 0 || f.fakes.dispatchCalls != 0 {
		t.Fatal("uncertain, cancelled planner produced work or lost its intent")
	}
	f.fakes.allowStop = true
	f.clock.Advance(cleanupPoll)
	f.run()
	f.state(domain.JobCancelled)
}

func TestPlanHandoffRollsBackOnQueueFailure(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	j := f.job()
	f.must(f.p.Handle(f.ctx, wake(j, ports.WakeJobAdvance, "", time.Time{})))
	f.state(domain.JobPlanning)
	queueErr := errors.New("synthetic enqueue failure")
	f.p.d.Queue = queueFunc(func(_ context.Context, ws ...ports.Wakeup) error {
		if slices.ContainsFunc(ws, func(w ports.Wakeup) bool { return w.Kind == ports.WakeJobAdvance }) {
			return queueErr
		}
		return nil
	})
	err := f.p.Handle(f.ctx, wake(j, ports.WakeJobAdvance, "", time.Time{}))
	if !errors.Is(err, queueErr) {
		t.Fatalf("expected enqueue failure, got %v", err)
	}
	j = f.state(domain.JobPlanning)
	_, err = f.store.LatestPlan(f.ctx, j.WorkspaceID, j.ID)
	if !errors.Is(err, domain.ErrNotFound) || j.PlanRevision != 0 {
		t.Fatal("plan committed without matching stage handoff")
	}
	tasks, err := f.store.ListSubtasks(f.ctx, j.WorkspaceID, j.ID)
	f.must(err)
	if len(tasks) != 0 {
		t.Fatal("subtasks committed without matching plan")
	}
}

func TestDeliveryRefusesCancelledAndExpiredClaims(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyPlanAndPublish})
	f.run()
	f.gate(domain.GatePlan, domain.GateApprove)
	f.run()
	f.gate(domain.GatePublish, domain.GateApprove)
	j := f.state(domain.JobPublishing)
	d := &recordingDelivery{}
	delivery := FenceDelivery(f.store, d)
	f.must(f.p.withLease(f.ctx, j, ports.WakeJobAdvance, func(ctx context.Context, _ domain.Job, _ domain.Fence) error {
		f.must(delivery.PushBranch(ctx, ports.PushRequest{}))
		_, err := f.life.CancelJob(f.ctx, ports.JobActionInput{Inbound: inbound("cancel"), JobID: f.id})
		f.must(err)
		if err := delivery.PushBranch(ctx, ports.PushRequest{}); domain.CodeOf(err) != "publication_superseded" {
			t.Fatalf("cancelled claim returned %v", err)
		}
		f.clock.Advance(f.p.o.LeaseTTL)
		if _, err := delivery.RemoteBranchSHA(ctx, domain.Repository{}, ""); domain.CodeOf(err) != "lease_lost" {
			t.Fatalf("expired claim returned %v", err)
		}
		return nil
	}))
	if d.pushes != 1 || d.reads != 0 {
		t.Fatal("stale claim reached the delivery adapter")
	}
}

func TestLongPhaseKeepsJobLeaseFenced(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	f.p.o.Heartbeat = 20 * time.Millisecond
	renewals := make(chan domain.Lease, 8)
	f.p.d.Store = observedLeaseStore{f.store, observedLeaseRepo{f.store.Leases(), renewals}}
	j := f.job()
	f.must(f.p.withLease(f.ctx, j, ports.WakeJobAdvance, func(ctx context.Context, j domain.Job, fence domain.Fence) error {
		for range 3 {
			f.clock.Advance(f.p.o.LeaseTTL / 2)
			want := f.clock.Now().Add(f.p.o.LeaseTTL)
			deadline := time.NewTimer(2 * time.Second)
			defer deadline.Stop()
			for renewed := false; !renewed; {
				select {
				case lease := <-renewals:
					if lease.Token != fence.Token {
						t.Fatalf("heartbeat replaced the fence: %d != %d", lease.Token, fence.Token)
					}
					renewed = lease.ExpiresAt.Equal(want)
				case <-deadline.C:
					t.Fatal("long phase did not renew the job lease")
				}
			}
			if _, err := f.store.AcquireLease(ctx, fence.Key, j.OwnerID, "competing-worker", f.p.o.LeaseTTL); !errors.Is(err, domain.ErrConflict) {
				t.Fatalf("competing worker did not stay fenced: %v", err)
			}
		}
		return f.p.transition(ctx, j, fence, domain.JobPlanning, "phase_started")
	}))
	f.state(domain.JobPlanning)
}

type observedLeaseStore struct {
	ports.Store
	repo ports.LeaseRepository
}

func (s observedLeaseStore) Leases() ports.LeaseRepository { return s.repo }

type observedLeaseRepo struct {
	ports.LeaseRepository
	renewals chan<- domain.Lease
}

func (s observedLeaseRepo) RenewLease(ctx context.Context, key domain.LeaseKey, token int64, ttl time.Duration) (domain.Lease, error) {
	l, err := s.LeaseRepository.RenewLease(ctx, key, token, ttl)
	if err == nil {
		select {
		case s.renewals <- l:
		default:
		}
	}
	return l, err
}

type recordingDelivery struct {
	ports.GitHubDelivery
	pushes, reads int
}

func (d *recordingDelivery) PushBranch(context.Context, ports.PushRequest) error {
	d.pushes++
	return nil
}

func (d *recordingDelivery) RemoteBranchSHA(context.Context, domain.Repository, string) (string, error) {
	d.reads++
	return "", nil
}

type queueFunc func(context.Context, ...ports.Wakeup) error

func (q queueFunc) Enqueue(ctx context.Context, w ...ports.Wakeup) error { return q(ctx, w...) }
