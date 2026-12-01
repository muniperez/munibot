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
	cfg := config.Workers{
		Enabled:  []string{"claude"},
		Accounts: []config.Account{{ID: "c", Provider: "claude", Version: "2.1.0", Executable: exe, HomeDir: home, Concurrency: 1}},
		Attestations: []config.Attestation{{
			Provider: "claude", Version: "2.1.0", Account: "c", Transport: string(claude.Transport), VerifiedAt: "2026-02-03", Claims: []string{"auth"},
		}},
		Capacity: config.Capacity{Work: config.Pool{Global: 1, Workspace: 1, Provider: 1, Account: 1}, Chat: config.Pool{Global: 1, Workspace: 1, Provider: 1, Account: 1}},
		Routes:   config.Routes{Default: config.RoleRoutes{Planner: []config.Candidate{c}}},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	regs, wired := buildRegistrations(cfg, log)
	if len(regs) != 1 || !slices.Equal(wired, []string{"claude"}) {
		t.Fatalf("registrations = %d, wired %v", len(regs), wired)
	}
	// Routing currently requires permission mediation for every role, which
	// headless adapters cannot provide, so select through the registry
	// routing builds per candidate, with the candidate's model and account.
	reg, err := workers.NewRegistry(workers.Registration{Transport: regs[0].Transport, Worker: regs[0].Probe})
	if err != nil {
		t.Fatal(err)
	}
	sel, err := reg.Select(context.Background(), workers.SelectionRequest{
		Provider: workers.ProviderClaudeCode, Model: c.Model, Headless: claude.Transport, CredentialRef: "c",
		Policy: workers.PolicyContext{Role: workers.RoleManager},
	})
	if err != nil || sel.Model != c.Model || sel.Transport != claude.Transport {
		t.Fatalf("selection = %+v, %v", sel, err)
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
