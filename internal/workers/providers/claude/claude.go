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

	testedRange = "docs-reviewed >=2.1.259 (exact CLI pin required)"
)

// DocsReviewedAt is the date the documented facts were checked.
var DocsReviewedAt = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// DefaultAllowedTools are the tools that run without a prompt. Shell access is
// deliberately absent; operators opt in with narrow patterns such as
// "Bash(go test *)".
var DefaultAllowedTools = []string{"Read", "Edit", "Write", "Glob", "Grep"}

// DefaultEnvAllowlist names the variables the CLI may receive. CLAUDE_CONFIG_DIR
// points at the isolated provider home that holds the stored login.
// ANTHROPIC_API_KEY is excluded on purpose: when present it overrides the
// subscription login, so it must be listed explicitly to be used.
var DefaultEnvAllowlist = []string{"CLAUDE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN"}

// Config selects one installed Claude Code CLI and account.
type Config struct {
	// Executable is the pinned absolute path of the claude binary.
	Executable string
	// CLIVersions lists the exact `claude --version` numbers (for example
	// "2.1.318") the operator pinned. At least one is required.
	CLIVersions   []string
	CredentialRef workers.CredentialRef
	Launcher      workers.Launcher
	ProbeDir      string
	// EnvAllowlist overrides DefaultEnvAllowlist.
	EnvAllowlist []string
	// AllowedTools overrides DefaultAllowedTools.
	AllowedTools []string
	// SessionIDKey (32+ bytes of operator-held key material) enables resume.
	SessionIDKey []byte
	Logger       *slog.Logger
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
	env := slices.Clone(cfg.EnvAllowlist)
	if len(env) == 0 {
		env = slices.Clone(DefaultEnvAllowlist)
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
	w, err := headless.New(headless.Spec{
		Provider:       workers.ProviderClaudeCode,
		Transport:      Transport,
		CredentialRef:  cfg.CredentialRef,
		Executable:     cfg.Executable,
		Launcher:       probeLauncher{next: launcher, executable: cfg.Executable},
		ProbeDir:       cfg.ProbeDir,
		EnvAllowlist:   env,
		ProbeArgs:      probeArgs,
		ParseProbe:     parseProbe,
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
			"Project hooks and MCP servers in the worktree are loaded by the CLI.",
		ResumeNote:     resumeNote,
		TestedRange:    testedRange,
		AdapterVersion: adapterVersion,
		VerifiedAt:     DocsReviewedAt,
		Logger:         cfg.Logger,
	})
	if err != nil {
		return nil, err
	}
	return w, nil
}

func invalid(diagnostic string) error {
	return &workers.Error{
		Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderClaudeCode,
		Transport: Transport, Diagnostic: diagnostic,
	}
}
