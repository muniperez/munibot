package postgres_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/store/postgres"
	"github.com/muniperez/munibot/internal/store/postgres/pgtest"
)

type workEnv struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	db   *postgres.DB
	s    *postgres.WorkStore
	own  domain.Ownership
	now  time.Time
}

func genID[T domain.AnyID]() T { return domain.IDFromUUID[T](uuid.New()) }

func newWorkEnv(t *testing.T) *workEnv {
	t.Helper()
	pool := pgtest.New(t)
	ctx := context.Background()
	db := postgres.New(pool)
	return &workEnv{
		t: t, ctx: ctx, pool: pool, db: db, s: postgres.NewWorkStore(db),
		own: domain.Ownership{WorkspaceID: genID[domain.WorkspaceID](), OwnerID: genID[domain.UserID]()},
		now: time.Now().UTC().Truncate(time.Microsecond),
	}
}

func (e *workEnv) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *workEnv) wantKind(err error, kind error, code string) {
	e.t.Helper()
	if !errors.Is(err, kind) {
		e.t.Fatalf("want %v, got %v", kind, err)
	}
	if code != "" && domain.CodeOf(err) != code {
		e.t.Fatalf("want code %q, got %q (%v)", code, domain.CodeOf(err), err)
	}
}

func (e *workEnv) lease(key domain.LeaseKey, token int64, ttl time.Duration) domain.Fence {
	e.t.Helper()
	_, err := e.pool.Exec(e.ctx, `INSERT INTO orch_leases (workspace_id, kind, id, owner_id, holder, token, expires_at, heartbeat_at)
		VALUES ($1,$2,$3,$6,'test',$4, clock_timestamp() + $5::interval, clock_timestamp())
		ON CONFLICT (workspace_id, kind, id) DO UPDATE SET token = $4, expires_at = EXCLUDED.expires_at, released_at = NULL`,
		key.WorkspaceID, key.Kind, key.ID, token, ttl.String(), e.own.OwnerID)
	e.must(err)
	return domain.Fence{Key: key, Token: token}
}

func (e *workEnv) project(repoID int64) domain.Project {
	p := domain.Project{
		ID: genID[domain.ProjectID](), Ownership: e.own, Name: "proj", BaseRef: "main",
		Repository:          domain.Repository{ID: repoID, Owner: "acme", Name: "widgets", InstallationID: 7},
		Checks:              []domain.Check{{ID: "test", Argv: []string{"go", "test", "./..."}, Timeout: time.Minute}},
		Policy:              domain.PolicySnapshot{Approval: domain.PolicyPlan, GateTimeout: time.Hour},
		ProtectedPathOptIns: []string{".github/workflows/"},
		CreatedAt:           e.now, UpdatedAt: e.now,
	}
	e.must(e.s.CreateProject(e.ctx, p))
	return p
}

func (e *workEnv) request(p domain.Project, key string, issue int) domain.Request {
	r := domain.Request{
		ID: genID[domain.RequestID](), Ownership: e.own, ProjectID: p.ID,
		Source: domain.SourceRef{Source: domain.SourceGitHub, Key: key}, Text: "do it", ReceivedAt: e.now,
	}
	if issue > 0 {
		r.Issue = &domain.IssueRef{RepositoryID: p.Repository.ID, IssueID: 99, Number: issue, URL: "https://example.test/1"}
		r.Snapshot = &domain.IssueSnapshot{Title: "t", Body: "b", LabeledEventID: 5, LabeledAt: e.now}
	}
	got, created, err := e.s.CreateRequest(e.ctx, r)
	e.must(err)
	if !created {
		e.t.Fatal("expected created")
	}
	return got
}

func (e *workEnv) job(p domain.Project, r domain.Request) domain.Job {
	j, err := domain.NewJob(genID[domain.JobID](), r, domain.Actor{UserID: e.own.OwnerID, WorkspaceID: e.own.WorkspaceID}, p, e.now)
	e.must(err)
	e.must(e.s.CreateJob(e.ctx, j))
	return j
}

