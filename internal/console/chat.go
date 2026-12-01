package console

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/muniperez/munibot/internal/domain"
)

//go:embed templates/chat*.html
var chatTemplateFS embed.FS

//go:embed chatstatic
var chatStaticFS embed.FS

const (
	// chatMaxMessageBytes bounds one console chat message.
	chatMaxMessageBytes = 8 << 10
	// chatPendingTTL is how long a posted message waits for its stream.
	chatPendingTTL = 2 * time.Minute
	chatPendingMax = 256
	// chatWriteTimeout bounds each SSE write.
	chatWriteTimeout = 10 * time.Second
	// chatMessageIDBytes is the entropy of a per-submission message ID.
	chatMessageIDBytes = 18
)

// chatMessageIDPattern bounds the client-supplied per-submission token that
// becomes part of the idempotency key.
var chatMessageIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

// ChatScope identifies whose conversation is read. The console is one
// channel among several; the chat service owns persistence and redaction.
type ChatScope struct {
	WorkspaceID domain.WorkspaceID
	UserID      domain.UserID
}

// ChatRequest is one message from the console session's principal.
type ChatRequest struct {
	WorkspaceID domain.WorkspaceID
	UserID      domain.UserID
	Source      domain.SourceRef
	Text        string
}

// ChatTurn is one prior message in the caller's history.
type ChatTurn struct {
	FromUser bool
	Text     string
	At       time.Time
}

// ChatService is the narrow view of the chat service (internal/chat) the
// console needs; the composition root adapts the real service to it. Output
// is expected to be redacted by the service. The console still HTML-escapes
// everything it renders.
type ChatService interface {
	// Reply handles req and calls emit with each reply fragment as it is
	// produced. It stops and returns emit's error if emit fails.
	Reply(ctx context.Context, req ChatRequest, emit func(delta string) error) error
	// History returns the caller's recent turns, oldest first.
	History(ctx context.Context, scope ChatScope) ([]ChatTurn, error)
}

// ChatModule is the console chat page.
type ChatModule struct {
	svc ChatService
	log *slog.Logger
	now func() time.Time

	router *Router
	frag   *template.Template

	mu      sync.Mutex
	pending map[string]pendingChat
}

type pendingChat struct {
	scope     ChatScope
	text      string
	messageID string
	expires   time.Time
}

// NewChatModule returns the chat page module backed by svc.
func NewChatModule(svc ChatService, log *slog.Logger) *ChatModule {
	if log == nil {
		log = slog.Default()
	}
	return &ChatModule{svc: svc, log: log, now: time.Now, pending: map[string]pendingChat{}}
}

// RegisterRoutes implements [Module].
func (m *ChatModule) RegisterRoutes(r *Router) {
	m.router = r
	frag, err := template.ParseFS(chatTemplateFS, "templates/chat_message.html")
	if err != nil {
		panic(fmt.Sprintf("console chat: parse fragments: %v", err))
	}
	m.frag = frag
	if err := r.AddTemplates(chatTemplateFS, "templates/chat.html"); err != nil {
		panic(fmt.Sprintf("console chat: add templates: %v", err))
	}
	static, err := fs.Sub(chatStaticFS, "chatstatic")
	if err != nil {
		panic(fmt.Sprintf("console chat: static: %v", err))
	}
	r.Static("chat", static)
	r.AddNav(NavItem{Label: "Chat", Path: "/chat"})
	r.HandleFunc("GET /chat", domain.ActionChat, m.page)
	r.HandleFunc("POST /chat/messages", domain.ActionChat, m.post)
	r.HandleFunc("GET /chat/stream/{id}", domain.ActionChat, m.stream)
}

type chatPageData struct {
	Turns     []ChatTurn
	MessageID string
}

func scopeOf(s Session) ChatScope { return ChatScope{WorkspaceID: s.WorkspaceID, UserID: s.User.ID} }

