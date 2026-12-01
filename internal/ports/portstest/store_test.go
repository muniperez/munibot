package portstest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type fixture struct {
	ctx   context.Context
	clock *portstest.Clock
	ids   *portstest.IDs
	store *portstest.Store
	ws    domain.WorkspaceID
	owner domain.UserID
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{ctx: context.Background(), clock: portstest.NewClock(t0), ids: &portstest.IDs{}}
	f.store = portstest.NewStore(f.clock)
	f.ws = ports.NewID[domain.WorkspaceID](f.ids)
	f.owner = ports.NewID[domain.UserID](f.ids)
	must(t, f.store.CreateUser(f.ctx, domain.User{ID: f.owner, CreatedAt: t0}))
	must(t, f.store.CreateWorkspace(f.ctx, domain.Workspace{ID: f.ws, Name: "w", CreatedByUserID: f.owner}))
	must(t, f.store.PutMembership(f.ctx, domain.Membership{WorkspaceID: f.ws, UserID: f.owner, Role: domain.RoleOwner}))
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) request(key string) domain.Request {
	return domain.Request{
		ID:        ports.NewID[domain.RequestID](f.ids),
		Ownership: domain.Ownership{WorkspaceID: f.ws, OwnerID: f.owner},
		ProjectID: ports.NewID[domain.ProjectID](f.ids),
		Source:    domain.SourceRef{Source: domain.SourceGitHub, Key: key},
		Issue:     &domain.IssueRef{RepositoryID: 10, Number: 4},
	}
}

// admit commits a request, its job, and a wake-up in one transaction.
func (f *fixture) admit(t *testing.T, key string, fail error) (domain.Job, error) {
	t.Helper()
	var job domain.Job
	err := f.store.InTx(f.ctx, func(ctx context.Context) error {
		req, created, err := f.store.CreateRequest(ctx, f.request(key))
		if err != nil {
			return err
		}
		if !created {
			job, err = f.store.JobByRequest(ctx, f.ws, req.ID)
			return err
		}
		project := domain.Project{
			ID: req.ProjectID, Ownership: req.Ownership, Repository: domain.Repository{ID: 10, Owner: "o", Name: "r"},
			BaseRef: "main", Policy: domain.PolicySnapshot{Approval: domain.PolicyNone},
		}
		job, err = domain.NewJob(ports.NewID[domain.JobID](f.ids), req,
			domain.Actor{UserID: f.owner, WorkspaceID: f.ws}, project, t0)
		if err != nil {
			return err
		}
		ev, err := job.Transition(domain.JobQueued, t0, "admitted", f.owner)
		if err != nil {
			return err
		}
		if err := f.store.CreateJob(ctx, job, ev); err != nil {
			return err
		}
		if err := f.store.Enqueue(ctx, ports.Wakeup{Kind: ports.WakeJobAdvance, WorkspaceID: f.ws, TargetID: job.ID.String()}); err != nil {
			return err
		}
		return fail
	})
	return job, err
}

func TestTxRollbackIncludesQueue(t *testing.T) {
	f := newFixture(t)
	boom := errors.New("boom")
	if _, err := f.admit(t, "k1", boom); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if _, err := f.store.RequestBySource(f.ctx, f.ws, domain.SourceGitHub, "k1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("request survived rollback: %v", err)
	}
	if n := len(f.store.Wakeups()); n != 0 {
		t.Fatalf("wake-ups survived rollback: %d", n)
	}
	job, err := f.admit(t, "k1", nil)
	must(t, err)
	if n := len(f.store.Wakeups()); n != 1 {
		t.Fatalf("wake-ups = %d, want 1", n)
	}
	// Replay returns the same job and enqueues nothing new.
	again, err := f.admit(t, "k1", nil)
	must(t, err)
	if again.ID != job.ID || len(f.store.Wakeups()) != 1 {
		t.Fatalf("replay created duplicate work")
	}
}

func TestWorkspaceScopingAndCAS(t *testing.T) {
	f := newFixture(t)
	job, err := f.admit(t, "k1", nil)
	must(t, err)
	other := ports.NewID[domain.WorkspaceID](f.ids)
	if _, err := f.store.GetJob(f.ctx, other, job.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-workspace read = %v", err)
	}
	if _, err := f.store.ListJobEvents(f.ctx, other, job.ID, 0); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-workspace events = %v", err)
	}

	stored, err := f.store.GetJob(f.ctx, f.ws, job.ID)
	must(t, err)
	expected := stored.Version
	a, b := stored, stored
	evA, err := a.Transition(domain.JobPlanning, t0, "", domain.UserID{})
	must(t, err)
	must(t, f.store.UpdateJob(f.ctx, a, expected, domain.Fence{}, evA))
	evB, err := b.Transition(domain.JobCancelled, t0, "", domain.UserID{})
	must(t, err)
	if err := f.store.UpdateJob(f.ctx, b, expected, domain.Fence{}, evB); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("stale update = %v, want ErrConflict", err)
	}
	events, err := f.store.ListJobEvents(f.ctx, f.ws, job.ID, 0)
	must(t, err)
	if len(events) != 2 || events[1].To != domain.JobPlanning {
		t.Fatalf("events = %+v", events)
	}
	if got, err := f.store.NonterminalJobForIssue(f.ctx, f.ws, 10, 4); err != nil || got.ID != job.ID {
		t.Fatalf("NonterminalJobForIssue = %v, %v", got.ID, err)
	}
}

