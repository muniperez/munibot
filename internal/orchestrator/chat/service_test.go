package chat_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/chat"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/fake"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type router struct {
	target chat.Target
	err    error
}

func (r *router) ChatTarget(context.Context, domain.WorkspaceID) (chat.Target, error) {
	return r.target, r.err
}

type fixture struct {
	t        *testing.T
	ctx      context.Context
	store    *portstest.Store
	authz    *portstest.Authorizer
	notifier *portstest.Notifier
	router   *router
	svc      chat.Service
	ws       domain.WorkspaceID
	owner    domain.UserID
	ids      *portstest.IDs
}

func reply(text string) []workers.Event {
	return []workers.Event{{Kind: workers.EventAssistantMessage, Text: text}}
}

func newFixture(t *testing.T, script []workers.Event) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), ids: &portstest.IDs{}, authz: &portstest.Authorizer{}, notifier: &portstest.Notifier{}}
	clock := portstest.NewClock(t0)
	f.store = portstest.NewStore(clock)
	f.ws = ports.NewID[domain.WorkspaceID](f.ids)
	f.owner = ports.NewID[domain.UserID](f.ids)
	f.authz.Allow(f.owner, f.ws, domain.ActionChat, domain.ActionRead)
	f.useScript(script, ports.SlotLimits{Global: 1, Workspace: 1, Provider: 1, Account: 1})
	svc, err := chat.New(chat.Deps{
		Store: f.store, Queue: f.store, Authorizer: f.authz, Notifier: f.notifier,
		Router: f.router, Clock: clock, IDs: f.ids, LeaseHeartbeat: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.svc = svc
	return f
}

func (f *fixture) useScript(script []workers.Event, limits ports.SlotLimits) {
	w := fake.New(fake.Options{Script: script})
	f.router = &router{target: chat.Target{
		Worker: w, Sandboxed: true,
		Request: workers.StartRequest{
			Provider: fake.Provider, Transport: fake.Headless, WorkingDir: f.t.TempDir(),
		},
		Limits: limits,
		Route:  domain.WorkerRoute{Provider: string(fake.Provider), Transport: string(fake.Headless), AccountRef: "acct"},
	}}
}

func identity(subject string) domain.ExternalIdentity {
	return domain.ExternalIdentity{Provider: domain.ProviderDiscord, Subject: subject}
}

func (f *fixture) submission(key, text string) chat.Submission {
	id := identity("u1")
	return chat.Submission{
		WorkspaceID: f.ws, UserID: f.owner, Identity: id,
		Event: domain.SourceRef{Source: domain.SourceDiscord, Key: key},
		Route: domain.ReplyRoute{Source: domain.SourceDiscord, Destination: "dm-1", Recipient: id, Private: true},
		Text:  text,
	}
}

func (f *fixture) drain() error {
	f.t.Helper()
	for _, w := range f.store.TakeWakeups() {
		if err := f.svc.HandleWakeup(f.ctx, w); err != nil {
			return err
		}
	}
	return nil
}

func TestTurnCompletesAndRepliesOnlyToPrivateRoute(t *testing.T) {
	f := newFixture(t, reply("hello back"))
	msg, err := f.svc.Submit(f.ctx, f.submission("m1", "hello"))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Status != domain.ChatPending {
		t.Fatalf("status = %s", msg.Status)
	}
	w := f.store.Wakeups()
	if len(w) != 1 || w[0].Kind != ports.WakeChatTurn || w[0].OwnerID != f.owner {
		t.Fatalf("wakeups = %+v", w)
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	if len(f.notifier.Chats) != 1 {
		t.Fatalf("replies = %d", len(f.notifier.Chats))
	}
	r := f.notifier.Chats[0]
	if r.Route.Destination != "dm-1" || !r.Route.Private || r.Message.Content != "hello back" || r.Message.Status != domain.ChatCompleted {
		t.Fatalf("reply = %+v", r)
	}
	hist, err := f.svc.History(f.ctx, chat.HistoryQuery{WorkspaceID: f.ws, UserID: f.owner})
	if err != nil || len(hist) != 2 || hist[0].Status != domain.ChatCompleted || hist[1].Role != domain.ChatAssistant || hist[1].ReplyTo != msg.ID {
		t.Fatalf("history = %+v, %v", hist, err)
	}
	run, err := f.store.GetRun(f.ctx, f.ws, hist[1].RunID)
	if err != nil || run.Kind != domain.RunChat || run.Status != domain.RunSucceeded || !run.JobID.IsZero() {
		t.Fatalf("run = %+v, %v", run, err)
	}
}

func TestHostChatDoesNotLaunchHeadlessWorker(t *testing.T) {
	f := newFixture(t, reply("must not run"))
	f.router.target.Sandboxed = false
	f.router.target.Worker = nil // unexpected Start would panic
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hello")); err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	if len(f.notifier.Chats) != 1 || f.notifier.Chats[0].Message.Status != domain.ChatFailed {
		t.Fatalf("replies = %+v, want one failed turn", f.notifier.Chats)
	}
}

func TestReplayReturnsExistingTurnWithoutSecondRun(t *testing.T) {
	f := newFixture(t, reply("one"))
	first, err := f.svc.Submit(f.ctx, f.submission("m1", "hi"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	again, err := f.svc.Submit(f.ctx, f.submission("m1", "hi"))
	if err != nil || again.ID != first.ID || again.Status != domain.ChatCompleted {
		t.Fatalf("replay = %+v, %v", again, err)
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	if len(f.notifier.Chats) != 1 {
		t.Fatalf("replies = %d", len(f.notifier.Chats))
	}
}

func TestSubmitRejectsWithoutPrivateRouteOrAuthorization(t *testing.T) {
	f := newFixture(t, reply("x"))
	s := f.submission("m1", "hi")
	s.Route.Private = false
	if _, err := f.svc.Submit(f.ctx, s); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("shared route err = %v", err)
	}
	s = f.submission("m2", "hi")
	s.Route.Recipient = identity("someone-else")
	if _, err := f.svc.Submit(f.ctx, s); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("foreign recipient err = %v", err)
	}
	s = f.submission("m3", "hi")
	s.Route.Destination = ""
	if _, err := f.svc.Submit(f.ctx, s); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("missing destination err = %v", err)
	}
	f.authz.Revoke(f.owner, f.ws)
	if _, err := f.svc.Submit(f.ctx, f.submission("m4", "hi")); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("unauthorized err = %v", err)
	}
	if len(f.store.Wakeups()) != 0 {
		t.Fatal("rejected turns must not enqueue work")
	}
}

