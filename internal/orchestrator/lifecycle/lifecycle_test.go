package lifecycle_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/lifecycle"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type bindings struct{ rb lifecycle.ResolvedBinding }

func (b bindings) ResolveBinding(context.Context, ports.Binding) (lifecycle.ResolvedBinding, error) {
	return b.rb, nil
}

type fixture struct {
	ctx     context.Context
	clock   *portstest.Clock
	ids     *portstest.IDs
	store   *portstest.Store
	authz   *portstest.Authorizer
	svc     *lifecycle.Service
	ws      domain.WorkspaceID
	user    domain.UserID
	project domain.Project
	n       int
}

func newFixture(t *testing.T, policy domain.PolicySnapshot) *fixture {
	t.Helper()
	f := &fixture{ctx: context.Background(), clock: portstest.NewClock(t0), ids: &portstest.IDs{}, authz: &portstest.Authorizer{}}
	f.store = portstest.NewStore(f.clock)
	f.ws = ports.NewID[domain.WorkspaceID](f.ids)
	f.user = ports.NewID[domain.UserID](f.ids)
	must(t, f.store.CreateUser(f.ctx, domain.User{ID: f.user, CreatedAt: t0}))
	must(t, f.store.CreateWorkspace(f.ctx, domain.Workspace{ID: f.ws, Name: "w", CreatedByUserID: f.user}))
	must(t, f.store.CreatePrincipal(f.ctx, domain.Principal{
		ID: ports.NewID[domain.PrincipalID](f.ids), UserID: f.user, Provider: domain.ProviderDiscord, ExternalSubject: "u1", CreatedAt: t0,
	}))
	f.project = domain.Project{
		ID: ports.NewID[domain.ProjectID](f.ids), Ownership: domain.Ownership{WorkspaceID: f.ws, OwnerID: f.user},
		Name: "p", Repository: domain.Repository{ID: 42, Owner: "o", Name: "r"}, BaseRef: "main", Policy: policy,
	}
	must(t, f.store.CreateProject(f.ctx, f.project))
	f.authz.Allow(f.user, f.ws, domain.ActionSubmitWork, domain.ActionDecideGate, domain.ActionCancelJob, domain.ActionRetryJob, domain.ActionRead)
	f.svc = lifecycle.New(lifecycle.Deps{
		Store: f.store, Queue: f.store, Authorizer: f.authz, Clock: f.clock, IDs: f.ids,
		Bindings:   bindings{lifecycle.ResolvedBinding{WorkspaceID: f.ws, DefaultProject: f.project.ID}},
		Principals: &portstest.PrincipalResolver{Store: f.store},
		Logger:     slog.New(slog.DiscardHandler),
	})
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantKind(t *testing.T, err error, kind domain.ErrorKind, code string) {
	t.Helper()
	if domain.KindOf(err) != kind || (code != "" && domain.CodeOf(err) != code) || err == nil {
		t.Fatalf("got %v (kind %s code %s), want %s/%s", err, domain.KindOf(err), domain.CodeOf(err), kind, code)
	}
}

// in returns an inbound event with a fresh key unless key is given.
func (f *fixture) in(key string) ports.Inbound {
	if key == "" {
		f.n++
		key = "evt-" + string(rune('a'+f.n))
	}
	return ports.Inbound{
		Identity: domain.ExternalIdentity{Provider: domain.ProviderDiscord, Subject: "u1"},
		Binding:  ports.Binding{Source: domain.SourceDiscord, Key: "chan"},
		Event:    domain.SourceRef{Source: domain.SourceDiscord, Key: key},
	}
}

func (f *fixture) submit(t *testing.T, key string) ports.SubmitWorkResult {
	t.Helper()
	res, err := f.svc.SubmitWork(f.ctx, ports.SubmitWorkInput{Inbound: f.in(key), Text: "do it"})
	must(t, err)
	return res
}

func (f *fixture) job(t *testing.T, id domain.JobID) domain.Job {
	t.Helper()
	j, err := f.store.GetJob(f.ctx, f.ws, id)
	must(t, err)
	return j
}

// mutate applies executor-owned changes (plan revision, head SHA) directly.
func (f *fixture) mutate(t *testing.T, id domain.JobID, fn func(*domain.Job)) {
	t.Helper()
	j := f.job(t, id)
	v := j.Version
	fn(&j)
	j.Version++
	must(t, f.store.UpdateJob(f.ctx, j, v, domain.Fence{}))
}

func (f *fixture) to(t *testing.T, id domain.JobID, st domain.JobState) {
	t.Helper()
	_, err := f.svc.Transition(f.ctx, f.ws, id, st, "test", domain.Fence{})
	must(t, err)
}

func (f *fixture) wakeups(kind ports.WakeupKind) int {
	n := 0
	for _, w := range f.store.Wakeups() {
		if w.Kind == kind {
			n++
		}
	}
	return n
}

func TestSubmitIsIdempotentAndQueues(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	res := f.submit(t, "k1")
	if !res.Created {
		t.Fatal("first submit not created")
	}
	j := f.job(t, res.JobID)
	if j.State != domain.JobQueued || j.ResumePhase != domain.JobPlanning || j.OwnerID != f.user || j.Policy.Approval != domain.PolicyNone {
		t.Fatalf("job = %+v", j)
	}
	if f.wakeups(ports.WakeJobAdvance) != 1 {
		t.Fatalf("wakeups = %+v", f.store.Wakeups())
	}
	again := f.submit(t, "k1")
	if again.Created || again.JobID != res.JobID || again.RequestID != res.RequestID {
		t.Fatalf("replay = %+v, want %+v", again, res)
	}
	if f.wakeups(ports.WakeJobAdvance) != 1 {
		t.Fatal("replay enqueued again")
	}
}

func TestSubmitDenialIsReceiptedAndReplayed(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	f.authz.Revoke(f.user, f.ws)
	_, err := f.svc.SubmitWork(f.ctx, ports.SubmitWorkInput{Inbound: f.in("k"), Text: "x"})
	wantKind(t, err, domain.KindPermissionDenied, "denied")
	f.authz.Allow(f.user, f.ws, domain.ActionSubmitWork)
	_, err = f.svc.SubmitWork(f.ctx, ports.SubmitWorkInput{Inbound: f.in("k"), Text: "x"})
	wantKind(t, err, domain.KindPermissionDenied, "denied")
	if jobs, _ := f.store.ListJobs(f.ctx, f.ws, ports.JobFilter{}); len(jobs) != 0 {
		t.Fatal("denied event created a job")
	}
	audit, _ := f.store.ListAudit(f.ctx, f.ws, ports.AuditFilter{})
	if len(audit) != 1 || audit[0].Decision != domain.DecisionDeny {
		t.Fatalf("audit = %+v", audit)
	}
}

func TestSubmitUnknownPrincipalDenied(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	in := f.in("k")
	in.Identity.Subject = "stranger"
	_, err := f.svc.SubmitWork(f.ctx, ports.SubmitWorkInput{Inbound: in, Text: "x"})
	wantKind(t, err, domain.KindPermissionDenied, "")
}

func TestPolicyNoneSkipsGates(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	id := f.submit(t, "k").JobID
	f.to(t, id, domain.JobPlanning)
	f.mutate(t, id, func(j *domain.Job) { j.PlanRevision = 1 })
	j := f.job(t, id)
	if j.NextAfterPlanning() != domain.JobRunning {
		t.Fatal("none policy must not gate the plan")
	}
	f.to(t, id, domain.JobRunning)
	f.to(t, id, domain.JobValidating)
	f.mutate(t, id, func(j *domain.Job) { j.HeadSHA = "abc" })
	f.to(t, id, domain.JobPublishing)
	f.to(t, id, domain.JobCompleted)
	if _, err := f.svc.Transition(f.ctx, f.ws, id, domain.JobQueued, "x", domain.Fence{}); err == nil {
		t.Fatal("terminal job transitioned")
	}
}

func planGateJob(t *testing.T, f *fixture) (domain.JobID, domain.Gate) {
	t.Helper()
	id := f.submit(t, "").JobID
	f.to(t, id, domain.JobPlanning)
	f.mutate(t, id, func(j *domain.Job) { j.PlanRevision = 1 })
	g, err := f.svc.OpenGate(f.ctx, f.ws, id, domain.GatePlan, domain.Fence{})
	must(t, err)
	return id, g
}

func (f *fixture) decide(id domain.JobID, key string, kind domain.GateKind, token string, d domain.GateDecision) (ports.JobStatus, error) {
	return f.svc.DecideGate(f.ctx, ports.GateDecisionInput{Inbound: f.in(key), JobID: id, Kind: kind, Token: token, Decision: d, Feedback: "tweak"})
}

func TestPlanGateApproveAndReplay(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyPlan})
	id, g := planGateJob(t, f)
	if _, err := f.svc.Transition(f.ctx, f.ws, id, domain.JobRunning, "x", domain.Fence{}); err == nil {
		t.Fatal("running without approval")
	}
	st, err := f.decide(id, "d1", domain.GatePlan, g.Token, domain.GateApprove)
	must(t, err)
	if st.State != domain.JobRunning || st.Gate != nil {
		t.Fatalf("status = %+v", st)
	}
	j := f.job(t, id)
	if j.ApprovedPlanRevision != 1 || j.Gate != nil {
		t.Fatalf("job = %+v", j)
	}
	again, err := f.decide(id, "d1", domain.GatePlan, g.Token, domain.GateApprove)
	must(t, err)
	if again.Seq != st.Seq || again.State != domain.JobRunning {
		t.Fatalf("replay = %+v want %+v", again, st)
	}
	if f.job(t, id).Version != j.Version {
		t.Fatal("replay changed the job")
	}
	// A different event on the already-decided gate conflicts.
	_, err = f.decide(id, "d2", domain.GatePlan, g.Token, domain.GateReject)
	wantKind(t, err, domain.KindFailedPrecondition, "no_open_gate")
	audit, _ := f.store.ListAudit(f.ctx, f.ws, ports.AuditFilter{})
	var approvals int
	for _, a := range audit {
		if a.Action == "gate.decide" && a.Decision == domain.DecisionAllow && a.ActorUserID == f.user {
			approvals++
		}
	}
	if approvals != 1 {
		t.Fatalf("approval audits = %d", approvals)
	}
}

