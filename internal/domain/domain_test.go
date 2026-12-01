package domain_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func id[T domain.AnyID](n byte) T {
	var u uuid.UUID
	u[15] = n
	return domain.IDFromUUID[T](u)
}

func TestIDRoundTrip(t *testing.T) {
	j := id[domain.JobID](7)
	got, err := domain.ParseID[domain.JobID](j.String())
	if err != nil || got != j {
		t.Fatalf("ParseID = %v, %v; want %v", got, err, j)
	}
	b, _ := json.Marshal(struct{ ID domain.JobID }{j})
	var back struct{ ID domain.JobID }
	if err := json.Unmarshal(b, &back); err != nil || back.ID != j {
		t.Fatalf("json round trip = %v, %v", back.ID, err)
	}
	if _, err := domain.ParseID[domain.JobID](uuid.Nil.String()); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("nil UUID err = %v, want ErrInvalid", err)
	}
	var zero domain.UserID
	if v, _ := zero.Value(); v != nil || zero.String() != "" {
		t.Fatalf("zero ID should be NULL/empty")
	}
	var scanned domain.UserID
	if err := scanned.Scan(j.String()); err != nil || scanned.UUID() != j.UUID() {
		t.Fatalf("Scan = %v, %v", scanned, err)
	}
}

func TestErrors(t *testing.T) {
	cause := errors.New("dial tcp")
	err := fmt.Errorf("load job: %w", domain.Transient(domain.KindUnavailable, "db_down", "database unavailable", cause))
	if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("errors.Is kind mismatch: %v", err)
	}
	if !errors.Is(err, cause) || !domain.IsRetryable(err) || domain.CodeOf(err) != "db_down" {
		t.Fatalf("cause/retryable/code not preserved: %v", err)
	}
	perm := domain.Permanent(domain.KindPermissionDenied, "denied", "", nil)
	if domain.IsRetryable(perm) || domain.KindOf(perm) != domain.KindPermissionDenied {
		t.Fatalf("permanent error misclassified")
	}
	if domain.IsRetryable(errors.New("x")) || domain.KindOf(errors.New("x")) != domain.KindInternal {
		t.Fatalf("unknown errors must be permanent internal")
	}
}

func testRequest() (domain.Request, domain.Actor) {
	ws, owner := id[domain.WorkspaceID](1), id[domain.UserID](2)
	req := domain.Request{
		ID: id[domain.RequestID](3), Ownership: domain.Ownership{WorkspaceID: ws, OwnerID: owner},
		ProjectID: id[domain.ProjectID](4), Source: domain.SourceRef{Source: domain.SourceDiscord, Key: "m1"},
	}
	return req, domain.Actor{UserID: owner, WorkspaceID: ws}
}

func testProject(req domain.Request, p domain.ApprovalPolicy, timeout time.Duration) domain.Project {
	return domain.Project{
		ID: req.ProjectID, Ownership: req.Ownership, Repository: domain.Repository{ID: 9, Owner: "o", Name: "r"},
		BaseRef: "main", Policy: domain.PolicySnapshot{Approval: p, GateTimeout: timeout},
	}
}

