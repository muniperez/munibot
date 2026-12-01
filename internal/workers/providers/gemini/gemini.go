// Package gemini adapts the Gemini CLI through its Agent Client Protocol mode.
//
// The adapter is a thin provider layer over internal/workers/acp. It supplies
// the ACP launch arguments, the account probe and the verified CLI versions.
// Nothing is verified by default: without pinned versions and a positive
// sign-in check, the worker reports unknown support and sessions fail closed.
// See docs/providers/gemini.md for the evidence and open facts.
package gemini

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
)

// Transport is the ACP transport used for this provider.
const Transport = workers.ACP

// launchArgs run the CLI in ACP server mode over stdio with approvals fixed to
// the CLI default. The CLI reference lists --experimental-acp instead; see
// docs/providers/gemini.md.
var launchArgs = []string{"--approval-mode", "default", "--acp"}

// envCommand is used to set HOME for the child process without a shell. The
// launcher interface passes only variable names from the host environment.
const envCommand = "/usr/bin/env"

// rateLimitCode is the HTTP-style status the ACP agent is expected to use for
// throttling. Unverified against Gemini; see docs/providers/gemini.md.
const rateLimitCode = 429

// quotaReason marks a 429 as quota exhaustion rather than a transient rate
// limit when it appears in the error data. Unverified against Gemini.
const quotaReason = "QUOTA_EXHAUSTED"

// Config selects one installed Gemini CLI and the account it must run as.
type Config struct {
	// Executable is the pinned absolute path of the CLI.
	Executable string
	// Verification lists the exact CLI versions that passed the ACP contract
	// suite. It is required; an empty value leaves the worker unverified.
	Verification acp.Verification
	// CredentialRef is the opaque reference to the account the worker uses.
	CredentialRef workers.CredentialRef
	// ProviderHome is the absolute directory that is this account's isolated
	// HOME. Every launch sets HOME to it, so Gemini's settings and cached
	// credentials stay in the provider home rather than the daemon's HOME.
	// It must be dedicated to CredentialRef and must not be the repository.
	// With a custom launcher it is a path in that launcher's filesystem.
	ProviderHome string
	// AuthCheck reports whether the configured account is signed in. It must
	// return Supported only after a positive check, and must not return or log
	// credential material. Nil reports Unknown, which fails closed.
	AuthCheck func(ctx context.Context, ref workers.CredentialRef) (workers.Support, error)
	// VerifyWithPrompt checks this isolated account with a live model request
	// when no explicit verifier is supplied.
	VerifyWithPrompt bool
	// EnvAllowlist names host variables the CLI needs (never values). Add API
	// key variables only for an intentionally metered route. The default is
	// PATH; HOME is always set from ProviderHome.
	EnvAllowlist []string
	// ProbeDir is the absolute working directory for capability probes.
	ProbeDir string
	// Launcher starts the process. It defaults to workers.LocalLauncher.
	Launcher workers.Launcher
	// SessionIDKey seals native session IDs so references survive restarts.
	SessionIDKey []byte
	// Models lists the operator-configured models this account may run. A
	// session's model is passed to the CLI as --model.
	Models []workers.ModelCapability
	// StartupTimeout, CancelGrace and PermissionTimeout override the ACP
	// adapter defaults when positive.
	StartupTimeout    time.Duration
	CancelGrace       time.Duration
	PermissionTimeout time.Duration
	Logger            *slog.Logger
	// ProbeTimeout bounds the live sign-in prompt used by VerifyWithPrompt.
	// It defaults to DefaultProbeTimeout and is capped at the ACP startup
	// timeout, which also bounds the whole probe.
	ProbeTimeout time.Duration
	// AuthCacheTTL is how long a positive sign-in result is reused per
	// account and CLI version. Zero uses acp.DefaultAuthCacheTTL; negative
	// disables caching. An authentication error from a session invalidates it.
	AuthCacheTTL time.Duration
	// AuthCache, when set, is shared with other bindings of the same account
	// (for example the daemon's routing probe and each sandbox); AuthScope
	// must then identify provider and account home so keys match. Without
	// one, the worker keeps a private cache.
	AuthCache *acp.AuthCache
	AuthScope string
	// Now is a clock for tests.
	Now func() time.Time
}