func TestLastOwnerProtected(t *testing.T) {
	f := newFixture(t)
	err := f.store.PutMembership(f.ctx, domain.Membership{WorkspaceID: f.ws, UserID: f.owner, Role: domain.RoleViewer})
	if domain.CodeOf(err) != "last_owner" {
		t.Fatalf("demoting last owner = %v", err)
	}
	m, err := f.store.GetMembership(f.ctx, f.ws, f.owner)
	must(t, err)
	if m.Role != domain.RoleOwner {
		t.Fatalf("membership changed despite rejection: %+v", m)
	}
}

func TestPrincipalUniqueAndResolver(t *testing.T) {
	f := newFixture(t)
	p := domain.Principal{ID: ports.NewID[domain.PrincipalID](f.ids), UserID: f.owner, Provider: domain.ProviderTailscale, ExternalSubject: "u123"}
	must(t, f.store.CreatePrincipal(f.ctx, p))
	dup := p
	dup.ID = ports.NewID[domain.PrincipalID](f.ids)
	if err := f.store.CreatePrincipal(f.ctx, dup); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate subject = %v", err)
	}
	r := &portstest.PrincipalResolver{Store: f.store}
	got, err := r.ResolvePrincipal(f.ctx, domain.ExternalIdentity{Provider: domain.ProviderTailscale, Subject: "u123", LoginName: "anything"})
	if err != nil || got.User.ID != f.owner {
		t.Fatalf("resolve = %+v, %v", got, err)
	}
	if _, err := r.ResolvePrincipal(f.ctx, domain.ExternalIdentity{Provider: domain.ProviderDiscord, Subject: "u123"}); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("unknown provider subject = %v", err)
	}
}

func TestLeaseFencing(t *testing.T) {
	f := newFixture(t)
	key := domain.LeaseKey{WorkspaceID: f.ws, Kind: "job", ID: "j1"}
	l1, err := f.store.AcquireLease(f.ctx, key, f.owner, "a", time.Minute)
	must(t, err)
	if _, err := f.store.AcquireLease(f.ctx, key, f.owner, "b", time.Minute); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("held lease acquired: %v", err)
	}
	f.clock.Advance(time.Minute)
	l2, err := f.store.AcquireLease(f.ctx, key, f.owner, "b", time.Minute)
	must(t, err)
	if l2.Token <= l1.Token {
		t.Fatal("fencing token must increase")
	}
	if _, err := f.store.RenewLease(f.ctx, key, l1.Token, time.Minute); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("stale holder renewed: %v", err)
	}
}

func TestChatIsolationAndIdempotency(t *testing.T) {
	f := newFixture(t)
	other := ports.NewID[domain.UserID](f.ids)
	msg := domain.ChatMessage{
		ID: ports.NewID[domain.ChatMessageID](f.ids), Ownership: domain.Ownership{WorkspaceID: f.ws, OwnerID: f.owner},
		Role: domain.ChatUser, Status: domain.ChatPending, Source: domain.SourceRef{Source: domain.SourceDiscord, Key: "m1"},
	}
	if _, _, err := f.store.AppendChatMessage(f.ctx, msg); !errors.Is(err, domain.ErrInvalid) && !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("user turn without a private route = %v", err)
	}
	msg.Route = domain.ReplyRoute{
		Source: domain.SourceDiscord, Destination: "dm1", Private: true,
		Recipient: domain.ExternalIdentity{Provider: domain.ProviderDiscord, Subject: "u1"},
	}
	first, created, err := f.store.AppendChatMessage(f.ctx, msg)
	must(t, err)
	replay := msg
	replay.ID = ports.NewID[domain.ChatMessageID](f.ids)
	again, created2, err := f.store.AppendChatMessage(f.ctx, replay)
	must(t, err)
	if !created || created2 || again.ID != first.ID {
		t.Fatal("replayed source key must return the original turn")
	}
	if _, err := f.store.GetChatMessage(f.ctx, f.ws, other, first.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("another member read the transcript: %v", err)
	}
	if got, _ := f.store.ListChatMessages(f.ctx, f.ws, other, 0, 10); len(got) != 0 {
		t.Fatal("another member listed the transcript")
	}
}