func TestHistoryIsScopedToCaller(t *testing.T) {
	f := newFixture(t, reply("mine"))
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "secret question")); err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	other := ports.NewID[domain.UserID](f.ids)
	f.authz.Allow(other, f.ws, domain.ActionChat)
	hist, err := f.svc.History(f.ctx, chat.HistoryQuery{WorkspaceID: f.ws, UserID: other})
	if err != nil || len(hist) != 0 {
		t.Fatalf("other member history = %+v, %v", hist, err)
	}
	stranger := ports.NewID[domain.UserID](f.ids)
	if _, err := f.svc.History(f.ctx, chat.HistoryQuery{WorkspaceID: f.ws, UserID: stranger}); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("stranger err = %v", err)
	}
	// A wake-up naming another owner cannot reach this turn.
	w := ports.Wakeup{Kind: ports.WakeChatTurn, WorkspaceID: f.ws, OwnerID: other, TargetID: ports.NewID[domain.ChatMessageID](f.ids).String()}
	if err := f.svc.HandleWakeup(f.ctx, w); err != nil {
		t.Fatalf("stale wake-up: %v", err)
	}
}

func TestProviderFailureIsVisibleAndCreatesNoJob(t *testing.T) {
	script := []workers.Event{{Kind: workers.EventSessionFinished, Result: &workers.SessionResult{
		Outcome: workers.OutcomeFailed, Error: &workers.Error{Kind: workers.ErrQuotaExhausted, Diagnostic: "token sk-secret"},
	}}}
	f := newFixture(t, script)
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "do the work and create a job")); err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	r := f.notifier.Chats[0]
	if r.Message.Status != domain.ChatFailed || strings.Contains(r.Message.Content, "sk-secret") {
		t.Fatalf("reply = %+v", r.Message)
	}
	hist, _ := f.svc.History(f.ctx, chat.HistoryQuery{WorkspaceID: f.ws, UserID: f.owner})
	if hist[0].Status != domain.ChatFailed {
		t.Fatalf("user turn status = %s", hist[0].Status)
	}
	if jobs, err := f.store.ListJobs(f.ctx, f.ws, ports.JobFilter{}); err != nil || len(jobs) != 0 {
		t.Fatalf("jobs = %v, %v", jobs, err)
	}
}

