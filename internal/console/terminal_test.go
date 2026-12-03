//go:build unix

package console

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

type termResolver struct{ user domain.User }

func (r termResolver) ResolvePrincipal(context.Context, domain.ExternalIdentity) (ports.ResolvedPrincipal, error) {
	return ports.ResolvedPrincipal{User: r.user}, nil
}

type fakeLogins struct {
	cmd LoginCommand
}

func (f *fakeLogins) LoginAccounts(context.Context, domain.WorkspaceID) ([]LoginAccount, error) {
	return []LoginAccount{{ID: "claude-main", Provider: "claude", Label: "Claude (main)"}}, nil
}

func (f *fakeLogins) LoginCommand(_ context.Context, _ domain.WorkspaceID, id string) (LoginCommand, error) {
	if id != "claude-main" {
		return LoginCommand{}, domain.ErrNotFound
	}
	return f.cmd, nil
}

type fakeAudit struct {
	mu     sync.Mutex
	events []domain.AuditEvent
}

func (a *fakeAudit) AppendAudit(_ context.Context, e domain.AuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, e)
	return nil
}

func (a *fakeAudit) reasons() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, e := range a.events {
		out = append(out, e.Action+":"+e.ReasonCode)
	}
	return out
}

type termFixture struct {
	term   *Terminal
	authz  *portstest.Authorizer
	audit  *fakeAudit
	user   domain.User
	ws     domain.WorkspaceID
	srv    *httptest.Server
	server *Server
	root   string
	home   string
}

func newTermFixture(t *testing.T, cmd LoginCommand, timeout time.Duration) *termFixture {
	t.Helper()
	f := &termFixture{
		authz: &portstest.Authorizer{},
		audit: &fakeAudit{},
		user:  domain.User{ID: domain.IDFromUUID[domain.UserID](uuid.New())},
		ws:    domain.IDFromUUID[domain.WorkspaceID](uuid.New()),
		root:  t.TempDir(),
	}
	f.home = filepath.Join(f.root, "accounts", "claude-main")
	cmd.Home = f.home
	if cmd.Provider == "" {
		cmd.Provider = "claude"
	}
	f.term = NewTerminal(TerminalConfig{Logins: &fakeLogins{cmd: cmd}, Audit: f.audit, SessionTimeout: timeout, HomeRoot: f.root})
	auth := &portstest.Authenticator[*http.Request]{Func: func(*http.Request) (domain.ExternalIdentity, error) {
		return domain.ExternalIdentity{Provider: domain.ProviderTailscale, Subject: "u1", DisplayName: "Ada"}, nil
	}}
	srv, err := New(Config{Authenticator: auth, Principals: termResolver{f.user}, Authorizer: f.authz,
		Workspaces: StaticWorkspace(f.ws), Modules: []Module{f.term}})
	if err != nil {
		t.Fatal(err)
	}
	f.server = srv
	f.srv = httptest.NewServer(srv.Handler())
	t.Cleanup(f.srv.Close)
	return f
}

func (f *termFixture) owner() { f.authz.Allow(f.user.ID, f.ws, domain.ActionRead, terminalAction) }

func (f *termFixture) token() string { return f.server.csrfToken(f.user.ID) }

func (f *termFixture) dial(t *testing.T, origin string, protos ...string) (*websocket.Conn, int, error) {
	t.Helper()
	h := http.Header{}
	if origin != "" {
		h.Set("Origin", origin)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.srv.URL, "http")+"/terminal/claude-main/ws?cmd=/bin/sh",
		&websocket.DialOptions{HTTPHeader: h, Subprotocols: protos})
	code := 0
	if resp != nil {
		code = resp.StatusCode
	}
	return c, code, err
}

func (f *termFixture) dialOK(t *testing.T) *websocket.Conn {
	t.Helper()
	c, code, err := f.dial(t, f.srv.URL, terminalSubprotocol, terminalCSRFProtoPfx+f.token())
	if err != nil {
		t.Fatalf("dial: %d %v", code, err)
	}
	if c.Subprotocol() != terminalSubprotocol {
		t.Fatalf("subprotocol %q", c.Subprotocol())
	}
	return c
}