func TestReserveSlotCaps(t *testing.T) {
	f := newFixture(t)
	limits := ports.SlotLimits{Global: 4, Workspace: 2, Provider: 4, Account: 2}
	reserve := func() bool {
		ok, err := f.store.ReserveSlot(f.ctx, ports.SlotRequest{
			Pool: ports.PoolWork, WorkspaceID: f.ws, Provider: "p", AccountRef: "a",
			Holder: ports.NewID[domain.RunID](f.ids),
		}, limits)
		must(t, err)
		return ok
	}
	if !reserve() || !reserve() || reserve() {
		t.Fatal("workspace cap of 2 not enforced")
	}
	chat, err := f.store.ReserveSlot(f.ctx, ports.SlotRequest{
		Pool: ports.PoolChat, WorkspaceID: f.ws, Provider: "p", AccountRef: "a", Holder: ports.NewID[domain.RunID](f.ids),
	}, ports.SlotLimits{Global: 1, Workspace: 1, Provider: 1, Account: 1})
	must(t, err)
	if !chat {
		t.Fatal("chat pool must not be consumed by work")
	}
}

func TestFencedWritesRejectStaleHolders(t *testing.T) {
	f := newFixture(t)
	key := domain.LeaseKey{WorkspaceID: f.ws, Kind: "run", ID: "r1"}
	run := domain.Run{
		ID: ports.NewID[domain.RunID](f.ids), Ownership: domain.Ownership{WorkspaceID: f.ws, OwnerID: f.owner},
		Kind: domain.RunChat, Status: domain.RunStarting, Version: 1,
	}
	must(t, f.store.CreateRun(f.ctx, run))
	l1, err := f.store.AcquireLease(f.ctx, key, f.owner, "a", time.Minute)
	must(t, err)
	if l1.OwnerID != f.owner || l1.Holder != "a" {
		t.Fatalf("lease = %+v", l1)
	}
	next := run
	next.Status, next.Version = domain.RunRunning, 2
	if err := f.store.UpdateRun(f.ctx, next, 1, domain.Fence{}); domain.CodeOf(err) != "fence_required" {
		t.Fatalf("unfenced run update = %v", err)
	}
	must(t, f.store.UpdateRun(f.ctx, next, 1, l1.Fence()))
	f.clock.Advance(time.Minute)
	expired := next
	expired.Version = 3
	if err := f.store.UpdateRun(f.ctx, expired, 2, l1.Fence()); domain.CodeOf(err) != "lease_lost" {
		t.Fatalf("expired holder wrote: %v", err)
	}
	l2, err := f.store.AcquireLease(f.ctx, key, f.owner, "b", time.Minute)
	must(t, err)
	if err := f.store.UpdateRun(f.ctx, expired, 2, l1.Fence()); domain.CodeOf(err) != "lease_lost" {
		t.Fatalf("superseded holder wrote: %v", err)
	}
	must(t, f.store.UpdateRun(f.ctx, expired, 2, l2.Fence()))

	runs, err := f.store.Recovery().ScanActiveRuns(f.ctx, domain.RunID{}, 10)
	must(t, err)
	if len(runs) != 1 || runs[0].ID != run.ID {
		t.Fatalf("recovery scan = %+v", runs)
	}
}

func TestReceiptsCommitWithTx(t *testing.T) {
	f := newFixture(t)
	src := domain.SourceRef{Source: domain.SourceGitHub, Key: "delivery-1"}
	rec := domain.Receipt{
		ID: ports.NewID[domain.ReceiptID](f.ids), WorkspaceID: f.ws, Source: src,
		Action: "github.unlabel", Outcome: domain.ReceiptDenied, Code: "not_a_member", CreatedAt: t0,
	}
	boom := errors.New("boom")
	err := f.store.InTx(f.ctx, func(ctx context.Context) error {
		if _, _, err := f.store.RecordReceipt(ctx, rec); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if _, err := f.store.ReceiptBySource(f.ctx, f.ws, src.Source, src.Key); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("receipt survived rollback: %v", err)
	}
	_, created, err := f.store.RecordReceipt(f.ctx, rec)
	if err != nil || !created {
		t.Fatalf("record = %v, %v", created, err)
	}
	replay := rec
	replay.ID, replay.Outcome = ports.NewID[domain.ReceiptID](f.ids), domain.ReceiptApplied
	got, created, err := f.store.RecordReceipt(f.ctx, replay)
	if err != nil || created || got.ID != rec.ID || got.Outcome != domain.ReceiptDenied {
		t.Fatalf("replay = %+v, %v, %v", got, created, err)
	}
	other := ports.NewID[domain.WorkspaceID](f.ids)
	if _, err := f.store.ReceiptBySource(f.ctx, other, src.Source, src.Key); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-workspace receipt = %v", err)
	}
}

