package discord

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

type fakeConn struct {
	mu        sync.Mutex
	channels  map[string]ChannelInfo
	dmErr     error
	responses []string
	deferred  int
	deferErr  error
}

func (f *fakeConn) Open(context.Context, Handlers) error { return nil }
func (f *fakeConn) Close() error                         { return nil }
func (f *fakeConn) BotUserID() string                    { return "bot1" }
func (f *fakeConn) RegisterCommands(context.Context) error {
	return nil
}
func (f *fakeConn) Channel(_ context.Context, id string) (ChannelInfo, error) {
	if c, ok := f.channels[id]; ok {
		return c, nil
	}
	return ChannelInfo{}, errors.New("unknown channel")
}
func (f *fakeConn) OpenDM(_ context.Context, u string) (string, error) {
	return "dm-" + u, f.dmErr
}
func (f *fakeConn) Defer(context.Context, Interaction) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deferred++
	return f.deferErr
}
func (f *fakeConn) Respond(_ context.Context, _ Interaction, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses = append(f.responses, text)
	return nil
}

type fakeThreads map[string]domain.JobID

func (f fakeThreads) JobForThread(_ context.Context, id string) (domain.JobID, bool, error) {
	j, ok := f[id]
	return j, ok, nil
}

type fakeLinks struct {
	id   domain.ExternalIdentity
	code string
}

func (f *fakeLinks) RedeemLinkCode(_ context.Context, id domain.ExternalIdentity, code string) error {
	f.id, f.code = id, code
	return nil
}

