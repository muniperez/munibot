package app

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/orchestrator/routing"
	"github.com/muniperez/munibot/internal/sandbox/docker"
	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
	"github.com/muniperez/munibot/internal/workers/providers/claude"
	"github.com/muniperez/munibot/internal/workers/providers/codex"
	"github.com/muniperez/munibot/internal/workers/providers/copilot"
	"github.com/muniperez/munibot/internal/workers/providers/gemini"
	"github.com/muniperez/munibot/internal/workers/providers/grok"
	"github.com/muniperez/munibot/internal/workers/providers/muse"
)

const (
	// sandboxCLIDir is where the worker image (deploy/worker-image) installs
	// the pinned provider CLIs.
	sandboxCLIDir = "/opt/worker-clis/node_modules/.bin"
	// sandboxHome is the docker manager's default tmpfs home, used as the
	// provider home inside sandboxes for accounts without a credential mount.
	sandboxHome = "/home/worker"
	// sandboxWorkDir is the docker manager's default checkout mount.
	sandboxWorkDir = "/workspace"
	// envCommand sets per-account variables for a provider CLI without
	// taking them from the daemon's environment.
	envCommand = "/usr/bin/env"
)

// providerSpec describes one provider CLI: its binary name, login args and
// the transport its adapter registers.
type providerSpec struct {
	bin       string
	login     []string
	transport workers.Transport
}

var providerSpecs = map[string]providerSpec{
	"claude":   {"claude", []string{"auth", "login"}, claude.Transport},
	"codex":    {"codex", []string{"login"}, codex.Transport},
	"copilot":  {"copilot", []string{"login"}, workers.ACP},
	"gemini":   {"gemini", nil, gemini.Transport},
	"grok":     {"grok", []string{"login"}, grok.Transport},
	"muse":     {"muse", []string{"login"}, muse.Transport},
	"opencode": {"opencode", []string{"auth", "login"}, workers.ACP},
}

// runtimeProvider maps a configured provider name to its runtime worker ID.
func runtimeProvider(p string) workers.ProviderID {
	if p == "claude" {
		return workers.ProviderClaudeCode
	}
	return workers.ProviderID(p)
}

// enabledAccounts returns the configured accounts whose provider is enabled
// and known.
func enabledAccounts(cfg config.Workers) []config.Account {
	var out []config.Account
	for _, a := range cfg.Accounts {
		if _, ok := providerSpecs[a.Provider]; ok && slices.Contains(cfg.Enabled, a.Provider) {
			out = append(out, a)
		}
	}
	return out
}

// buildRegistrations registers one adapter per enabled account whose pinned
// CLI is installed. The probe runs on the daemon with the account's home_dir;
// Build reconstructs the adapter for a sandbox, with the image's CLI and the
// account's credential mount (or the sandbox's tmpfs home when none).
// Accounts whose adapter cannot be built are skipped with a warning, so their
// routes stay unavailable.
func buildRegistrations(cfg config.Workers, log *slog.Logger) ([]routing.Registration, []string) {
	var regs []routing.Registration
	var wired []string
	for _, a := range enabledAccounts(cfg) {
		l := log.With(slog.String("provider", a.Provider), slog.String("account", a.ID))
		if fi, err := os.Stat(a.Executable); err != nil || fi.IsDir() {
			l.Warn("worker account not available: provider CLI not found")
			continue
		}
		verifiedAt := attestedAt(cfg, a)
		if verifiedAt.IsZero() {
			l.Warn("worker account not available: no attestation for its adapter transport", slog.String("transport", string(providerSpecs[a.Provider].transport)))
			continue
		}
		host := accountWorker{Account: a, executable: a.Executable, home: a.HomeDir, verifiedAt: verifiedAt}
		probe, err := host.build(nil, l)
		if err != nil {
			l.Warn("worker account not available", slog.Any("error", err))
			continue
		}
		box := accountWorker{Account: a, executable: filepath.Join(sandboxCLIDir, providerSpecs[a.Provider].bin), home: a.CredentialMount, probeDir: sandboxWorkDir, verifiedAt: verifiedAt}
		if box.home == "" {
			box.home = sandboxHome
		}
		regs = append(regs, routing.Registration{
			Account: a.ID, Transport: providerSpecs[a.Provider].transport, Probe: probe,
			Build: func(launch workers.Launcher) (workers.Worker, error) { return box.build(launch, l) },
		})
		if !slices.Contains(wired, a.Provider) {
			wired = append(wired, a.Provider)
		}
	}
	slices.Sort(wired)
	return regs, wired
}

// accountWorker is one account's adapter configuration for a location (the
// daemon host or a sandbox).
type accountWorker struct {
	config.Account
	executable, home, probeDir string
	// verifiedAt is the attestation time for the account's version and
	// adapter transport; adapters that carry verification metadata get it.
	verifiedAt time.Time
}

