// Package acp implements a provider-neutral worker adapter that speaks the
// Agent Client Protocol (ACP) to any ACP-capable native CLI through
// github.com/coder/acp-go-sdk. Provider packages supply the command line,
// environment allowlist, verified versions, probes and error mapping through
// Config; this package owns the protocol, permission mediation, cancellation
// and event normalization.
package acp

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
)

const (
	// AdapterVersion identifies this adapter's normalization behavior.
	AdapterVersion = "munibot-acp/1"
	// SDKVersion is the pinned github.com/coder/acp-go-sdk module version.
	SDKVersion = "v0.20.0"

	defaultStartupTimeout    = 30 * time.Second
	defaultCancelGrace       = 5 * time.Second
	defaultPermissionTimeout = 15 * time.Minute
	defaultMaxMessageBytes   = 1 << 20
	defaultMaxTextBytes      = 8 << 10
)

// Verification lists the exact CLI versions that passed the ACP contract suite
// with this adapter and SDKVersion. A CLI reporting any other version is not
// verified, and Start fails with ErrTransportUnavailable.
type Verification struct {
	CLIVersions []string
	TestedRange string
	At          time.Time
}

// InitializeInfo is the safe subset of the agent's ACP initialize response.
// Values are untrusted provider output.
type InitializeInfo struct {
	AgentName       string
	AgentVersion    string
	ProtocolVersion int
	AuthMethods     int
}

// ProbeResult is returned by a provider readiness probe. CLIVersion, when set,
// overrides the version reported by ACP initialize. Authentication reports
// whether the configured account is signed in; Unknown never satisfies
// selection.
type ProbeResult struct {
	CLIVersion     string
	Authentication workers.Support
}

// Probe checks provider-specific readiness (for example by running the CLI's
// version or auth-status command through its own launcher). It must not
// return or log credential material.
type Probe func(context.Context, InitializeInfo) (ProbeResult, error)

// SessionHook runs after session/new or a successful resume and before the
// prompt, for example to select the requested model with a session config
// option. Errors abort startup; typed *workers.Error values are preserved.
type SessionHook func(ctx context.Context, conn *acpsdk.ClientSideConnection, id acpsdk.SessionId, req workers.StartRequest) error

// ClassifyError maps an agent JSON-RPC error to a contract error kind. Return
// false to use the default mapping. Never derive diagnostics from the error
// message or data; they are untrusted and may contain secrets.
type ClassifyError func(*acpsdk.RequestError) (workers.ErrorKind, bool)

// Config configures one provider/account route over ACP.
type Config struct {
	Provider      workers.ProviderID
	CredentialRef workers.CredentialRef

	// Executable is the pinned absolute path of the CLI and Args starts its
	// ACP server mode. RequestArgs may append per-request arguments (such as a
	// model flag). Arguments must never contain secrets.
	Executable  string
	Args        []string
	RequestArgs func(workers.StartRequest) ([]string, error)
	// EnvAllowlist names (never values) that the CLI needs, merged with the
	// request's allowlist.
	EnvAllowlist []string
	// ProbeDir is the absolute working directory used for capability probes.
	// It defaults to the executable's directory.
	ProbeDir string
	Launcher workers.Launcher

	Verification Verification
	Probe        Probe
	// Features overrides protocol-derived feature support with verified
	// provider facts. An override cannot enable resume when the agent does
	// not advertise it.
	Features         map[workers.Feature]workers.Support
	Models           []workers.ModelCapability
	UsageSignals     []workers.SignalCapability
	QuotaSignals     []workers.SignalCapability
	RateLimitSignals []workers.SignalCapability
	ControlLimits    string

	ConfigureSession SessionHook
	ClassifyError    ClassifyError
	// Redact is applied to all normalized provider text before emission.
	Redact func(string) string

	// StartupTimeout bounds launch, initialize and session setup unless the
	// request sets a shorter limit. CancelGrace bounds how long the agent may
	// take to acknowledge session/cancel or exit after stdin closes before the
	// process is killed. PermissionTimeout sets the expiry of each permission
	// request. MaxMessageBytes bounds each raw ACP line; MaxTextBytes bounds
	// each normalized text field.
	StartupTimeout    time.Duration
	CancelGrace       time.Duration
	PermissionTimeout time.Duration
	MaxMessageBytes   int
	MaxTextBytes      int

	Logger *slog.Logger
	// Now is a clock for tests.
	Now func() time.Time
}

func (c Config) withDefaults() Config {
	if c.Launcher == nil {
		c.Launcher = workers.LocalLauncher{}
	}
	if c.ProbeDir == "" && c.Executable != "" {
		c.ProbeDir = filepath.Dir(c.Executable)
	}
	if c.StartupTimeout <= 0 {
		c.StartupTimeout = defaultStartupTimeout
	}
	if c.CancelGrace <= 0 {
		c.CancelGrace = defaultCancelGrace
	}
	if c.PermissionTimeout <= 0 {
		c.PermissionTimeout = defaultPermissionTimeout
	}
	if c.MaxMessageBytes <= 0 {
		c.MaxMessageBytes = defaultMaxMessageBytes
	}
	if c.MaxTextBytes <= 0 || c.MaxTextBytes > workers.MaxEventBytes/4 {
		c.MaxTextBytes = defaultMaxTextBytes
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	// Detach caller-owned slices and maps.
	c.Args = slices.Clone(c.Args)
	c.EnvAllowlist = slices.Clone(c.EnvAllowlist)
	c.Verification.CLIVersions = slices.Clone(c.Verification.CLIVersions)
	c.Features = maps.Clone(c.Features)
	c.Models = cloneModels(c.Models)
	c.UsageSignals = slices.Clone(c.UsageSignals)
	c.QuotaSignals = slices.Clone(c.QuotaSignals)
	c.RateLimitSignals = slices.Clone(c.RateLimitSignals)
	return c
}

func cloneModels(models []workers.ModelCapability) []workers.ModelCapability {
	models = slices.Clone(models)
	for i := range models {
		models[i].Aliases = slices.Clone(models[i].Aliases)
	}
	return models
}

func (c Config) validate() error {
	fail := func(diagnostic string) error {
		return &workers.Error{Kind: workers.ErrConfigurationInvalid, Provider: c.Provider, Transport: workers.ACP, Diagnostic: diagnostic}
	}
	if c.Provider == "" || strings.TrimSpace(string(c.Provider)) != string(c.Provider) {
		return fail("ACP adapter requires a provider ID")
	}
	if !filepath.IsAbs(c.Executable) || !filepath.IsAbs(c.ProbeDir) {
		return fail("ACP adapter requires absolute executable and probe directory paths")
	}
	for _, name := range c.EnvAllowlist {
		if name == "" || strings.ContainsAny(name, "=\x00") {
			return fail("environment allowlist must contain variable names")
		}
	}
	for feature, state := range c.Features {
		switch state {
		case workers.Unknown, workers.Unsupported, workers.Supported:
		default:
			return fail(fmt.Sprintf("invalid support state for feature %q", feature))
		}
	}
	return nil
}
