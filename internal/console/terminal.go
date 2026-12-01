package console

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
)

//go:embed templates/terminal*.html
var terminalTemplateFS embed.FS

// LoginAccount is a provider CLI account that can be logged in from the
// console. ID is stable, URL-safe and unique within the workspace.
type LoginAccount struct {
	ID       string
	Provider string
	Label    string
}

// LoginCommand is the fixed login invocation for one provider account. It is
// produced by the composition root from the provider registry, never from
// request input.
type LoginCommand struct {
	// Executable is the absolute path of the provider CLI.
	Executable string
	// Args are the provider's own login arguments, such as ["login"].
	Args []string
	// Home is the account's absolute isolated provider home. It becomes HOME
	// and the working directory and is created (0700) if missing.
	Home string
	// Env adds NAME=value entries that point the CLI at Home, such as
	// CLAUDE_CONFIG_DIR or COPILOT_HOME. Secrets are never accepted.
	Env []string
}

// LoginProvider resolves provider accounts and their login commands for a
// workspace. The composition root implements it over the provider registry.
type LoginProvider interface {
	LoginAccounts(ctx context.Context, ws domain.WorkspaceID) ([]LoginAccount, error)
	// LoginCommand returns the login command for accountID or an error
	// matching domain.ErrNotFound.
	LoginCommand(ctx context.Context, ws domain.WorkspaceID, accountID string) (LoginCommand, error)
}

// TerminalAuditor appends audit records; ports.AuditRepository satisfies it.
type TerminalAuditor interface {
	AppendAudit(ctx context.Context, e domain.AuditEvent) error
}

// TerminalConfig configures the provider login terminal.
type TerminalConfig struct {
	Logins LoginProvider
	// Audit records session start and end. Optional.
	Audit  TerminalAuditor
	Logger *slog.Logger
	// SessionTimeout bounds one login session. Default 15 minutes.
	SessionTimeout time.Duration
	// Path is the PATH given to the login command. Default
	// /usr/local/bin:/usr/bin:/bin.
	Path string
}

// Terminal is the console module that runs a provider's own login command in
// a pseudo-terminal streamed over a websocket. It is owner-only (it requires
// [domain.ActionConfigureWorkspace]), runs only the fixed command from
// [LoginProvider] with a minimal environment, allows one session per account,
// and kills the command's process group when the session ends. Terminal
// output is never logged or persisted.
type Terminal struct {
	cfg    TerminalConfig
	router *Router

	mu     sync.Mutex
	active map[string]*terminalSession
}

type terminalSession struct {
	pid int
}

const (
	terminalSubprotocol   = "munibot-terminal.v1"
	terminalCSRFProtoPfx  = "csrf."
	terminalAction        = domain.ActionConfigureWorkspace
	terminalReadLimit     = 64 << 10
	terminalDefaultPath   = "/usr/local/bin:/usr/bin:/bin"
	terminalDefaultExpiry = 15 * time.Minute
)

var (
	terminalAccountID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	terminalEnvName   = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	// terminalSecretEnv rejects environment names that look like credentials:
	// logins must be stored by the CLI inside Home, never injected.
	terminalSecretEnv = regexp.MustCompile(`TOKEN|SECRET|PASSWORD|PASSWD|KEY|CREDENTIAL|COOKIE`)
	terminalFixedEnv  = map[string]bool{"HOME": true, "PATH": true, "TERM": true, "LANG": true}
)

// NewTerminal returns the login terminal module.
func NewTerminal(cfg TerminalConfig) *Terminal {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.SessionTimeout <= 0 {
		cfg.SessionTimeout = terminalDefaultExpiry
	}
	if cfg.Path == "" {
		cfg.Path = terminalDefaultPath
	}
	return &Terminal{cfg: cfg, active: map[string]*terminalSession{}}
}

// RegisterRoutes implements [Module].
func (t *Terminal) RegisterRoutes(r *Router) {
	t.router = r
	if err := r.AddTemplates(terminalTemplateFS, "templates/terminal*.html"); err != nil {
		panic(fmt.Sprintf("console: terminal templates: %v", err))
	}
	r.AddNav(NavItem{Label: "Provider login", Path: "/terminal"})
	r.HandleFunc("GET /terminal", terminalAction, t.list)
	r.HandleFunc("GET /terminal/{account}", terminalAction, t.page)
	r.HandleFunc("GET /terminal/{account}/ws", terminalAction, t.serveWS)
}

func (t *Terminal) list(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFrom(r.Context())
	accounts, err := t.cfg.Logins.LoginAccounts(r.Context(), sess.WorkspaceID)
	if err != nil {
		t.fail(w, "list login accounts", err)
		return
	}
	valid := accounts[:0:0]
	for _, a := range accounts {
		if terminalAccountID.MatchString(a.ID) {
			valid = append(valid, a)
		}
	}
	t.router.Render(w, r, http.StatusOK, "terminal", valid)
}

