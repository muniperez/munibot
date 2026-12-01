// Package muse adapts Muse Code's headless `muse exec` command.
//
// The provider protocol assumptions in this adapter are intentionally marked
// unverified. Its zero-valued worker verification metadata prevents registry
// selection until a real CLI build passes the provider verification suite.
package muse

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/headless"
)

const (
	// Transport names the provider-specific headless mode.
	Transport      workers.Transport = "muse-exec"
	adapterVersion                   = "0.1.0"
)

// Config selects one installed Muse CLI and account. CLIVersion is the exact
// version the operator pinned after checking `muse --version`; it is not
// evidence that this adapter has verified that release.
type Config struct {
	Executable    string
	CLIVersion    string
	CredentialRef workers.CredentialRef
	Launcher      workers.Launcher
	ProbeDir      string
	// Models lists the operator-configured models this account may run,
	// reported as non-authoritative capabilities.
	Models []workers.ModelCapability
	// Verification records the operator's attestation of a live smoke run of
	// CLIVersion with this adapter. While zero, the registry will not select
	// this worker.
	Verification Verification
	EnvAllowlist []string
	Logger       *slog.Logger
}

// Verification is the evidence from a live smoke run of an exact CLI release.
type Verification struct {
	At          time.Time
	TestedRange string
}

// New configures a Muse headless worker. Muse's documented command shape is
// used where available; undocumented probe and JSONL details are strict
// assumptions and are described in docs/providers/muse.md.
func New(cfg Config) (*headless.Worker, error) {
	if strings.TrimSpace(cfg.CLIVersion) == "" {
		return nil, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderMuse,
			Transport: Transport, Diagnostic: "pin the exact Muse CLI version",
		}
	}
	env := append([]string(nil), cfg.EnvAllowlist...)
	if len(env) == 0 {
		env = []string{"META_API_KEY"}
	}
	return headless.New(headless.Spec{
		Provider:      workers.ProviderMuse,
		Transport:     Transport,
		CredentialRef: cfg.CredentialRef,
		Executable:    cfg.Executable,
		Launcher:      cfg.Launcher,
		ProbeDir:      cfg.ProbeDir,
		EnvAllowlist:  env,
		ProbeArgs:     []string{"auth", "status", "--json"},
		ParseProbe: func(o headless.ProbeOutput) (headless.ProbeResult, error) {
			res, err := parseProbe(o)
			if err == nil {
				res.Models = append([]workers.ModelCapability(nil), cfg.Models...)
			}
			return res, err
		},
		AcceptVersion: func(version string) bool { return version == cfg.CLIVersion },
		BuildCommand:  buildCommand,
		NewParser:     func() headless.Parser { return headless.NewJSONLParser(headless.NeutralMapper) },
		Features: map[workers.Feature]workers.Support{
			workers.FeaturePermissionRequests: workers.Unsupported,
			workers.FeaturePermissionPause:    workers.Unsupported,
			workers.FeatureResume:             workers.Unknown,
			workers.FeatureUsage:              workers.Unknown,
			workers.FeatureQuota:              workers.Unknown,
			workers.FeatureRateLimit:          workers.Unknown,
			workers.FeatureToolControls:       workers.Unknown,
			workers.FeatureSandboxControls:    workers.Unknown,
		},
		Events: map[workers.EventKind]workers.Support{
			workers.EventAssistantMessage: workers.Unknown,
			workers.EventProgress:         workers.Unknown,
			workers.EventToolActivity:     workers.Unknown,
			workers.EventUsage:            workers.Unknown,
			workers.EventQuota:            workers.Unknown,
			workers.EventRateLimited:      workers.Unknown,
		},
		ControlLimits:  "Approval disabling and sandbox behavior are documented, but their interaction with MuniBot is unverified.",
		ResumeNote:     "Resume is not enabled; Muse's native session ID output and restoration semantics have not been verified.",
		AdapterVersion: adapterVersion,
		// Verification intentionally remains empty until a pinned CLI build is
		// tested. The registry therefore cannot select this provider by default.
		Logger:      cfg.Logger,
		TestedRange: cfg.Verification.TestedRange,
		VerifiedAt:  cfg.Verification.At,
	})
}

type probeStatus struct {
	Version       string `json:"version"`
	Authenticated *bool  `json:"authenticated"`
}

func parseProbe(out headless.ProbeOutput) (headless.ProbeResult, error) {
	if out.Err != nil {
		return headless.ProbeResult{}, &workers.Error{
			Kind: workers.ErrProviderUnavailable, Provider: workers.ProviderMuse,
			Transport: Transport, Diagnostic: "Muse authentication probe failed", Cause: out.Err,
		}
	}
	var status probeStatus
	if err := json.Unmarshal(bytes.TrimSpace(out.Stdout), &status); err != nil ||
		status.Version == "" || status.Authenticated == nil {
		return headless.ProbeResult{}, &workers.Error{
			Kind: workers.ErrAuthenticationRequired, Provider: workers.ProviderMuse,
			Transport: Transport, Diagnostic: "Muse authentication could not be positively verified",
			Cause: safeJSONError(err),
		}
	}
	if !*status.Authenticated {
		return headless.ProbeResult{}, &workers.Error{
			Kind: workers.ErrAuthenticationRequired, Provider: workers.ProviderMuse,
			Transport: Transport, Diagnostic: "Muse is not authenticated for the configured account",
		}
	}
	return headless.ProbeResult{
		CLIVersion:     status.Version,
		Authentication: workers.Supported,
	}, nil
}

func safeJSONError(err error) error {
	if err == nil {
		return errors.New("probe response omitted required fields")
	}
	return fmt.Errorf("decode Muse probe response: %w", err)
}

func buildCommand(req headless.CommandRequest) (headless.Command, error) {
	if req.Resume != nil {
		return headless.Command{}, &workers.Error{
			Kind: workers.ErrResumeUnsupported, Provider: workers.ProviderMuse,
			Transport: Transport, Diagnostic: "Muse session resume is not enabled",
		}
	}
	prompt := strings.TrimSpace(req.Prompt)
	if len(req.AcceptanceCriteria) > 0 {
		prompt += "\n\nAcceptance criteria:\n"
		for _, criterion := range req.AcceptanceCriteria {
			prompt += "- " + strings.TrimSpace(criterion) + "\n"
		}
	}
	if prompt == "" {
		return headless.Command{}, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderMuse,
			Transport: Transport, Diagnostic: "Muse task prompt is empty",
		}
	}
	return headless.Command{
		Args:  []string{"exec", "--json", "--disable-approval", "--prompt-file", "/dev/stdin"},
		Stdin: []byte(prompt + "\n"),
	}, nil
}
