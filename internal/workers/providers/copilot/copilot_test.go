package copilot

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
	"github.com/muniperez/munibot/internal/workers/acp/acptest"
)

const testRef workers.CredentialRef = "test-account"

// versionLauncher answers `version` with canned output and sends everything
// else to the fake ACP peer.
type versionLauncher struct {
	peer    *acptest.Peer
	version string
	mu      sync.Mutex
	probes  []workers.LaunchRequest
	raw     []workers.LaunchRequest
}

func (l *versionLauncher) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	l.mu.Lock()
	l.raw = append(l.raw, req)
	l.mu.Unlock()
	// Unwrap the isolated env command.
	if req.Executable == envBinary && len(req.Args) >= 4 {
		req.Executable = req.Args[3]
		req.Args = req.Args[4:]
	}
	if len(req.Args) == 1 && req.Args[0] == "version" {
		l.mu.Lock()
		l.probes = append(l.probes, req)
		l.mu.Unlock()
		return &textProcess{out: l.version}, nil
	}
	return l.peer.Start(ctx, req)
}

type textProcess struct{ out string }

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func (p *textProcess) Stdin() io.WriteCloser { return nopWriteCloser{io.Discard} }
func (p *textProcess) Stdout() io.ReadCloser { return io.NopCloser(bytes.NewReader([]byte(p.out))) }
func (p *textProcess) Stderr() io.ReadCloser { return io.NopCloser(bytes.NewReader(nil)) }
func (p *textProcess) Kill() error           { return nil }
func (p *textProcess) Wait() error           { return nil }

