package claude

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/headless"
)

const (
	testCredential workers.CredentialRef = "test-account"
	testConfigDir                        = "/synthetic/claude-home"
	loggedIn                             = `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","configDirectory":"/synthetic/claude-home"}`
)

func TestCapabilitiesProbe(t *testing.T) {
	tests := []struct {
		name, version, status string
		statusFails           bool
		wantErr               workers.ErrorKind
	}{
		{name: "authenticated", version: "2.1.318 (Claude Code)", status: loggedIn},
		{name: "logged out", version: "2.1.318 (Claude Code)", status: `{"loggedIn":false,"authMethod":"none"}`, statusFails: true, wantErr: workers.ErrAuthenticationRequired},
		{name: "wrong config dir", version: "2.1.318 (Claude Code)", status: `{"loggedIn":true,"authMethod":"claude.ai","configDirectory":"/home/host/.claude"}`, wantErr: workers.ErrAuthenticationRequired},
		{name: "no config dir reported", version: "2.1.318 (Claude Code)", status: `{"loggedIn":true,"authMethod":"claude.ai"}`, wantErr: workers.ErrAuthenticationRequired},
		{name: "status missing loggedIn", version: "2.1.318 (Claude Code)", status: `{}`, wantErr: workers.ErrAuthenticationRequired},
		{name: "status not json", version: "2.1.318 (Claude Code)", status: `oops`, wantErr: workers.ErrAuthenticationRequired},
		{name: "unpinned version", version: "2.1.999 (Claude Code)", status: loggedIn, wantErr: workers.ErrTransportUnavailable},
		{name: "garbage version", version: "not a version", status: loggedIn, wantErr: workers.ErrProviderUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := &fakeLauncher{version: tt.version, status: tt.status, statusFails: tt.statusFails}
			w := newTestWorker(t, l)
			caps, err := w.Capabilities(context.Background())
			if tt.wantErr != "" {
				var got *workers.Error
				if !errors.As(err, &got) || got.Kind != tt.wantErr {
					t.Fatalf("Capabilities() error = %v, want %s", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if caps.Authentication != workers.Supported || !caps.Verification.At.IsZero() {
				t.Fatalf("authentication/verification incomplete: %+v", caps)
			}
			if caps.Runtime.CLIVersion != "2.1.318" || caps.Features[workers.FeatureResume] != workers.Unsupported {
				t.Fatalf("runtime/resume = %+v / %v", caps.Runtime, caps.Features[workers.FeatureResume])
			}
			reg, err := workers.NewRegistry(workers.Registration{Transport: Transport, Worker: w})
			if err != nil {
				t.Fatal(err)
			}
			_, err = reg.Select(context.Background(), workers.SelectionRequest{
				Provider: workers.ProviderClaudeCode, Headless: Transport, CredentialRef: testCredential,
			})
			var got *workers.Error
			if !errors.As(err, &got) || got.Kind != workers.ErrTransportUnavailable {
				t.Fatalf("unverified Select() = %v, want transport unavailable", err)
			}
		})
	}
}

func TestVerifiedConfigIsSelectable(t *testing.T) {
	w, err := New(Config{
		Executable: "/synthetic/claude", CLIVersions: []string{"2.1.318"}, CredentialRef: testCredential,
		ConfigDir: testConfigDir, Launcher: &fakeLauncher{version: "2.1.318", status: loggedIn},
		Verification: Verification{At: time.Unix(1, 0), TestedRange: "2.1.318 smoke"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := workers.NewRegistry(workers.Registration{Transport: Transport, Worker: w})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Select(context.Background(), workers.SelectionRequest{
		Provider: workers.ProviderClaudeCode, Headless: Transport, CredentialRef: testCredential,
	}); err != nil {
		t.Fatalf("Select() = %v", err)
	}
}

func TestProcessesAreBoundToIsolatedConfigDir(t *testing.T) {
	l := &fakeLauncher{version: "2.1.318", status: loggedIn, session: `{"type":"result","subtype":"success","session_id":"s"}` + "\n"}
	w := newTestWorker(t, l)
	dir, _ := os.Getwd()
	req := startRequest(dir, "p")
	req.EnvAllowlist = []string{"PATH", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "HOME"}
	s, err := w.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	for range s.Events() {
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.requests) < 3 {
		t.Fatalf("launched %d processes", len(l.requests))
	}
	for _, r := range l.requests {
		if r.Executable != "/usr/bin/env" || r.Args[0] != "CLAUDE_CONFIG_DIR="+testConfigDir || r.Args[1] != "HOME="+testConfigDir || r.Args[2] != "/synthetic/claude" {
			t.Fatalf("not isolated: %s %v", r.Executable, r.Args)
		}
		for _, n := range r.EnvAllowlist {
			if credentialEnv(n) {
				t.Fatalf("credential env %q passed through", n)
			}
		}
	}
	last := strings.Join(l.requests[len(l.requests)-1].Args, " ")
	for _, f := range []string{"--setting-sources user", "--strict-mcp-config", `--mcp-config {"mcpServers":{}}`} {
		if !strings.Contains(last, f) {
			t.Fatalf("args %q missing %q", last, f)
		}
	}
}

func TestNewRejectsHostFallback(t *testing.T) {
	base := Config{Executable: "/synthetic/claude", CLIVersions: []string{"2.1.318"}, CredentialRef: testCredential, ConfigDir: testConfigDir}
	for name, mutate := range map[string]func(*Config){
		"no config dir":       func(c *Config) { c.ConfigDir = "" },
		"relative config dir": func(c *Config) { c.ConfigDir = "rel" },
		"api key env":         func(c *Config) { c.EnvAllowlist = []string{"ANTHROPIC_API_KEY"} },
		"oauth env":           func(c *Config) { c.EnvAllowlist = []string{"CLAUDE_CODE_OAUTH_TOKEN"} },
		"home env":            func(c *Config) { c.EnvAllowlist = []string{"HOME"} },
	} {
		cfg := base
		mutate(&cfg)
		if _, err := New(cfg); err == nil {
			t.Fatalf("%s: New() accepted unsafe config", name)
		}
	}
}

func TestResultErrorsArrayAndRealShape(t *testing.T) {
	line := `{"type":"result","subtype":"error_during_execution","duration_ms":812,"duration_api_ms":0,"is_error":true,"num_turns":1,"stop_reason":null,"session_id":"0b0e6b9c-1111-4222-8333-444455556666","total_cost_usd":0,"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0,"server_tool_use":{"web_search_requests":0}},"modelUsage":{},"permission_denials":[],"errors":["Rate limit reached: too many requests"],"uuid":"a1b2c3d4-0000-4000-8000-000000000001"}`
	items, err := newParser().Parse([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	fin := items[len(items)-1]
	if fin.SessionID == "" || fin.Finish == nil || fin.Finish.Error == nil || fin.Finish.Error.Kind != workers.ErrRateLimited || fin.Finish.Error.ProviderCode != "error_during_execution" {
		t.Fatalf("finish = %+v", fin.Finish)
	}
}

func TestStartMapsStreamJSONAndKeepsPromptOutOfArgs(t *testing.T) {
	l := &fakeLauncher{version: "2.1.318 (Claude Code)", status: loggedIn, session: strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"sess-1","tools":["Read"]}`,
		`{"type":"assistant","session_id":"sess-1","message":{"content":[{"type":"text","text":"fixture reply"},{"type":"tool_use","name":"Edit","input":{"file_path":"secret"}}]}}`,
		`{"type":"assistant","session_id":"sess-1","parent_tool_use_id":"t1","message":{"content":[{"type":"text","text":"subagent chatter"}]}}`,
		`{"type":"rate_limit_event","session_id":"sess-1","rate_limit_info":{"status":"allowed"}}`,
		`{"type":"result","subtype":"success","is_error":false,"session_id":"sess-1","result":"done","total_cost_usd":0.0123,"usage":{"input_tokens":10,"output_tokens":0}}`,
		"",
	}, "\n")}
	w := newTestWorker(t, l)
	dir, _ := os.Getwd()
	const prompt = "synthetic prompt"
	s, err := w.Start(context.Background(), startRequest(dir, prompt))
	if err != nil {
		t.Fatal(err)
	}
	var kinds []workers.EventKind
	var usage *workers.Usage
	for ev := range s.Events() {
		kinds = append(kinds, ev.Kind)
		if ev.Kind == workers.EventAssistantMessage && ev.Text != "fixture reply" {
			t.Fatalf("unexpected message %q", ev.Text)
		}
		if ev.Kind == workers.EventToolActivity && (ev.Tool.Name != "Edit" || ev.Tool.Summary != "") {
			t.Fatalf("tool = %+v", ev.Tool)
		}
		if ev.Kind == workers.EventUsage {
			usage = ev.Usage
		}
	}
	want := []workers.EventKind{workers.EventSessionStarted, workers.EventAssistantMessage, workers.EventToolActivity, workers.EventUsage, workers.EventSessionFinished}
	if !equalKinds(kinds, want) {
		t.Fatalf("events = %v, want %v", kinds, want)
	}
	if usage == nil || *usage.Input != 10 || *usage.Output != 0 || *usage.Cost != "0.0123" || usage.Source != workers.SourceEstimate {
		t.Fatalf("usage = %+v", usage)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	run := l.requests[len(l.requests)-1]
	joined := strings.Join(run.Args, " ")
	for _, flag := range []string{"-p", "--output-format stream-json", "--verbose", "--permission-mode acceptEdits", "--permission-prompts none", "--allowedTools Read,Edit,Write,Glob,Grep"} {
		if !strings.Contains(joined, flag) {
			t.Fatalf("args %q missing %q", joined, flag)
		}
	}
	if strings.Contains(joined, prompt) || strings.Contains(joined, "bypassPermissions") || strings.Contains(joined, "dangerously") {
		t.Fatalf("unsafe args: %q", joined)
	}
	if got := l.stdin[len(l.stdin)-1].String(); !strings.Contains(got, prompt) || !strings.Contains(got, "- criterion") {
		t.Fatalf("stdin = %q", got)
	}
}

func TestResultClassification(t *testing.T) {
	tests := []struct {
		line    string
		outcome workers.Outcome
		kind    workers.ErrorKind
	}{
		{`{"type":"result","subtype":"error_max_turns","is_error":false,"session_id":"s"}`, workers.OutcomeIncomplete, ""},
		{`{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"s"}`, workers.OutcomeFailed, workers.ErrSessionFailed},
		{`{"type":"result","subtype":"success","is_error":true,"result":"Not logged in · Please run /login","session_id":"s"}`, workers.OutcomeFailed, workers.ErrAuthenticationRequired},
		{`{"type":"result","subtype":"success","is_error":true,"api_error_status":429,"result":"x","session_id":"s"}`, workers.OutcomeFailed, workers.ErrRateLimited},
	}
	for _, tt := range tests {
		items, err := newParser().Parse([]byte(tt.line))
		if err != nil {
			t.Fatal(err)
		}
		fin := items[len(items)-1].Finish
		if fin == nil || fin.Outcome != tt.outcome {
			t.Fatalf("%s: finish = %+v", tt.line, fin)
		}
		if tt.kind != "" && (fin.Error == nil || fin.Error.Kind != tt.kind) {
			t.Fatalf("%s: error = %+v", tt.line, fin.Error)
		}
		if tt.kind == "" && fin.Error != nil {
			t.Fatalf("%s: unexpected error %v", tt.line, fin.Error)
		}
	}
	if _, err := newParser().Parse([]byte("not json")); err == nil {
		t.Fatal("non-JSON line accepted")
	}
}

func TestRateLimitEvents(t *testing.T) {
	items, err := newParser().Parse([]byte(`{"type":"rate_limit_event","session_id":"s","rate_limit_info":{"status":"rejected","resetsAt":1800000000}}`))
	if err != nil || len(items) != 1 || items[0].Event.Kind != workers.EventRateLimited || items[0].Event.Limit.ResetAt == nil {
		t.Fatalf("items = %+v err = %v", items, err)
	}
	items, err = newParser().Parse([]byte(`{"type":"system","subtype":"api_retry","error":"rate_limit","retry_delay_ms":2000,"session_id":"s"}`))
	if err != nil || len(items) != 1 || items[0].Event.Limit.RetryAfter == nil {
		t.Fatalf("items = %+v err = %v", items, err)
	}
}

func TestBuildCommandResumeAndValidation(t *testing.T) {
	build := commandBuilder(nil)
	cmd, err := build(headless.CommandRequest{
		StartRequest: workers.StartRequest{Prompt: "go", Model: "sonnet"},
		Resume:       &workers.SessionReference{ID: "native-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(cmd.Args, " ")
	if !strings.Contains(joined, "--resume native-1") || !strings.Contains(joined, "--model sonnet") || strings.Contains(joined, "--allowedTools") {
		t.Fatalf("args = %q", joined)
	}
	for _, req := range []headless.CommandRequest{
		{StartRequest: workers.StartRequest{Prompt: "  "}},
		{StartRequest: workers.StartRequest{Prompt: "x", Model: "--evil"}},
		{StartRequest: workers.StartRequest{Prompt: "x"}, Resume: &workers.SessionReference{ID: "--evil"}},
	} {
		if _, err := build(req); err == nil {
			t.Fatalf("expected error for %+v", req)
		}
	}
}

func TestNewRequiresPinnedVersion(t *testing.T) {
	_, err := New(Config{Executable: "/synthetic/claude", CredentialRef: testCredential})
	var got *workers.Error
	if !errors.As(err, &got) || got.Kind != workers.ErrConfigurationInvalid {
		t.Fatalf("New() error = %v", err)
	}
}

// TestSmokeLiveCLI runs the real CLI. It needs MUNIBOT_SMOKE=1,
// MUNIBOT_CLAUDE_BIN and MUNIBOT_CLAUDE_VERSION, plus a logged-in account in
// the environment's CLAUDE_CONFIG_DIR.
func TestSmokeLiveCLI(t *testing.T) {
	if os.Getenv("MUNIBOT_SMOKE") != "1" {
		t.Skip("set MUNIBOT_SMOKE=1 to run live provider checks")
	}
	bin, version := os.Getenv("MUNIBOT_CLAUDE_BIN"), os.Getenv("MUNIBOT_CLAUDE_VERSION")
	if bin == "" || version == "" {
		t.Skip("set MUNIBOT_CLAUDE_BIN and MUNIBOT_CLAUDE_VERSION")
	}
	if _, err := exec.LookPath(bin); err != nil {
		t.Skipf("claude binary unavailable: %v", err)
	}
	w, err := New(Config{Executable: bin, CLIVersions: []string{version}, CredentialRef: testCredential, ConfigDir: os.Getenv("CLAUDE_CONFIG_DIR")})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := w.Capabilities(ctx); err != nil {
		t.Fatalf("Capabilities() = %v", err)
	}
	dir := t.TempDir()
	s, err := w.Start(ctx, startRequest(dir, "Reply with the single word ok. Do not use any tools."))
	if err != nil {
		t.Fatal(err)
	}
	var last workers.Event
	for ev := range s.Events() {
		last = ev
	}
	if last.Kind != workers.EventSessionFinished {
		t.Fatalf("last event = %v", last.Kind)
	}
}

func startRequest(dir, prompt string) workers.StartRequest {
	return workers.StartRequest{
		Provider: workers.ProviderClaudeCode, Transport: Transport, WorkspaceID: "workspace",
		TaskID: "task", AttemptID: "attempt", WorkingDir: dir, Prompt: prompt,
		AcceptanceCriteria: []string{"criterion"}, CredentialRef: testCredential,
		EnvAllowlist: DefaultEnvAllowlist,
		Policy:       workers.PolicyContext{Role: workers.RoleDelegated, ApprovalMode: workers.ApprovalNone},
	}
}

func equalKinds(a, b []workers.EventKind) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func newTestWorker(t *testing.T, l workers.Launcher) workers.Worker {
	t.Helper()
	w, err := New(Config{
		Executable: "/synthetic/claude", CLIVersions: []string{"2.1.318"},
		CredentialRef: testCredential, ConfigDir: testConfigDir, Launcher: l,
	})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

type fakeLauncher struct {
	mu          sync.Mutex
	version     string
	status      string
	statusFails bool
	session     string
	requests    []workers.LaunchRequest
	stdin       []*captureStdin
}

func (l *fakeLauncher) Start(_ context.Context, req workers.LaunchRequest) (workers.Process, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = append(l.requests, req)
	var out string
	var waitErr error
	switch strings.Join(req.Args[3:], " ") {
	case "--version":
		out = l.version
	case "auth status --json":
		out = l.status
		if l.statusFails {
			waitErr = errors.New("exit status 1")
		}
	default:
		out = l.session
	}
	in := &captureStdin{written: make(chan struct{})}
	l.stdin = append(l.stdin, in)
	var stdout io.ReadCloser = io.NopCloser(strings.NewReader(out))
	if out == l.session {
		// Like the real CLI, emit nothing until the prompt has been delivered.
		stdout = &gatedReader{ReadCloser: stdout, gate: in.written}
	}
	return &fakeProcess{stdin: in, stdout: stdout, waitErr: waitErr}, nil
}

type captureStdin struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	written chan struct{}
	once    sync.Once
}

type gatedReader struct {
	io.ReadCloser
	gate <-chan struct{}
}

func (g *gatedReader) Read(p []byte) (int, error) {
	select {
	case <-g.gate:
	case <-time.After(5 * time.Second):
		return 0, errors.New("prompt was never written to stdin")
	}
	return g.ReadCloser.Read(p)
}

func (w *captureStdin) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	defer w.once.Do(func() { close(w.written) })
	return w.buf.Write(p)
}
func (w *captureStdin) Close() error { return nil }
func (w *captureStdin) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

type fakeProcess struct {
	stdin   *captureStdin
	stdout  io.ReadCloser
	waitErr error
}

func (p *fakeProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *fakeProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *fakeProcess) Stderr() io.ReadCloser { return io.NopCloser(bytes.NewReader(nil)) }
func (p *fakeProcess) Kill() error           { return nil }
func (p *fakeProcess) Wait() error           { return p.waitErr }