func TestWorkStore(t *testing.T) {
	e := newWorkEnv(t)
	other := domain.WorkspaceID(genID[domain.WorkspaceID]())

	p := e.project(100)
	t.Run("projects", func(t *testing.T) {
		got, err := e.s.GetProject(e.ctx, e.own.WorkspaceID, p.ID)
		e.must(err)
		if got.Repository != p.Repository || got.Policy != p.Policy || len(got.Checks) != 1 ||
			got.Checks[0].Timeout != time.Minute || !got.CreatedAt.Equal(p.CreatedAt) {
			t.Fatalf("round trip mismatch: %+v", got)
		}
		_, err = e.s.GetProject(e.ctx, other, p.ID)
		e.wantKind(err, domain.ErrNotFound, "")
		byRepo, err := e.s.ProjectByRepository(e.ctx, e.own.WorkspaceID, 100)
		e.must(err)
		if byRepo.ID != p.ID {
			t.Fatal("wrong project by repository")
		}
		dup := p
		dup.ID = genID[domain.ProjectID]()
		e.wantKind(e.s.CreateProject(e.ctx, dup), domain.ErrConflict, "")
		p.Name = "renamed"
		p.UpdatedAt = e.now.Add(time.Second)
		e.must(e.s.UpdateProject(e.ctx, p))
		if list, err := e.s.ListProjects(e.ctx, e.own.WorkspaceID); err != nil || len(list) != 1 || list[0].Name != "renamed" {
			t.Fatalf("list = %v, %v", list, err)
		}
	})

	t.Run("request dedup", func(t *testing.T) {
		r := e.request(p, "k1", 0)
		again := r
		again.ID = genID[domain.RequestID]()
		again.Text = "different"
		got, created, err := e.s.CreateRequest(e.ctx, again)
		e.must(err)
		if created || got.ID != r.ID || got.Text != "do it" {
			t.Fatalf("expected original request, created=%v got=%+v", created, got)
		}
		// Same key in another workspace is a different request.
		if _, err := e.s.RequestBySource(e.ctx, other, domain.SourceGitHub, "k1"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("cross-workspace lookup: %v", err)
		}
		gh := e.request(p, "k2", 12)
		if gh.Issue == nil || gh.Issue.Number != 12 || gh.Snapshot == nil || gh.Snapshot.Title != "t" {
			t.Fatalf("issue context lost: %+v", gh)
		}
	})

	t.Run("jobs", func(t *testing.T) {
		req := e.request(p, "job-req", 31)
		j := e.job(p, req)
		if _, err := e.s.JobByRequest(e.ctx, e.own.WorkspaceID, req.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.GetJob(e.ctx, other, j.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("cross-workspace get: %v", err)
		}

		// CreateJob validates the initial chain and owner consistency.
		bogus, err := domain.NewJob(genID[domain.JobID](), e.request(p, "bogus-req", 0), domain.Actor{UserID: e.own.OwnerID, WorkspaceID: e.own.WorkspaceID}, p, e.now)
		e.must(err)
		bogus.State, bogus.EventSeq = domain.JobCompleted, 1
		e.wantKind(e.s.CreateJob(e.ctx, bogus, domain.JobEvent{JobID: bogus.ID, Ownership: bogus.Ownership, Seq: 1,
			From: domain.JobReceived, To: domain.JobCompleted, At: e.now}), domain.ErrFailedPrecondition, "illegal_transition")
		gap := bogus
		gap.State, gap.EventSeq = domain.JobQueued, 2
		e.wantKind(e.s.CreateJob(e.ctx, gap, domain.JobEvent{JobID: gap.ID, Ownership: gap.Ownership, Seq: 2,
			From: domain.JobReceived, To: domain.JobQueued, At: e.now}), domain.ErrFailedPrecondition, "event_sequence")
		mismatched := bogus
		mismatched.State, mismatched.EventSeq = domain.JobReceived, 0
		mismatched.OwnerID = genID[domain.UserID]()
		e.wantKind(e.s.CreateJob(e.ctx, mismatched), domain.ErrInvalid, "unknown_reference")

		// received -> queued without a lease (control-plane action).
		ev, err := j.Transition(domain.JobQueued, e.now, "accepted", domain.UserID{})
		e.must(err)
		prev := j.Version - 1
		e.must(e.s.UpdateJob(e.ctx, j, prev, domain.Fence{}, ev))

		// Stale version conflicts.
		e.wantKind(e.s.UpdateJob(e.ctx, j, prev, domain.Fence{}, ev), domain.ErrConflict, "version_mismatch")

		stored, err := e.s.GetJob(e.ctx, e.own.WorkspaceID, j.ID)
		e.must(err)
		if stored.State != domain.JobQueued || stored.Version != j.Version || stored.EventSeq != 1 {
			t.Fatalf("stored = %+v", stored)
		}
		if nj, err := e.s.NonterminalJobForIssue(e.ctx, e.own.WorkspaceID, p.Repository.ID, 31); err != nil || nj.ID != j.ID {
			t.Fatalf("nonterminal for issue: %v %v", nj.ID, err)
		}

		// Phase work needs a live lease fence.
		key := domain.LeaseKey{WorkspaceID: e.own.WorkspaceID, Kind: "job", ID: j.ID.String()}
		fence := e.lease(key, 1, time.Minute)
		cur := stored
		ev, err = cur.Transition(domain.JobPlanning, e.now, "start", domain.UserID{})
		e.must(err)
		e.wantKind(e.s.UpdateJob(e.ctx, cur, stored.Version, domain.Fence{Key: key, Token: 99}, ev), domain.ErrConflict, "lease_lost")
		stale := e.lease(domain.LeaseKey{WorkspaceID: e.own.WorkspaceID, Kind: "job", ID: "other"}, 5, -time.Minute)
		e.wantKind(e.s.UpdateJob(e.ctx, cur, stored.Version, stale, ev), domain.ErrConflict, "lease_lost")
		// A live lease for an unrelated resource, or another kind, cannot fence this job.
		liveOther := e.lease(domain.LeaseKey{WorkspaceID: e.own.WorkspaceID, Kind: "job", ID: "unrelated"}, 6, time.Minute)
		e.wantKind(e.s.UpdateJob(e.ctx, cur, stored.Version, liveOther, ev), domain.ErrConflict, "lease_lost")
		wrongKind := e.lease(domain.LeaseKey{WorkspaceID: e.own.WorkspaceID, Kind: "run", ID: j.ID.String()}, 7, time.Minute)
		e.wantKind(e.s.UpdateJob(e.ctx, cur, stored.Version, wrongKind, ev), domain.ErrConflict, "lease_lost")
		foreign := fence
		foreign.Key.WorkspaceID = other
		e.wantKind(e.s.UpdateJob(e.ctx, cur, stored.Version, foreign, ev), domain.ErrConflict, "lease_lost")
		// A released lease no longer fences.
		_, err = e.pool.Exec(e.ctx, `UPDATE orch_leases SET released_at = now() WHERE workspace_id = $1 AND kind = 'job' AND id = $2`, e.own.WorkspaceID, j.ID.String())
		e.must(err)
		e.wantKind(e.s.UpdateJob(e.ctx, cur, stored.Version, fence, ev), domain.ErrConflict, "lease_lost")
		fence = e.lease(key, 2, time.Minute)
		// Failed fence leaves the job untouched.
		if g, _ := e.s.GetJob(e.ctx, e.own.WorkspaceID, j.ID); g.State != domain.JobQueued {
			t.Fatal("fenced write leaked")
		}
		// Events for another job are rejected before any write.
		alien := ev
		alien.JobID = genID[domain.JobID]()
		e.wantKind(e.s.UpdateJob(e.ctx, cur, stored.Version, fence, alien), domain.ErrInvalid, "event_mismatch")
		// The version must advance.
		noAdvance := cur
		noAdvance.Version = stored.Version
		e.wantKind(e.s.UpdateJob(e.ctx, noAdvance, stored.Version, fence, ev), domain.ErrInvalid, "version_not_advanced")
		e.must(e.s.UpdateJob(e.ctx, cur, stored.Version, fence, ev))

		// Expired lease is fenced out.
		e.lease(key, 2, -time.Second)
		bad := cur
		ev2, err := bad.Transition(domain.JobBlocked, e.now, "capacity", domain.UserID{})
		e.must(err)
		e.wantKind(e.s.UpdateJob(e.ctx, bad, cur.Version, fence, ev2), domain.ErrConflict, "lease_lost")

		// Events that skip the state machine are rejected and roll back.
		forged := cur
		forged.State = domain.JobCompleted
		forged.Version++
		forged.EventSeq++
		fev := domain.JobEvent{JobID: j.ID, Ownership: j.Ownership, Seq: forged.EventSeq, From: domain.JobPlanning, To: domain.JobCompleted, At: e.now}
		e.wantKind(e.s.UpdateJob(e.ctx, forged, cur.Version, domain.Fence{}, fev), domain.ErrFailedPrecondition, "illegal_transition")
		unlogged := cur
		unlogged.State = domain.JobRunning
		unlogged.Version++
		e.wantKind(e.s.UpdateJob(e.ctx, unlogged, cur.Version, domain.Fence{}), domain.ErrFailedPrecondition, "event_chain")

		evs, err := e.s.ListJobEvents(e.ctx, e.own.WorkspaceID, j.ID, 0)
		e.must(err)
		if len(evs) != 2 || evs[0].To != domain.JobQueued || evs[1].To != domain.JobPlanning {
			t.Fatalf("events = %+v", evs)
		}
		if after, _ := e.s.ListJobEvents(e.ctx, e.own.WorkspaceID, j.ID, 1); len(after) != 1 {
			t.Fatalf("afterSeq filter: %d", len(after))
		}

		// Cancellation intent (no state change) persists.
		cancelEv, ok := cur.RequestCancel(domain.CancellationIntent{Reason: "user", RequestedAt: e.now,
			Source: domain.SourceRef{Source: domain.SourceDiscord, Key: "c1"}})
		if !ok {
			t.Fatal("cancel not recorded")
		}
		e.must(e.s.UpdateJob(e.ctx, cur, cur.Version-1, domain.Fence{}, cancelEv))
		got, err := e.s.GetJob(e.ctx, e.own.WorkspaceID, j.ID)
		e.must(err)
		if got.Cancellation == nil || got.Cancellation.Source.Key != "c1" {
			t.Fatalf("cancellation lost: %+v", got.Cancellation)
		}

		// Terminal jobs no longer match the issue lookup.
		term, err := cur.Transition(domain.JobCancelled, e.now, "cancelled", domain.UserID{})
		e.must(err)
		e.must(e.s.UpdateJob(e.ctx, cur, cur.Version-1, domain.Fence{}, term))
		if _, err := e.s.NonterminalJobForIssue(e.ctx, e.own.WorkspaceID, p.Repository.ID, 31); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("terminal job returned: %v", err)
		}
		jobs, err := e.s.ListJobs(e.ctx, e.own.WorkspaceID, ports.JobFilter{States: []domain.JobState{domain.JobCancelled}, ProjectID: p.ID})
		e.must(err)
		if len(jobs) != 1 || jobs[0].ID != j.ID {
			t.Fatalf("list jobs = %v", jobs)
		}
	})

	t.Run("plans subtasks runs", func(t *testing.T) {
		j := e.job(p, e.request(p, "work-req", 0))
		fence := e.lease(domain.LeaseKey{WorkspaceID: e.own.WorkspaceID, Kind: "job", ID: j.ID.String()}, 3, time.Minute)

		plan := domain.Plan{JobID: j.ID, Ownership: e.own, Revision: 1, BaseSHA: "abc", PlannerAttempt: 1, CreatedAt: e.now,
			Document: domain.PlanDocument{SchemaVersion: 1, Summary: "s", Acceptance: []string{"a"},
				Subtasks: []domain.PlanTask{{ID: "one", Title: "t", OwnedPaths: []string{"a/"}}}}}
		e.must(e.s.CreatePlan(e.ctx, plan))
		e.wantKind(e.s.CreatePlan(e.ctx, plan), domain.ErrConflict, "")
		plan2 := plan
		plan2.Revision = 2
		e.must(e.s.CreatePlan(e.ctx, plan2))
		if lp, err := e.s.LatestPlan(e.ctx, e.own.WorkspaceID, j.ID); err != nil || lp.Revision != 2 {
			t.Fatalf("latest = %v %v", lp.Revision, err)
		}
		if gp, err := e.s.GetPlan(e.ctx, e.own.WorkspaceID, j.ID, 1); err != nil || gp.Document.Subtasks[0].ID != "one" {
			t.Fatalf("plan 1 = %+v %v", gp, err)
		}

		task := domain.Subtask{ID: genID[domain.SubtaskID](), Ownership: e.own, JobID: j.ID, Key: "one", PlanRevision: 1,
			Spec: plan.Document.Subtasks[0], State: domain.TaskPending, Version: 1, CreatedAt: e.now, UpdatedAt: e.now}
		e.must(e.s.CreateSubtasks(e.ctx, task))
		dup := task
		dup.ID = genID[domain.SubtaskID]()
		fresh := task
		fresh.ID, fresh.Key = genID[domain.SubtaskID](), "two"
		e.wantKind(e.s.CreateSubtasks(e.ctx, fresh, dup), domain.ErrConflict, "")
		if l, _ := e.s.ListSubtasks(e.ctx, e.own.WorkspaceID, j.ID); len(l) != 1 {
			t.Fatalf("batch not atomic: %d subtasks", len(l))
		}
		e.wantKind(e.s.UpdateSubtask(e.ctx, task, 1, domain.Fence{}), domain.ErrInvalid, "fence_required")
		run := task
		e.must(run.Transition(domain.TaskRunning, e.now, ""))
		e.must(e.s.UpdateSubtask(e.ctx, run, 1, fence))
		e.wantKind(e.s.UpdateSubtask(e.ctx, run, 1, fence), domain.ErrConflict, "version_mismatch")
		bad := run
		bad.State, bad.Version = domain.TaskIntegrated, 3
		e.wantKind(e.s.UpdateSubtask(e.ctx, bad, 2, fence), domain.ErrFailedPrecondition, "illegal_transition")

		r := domain.Run{ID: genID[domain.RunID](), Ownership: e.own, JobID: j.ID, SubtaskID: task.ID, Kind: domain.RunWorker,
			Attempt: 1, Version: 1, Requested: domain.WorkerRoute{Provider: "fake"}, Status: domain.RunStarting}
		e.must(e.s.CreateRun(e.ctx, r))
		r.Status, r.Version, r.StartedAt = domain.RunRunning, 2, e.now
		r.SandboxID = "sb"
		e.wantKind(e.s.UpdateRun(e.ctx, r, 1, domain.Fence{}), domain.ErrInvalid, "fence_required")
		e.must(e.s.UpdateRun(e.ctx, r, 1, fence))
		fin := r
		fin.Status, fin.Version, fin.FinishedAt = domain.RunSucceeded, 3, e.now
		e.must(e.s.UpdateRun(e.ctx, fin, 2, fence))
		back := fin
		back.Status, back.Version = domain.RunRunning, 4
		e.wantKind(e.s.UpdateRun(e.ctx, back, 3, fence), domain.ErrFailedPrecondition, "run_terminal")
		if got, err := e.s.GetRun(e.ctx, e.own.WorkspaceID, r.ID); err != nil || got.Status != domain.RunSucceeded || got.SandboxID != "sb" ||
			got.Requested.Provider != "fake" || !got.FinishedAt.Equal(e.now) {
			t.Fatalf("run = %+v %v", got, err)
		}
		if l, err := e.s.ListRuns(e.ctx, e.own.WorkspaceID, j.ID); err != nil || len(l) != 1 {
			t.Fatalf("runs = %v %v", l, err)
		}

		long := strings.Repeat("é", 5000)
		attrs := map[string]string{"k": long}
		for i := 0; i < 50; i++ {
			attrs[string(rune('A'+i%26))+strings.Repeat("x", i)] = "v"
		}
		mk := func(seq int64, summary string) domain.WorkerEvent {
			return domain.WorkerEvent{RunID: r.ID, Ownership: e.own, Seq: seq, Kind: "Progress", Summary: summary, Attributes: attrs, At: e.now}
		}
		hostile := mk(9, "nul\x00byte")
		hostile.Kind = strings.Repeat("K", 500)
		hostile.Attributes = map[string]string{"nul\x00key": "v\x00", "bad": "\xff\xfe"}
		for i := 0; i < 32; i++ {
			hostile.Attributes[string(rune('a'+i%26))+strings.Repeat("y", 200+i)] = strings.Repeat("z", 256)
		}
		e.must(e.s.AppendWorkerEvents(e.ctx, mk(1, long), mk(2, "two"), hostile))
		e.must(e.s.AppendWorkerEvents(e.ctx, mk(2, "replayed"), mk(3, "three")))
		evs, err := e.s.ListWorkerEvents(e.ctx, e.own.WorkspaceID, r.ID, 0, 0)
		e.must(err)
		if len(evs) != 4 || evs[1].Summary != "two" || len(evs[0].Summary) > 2048 || len(evs[0].Attributes) > 32 {
			t.Fatalf("worker events not bounded/idempotent: n=%d sum=%d attrs=%d", len(evs), len(evs[0].Summary), len(evs[0].Attributes))
		}
		if last := evs[3]; len(last.Kind) != 128 || strings.ContainsRune(last.Summary, 0) || last.Summary != "nulbyte" {
			t.Fatalf("hostile event not sanitized: %q %q", last.Kind[:5], last.Summary)
		}
		if l, _ := e.s.ListWorkerEvents(e.ctx, e.own.WorkspaceID, r.ID, 1, 1); len(l) != 1 || l[0].Seq != 2 {
			t.Fatalf("paging = %+v", l)
		}

		art := domain.Artifact{ID: genID[domain.ArtifactID](), Ownership: e.own, JobID: j.ID, RunID: r.ID,
			Kind: domain.ArtifactBranch, Ref: "munibot/job/x", Attributes: map[string]string{"a": "b"}, CreatedAt: e.now}
		e.must(e.s.CreateArtifact(e.ctx, art))
		if l, err := e.s.ListArtifacts(e.ctx, e.own.WorkspaceID, j.ID); err != nil || len(l) != 1 || l[0].Attributes["a"] != "b" || l[0].RunID != r.ID {
			t.Fatalf("artifacts = %+v %v", l, err)
		}
		if l, _ := e.s.ListArtifacts(e.ctx, other, j.ID); len(l) != 0 {
			t.Fatal("cross-workspace artifacts visible")
		}
	})

	t.Run("deliveries", func(t *testing.T) {
		j := e.job(p, e.request(p, "deliv-req", 0))
		fence := e.lease(domain.LeaseKey{WorkspaceID: e.own.WorkspaceID, Kind: "job", ID: j.ID.String()}, 9, time.Minute)
		d := domain.Delivery{ID: genID[domain.DeliveryID](), Ownership: e.own, JobID: j.ID, Effect: domain.EffectDraftPR,
			Status: domain.DeliveryPending, Version: 1, Target: "acme/widgets", CreatedAt: e.now, UpdatedAt: e.now}
		got, created, err := e.s.CreateDelivery(e.ctx, d)
		e.must(err)
		if !created || got.ID != d.ID {
			t.Fatal("expected create")
		}
		again := d
		again.ID = genID[domain.DeliveryID]()
		got, created, err = e.s.CreateDelivery(e.ctx, again)
		e.must(err)
		if created || got.ID != d.ID {
			t.Fatal("expected existing intent")
		}
		d.Status, d.Version = domain.DeliveryUncertain, 2
		e.wantKind(e.s.UpdateDelivery(e.ctx, d, 1, domain.Fence{}), domain.ErrInvalid, "fence_required")
		e.lease(domain.LeaseKey{WorkspaceID: e.own.WorkspaceID, Kind: "job", ID: j.ID.String()}, 10, time.Minute)
		e.wantKind(e.s.UpdateDelivery(e.ctx, d, 1, fence), domain.ErrConflict, "lease_lost")
		fence.Token = 10
		e.must(e.s.UpdateDelivery(e.ctx, d, 1, fence))
		d.Status, d.Version, d.URL, d.Number = domain.DeliveryConfirmed, 3, "https://example.test/pr/1", 1
		e.must(e.s.UpdateDelivery(e.ctx, d, 2, fence))
		got, err = e.s.GetDelivery(e.ctx, e.own.WorkspaceID, j.ID, domain.EffectDraftPR)
		e.must(err)
		if got.Status != domain.DeliveryConfirmed || got.Number != 1 {
			t.Fatalf("delivery = %+v", got)
		}
		if l, err := e.s.ListDeliveries(e.ctx, e.own.WorkspaceID, j.ID); err != nil || len(l) != 1 {
			t.Fatalf("deliveries = %v %v", l, err)
		}
	})

	t.Run("transaction rollback", func(t *testing.T) {
		req := e.request(p, "tx-req", 0)
		boom := errors.New("boom")
		err := e.db.WithTx(e.ctx, func(ctx context.Context) error {
			j, err := domain.NewJob(genID[domain.JobID](), req, domain.Actor{UserID: e.own.OwnerID, WorkspaceID: e.own.WorkspaceID}, p, e.now)
			if err != nil {
				return err
			}
			if err := e.s.CreateJob(ctx, j); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatal(err)
		}
		if _, err := e.s.JobByRequest(e.ctx, e.own.WorkspaceID, req.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("job survived rollback: %v", err)
		}
	})
}

// A jobless chat run is finished under its owner's conversation lease
// (orchestrator/chat); a lease for another owner or a stale token is
// refused.
func TestChatRunUpdateAcceptsConversationFence(t *testing.T) {
	e := newWorkEnv(t)
	r := domain.Run{ID: genID[domain.RunID](), Ownership: e.own, Kind: domain.RunChat, Attempt: 1, Version: 1,
		Selected: domain.WorkerRoute{Provider: "fake"}, Status: domain.RunRunning, StartedAt: e.now}
	e.must(e.s.CreateRun(e.ctx, r))
	fin := r
	fin.Status, fin.Version, fin.FinishedAt = domain.RunSucceeded, 2, e.now

	other := e.lease(domain.LeaseKey{WorkspaceID: e.own.WorkspaceID, Kind: "chat", ID: genID[domain.UserID]().String()}, 1, time.Minute)
	e.wantKind(e.s.UpdateRun(e.ctx, fin, 1, other), domain.ErrConflict, "")
	chat := e.lease(domain.LeaseKey{WorkspaceID: e.own.WorkspaceID, Kind: "chat", ID: e.own.OwnerID.String()}, 3, time.Minute)
	stale := chat
	stale.Token--
	e.wantKind(e.s.UpdateRun(e.ctx, fin, 1, stale), domain.ErrConflict, "")
	e.must(e.s.UpdateRun(e.ctx, fin, 1, chat))
	if got, err := e.s.GetRun(e.ctx, e.own.WorkspaceID, r.ID); err != nil || got.Status != domain.RunSucceeded {
		t.Fatalf("run = %+v %v", got, err)
	}

	// A job's run is not writable under a conversation lease.
	p := e.project(7)
	j := e.job(p, e.request(p, "chat-fence", 1))
	wr := domain.Run{ID: genID[domain.RunID](), Ownership: e.own, JobID: j.ID, Kind: domain.RunPlanner, Attempt: 1, Version: 1, Status: domain.RunRunning}
	e.must(e.s.CreateRun(e.ctx, wr))
	wfin := wr
	wfin.Status, wfin.Version = domain.RunFailed, 2
	e.wantKind(e.s.UpdateRun(e.ctx, wfin, 1, chat), domain.ErrConflict, "")
}