func TestPermissionRequestsAreDenied(t *testing.T) {
	script := []workers.Event{
		{Kind: workers.EventPermissionRequested, Permission: &workers.PermissionRequest{ID: "p1", Operation: "write", Required: true}},
	}
	f := newFixture(t, script)
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "edit files")); err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	if got := f.notifier.Chats[0].Message.Status; got == domain.ChatCompleted {
		t.Fatalf("a denied permission must not produce a completed reply, got %s", got)
	}
}

func TestChatPoolIsSeparateAndFullPoolKeepsTurnPending(t *testing.T) {
	f := newFixture(t, reply("ok"))
	// Work saturating its own pool does not delay chat.
	if ok, err := f.store.ReserveSlot(f.ctx, ports.SlotRequest{
		Pool: ports.PoolWork, WorkspaceID: f.ws, Provider: "fake", AccountRef: "acct", Holder: ports.NewID[domain.RunID](f.ids),
	}, ports.SlotLimits{Global: 1, Workspace: 1, Provider: 1, Account: 1}); err != nil || !ok {
		t.Fatalf("work slot = %v, %v", ok, err)
	}
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); err != nil {
		t.Fatalf("chat blocked by work pool: %v", err)
	}
	if len(f.notifier.Chats) != 1 {
		t.Fatal("expected a reply")
	}

	// A full chat pool waits instead of failing the turn.
	hold := ports.NewID[domain.RunID](f.ids)
	if ok, _ := f.store.ReserveSlot(f.ctx, ports.SlotRequest{
		Pool: ports.PoolChat, WorkspaceID: f.ws, Provider: "fake", AccountRef: "acct", Holder: hold,
	}, ports.SlotLimits{Global: 1, Workspace: 1, Provider: 1, Account: 1}); !ok {
		t.Fatal("chat slot")
	}
	msg, err := f.svc.Submit(f.ctx, f.submission("m2", "again"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("err = %v, want unavailable", err)
	}
	if err := f.store.ReleaseSlot(f.ctx, hold); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.HandleWakeup(f.ctx, ports.Wakeup{Kind: ports.WakeChatTurn, WorkspaceID: f.ws, OwnerID: f.owner, TargetID: msg.ID.String()}); err != nil {
		t.Fatal(err)
	}
	got, _ := f.store.GetChatMessage(f.ctx, f.ws, f.owner, msg.ID)
	if got.Status != domain.ChatCompleted {
		t.Fatalf("status = %s", got.Status)
	}
}

func TestDeliveryFailureRetriesWithoutRerunningWorker(t *testing.T) {
	f := newFixture(t, reply("answer"))
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	w := f.store.TakeWakeups()[0]
	f.notifier.Err = errors.New("discord down")
	if err := f.svc.HandleWakeup(f.ctx, w); err == nil {
		t.Fatal("expected delivery error")
	}
	f.notifier.Err = nil
	if err := f.svc.HandleWakeup(f.ctx, w); err != nil {
		t.Fatal(err)
	}
	hist, _ := f.svc.History(f.ctx, chat.HistoryQuery{WorkspaceID: f.ws, UserID: f.owner})
	if len(hist) != 2 || hist[0].Status != domain.ChatCompleted || len(f.notifier.Chats) != 1 {
		t.Fatalf("history = %+v, replies = %d", hist, len(f.notifier.Chats))
	}
}

