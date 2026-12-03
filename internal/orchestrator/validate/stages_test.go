package validate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

var baseSHA = strings.Repeat("a", 40)
var taskSHA = strings.Repeat("b", 40)
var errLost = errors.New("synthetic lost response")

type fixture struct {
	Service
	db      *portstest.Store
	job     domain.Job
	task    domain.Subtask
	project domain.Project
	fence   domain.Fence
	git     *fakeGit
	remote  *fakeDelivery
}

func newFixture(t *testing.T, policy domain.ApprovalPolicy) fixture {
	t.Helper()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := portstest.NewClock(now)
	db := portstest.NewStore(clock)
	g := ports.RandomIDs{}
	o := domain.Ownership{WorkspaceID: ports.NewID[domain.WorkspaceID](g), OwnerID: ports.NewID[domain.UserID](g)}
	p := domain.Project{
		ID: ports.NewID[domain.ProjectID](g), Ownership: o, BaseRef: "main",
		Repository: domain.Repository{ID: 73, Name: "demo", Owner: "demo", InstallationID: 32},
		Policy:     domain.PolicySnapshot{Approval: policy},
		Checks:     []domain.Check{{ID: "test", Argv: []string{"go", "test", "./..."}, Dir: ".", Timeout: time.Minute}},
	}
	r := domain.Request{
		ID: ports.NewID[domain.RequestID](g), Ownership: o, ProjectID: p.ID,
		Source: domain.SourceRef{Source: domain.SourceGitHub, Key: "example"},
		Issue:  &domain.IssueRef{RepositoryID: p.Repository.ID, Number: 7},
	}
	ctx := t.Context()
	must(t, db.Projects().CreateProject(ctx, p))
	_, _, err := db.Requests().CreateRequest(ctx, r)
	must(t, err)
	j, err := domain.NewJob(ports.NewID[domain.JobID](g), r, domain.Actor{WorkspaceID: o.WorkspaceID, UserID: o.OwnerID}, p, now)
	must(t, err)
	j.State, j.BaseSHA, j.HeadSHA, j.PlanRevision, j.ApprovedPlanRevision = domain.JobRunning, baseSHA, baseSHA, 1, 1
	must(t, db.Jobs().CreateJob(ctx, j))
	spec := domain.PlanTask{ID: "impl", Title: "Implement", Instructions: "Change example", OwnedPaths: []string{"src/"},
		Acceptance: []string{"The example passes"}}
	must(t, db.Plans().CreatePlan(ctx, domain.Plan{
		JobID: j.ID, Ownership: o, Revision: 1, Document: domain.PlanDocument{Subtasks: []domain.PlanTask{spec}}, BaseSHA: baseSHA,
	}))
	task := domain.Subtask{
		ID: ports.NewID[domain.SubtaskID](g), Ownership: o, JobID: j.ID, PlanRevision: 1, Key: spec.ID, Spec: spec,
		State: domain.TaskSucceeded, Version: 1, ParentSHA: baseSHA, ResultSHA: taskSHA, Route: domain.WorkerRoute{Provider: "copilot"},
	}
	must(t, db.Subtasks().CreateSubtasks(ctx, task))
	lease, err := db.Leases().AcquireLease(ctx, domain.LeaseKey{WorkspaceID: o.WorkspaceID, Kind: "job", ID: j.ID.String()},
		o.OwnerID, "validator-1", time.Hour)
	must(t, err)
	git := &fakeGit{
		refs:    map[string]string{JobBranch(j.ID): baseSHA, TaskBranch(j.ID, task.ID.String()): taskSHA},
		changes: []Change{{Path: "src/example.go", OldMode: "100644", NewMode: "100644"}},
	}
	remote := &fakeDelivery{}
	return fixture{
		Service: Service{Store: db, Refs: git, Git: git, Delivery: remote, Authorizer: authorize(nil), Clock: clock,
			Redact: func(s string) string { return strings.ReplaceAll(s, "synthetic-sensitive", "[redacted]") },
			Checks: checkFunc(func(context.Context, CheckRun) ([]ports.ExecResult, error) {
				return []ports.ExecResult{{Output: "synthetic-sensitive"}}, nil
			}),
			Review: reviewFunc(func(_ context.Context, in ReviewInput) (ReviewOutput, error) {
				if in.Job.HeadSHA != taskSHA || len(in.Checks) != 1 || in.Checks[0].Output != "[redacted]" ||
					in.Diff != "patch" || len(in.ImplementationProviders) != 1 || in.ImplementationProviders[0] != "copilot" {
					t.Fatalf("wrong pinned reviewer input: %+v", in)
				}
				return ReviewOutput{Answer: `{"verdict":"pass","findings":[]}`, Provider: "codex"}, nil
			})},
		db: db, job: j, task: task, project: p, fence: lease.Fence(), git: git, remote: remote,
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f fixture) integrate(t *testing.T) domain.Job {
	t.Helper()
	j, err := f.Integrate(t.Context(), f.fence, f.task.ID)
	must(t, err)
	return j
}

func (f fixture) validate(t *testing.T) domain.Job {
	t.Helper()
	j, err := f.Validate(t.Context(), f.fence)
	must(t, err)
	return j
}

func TestGatedDraftReconcilesLostResponses(t *testing.T) {
	f := newFixture(t, domain.PolicyPlanAndPublish)
	if j := f.integrate(t); j.State != domain.JobValidating || j.HeadSHA != taskSHA {
		t.Fatalf("wrong integration result: %+v", j)
	}
	j := f.validate(t)
	if j.State != domain.JobAwaitingApproval || j.Gate == nil || !j.Gate.GateBinding.Matches(domain.GatePublish, j.Candidate()) {
		t.Fatalf("gate is not bound to the exact candidate: %+v", j)
	}
	_, err := f.Publish(t.Context(), f.fence)
	must(t, err)
	if f.remote.pushes != 0 {
		t.Fatal("pushed before approval")
	}
	prior := j.Version
	ev, err := j.DecideGate(domain.GatePublish, j.Gate.Token, domain.GateApprove, f.Clock.Now(), j.OwnerID)
	must(t, err)
	must(t, f.db.Jobs().UpdateJob(t.Context(), j, prior, domain.Fence{}, ev))
	f.remote.losePush, f.remote.loseDraft = true, true
	for range 2 {
		if _, err := f.Publish(t.Context(), f.fence); !errors.Is(err, errLost) {
			t.Fatalf("expected lost write response, got %v", err)
		}
	}
	j, err = f.Publish(t.Context(), f.fence)
	must(t, err)
	if j.State != domain.JobCompleted || f.remote.pushes != 1 || f.remote.drafts != 1 ||
		!strings.Contains(f.remote.draftBody, "Refs #7") || !strings.Contains(f.remote.draftBody, marker(j)) {
		t.Fatalf("delivery was not verified and deduplicated: %s %+v", j.State, f.remote)
	}
	f.remote.loseComment = true
	if err := f.SyncIssueStatus(t.Context(), f.fence); !errors.Is(err, errLost) {
		t.Fatalf("expected lost comment response, got %v", err)
	}
	must(t, f.SyncIssueStatus(t.Context(), f.fence))
	must(t, f.SyncIssueStatus(t.Context(), f.fence))
	if f.remote.comments != 1 || f.remote.commentUpdates != 1 || !strings.Contains(f.remote.commentBody, "Draft pull request: #9") {
		t.Fatalf("expected a single reconciled issue comment: %+v", f.remote)
	}
}

func TestIntegrationReconcilesAppliedRefAndRejectsProtectedHistory(t *testing.T) {
	t.Run("lost ref response", func(t *testing.T) {
		f := newFixture(t, domain.PolicyNone)
		f.git.loseRef = true
		if _, err := f.Integrate(t.Context(), f.fence, f.task.ID); !errors.Is(err, errLost) {
			t.Fatalf("expected lost CAS response, got %v", err)
		}
		if j := f.integrate(t); j.HeadSHA != taskSHA || j.State != domain.JobValidating || f.git.refWrites != 1 {
			t.Fatalf("ref checkpoint was not reconciled: %+v", j)
		}
	})
	t.Run("protected CI hidden in history", func(t *testing.T) {
		f := newFixture(t, domain.PolicyNone)
		middle := strings.Repeat("c", 40)
		f.git.history = []string{middle, taskSHA}
		f.git.firstChanges = []Change{{Path: ".GitHub/Workflows/build.yml", OldMode: "000000", NewMode: "100644"}}
		f.task.Spec.OwnedPaths = []string{".GitHub/", "src/"}
		// The integration check itself rejects the path, independent of plan approval.
		if err := checkChanges(f.project, f.task.Spec.OwnedPaths, f.git.firstChanges); !errors.Is(err, domain.ErrPermissionDenied) {
			t.Fatalf("CI change not denied: %v", err)
		}
		j := f.integrate(t)
		if j.State != domain.JobBlocked || j.HoldReason != "disallowed_task_change" || f.git.refWrites != 0 {
			t.Fatalf("protected historical change was integrated: %+v", j)
		}
	})
}

func TestPublicationRejectsExternalChangesAndRevocation(t *testing.T) {
	for _, mode := range []string{"changed local head", "revoked authorization", "existing unrelated remote head", "cancelled after push"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, domain.PolicyNone)
			f.integrate(t)
			j := f.validate(t)
			if j.State != domain.JobPublishing {
				t.Fatal(j.State)
			}
			switch mode {
			case "changed local head":
				f.git.refs[JobBranch(j.ID)] = baseSHA
			case "revoked authorization":
				f.Authorizer = authorize(domain.ErrPermissionDenied)
			case "existing unrelated remote head":
				f.remote.sha = baseSHA
			case "cancelled after push":
				f.remote.losePush = true
				j, err := f.Publish(t.Context(), f.fence)
				if !errors.Is(err, errLost) {
					t.Fatalf("expected lost push response: %v", err)
				}
				prior := j.Version
				ev, _ := j.RequestCancel(domain.CancellationIntent{RequestedAt: f.Clock.Now(), ActorUserID: j.OwnerID, Reason: "operator"})
				must(t, f.db.Jobs().UpdateJob(t.Context(), j, prior, domain.Fence{}, ev))
				_, err = f.Publish(t.Context(), f.fence)
				must(t, err)
				if f.remote.pushes != 1 || f.remote.drafts != 0 {
					t.Fatalf("cancellation did not stop new effects: %+v", f.remote)
				}
				return
			}
			_, err := f.Publish(t.Context(), f.fence)
			if err == nil || f.remote.pushes != 0 || f.remote.drafts != 0 {
				t.Fatalf("untrusted candidate was not held: %+v; err %v", f.remote, err)
			}
		})
	}
}

