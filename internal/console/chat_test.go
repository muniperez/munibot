package console

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

type chatFake struct {
	reqs    []ChatRequest
	scopes  []ChatScope
	chunks  []string
	history []ChatTurn
}

func (f *chatFake) Reply(_ context.Context, req ChatRequest, emit func(string) error) error {
	f.reqs = append(f.reqs, req)
	for _, c := range f.chunks {
		if err := emit(c); err != nil {
			return err
		}
	}
	return nil
}

func (f *chatFake) History(_ context.Context, s ChatScope) ([]ChatTurn, error) {
	f.scopes = append(f.scopes, s)
	return f.history, nil
}

// dedupeChatFake mimics chat.Submit: a repeated source key returns the
// original reply instead of producing a new one.
type dedupeChatFake struct {
	replies map[string]string
	calls   int
}

func (f *dedupeChatFake) Reply(_ context.Context, req ChatRequest, emit func(string) error) error {
	reply, ok := f.replies[req.Source.Key]
	if !ok {
		f.calls++
		reply = fmt.Sprintf("reply %d to %s", f.calls, req.Text)
		f.replies[req.Source.Key] = reply
	}
	return emit(reply)
}

func (f *dedupeChatFake) History(context.Context, ChatScope) ([]ChatTurn, error) { return nil, nil }

type chatEnv struct {
	h     http.Handler
	svc   *chatFake
	authz *portstest.Authorizer
	user  domain.User
	ws    domain.WorkspaceID
	csrf  string
}

func newChatEnv(t *testing.T, allow bool) *chatEnv {
	t.Helper()
	svc := &chatFake{}
	e := newChatEnvWith(t, allow, svc)
	e.svc = svc
	return e
}

func newChatEnvWith(t *testing.T, allow bool, svc ChatService) *chatEnv {
	t.Helper()
	e := &chatEnv{
		authz: &portstest.Authorizer{},
		user:  domain.User{ID: domain.IDFromUUID[domain.UserID](uuid.New())},
		ws:    domain.IDFromUUID[domain.WorkspaceID](uuid.New()),
	}
	if allow {
		e.authz.Allow(e.user.ID, e.ws, domain.ActionChat)
	}
	auth := &portstest.Authenticator[*http.Request]{Func: func(*http.Request) (domain.ExternalIdentity, error) {
		return domain.ExternalIdentity{Provider: domain.ProviderTailscale, Subject: "u1", DisplayName: "Ada"}, nil
	}}
	srv, err := New(Config{
		Authenticator: auth,
		Principals:    resolver{user: e.user},
		Authorizer:    e.authz,
		Workspaces:    StaticWorkspace(e.ws),
		Modules:       []Module{NewChatModule(svc, nil)},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.h = srv.Handler()
	e.csrf = srv.csrfToken(e.user.ID)
	return e
}

func (e *chatEnv) do(method, target, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	return w
}

func (e *chatEnv) send(t *testing.T, text string) (streamPath string) {
	t.Helper()
	return e.sendAs(t, text, validMessageID)
}

// sendAs posts text with the given form message_id and returns the stream path.
func (e *chatEnv) sendAs(t *testing.T, text, messageID string) (streamPath string) {
	t.Helper()
	w := e.do("POST", "/chat/messages", url.Values{"text": {text}, "message_id": {messageID}}.Encode(), map[string]string{"X-CSRF-Token": e.csrf})
	if w.Code != http.StatusOK {
		t.Fatalf("post: %d %s", w.Code, w.Body)
	}
	m := regexp.MustCompile(`sse-connect="(/chat/stream/[^"]+)"`).FindStringSubmatch(w.Body.String())
	if m == nil {
		t.Fatalf("no stream in %s", w.Body)
	}
	return m[1]
}

const validMessageID = "abcdefghijklmnop"

func streamBody(t *testing.T, e *chatEnv, path string) string {
	t.Helper()
	return e.do("GET", path, "", nil).Body.String()
}

func TestChatAuthz(t *testing.T) {
	e := newChatEnv(t, false)
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/chat", ""},
		{"POST", "/chat/messages", "text=hi"},
		{"GET", "/chat/stream/x", ""},
	} {
		w := e.do(tc.method, tc.path, tc.body, map[string]string{"X-CSRF-Token": e.csrf})
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s: got %d", tc.method, tc.path, w.Code)
		}
	}
	if len(e.svc.reqs)+len(e.svc.scopes) != 0 {
		t.Fatal("service called without authorization")
	}
}

