package codex

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/headless"
)

func TestNewRequiresPinnedVerifiedRelease(t *testing.T) {
	_, err := New(Config{Executable: "/synthetic/codex", CLIVersion: "0.171.0"})
	var got *workers.Error
	if !errors.As(err, &got) || got.Kind != workers.ErrConfigurationInvalid {
		t.Fatalf("New() error = %v, want pinned-version configuration error", err)
	}
}

func TestCapabilitiesRequireAuthAndExactVersionAndRemainUnverified(t *testing.T) {
	tests := []struct {
		name        string
		version     string
		loginOutput string
		loginStderr string
		loginErr    error
		wantErr     workers.ErrorKind
	}{
		{
			name:        "authenticated",
			version:     "codex-cli " + VerifiedCLIVersion,
			loginOutput: "Logged in using ChatGPT",
		},
		{
			name:        "authentication status on stderr",
			version:     "codex-cli " + VerifiedCLIVersion,
			loginStderr: "Logged in using ChatGPT",
		},
		{
			name:     "not authenticated",
			version:  "codex-cli " + VerifiedCLIVersion,
			loginErr: errors.New("synthetic login status failure"),
			wantErr:  workers.ErrAuthenticationRequired,
		},
		{
			name:        "stored API key login",
			version:     "codex-cli " + VerifiedCLIVersion,
			loginOutput: "Logged in using an API key - sk-***",
		},
		{
			name:        "stored API key login, newer wording",
			version:     "codex-cli " + VerifiedCLIVersion,
			loginOutput: "API key configured - ***",
		},
		{
			name:        "unrecognized login mode",
			version:     "codex-cli " + VerifiedCLIVersion,
			loginOutput: "Not logged in",
			wantErr:     workers.ErrAuthenticationRequired,
		},
		{
			name:        "unverified version",
			version:     "codex-cli 0.173.0",
			loginOutput: "Logged in using ChatGPT",
			wantErr:     workers.ErrTransportUnavailable,
		},
		{
			name:        "malformed version",
			version:     "Codex build unknown",
			loginOutput: "Logged in using ChatGPT",
			wantErr:     workers.ErrProviderUnavailable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			launcher := &fakeLauncher{
				version: tt.version, loginOutput: tt.loginOutput,
				loginStderr: tt.loginStderr, loginErr: tt.loginErr,
			}
			worker := newTestWorker(t, launcher, nil)
			caps, err := worker.Capabilities(context.Background())
			if tt.wantErr != "" {
				var got *workers.Error
				if !errors.As(err, &got) || got.Kind != tt.wantErr {
					t.Fatalf("Capabilities() error = %v, want %s", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Capabilities() error = %v", err)
			}
			if caps.Runtime.CLIVersion != VerifiedCLIVersion || caps.Authentication != workers.Supported {
				t.Fatalf("unexpected runtime/authentication: %+v", caps)
			}
			if !caps.Verification.At.IsZero() || caps.Verification.TestedRange != "" {
				t.Fatalf("un-smoked provider has verification metadata: %+v", caps.Verification)
			}
			if caps.Features[workers.FeaturePermissionPause] != workers.Unsupported {
				t.Fatalf("permission mediation = %q, want unsupported", caps.Features[workers.FeaturePermissionPause])
			}
			registry, err := workers.NewRegistry(workers.Registration{Transport: Transport, Worker: worker})
			if err != nil {
				t.Fatal(err)
			}
			_, err = registry.Select(context.Background(), workers.SelectionRequest{
				Provider: workers.ProviderCodex, Headless: Transport, CredentialRef: testCredential,
			})
			var selectionErr *workers.Error
			if !errors.As(err, &selectionErr) || selectionErr.Kind != workers.ErrTransportUnavailable {
				t.Fatalf("registry selection error = %v, want unverified transport", err)
			}

			launcher.mu.Lock()
			defer launcher.mu.Unlock()
			if len(launcher.requests) < 4 ||
				strings.Join(launcher.requests[0].Args, " ") != "--version" ||
				strings.Join(launcher.requests[1].Args, " ") != "login status" {
				t.Fatalf("probe calls = %+v, want version and auth probes for both checks", launcher.requests)
			}
		})
	}
}

func TestStartParsesCodexJSONLAndKeepsPromptOutOfArguments(t *testing.T) {
	launcher := &fakeLauncher{
		version:     "codex-cli " + VerifiedCLIVersion,
		loginOutput: "Logged in using ChatGPT",
		sessionOutput: strings.Join([]string{
			`{"type":"thread.started","thread_id":"thread-fixture"}`,
			`{"type":"item.completed","item":{"type":"agent_message","text":"fixture response"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":11,"output_tokens":7}}`,
			"",
		}, "\n"),
	}
	key := bytes.Repeat([]byte{0x2a}, 32)
	worker := newTestWorker(t, launcher, key)
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const prompt = "synthetic task prompt"
	session, err := worker.Start(context.Background(), workers.StartRequest{
		Provider: workers.ProviderCodex, Transport: Transport, WorkspaceID: "workspace",
		TaskID: "task", AttemptID: "attempt", WorkingDir: dir, Prompt: prompt,
		AcceptanceCriteria: []string{"synthetic acceptance condition"},
		CredentialRef:      testCredential, EnvAllowlist: []string{"CODEX_HOME"},
		Policy: workers.PolicyContext{Role: workers.RoleDelegated, ApprovalMode: workers.ApprovalNone},
	})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	var (
		messages int
		usage    int
		finished bool
	)
	for event := range session.Events() {
		switch event.Kind {
		case workers.EventAssistantMessage:
			messages++
			if event.Text != "fixture response" {
				t.Fatalf("assistant message = %q", event.Text)
			}
		case workers.EventUsage:
			usage++
			if event.Usage.Input == nil || *event.Usage.Input != 11 ||
				event.Usage.Output == nil || *event.Usage.Output != 7 ||
				event.Usage.Unit != "tokens" || event.Usage.Source != workers.SourceProvider {
				t.Fatalf("usage event = %+v", event.Usage)
			}
		case workers.EventSessionFinished:
			finished = event.Result != nil && event.Result.Outcome == workers.OutcomeSuccess
		}
	}
	if messages != 1 || usage != 1 || !finished {
		t.Fatalf("events: messages=%d usage=%d finished=%v", messages, usage, finished)
	}
	if session.ID() == "" || strings.Contains(string(session.ID()), "thread-fixture") {
		t.Fatalf("session ID should be sealed and opaque, got %q", session.ID())
	}
	launcher.mu.Lock()
	defer launcher.mu.Unlock()
	var run *workers.LaunchRequest
	for i := range launcher.requests {
		if len(launcher.requests[i].Args) > 0 && launcher.requests[i].Args[0] == "exec" {
			run = &launcher.requests[i]
		}
	}
	if run == nil {
		t.Fatal("Codex session process was not launched")
	}
	joined := strings.Join(run.Args, " ")
	for _, want := range []string{"exec", "--json", "--sandbox workspace-write", "-c", `approval_policy="never"`, "-"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("session arguments %q missing %q", joined, want)
		}
	}
	wantArgs := []string{"exec", "--json", "--sandbox", "workspace-write", "-c", `approval_policy="never"`, "-"}
	if !slices.Equal(run.Args, wantArgs) {
		t.Fatalf("session arguments = %#v, want %#v", run.Args, wantArgs)
	}
	if strings.Contains(joined, prompt) || strings.Contains(joined, "acceptance condition") {
		t.Fatalf("task content leaked into process arguments: %q", joined)
	}
	if got := launcher.sessionInput.String(); !strings.Contains(got, prompt) || !strings.Contains(got, "synthetic acceptance condition") {
		t.Fatalf("stdin missing prompt or acceptance criteria: %q", got)
	}
}