func TestReconciliationWillNotReplaceClosedOrNonDraftPR(t *testing.T) {
	for _, closeDraft := range []bool{false, true} {
		f := newFixture(t, domain.PolicyNone)
		f.integrate(t)
		f.validate(t)
		f.remote.loseDraft = true
		if _, err := f.Publish(t.Context(), f.fence); !errors.Is(err, errLost) {
			t.Fatalf("expected lost draft response: %v", err)
		}
		if closeDraft {
			f.remote.pr.Open = false
		} else {
			f.remote.pr.Draft = false
		}
		if _, err := f.Publish(t.Context(), f.fence); domain.CodeOf(err) != "draft_target_mismatch" || f.remote.drafts != 1 {
			t.Fatalf("existing PR did not block delivery: %v (creates: %d)", err, f.remote.drafts)
		}
	}
}

func TestUncertainDraftLookupMissDoesNotCreateAnotherDraft(t *testing.T) {
	for _, responseLost := range []bool{false, true} {
		name := "known remote ID"
		if responseLost {
			name = "lost response"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, domain.PolicyNone)
			f.integrate(t)
			f.validate(t)
			f.remote.loseDraft, f.remote.hideDraft = responseLost, true
			ctx := t.Context()
			if _, err := f.Publish(ctx, f.fence); !domain.IsRetryable(err) {
				t.Fatalf("initial publication = %v, want uncertain", err)
			}
			lookups := f.remote.draftLookups
			for _, attempt := range []func(context.Context, domain.Fence) (domain.Job, error){f.ReconcileDeliveries, f.Publish} {
				if _, err := attempt(ctx, f.fence); !domain.IsRetryable(err) {
					t.Fatalf("empty lookup = %v, want retryable", err)
				}
			}
			if f.remote.drafts != 1 || f.remote.draftLookups != lookups+2 || f.remote.comments != 0 {
				t.Fatalf("retries must only look up the draft: %+v", f.remote)
			}
			f.remote.hideDraft = false
			job, err := f.ReconcileDeliveries(ctx, f.fence)
			must(t, err)
			d, err := f.db.Deliveries().GetDelivery(ctx, job.WorkspaceID, job.ID, domain.EffectDraftPR)
			must(t, err)
			if job.State != domain.JobCompleted || d.Status != domain.DeliveryConfirmed || d.Number != 9 || f.remote.drafts != 1 {
				t.Fatalf("existing PR not adopted: state=%s delivery=%+v creates=%d", job.State, d, f.remote.drafts)
			}
		})
	}
}