func (m *ChatModule) page(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFrom(r.Context())
	turns, err := m.svc.History(r.Context(), scopeOf(sess))
	if err != nil {
		m.log.Error("console chat history failed", slog.String("error_code", domain.CodeOf(err)), slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	m.router.Render(w, r, http.StatusOK, "chat", chatPageData{Turns: turns, MessageID: newMessageID()})
}

// post accepts a message, parks it for the stream request, and returns the
// user's bubble plus an assistant bubble that connects to the SSE stream.
// The message_id field is the per-submission token rendered into the form:
// a resubmitted form repeats it (and dedupes), while each new message gets
// a fresh one.
func (m *ChatModule) post(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFrom(r.Context())
	text := strings.TrimSpace(r.PostFormValue("text"))
	if text == "" || len(text) > chatMaxMessageBytes {
		http.Error(w, "message must be 1 to 8192 bytes", http.StatusBadRequest)
		return
	}
	messageID := r.PostFormValue("message_id")
	if !chatMessageIDPattern.MatchString(messageID) {
		http.Error(w, "message_id must be 16 to 64 URL-safe characters", http.StatusBadRequest)
		return
	}
	id, err := m.park(scopeOf(sess), text, messageID)
	if err != nil {
		m.log.Error("console chat park failed", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	m.renderFragment(w, "chat_pending", struct {
		Text      string
		StreamID  string
		CSRFToken string
		MessageID string
	}{text, id, sess.CSRFToken, newMessageID()})
}

func (m *ChatModule) renderFragment(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := m.frag.ExecuteTemplate(w, name, data); err != nil {
		m.log.Error("console chat render failed", slog.Any("error", err))
	}
}

func (m *ChatModule) park(scope ChatScope, text, messageID string) (string, error) {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate stream id: %w", err)
	}
	id := base64.RawURLEncoding.EncodeToString(b)
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, p := range m.pending {
		if now.After(p.expires) {
			delete(m.pending, k)
		}
	}
	if len(m.pending) >= chatPendingMax {
		return "", errors.New("too many pending chat messages")
	}
	m.pending[id] = pendingChat{scope: scope, text: text, messageID: messageID, expires: now.Add(chatPendingTTL)}
	return id, nil
}

// take consumes a parked message; it only succeeds for the same user and
// workspace that posted it.
func (m *ChatModule) take(id string, scope ChatScope) (pendingChat, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pending[id]
	if !ok || p.scope != scope || m.now().After(p.expires) {
		return pendingChat{}, false
	}
	delete(m.pending, id)
	return p, true
}

func (m *ChatModule) stream(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFrom(r.Context())
	scope := scopeOf(sess)
	pending, ok := m.take(r.PathValue("id"), scope)
	if !ok {
		// 204 tells EventSource not to reconnect.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	// Each write gets a fresh deadline so a stalled client cannot hold the
	// stream (and the Reply call) open forever.
	write := func(event, data string) error {
		_ = rc.SetWriteDeadline(time.Now().Add(chatWriteTimeout))
		if err := writeSSE(w, event, data); err != nil {
			return err
		}
		return rc.Flush()
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("X-Accel-Buffering", "no")
	_ = rc.SetWriteDeadline(time.Now().Add(chatWriteTimeout))
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	req := ChatRequest{
		WorkspaceID: scope.WorkspaceID,
		UserID:      scope.UserID,
		Source:      domain.SourceRef{Source: domain.SourceConsole, Key: fmt.Sprintf("user:%v/message:%s", scope.UserID, pending.messageID), EventID: newEventID()},
		Text:        pending.text,
	}
	err := m.svc.Reply(ctx, req, func(delta string) error {
		if err := write("delta", escapeChunk(delta)); err != nil {
			cancel()
			return err
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		m.log.Error("console chat reply failed", slog.String("error_code", domain.CodeOf(err)), slog.Any("error", err))
		if write("delta", "<em class=\"error\">The manager could not answer. Try again.</em>") != nil {
			return
		}
	}
	_ = write("done", "done")
}

// newMessageID returns a random per-submission token for the chat form.
func newMessageID() string {
	b := make([]byte, chatMessageIDBytes)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func newEventID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "console-" + base64.RawURLEncoding.EncodeToString(b)
}

// escapeChunk HTML-escapes untrusted model/user output. Newlines become
// <br> so a chunk is always a single SSE data line.
func escapeChunk(s string) string {
	s = template.HTMLEscapeString(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.ReplaceAll(s, "\n", "<br>")
}

func writeSSE(w http.ResponseWriter, event, data string) error {
	_, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
	return err
}