// readAll collects output until the server closes the connection.
func readAll(t *testing.T, c *websocket.Conn) (string, websocket.StatusCode) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var b strings.Builder
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return b.String(), websocket.CloseStatus(err)
		}
		b.Write(data)
	}
}

func (f *termFixture) activePID() int {
	f.term.mu.Lock()
	defer f.term.mu.Unlock()
	for _, s := range f.term.active {
		return s.pid
	}
	return 0
}

func (f *termFixture) waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.term.mu.Lock()
		n := len(f.term.active)
		f.term.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("session still active")
}

// waitAudit waits for n audit events. The session slot is released before
// the end audit is appended, so an idle terminal does not imply the audit
// is written yet.
func (f *termFixture) waitAudit(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := f.audit.reasons()
		if len(got) >= n || time.Now().After(deadline) {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTerminalOwnerOnly(t *testing.T) {
	f := newTermFixture(t, LoginCommand{Executable: "/bin/echo"}, time.Minute)
	f.authz.Allow(f.user.ID, f.ws, domain.ActionRead, domain.ActionSubmitWork) // operator-like
	for _, p := range []string{"/terminal", "/terminal/claude-main"} {
		resp, err := http.Get(f.srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: got %d", p, resp.StatusCode)
		}
	}
	if _, code, err := f.dial(t, f.srv.URL, terminalSubprotocol, terminalCSRFProtoPfx+f.token()); err == nil || code != http.StatusForbidden {
		t.Errorf("ws: got %d %v", code, err)
	}

	f.owner()
	resp, err := http.Get(f.srv.URL + "/terminal/claude-main")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'self';") {
		t.Errorf("owner page: %d csp=%q", resp.StatusCode, resp.Header.Get("Content-Security-Policy"))
	}
	resp, err = http.Get(f.srv.URL + "/terminal/other")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown account: %d", resp.StatusCode)
	}
}

func TestTerminalHandshakeRejected(t *testing.T) {
	f := newTermFixture(t, LoginCommand{Executable: "/bin/echo"}, time.Minute)
	f.owner()
	tok := terminalCSRFProtoPfx + f.token()
	cases := map[string]struct {
		origin string
		protos []string
	}{
		"no origin":      {"", []string{terminalSubprotocol, tok}},
		"cross origin":   {"https://evil.example", []string{terminalSubprotocol, tok}},
		"no csrf":        {f.srv.URL, []string{terminalSubprotocol}},
		"bad csrf":       {f.srv.URL, []string{terminalSubprotocol, terminalCSRFProtoPfx + "forged"}},
		"no subprotocol": {f.srv.URL, []string{tok}},
	}
	for name, tc := range cases {
		if _, code, err := f.dial(t, tc.origin, tc.protos...); err == nil || code != http.StatusForbidden {
			t.Errorf("%s: got %d %v", name, code, err)
		}
	}
	if len(f.audit.reasons()) != 0 {
		t.Errorf("rejected handshakes started sessions: %v", f.audit.reasons())
	}
}

func TestTerminalFixedArgvAndEnv(t *testing.T) {
	t.Setenv("MUNIBOT_TERMINAL_HOST_SECRET", "do-not-leak")
	t.Run("argv", func(t *testing.T) {
		f := newTermFixture(t, LoginCommand{Executable: "/bin/echo", Args: []string{"login", "--device"}}, time.Minute)
		f.owner()
		out, status := readAll(t, f.dialOK(t))
		if strings.TrimSpace(out) != "login --device" || status != websocket.StatusNormalClosure {
			t.Fatalf("out=%q status=%v", out, status)
		}
		f.waitIdle(t)
		if got := f.waitAudit(t, 2); len(got) != 2 || got[0] != "provider.login.start:started" || got[1] != "provider.login.end:exited" {
			t.Errorf("audit = %v", got)
		}
	})
	t.Run("env", func(t *testing.T) {
		f := newTermFixture(t, LoginCommand{Executable: "/usr/bin/env"}, time.Minute)
		f.owner()
		out, _ := readAll(t, f.dialOK(t))
		got := strings.Fields(out)
		want := []string{"HOME=" + f.home, "PATH=" + terminalDefaultPath, "TERM=xterm-256color", "LANG=C.UTF-8", "CLAUDE_CONFIG_DIR=" + f.home}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("env = %q, want %q", got, want)
		}
		if st, err := os.Stat(f.home); err != nil || st.Mode().Perm() != 0o700 {
			t.Errorf("home not created 0700: %v", err)
		}
	})
}