func TestPublishRetriesUncertainPushButReconcileOnlyReads(t *testing.T) {
	for _, current := range []string{"absent", "recorded", "unattributed"} {
		t.Run(current, func(t *testing.T) {
			f := newFixture(t, domain.PolicyNone)
			f.integrate(t)
			job := f.validate(t)
			ctx := t.Context()
			f.remote.failPush = true
			if _, err := f.Publish(ctx, f.fence); domain.CodeOf(err) != "push_unconfirmed" || !errors.Is(err, errLost) {
				t.Fatalf("failed push = %v, want retryable unconfirmed push", err)
			}
			d, err := f.db.Deliveries().GetDelivery(ctx, job.WorkspaceID, job.ID, domain.EffectPushBranch)
			must(t, err)
			if d.Status != domain.DeliveryUncertain || f.remote.sha != "" || f.remote.drafts != 0 {
				t.Fatalf("unexpected checkpoint: %+v, remote %+v", d, f.remote)
			}
			if current != "absent" {
				f.remote.sha = baseSHA
			}
			if current == "recorded" {
				d.RemoteID = baseSHA
				prior := d.Version
				d.Version++
				must(t, f.db.Deliveries().UpdateDelivery(ctx, d, prior, f.fence))
			}
			f.remote.failPush = false
			_, err = f.ReconcileDeliveries(ctx, f.fence)
			if err == nil || f.remote.pushes != 1 || f.remote.drafts != 0 {
				t.Fatalf("reconcile must only look up the push: err=%v, remote=%+v", err, f.remote)
			}
			job, err = f.Publish(ctx, f.fence)
			if current == "unattributed" {
				if domain.CodeOf(err) != "unexpected_remote_head" || f.remote.pushes != 1 || f.remote.drafts != 0 {
					t.Fatalf("advance overwrote an unexpected head: err=%v, remote=%+v", err, f.remote)
				}
				return
			}
			must(t, err)
			if job.State != domain.JobCompleted || f.remote.pushes != 2 || f.remote.drafts != 1 {
				t.Fatalf("advance did not retry push and finish: %s, remote=%+v", job.State, f.remote)
			}
		})
	}
}