func TestChatCSRF(t *testing.T) {
	e := newChatEnv(t, true)
	if w := e.do("POST", "/chat/messages", "text=hi", nil); w.Code != http.StatusForbidden {
		t.Fatalf("got %d", w.Code)
	}
	if w := e.do("POST", "/chat/messages", "text=hi&message_id="+validMessageID+"&csrf_token="+url.QueryEscape(e.csrf), nil); w.Code != http.StatusOK {
		t.Fatalf("form token: got %d", w.Code)
	}
}

func TestChatRoundTrip(t *testing.T) {
	e := newChatEnv(t, true)
	e.svc.chunks = []string{"hello ", "there"}
	path := e.send(t, "ping")
	w := e.do("GET", path, "", nil)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	body := w.Body.String()
	for _, want := range []string{"event: delta\ndata: hello \n\n", "event: delta\ndata: there\n\n", "event: done"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in %q", want, body)
		}
	}
	if len(e.svc.reqs) != 1 {
		t.Fatalf("reqs=%d", len(e.svc.reqs))
	}
	r := e.svc.reqs[0]
	if r.Text != "ping" || r.UserID != e.user.ID || r.WorkspaceID != e.ws || r.Source.Source != domain.SourceConsole || r.Source.Validate() != nil {
		t.Fatalf("bad request %+v", r)
	}
	// One-shot: a replay does not call the service again.
	if w := e.do("GET", path, "", nil); w.Code != http.StatusNoContent || len(e.svc.reqs) != 1 {
		t.Fatalf("replay: %d reqs=%d", w.Code, len(e.svc.reqs))
	}
}

func TestChatEscapesOutput(t *testing.T) {
	e := newChatEnv(t, true)
	const evil = `<script>alert(1)</script><img src=x onerror=y>`
	e.svc.chunks = []string{evil + "\nline2"}
	e.svc.history = []ChatTurn{{FromUser: true, Text: evil}, {Text: evil}}

	w := e.do("POST", "/chat/messages", url.Values{"text": {evil}, "message_id": {validMessageID}}.Encode(), map[string]string{"X-CSRF-Token": e.csrf})
	stream := regexp.MustCompile(`/chat/stream/[^"]+`).FindString(w.Body.String())
	sse := e.do("GET", stream, "", nil).Body.String()
	page := e.do("GET", "/chat", "", nil).Body.String()
	for name, body := range map[string]string{"post": w.Body.String(), "stream": sse, "page": page} {
		if strings.Contains(body, "<script>alert") || strings.Contains(body, "<img src=x") {
			t.Errorf("%s: unescaped HTML: %s", name, body)
		}
		if !strings.Contains(body, "&lt;") {
			t.Errorf("%s: expected escaped content", name)
		}
	}
	if !strings.Contains(sse, "line2") || strings.Contains(sse, "\nline2") {
		t.Errorf("newline must not break SSE framing: %q", sse)
	}
}