func newWorker(t *testing.T, version string, verify AccountVerifier) (workers.Worker, *versionLauncher) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	l := &versionLauncher{peer: acptest.New(acptest.Options{AgentVersion: "1.0.117"}), version: version}
	w, err := New(Config{
		Executable: "/synthetic/copilot", CredentialRef: testRef, VerifyAccount: verify,
		SessionIDKey: []byte("synthetic-session-id-key-32-bytes!"),
		Models:       []workers.ModelCapability{{ID: "gpt-5.6-sol", Authoritative: true}},
		Home:         "/synthetic/accounts/a1", ProbeDir: dir, Launcher: l, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	return w, l
}

func signedIn(context.Context, workers.CredentialRef) (bool, error) { return true, nil }

func TestCapabilities(t *testing.T) {
	tests := []struct {
		name      string
		version   string
		verify    AccountVerifier
		wantErr   workers.ErrorKind
		wantAuth  workers.Support
		wantTrans workers.Support
	}{
		{name: "verified and signed in", version: "GitHub Copilot CLI 1.0.117.\nRun 'copilot update'", verify: signedIn, wantAuth: workers.Supported, wantTrans: workers.Supported},
		{name: "unpinned version is unverified", version: "GitHub Copilot CLI 9.9.9", verify: signedIn, wantAuth: workers.Supported, wantTrans: workers.Unknown},
		{name: "no verifier fails closed", version: "GitHub Copilot CLI 1.0.117", wantAuth: workers.Unknown, wantTrans: workers.Supported},
		{name: "signed out", version: "GitHub Copilot CLI 1.0.117", verify: func(context.Context, workers.CredentialRef) (bool, error) { return false, nil }, wantErr: workers.ErrAuthenticationRequired},
		{name: "verifier error", version: "GitHub Copilot CLI 1.0.117", verify: func(context.Context, workers.CredentialRef) (bool, error) { return false, errors.New("boom") }, wantErr: workers.ErrAuthenticationRequired},
		{name: "garbled version", version: "not copilot", verify: signedIn, wantErr: workers.ErrProviderUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, _ := newWorker(t, tt.version, tt.verify)
			caps, err := w.Capabilities(context.Background())
			if tt.wantErr != "" {
				var got *workers.Error
				if !errors.As(err, &got) || got.Kind != tt.wantErr {
					t.Fatalf("error = %v, want %s", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if caps.Authentication != tt.wantAuth {
				t.Errorf("authentication = %q, want %q", caps.Authentication, tt.wantAuth)
			}
			if caps.Transports[workers.ACP] != tt.wantTrans {
				t.Errorf("ACP transport = %q, want %q", caps.Transports[workers.ACP], tt.wantTrans)
			}
		})
	}
}

func TestRegistrySelectsVerifiedWorker(t *testing.T) {
	w, _ := newWorker(t, "GitHub Copilot CLI 1.0.117", signedIn)
	reg, err := workers.NewRegistry(workers.Registration{Transport: workers.ACP, Worker: w})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Select(context.Background(), workers.SelectionRequest{
		Provider: workers.ProviderCopilot, CredentialRef: testRef,
	}); err != nil {
		t.Fatalf("Select() error = %v", err)
	}
}

func TestStartLaunchesACPWithModelAndNoSecrets(t *testing.T) {
	w, l := newWorker(t, "GitHub Copilot CLI 1.0.117", signedIn)
	dir, _ := os.Getwd()
	s, err := w.Start(context.Background(), workers.StartRequest{
		Provider: workers.ProviderCopilot, Transport: workers.ACP, Model: "gpt-5.6-sol",
		WorkspaceID: "workspace", TaskID: "task", AttemptID: "attempt", WorkingDir: dir,
		Prompt: "synthetic prompt", CredentialRef: testRef,
		EnvAllowlist: []string{"COPILOT_GITHUB_TOKEN"},
		Policy:       workers.PolicyContext{Role: workers.RoleDelegated, ApprovalMode: workers.ApprovalNone},
	})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	for range s.Events() {
	}
	_ = s.Close()
	var found bool
	for _, launch := range l.peer.Launches() {
		got := strings.Join(launch.Args, " ")
		if got == "--acp --stdio --no-auto-update --model gpt-5.6-sol" {
			found = true
		}
		if strings.Contains(got, "synthetic prompt") {
			t.Errorf("prompt leaked into args: %q", got)
		}
	}
	if !found {
		t.Fatalf("no ACP launch with model flag: %+v", l.peer.Launches())
	}
}

func TestRequestArgs(t *testing.T) {
	for model, want := range map[string]string{"": "", "auto": "", "claude-sonnet-5.5": "--model claude-sonnet-5.5"} {
		got, err := requestArgs(workers.StartRequest{Model: model})
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("requestArgs(%q) = %v, %v; want %q", model, got, err, want)
		}
	}
	for _, bad := range []string{"--allow-all", "-m", "a b", "x\ny"} {
		if _, err := requestArgs(workers.StartRequest{Model: bad}); err == nil {
			t.Errorf("requestArgs(%q) accepted", bad)
		}
	}
}

func TestLaunchesAreIsolatedFromHostHomeAndTokens(t *testing.T) {
	w, l := newWorker(t, "GitHub Copilot CLI 1.0.117", signedIn)
	dir, _ := os.Getwd()
	s, err := w.Start(context.Background(), workers.StartRequest{
		Provider: workers.ProviderCopilot, Transport: workers.ACP, WorkspaceID: "w", TaskID: "t",
		AttemptID: "a", WorkingDir: dir, Prompt: "p", CredentialRef: testRef,
		EnvAllowlist: []string{"GH_TOKEN", "GITHUB_TOKEN", "COPILOT_GITHUB_TOKEN", "HOME", "COPILOT_HOME", "LANG"},
		Policy:       workers.PolicyContext{Role: workers.RoleDelegated, ApprovalMode: workers.ApprovalNone},
	})
	if err != nil {
		t.Fatal(err)
	}
	for range s.Events() {
	}
	_ = s.Close()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.raw) < 2 {
		t.Fatalf("launches = %d", len(l.raw))
	}
	for _, r := range l.raw {
		if r.Executable != envBinary || r.Args[0] != "HOME=/synthetic/accounts/a1" ||
			r.Args[1] != "COPILOT_HOME=/synthetic/accounts/a1/.copilot" || r.Args[3] != "/synthetic/copilot" {
			t.Errorf("launch not isolated: %+v", r)
		}
		for _, name := range r.EnvAllowlist {
			switch name {
			case "PATH", "LANG":
			default:
				t.Errorf("inherited %s", name)
			}
		}
	}
}

func TestPromptVerifierUsesIsolatedCopilotAccount(t *testing.T) {
	for _, tt := range []struct {
		name          string
		reply         string
		authenticated bool
	}{
		{"signed in", `echo 'MUNIBOT_AUTH_OK'`, true},
		{"tolerant reply", "printf ' \"MUNIBOT_AUTH_OK\".\\n\\n'", true},
		{"symbol before token is not a match", `echo '🚫 MUNIBOT_AUTH_OK'`, false},
		{"lowercase matches", `echo munibot_auth_ok`, true},
		{"signed out", `echo 'Run copilot login'`, false},
		{"failed command cannot authenticate", `echo 'MUNIBOT_AUTH_OK'; exit 1`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			exe := filepath.Join(home, "copilot")
			t.Setenv("GH_TOKEN", "synthetic-daemon-token")
			t.Setenv("GITHUB_TOKEN", "synthetic-daemon-token")
			t.Setenv("COPILOT_GITHUB_TOKEN", "synthetic-daemon-token")
			script := `#!/bin/sh
if [ "$1" = version ]; then echo 'GitHub Copilot CLI 1.0.117'; exit; fi
[ "$PWD" -ef "$HOME" ] && [ "$COPILOT_HOME" = "$HOME/.copilot" ] || exit 2
[ -z "$GH_TOKEN$GITHUB_TOKEN$COPILOT_GITHUB_TOKEN" ] || exit 3
case "$*" in *"--deny-tool=shell --deny-tool=write --deny-tool=read --deny-tool=url --deny-tool=memory --silent --prompt "*) ;; *) exit 4;; esac
case "$*" in *'--deny-tool=*'*) exit 5;; esac
` + tt.reply + "\n"
			if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			cfg, err := ACPConfig(Config{Executable: exe, Home: home, CredentialRef: testRef, ProbeDir: home, VerifyWithPrompt: true})
			if err != nil {
				t.Fatal(err)
			}
			res, err := cfg.Probe(t.Context(), acp.ProbeInput{CredentialRef: testRef, WorkingDir: home})
			if tt.authenticated {
				if err != nil || res.Authentication != workers.Supported || res.CredentialRef != testRef {
					t.Fatalf("verification = %+v, %v", res, err)
				}
			} else if tt.reply != "" && tt.name != "failed command cannot authenticate" {
				if err != nil || res.Authentication != workers.Unknown {
					t.Fatalf("mismatch must be unknown, not rejected: %+v, %v", res, err)
				}
			} else if !errors.Is(err, workers.ErrAuthenticationRequired) {
				t.Fatalf("unverified account: %+v, %v", res, err)
			}
		})
	}
}

