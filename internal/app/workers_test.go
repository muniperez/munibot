package app

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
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

// recordLauncher records the last launch request.
type recordLauncher struct{ req workers.LaunchRequest }

func (l *recordLauncher) Start(_ context.Context, req workers.LaunchRequest) (workers.Process, error) {
	l.req = req
	return nil, io.EOF
}

func TestEnvLauncherSetsAccountHome(t *testing.T) {
	rec := &recordLauncher{}
	l := envLauncher{next: rec, executable: "/opt/codex", env: map[string]string{"CODEX_HOME": "/run/creds/codex"}}
	_, _ = l.Start(context.Background(), workers.LaunchRequest{Executable: "/opt/codex", Args: []string{"exec"}, EnvAllowlist: []string{"CODEX_HOME", "PATH"}})
	if rec.req.Executable != envCommand || !slices.Equal(rec.req.Args, []string{"CODEX_HOME=/run/creds/codex", "/opt/codex", "exec"}) ||
		!slices.Equal(rec.req.EnvAllowlist, []string{"PATH"}) {
		t.Fatalf("request = %+v", rec.req)
	}
	if _, err := l.Start(context.Background(), workers.LaunchRequest{Executable: "/bin/sh"}); err == nil {
		t.Fatal("other executable launched")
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
