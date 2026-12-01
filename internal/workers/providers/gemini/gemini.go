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
	"log/slog"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
)

// Transport is the ACP transport used for this provider.
const Transport = workers.ACP

// acpFlag starts the CLI in ACP server mode over stdio. The CLI reference
// lists --experimental-acp instead; see docs/providers/gemini.md.
const acpFlag = "--acp"

// Config selects one installed Gemini CLI and the account it must run as.
type Config struct {
	// Executable is the pinned absolute path of the CLI.
	Executable string
	// Verification lists the exact CLI versions that passed the ACP contract
	// suite. It is required; an empty value leaves the worker unverified.
	Verification acp.Verification
	// CredentialRef is the opaque reference to the account the worker uses.
	CredentialRef workers.CredentialRef
	// AuthCheck reports whether the configured account is signed in. It must
	// return Supported only after a positive check, and must not return or log
	// credential material. Nil reports Unknown, which fails closed.
	AuthCheck func(ctx context.Context, ref workers.CredentialRef) (workers.Support, error)
	// EnvAllowlist names variables the CLI needs. Add API key variables only
	// for an intentionally metered route; the default is HOME, which points the
	// CLI at the isolated provider home.
	EnvAllowlist []string
	// ProbeDir is the absolute working directory for capability probes.
	ProbeDir string
	Launcher workers.Launcher
	// SessionIDKey seals native session IDs so references survive restarts.
	SessionIDKey []byte
	// ClassifyError maps provider JSON-RPC errors to contract kinds. It stays
	// unset until Gemini's error codes are verified; the default mapping applies.
	ClassifyError acp.ClassifyError
	// StartupTimeout, CancelGrace and PermissionTimeout override the ACP
	// adapter defaults when positive.
	StartupTimeout    time.Duration
	CancelGrace       time.Duration
	PermissionTimeout time.Duration
	Logger            *slog.Logger
}

// New configures a Gemini CLI worker over ACP.
func New(cfg Config) (*acp.Worker, error) {
	if len(cfg.Verification.CLIVersions) == 0 || strings.TrimSpace(cfg.Verification.TestedRange) == "" ||
		cfg.Verification.At.IsZero() {
		return nil, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderGemini,
			Transport: Transport, Diagnostic: "pin the verified Gemini CLI versions and test range",
		}
	}
	env := append([]string(nil), cfg.EnvAllowlist...)
	if len(env) == 0 {
		env = []string{"HOME"}
	}
	return acp.New(acp.Config{
		Provider:          workers.ProviderGemini,
		CredentialRef:     cfg.CredentialRef,
		Executable:        cfg.Executable,
		Args:              []string{acpFlag},
		EnvAllowlist:      env,
		ProbeDir:          cfg.ProbeDir,
		Launcher:          cfg.Launcher,
		Verification:      cfg.Verification,
		Probe:             probe(cfg),
		SessionIDKey:      cfg.SessionIDKey,
		ClassifyError:     cfg.ClassifyError,
		StartupTimeout:    cfg.StartupTimeout,
		CancelGrace:       cfg.CancelGrace,
		PermissionTimeout: cfg.PermissionTimeout,
		ControlLimits:     "The CLI documents --approval-mode and --sandbox, but their behavior in ACP mode and their interaction with MuniBot permission mediation are unverified.",
		Logger:            cfg.Logger,
	})
}

// probe reports the CLI version from the ACP initialize response and the
// account state from AuthCheck. It never reports the version as verified; the
// ACP adapter compares it with Verification.
func probe(cfg Config) acp.Probe {
	return func(ctx context.Context, in acp.ProbeInput) (acp.ProbeResult, error) {
		auth := workers.Unknown
		if cfg.AuthCheck != nil {
			s, err := cfg.AuthCheck(ctx, in.CredentialRef)
			if err != nil {
				return acp.ProbeResult{}, &workers.Error{
					Kind: workers.ErrProviderUnavailable, Provider: workers.ProviderGemini,
					Transport: Transport, Diagnostic: "Gemini sign-in check failed", Cause: err,
				}
			}
			auth = s
		}
		return acp.ProbeResult{
			CLIVersion:     in.Initialize.AgentVersion,
			Authentication: auth,
			CredentialRef:  in.CredentialRef,
		}, nil
	}
}