func TestUncertainCommentWithoutVisibleMarkerIsNeverReposted(t *testing.T) {
	f := newFixture(t, domain.PolicyNone)
	ctx := t.Context()
	f.remote.loseComment, f.remote.hideComment = true, true
	if err := f.SyncIssueStatus(ctx, f.fence); !errors.Is(err, errLost) {
		t.Fatalf("initial comment = %v, want lost response", err)
	}
	if _, err := f.ReconcileDeliveries(ctx, f.fence); !domain.IsRetryable(err) {
		t.Fatalf("reconcile = %v, want retryable", err)
	}
	if err := f.SyncIssueStatus(ctx, f.fence); !domain.IsRetryable(err) {
		t.Fatalf("status sync = %v, want retryable", err)
	}
	f.remote.hideComment = false
	_, err := f.ReconcileDeliveries(ctx, f.fence)
	must(t, err)
	d, err := f.db.Deliveries().GetDelivery(ctx, f.job.WorkspaceID, f.job.ID, domain.EffectIssueComment)
	must(t, err)
	if d.Status != domain.DeliveryConfirmed || d.RemoteID != "8" || f.remote.comments != 1 || f.remote.commentUpdates != 0 {
		t.Fatalf("comment not adopted by lookup: %+v, remote %+v", d, f.remote)
	}
}