func TestChatWorkspaceScoping(t *testing.T) {
	e := newChatEnv(t, true)
	e.do("GET", "/chat", "", nil)
	if len(e.svc.scopes) != 1 || e.svc.scopes[0] != (ChatScope{WorkspaceID: e.ws, UserID: e.user.ID}) {
		t.Fatalf("history scope %+v", e.svc.scopes)
	}

	// A stream id parked for another user/workspace is not consumable.
	m := NewChatModule(e.svc, nil)
	other := ChatScope{WorkspaceID: domain.IDFromUUID[domain.WorkspaceID](uuid.New()), UserID: e.user.ID}
	id, err := m.park(other, "secret", validMessageID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.take(id, ChatScope{WorkspaceID: e.ws, UserID: e.user.ID}); ok {
		t.Fatal("took message across workspaces")
	}
	if p, ok := m.take(id, other); !ok || p.text != "secret" {
		t.Fatal("owner could not take message")
	}
}

func TestChatRejectsBadInput(t *testing.T) {
	e := newChatEnv(t, true)
	for _, text := range []string{"", "   ", strings.Repeat("x", chatMaxMessageBytes+1)} {
		w := e.do("POST", "/chat/messages", url.Values{"text": {text}, "message_id": {validMessageID}}.Encode(), map[string]string{"X-CSRF-Token": e.csrf})
		if w.Code != http.StatusBadRequest {
			t.Errorf("len %d: got %d", len(text), w.Code)
		}
	}
	for _, id := range []string{"", "short", strings.Repeat("a", 65), "has space in it!!", "semi;colon;id;xx"} {
		w := e.do("POST", "/chat/messages", url.Values{"text": {"hi"}, "message_id": {id}}.Encode(), map[string]string{"X-CSRF-Token": e.csrf})
		if w.Code != http.StatusBadRequest {
			t.Errorf("message_id %q: got %d", id, w.Code)
		}
	}
}

func TestChatDistinctMessagesGetDistinctReplies(t *testing.T) {
	e := newChatEnvWith(t, true, &dedupeChatFake{replies: map[string]string{}})
	first := streamBody(t, e, e.sendAs(t, "one", "tokenoneaaaaaaaaa"))
	second := streamBody(t, e, e.sendAs(t, "two", "tokentwobbbbbbbbb"))
	if first == second || !strings.Contains(first, "reply 1 to one") || !strings.Contains(second, "reply 2 to two") {
		t.Fatalf("messages shared a reply:\nfirst=%q\nsecond=%q", first, second)
	}
}

func TestChatDoubleSubmitDedupes(t *testing.T) {
	svc := &dedupeChatFake{replies: map[string]string{}}
	e := newChatEnvWith(t, true, svc)
	first := streamBody(t, e, e.sendAs(t, "ping", validMessageID))
	second := streamBody(t, e, e.sendAs(t, "ping", validMessageID))
	if svc.calls != 1 {
		t.Fatalf("double submit produced %d replies, want 1", svc.calls)
	}
	if first != second {
		t.Fatalf("replayed reply differs:\nfirst=%q\nsecond=%q", first, second)
	}
}

func TestChatRendersFreshMessageIDPerSubmission(t *testing.T) {
	e := newChatEnv(t, true)
	idRe := regexp.MustCompile(`name="message_id" value="([^"]+)"`)
	page1 := idRe.FindStringSubmatch(e.do("GET", "/chat", "", nil).Body.String())
	page2 := idRe.FindStringSubmatch(e.do("GET", "/chat", "", nil).Body.String())
	if page1 == nil || page2 == nil || page1[1] == page2[1] {
		t.Fatalf("page message ids not fresh: %v %v", page1, page2)
	}
	post := e.do("POST", "/chat/messages", url.Values{"text": {"hi"}, "message_id": {page1[1]}}.Encode(), map[string]string{"X-CSRF-Token": e.csrf})
	next := idRe.FindStringSubmatch(post.Body.String())
	if next == nil || next[1] == page1[1] {
		t.Fatalf("next form reused message id: %v", next)
	}
	if !chatMessageIDPattern.MatchString(next[1]) {
		t.Fatalf("rendered id %q fails validation", next[1])
	}
}

type chatFailWriter struct{ *httptest.ResponseRecorder }

func (chatFailWriter) Write([]byte) (int, error) { return 0, http.ErrHandlerTimeout }

type chatCtxFake struct{ chatFake }

func (f *chatCtxFake) Reply(ctx context.Context, _ ChatRequest, emit func(string) error) error {
	if err := emit("x"); err == nil {
		return nil
	}
	<-ctx.Done()
	f.reqs = append(f.reqs, ChatRequest{})
	return ctx.Err()
}

func TestChatWriteFailureCancelsReply(t *testing.T) {
	e := newChatEnv(t, true)
	fake := &chatCtxFake{}
	m := NewChatModule(fake, nil)
	id, _ := m.park(ChatScope{WorkspaceID: e.ws, UserID: e.user.ID}, "hi", validMessageID)
	req := httptest.NewRequest("GET", "/chat/stream/"+id, nil)
	req.SetPathValue("id", id)
	req = req.WithContext(context.WithValue(req.Context(), sessionKey{}, Session{User: e.user, WorkspaceID: e.ws}))
	m.stream(chatFailWriter{httptest.NewRecorder()}, req)
	if len(fake.reqs) != 1 {
		t.Fatal("Reply context was not canceled on write failure")
	}
}