func TestCredentialDirSeedsWritableHome(t *testing.T) {
	root := t.TempDir()
	home, creds := filepath.Join(root, "home"), filepath.Join(root, "creds")
	for _, d := range []string{home, filepath.Join(creds, ".copilot")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(creds, ".copilot", "config.json"), []byte("synthetic-login"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(creds, ".copilot"), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(creds, ".copilot"), 0o700) })
	exe := filepath.Join(root, "copilot")
	script := `#!/bin/sh
[ "$HOME" = "` + home + `" ] && [ "$COPILOT_HOME" = "$HOME/.copilot" ] || exit 2
[ "$(cat "$COPILOT_HOME/config.json")" = synthetic-login ] || exit 3
[ ! -e "$COPILOT_HOME/settings.json" ] || exit 4
touch "$COPILOT_HOME/state" || exit 5
if [ "$1" = version ]; then echo 'GitHub Copilot CLI 1.0.117'; exit; fi
echo MUNIBOT_AUTH_OK
`
	if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, err := ACPConfig(Config{Executable: exe, Home: home, CredentialDir: creds, CredentialRef: testRef, ProbeDir: home, VerifyWithPrompt: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := cfg.Probe(t.Context(), acp.ProbeInput{CredentialRef: testRef, WorkingDir: home})
	if err != nil || res.Authentication != workers.Supported || res.CLIVersion != "1.0.117" {
		t.Fatalf("probe = %+v, %v", res, err)
	}
	if _, err := ACPConfig(Config{Executable: exe, Home: home, CredentialDir: home, CredentialRef: testRef}); err == nil {
		t.Fatal("credential dir equal to home accepted")
	}
	if _, err := ACPConfig(Config{Executable: exe, Home: home, CredentialDir: "relative", CredentialRef: testRef}); err == nil {
		t.Fatal("relative credential dir accepted")
	}
}

func TestPositiveAuthProbeIsCachedUntilTTLOrAuthError(t *testing.T) {
	home := t.TempDir()
	exe := filepath.Join(home, "copilot")
	counter := filepath.Join(home, "count")
	script := `#!/bin/sh
if [ "$1" = version ]; then echo 'GitHub Copilot CLI 1.0.117'; exit; fi
echo x >> ` + counter + `
echo MUNIBOT_AUTH_OK
`
	if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	cfg, err := ACPConfig(Config{Executable: exe, Home: home, CredentialRef: testRef, ProbeDir: home,
		VerifyWithPrompt: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	prompts := func() int {
		b, _ := os.ReadFile(counter)
		return len(b) / 2
	}
	probe := func() {
		t.Helper()
		res, err := cfg.Probe(t.Context(), acp.ProbeInput{CredentialRef: testRef, WorkingDir: home})
		if err != nil || res.Authentication != workers.Supported {
			t.Fatalf("probe = %+v, %v", res, err)
		}
	}
	probe()
	probe()
	if prompts() != 1 {
		t.Fatalf("live prompts = %d, want 1 (cached)", prompts())
	}
	now = now.Add(acp.DefaultAuthCacheTTL)
	probe()
	if prompts() != 2 {
		t.Fatalf("live prompts after TTL = %d, want 2", prompts())
	}
	cfg.AuthCache.Invalidate(cfg.AuthAccount)
	probe()
	if prompts() != 3 {
		t.Fatalf("live prompts after invalidation = %d, want 3", prompts())
	}
}
func TestPassTokenIsOptInAndHomeIsRequired(t *testing.T) {
	c, err := ACPConfig(Config{Executable: "/x/copilot", Home: "/a/home", PassToken: true})
	if err != nil || strings.Join(c.EnvAllowlist, ",") != "PATH,COPILOT_GITHUB_TOKEN" {
		t.Fatalf("allowlist = %v, %v", c.EnvAllowlist, err)
	}
	for _, home := range []string{"", "relative", "/"} {
		if _, err := ACPConfig(Config{Executable: "/x/copilot", Home: home}); err == nil {
			t.Errorf("home %q accepted", home)
		}
	}
}