func (t *Terminal) page(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFrom(r.Context())
	id := r.PathValue("account")
	account, err := t.account(r.Context(), sess.WorkspaceID, id)
	if err != nil {
		t.fail(w, "load login account", err)
		return
	}
	// xterm.js injects <style> elements at runtime, which the default
	// style-src 'self' blocks. Scripts stay restricted to 'self'.
	w.Header().Set("Content-Security-Policy",
		strings.Replace(contentSecurityPolicy, "style-src 'self'", "style-src 'self' 'unsafe-inline'", 1))
	t.router.Render(w, r, http.StatusOK, "terminal_session", struct {
		Account LoginAccount
		WSPath  string
	}{account, "/terminal/" + url.PathEscape(account.ID) + "/ws"})
}

func (t *Terminal) account(ctx context.Context, ws domain.WorkspaceID, id string) (LoginAccount, error) {
	if !terminalAccountID.MatchString(id) {
		return LoginAccount{}, domain.ErrNotFound
	}
	accounts, err := t.cfg.Logins.LoginAccounts(ctx, ws)
	if err != nil {
		return LoginAccount{}, err
	}
	for _, a := range accounts {
		if a.ID == id {
			return a, nil
		}
	}
	return LoginAccount{}, domain.ErrNotFound
}

func (t *Terminal) fail(w http.ResponseWriter, what string, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, domain.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, domain.ErrConflict):
		status = http.StatusConflict
	case errors.Is(err, domain.ErrPermissionDenied):
		status = http.StatusForbidden
	case errors.Is(err, domain.ErrInvalid):
		status = http.StatusBadRequest
	}
	if status >= http.StatusInternalServerError {
		t.cfg.Logger.Error("console terminal: "+what, slog.String("error_code", domain.CodeOf(err)), slog.Any("error", err))
	} else {
		t.cfg.Logger.Warn("console terminal: "+what, slog.String("error_code", domain.CodeOf(err)), slog.Int("status", status))
	}
	http.Error(w, http.StatusText(status), status)
}

// checkTerminalUpgrade enforces same-origin and CSRF for the websocket
// handshake. Browsers cannot set headers on a websocket, so the CSRF token is
// carried as an offered subprotocol "csrf.<token>" alongside
// [terminalSubprotocol].
func checkTerminalUpgrade(r *http.Request, csrf string) error {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return errors.New("missing origin")
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
		return errors.New("cross-origin websocket")
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return errors.New("cross-site websocket")
	}
	var offered, tokenOK bool
	for _, h := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(h, ",") {
			p = strings.TrimSpace(p)
			switch {
			case p == terminalSubprotocol:
				offered = true
			case strings.HasPrefix(p, terminalCSRFProtoPfx):
				got := strings.TrimPrefix(p, terminalCSRFProtoPfx)
				if csrf != "" && subtle.ConstantTimeCompare([]byte(got), []byte(csrf)) == 1 {
					tokenOK = true
				}
			}
		}
	}
	if !offered || !tokenOK {
		return errors.New("missing or invalid csrf subprotocol")
	}
	return nil
}

// terminalEnv builds the complete environment for cmd. Nothing is inherited
// from the daemon.
func (t *Terminal) terminalEnv(cmd LoginCommand) ([]string, error) {
	if !filepath.IsAbs(cmd.Executable) || filepath.Clean(cmd.Executable) != cmd.Executable {
		return nil, domain.Permanent(domain.KindInvalid, "terminal_executable", "login executable must be a clean absolute path", nil)
	}
	if !filepath.IsAbs(cmd.Home) || filepath.Clean(cmd.Home) != cmd.Home || cmd.Home == "/" {
		return nil, domain.Permanent(domain.KindInvalid, "terminal_home", "provider home must be a clean absolute isolated directory", nil)
	}
	env := []string{"HOME=" + cmd.Home, "PATH=" + t.cfg.Path, "TERM=xterm-256color", "LANG=C.UTF-8"}
	seen := map[string]bool{}
	for _, kv := range cmd.Env {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || !terminalEnvName.MatchString(name) || terminalFixedEnv[name] || seen[name] ||
			terminalSecretEnv.MatchString(name) || strings.ContainsRune(kv, 0) {
			return nil, domain.Permanent(domain.KindInvalid, "terminal_env", "login environment entry rejected", nil)
		}
		seen[name] = true
		env = append(env, kv)
	}
	return env, nil
}

// acquire reserves the single session slot for key.
func (t *Terminal) acquire(key string, s *terminalSession) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, busy := t.active[key]; busy {
		return false
	}
	t.active[key] = s
	return true
}

func (t *Terminal) release(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.active, key)
}