func TestGateStaleTokenRejectAndRevise(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyPlan})
	id, g := planGateJob(t, f)
	_, err := f.decide(id, "bad", domain.GatePlan, "wrong", domain.GateApprove)
	wantKind(t, err, domain.KindFailedPrecondition, "stale_gate_token")
	_, err = f.decide(id, "bad", domain.GatePlan, g.Token, domain.GateApprove)
	wantKind(t, err, domain.KindFailedPrecondition, "stale_gate_token") // replayed denial
	if f.job(t, id).State != domain.JobAwaitingApproval {
		t.Fatal("stale token advanced the job")
	}
	_, err = f.decide(id, "rev", domain.GatePlan, g.Token, domain.GateRevise)
	wantKind(t, err, domain.KindInvalid, "revise_unsupported")
	if f.job(t, id).State != domain.JobAwaitingApproval {
		t.Fatal("unsupported revise changed the job")
	}
	st, err := f.decide(id, "", domain.GatePlan, g.Token, domain.GateReject)
	must(t, err)
	if st.State != domain.JobRejected {
		t.Fatalf("reject -> %s", st.State)
	}
}

func TestReplayIsBoundToActorAndGrants(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyPlan})
	id, g := planGateJob(t, f)
	st, err := f.decide(id, "d1", domain.GatePlan, g.Token, domain.GateApprove)
	must(t, err)
	// The replay returns the original snapshot even after the job moved on.
	f.mutate(t, id, func(j *domain.Job) { j.HoldReason = "later" })
	again, err := f.decide(id, "d1", domain.GatePlan, g.Token, domain.GateApprove)
	must(t, err)
	if again.Version != st.Version || again.Reason != st.Reason || again.Seq != st.Seq {
		t.Fatalf("replay = %+v want %+v", again, st)
	}

	f.authz.Revoke(f.user, f.ws)
	_, err = f.decide(id, "d1", domain.GatePlan, g.Token, domain.GateApprove)
	wantKind(t, err, domain.KindPermissionDenied, "denied")
	f.authz.Allow(f.user, f.ws, domain.ActionDecideGate)

	other := ports.NewID[domain.UserID](f.ids)
	must(t, f.store.CreateUser(f.ctx, domain.User{ID: other, CreatedAt: t0}))
	must(t, f.store.CreatePrincipal(f.ctx, domain.Principal{
		ID: ports.NewID[domain.PrincipalID](f.ids), UserID: other, Provider: domain.ProviderDiscord, ExternalSubject: "u2", CreatedAt: t0,
	}))
	f.authz.Allow(other, f.ws, domain.ActionDecideGate)
	in := f.in("d1")
	in.Identity.Subject = "u2"
	_, err = f.svc.DecideGate(f.ctx, ports.GateDecisionInput{Inbound: in, JobID: id, Kind: domain.GatePlan, Token: g.Token, Decision: domain.GateApprove})
	wantKind(t, err, domain.KindPermissionDenied, "denied")
}