func newTest(t *testing.T) (*Inbound, *portstest.ControlPlane, *fakeConn, *fakeLinks) {
	t.Helper()
	conn := &fakeConn{channels: map[string]ChannelInfo{
		"thr":   {ID: "thr", ParentID: "chan", IsThread: true},
		"free":  {ID: "free", ParentID: "chan", IsThread: true},
		"other": {ID: "other"},
		"othrt": {ID: "othrt", ParentID: "other", IsThread: true},
	}}
	cp := &portstest.ControlPlane{}
	links := &fakeLinks{}
	in, err := NewInbound(InboundConfig{
		Conn: conn, ControlPlane: cp, AllowedChannelIDs: []string{"chan"}, Links: links,
		Threads: fakeThreads{"thr": domain.IDFromUUID[domain.JobID](uuid.MustParse("11111111-1111-1111-1111-111111111111"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	return in, cp, conn, links
}

func msg(id, channel, text string) Message {
	return Message{ID: id, GuildID: "g1", ChannelID: channel, AuthorID: "u1", AuthorName: "alice", Regular: true, Content: text}
}

func TestMessageBecomesChatTurnWithPrivateRoute(t *testing.T) {
	in, cp, _, _ := newTest(t)
	cp.ChatFunc = func(ports.ChatInput) (domain.ChatMessage, error) { return domain.ChatMessage{}, nil }
	in.HandleMessage(context.Background(), msg("m1", "thr", "hello"))
	if len(cp.Calls) != 1 {
		t.Fatalf("calls = %d", len(cp.Calls))
	}
	got := cp.Calls[0].(ports.ChatInput)
	if got.Identity.Provider != domain.ProviderDiscord || got.Identity.Subject != "u1" {
		t.Errorf("identity = %+v", got.Identity)
	}
	if got.Binding.Key != "g1/chan" || got.Event.EventID != "m1" || got.Event.Source != domain.SourceDiscord {
		t.Errorf("binding/event = %+v %+v", got.Binding, got.Event)
	}
	if !got.Route.Private || got.Route.Destination != "dm-u1" || got.Route.Recipient.Subject != "u1" {
		t.Errorf("route = %+v", got.Route)
	}
	if got.JobID.IsZero() {
		t.Error("thread message should carry its bound job")
	}
}

func TestMessageIgnored(t *testing.T) {
	in, cp, conn, _ := newTest(t)
	bot := msg("a", "chan", "x")
	bot.AuthorIsBot = true
	hook := msg("b", "chan", "x")
	hook.FromWebhook = true
	self := msg("c", "chan", "x")
	self.AuthorID = "bot1"
	system := msg("d", "chan", "x")
	system.Regular = false
	dm := msg("e", "chan", "x")
	dm.GuildID = ""
	for _, m := range []Message{bot, hook, self, system, dm,
		msg("f", "other", "x"), msg("k", "free", "x"), msg("g", "othrt", "x"), msg("h", "unknown", "x"), msg("i", "chan", "  ")} {
		in.HandleMessage(context.Background(), m)
	}
	conn.dmErr = errors.New("dm closed")
	in.HandleMessage(context.Background(), msg("j", "chan", "x"))
	if len(cp.Calls) != 0 {
		t.Fatalf("control plane called: %v", cp.Calls)
	}
}

func TestMessageDeduplicated(t *testing.T) {
	in, cp, _, _ := newTest(t)
	cp.ChatFunc = func(ports.ChatInput) (domain.ChatMessage, error) { return domain.ChatMessage{}, nil }
	in.HandleMessage(context.Background(), msg("m1", "chan", "hi"))
	in.HandleMessage(context.Background(), msg("m1", "chan", "hi"))
	if len(cp.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(cp.Calls))
	}
}

func cmd(id, name string, opts map[string]string) Interaction {
	return Interaction{ID: id, GuildID: "g1", ChannelID: "chan", UserID: "u1", UserName: "alice", Command: name, Options: opts}
}

func TestWorkCommand(t *testing.T) {
	in, cp, conn, _ := newTest(t)
	jobID := domain.IDFromUUID[domain.JobID](uuid.New())
	cp.SubmitFunc = func(ports.SubmitWorkInput) (ports.SubmitWorkResult, error) {
		return ports.SubmitWorkResult{JobID: jobID, Created: true}, nil
	}
	proj := uuid.NewString()
	in.HandleInteraction(context.Background(), cmd("i1", "work", map[string]string{
		"request": "fix it", "project": proj, "issue": "https://github.com/o/r/issues/12",
	}))
	got := cp.Calls[0].(ports.SubmitWorkInput)
	if got.Text != "fix it" || got.ProjectID.String() != proj || got.Issue == nil || got.Issue.Number != 12 {
		t.Errorf("input = %+v", got)
	}
	if got.Event.Key != "guild/g1/channel/chan/interaction/i1" {
		t.Errorf("event key = %q", got.Event.Key)
	}
	if len(conn.responses) != 1 {
		t.Fatalf("responses = %v", conn.responses)
	}

	in.HandleInteraction(context.Background(), cmd("i2", "work", map[string]string{"request": "x", "issue": "https://evil.example/o/r/issues/1"}))
	if len(cp.Calls) != 1 || conn.responses[1] != "Invalid request." {
		t.Errorf("bad issue url: calls=%d responses=%v", len(cp.Calls), conn.responses)
	}
}

func TestGateCommands(t *testing.T) {
	in, cp, _, _ := newTest(t)
	cp.DecideFunc = func(ports.GateDecisionInput) (ports.JobStatus, error) { return ports.JobStatus{}, nil }
	job := uuid.NewString()
	in.HandleInteraction(context.Background(), cmd("i1", "approve", map[string]string{"job": job, "token": "tok", "kind": "publish"}))
	in.HandleInteraction(context.Background(), cmd("i2", "reject", map[string]string{"job": job, "token": "tok", "feedback": "no"}))
	in.HandleInteraction(context.Background(), cmd("i3", "approve", map[string]string{"job": job}))
	if len(cp.Calls) != 2 {
		t.Fatalf("calls = %d", len(cp.Calls))
	}
	a, r := cp.Calls[0].(ports.GateDecisionInput), cp.Calls[1].(ports.GateDecisionInput)
	if a.Decision != domain.GateApprove || a.Kind != domain.GatePublish || a.Token != "tok" || a.JobID.String() != job {
		t.Errorf("approve = %+v", a)
	}
	if r.Decision != domain.GateReject || r.Kind != domain.GatePlan || r.Feedback != "no" {
		t.Errorf("reject = %+v", r)
	}
}

func TestStatusAndCancelUseThreadBinding(t *testing.T) {
	in, cp, conn, _ := newTest(t)
	cp.JobStatusFunc = func(ports.Inbound, domain.JobID) (ports.JobStatus, error) { return ports.JobStatus{}, nil }
	cp.CancelFunc = func(ports.JobActionInput) (ports.JobStatus, error) { return ports.JobStatus{}, nil }
	st := cmd("i1", "status", nil)
	st.ChannelID = "thr"
	in.HandleInteraction(context.Background(), st)
	ca := cmd("i2", "cancel", map[string]string{"reason": "stop"})
	ca.ChannelID = "thr"
	in.HandleInteraction(context.Background(), ca)
	in.HandleInteraction(context.Background(), cmd("i3", "status", nil)) // not in a thread, no job
	if len(cp.Calls) != 2 {
		t.Fatalf("calls = %d", len(cp.Calls))
	}
	if c := cp.Calls[1].(ports.JobActionInput); c.Reason != "stop" || c.JobID.IsZero() {
		t.Errorf("cancel = %+v", c)
	}
	if conn.responses[2] != msgNoJob {
		t.Errorf("response = %q", conn.responses[2])
	}
}

func TestUnmappedUserDeniedWithoutData(t *testing.T) {
	in, cp, conn, _ := newTest(t)
	cp.JobStatusFunc = func(ports.Inbound, domain.JobID) (ports.JobStatus, error) {
		return ports.JobStatus{}, domain.Permanent(domain.KindUnauthenticated, "no_principal", "secret detail", nil)
	}
	in.HandleInteraction(context.Background(), cmd("i1", "status", map[string]string{"job": uuid.NewString()}))
	if got := conn.responses[0]; got != "Not authorized, or not found." {
		t.Errorf("response = %q", got)
	}
}

func TestCommandOutsideConfiguredChannelRefused(t *testing.T) {
	in, cp, conn, _ := newTest(t)
	i := cmd("i1", "work", map[string]string{"request": "x"})
	i.ChannelID = "other"
	in.HandleInteraction(context.Background(), i)
	if len(cp.Calls) != 0 || conn.responses[0] != msgDenied {
		t.Errorf("calls=%d responses=%v", len(cp.Calls), conn.responses)
	}
}

func TestLinkCommandPassesStableID(t *testing.T) {
	in, cp, _, links := newTest(t)
	in.HandleInteraction(context.Background(), cmd("i1", "link", map[string]string{"code": "ABC-123"}))
	if links.id.Subject != "u1" || links.id.Provider != domain.ProviderDiscord || links.code != "ABC-123" {
		t.Errorf("link = %+v %q", links.id, links.code)
	}
	if len(cp.Calls) != 0 {
		t.Error("link must not touch the control plane")
	}
}

func TestInteractionReplayIgnoredButTransientRetried(t *testing.T) {
	in, cp, conn, _ := newTest(t)
	in.HandleInteraction(context.Background(), cmd("i1", "work", map[string]string{"request": "x"})) // unavailable: transient
	in.HandleInteraction(context.Background(), cmd("i1", "work", map[string]string{"request": "x"}))
	if len(cp.Calls) != 2 {
		t.Fatalf("transient failure should allow retry, calls = %d", len(cp.Calls))
	}
	cp.SubmitFunc = func(ports.SubmitWorkInput) (ports.SubmitWorkResult, error) { return ports.SubmitWorkResult{}, nil }
	in.HandleInteraction(context.Background(), cmd("i2", "work", map[string]string{"request": "x"}))
	in.HandleInteraction(context.Background(), cmd("i2", "work", map[string]string{"request": "x"}))
	if len(cp.Calls) != 3 || len(conn.responses) != 3 {
		t.Errorf("calls=%d responses=%d", len(cp.Calls), len(conn.responses))
	}
}

func TestUnboundThreadRefused(t *testing.T) {
	in, cp, conn, _ := newTest(t)
	i := cmd("i1", "status", map[string]string{"job": uuid.NewString()})
	i.ChannelID = "free"
	in.HandleInteraction(context.Background(), i)
	if len(cp.Calls) != 0 || conn.responses[0] != msgDenied {
		t.Errorf("calls=%d responses=%v", len(cp.Calls), conn.responses)
	}
}

func TestBoundThreadRejectsOtherJob(t *testing.T) {
	in, cp, conn, _ := newTest(t)
	i := cmd("i1", "cancel", map[string]string{"job": uuid.NewString()})
	i.ChannelID = "thr"
	in.HandleInteraction(context.Background(), i)
	if len(cp.Calls) != 0 || conn.responses[0] != msgNoJob {
		t.Errorf("calls=%d responses=%v", len(cp.Calls), conn.responses)
	}
}

func TestInteractionDeferredBeforeWork(t *testing.T) {
	in, cp, conn, _ := newTest(t)
	conn.deferErr = errors.New("expired")
	in.HandleInteraction(context.Background(), cmd("i1", "work", map[string]string{"request": "x"}))
	if len(cp.Calls) != 0 || len(conn.responses) != 0 {
		t.Errorf("work ran after failed defer: calls=%d responses=%v", len(cp.Calls), conn.responses)
	}
	conn.deferErr = nil
	cp.SubmitFunc = func(ports.SubmitWorkInput) (ports.SubmitWorkResult, error) { return ports.SubmitWorkResult{}, nil }
	in.HandleInteraction(context.Background(), cmd("i1", "work", map[string]string{"request": "x"}))
	if conn.deferred != 2 || len(conn.responses) != 1 {
		t.Errorf("deferred=%d responses=%v", conn.deferred, conn.responses)
	}
}

func TestDMFailureDoesNotConsumeEvent(t *testing.T) {
	in, cp, conn, _ := newTest(t)
	cp.ChatFunc = func(ports.ChatInput) (domain.ChatMessage, error) { return domain.ChatMessage{}, nil }
	conn.dmErr = errors.New("dm closed")
	in.HandleMessage(context.Background(), msg("m1", "chan", "hi"))
	conn.dmErr = nil
	in.HandleMessage(context.Background(), msg("m1", "chan", "hi"))
	if len(cp.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(cp.Calls))
	}
}

type fakeGateResolver struct {
	gateID   string
	revision int
	target   GateTarget
}

func (f fakeGateResolver) ResolveGate(_ context.Context, _ ports.Inbound, id string, rev int) (GateTarget, error) {
	if id != f.gateID || rev != f.revision {
		return GateTarget{}, domain.Permanent(domain.KindFailedPrecondition, "stale_gate", "stale", nil)
	}
	return f.target, nil
}

func TestGateButton(t *testing.T) {
	in, cp, conn, _ := newTest(t)
	job := domain.IDFromUUID[domain.JobID](uuid.MustParse("11111111-1111-1111-1111-111111111111"))
	gid := GateID(job, domain.GatePlan)
	in.cfg.Gates = fakeGateResolver{gid, 2, GateTarget{JobID: job, Kind: domain.GatePlan, Token: "tok"}}
	cp.DecideFunc = func(ports.GateDecisionInput) (ports.JobStatus, error) { return ports.JobStatus{}, nil }
	click := func(id string, rev int, d domain.GateDecision) Interaction {
		cid, err := FormatGateButtonID(gid, rev, d)
		if err != nil {
			t.Fatal(err)
		}
		return Interaction{ID: id, GuildID: "g1", ChannelID: "thr", UserID: "u1", Component: true, CustomID: cid}
	}
	in.HandleInteraction(context.Background(), click("c1", 2, domain.GateApprove))
	in.HandleInteraction(context.Background(), click("c2", 1, domain.GateApprove)) // stale revision
	in.HandleInteraction(context.Background(), Interaction{ID: "c3", GuildID: "g1", ChannelID: "thr", UserID: "u1", Component: true, CustomID: "other"})
	if len(cp.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(cp.Calls))
	}
	got := cp.Calls[0].(ports.GateDecisionInput)
	if got.Decision != domain.GateApprove || got.Kind != domain.GatePlan || got.Token != "tok" || got.JobID != job || got.Identity.Subject != "u1" {
		t.Errorf("decision = %+v", got)
	}
	if len(conn.responses) != 3 || conn.responses[1] == conn.responses[0] {
		t.Errorf("responses = %v", conn.responses)
	}
}
