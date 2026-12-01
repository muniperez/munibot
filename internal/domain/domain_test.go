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

func newJob(t *testing.T, p domain.ApprovalPolicy, timeout time.Duration) domain.Job {
	t.Helper()
	ws, owner := id[domain.WorkspaceID](1), id[domain.UserID](2)
	req := domain.Request{
		ID: id[domain.RequestID](3), Ownership: domain.Ownership{WorkspaceID: ws, OwnerID: owner},
		ProjectID: id[domain.ProjectID](4), Source: domain.SourceRef{Source: domain.SourceDiscord, Key: "m1"},
	}
	j, err := domain.NewJob(id[domain.JobID](5), req, domain.Actor{UserID: owner, WorkspaceID: ws},
		domain.PolicySnapshot{Approval: p, GateTimeout: timeout}, "main", t0)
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

func TestJobPolicyGates(t *testing.T) {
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
			j := newJob(t, c.policy, 0)
			step(t, &j, domain.JobQueued)
			step(t, &j, domain.JobPlanning)
			if c.planGate {
				if j.NextAfterPlanning() != domain.JobAwaitingApproval {
					t.Fatal("plan gate expected")
				}
				if _, err := j.OpenGate(domain.Gate{Kind: domain.GatePlan, Token: "p1", PlanRevision: 1}, t0); err != nil {
					t.Fatal(err)
				}
				if err := j.CheckGate(domain.GatePlan, "p1", domain.GateApprove, t0); err != nil {
					t.Fatal(err)
				}
			} else {
				if j.NextAfterPlanning() != domain.JobRunning {
					t.Fatal("no plan gate expected")
				}
				if _, err := j.OpenGate(domain.Gate{Kind: domain.GatePlan, Token: "p1"}, t0); !errors.Is(err, domain.ErrFailedPrecondition) {
					t.Fatalf("gate not required by policy must fail, got %v", err)
				}
			}
			step(t, &j, domain.JobRunning)
			if j.Gate != nil {
				t.Fatal("leaving awaiting_approval must clear the gate")
			}
			step(t, &j, domain.JobValidating)
			if got := j.NextAfterValidation(); (got == domain.JobAwaitingApproval) != c.pubGate {
				t.Fatalf("NextAfterValidation = %s", got)
			}
			if c.pubGate {
				g := domain.Gate{Kind: domain.GatePublish, Token: "x", ValidatedHeadSHA: "abc", RepositoryID: 9, BaseRef: "main"}
				if _, err := j.OpenGate(g, t0); err != nil {
					t.Fatal(err)
				}
				if err := j.CheckGate(domain.GatePublish, "x", domain.GateRevise, t0); domain.CodeOf(err) != "revise_not_allowed" {
					t.Fatalf("revise on publish gate: %v", err)
				}
			}
			step(t, &j, domain.JobPublishing)
			step(t, &j, domain.JobCompleted)
			if !j.State.Terminal() {
				t.Fatal("completed must be terminal")
			}
			if _, err := j.Transition(domain.JobCancelled, t0, "", domain.UserID{}); err == nil {
				t.Fatal("terminal job must not transition")
			}
		})
	}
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

func TestJobQueuedResumesRecordedPhase(t *testing.T) {
	j := newJob(t, domain.PolicyNone, 0)
	step(t, &j, domain.JobQueued)
	step(t, &j, domain.JobPlanning)
	step(t, &j, domain.JobRunning)
	eligible := t0.Add(time.Hour)
	if _, err := j.Requeue(domain.JobRunning, eligible, t0, "quota_wait", domain.UserID{}); err != nil {
		t.Fatal(err)
	}
	if j.EligibleAt != eligible || j.HoldReason != "quota_wait" {
		t.Fatalf("requeue did not record eligibility: %+v", j)
	}
	if _, err := j.Transition(domain.JobPlanning, t0, "", domain.UserID{}); domain.CodeOf(err) != "wrong_resume_phase" {
		t.Fatalf("queued must resume recorded phase, got %v", err)
	}
	step(t, &j, domain.JobRunning)
	if !j.EligibleAt.IsZero() || j.HoldReason != "" {
		t.Fatal("leaving queued must clear hold data")
	}
}