func (t *Terminal) serveWS(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sess, _ := SessionFrom(ctx)
	log := t.cfg.Logger.With(slog.String("route", "terminal_ws"))
	if err := checkTerminalUpgrade(r, sess.CSRFToken); err != nil {
		log.Warn("console terminal: handshake rejected", slog.String("reason", err.Error()))
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	account, err := t.account(ctx, sess.WorkspaceID, r.PathValue("account"))
	if err != nil {
		t.fail(w, "load login account", err)
		return
	}
	cmd, err := t.cfg.Logins.LoginCommand(ctx, sess.WorkspaceID, account.ID)
	if err != nil {
		t.fail(w, "resolve login command", err)
		return
	}
	env, err := t.terminalEnv(cmd)
	if err != nil {
		t.fail(w, "validate login command", err)
		return
	}
	if err := os.MkdirAll(cmd.Home, 0o700); err != nil {
		t.fail(w, "prepare provider home", fmt.Errorf("create provider home: %w", err))
		return
	}

	key := sess.WorkspaceID.String() + "/" + account.ID
	slot := &terminalSession{}
	if !t.acquire(key, slot) {
		t.fail(w, "start session", domain.Permanent(domain.KindConflict, "terminal_busy", "a login session is already active", nil))
		return
	}
	defer t.release(key)

	rc := http.NewResponseController(w)
	for _, set := range []func(time.Time) error{rc.SetReadDeadline, rc.SetWriteDeadline} {
		if err := set(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
			t.fail(w, "clear deadlines", fmt.Errorf("clear deadline: %w", err))
			return
		}
	}

	proc, err := startTerminalProcess(cmd, env)
	if err != nil {
		t.fail(w, "start login command", err)
		return
	}
	t.mu.Lock()
	slot.pid = proc.pid()
	t.mu.Unlock()

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{terminalSubprotocol}})
	if err != nil {
		proc.stop()
		log.Warn("console terminal: accept failed", slog.Any("error", err))
		return
	}
	conn.SetReadLimit(terminalReadLimit)

	t.audit(ctx, sess, account, "provider.login.start", "started")
	log.Info("console terminal: session started", slog.String("account", account.ID), slog.String("provider", account.Provider))
	reason := t.pump(ctx, conn, proc)
	t.audit(context.WithoutCancel(ctx), sess, account, "provider.login.end", reason)
	log.Info("console terminal: session ended", slog.String("account", account.ID), slog.String("reason", reason))
}

// pump streams between conn and proc until the command exits, the client
// disconnects or the session times out, then kills the process group.
func (t *Terminal) pump(parent context.Context, conn *websocket.Conn, proc *terminalProcess) string {
	// I/O uses a context without the session deadline: coder/websocket drops
	// the connection without a close frame when a Read context expires.
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	timer := time.NewTimer(t.cfg.SessionTimeout)
	defer timer.Stop()

	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		buf := make([]byte, 32<<10)
		for {
			n, err := proc.tty.Read(buf)
			if n > 0 {
				if werr := conn.Write(ctx, websocket.MessageBinary, buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	inDone := make(chan struct{})
	go func() {
		defer close(inDone)
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				if _, err := proc.tty.Write(data); err != nil {
					return
				}
				continue
			}
			var msg struct {
				Type string `json:"type"`
				Cols int    `json:"cols"`
				Rows int    `json:"rows"`
			}
			if json.Unmarshal(data, &msg) == nil && msg.Type == "resize" &&
				msg.Cols > 0 && msg.Cols <= 1000 && msg.Rows > 0 && msg.Rows <= 1000 {
				_ = proc.resize(msg.Rows, msg.Cols)
			}
		}
	}()

	var reason string
	select {
	case <-outDone:
		reason = "exited"
	case <-inDone:
		reason = "disconnected"
	case <-timer.C:
		reason = "timeout"
	case <-parent.Done():
		reason = "disconnected"
	}
	proc.stop()
	switch reason {
	case "exited":
		_ = conn.Close(websocket.StatusNormalClosure, "login command exited")
	case "timeout":
		_ = conn.Close(websocket.StatusPolicyViolation, "session timed out")
	default:
		_ = conn.CloseNow()
	}
	cancel()
	<-outDone
	<-inDone
	return reason
}

func (t *Terminal) audit(ctx context.Context, sess Session, account LoginAccount, action, reason string) {
	if t.cfg.Audit == nil {
		return
	}
	err := t.cfg.Audit.AppendAudit(ctx, domain.AuditEvent{
		ID:          domain.IDFromUUID[domain.AuditEventID](uuid.New()),
		WorkspaceID: sess.WorkspaceID,
		ActorUserID: sess.User.ID,
		Action:      action,
		TargetType:  "provider_account",
		TargetID:    account.ID,
		Decision:    domain.DecisionAllow,
		ReasonCode:  reason,
		Source:      domain.SourceRef{Source: domain.SourceConsole, Key: "terminal"},
		OccurredAt:  time.Now(),
	})
	if err != nil {
		t.cfg.Logger.Error("console terminal: audit failed", slog.String("action", action), slog.Any("error", err))
	}
}
