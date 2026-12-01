// Package claude adapts Claude Code's headless print mode (`claude -p`) with
// `--output-format stream-json` to the generic headless worker.
//
// Claude Code has no native ACP server, so the headless transport is used.
// Command shapes and stream-json records come from Anthropic's documentation
// (see docs/providers/claude.md); nothing here was exercised against a live
// account by CI. Operators must pin exact CLI versions, and the smoke test
// gated by MUNIBOT_SMOKE=1 is the release-specific check.
package claude

import (
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/headless"
)

const (
	// Transport names the Claude Code headless stream-json mode.
	Transport      workers.Transport = "claude-stream-json"
	adapterVersion                   = "0.1.0"
)

// DefaultAllowedTools are the tools that run without a prompt. Shell access is
// deliberately absent; operators opt in with narrow patterns such as
// "Bash(go test *)".
var DefaultAllowedTools = []string{"Read", "Edit", "Write", "Glob", "Grep"}

// DefaultEnvAllowlist names the host variables the CLI may inherit. Credentials
// are never inherited: the account login lives only in Config.ConfigDir.
var DefaultEnvAllowlist = []string{"PATH", "LANG", "LC_ALL"}

// Config selects one installed Claude Code CLI and account.
type Config struct {
	// Executable is the pinned absolute path of the claude binary.
	Executable string
	// CLIVersions lists the exact `claude --version` numbers (for example
	// "2.1.318") the operator pinned. At least one is required.
	CLIVersions   []string
	CredentialRef workers.CredentialRef
	// ConfigDir is the absolute isolated provider home for this account. It
	// becomes CLAUDE_CONFIG_DIR and HOME for every process, and the probe must
	// report the same configDirectory, so host logins are never used.
	ConfigDir string
	// EnvPath is the absolute env(1) used to set those variables. Default
	// /usr/bin/env.
	EnvPath  string
	Launcher workers.Launcher
	ProbeDir string
	// Verification is recorded only after a live smoke run of the pinned
	// release (see docs/providers/claude.md). While zero, the registry will not
	// select this worker.
	Verification Verification
	// EnvAllowlist overrides DefaultEnvAllowlist. Credential variables
	// (ANTHROPIC_*, CLAUDE_CODE_*, CLAUDE_CONFIG_DIR, HOME) are rejected.
	EnvAllowlist []string
	// AllowedTools overrides DefaultAllowedTools.
	AllowedTools []string
	// SessionIDKey (32+ bytes of operator-held key material) enables resume.
	SessionIDKey []byte
	// Models lists the operator-configured models this account may run.
	// They are reported as non-authoritative capabilities.
	Models []workers.ModelCapability
	Logger *slog.Logger
}

// Verification is the evidence from a live smoke run of an exact CLI release.
type Verification struct {
	At          time.Time
	TestedRange string
}