func TestRevokedAuthorizationFailsTurnWithoutWorker(t *testing.T) {
	f := newFixture(t, reply("x"))
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	f.authz.Revoke(f.owner, f.ws)
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	if len(f.notifier.Chats) != 0 {
		t.Fatal("no reply expected")
	}
	hist, _ := f.store.ListChatMessages(f.ctx, f.ws, f.owner, 0, 10)
	if len(hist) != 1 || hist[0].Status != domain.ChatFailed {
		t.Fatalf("history = %+v", hist)
	}
}

func TestPromptHistoryIsBounded(t *testing.T) {
	f := newFixture(t, reply("ok"))
	var prompts []string
	f.router.target.Worker = &recorder{Worker: f.router.target.Worker, prompts: &prompts}
	for i := range 25 {
		if _, err := f.svc.Submit(f.ctx, f.submission(string(rune('a'+i)), "q"+string(rune('a'+i)))); err != nil {
			t.Fatal(err)
		}
		if err := f.drain(); err != nil {
			t.Fatal(err)
		}
	}
	last := prompts[len(prompts)-1]
	if n := strings.Count(last, "\nAssistant: "); n != domain.ChatHistoryMaxExchanges {
		t.Fatalf("exchanges = %d", n)
	}
	// Newest 20 only, chronological.
	if strings.Contains(last, "User: qa\n") || strings.Index(last, "User: qe\n") > strings.Index(last, "User: qx\n") {
		t.Fatalf("history window wrong:\n%s", last)
	}
}

type recorder struct {
	workers.Worker
	prompts *[]string
}

func (r *recorder) Start(ctx context.Context, req workers.StartRequest) (workers.Session, error) {
	*r.prompts = append(*r.prompts, req.Prompt)
	return r.Worker.Start(ctx, req)
}

type hookNotifier struct {
	portstest.Notifier
	before func()
	ids    []domain.ChatMessageID
}

func (h *hookNotifier) NotifyChat(ctx context.Context, r ports.ChatReply) error {
	h.ids = append(h.ids, r.Message.ID)
	if h.before != nil {
		h.before()
	}
	return h.Notifier.NotifyChat(ctx, r)
}

