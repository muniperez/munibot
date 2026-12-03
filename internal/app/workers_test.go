package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/sandbox/docker"
	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/providers/claude"
)

func TestAccountWorkersCarryAttestedVerification(t *testing.T) {
	home := t.TempDir()
	cfg := config.Workers{Attestations: []config.Attestation{
		{Provider: "gemini", Version: "0.9.0", Account: "g", Transport: "acp", VerifiedAt: "2026-02-03", Claims: []string{"auth"}},
		{Provider: "claude", Version: "2.1.0", Account: "c", Transport: "acp", VerifiedAt: "2026-02-03", Claims: []string{"auth"}},
	}}
	gem := config.Account{ID: "g", Provider: "gemini", Version: "0.9.0", HomeDir: home}
	at := attestedAt(cfg, gem)
	if at.IsZero() {
		t.Fatal("gemini attestation not found")
	}
	// Claude registers its headless transport, so an ACP attestation does
	// not verify it.
	if !attestedAt(cfg, config.Account{ID: "c", Provider: "claude", Version: "2.1.0"}).IsZero() {
		t.Fatal("attestation for another transport accepted")
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := (accountWorker{Account: gem, executable: "/bin/gemini", home: home, verifiedAt: at}).build(nil, log); err != nil {
		t.Fatalf("attested gemini: %v", err)
	}
	if _, err := (accountWorker{Account: gem, executable: "/bin/gemini", home: home}).build(nil, log); err == nil {
		t.Fatal("unattested gemini built")
	}
	cl := config.Account{ID: "c", Provider: "claude", Version: "2.1.0"}
	// A stub CLI answers the probe, so the descriptor shows the verification.
	exe := filepath.Join(t.TempDir(), "claude")
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo '2.1.0 (Claude Code)'; else echo '{\"loggedIn\":true,\"authMethod\":\"oauth\",\"configDirectory\":\"'\"$CLAUDE_CONFIG_DIR\"'\"}'; fi\n"
	if err := os.WriteFile(exe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := (accountWorker{Account: cl, executable: exe, home: home, verifiedAt: at}).build(nil, log)
	if err != nil {
		t.Fatal(err)
	}
	caps, err := w.Capabilities(context.Background())
	if err != nil || !caps.Verification.At.Equal(at) || caps.Verification.TestedRange != "2.1.0" {
		t.Fatalf("claude verification = %+v, %v", caps.Verification, err)
	}
}

// A configured route's model selects a real Claude Code registration: the
// account's route models are its capabilities.
func TestRouteModelSelectsClaudeRegistration(t *testing.T) {
	home := t.TempDir()
	exe := filepath.Join(t.TempDir(), "claude")
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo '2.1.0 (Claude Code)'; else echo '{\"loggedIn\":true,\"authMethod\":\"oauth\",\"configDirectory\":\"'\"$CLAUDE_CONFIG_DIR\"'\"}'; fi\n"
	if err := os.WriteFile(exe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := config.Candidate{Provider: "claude", Transport: string(claude.Transport), Model: "claude-sonnet-4-5", Account: "c"}
	cfg := routedConfig(t)
	cfg.Workers = config.Workers{
		Enabled:  []string{"claude"},
		Accounts: []config.Account{{ID: "c", Provider: "claude", Version: "2.1.0", Executable: exe, HomeDir: home, Concurrency: 1}},
		Attestations: []config.Attestation{{
			Provider: "claude", Version: "2.1.0", Account: "c", Transport: string(claude.Transport), VerifiedAt: "2026-02-03", Claims: []string{"auth"},
		}},
		Capacity: config.Capacity{Work: config.Pool{Global: 1, Workspace: 1, Provider: 1, Account: 1}, Chat: config.Pool{Global: 1, Workspace: 1, Provider: 1, Account: 1}},
		Routes:   config.Routes{Default: config.RoleRoutes{Planner: []config.Candidate{c}}},
	}
	g, _ := build(t, cfg, nil)
	route, err := g.routing.Route(t.Context(), domain.Job{}, domain.Project{})
	if err != nil || route.Model != c.Model || route.Transport != claude.Transport ||
		route.Provider != workers.ProviderClaudeCode || route.CredentialRef != "c" || route.RequirePermissionMediation {
		t.Fatalf("route = %+v, %v", route, err)
	}

	cfg.Policy.PermissionMediation = config.MediationRequired
	g, _ = build(t, cfg, nil)
	if _, err := g.routing.Route(t.Context(), domain.Job{}, domain.Project{}); !errors.Is(err, workers.ErrCapabilityUnsupported) {
		t.Fatalf("required mediation with headless route: %v", err)
	}
}

func TestServeRejectsOpenCodeAccounts(t *testing.T) {
	cfg := config.Workers{Enabled: []string{"opencode"}, Accounts: []config.Account{{ID: "o", Provider: "opencode"}}}
	if err := checkServeAccounts(cfg); err == nil {
		t.Fatal("opencode account accepted")
	}
	cfg.Enabled = nil
	if err := checkServeAccounts(cfg); err != nil {
		t.Fatalf("disabled opencode account: %v", err)
	}
}

func TestSandboxOptionsFromConfig(t *testing.T) {
	cfg := &config.Config{Sandbox: config.Sandbox{Egress: config.Egress{Network: "munibot-egress", ProxyURL: "http://proxy:3128", AllowedHosts: []string{"api.example.com"}}}}
	spec := workSandbox(cfg, "img")
	if spec.Network != ports.NetworkAllowlist || !slices.Equal(spec.AllowedHosts, []string{"api.example.com"}) {
		t.Fatalf("work sandbox = %+v", spec)
	}
	if spec := workSandbox(&config.Config{}, "img"); spec.Network != "" || spec.AllowedHosts != nil {
		t.Fatalf("unconfigured egress sandbox = %+v", spec)
	}
	o := dockerOptions(cfg, t.TempDir(), nil)
	if o.Egress.Network != "munibot-egress" || o.Egress.ProxyURL != "http://proxy:3128" {
		t.Fatalf("egress = %+v", o.Egress)
	}
	if os.Getuid() > 0 && o.User == "" {
		t.Fatal("sandbox user is not the daemon's uid")
	}
}

type recordingLauncher struct{ reqs []workers.LaunchRequest }

func (l *recordingLauncher) Start(_ context.Context, r workers.LaunchRequest) (workers.Process, error) {
	l.reqs = append(l.reqs, r)
	return nil, errors.New("recorded")
}

// Copilot cannot run from the read-only credential mount, so its sandbox
// adapter runs in the writable tmpfs home seeded from the mount.
func TestCopilotSandboxSeedsWritableHomeFromCredentialMount(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "copilot")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho 'GitHub Copilot CLI 1.0.117'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := config.Candidate{Provider: "copilot", Transport: "acp", Model: "auto", Account: "cp"}
	cfg := config.Workers{
		Enabled:      []string{"copilot"},
		Accounts:     []config.Account{{ID: "cp", Provider: "copilot", Version: "1.0.117", Executable: exe, HomeDir: t.TempDir(), CredentialMount: "/run/munibot/credentials/copilot"}},
		Attestations: []config.Attestation{{Provider: "copilot", Version: "1.0.117", Account: "cp", Transport: "acp", VerifiedAt: "2026-02-03", Claims: []string{"auth"}}},
		Routes:       config.Routes{Default: config.RoleRoutes{Planner: []config.Candidate{c}}},
	}
	regs, _ := buildRegistrations(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if len(regs) != 1 {
		t.Fatalf("registrations = %d", len(regs))
	}
	l := &recordingLauncher{}
	w, err := regs[0].Build(l)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Capabilities(t.Context())
	if len(l.reqs) == 0 {
		t.Fatal("no sandbox launch")
	}
	want := []string{"HOME=" + sandboxHome, "COPILOT_HOME=" + sandboxHome + "/.copilot", "COPILOT_DISABLE_LOGIN_SHELL_ENV=1", "/bin/sh", "-c"}
	r := l.reqs[0]
	if len(r.Args) < 9 || !slices.Equal(r.Args[:5], want) || r.Args[7] != "/run/munibot/credentials/copilot/.copilot" ||
		r.Args[8] != filepath.Join(sandboxCLIDir, "copilot") {
		t.Fatalf("sandbox launch = %q", r.Args)
	}
}

// Gemini also runs in the writable tmpfs home seeded from the read-only
// mount, and GEMINI_API_KEY is forwarded only when the account's own settings
// select the metered API key route.
func TestGeminiSandboxSeedsWritableHomeAndForwardsKeyPerLaunch(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "synthetic-key")
	home := t.TempDir()
	settings := filepath.Join(home, ".gemini", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".gemini", "oauth_creds.json"), []byte(`{"refresh_token":"synthetic"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := config.Candidate{Provider: "gemini", Transport: "acp", Model: "flash", Account: "g"}
	cfg := config.Workers{
		Enabled:      []string{"gemini"},
		Accounts:     []config.Account{{ID: "g", Provider: "gemini", Version: "0.71.1", Executable: "/bin/sh", HomeDir: home, CredentialMount: "/run/munibot/credentials/gemini"}},
		Attestations: []config.Attestation{{Provider: "gemini", Version: "0.71.1", Account: "g", Transport: "acp", VerifiedAt: "2026-02-03", Claims: []string{"auth"}}},
		Routes:       config.Routes{Default: config.RoleRoutes{Planner: []config.Candidate{c}}},
	}
	regs, _ := buildRegistrations(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if len(regs) != 1 {
		t.Fatalf("registrations = %d", len(regs))
	}
	l := &recordingLauncher{}
	w, err := regs[0].Build(l)
	if err != nil {
		t.Fatal(err)
	}
	// The same worker follows the settings each launch reads.
	for _, apiKey := range []bool{true, false} {
		selected := "oauth-personal"
		if apiKey {
			selected = "gemini-api-key"
		}
		if err := os.WriteFile(settings, []byte(`{"security":{"auth":{"selectedType":"`+selected+`"}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		l.reqs = nil
		_, _ = w.Capabilities(t.Context())
		if len(l.reqs) == 0 {
			t.Fatal("no sandbox launch")
		}
		r := l.reqs[0]
		sh := slices.Index(r.Args, "/bin/sh")
		if sh < 2 || len(r.Args) < sh+5 || !slices.Equal(r.Args[:2], []string{"HOME=" + sandboxHome, "NO_BROWSER=true"}) ||
			r.Args[sh+3] != "gemini-seed" || r.Args[sh+4] != filepath.Join(sandboxCLIDir, "gemini") ||
			slices.Contains(r.Args, "GEMINI_API_KEY=") == apiKey || !slices.Contains(r.Args, "GOOGLE_API_KEY=") {
			t.Fatalf("sandbox launch = %q", r.Args)
		}
		if slices.Contains(r.EnvAllowlist, "GOOGLE_API_KEY") || slices.Contains(r.EnvAllowlist, "GEMINI_API_KEY") != apiKey {
			t.Fatalf("api key route %t: allowlist = %q", apiKey, r.EnvAllowlist)
		}
	}
}

// scriptedLauncher answers the Codex probe commands and runs every other
// launch as a session that completes one turn.
type scriptedLauncher struct {
	mu   sync.Mutex
	reqs []workers.LaunchRequest
}

func (l *scriptedLauncher) Start(_ context.Context, r workers.LaunchRequest) (workers.Process, error) {
	l.mu.Lock()
	l.reqs = append(l.reqs, r)
	l.mu.Unlock()
	out := `{"type":"turn.completed"}` + "\n"
	switch {
	case slices.Contains(r.Args, "codex-seed") && slices.Contains(r.Args, "exec"):
		// Play the seed script: the session's login follows the marker.
		marker := r.Args[slices.Index(r.Args, "codex-seed")+1]
		out += marker + "\n" + refreshedCodexLogin
	case slices.Contains(r.Args, "--version"):
		out = "codex-cli 0.172.0\n"
	case slices.Contains(r.Args, "login"):
		out = "Logged in using ChatGPT\n"
	}
	return &scriptedProcess{out: io.NopCloser(strings.NewReader(out))}, nil
}

const refreshedCodexLogin = `{"tokens":{"access_token":"synthetic-a","refresh_token":"synthetic-r"}}`

type scriptedProcess struct{ out io.ReadCloser }

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func (p *scriptedProcess) Stdin() io.WriteCloser { return nopWriteCloser{io.Discard} }
func (p *scriptedProcess) Stdout() io.ReadCloser { return p.out }
func (p *scriptedProcess) Stderr() io.ReadCloser { return io.NopCloser(strings.NewReader("")) }
func (p *scriptedProcess) Kill() error           { return nil }
func (p *scriptedProcess) Wait() error           { return nil }

// Codex probes on the host with the daemon's PATH (so an npm shim finds
// node). Sandbox sessions run without that PATH, in a tmpfs CODEX_HOME
// that the daemon seeds from home_dir, and write a refreshed login back. A launcher that is not the Docker sandbox launcher
// never gets full access.
func TestCodexHostProbeAndSandboxSession(t *testing.T) {
	// The host CLI is an npm-style shim whose interpreter is found on PATH.
	bin := t.TempDir()
	node := "#!/bin/sh\nshift\ncase \"$1\" in --version) echo 'codex-cli 0.172.0';; login) echo 'Logged in using ChatGPT';; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "munibot-fake-node"), []byte(node), 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(exe, []byte("#!/usr/bin/env munibot-fake-node\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	const mount = "/run/munibot/credentials/codex"
	accountHome := t.TempDir()
	c := config.Candidate{Provider: "codex", Transport: "codex-exec", Model: "gpt-5.5-codex", Account: "cx"}
	cfg := config.Workers{
		Enabled: []string{"codex", "claude"},
		Accounts: []config.Account{
			{ID: "cx", Provider: "codex", Version: "0.172.0", Executable: exe, HomeDir: accountHome, CredentialMount: mount},
			{ID: "cl", Provider: "claude", Version: "2.1.0", HomeDir: t.TempDir(), CredentialMount: "/run/munibot/credentials/claude"},
		},
		Attestations: []config.Attestation{{Provider: "codex", Version: "0.172.0", Account: "cx", Transport: "codex-exec", VerifiedAt: "2026-02-03", Claims: []string{"auth"}}},
		Routes:       config.Routes{Default: config.RoleRoutes{Planner: []config.Candidate{c}}},
	}
	regs, _ := buildRegistrations(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if len(regs) != 1 {
		t.Fatalf("registrations = %d", len(regs))
	}
	if caps, err := regs[0].Probe.Capabilities(t.Context()); err != nil || caps.Authentication != workers.Supported {
		t.Fatalf("host probe through npm shim: %+v, %v", caps.Authentication, err)
	}

	l := &scriptedLauncher{}
	w, err := regs[0].Build(l)
	if err != nil {
		t.Fatal(err)
	}
	s, err := w.Start(t.Context(), workers.StartRequest{
		Provider: workers.ProviderCodex, Transport: "codex-exec", WorkspaceID: "w", TaskID: "t", AttemptID: "a",
		WorkingDir: sandboxWorkDir, Prompt: "p", CredentialRef: "cx", Model: c.Model,
		Policy: workers.PolicyContext{Role: workers.RoleDelegated, ApprovalMode: workers.ApprovalNone},
	})
	if err != nil {
		t.Fatal(err)
	}
	for range s.Events() {
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var session workers.LaunchRequest
	for _, r := range l.reqs {
		if slices.Contains(r.EnvAllowlist, "PATH") {
			t.Errorf("sandbox launch inherits the daemon PATH: %+v", r)
		}
		if slices.Contains(r.Args, "exec") {
			session = r
		}
	}
	i := slices.Index(session.Args, filepath.Join(sandboxCLIDir, "codex"))
	want := []string{"exec", "--json", "--sandbox", "workspace-write"}
	if session.Executable != "/usr/bin/env" || session.Args[0] != "CODEX_HOME="+sandboxHome+"/.codex" || i < 0 ||
		session.Args[i-2] != "codex-seed" || !strings.HasPrefix(session.Args[i-1], "MUNIBOT-CODEX-AUTH-") || !slices.Equal(session.Args[i+1:i+1+len(want)], want) {
		t.Fatalf("sandbox session = %q %q", session.Executable, session.Args)
	}
	if b, err := os.ReadFile(filepath.Join(accountHome, "auth.json")); err != nil || string(b) != refreshedCodexLogin {
		t.Fatalf("written-back login = %q, %v", b, err)
	}
}

func TestOnlyTheDockerLauncherIsASandbox(t *testing.T) {
	for _, l := range []workers.Launcher{nil, workers.LocalLauncher{}, &recordingLauncher{}, (*docker.Launcher)(nil)} {
		if dockerLauncher(l) {
			t.Errorf("%T treated as the Docker sandbox launcher", l)
		}
	}
	if !dockerLauncher((&docker.Manager{}).Launcher("box")) {
		t.Error("Docker sandbox launcher not recognized")
	}
}