func TestResumeNeedsSessionKeyAndUsesNativeResume(t *testing.T) {
	launcher := &fakeLauncher{
		version:     "codex-cli " + VerifiedCLIVersion,
		loginOutput: "Logged in using ChatGPT",
	}
	withoutKey := newTestWorker(t, launcher, nil)
	caps, err := withoutKey.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if caps.Features[workers.FeatureResume] != workers.Unsupported {
		t.Fatalf("resume without key = %q, want unsupported", caps.Features[workers.FeatureResume])
	}
	key := bytes.Repeat([]byte{0x2a}, 32)
	withKey := newTestWorker(t, launcher, key)
	caps, err = withKey.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if caps.Features[workers.FeatureResume] != workers.Supported {
		t.Fatalf("resume with key = %q, want supported", caps.Features[workers.FeatureResume])
	}
	req := headlessRequest()
	req.Resume = &workers.SessionReference{ID: "native-thread"}
	cmd, err := buildCommand(req, "workspace-write")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cmd.Args, " ") != `exec --json --sandbox workspace-write -c approval_policy="never" resume native-thread -` {
		t.Fatalf("resume args = %q", cmd.Args)
	}
}

func TestAPIKeyEnvironmentCredentialsAreRejected(t *testing.T) {
	_, err := New(Config{
		Executable: "/synthetic/codex", CLIVersion: VerifiedCLIVersion,
		CredentialRef: testCredential,
		EnvAllowlist:  []string{"CODEX_HOME", "CODEX_API_KEY"},
	})
	var got *workers.Error
	if !errors.As(err, &got) || got.Kind != workers.ErrConfigurationInvalid {
		t.Fatalf("New() error = %v, want API key configuration rejection", err)
	}
}