func newJob(t *testing.T, p domain.ApprovalPolicy, timeout time.Duration) domain.Job {
	t.Helper()
	req, actor := testRequest()
	j, err := domain.NewJob(id[domain.JobID](5), req, actor, testProject(req, p, timeout), t0)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func step(t *testing.T, j *domain.Job, to domain.JobState) {
	t.Helper()
	if _, err := j.Transition(to, t0, "", domain.UserID{}); err != nil {
		t.Fatalf("%s -> %s: %v", j.State, to, err)
	}
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if domain.CodeOf(err) != code {
		t.Fatalf("err = %v (code %q), want code %q", err, domain.CodeOf(err), code)
	}
}

// planned returns a job in planning with plan revision 1.
func planned(t *testing.T, p domain.ApprovalPolicy, timeout time.Duration) domain.Job {
	t.Helper()
	j := newJob(t, p, timeout)
	step(t, &j, domain.JobQueued)
	step(t, &j, domain.JobPlanning)
	j.PlanRevision = 1
	return j
}

func TestJobPolicyGates(t *testing.T) {
	approver := id[domain.UserID](2)
	cases := []struct {
		policy            domain.ApprovalPolicy
		planGate, pubGate bool
	}{
		{domain.PolicyNone, false, false},
		{domain.PolicyPlan, true, false},
		{domain.PolicyPlanAndPublish, true, true},
	}
	for _, c := range cases {
		t.Run(string(c.policy), func(t *testing.T) {
			j := planned(t, c.policy, 0)
			if c.planGate {
				if j.NextAfterPlanning() != domain.JobAwaitingApproval {
					t.Fatal("plan gate expected")
				}
				_, err := j.Transition(domain.JobRunning, t0, "", domain.UserID{})
				wantCode(t, err, "plan_not_approved")
				if _, err := j.OpenGate(domain.GatePlan, "p1", t0); err != nil {
					t.Fatal(err)
				}
				_, err = j.Transition(domain.JobRunning, t0, "", domain.UserID{})
				wantCode(t, err, "gate_decision_required")
				ev, err := j.DecideGate(domain.GatePlan, "p1", domain.GateApprove, t0, approver)
				if err != nil {
					t.Fatal(err)
				}
				if ev.Decision != domain.GateApprove || ev.GateKind != domain.GatePlan || ev.ActorUserID != approver || j.Gate != nil {
					t.Fatalf("decision event/gate: %+v %+v", ev, j.Gate)
				}
			} else {
				if j.NextAfterPlanning() != domain.JobRunning {
					t.Fatal("no plan gate expected")
				}
				_, err := j.OpenGate(domain.GatePlan, "p1", t0)
				wantCode(t, err, "gate_not_required")
				step(t, &j, domain.JobRunning)
			}
			step(t, &j, domain.JobValidating)
			j.HeadSHA = "abc"
			if got := j.NextAfterValidation(); (got == domain.JobAwaitingApproval) != c.pubGate {
				t.Fatalf("NextAfterValidation = %s", got)
			}
			if c.pubGate {
				_, err := j.Transition(domain.JobPublishing, t0, "", domain.UserID{})
				wantCode(t, err, "publish_not_approved")
				if _, err := j.OpenGate(domain.GatePublish, "x", t0); err != nil {
					t.Fatal(err)
				}
				if j.Gate.ValidatedHeadSHA != "abc" || j.Gate.RepositoryID != 9 || j.Gate.BaseRef != "main" || j.Gate.PlanRevision != 1 {
					t.Fatalf("publish gate binding = %+v", j.Gate.GateBinding)
				}
				_, err = j.DecideGate(domain.GatePublish, "x", domain.GateRevise, t0, approver)
				wantCode(t, err, "revise_not_allowed")
				if _, err := j.DecideGate(domain.GatePublish, "x", domain.GateApprove, t0, approver); err != nil {
					t.Fatal(err)
				}
			} else {
				step(t, &j, domain.JobPublishing)
			}
			step(t, &j, domain.JobCompleted)
			if _, err := j.Transition(domain.JobCancelled, t0, "", domain.UserID{}); err == nil {
				t.Fatal("terminal job must not transition")
			}
		})
	}
}

func TestPublishApprovalBoundToCandidate(t *testing.T) {
	j := planned(t, domain.PolicyPlanAndPublish, 0)
	if _, err := j.OpenGate(domain.GatePlan, "p", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := j.DecideGate(domain.GatePlan, "p", domain.GateApprove, t0, domain.UserID{}); err != nil {
		t.Fatal(err)
	}
	step(t, &j, domain.JobValidating)
	j.HeadSHA = "abc"
	if _, err := j.OpenGate(domain.GatePublish, "x", t0); err != nil {
		t.Fatal(err)
	}
	// A bound input changing while the gate is open invalidates it.
	j.HeadSHA = "def"
	_, err := j.DecideGate(domain.GatePublish, "x", domain.GateApprove, t0, domain.UserID{})
	wantCode(t, err, "gate_binding_stale")
	if j.State != domain.JobAwaitingApproval || j.ApprovedPublish != nil {
		t.Fatal("failed decision must not change the job")
	}
	j.HeadSHA = "abc"
	if _, err := j.DecideGate(domain.GatePublish, "x", domain.GateApprove, t0, domain.UserID{}); err != nil {
		t.Fatal(err)
	}
	// After a transient publish failure the approval still applies to the
	// same candidate, but not to a new head.
	if _, err := j.Requeue(domain.JobPublishing, time.Time{}, t0, "transient", domain.UserID{}); err != nil {
		t.Fatal(err)
	}
	j.HeadSHA = "moved"
	_, err = j.Transition(domain.JobPublishing, t0, "", domain.UserID{})
	wantCode(t, err, "publish_not_approved")
	j.HeadSHA = "abc"
	step(t, &j, domain.JobPublishing)
}

func TestPlanApprovalBoundToRevision(t *testing.T) {
	j := planned(t, domain.PolicyPlan, 0)
	if _, err := j.OpenGate(domain.GatePlan, "p", t0); err != nil {
		t.Fatal(err)
	}
	j.PlanRevision = 2
	_, err := j.DecideGate(domain.GatePlan, "p", domain.GateApprove, t0, domain.UserID{})
	wantCode(t, err, "gate_binding_stale")
	j.PlanRevision = 1
	if _, err := j.DecideGate(domain.GatePlan, "p", domain.GateRevise, t0, domain.UserID{}); err != nil {
		t.Fatal(err)
	}
	if j.State != domain.JobPlanning {
		t.Fatalf("revise -> %s", j.State)
	}
	j.PlanRevision = 2
	_, err = j.Transition(domain.JobRunning, t0, "", domain.UserID{})
	wantCode(t, err, "plan_not_approved")
}

func TestJobVersionAndEvents(t *testing.T) {
	j := newJob(t, domain.PolicyNone, 0)
	ev, err := j.Transition(domain.JobQueued, t0, "admitted", id[domain.UserID](2))
	if err != nil {
		t.Fatal(err)
	}
	if j.Version != 2 || ev.Seq != 1 || ev.From != domain.JobReceived || ev.To != domain.JobQueued || ev.WorkspaceID != j.WorkspaceID {
		t.Fatalf("unexpected version/event: v%d %+v", j.Version, ev)
	}
}

func TestJobQueuedResumesRecordedPhaseWhenEligible(t *testing.T) {
	j := planned(t, domain.PolicyNone, 0)
	step(t, &j, domain.JobRunning)
	eligible := t0.Add(time.Hour)
	if _, err := j.Requeue(domain.JobRunning, eligible, t0, "quota_wait", domain.UserID{}); err != nil {
		t.Fatal(err)
	}
	if j.EligibleAt != eligible || j.HoldReason != "quota_wait" {
		t.Fatalf("requeue did not record eligibility: %+v", j)
	}
	_, err := j.Transition(domain.JobPlanning, eligible, "", domain.UserID{})
	wantCode(t, err, "wrong_resume_phase")
	_, err = j.Transition(domain.JobRunning, eligible.Add(-time.Second), "", domain.UserID{})
	wantCode(t, err, "not_yet_eligible")
	if _, err := j.Transition(domain.JobRunning, eligible, "", domain.UserID{}); err != nil {
		t.Fatal(err)
	}
	if !j.EligibleAt.IsZero() || j.HoldReason != "" {
		t.Fatal("leaving queued must clear hold data")
	}
}

func TestJobCancellationPending(t *testing.T) {
	j := planned(t, domain.PolicyNone, 0)
	step(t, &j, domain.JobRunning)
	v, seq := j.Version, j.EventSeq
	actor := id[domain.UserID](2)
	ev, ok := j.RequestCancel(domain.CancellationIntent{ActorUserID: actor, Reason: "user", RequestedAt: t0})
	if !ok || j.Version != v+1 || j.EventSeq != seq+1 {
		t.Fatal("first cancel must be accepted and sequenced")
	}
	if ev.Seq != j.EventSeq || ev.From != domain.JobRunning || ev.To != domain.JobRunning ||
		ev.Cancellation == nil || ev.Cancellation.ActorUserID != actor || ev.JobID != j.ID {
		t.Fatalf("cancel event = %+v", ev)
	}
	if _, ok := j.RequestCancel(domain.CancellationIntent{RequestedAt: t0}); ok {
		t.Fatal("second cancel must be a no-op")
	}
	_, err := j.Transition(domain.JobValidating, t0, "", domain.UserID{})
	wantCode(t, err, "cancellation_pending")
	step(t, &j, domain.JobBlocked) // cleanup could not confirm stop
	_, err = j.Transition(domain.JobQueued, t0, "", domain.UserID{})
	wantCode(t, err, "cancellation_pending")
	step(t, &j, domain.JobCancelled)
	if j.CancellationPending() {
		t.Fatal("terminal job has no pending cancellation")
	}
}

func TestGateTokensAndExpiry(t *testing.T) {
	j := planned(t, domain.PolicyPlan, time.Hour)
	if _, err := j.OpenGate(domain.GatePlan, "tok", t0); err != nil {
		t.Fatal(err)
	}
	if j.Gate.PlanRevision != 1 || !j.Gate.ExpiresAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("gate binding/expiry not set: %+v", j.Gate)
	}
	for name, c := range map[string]struct {
		kind  domain.GateKind
		token string
		now   time.Time
		code  string
	}{
		"stale":   {domain.GatePlan, "old", t0, "stale_gate_token"},
		"kind":    {domain.GatePublish, "tok", t0, "no_open_gate"},
		"expired": {domain.GatePlan, "tok", t0.Add(time.Hour), "gate_expired"},
		"ok":      {domain.GatePlan, "tok", t0.Add(time.Minute), ""},
	} {
		if err := j.CheckGate(c.kind, c.token, domain.GateApprove, c.now); domain.CodeOf(err) != c.code {
			t.Errorf("%s: code %q, want %q (%v)", name, domain.CodeOf(err), c.code, err)
		}
	}
	if _, ok := j.ExpireGate(t0.Add(time.Minute)); ok {
		t.Fatal("stale timeout wake-up must be a no-op")
	}
	ev, ok := j.ExpireGate(t0.Add(time.Hour))
	if !ok || j.Gate != nil || j.Cancellation == nil || ev.Reason != "approval_timeout" || ev.Cancellation == nil {
		t.Fatalf("expiry: ok=%v gate=%v cancel=%+v ev=%+v", ok, j.Gate, j.Cancellation, ev)
	}
	_, err := j.DecideGate(domain.GatePlan, "tok", domain.GateApprove, t0, domain.UserID{})
	wantCode(t, err, "no_open_gate")
	step(t, &j, domain.JobCancelled)
}

func TestGateRequiresDecisionToLeave(t *testing.T) {
	j := planned(t, domain.PolicyPlan, 0)
	if _, err := j.OpenGate(domain.GatePlan, "tok", t0); err != nil {
		t.Fatal(err)
	}
	for _, to := range []domain.JobState{domain.JobRunning, domain.JobRejected, domain.JobPlanning} {
		_, err := j.Transition(to, t0, "", domain.UserID{})
		wantCode(t, err, "gate_decision_required")
	}
	step(t, &j, domain.JobBlocked)
	if j.Gate != nil {
		t.Fatal("leaving awaiting_approval must clear the gate")
	}
	_, err := j.Transition(domain.JobAwaitingApproval, t0, "", domain.UserID{})
	wantCode(t, err, "illegal_transition")
}

func TestNewJobRejectsBadInput(t *testing.T) {
	req, actor := testRequest()
	jid := id[domain.JobID](5)
	_, err := domain.NewJob(jid, req, actor, testProject(req, "yolo", 0), t0)
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("unknown policy: %v", err)
	}
	other := actor
	other.WorkspaceID = id[domain.WorkspaceID](9)
	_, err = domain.NewJob(jid, req, other, testProject(req, domain.PolicyNone, 0), t0)
	wantCode(t, err, "workspace_mismatch")
	foreign := testProject(req, domain.PolicyNone, 0)
	foreign.WorkspaceID = id[domain.WorkspaceID](9)
	_, err = domain.NewJob(jid, req, actor, foreign, t0)
	wantCode(t, err, "project_mismatch")
	noOwner := req
	noOwner.OwnerID = domain.UserID{}
	_, err = domain.NewJob(jid, noOwner, actor, testProject(req, domain.PolicyNone, 0), t0)
	wantCode(t, err, "ownership_incomplete")
}