func TestSubmitRejectsForeignIssueRepository(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	_, err := f.svc.SubmitWork(f.ctx, ports.SubmitWorkInput{Inbound: f.in(""), Issue: &domain.IssueRef{RepositoryID: 99, Number: 1}})
	wantKind(t, err, domain.KindFailedPrecondition, "issue_repository_mismatch")
}

func TestUnlabelCancelsOnlyItsLabelEpoch(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	in := f.in("labeled")
	in.Event.Source = domain.SourceGitHub
	res, err := f.svc.SubmitWork(f.ctx, ports.SubmitWorkInput{
		Inbound: in, Issue: &domain.IssueRef{RepositoryID: 42, IssueID: 5, Number: 7},
		Snapshot: &domain.IssueSnapshot{LabeledEventID: 200},
	})
	must(t, err)
	unlabel := func(key string, epoch int64) ports.JobStatus {
		u := f.in(key)
		u.Event.Source = domain.SourceGitHub
		st, err := f.svc.CancelIssueJob(f.ctx, ports.JobActionInput{Inbound: u, Issue: &domain.IssueRef{RepositoryID: 42, Number: 7}}, epoch)
		must(t, err)
		return st
	}
	if st := unlabel("old", 100); !st.JobID.IsZero() || f.job(t, res.JobID).State != domain.JobQueued {
		t.Fatalf("delayed unlabel cancelled the newer job: %+v", st)
	}
	if st := unlabel("new", 200); st.State != domain.JobCancelled {
		t.Fatalf("matching unlabel -> %+v", st)
	}
	_, err = f.svc.CancelJob(f.ctx, ports.JobActionInput{Inbound: f.in(""), Issue: &domain.IssueRef{RepositoryID: 42, Number: 7}})
	wantKind(t, err, domain.KindInvalid, "label_epoch_required")
}