func TestValidationCorrectionBudgetAndInfrastructure(t *testing.T) {
	f := newFixture(t, domain.PolicyPlan)
	f.integrate(t)
	f.Checks = checkFunc(func(context.Context, CheckRun) ([]ports.ExecResult, error) { return nil, errLost })
	if j, err := f.Validate(t.Context(), f.fence); !errors.Is(err, errLost) || j.CorrectiveRounds != 0 || j.State != domain.JobValidating {
		t.Fatalf("infrastructure failure consumed a fix round: %+v %v", j, err)
	}
	f.Checks = checkFunc(func(context.Context, CheckRun) ([]ports.ExecResult, error) {
		return []ports.ExecResult{{ExitCode: 1, Output: "synthetic-sensitive"}}, nil
	})
	j := f.validate(t)
	for round := 1; round <= 2; round++ {
		if j.State != domain.JobRunning || j.CorrectiveRounds != round {
			t.Fatalf("unexpected corrective state: %+v", j)
		}
		tasks, err := f.db.Subtasks().ListSubtasks(t.Context(), j.WorkspaceID, j.ID)
		must(t, err)
		i := slices.IndexFunc(tasks, func(t domain.Subtask) bool { return t.CorrectiveRound == round })
		if i < 0 || !slices.Equal(tasks[i].Spec.OwnedPaths, f.task.Spec.OwnedPaths) || tasks[i].Key == f.task.Key {
			t.Fatalf("corrective task scope is incorrect: %+v", tasks)
		}
		task := tasks[i]
		prior := task.Version
		task.Version++
		task.State = domain.TaskIntegrated
		task.Route = f.task.Route
		must(t, f.db.Subtasks().UpdateSubtask(t.Context(), task, prior, f.fence))
		prior = j.Version
		ev, err := j.Transition(domain.JobValidating, f.Clock.Now(), "test", domain.UserID{})
		must(t, err)
		must(t, f.db.Jobs().UpdateJob(t.Context(), j, prior, f.fence, ev))
		j = f.validate(t)
	}
	if j.State != domain.JobFailed || j.CorrectiveRounds != 2 || j.FailureCode != "validation_attempts_exhausted" {
		t.Fatalf("validation did not stop after two fix rounds: %+v", j)
	}
}