func TestNewRequiresIsolatedCodexHome(t *testing.T) {
	_, err := New(Config{
		Executable: "/synthetic/codex", CLIVersion: VerifiedCLIVersion,
		CredentialRef: testCredential, EnvAllowlist: []string{"PATH"},
	})
	var got *workers.Error
	if !errors.As(err, &got) || got.Kind != workers.ErrConfigurationInvalid {
		t.Fatalf("New() error = %v, want CODEX_HOME requirement", err)
	}
}

func TestBuildCommandValidatesModelArgument(t *testing.T) {
	req := headlessRequest()
	req.Model = "gpt-6.1-codex"
	cmd, err := buildCommand(req, "workspace-write")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(cmd.Args, " "), "--model=gpt-6.1-codex") {
		t.Fatalf("model argument missing: %q", cmd.Args)
	}
	req.Model = "--dangerously-bypass-approvals-and-sandbox"
	if _, err := buildCommand(req, "workspace-write"); err == nil {
		t.Fatal("invalid model name was accepted")
	}
}

func TestConfiguredModelsRemainNonAuthoritativeWithoutLiveVerification(t *testing.T) {
	launcher := &fakeLauncher{
		version:     "codex-cli " + VerifiedCLIVersion,
		loginOutput: "Logged in using ChatGPT",
	}
	worker, err := New(Config{
		Executable: "/synthetic/codex", CLIVersion: VerifiedCLIVersion,
		CredentialRef: testCredential, Launcher: launcher,
		Models: []workers.ModelCapability{{ID: "gpt-6.1-codex", Aliases: []string{"codex-latest"}, Authoritative: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := workers.NewRegistry(workers.Registration{Transport: Transport, Worker: worker})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := worker.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(caps.Models) != 1 || caps.Models[0].Authoritative {
		t.Fatalf("configured model identity should remain non-authoritative: %+v", caps.Models)
	}
	_, err = registry.Select(context.Background(), workers.SelectionRequest{
		Provider: workers.ProviderCodex, Model: "codex-latest",
		Headless: Transport, CredentialRef: testCredential,
	})
	var selectionErr *workers.Error
	if !errors.As(err, &selectionErr) || selectionErr.Kind != workers.ErrTransportUnavailable {
		t.Fatalf("unverified Codex adapter selected: %v", err)
	}
}

func TestAttestedCodexIsSelectableByConfiguredModel(t *testing.T) {
	at := time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC)
	worker, err := New(Config{
		Executable: "/synthetic/codex", CLIVersion: VerifiedCLIVersion, CredentialRef: testCredential,
		Launcher:     &fakeLauncher{version: "codex-cli " + VerifiedCLIVersion, loginOutput: "Logged in using ChatGPT"},
		Models:       []workers.ModelCapability{{ID: "gpt-5.5"}},
		Verification: Verification{At: at, TestedRange: VerifiedCLIVersion},
	})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := workers.NewRegistry(workers.Registration{Transport: Transport, Worker: worker})
	if err != nil {
		t.Fatal(err)
	}
	sel, err := registry.Select(context.Background(), workers.SelectionRequest{
		Provider: workers.ProviderCodex, Model: "gpt-5.5", Headless: Transport, CredentialRef: testCredential,
	})
	if err != nil || sel.Model != "gpt-5.5" || !sel.Capabilities.Verification.At.Equal(at) {
		t.Fatalf("selection = %+v, %v", sel, err)
	}
}

func TestFailedTurnsUseDefaultClassification(t *testing.T) {
	tests := []struct {
		name string
		line string
		kind workers.ErrorKind
	}{
		{
			name: "quota",
			line: `{"type":"turn.failed","error":{"message":"quota exceeded"}}`,
			kind: workers.ErrQuotaExhausted,
		},
		{
			name: "rate limited",
			line: `{"type":"error","message":"HTTP 429 too many requests"}`,
			kind: workers.ErrRateLimited,
		},
		{
			name: "generic failure",
			line: `{"type":"turn.failed","error":{"message":"model execution failed"}}`,
			kind: workers.ErrSessionFailed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			launcher := &fakeLauncher{
				version: "codex-cli " + VerifiedCLIVersion, loginOutput: "Logged in using ChatGPT",
				sessionOutput: strings.Join([]string{
					`{"type":"thread.started","thread_id":"thread-fixture"}`, tt.line, "",
				}, "\n"),
			}
			worker := newTestWorker(t, launcher, nil)
			dir, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			session, err := worker.Start(context.Background(), workers.StartRequest{
				Provider: workers.ProviderCodex, Transport: Transport, WorkspaceID: "workspace",
				TaskID: "task", AttemptID: "attempt", WorkingDir: dir,
				Prompt: "synthetic task", EnvAllowlist: []string{"CODEX_HOME"},
				CredentialRef: testCredential,
				Policy:        workers.PolicyContext{Role: workers.RoleDelegated},
			})
			if err != nil {
				t.Fatal(err)
			}
			var got workers.ErrorKind
			for event := range session.Events() {
				if event.Kind == workers.EventSessionFinished && event.Result != nil && event.Result.Error != nil {
					got = event.Result.Error.Kind
				}
			}
			if got != tt.kind {
				t.Fatalf("terminal error kind = %q, want %q", got, tt.kind)
			}
		})
	}
}

func TestSmokeCodexSession(t *testing.T) {
	if os.Getenv("MUNIBOT_SMOKE") != "1" {
		t.Skip("set MUNIBOT_SMOKE=1 to run a real Codex CLI session")
	}
	executable := os.Getenv("CODEX_EXECUTABLE")
	if executable == "" {
		t.Fatal("CODEX_EXECUTABLE must name the pinned Codex CLI")
	}
	worker, err := New(Config{
		Executable: executable, CLIVersion: VerifiedCLIVersion,
		CredentialRef: "smoke-account",
	})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	session, err := worker.Start(ctx, workers.StartRequest{
		Provider: workers.ProviderCodex, Transport: Transport, WorkspaceID: "smoke-workspace",
		TaskID: "smoke-task", AttemptID: "smoke-attempt", WorkingDir: dir,
		Prompt:       "Reply exactly: MUNIBOT CODEX SMOKE OK. Do not inspect or modify files.",
		EnvAllowlist: []string{"CODEX_HOME"}, CredentialRef: "smoke-account",
		Policy: workers.PolicyContext{Role: workers.RoleDelegated},
	})
	if err != nil {
		t.Fatalf("Codex session smoke: %v", err)
	}
	var (
		answered  bool
		succeeded bool
	)
	for event := range session.Events() {
		if event.Kind == workers.EventAssistantMessage && strings.Contains(event.Text, "MUNIBOT CODEX SMOKE OK") {
			answered = true
		}
		if event.Kind == workers.EventSessionFinished && event.Result != nil {
			succeeded = event.Result.Outcome == workers.OutcomeSuccess
		}
	}
	if !answered || !succeeded {
		t.Fatalf("Codex smoke did not complete successfully: answered=%v succeeded=%v", answered, succeeded)
	}
}

const testCredential workers.CredentialRef = "test-account"

func newTestWorker(t *testing.T, launcher workers.Launcher, key []byte) workers.Worker {
	t.Helper()
	worker, err := New(Config{
		Executable: "/synthetic/codex", CLIVersion: VerifiedCLIVersion,
		CredentialRef: testCredential, Launcher: launcher, SessionIDKey: key,
	})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

func headlessRequest() headless.CommandRequest {
	return headless.CommandRequest{StartRequest: workers.StartRequest{Prompt: "synthetic prompt"}}
}

type fakeLauncher struct {
	mu            sync.Mutex
	version       string
	loginOutput   string
	loginStderr   string
	loginErr      error
	sessionOutput string
	// sessionGate, when set, holds session output until it is closed.
	sessionGate  chan struct{}
	requests     []workers.LaunchRequest
	sessionInput *captureStdin
}

func (l *fakeLauncher) Start(_ context.Context, req workers.LaunchRequest) (workers.Process, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	copyReq := req
	copyReq.Args = append([]string(nil), req.Args...)
	copyReq.EnvAllowlist = append([]string(nil), req.EnvAllowlist...)
	l.requests = append(l.requests, copyReq)
	var stdout string
	var stderr string
	var waitErr error
	switch strings.Join(req.Args, " ") {
	case "--version":
		stdout = l.version
	case "login status":
		stdout, stderr, waitErr = l.loginOutput, l.loginStderr, l.loginErr
	default:
		stdout = l.sessionOutput
		l.sessionInput = &captureStdin{}
		var out io.Reader = strings.NewReader(stdout)
		if l.sessionGate != nil {
			out = gatedReader{gate: l.sessionGate, r: out}
		}
		return &fakeProcess{
			stdin:  l.sessionInput,
			stdout: io.NopCloser(out),
			stderr: io.NopCloser(strings.NewReader(stderr)),
		}, nil
	}
	return &fakeProcess{
		stdin:   &captureStdin{},
		stdout:  io.NopCloser(strings.NewReader(stdout)),
		stderr:  io.NopCloser(strings.NewReader(stderr)),
		waitErr: waitErr,
	}, nil
}

type captureStdin struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *captureStdin) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *captureStdin) Close() error { return nil }
func (w *captureStdin) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

type fakeProcess struct {
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	stderr  io.ReadCloser
	waitErr error
}

func (p *fakeProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *fakeProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *fakeProcess) Stderr() io.ReadCloser { return p.stderr }
func (p *fakeProcess) Kill() error           { return nil }
func (p *fakeProcess) Wait() error           { return p.waitErr }

// envUnwrap checks that each launch runs the CLI through env(1) with the
// account's CODEX_HOME, then hands the plain CLI request to next.
type envUnwrap struct {
	t    *testing.T
	home string
	next workers.Launcher
}

func (l envUnwrap) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	if req.Executable != "/usr/bin/env" || len(req.Args) < 2 || req.Args[0] != "CODEX_HOME="+l.home || req.Args[1] != "/synthetic/codex" ||
		slices.Contains(req.EnvAllowlist, "CODEX_HOME") {
		l.t.Errorf("launch = %+v", req)
	}
	req.Executable, req.Args = req.Args[1], req.Args[2:]
	return l.next.Start(ctx, req)
}