func TestPublishGateBindsCandidate(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyPlanAndPublish})
	id, g := planGateJob(t, f)
	_, err := f.decide(id, "", domain.GatePlan, g.Token, domain.GateApprove)
	must(t, err)
	f.to(t, id, domain.JobValidating)
	f.mutate(t, id, func(j *domain.Job) { j.HeadSHA = "sha1" })
	if _, err := f.svc.Transition(f.ctx, f.ws, id, domain.JobPublishing, "x", domain.Fence{}); err == nil {
		t.Fatal("published without approval")
	}
	pg, err := f.svc.OpenGate(f.ctx, f.ws, id, domain.GatePublish, domain.Fence{})
	must(t, err)
	f.mutate(t, id, func(j *domain.Job) { j.HeadSHA = "sha2" })
	_, err = f.decide(id, "", domain.GatePublish, pg.Token, domain.GateApprove)
	wantKind(t, err, domain.KindFailedPrecondition, "gate_binding_stale")
}

func TestGateTimeoutCancels(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyPlan, GateTimeout: time.Hour})
	id, g := planGateJob(t, f)
	if f.wakeups(ports.WakeGateExpire) != 1 {
		t.Fatal("no expiry wake-up")
	}
	must(t, f.svc.ExpireGate(f.ctx, f.ws, id)) // early wake-up is harmless
	if f.job(t, id).State != domain.JobAwaitingApproval {
		t.Fatal("early expiry changed the job")
	}
	f.clock.Advance(time.Hour)
	_, err := f.decide(id, "", domain.GatePlan, g.Token, domain.GateApprove)
	wantKind(t, err, domain.KindFailedPrecondition, "gate_expired")
	j := f.job(t, id)
	if j.State != domain.JobCancelled || j.Cancellation == nil || j.Cancellation.Reason != "approval_timeout" {
		t.Fatalf("job = %+v", j)
	}
	must(t, f.svc.ExpireGate(f.ctx, f.ws, id)) // stale wake-up is harmless
}