func TestEmptyCorrectiveTaskIntegratesAsNoOpAndRevalidates(t *testing.T) {
	for _, tc := range []struct {
		name       string
		laterPass  bool
		wantState  domain.JobState
		wantRounds int
	}{
		{"revalidation passes and publishes", true, domain.JobCompleted, 1},
		{"repeated failure exhausts rounds", false, domain.JobFailed, domain.MaxCorrectiveRounds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, domain.PolicyNone)
			f.git.ranges = map[[2]string][]Change{{baseSHA, taskSHA}: f.git.changes}
			f.git.diffs = map[[2]string]string{{baseSHA, taskSHA}: "base-to-task patch"}
			reviews := 0
			f.Review = reviewFunc(func(_ context.Context, in ReviewInput) (ReviewOutput, error) {
				if in.Job.HeadSHA != taskSHA || in.Diff != "base-to-task patch" {
					t.Fatalf("re-review did not pin the original base-to-head candidate: %+v %q", in.Job, in.Diff)
				}
				reviews++
				if tc.laterPass && reviews > 1 {
					return ReviewOutput{Answer: `{"verdict":"pass","findings":[]}`, Provider: "codex"}, nil
				}
				return ReviewOutput{Answer: `{"verdict":"changes_required","findings":["synthetic finding"]}`, Provider: "codex"}, nil
			})
			f.integrate(t)
			j := f.validate(t)
			// A clean corrective worker leaves its result at its parent commit.
			for j.State == domain.JobRunning {
				tasks, err := f.db.Subtasks().ListSubtasks(t.Context(), j.WorkspaceID, j.ID)
				must(t, err)
				i := slices.IndexFunc(tasks, func(t domain.Subtask) bool {
					return t.CorrectiveRound == j.CorrectiveRounds && t.State == domain.TaskPending
				})
				if i < 0 {
					t.Fatalf("no pending corrective task: %+v", tasks)
				}
				task := tasks[i]
				prior := task.Version
				task.Version++
				task.State, task.ParentSHA, task.ResultSHA, task.Route = domain.TaskSucceeded, taskSHA, taskSHA, f.task.Route
				must(t, f.db.Subtasks().UpdateSubtask(t.Context(), task, prior, f.fence))
				f.git.refs[TaskBranch(j.ID, task.ID.String())] = taskSHA
				writes, merges := f.git.refWrites, f.git.merges
				j, err = f.Integrate(t.Context(), f.fence, task.ID)
				must(t, err)
				if j.State != domain.JobValidating || j.HeadSHA != taskSHA || f.git.refWrites != writes || f.git.merges != merges ||
					f.git.refs[JobBranch(j.ID)] != taskSHA {
					t.Fatalf("empty corrective task was not a no-op integration: %+v git %+v", j, f.git)
				}
				current, err := f.db.Subtasks().GetSubtask(t.Context(), j.WorkspaceID, task.ID)
				must(t, err)
				if current.State != domain.TaskIntegrated {
					t.Fatalf("empty corrective task not integrated: %+v", current)
				}
				j = f.validate(t)
			}
			if j.State == domain.JobPublishing {
				j, _ = f.Publish(t.Context(), f.fence)
			}
			if j.State != tc.wantState || j.CorrectiveRounds != tc.wantRounds || j.HoldReason != "" {
				t.Fatalf("unexpected terminal state: %+v", j)
			}
			if !tc.laterPass && j.FailureCode != "validation_attempts_exhausted" {
				t.Fatalf("expected exhausted rounds, got %+v", j)
			}
			if tc.laterPass && f.remote.drafts != 1 {
				t.Fatalf("passing candidate not published: %+v", f.remote)
			}
		})
	}
}

func TestEmptyTotalDiffFailsWithoutPublishing(t *testing.T) {
	f := newFixture(t, domain.PolicyNone)
	f.git.changes = nil
	f.Review = reviewFunc(func(context.Context, ReviewInput) (ReviewOutput, error) {
		t.Fatal("reviewed an empty candidate")
		return ReviewOutput{}, nil
	})
	j := f.integrate(t)
	if j.State != domain.JobValidating || j.HeadSHA != baseSHA || f.git.refWrites != 0 || f.git.merges != 0 {
		t.Fatalf("empty original task was not a no-op integration: %+v", j)
	}
	j = f.validate(t)
	if j.State != domain.JobFailed || j.FailureCode != "no_changes" || f.remote.pushes != 0 || f.remote.drafts != 0 {
		t.Fatalf("empty candidate was not rejected: %+v %+v", j, f.remote)
	}
}

type fakeGit struct {
	refs                  map[string]string
	history               []string
	changes, firstChanges []Change
	loseRef               bool
	refWrites, merges     int
	// When set, ranges and diffs are keyed by (from, to); missing ranges are empty.
	ranges map[[2]string][]Change
	diffs  map[[2]string]string
}