func (a accountWorker) build(launch workers.Launcher, log *slog.Logger) (workers.Worker, error) {
	ref := workers.CredentialRef(a.ID)
	switch a.Provider {
	case "claude":
		return asWorker(claude.New(claude.Config{
			Executable: a.executable, CLIVersions: nonEmpty(a.Version), CredentialRef: ref, ConfigDir: a.home, Launcher: launch, ProbeDir: a.probeDir,
			Verification: claude.Verification{At: a.verifiedAt, TestedRange: a.Version}, Logger: log,
		}))
	case "codex":
		// CODEX_HOME is the account's home, never the daemon's variable.
		return asWorker(codex.New(codex.Config{
			Executable: a.executable, CLIVersion: a.Version, CredentialRef: ref, ProbeDir: a.probeDir, Logger: log,
			Launcher: envLauncher{next: orLocal(launch), executable: a.executable, env: map[string]string{"CODEX_HOME": a.home}},
		}))
	case "copilot":
		return asWorker(copilot.New(copilot.Config{Executable: a.executable, CredentialRef: ref, Home: a.home, Launcher: launch, ProbeDir: a.probeDir, Logger: log}))
	case "gemini":
		return asWorker(gemini.New(gemini.Config{
			Executable: a.executable, CredentialRef: ref, ProviderHome: a.home, Launcher: launch, ProbeDir: a.probeDir, Logger: log,
			Verification: acp.Verification{CLIVersions: nonEmpty(a.Version), TestedRange: a.Version, At: a.verifiedAt},
		}))
	case "grok":
		return asWorker(grok.New(grok.Config{Executable: a.executable, CLIVersion: a.Version, CredentialRef: ref, Launcher: launch, ProbeDir: a.probeDir, Logger: log}))
	case "muse":
		return asWorker(muse.New(muse.Config{Executable: a.executable, CLIVersion: a.Version, CredentialRef: ref, Launcher: launch, ProbeDir: a.probeDir, Logger: log}))
	}
	return nil, fmt.Errorf("provider %q is not supported by munibot serve", a.Provider)
}

// attestedAt returns when the account's version was attested for the
// transport its adapter registers, or the zero time.
func attestedAt(cfg config.Workers, a config.Account) time.Time {
	t := string(providerSpecs[a.Provider].transport)
	for _, at := range cfg.Attestations {
		if at.Provider == a.Provider && at.Account == a.ID && at.Version == a.Version && at.Transport == t && len(at.Claims) > 0 {
			if v := at.VerifiedTime(); !v.IsZero() {
				return v
			}
		}
	}
	return time.Time{}
}

// checkServeAccounts rejects enabled accounts that serve cannot run.
// OpenCode's adapter requires the daemon's own HOME and XDG directories to
// be the account's, which cannot hold for per-account sandbox homes.
func checkServeAccounts(cfg config.Workers) error {
	for _, a := range enabledAccounts(cfg) {
		if a.Provider == "opencode" {
			return fmt.Errorf("workers.accounts %q: provider opencode is not supported by munibot serve (its adapter needs the daemon's own HOME); remove it from workers.enabled", a.ID)
		}
	}
	return nil
}

// envLauncher runs the pinned CLI through env(1) with per-account variables,
// so their values come from configuration rather than the daemon's
// environment. The variables are removed from the request's allowlist.
type envLauncher struct {
	next       workers.Launcher
	executable string
	env        map[string]string
}

func (l envLauncher) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	if req.Executable != l.executable {
		return nil, &workers.Error{Kind: workers.ErrConfigurationInvalid, Diagnostic: "launch executable is not the pinned provider CLI"}
	}
	args := []string{}
	for _, k := range slices.Sorted(maps.Keys(l.env)) {
		args = append(args, k+"="+l.env[k])
	}
	req.EnvAllowlist = slices.DeleteFunc(slices.Clone(req.EnvAllowlist), func(n string) bool { _, ok := l.env[n]; return ok })
	req.Args = append(append(args, l.executable), req.Args...)
	req.Executable = envCommand
	return l.next.Start(ctx, req)
}

func orLocal(l workers.Launcher) workers.Launcher {
	if l == nil {
		return workers.LocalLauncher{}
	}
	return l
}

// accountCredentials maps every enabled account to its sandbox credential
// mount (docs/operations.md: credential_mount, empty for none).
func accountCredentials(cfg config.Workers) map[string]docker.AccountCredential {
	out := map[string]docker.AccountCredential{}
	for _, a := range enabledAccounts(cfg) {
		out[a.ID] = docker.AccountCredential{Provider: string(runtimeProvider(a.Provider)), Home: a.HomeDir, Target: a.CredentialMount}
	}
	return out
}

func asWorker[W workers.Worker](w W, err error) (workers.Worker, error) {
	if err != nil {
		return nil, err
	}
	return w, nil
}

func nonEmpty(v string) []string {
	if v == "" {
		return nil
	}
	return []string{v}
}