func TestCancelIdleAndActive(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	cancel := func(id domain.JobID, key string) (ports.JobStatus, error) {
		return f.svc.CancelJob(f.ctx, ports.JobActionInput{Inbound: f.in(key), JobID: id, Reason: "user_request"})
	}

	idle := f.submit(t, "").JobID
	st, err := cancel(idle, "c1")
	must(t, err)
	if st.State != domain.JobCancelled {
		t.Fatalf("idle cancel -> %s", st.State)
	}
	if again, err := cancel(idle, "c1"); err != nil || again.State != domain.JobCancelled || again.Seq != st.Seq {
		t.Fatalf("replay = %+v %v", again, err)
	}
	if st2, err := cancel(idle, "c2"); err != nil || st2.State != domain.JobCancelled || st2.Seq != st.Seq {
		t.Fatalf("terminal cancel not a no-op: %+v %v", st2, err)
	}

	active := f.submit(t, "").JobID
	f.to(t, active, domain.JobPlanning)
	st, err = cancel(active, "")
	must(t, err)
	if st.State != domain.JobPlanning || !st.CancellationPending {
		t.Fatalf("active cancel = %+v", st)
	}
	j := f.job(t, active)
	if j.Cancellation.ActorUserID != f.user || j.Cancellation.Reason != "user_request" {
		t.Fatalf("intent = %+v", j.Cancellation)
	}
	if _, err := f.svc.Transition(f.ctx, f.ws, active, domain.JobQueued, "x", domain.Fence{}); err == nil {
		t.Fatal("work continued under pending cancellation")
	}
	f.to(t, active, domain.JobCancelled) // cleanup confirmed stop
}

func TestCancelByIssueIgnoredWhenNoJob(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	in := f.in("unlabel-1")
	in.Event.Source = domain.SourceGitHub
	st, err := f.svc.CancelIssueJob(f.ctx, ports.JobActionInput{Inbound: in, Issue: &domain.IssueRef{RepositoryID: 42, Number: 7}}, 100)
	must(t, err)
	if !st.JobID.IsZero() {
		t.Fatalf("status = %+v", st)
	}
	rec, err := f.store.ReceiptBySource(f.ctx, f.ws, domain.SourceGitHub, "unlabel-1")
	must(t, err)
	if rec.Outcome != domain.ReceiptIgnored {
		t.Fatalf("receipt = %+v", rec)
	}
}

func TestRetryBlockedJob(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	retry := func(id domain.JobID) (ports.JobStatus, error) {
		return f.svc.RetryJob(f.ctx, ports.JobActionInput{Inbound: f.in(""), JobID: id})
	}
	id := f.submit(t, "").JobID
	_, err := retry(id)
	wantKind(t, err, domain.KindFailedPrecondition, "not_blocked")

	f.to(t, id, domain.JobPlanning)
	f.to(t, id, domain.JobBlocked)
	st, err := retry(id)
	must(t, err)
	j := f.job(t, id)
	if st.State != domain.JobQueued || j.ResumePhase != domain.JobPlanning {
		t.Fatalf("retry -> %+v", st)
	}

	f.to(t, id, domain.JobPlanning)
	f.to(t, id, domain.JobBlocked)
	_, err = f.svc.CancelJob(f.ctx, ports.JobActionInput{Inbound: f.in(""), JobID: id})
	must(t, err)
	_, err = retry(id)
	wantKind(t, err, domain.KindFailedPrecondition, "cancellation_pending")
}

func TestJobStatusAuthorizesReads(t *testing.T) {
	f := newFixture(t, domain.PolicySnapshot{Approval: domain.PolicyNone})
	id := f.submit(t, "").JobID
	st, err := f.svc.JobStatus(f.ctx, f.in("read"), id)
	must(t, err)
	if st.State != domain.JobQueued || st.Version != f.job(t, id).Version {
		t.Fatalf("status = %+v", st)
	}
	f.authz.Revoke(f.user, f.ws)
	_, err = f.svc.JobStatus(f.ctx, f.in("read2"), id)
	if !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("err = %v", err)
	}
}