// New configures a Claude Code headless worker. The returned worker is
// registered by the composer; this package does not touch the registry.
func New(cfg Config) (workers.Worker, error) {
	versions := slices.Clone(cfg.CLIVersions)
	for _, v := range versions {
		if strings.TrimSpace(v) == "" {
			return nil, invalid("pin exact Claude Code CLI versions")
		}
	}
	if len(versions) == 0 {
		return nil, invalid("pin at least one exact Claude Code CLI version")
	}
	if !filepath.IsAbs(cfg.ConfigDir) || filepath.Clean(cfg.ConfigDir) != cfg.ConfigDir {
		return nil, invalid("ConfigDir must be a clean absolute isolated provider home")
	}
	envPath := cfg.EnvPath
	if envPath == "" {
		envPath = "/usr/bin/env"
	}
	if !filepath.IsAbs(envPath) {
		return nil, invalid("EnvPath must be absolute")
	}
	env := slices.Clone(cfg.EnvAllowlist)
	if len(env) == 0 {
		env = slices.Clone(DefaultEnvAllowlist)
	}
	for _, name := range env {
		if credentialEnv(name) {
			return nil, invalid("credential environment variables cannot be inherited; log in inside ConfigDir")
		}
	}
	tools := slices.Clone(cfg.AllowedTools)
	if tools == nil {
		tools = slices.Clone(DefaultAllowedTools)
	}
	launcher := cfg.Launcher
	if launcher == nil {
		launcher = workers.LocalLauncher{}
	}
	resume := len(cfg.SessionIDKey) > 0
	resumeSupport, resumeNote := workers.Unsupported, "Resume is disabled: no session ID key was configured."
	if resume {
		resumeSupport = workers.Unknown
		resumeNote = "Resume uses `--resume <session_id>` from the CLI's local transcript store; the isolated config directory (CLAUDE_CONFIG_DIR) must persist between attempts. Unverified against a live release."
	}
	models := make([]workers.ModelCapability, len(cfg.Models))
	for i, m := range cfg.Models {
		if m.ID == "" || strings.HasPrefix(m.ID, "-") {
			return nil, invalid("Claude Code model name is invalid")
		}
		models[i] = workers.ModelCapability{ID: m.ID, Aliases: slices.Clone(m.Aliases)}
	}
	w, err := headless.New(headless.Spec{
		Provider:      workers.ProviderClaudeCode,
		Transport:     Transport,
		CredentialRef: cfg.CredentialRef,
		Executable:    cfg.Executable,
		Launcher:      isolatedLauncher{next: launcher, envPath: envPath, configDir: cfg.ConfigDir},
		ProbeDir:      cfg.ProbeDir,
		EnvAllowlist:  env,
		ProbeArgs:     probeArgs,
		ParseProbe: func(o headless.ProbeOutput) (headless.ProbeResult, error) {
			res, err := parseProbe(o, cfg.ConfigDir)
			if err == nil {
				res.Models = models
			}
			return res, err
		},
		AcceptVersion:  func(v string) bool { return slices.Contains(versions, v) },
		BuildCommand:   commandBuilder(tools),
		SupportsResume: resume,
		SessionIDKey:   cfg.SessionIDKey,
		NewParser:      func() headless.Parser { return newParser() },
		Classify:       classify,
		Features: map[workers.Feature]workers.Support{
			workers.FeaturePermissionRequests: workers.Unsupported,
			workers.FeaturePermissionPause:    workers.Unsupported,
			workers.FeatureResume:             resumeSupport,
			workers.FeatureUsage:              workers.Unknown,
			workers.FeatureQuota:              workers.Unknown,
			workers.FeatureRateLimit:          workers.Unknown,
			workers.FeatureToolControls:       workers.Unknown,
			workers.FeatureSandboxControls:    workers.Unsupported,
		},
		Events: map[workers.EventKind]workers.Support{
			workers.EventAssistantMessage: workers.Unknown,
			workers.EventToolActivity:     workers.Unknown,
			workers.EventUsage:            workers.Unknown,
			workers.EventRateLimited:      workers.Unknown,
			workers.EventDiagnostic:       workers.Unknown,
		},
		UsageSignals:     []workers.SignalCapability{{Unit: "tokens", Source: "result.usage"}, {Unit: "usd", Source: "result.total_cost_usd (client-side estimate)"}},
		RateLimitSignals: []workers.SignalCapability{{Unit: "status", Source: "rate_limit_event, system/api_retry"}},
		ControlLimits: "Runs with --permission-mode acceptEdits and --permission-prompts none: anything outside the allowed tools is denied, " +
			"never surfaced as a mediated request. Claude Code's own sandbox is not controlled by this adapter. " +
			"Only user-level settings load (--setting-sources user) and MCP servers are disabled, so repository hooks and .mcp.json do not run.",
		ResumeNote:     resumeNote,
		TestedRange:    cfg.Verification.TestedRange,
		AdapterVersion: adapterVersion,
		VerifiedAt:     cfg.Verification.At,
		Logger:         cfg.Logger,
	})
	if err != nil {
		return nil, err
	}
	return w, nil
}

// credentialEnv reports variables that could select a host account.
func credentialEnv(name string) bool {
	u := strings.ToUpper(name)
	return strings.HasPrefix(u, "ANTHROPIC_") || strings.HasPrefix(u, "CLAUDE_") || strings.HasPrefix(u, "AWS_") ||
		strings.HasPrefix(u, "GOOGLE_") || strings.HasPrefix(u, "CLOUD_ML_") || u == "HOME" || u == "XDG_CONFIG_HOME"
}

func invalid(diagnostic string) error {
	return &workers.Error{
		Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderClaudeCode,
		Transport: Transport, Diagnostic: diagnostic,
	}
}
