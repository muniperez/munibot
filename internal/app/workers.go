package app

import (
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/providers/claude"
	"github.com/muniperez/munibot/internal/workers/providers/codex"
	"github.com/muniperez/munibot/internal/workers/providers/copilot"
	"github.com/muniperez/munibot/internal/workers/providers/gemini"
	"github.com/muniperez/munibot/internal/workers/providers/grok"
	"github.com/muniperez/munibot/internal/workers/providers/muse"
	"github.com/muniperez/munibot/internal/workers/providers/opencode"
)

// defaultAccount is the only credential account per provider until config
// grows an accounts section.
const defaultAccount workers.CredentialRef = "default"

func absLookPath(name string) (string, error) {
	p, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	return filepath.Abs(p)
}

// buildRegistry registers a worker for each enabled provider whose CLI is
// installed and whose adapter accepts the configuration. Disabled providers
// are never constructed. Providers that fail are skipped with a warning, so
// the registry fails closed for them.
func buildRegistry(cfg config.Workers, homeRoot string, lookPath func(string) (string, error), log *slog.Logger) (*workers.Registry, []string, error) {
	var regs []workers.Registration
	var wired []string
	for _, p := range cfg.Enabled {
		reg, err := providerWorker(p, cfg.Versions[p], providerHome(homeRoot, p), lookPath, log)
		if err != nil {
			log.Warn("worker provider not available", slog.String("provider", p), slog.Any("error", err))
			continue
		}
		regs = append(regs, reg)
		wired = append(wired, p)
	}
	slices.Sort(wired)
	r, err := workers.NewRegistry(regs...)
	return r, wired, err
}

func providerWorker(p, version, home string, lookPath func(string) (string, error), log *slog.Logger) (workers.Registration, error) {
	spec, ok := providerLogins[p]
	if !ok {
		return workers.Registration{}, fmt.Errorf("unknown provider %q", p)
	}
	exe, err := lookPath(spec.bin)
	if err != nil {
		return workers.Registration{}, fmt.Errorf("provider CLI not found: %w", err)
	}
	l := log.With(slog.String("provider", p))
	var w workers.Worker
	var transport workers.Transport
	switch p {
	case "claude":
		transport = claude.Transport
		w, err = claude.New(claude.Config{Executable: exe, CLIVersions: nonEmpty(version), CredentialRef: defaultAccount, ConfigDir: home, Logger: l})
	case "codex":
		transport = codex.Transport
		w, err = asWorker(codex.New(codex.Config{Executable: exe, CLIVersion: version, CredentialRef: defaultAccount, Logger: l}))
	case "copilot":
		transport = workers.ACP
		w, err = asWorker(copilot.New(copilot.Config{Executable: exe, CredentialRef: defaultAccount, Home: home, Logger: l}))
	case "gemini":
		transport = gemini.Transport
		w, err = asWorker(gemini.New(gemini.Config{Executable: exe, CredentialRef: defaultAccount, ProviderHome: home}))
	case "grok":
		transport = grok.Transport
		w, err = asWorker(grok.New(grok.Config{Executable: exe, CLIVersion: version, CredentialRef: defaultAccount, Logger: l}))
	case "muse":
		transport = muse.Transport
		w, err = asWorker(muse.New(muse.Config{Executable: exe, CLIVersion: version, CredentialRef: defaultAccount, Logger: l}))
	case "opencode":
		transport = opencode.Transport
		w, err = asWorker(opencode.New(opencode.Config{
			Executable: exe, CredentialRef: defaultAccount, HomeDir: home,
			XDGConfigHome: filepath.Join(home, ".config"), XDGDataHome: filepath.Join(home, ".local", "share"), Logger: l,
		}))
	}
	if err != nil {
		return workers.Registration{}, err
	}
	return workers.Registration{Transport: transport, Worker: w}, nil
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