func TestHomeSetsCodexHomeForProbesAndSessions(t *testing.T) {
	fake := &fakeLauncher{
		version: "codex-cli " + VerifiedCLIVersion, loginOutput: "Logged in using ChatGPT",
		sessionOutput: `{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}` + "\n",
	}
	worker, err := New(Config{
		Executable: "/synthetic/codex", CLIVersion: VerifiedCLIVersion, CredentialRef: testCredential,
		Home: "/accounts/codex-main", Launcher: envUnwrap{t: t, home: "/accounts/codex-main", next: fake},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Capabilities(context.Background()); err != nil {
		t.Fatalf("probe: %v", err)
	}
	dir := t.TempDir()
	// A session request that does not allowlist CODEX_HOME (serve sends none)
	// still runs with it.
	session, err := worker.Start(context.Background(), workers.StartRequest{
		Provider: workers.ProviderCodex, Transport: Transport, WorkspaceID: "workspace", TaskID: "task", AttemptID: "attempt",
		WorkingDir: dir, Prompt: "p", CredentialRef: testCredential,
		Policy: workers.PolicyContext{Role: workers.RoleDelegated, ApprovalMode: workers.ApprovalNone},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	for range session.Events() {
	}
	_ = session.Close()
	if len(fake.requests) < 3 {
		t.Fatalf("requests = %+v", fake.requests)
	}
	if _, err := New(Config{Executable: "/synthetic/codex", CLIVersion: VerifiedCLIVersion, CredentialRef: testCredential, Home: "rel"}); err == nil {
		t.Fatal("relative home accepted")
	}
}

func TestContainerSandboxRunsWithFullAccessInsideTheContainer(t *testing.T) {
	for _, tt := range []struct {
		container bool
		want      string
	}{{false, "workspace-write"}, {true, "danger-full-access"}} {
		launcher := &fakeLauncher{
			version: "codex-cli " + VerifiedCLIVersion, loginOutput: "Logged in using ChatGPT",
			sessionOutput: `{"type":"turn.completed"}` + "\n",
		}
		worker, err := New(Config{
			Executable: "/synthetic/codex", CLIVersion: VerifiedCLIVersion, CredentialRef: testCredential,
			Launcher: envUnwrap{t: t, home: "/run/munibot/credentials/codex", next: launcher}, Home: "/run/munibot/credentials/codex", ContainerSandbox: tt.container,
		})
		if err != nil {
			t.Fatal(err)
		}
		runSession(t, worker)
		run := launcher.lastExec(t)
		want := []string{"exec", "--json", "--sandbox", tt.want, "-c", `approval_policy="never"`, "-"}
		if !slices.Equal(run.Args, want) {
			t.Errorf("container=%v: args = %q, want %q", tt.container, run.Args, want)
		}
	}
}

func TestSessionLockSerializesSessionsButNotProbes(t *testing.T) {
	lock := NewAccountLock()
	gate := make(chan struct{})
	launcher := &fakeLauncher{
		version: "codex-cli " + VerifiedCLIVersion, loginOutput: "Logged in using ChatGPT",
		sessionOutput: `{"type":"turn.completed"}` + "\n", sessionGate: gate,
	}
	cfg := Config{
		Executable: "/synthetic/codex", CLIVersion: VerifiedCLIVersion, CredentialRef: testCredential,
		Launcher: envUnwrap{t: t, home: "/run/munibot/credentials/codex", next: launcher}, Home: "/run/munibot/credentials/codex", SessionLock: lock,
	}
	first, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	second, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan struct{})
	go func() { defer close(firstDone); runSession(t, first) }()
	waitFor(t, func() bool { return launcher.execCount() == 1 })

	// The second adapter can still probe, but its session waits.
	if _, err := second.Capabilities(context.Background()); err != nil {
		t.Fatalf("probe blocked by the session lock: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_, err = second.Start(ctx, sessionRequest(t))
	cancel()
	if err == nil || launcher.execCount() != 1 {
		t.Fatalf("second session started while the first held the lock: err=%v execs=%d", err, launcher.execCount())
	}

	close(gate)
	<-firstDone
	runSession(t, second)
	if launcher.execCount() != 2 {
		t.Fatalf("execs = %d, want 2", launcher.execCount())
	}
}

func sessionRequest(t *testing.T) workers.StartRequest {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return workers.StartRequest{
		Provider: workers.ProviderCodex, Transport: Transport, WorkspaceID: "workspace",
		TaskID: "task", AttemptID: "attempt", WorkingDir: dir, Prompt: "synthetic prompt",
		CredentialRef: testCredential,
		Policy:        workers.PolicyContext{Role: workers.RoleDelegated, ApprovalMode: workers.ApprovalNone},
	}
}

func runSession(t *testing.T, worker workers.Worker) {
	t.Helper()
	session, err := worker.Start(context.Background(), sessionRequest(t))
	if err != nil {
		t.Errorf("Start() error = %v", err)
		return
	}
	for range session.Events() {
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (l *fakeLauncher) execCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, r := range l.requests {
		if len(r.Args) > 0 && r.Args[0] == "exec" {
			n++
		}
	}
	return n
}

func (l *fakeLauncher) lastExec(t *testing.T) workers.LaunchRequest {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.requests) - 1; i >= 0; i-- {
		if len(l.requests[i].Args) > 0 && l.requests[i].Args[0] == "exec" {
			return l.requests[i]
		}
	}
	t.Fatal("no Codex session launched")
	return workers.LaunchRequest{}
}

type gatedReader struct {
	gate <-chan struct{}
	r    io.Reader
}

func (g gatedReader) Read(p []byte) (int, error) {
	<-g.gate
	return g.r.Read(p)
}
