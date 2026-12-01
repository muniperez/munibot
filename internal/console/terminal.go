package console

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
	// Home is the account's absolute isolated provider home. It must lie
	// under [TerminalConfig.HomeRoot]; it becomes HOME and the working
	// directory and is created (0700) if missing.
	Home string
	// Provider selects the provider-specific config variables derived from
	// Home (see terminalProviderEnv). Unknown providers are rejected.
	Provider string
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
	// HomeRoot is the trusted absolute directory under which every provider
	// home must live. Sessions are refused when it is unset.
	HomeRoot string
}

// Terminal is the console module that runs a provider's own login command in
// a pseudo-terminal streamed over a websocket. It is owner-only (it requires
// [domain.ActionConfigureWorkspace]), runs only the fixed command from
// [LoginProvider] with a minimal environment, allows one session per account,
// and kills the command's process tree when the session ends (see
// terminal_linux.go for the containment boundary and its limits). Terminal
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
	terminalAuditTimeout  = 5 * time.Second
	terminalInputQueue    = 64
)

var (
	terminalAccountID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	// terminalProviderEnv derives each provider's config-dir variables from
	// the validated home only, mirroring internal/workers/providers.
	terminalProviderEnv = map[string]func(home string) []string{
		"claude":  func(h string) []string { return []string{"CLAUDE_CONFIG_DIR=" + h} },
		"codex":   func(h string) []string { return []string{"CODEX_HOME=" + h} },
		"copilot": func(h string) []string { return []string{"COPILOT_HOME=" + filepath.Join(h, ".copilot")} },
		"opencode": func(h string) []string {
			return []string{"XDG_CONFIG_HOME=" + filepath.Join(h, ".config"), "XDG_DATA_HOME=" + filepath.Join(h, ".local", "share")}
		},
		"gemini": func(string) []string { return nil },
		"grok":   func(string) []string { return nil },
		"muse":   func(string) []string { return nil },
	}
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

// terminalEnv builds the complete environment for cmd from an allowlist
// (HOME, PATH, TERM, LANG) plus provider config dirs derived from Home.
// Nothing is inherited from the daemon or taken from the provider registry.
func (t *Terminal) terminalEnv(cmd LoginCommand) ([]string, error) {
	if !filepath.IsAbs(cmd.Executable) || filepath.Clean(cmd.Executable) != cmd.Executable {
		return nil, domain.Permanent(domain.KindInvalid, "terminal_executable", "login executable must be a clean absolute path", nil)
	}
	if !filepath.IsAbs(cmd.Home) || filepath.Clean(cmd.Home) != cmd.Home || cmd.Home == "/" {
		return nil, domain.Permanent(domain.KindInvalid, "terminal_home", "provider home must be a clean absolute isolated directory", nil)
	}
	derive, ok := terminalProviderEnv[cmd.Provider]
	if !ok {
		return nil, domain.Permanent(domain.KindInvalid, "terminal_provider", "unknown login provider", nil)
	}
	env := []string{"HOME=" + cmd.Home, "PATH=" + t.cfg.Path, "TERM=xterm-256color", "LANG=C.UTF-8"}
	return append(env, derive(cmd.Home)...), nil
}

// prepareHome creates home (0700) under the trusted HomeRoot without
// following symlinks: every component below the root is checked with Lstat
// through an [os.Root] and must be a real directory.
func (t *Terminal) prepareHome(home string) error {
	invalid := func(msg string) error {
		return domain.Permanent(domain.KindInvalid, "terminal_home", msg, nil)
	}
	root := t.cfg.HomeRoot
	if root == "" || !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return invalid("provider home root is not configured")
	}
	rel, err := filepath.Rel(root, home)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return invalid("provider home must be inside the provider home root")
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return fmt.Errorf("open provider home root: %w", err)
	}
	defer r.Close()
	cur := ""
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := r.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			if err := r.Mkdir(cur, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("create provider home: %w", err)
			}
			fi, err = r.Lstat(cur)
		}
		if err != nil {
			return fmt.Errorf("inspect provider home: %w", err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
			return invalid("provider home path contains a symlink or non-directory")
		}
	}
	if err := r.Chmod(rel, 0o700); err != nil {
		return fmt.Errorf("restrict provider home: %w", err)
	}
	return nil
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
	if err := t.prepareHome(cmd.Home); err != nil {
		t.fail(w, "prepare provider home", err)
		return
	}

	key := sess.WorkspaceID.String() + "/" + account.ID
	slot := &terminalSession{}
	if !t.acquire(key, slot) {
		t.fail(w, "start session", domain.Permanent(domain.KindConflict, "terminal_busy", "a login session is already active", nil))
		return
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { t.release(key) }) }
	defer release()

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
	// The session deadline starts at process launch, so handshake or audit
	// delays cannot extend it.
	deadline := time.NewTimer(t.cfg.SessionTimeout)
	defer deadline.Stop()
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
	reason := t.pump(ctx, conn, proc, deadline.C)
	// The process tree is gone; free the slot before the (bounded) audit.
	release()
	t.audit(ctx, sess, account, "provider.login.end", reason)
	log.Info("console terminal: session ended", slog.String("account", account.ID), slog.String("reason", reason))
}

// terminalIO is the running login command as seen by pump.
type terminalIO interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	resize(rows, cols int) error
	stop()
}

// terminalExiter is implemented by processes that report leader exit while
// descendants may still hold the pty open.
type terminalExiter interface {
	leaderExited() <-chan struct{}
	terminate()
}

// terminalDrainTimeout bounds how long pump waits for buffered output after
// the leader exited and its group was killed.
const terminalDrainTimeout = 2 * time.Second

// pump streams between conn and proc until the command exits, the client
// disconnects, input backs up, or the session deadline fires, then stops the
// process tree.
func (t *Terminal) pump(parent context.Context, conn *websocket.Conn, proc terminalIO, deadline <-chan time.Time) string {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		buf := make([]byte, 32<<10)
		for {
			n, err := proc.Read(buf)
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

	// Websocket reads never block on the PTY: input is queued to a writer
	// goroutine so a disconnect is seen even when the command is not
	// reading its terminal. A full queue ends the session.
	input := make(chan []byte, terminalInputQueue)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case data := <-input:
				if _, err := proc.Write(data); err != nil {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	inDone := make(chan string, 1)
	go func() {
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				inDone <- "disconnected"
				return
			}
			if typ == websocket.MessageBinary {
				select {
				case input <- data:
				default:
					inDone <- "input_overflow"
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

	var leaderExit <-chan struct{}
	x, canTerminate := proc.(terminalExiter)
	if canTerminate {
		leaderExit = x.leaderExited()
	}
	var reason string
	select {
	case <-outDone:
		reason = "exited"
	case <-leaderExit:
		// Same-group descendants may still hold the pty open: kill them,
		// then let the reader drain what is already buffered.
		x.terminate()
		select {
		case <-outDone:
		case <-time.After(terminalDrainTimeout):
		}
		reason = "exited"
	case reason = <-inDone:
	case <-deadline:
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
	case "input_overflow":
		_ = conn.Close(websocket.StatusPolicyViolation, "input backlog exceeded")
	default:
		_ = conn.CloseNow()
	}
	cancel()
	<-outDone
	<-writerDone
	return reason
}

func (t *Terminal) audit(ctx context.Context, sess Session, account LoginAccount, action, reason string) {
	if t.cfg.Audit == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalAuditTimeout)
	defer cancel()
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
