package app

import (
	"errors"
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
	// One cache per process, shared by the routing probe and every sandbox
	// bind, so positive sign-ins are reused and session auth failures clear
	// the entry routing sees.
	auth := acp.NewAuthCache(0, nil)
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
		models := routeModels(cfg, a)
		if len(models) == 0 {
			l.Warn("worker account not available: no route uses it")
			continue
		}
		scope := a.Provider + "|" + a.HomeDir
		// One lock serializes the account's Codex sessions, so concurrent
		// sessions cannot race to rotate its login's refresh token.
		var codexLock *codex.AccountLock
		if a.Provider == "codex" {
			codexLock = codex.NewAccountLock()
		}
		host := accountWorker{Account: a, auth: auth, authScope: scope, executable: a.Executable, home: a.HomeDir, verifiedAt: verifiedAt, models: models, codexLock: codexLock}
		probe, err := host.build(nil, l)
		if err != nil {
			l.Warn("worker account not available", slog.Any("error", err))
			continue
		}
		box := accountWorker{Account: a, auth: auth, authScope: scope, executable: filepath.Join(sandboxCLIDir, providerSpecs[a.Provider].bin), home: a.CredentialMount, probeDir: sandboxWorkDir, verifiedAt: verifiedAt, models: models, codexLock: codexLock}
		switch {
		case box.home == "":
			// The sandbox runs with an empty tmpfs home, not the probed one,
			// so it must not reuse (or feed) the host's sign-in verdict.
			box.home, box.auth = sandboxHome, nil
		case a.Provider == "copilot":
			// Copilot cannot run from the read-only credential mount; it
			// runs in the writable tmpfs home seeded from it.
			box.credDir, box.home = box.home, sandboxHome
		case a.Provider == "gemini":
			// Gemini runs in the writable tmpfs home, which the daemon seeds
			// from home_dir on each launch.
			box.credDir, box.home = a.HomeDir, sandboxHome
		case a.Provider == "codex":
			// Codex runs in a writable tmpfs CODEX_HOME that the daemon
			// seeds from home_dir; a refreshed login is written back there.
			box.credDir, box.home = a.HomeDir, sandboxHome+"/.codex"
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
	// credDir is the stored login that seeds home: the read-only mount for
	// Copilot, the daemon-side home_dir for Codex and Gemini.
	credDir string
	// verifiedAt is the attestation time for the account's version and
	// adapter transport; adapters that carry verification metadata get it.
	verifiedAt time.Time
	// models are the route models configured for this account; adapters
	// report them as non-authoritative capabilities so routing can select
	// the registration.
	models []workers.ModelCapability
	// auth is the shared ACP sign-in cache; authScope (provider and the
	// account's configured home) keys it identically for host and sandbox.
	auth      *acp.AuthCache
	authScope string
	// codexLock serializes the account's Codex sessions (Codex only).
	codexLock *codex.AccountLock
}

func (a accountWorker) build(launch workers.Launcher, log *slog.Logger) (workers.Worker, error) {
	ref := workers.CredentialRef(a.ID)
	switch a.Provider {
	case "claude":
		return asWorker(claude.New(claude.Config{
			Executable: a.executable, CLIVersions: nonEmpty(a.Version), CredentialRef: ref, ConfigDir: a.home, Launcher: launch, ProbeDir: a.probeDir,
			Verification: claude.Verification{At: a.verifiedAt, TestedRange: a.Version}, Models: a.models, Logger: log,
		}))
	case "codex":
		// Host probes may run an npm shim (`#!/usr/bin/env node`), which
		// needs the daemon's PATH to find node. Sandboxes never inherit it.
		var env []string
		if launch == nil {
			env = []string{"PATH"}
		}
		return asWorker(codex.New(codex.Config{
			Executable: a.executable, CLIVersion: a.Version, CredentialRef: ref, Home: a.home, Launcher: launch, ProbeDir: a.probeDir, Models: a.models, Logger: log,
			EnvAllowlist: env, CredentialDir: a.credDir, ContainerSandbox: dockerLauncher(launch), SessionLock: a.codexLock,
			CleanupUncertain: func(err error) bool { return errors.Is(err, docker.ErrCleanupUncertain) },
			Verification:     codex.Verification{At: a.verifiedAt, TestedRange: a.Version},
		}))
	case "copilot":
		return asWorker(copilot.New(copilot.Config{Executable: a.executable, CredentialRef: ref, Home: a.home, CredentialDir: a.credDir, VerifyWithPrompt: true, Launcher: launch, ProbeDir: a.probeDir, Models: a.models, Logger: log, AuthCache: a.auth, AuthScope: a.authScope}))
	case "gemini":
		// The host worker only probes, in a disposable copy of the login, so
		// probe sessions never land in home_dir. Sandboxes are seeded from
		// home_dir only with a credential mount. GEMINI_API_KEY (metered) is
		// forwarded per launch, only when that launch's settings select it.
		cfg := gemini.Config{LoginHome: a.credDir, SeedLogin: a.credDir != ""}
		if launch == nil {
			cfg = gemini.Config{LoginHome: a.HomeDir, DisposableHome: true}
		}
		return asWorker(gemini.New(gemini.Config{
			Executable: a.executable, CredentialRef: ref, ProviderHome: a.home, LoginHome: cfg.LoginHome, SeedLogin: cfg.SeedLogin, DisposableHome: cfg.DisposableHome, VerifySignIn: true,
			Launcher: launch, ProbeDir: a.probeDir, Models: a.models, Logger: log, AuthCache: a.auth, AuthScope: a.authScope,
			Verification: acp.Verification{CLIVersions: nonEmpty(a.Version), TestedRange: a.Version, At: a.verifiedAt},
		}))
	case "grok":
		return asWorker(grok.New(grok.Config{
			Executable: a.executable, CLIVersion: a.Version, CredentialRef: ref, Launcher: launch, ProbeDir: a.probeDir, Models: a.models, Logger: log,
			Verification: grok.Verification{At: a.verifiedAt, TestedRange: a.Version},
		}))
	case "muse":
		return asWorker(muse.New(muse.Config{
			Executable: a.executable, CLIVersion: a.Version, CredentialRef: ref, Launcher: launch, ProbeDir: a.probeDir, Models: a.models, Logger: log,
			Verification: muse.Verification{At: a.verifiedAt, TestedRange: a.Version},
		}))
	}
	return nil, fmt.Errorf("provider %q is not supported by munibot serve", a.Provider)
}

// routeModels returns the distinct models that default and project routes
// request from the account over its adapter transport.
func routeModels(cfg config.Workers, a config.Account) []workers.ModelCapability {
	t := string(providerSpecs[a.Provider].transport)
	sets := []config.RoleRoutes{cfg.Routes.Default}
	for _, k := range slices.Sorted(maps.Keys(cfg.Routes.Projects)) {
		sets = append(sets, cfg.Routes.Projects[k])
	}
	var ids []string
	for _, r := range sets {
		for _, c := range slices.Concat(r.Planner, r.Implementer, r.Reviewer, r.Chat) {
			if c.Account == a.ID && c.Provider == a.Provider && c.Transport == t && c.Model != "" && !slices.Contains(ids, c.Model) {
				ids = append(ids, c.Model)
			}
		}
	}
	out := make([]workers.ModelCapability, len(ids))
	for i, id := range ids {
		out[i] = workers.ModelCapability{ID: id}
	}
	return out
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

// accountCredentials maps every enabled account to its sandbox credential
// mount (docs/operations.md: credential_mount, empty for none).
func accountCredentials(cfg config.Workers) map[string]docker.AccountCredential {
	out := map[string]docker.AccountCredential{}
	for _, a := range enabledAccounts(cfg) {
		out[a.ID] = docker.AccountCredential{Provider: string(runtimeProvider(a.Provider)), Home: a.HomeDir, Target: a.CredentialMount}
	}
	return out
}

// dockerLauncher reports whether launch runs processes in a MuniBot Docker
// sandbox, the only launcher under which Codex may disable its own sandbox.
func dockerLauncher(launch workers.Launcher) bool {
	l, ok := launch.(*docker.Launcher)
	return ok && l != nil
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