func TestReplyRouteValidateFor(t *testing.T) {
	me := domain.ExternalIdentity{Provider: domain.ProviderDiscord, Subject: "u1"}
	r := domain.ReplyRoute{Source: domain.SourceDiscord, Destination: "dm1", Recipient: me, Private: true}
	if err := r.ValidateFor(me); err != nil {
		t.Fatal(err)
	}
	shared := r
	shared.Private = false
	if err := shared.ValidateFor(me); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("shared route: %v", err)
	}
	if err := r.ValidateFor(domain.ExternalIdentity{Provider: domain.ProviderDiscord, Subject: "u2"}); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("someone else's route: %v", err)
	}
}

func TestParseApprovalPolicy(t *testing.T) {
	if p, err := domain.ParseApprovalPolicy(""); err != nil || p != domain.PolicyNone {
		t.Fatalf("default = %q, %v", p, err)
	}
	if _, err := domain.ParseApprovalPolicy("merge"); err == nil {
		t.Fatal("unknown policy must be rejected")
	}
}

func TestSubtaskTransitions(t *testing.T) {
	s := domain.Subtask{State: domain.TaskPending}
	for _, to := range []domain.TaskState{domain.TaskRunning, domain.TaskPending, domain.TaskRunning, domain.TaskSucceeded, domain.TaskIntegrated} {
		if err := s.Transition(to, t0, ""); err != nil {
			t.Fatal(err)
		}
	}
	if s.Attempts != 2 || s.Version != 5 {
		t.Fatalf("attempts=%d version=%d", s.Attempts, s.Version)
	}
	if err := s.Transition(domain.TaskRunning, t0, ""); err == nil {
		t.Fatal("integrated is terminal")
	}
	if domain.CanTransitionTask(domain.TaskPending, domain.TaskIntegrated) {
		t.Fatal("pending cannot be integrated without success")
	}
}

func TestOwnershipCheckWorkspaceHidesExistence(t *testing.T) {
	o := domain.Ownership{WorkspaceID: id[domain.WorkspaceID](1), OwnerID: id[domain.UserID](2)}
	if err := o.CheckWorkspace(id[domain.WorkspaceID](3)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-workspace = %v, want ErrNotFound", err)
	}
}

func TestQuotaRecordActive(t *testing.T) {
	q := domain.QuotaRecord{}
	if !q.Active(t0) {
		t.Fatal("unknown reset stays active until cleared")
	}
	q.ResetAt = t0
	if q.Active(t0) {
		t.Fatal("hold ends at reset")
	}
}