func (g *fakeGit) ResolveRef(_ context.Context, _ domain.Repository, ref string) (string, error) {
	return g.refs[ref], nil
}
func (g *fakeGit) UpdateRef(_ context.Context, _ domain.Repository, ref, old, next string) error {
	if g.refs[ref] != old {
		return domain.ErrConflict
	}
	g.refWrites++
	g.refs[ref] = next
	if g.loseRef {
		g.loseRef = false
		return errLost
	}
	return nil
}
func (g *fakeGit) LinearHistory(_ context.Context, _ domain.Repository, from, to string) ([]string, error) {
	if from == to {
		return nil, nil
	}
	if len(g.history) > 0 {
		return g.history, nil
	}
	return []string{taskSHA}, nil
}
func (*fakeGit) IsAncestor(context.Context, domain.Repository, string, string) (bool, error) {
	return true, nil
}
func (g *fakeGit) Changes(_ context.Context, _ domain.Repository, from, to string) ([]Change, error) {
	if g.ranges != nil {
		return g.ranges[[2]string{from, to}], nil
	}
	if len(g.history) > 0 && to == g.history[0] {
		return g.firstChanges, nil
	}
	return g.changes, nil
}
func (g *fakeGit) PrepareMerge(_ context.Context, _ domain.Repository, _, source, _ string) (string, error) {
	g.merges++
	return source, nil
}
func (g *fakeGit) Diff(_ context.Context, _ domain.Repository, from, to string) (string, error) {
	if g.diffs != nil {
		return g.diffs[[2]string{from, to}], nil
	}
	return "patch", nil
}

type fakeDelivery struct {
	sha                                      string
	pr                                       ports.PullRequest
	pushes, drafts, comments, commentUpdates int
	draftLookups                             int
	losePush, loseDraft, loseComment         bool
	failPush                                 bool
	hideDraft, hideComment                   bool
	draftBody, commentBody                   string
}

func (g *fakeDelivery) RemoteBranchSHA(context.Context, domain.Repository, string) (string, error) {
	return g.sha, nil
}
func (g *fakeDelivery) PushBranch(_ context.Context, req ports.PushRequest) error {
	g.pushes++
	if g.failPush || g.sha != req.ExpectedRemoteSHA {
		return errLost
	}
	g.sha = req.SHA
	if g.losePush {
		return errLost
	}
	return nil
}
func (g *fakeDelivery) FindPullRequests(context.Context, domain.Repository, string, string, string) ([]ports.PullRequest, error) {
	g.draftLookups++
	if g.drafts == 0 || g.hideDraft {
		return nil, nil
	}
	return []ports.PullRequest{g.pr}, nil
}
func (g *fakeDelivery) CreateDraftPullRequest(_ context.Context, r ports.DraftPRRequest) (ports.PullRequest, error) {
	g.pr = ports.PullRequest{ID: 31, Number: 9, URL: "https://github.com/demo/demo/pull/9", Head: r.Head, Base: r.Base, HeadSHA: g.sha, Draft: true, Open: true}
	g.drafts++
	g.draftBody = r.Body
	if g.loseDraft {
		return ports.PullRequest{}, errLost
	}
	return g.pr, nil
}
func (g *fakeDelivery) FindIssueComments(context.Context, domain.Repository, int, string) ([]ports.IssueComment, error) {
	if g.comments == 0 || g.hideComment {
		return nil, nil
	}
	return []ports.IssueComment{{ID: 8}}, nil
}
func (g *fakeDelivery) CreateIssueComment(_ context.Context, _ domain.Repository, _ int, body string) (ports.IssueComment, error) {
	g.comments++
	g.commentBody = body
	if g.loseComment {
		return ports.IssueComment{}, errLost
	}
	return ports.IssueComment{ID: 8}, nil
}
func (g *fakeDelivery) UpdateIssueComment(_ context.Context, _ domain.Repository, _ int64, body string) error {
	g.commentBody = body
	g.commentUpdates++
	return nil
}

type authFunc func(context.Context, ports.AuthzRequest) error

func (f authFunc) Authorize(ctx context.Context, req ports.AuthzRequest) error { return f(ctx, req) }
func authorize(err error) authFunc {
	return func(context.Context, ports.AuthzRequest) error { return err }
}

type checkFunc func(context.Context, CheckRun) ([]ports.ExecResult, error)

func (f checkFunc) RunChecks(ctx context.Context, req CheckRun) ([]ports.ExecResult, error) {
	return f(ctx, req)
}

type reviewFunc func(context.Context, ReviewInput) (ReviewOutput, error)

func (f reviewFunc) Review(ctx context.Context, req ReviewInput) (ReviewOutput, error) {
	return f(ctx, req)
}