func TestTerminalEnvDerivedFromHome(t *testing.T) {
	term := NewTerminal(TerminalConfig{})
	env, err := term.terminalEnv(LoginCommand{Executable: "/bin/copilot", Home: "/h/a1", Provider: "copilot"})
	if err != nil || strings.Join(env, " ") != "HOME=/h/a1 PATH="+terminalDefaultPath+" TERM=xterm-256color LANG=C.UTF-8 COPILOT_HOME=/h/a1/.copilot" {
		t.Fatalf("env = %q, %v", env, err)
	}
	for _, c := range []LoginCommand{
		{Executable: "echo", Home: "/h", Provider: "claude"},
		{Executable: "/bin/echo", Home: "rel", Provider: "claude"},
		{Executable: "/bin/echo", Home: "/", Provider: "claude"},
		{Executable: "/bin/echo", Home: "/h", Provider: "unknown"},
	} {
		if _, err := term.terminalEnv(c); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%+v: err = %v", c, err)
		}
	}
}

func TestTerminalRefusesSymlinkedHome(t *testing.T) {
	f := newTermFixture(t, LoginCommand{Executable: "/bin/echo"}, time.Minute)
	f.owner()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(f.home), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, f.home); err != nil {
		t.Fatal(err)
	}
	if _, code, err := f.dial(t, f.srv.URL, terminalSubprotocol, terminalCSRFProtoPfx+f.token()); err == nil || code != http.StatusBadRequest {
		t.Fatalf("symlinked home: got %d %v", code, err)
	}
	// A symlinked intermediate component is refused too.
	if err := os.Remove(f.home); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Dir(f.home)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Dir(f.home)); err != nil {
		t.Fatal(err)
	}
	if _, code, err := f.dial(t, f.srv.URL, terminalSubprotocol, terminalCSRFProtoPfx+f.token()); err == nil || code != http.StatusBadRequest {
		t.Fatalf("symlinked parent: got %d %v", code, err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 || len(f.audit.reasons()) != 0 {
		t.Fatalf("session started or wrote outside root: %v %v", entries, f.audit.reasons())
	}
}

func TestTerminalRequiresHomeRoot(t *testing.T) {
	term := NewTerminal(TerminalConfig{})
	if err := term.prepareHome("/h/a1"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
	term.cfg.HomeRoot = t.TempDir()
	if err := term.prepareHome(filepath.Join(term.cfg.HomeRoot, "..", "x")); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("escape: err = %v", err)
	}
}

// stalledIO is a command that never reads its terminal: writes block until
// stop.
type stalledIO struct {
	stopped chan struct{}
	once    sync.Once
}

func (s *stalledIO) Read([]byte) (int, error)  { <-s.stopped; return 0, errors.New("closed") }
func (s *stalledIO) Write([]byte) (int, error) { <-s.stopped; return 0, errors.New("closed") }
func (s *stalledIO) resize(int, int) error     { return nil }
func (s *stalledIO) stop()                     { s.once.Do(func() { close(s.stopped) }) }

func TestTerminalInputDecoupledFromStalledPTY(t *testing.T) {
	term := NewTerminal(TerminalConfig{})
	reasons := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		reasons <- term.pump(r.Context(), conn, &stalledIO{stopped: make(chan struct{})}, nil)
	}))
	defer srv.Close()
	dial := func() *websocket.Conn {
		c, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// A disconnect is noticed while a PTY write is stalled.
	c := dial()
	if err := c.Write(ctx, websocket.MessageBinary, []byte("x")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	_ = c.CloseNow()
	select {
	case r := <-reasons:
		if r != "disconnected" {
			t.Errorf("reason = %q", r)
		}
	case <-ctx.Done():
		t.Fatal("disconnect not detected while PTY write stalled")
	}

	// Input beyond the bounded queue ends the session.
	c = dial()
	for i := 0; i < terminalInputQueue+8; i++ {
		if err := c.Write(ctx, websocket.MessageBinary, []byte("x")); err != nil {
			break
		}
	}
	_, status := readAll(t, c)
	if r := <-reasons; r != "input_overflow" || status != websocket.StatusPolicyViolation {
		t.Errorf("reason = %q status = %v", r, status)
	}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestTerminalKillsProcessGroupOnDisconnect(t *testing.T) {
	f := newTermFixture(t, LoginCommand{Executable: "/bin/sh", Args: []string{"-c", "sleep 300 & echo child=$!; wait"}}, time.Minute)
	f.owner()
	c := f.dialOK(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out string
	re := regexp.MustCompile(`child=(\d+)`)
	for !re.MatchString(out) {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v (out %q)", err, out)
		}
		out += string(data)
	}
	child, _ := strconv.Atoi(re.FindStringSubmatch(out)[1])
	leader := f.activePID()
	if leader == 0 || !alive(leader) || !alive(child) {
		t.Fatalf("leader=%d child=%d not running", leader, child)
	}

	if _, code, err := f.dial(t, f.srv.URL, terminalSubprotocol, terminalCSRFProtoPfx+f.token()); err == nil || code != http.StatusConflict {
		t.Errorf("second session: got %d %v", code, err)
	}

	_ = c.CloseNow()
	f.waitIdle(t)
	deadline := time.Now().Add(5 * time.Second)
	for alive(child) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(leader) || alive(child) {
		t.Fatalf("processes survived disconnect: leader=%v child=%v", alive(leader), alive(child))
	}
	if got := f.waitAudit(t, 2); len(got) != 2 || got[1] != "provider.login.end:disconnected" {
		t.Errorf("audit = %v", got)
	}
}

func TestTerminalSessionTimeout(t *testing.T) {
	f := newTermFixture(t, LoginCommand{Executable: "/bin/sleep", Args: []string{"300"}}, 300*time.Millisecond)
	f.owner()
	c := f.dialOK(t)
	pid := f.activePID()
	_, status := readAll(t, c)
	if status != websocket.StatusPolicyViolation {
		t.Errorf("close status = %v", status)
	}
	f.waitIdle(t)
	if alive(pid) {
		t.Error("process survived timeout")
	}
	if got := f.waitAudit(t, 2); len(got) != 2 || got[1] != "provider.login.end:timeout" {
		t.Errorf("audit = %v", got)
	}
}

func TestTerminalKillsSameGroupChildAfterLeaderExit(t *testing.T) {
	f := newTermFixture(t, LoginCommand{Executable: "/bin/sh", Args: []string{"-c", "trap '' HUP; sleep 60 & echo child=$!"}}, time.Minute)
	f.owner()
	out, status := readAll(t, f.dialOK(t))
	m := regexp.MustCompile(`child=(\d+)`).FindStringSubmatch(out)
	if m == nil || status != websocket.StatusNormalClosure {
		t.Fatalf("out=%q status=%v", out, status)
	}
	child, _ := strconv.Atoi(m[1])
	f.waitIdle(t)
	f.waitAudit(t, 2)
	deadline := time.Now().Add(5 * time.Second)
	for alive(child) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(child) {
		syscall.Kill(child, syscall.SIGKILL)
		t.Fatal("same-group child survived leader exit")
	}
}
