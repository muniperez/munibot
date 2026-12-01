package app

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/orchestrator/routing"
	"github.com/muniperez/munibot/internal/sandbox/docker"
	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/providers/claude"
	"github.com/muniperez/munibot/internal/workers/providers/codex"
	"github.com/muniperez/munibot/internal/workers/providers/copilot"
	"github.com/muniperez/munibot/internal/workers/providers/gemini"
	"github.com/muniperez/munibot/internal/workers/providers/grok"
	"github.com/muniperez/munibot/internal/workers/providers/muse"
	"github.com/muniperez/munibot/internal/workers/providers/opencode"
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
	"opencode": {"opencode", []string{"auth", "login"}, opencode.Transport},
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
		host := accountWorker{Account: a, executable: a.Executable, home: a.HomeDir}
		probe, err := host.build(nil, l)
		if err != nil {
			l.Warn("worker account not available", slog.Any("error", err))
			continue
		}
		box := accountWorker{Account: a, executable: filepath.Join(sandboxCLIDir, providerSpecs[a.Provider].bin), home: a.CredentialMount, probeDir: sandboxWorkDir}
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
}

func (a accountWorker) build(launch workers.Launcher, log *slog.Logger) (workers.Worker, error) {
	ref := workers.CredentialRef(a.ID)
	switch a.Provider {
	case "claude":
		return asWorker(claude.New(claude.Config{Executable: a.executable, CLIVersions: nonEmpty(a.Version), CredentialRef: ref, ConfigDir: a.home, Launcher: launch, ProbeDir: a.probeDir, Logger: log}))
	case "codex":
		return asWorker(codex.New(codex.Config{Executable: a.executable, CLIVersion: a.Version, CredentialRef: ref, Launcher: launch, ProbeDir: a.probeDir, Logger: log}))
	case "copilot":
		return asWorker(copilot.New(copilot.Config{Executable: a.executable, CredentialRef: ref, Home: a.home, Launcher: launch, ProbeDir: a.probeDir, Logger: log}))
	case "gemini":
		return asWorker(gemini.New(gemini.Config{Executable: a.executable, CredentialRef: ref, ProviderHome: a.home, Launcher: launch, ProbeDir: a.probeDir, Logger: log}))
	case "grok":
		return asWorker(grok.New(grok.Config{Executable: a.executable, CLIVersion: a.Version, CredentialRef: ref, Launcher: launch, ProbeDir: a.probeDir, Logger: log}))
	case "muse":
		return asWorker(muse.New(muse.Config{Executable: a.executable, CLIVersion: a.Version, CredentialRef: ref, Launcher: launch, ProbeDir: a.probeDir, Logger: log}))
	case "opencode":
		return asWorker(opencode.New(opencode.Config{
			Executable: a.executable, CredentialRef: ref, HomeDir: a.home, Launcher: launch, ProbeDir: a.probeDir,
			XDGConfigHome: filepath.Join(a.home, ".config"), XDGDataHome: filepath.Join(a.home, ".local", "share"), Logger: log,
		}))
	}
	return nil, fmt.Errorf("unknown provider %q", a.Provider)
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