func TestOneTimeCodes(t *testing.T) {
	f := newFixture(t)
	code := domain.OneTimeCode{
		ID: ports.NewID[domain.OneTimeCodeID](f.ids), Purpose: domain.CodeDiscordLink, Hash: domain.HashCode("s3cret"),
		WorkspaceID: f.ws, OwnerID: f.owner, CreatedAt: t0, ExpiresAt: t0.Add(10 * time.Minute),
	}
	noOwner := code
	noOwner.OwnerID = domain.UserID{}
	if err := f.store.CreateCode(f.ctx, noOwner); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("link code without owner = %v", err)
	}
	must(t, f.store.CreateCode(f.ctx, code))
	if _, err := f.store.ConsumeCode(f.ctx, domain.CodeOwnerEnrollment, code.Hash); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("wrong purpose consumed: %v", err)
	}
	boom := errors.New("boom")
	err := f.store.InTx(f.ctx, func(ctx context.Context) error {
		if _, err := f.store.ConsumeCode(ctx, code.Purpose, code.Hash); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	got, err := f.store.ConsumeCode(f.ctx, code.Purpose, domain.HashCode("s3cret"))
	if err != nil || got.OwnerID != f.owner || got.ConsumedAt.IsZero() {
		t.Fatalf("consume after rollback = %+v, %v", got, err)
	}
	if _, err := f.store.ConsumeCode(f.ctx, code.Purpose, code.Hash); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("code reused: %v", err)
	}

	late := code
	late.ID, late.Hash = ports.NewID[domain.OneTimeCodeID](f.ids), domain.HashCode("late")
	must(t, f.store.CreateCode(f.ctx, late))
	f.clock.Advance(10 * time.Minute)
	if _, err := f.store.ConsumeCode(f.ctx, late.Purpose, late.Hash); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expired code consumed: %v", err)
	}
}

func TestStoreDoesNotAlias(t *testing.T) {
	f := newFixture(t)
	job, err := f.admit(t, "k1", nil)
	must(t, err)
	plan := domain.Plan{
		JobID: job.ID, Ownership: job.Ownership, Revision: 1,
		Document: domain.PlanDocument{
			Acceptance: []string{"a"},
			Subtasks:   []domain.PlanTask{{ID: "t1", OwnedPaths: []string{"x/"}}},
		},
	}
	must(t, f.store.CreatePlan(f.ctx, plan))
	plan.Document.Acceptance[0] = "mutated"
	plan.Document.Subtasks[0].OwnedPaths[0] = "mutated"
	got, err := f.store.GetPlan(f.ctx, f.ws, job.ID, 1)
	must(t, err)
	got.Document.Subtasks[0].ID = "mutated"
	again, err := f.store.GetPlan(f.ctx, f.ws, job.ID, 1)
	must(t, err)
	if again.Document.Acceptance[0] != "a" || again.Document.Subtasks[0].OwnedPaths[0] != "x/" || again.Document.Subtasks[0].ID != "t1" {
		t.Fatalf("stored plan aliased caller memory: %+v", again.Document)
	}
}

func TestChatWakeupRequiresOwner(t *testing.T) {
	f := newFixture(t)
	w := ports.Wakeup{Kind: ports.WakeChatTurn, WorkspaceID: f.ws, TargetID: "m1"}
	if err := f.store.Enqueue(f.ctx, w); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("chat wake-up without owner = %v", err)
	}
	w.OwnerID = f.owner
	must(t, f.store.Enqueue(f.ctx, w))
}

func TestGitHubFakeScopedByRepository(t *testing.T) {
	ctx := context.Background()
	g := &portstest.GitHub{}
	a := domain.Repository{ID: 1, Owner: "o", Name: "a"}
	b := domain.Repository{ID: 2, Owner: "o", Name: "b"}
	for _, r := range []domain.Repository{a, b} {
		_, err := g.CreateDraftPullRequest(ctx, ports.DraftPRRequest{Repository: r, Head: "h", Base: "main", Body: "<!-- m -->"})
		must(t, err)
	}
	prs, err := g.FindPullRequests(ctx, a, "h", "main", "<!-- m -->")
	must(t, err)
	if len(prs) != 1 || prs[0].Number != 1 || len(g.PullRequests(b.ID)) != 1 {
		t.Fatalf("PRs leaked across repositories: %+v", prs)
	}
	c, err := g.CreateIssueComment(ctx, a, 4, "<!-- m -->")
	must(t, err)
	if got, _ := g.FindIssueComments(ctx, b, 4, "<!-- m -->"); len(got) != 0 {
		t.Fatalf("comment leaked across repositories: %+v", got)
	}
	if err := g.UpdateIssueComment(ctx, b, c.ID, "x"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-repository comment update = %v", err)
	}
}