// New configures a Gemini CLI worker over ACP.
func New(cfg Config) (*acp.Worker, error) {
	fail := func(diagnostic string) error {
		return &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderGemini,
			Transport: Transport, Diagnostic: diagnostic,
		}
	}
	if len(cfg.Verification.CLIVersions) == 0 || strings.TrimSpace(cfg.Verification.TestedRange) == "" ||
		cfg.Verification.At.IsZero() {
		return nil, fail("pin the verified Gemini CLI versions and test range")
	}
	if !filepath.IsAbs(cfg.ProviderHome) || filepath.Clean(cfg.ProviderHome) != cfg.ProviderHome ||
		cfg.ProviderHome == string(filepath.Separator) || strings.ContainsRune(cfg.ProviderHome, 0) {
		return nil, fail("provider home must be an absolute path dedicated to the configured account")
	}
	if cfg.Launcher == nil {
		if info, err := os.Stat(cfg.ProviderHome); err != nil || !info.IsDir() {
			return nil, fail("provider home must be an existing directory dedicated to the configured account")
		}
	}
	env := []string{"PATH"}
	if len(cfg.EnvAllowlist) > 0 {
		env = append([]string(nil), cfg.EnvAllowlist...)
	}
	for _, m := range cfg.Models {
		if !modelPattern.MatchString(m.ID) {
			return nil, fail("invalid Gemini model identifier")
		}
	}
	launcher := cfg.Launcher
	if launcher == nil {
		launcher = workers.LocalLauncher{}
	}
	probeTimeout := cfg.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = DefaultProbeTimeout
	}
	if cfg.StartupTimeout > 0 && probeTimeout > cfg.StartupTimeout {
		probeTimeout = cfg.StartupTimeout
	}
	cache := cfg.AuthCache
	if cache == nil {
		cache = acp.NewAuthCache(cfg.AuthCacheTTL, cfg.Now)
	}
	account := acp.AuthAccount(cfg.AuthScope, cfg.CredentialRef)
	isolated := homeLauncher{next: launcher, executable: cfg.Executable, home: cfg.ProviderHome}
	if cfg.AuthCheck == nil && cfg.VerifyWithPrompt {
		cfg.AuthCheck = func(ctx context.Context, _ workers.CredentialRef) (workers.Support, error) {
			return verifyPrompt(ctx, isolated, probeTimeout)
		}
	}
	return acp.New(acp.Config{
		Provider:      workers.ProviderGemini,
		CredentialRef: cfg.CredentialRef,
		Executable:    cfg.Executable,
		Args:          slices.Clone(launchArgs),
		RequestArgs:   requestArgs,
		EnvAllowlist:  env,
		ProbeDir:      cfg.ProbeDir,
		Launcher:      isolated,
		Verification:  cfg.Verification,
		Probe:         probe(cfg, cache, account),
		AuthCache:     cache,
		AuthAccount:   account,
		SessionIDKey:  cfg.SessionIDKey,
		Models:        cfg.Models,
		Features: map[workers.Feature]workers.Support{
			// Mediation is unverified on the pinned build, so policy requiring
			// it fails closed rather than trusting ACP's generic support.
			workers.FeaturePermissionRequests: workers.Unknown,
			workers.FeaturePermissionPause:    workers.Unknown,
		},
		ClassifyError:     classifyError,
		StartupTimeout:    cfg.StartupTimeout,
		CancelGrace:       cfg.CancelGrace,
		PermissionTimeout: cfg.PermissionTimeout,
		ControlLimits:     "--approval-mode is fixed to default. Permission mediation, --sandbox behavior and their interaction with MuniBot policy are unverified on the pinned build.",
		Logger:            cfg.Logger,
	})
}

var modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

// requestArgs applies the session's model with the documented --model flag.
// No model keeps the CLI default.
func requestArgs(req workers.StartRequest) ([]string, error) {
	if req.Model == "" {
		return nil, nil
	}
	if !modelPattern.MatchString(req.Model) {
		return nil, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderGemini,
			Transport: Transport, Diagnostic: "invalid Gemini model identifier",
		}
	}
	return []string{"--model", req.Model}, nil
}

// homeLauncher starts the pinned CLI with HOME set to the account's provider
// home. It runs `/usr/bin/env HOME=<home> <cli> <args>`, which sets the child
// environment without a shell. Any other executable is refused.
type homeLauncher struct {
	next       workers.Launcher
	executable string
	home       string
}

func (l homeLauncher) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	if req.Executable != l.executable {
		return nil, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderGemini, Transport: Transport,
			Diagnostic: "launch executable is not the pinned Gemini CLI",
		}
	}
	req.Executable = envCommand
	req.Args = append([]string{"HOME=" + l.home, l.executable}, req.Args...)
	return l.next.Start(ctx, req)
}

// classifyError maps ACP throttling to contract kinds. A 429 whose data names
// QUOTA_EXHAUSTED is quota exhaustion; any other 429 is a rate limit. Error
// text is untrusted and is never inspected.
func classifyError(e *acpsdk.RequestError) (workers.ErrorKind, bool) {
	if e.Code != rateLimitCode {
		return "", false
	}
	var detail struct {
		Reason string `json:"reason"`
	}
	if len(e.Data) > 0 && json.Unmarshal(e.Data, &detail) == nil && detail.Reason == quotaReason {
		return workers.ErrQuotaExhausted, true
	}
	return workers.ErrRateLimited, true
}

// probe reports the CLI version from the ACP initialize response and the
// account state from AuthCheck. It never reports the version as verified; the
// ACP adapter compares it with Verification.
func probe(cfg Config, cache *acp.AuthCache, account workers.CredentialRef) acp.Probe {
	return func(ctx context.Context, in acp.ProbeInput) (acp.ProbeResult, error) {
		auth := workers.Unknown
		version := in.Initialize.AgentVersion
		if cache.Fresh(account, version) {
			auth = workers.Supported
		} else if cfg.AuthCheck != nil {
			gen := cache.Begin(account)
			s, err := cfg.AuthCheck(ctx, in.CredentialRef)
			if err != nil {
				return acp.ProbeResult{}, &workers.Error{
					Kind: workers.ErrProviderUnavailable, Provider: workers.ProviderGemini,
					Transport: Transport, Diagnostic: "Gemini sign-in check failed", Cause: err,
				}
			}
			auth = s
			if s == workers.Supported {
				cache.Remember(account, version, gen)
			}
		}
		return acp.ProbeResult{
			CLIVersion:     in.Initialize.AgentVersion,
			Authentication: auth,
			CredentialRef:  in.CredentialRef,
		}, nil
	}
}