func TestJobCancellationPending(t *testing.T) {
	j := newJob(t, domain.PolicyNone, 0)
	step(t, &j, domain.JobQueued)
	step(t, &j, domain.JobPlanning)
	step(t, &j, domain.JobRunning)
	v := j.Version
	if !j.RequestCancel(domain.CancellationIntent{ActorUserID: id[domain.UserID](2), RequestedAt: t0}) || j.Version != v+1 {
		t.Fatal("first cancel must be accepted and bump version")
	}
	if j.RequestCancel(domain.CancellationIntent{RequestedAt: t0}) {
		t.Fatal("second cancel must be a no-op")
	}
	if _, err := j.Transition(domain.JobValidating, t0, "", domain.UserID{}); domain.CodeOf(err) != "cancellation_pending" {
		t.Fatalf("progress after cancel: %v", err)
	}
	step(t, &j, domain.JobBlocked) // cleanup could not confirm stop
	if _, err := j.Transition(domain.JobQueued, t0, "", domain.UserID{}); domain.CodeOf(err) != "cancellation_pending" {
		t.Fatalf("retry while cancel pending: %v", err)
	}
	step(t, &j, domain.JobCancelled)
	if j.CancellationPending() {
		t.Fatal("terminal job has no pending cancellation")
	}
}

func TestGateTokensAndExpiry(t *testing.T) {
	j := newJob(t, domain.PolicyPlan, time.Hour)
	step(t, &j, domain.JobQueued)
	step(t, &j, domain.JobPlanning)
	j.PlanRevision = 1
	if _, err := j.OpenGate(domain.Gate{Kind: domain.GatePlan, Token: "tok"}, t0); err != nil {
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
	// A pre-dispatch revision supersedes the gate.
	step(t, &j, domain.JobPlanning)
	if err := j.CheckGate(domain.GatePlan, "tok", domain.GateApprove, t0); domain.CodeOf(err) != "no_open_gate" {
		t.Fatalf("superseded gate still open: %v", err)
	}
	if _, err := j.Transition(domain.JobAwaitingApproval, t0, "", domain.UserID{}); domain.CodeOf(err) != "no_gate" {
		t.Fatalf("awaiting_approval without gate: %v", err)
	}
}

func TestNewJobRejectsBadInput(t *testing.T) {
	ws, owner := id[domain.WorkspaceID](1), id[domain.UserID](2)
	req := domain.Request{
		ID: id[domain.RequestID](3), Ownership: domain.Ownership{WorkspaceID: ws, OwnerID: owner},
		ProjectID: id[domain.ProjectID](4), Source: domain.SourceRef{Source: domain.SourceDiscord, Key: "m1"},
	}
	actor := domain.Actor{UserID: owner, WorkspaceID: ws}
	if _, err := domain.NewJob(id[domain.JobID](5), req, actor, domain.PolicySnapshot{Approval: "yolo"}, "main", t0); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("unknown policy: %v", err)
	}
	other := actor
	other.WorkspaceID = id[domain.WorkspaceID](9)
	if _, err := domain.NewJob(id[domain.JobID](5), req, other, domain.PolicySnapshot{Approval: domain.PolicyNone}, "main", t0); domain.CodeOf(err) != "workspace_mismatch" {
		t.Fatalf("cross-workspace initiator: %v", err)
	}
	noOwner := req
	noOwner.OwnerID = domain.UserID{}
	if _, err := domain.NewJob(id[domain.JobID](5), noOwner, actor, domain.PolicySnapshot{Approval: domain.PolicyNone}, "main", t0); domain.CodeOf(err) != "ownership_incomplete" {
		t.Fatalf("missing owner: %v", err)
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