func (f *fixture) rebuild(n ports.Notifier, clock ports.Clock) {
	f.t.Helper()
	svc, err := chat.New(chat.Deps{
		Store: f.store, Queue: f.store, Authorizer: f.authz, Notifier: n,
		Router: f.router, Clock: clock, IDs: f.ids, LeaseHeartbeat: time.Hour,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.svc = svc
}

func TestLostLeaseBlocksCommitAndRetryResendsSameReplyID(t *testing.T) {
	f := newFixture(t, reply("answer"))
	clock := portstest.NewClock(t0)
	f.store = portstest.NewStore(clock)
	n := &hookNotifier{}
	f.rebuild(n, clock)
	var starts []string
	f.router.target.Worker = &recorder{Worker: f.router.target.Worker, prompts: &starts}
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	w := f.store.TakeWakeups()[0]

	// The lease expires and another holder takes the conversation while the
	// reply is being sent; the late holder must not mark it delivered.
	n.before = func() {
		clock.Advance(domain.DefaultLeaseTTL + time.Second)
		key := domain.LeaseKey{WorkspaceID: f.ws, Kind: "chat", ID: f.owner.String()}
		if _, err := f.store.AcquireLease(f.ctx, key, f.owner, "other", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.svc.HandleWakeup(f.ctx, w); err == nil {
		t.Fatal("expected lease-lost error")
	}
	msgs, _ := f.store.ListChatMessages(f.ctx, f.ws, f.owner, 0, 10)
	if msgs[0].Status != domain.ChatPending || !msgs[1].CompletedAt.IsZero() {
		t.Fatalf("late holder committed: %+v", msgs)
	}

	// Once the other holder's lease expires, a retry resends with the same message ID, no rerun.
	clock.Advance(2 * time.Hour)
	n.before = nil
	if err := f.svc.HandleWakeup(f.ctx, w); err != nil {
		t.Fatal(err)
	}
	if len(n.ids) != 2 || n.ids[0] != n.ids[1] || n.ids[0] != msgs[1].ID {
		t.Fatalf("delivery ids = %v", n.ids)
	}
	if len(starts) != 1 {
		t.Fatalf("worker started %d times", len(starts))
	}
}

func TestReplyFoundBeyondRecentWindow(t *testing.T) {
	f := newFixture(t, reply("answer"))
	var starts []string
	f.router.target.Worker = &recorder{Worker: f.router.target.Worker, prompts: &starts}
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	w := f.store.TakeWakeups()[0]
	f.notifier.Err = errors.New("down")
	if err := f.svc.HandleWakeup(f.ctx, w); err == nil {
		t.Fatal("expected delivery error")
	}
	for i := range 150 {
		if _, err := f.svc.Submit(f.ctx, f.submission("later-"+strings.Repeat("x", i+1), "queued")); err != nil {
			t.Fatal(err)
		}
	}
	f.notifier.Err = nil
	if err := f.svc.HandleWakeup(f.ctx, w); err != nil {
		t.Fatal(err)
	}
	if len(starts) != 1 || len(f.notifier.Chats) != 1 {
		t.Fatalf("starts = %d, replies = %d", len(starts), len(f.notifier.Chats))
	}
}

func TestQueuedEarlierExchangeIsInLaterPrompt(t *testing.T) {
	f := newFixture(t, reply("ok"))
	var prompts []string
	f.router.target.Worker = &recorder{Worker: f.router.target.Worker, prompts: &prompts}
	for _, k := range []string{"a", "b"} {
		if _, err := f.svc.Submit(f.ctx, f.submission(k, "question-"+k)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompts[1], "User: question-a\nAssistant: ok") {
		t.Fatalf("second prompt lacks first exchange:\n%s", prompts[1])
	}
}

func TestUncertainCleanupHoldsSlotAndRun(t *testing.T) {
	script := []workers.Event{{Kind: workers.EventSessionFinished, Result: &workers.SessionResult{
		Outcome: workers.OutcomeFailed, CleanupUncertain: true,
	}}}
	f := newFixture(t, script)
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	if f.notifier.Chats[0].Message.Status != domain.ChatFailed {
		t.Fatal("turn should be visibly failed")
	}
	ok, err := f.store.ReserveSlot(f.ctx, ports.SlotRequest{
		Pool: ports.PoolChat, WorkspaceID: f.ws, Provider: "fake", AccountRef: "acct", Holder: ports.NewID[domain.RunID](f.ids),
	}, ports.SlotLimits{Global: 1, Workspace: 1, Provider: 1, Account: 1})
	if err != nil || ok {
		t.Fatalf("slot must stay held: ok=%v err=%v", ok, err)
	}
	runs, _ := f.store.Recovery().ScanActiveRuns(f.ctx, domain.RunID{}, 10)
	if len(runs) != 1 || runs[0].Kind != domain.RunChat {
		t.Fatalf("recovery runs = %+v", runs)
	}
}

type failCreateRunStore struct {
	ports.Store
	ports.RunRepository
	ports.CapacityRepository
	err      error
	released bool
}

func (s *failCreateRunStore) Runs() ports.RunRepository          { return s }
func (s *failCreateRunStore) Capacity() ports.CapacityRepository { return s }
func (s *failCreateRunStore) ReleaseSlot(ctx context.Context, id domain.RunID) error {
	s.released = true
	return s.CapacityRepository.ReleaseSlot(ctx, id)
}
func (s *failCreateRunStore) CreateRun(context.Context, domain.Run) error {
	return s.err
}

func TestChatRunFailureRollsBackReservation(t *testing.T) {
	f := newFixture(t, reply("should not start"))
	insertErr := errors.New("run insert failed")
	store := &failCreateRunStore{Store: f.store, RunRepository: f.store.Runs(), CapacityRepository: f.store.Capacity(), err: insertErr}
	clock := portstest.NewClock(t0)
	svc, err := chat.New(chat.Deps{
		Store: store, Queue: f.store, Authorizer: f.authz, Notifier: f.notifier,
		Router: f.router, Clock: clock, IDs: f.ids, LeaseHeartbeat: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.svc = svc
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); !errors.Is(err, insertErr) {
		t.Fatalf("run creation = %v, want insert error", err)
	}
	ok, err := f.store.ReserveSlot(f.ctx, ports.SlotRequest{
		Pool: ports.PoolChat, WorkspaceID: f.ws, Provider: "fake", AccountRef: "acct", Holder: ports.NewID[domain.RunID](f.ids),
	}, f.router.target.Limits)
	if err != nil || !ok || store.released {
		t.Fatalf("reservation should roll back without cleanup: capacity=%v release=%v err=%v", ok, store.released, err)
	}
	if len(f.notifier.Chats) != 0 {
		t.Fatal("sent a reply without a recorded run")
	}
}

func TestNotifierNotFoundIsNotTreatedAsStale(t *testing.T) {
	f := newFixture(t, reply("x"))
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	f.notifier.Err = domain.Permanent(domain.KindNotFound, "gone", "channel gone", nil)
	if err := f.drain(); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want not found surfaced", err)
	}
}

func TestSecretsAreRedactedBeforePersistence(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a1", 18)
	f := newFixture(t, reply("your token is "+secret+" and password=hunter2"))
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "my key "+secret)); err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	msgs, _ := f.store.ListChatMessages(f.ctx, f.ws, f.owner, 0, 10)
	for _, m := range msgs {
		if strings.Contains(m.Content, secret) || strings.Contains(m.Content, "hunter2") {
			t.Fatalf("unredacted content: %q", m.Content)
		}
	}
}

// fakeSandbox stands in for the hosts' chat sandbox.
type fakeSandbox struct {
	worker     workers.Worker
	started    []domain.Run
	reqs       []workers.StartRequest
	released   []domain.RunID
	releaseErr error
}

func (s *fakeSandbox) StartChat(ctx context.Context, run domain.Run, req workers.StartRequest) (workers.Session, error) {
	s.started, s.reqs = append(s.started, run), append(s.reqs, req)
	return s.worker.Start(ctx, req)
}

func (s *fakeSandbox) ReleaseChat(_ context.Context, run domain.Run) error {
	s.released = append(s.released, run.ID)
	return s.releaseErr
}

// headless routes the fixture's chat to a headless provider that is not
// bound to an isolated launcher, served through a fake sandbox host.
func (f *fixture) headless(script []workers.Event, requireMediation bool) *fakeSandbox {
	f.t.Helper()
	sb := &fakeSandbox{worker: fake.New(fake.Options{Script: script})}
	f.router.target.Sandboxed = false
	f.router.target.Worker = nil // a host launch would panic
	f.router.target.Request.Policy.RequirePermissionMediation = requireMediation
	svc, err := chat.New(chat.Deps{
		Store: f.store, Queue: f.store, Authorizer: f.authz, Notifier: f.notifier,
		Router: f.router, Sandbox: sb, Clock: portstest.NewClock(t0), IDs: f.ids, LeaseHeartbeat: time.Hour,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.svc = svc
	return sb
}

func TestHeadlessChatRunsInSandboxUnderDefaultPolicy(t *testing.T) {
	f := newFixture(t, nil)
	sb := f.headless(reply("from the sandbox"), false)
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hello")); err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	if len(f.notifier.Chats) != 1 || f.notifier.Chats[0].Message.Content != "from the sandbox" {
		t.Fatalf("replies = %+v", f.notifier.Chats)
	}
	if len(sb.started) != 1 || len(sb.released) != 1 || sb.released[0] != sb.started[0].ID {
		t.Fatalf("started %d, released %v", len(sb.started), sb.released)
	}
	run := sb.started[0]
	if run.Kind != domain.RunChat || !run.JobID.IsZero() || run.Selected != f.router.target.Route {
		t.Fatalf("sandboxed run = %+v", run)
	}
	if sb.reqs[0].Policy.RequirePermissionMediation || sb.reqs[0].Policy.Role != workers.RoleManager {
		t.Fatalf("sandboxed request policy = %+v", sb.reqs[0].Policy)
	}
	stored, err := f.store.GetRun(f.ctx, f.ws, run.ID)
	if err != nil || stored.Status != domain.RunSucceeded {
		t.Fatalf("run = %+v, %v", stored, err)
	}
	ok, err := f.store.ReserveSlot(f.ctx, ports.SlotRequest{
		Pool: ports.PoolChat, WorkspaceID: f.ws, Provider: "fake", AccountRef: "acct", Holder: ports.NewID[domain.RunID](f.ids),
	}, ports.SlotLimits{Global: 1, Workspace: 1, Provider: 1, Account: 1})
	if err != nil || !ok {
		t.Fatalf("chat slot not released: ok=%v err=%v", ok, err)
	}
}

func TestHeadlessChatRejectedWhenMediationRequired(t *testing.T) {
	f := newFixture(t, nil)
	sb := f.headless(reply("must not run"), true)
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hello")); err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	if len(f.notifier.Chats) != 1 || f.notifier.Chats[0].Message.Status != domain.ChatFailed {
		t.Fatalf("replies = %+v, want one failed turn", f.notifier.Chats)
	}
	if len(sb.started) != 0 {
		t.Fatal("required mediation must not launch a headless sandbox")
	}
}

func TestUnconfirmedChatSandboxReleaseHoldsRun(t *testing.T) {
	f := newFixture(t, nil)
	sb := f.headless(reply("answered"), false)
	sb.releaseErr = errors.New("docker unavailable")
	if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hello")); err != nil {
		t.Fatal(err)
	}
	if err := f.drain(); err != nil {
		t.Fatal(err)
	}
	if f.notifier.Chats[0].Message.Status != domain.ChatFailed {
		t.Fatal("turn with unconfirmed cleanup should fail visibly")
	}
	runs, _ := f.store.Recovery().ScanActiveRuns(f.ctx, domain.RunID{}, 10)
	if len(runs) != 1 || runs[0].ID != sb.started[0].ID {
		t.Fatalf("run must stay open for recovery: %+v", runs)
	}
}

func TestConfirmedChatSandboxReleaseSettlesCleanupUncertainty(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome workers.Outcome
		run     domain.RunStatus
		chat    domain.ChatStatus
	}{
		{"success", workers.OutcomeSuccess, domain.RunSucceeded, domain.ChatCompleted},
		{"worker failure kept", workers.OutcomeFailed, domain.RunFailed, domain.ChatFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			sb := f.headless([]workers.Event{
				{Kind: workers.EventAssistantMessage, Text: "answer"},
				{Kind: workers.EventSessionFinished, Result: &workers.SessionResult{Outcome: tc.outcome, CleanupUncertain: true}},
			}, false)
			if _, err := f.svc.Submit(f.ctx, f.submission("m1", "hello")); err != nil {
				t.Fatal(err)
			}
			if err := f.drain(); err != nil {
				t.Fatal(err)
			}
			if got := f.notifier.Chats[0].Message.Status; got != tc.chat {
				t.Fatalf("chat status = %v, want %v", got, tc.chat)
			}
			run, err := f.store.GetRun(f.ctx, f.ws, sb.started[0].ID)
			if err != nil || run.Status != tc.run {
				t.Fatalf("run = %+v, %v", run, err)
			}
			ok, err := f.store.ReserveSlot(f.ctx, ports.SlotRequest{
				Pool: ports.PoolChat, WorkspaceID: f.ws, Provider: "fake", AccountRef: "acct", Holder: ports.NewID[domain.RunID](f.ids),
			}, ports.SlotLimits{Global: 1, Workspace: 1, Provider: 1, Account: 1})
			if err != nil || !ok {
				t.Fatalf("chat slot held after confirmed release: ok=%v err=%v", ok, err)
			}
		})
	}
}
