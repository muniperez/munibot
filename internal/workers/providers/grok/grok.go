// Package grok adapts the native Grok Build CLI's headless `grok -p` mode.
//
// Output parsing follows Grok's documented `streaming-json` format. The probe,
// credential handling and approval semantics are not confirmed by official
// documentation and are marked unverified in docs/providers/grok.md. The zero
// verification metadata keeps the registry from selecting this provider until
// a pinned CLI build passes the provider verification suite.
package grok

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
	Transport      workers.Transport = "grok-headless"
	adapterVersion                   = "0.1.0"
)

// Config selects one installed Grok CLI and account. CLIVersion is the exact
// version the operator pinned after checking `grok version`; it is not evidence
// that this adapter has verified that release.
type Config struct {
	Executable    string
	CLIVersion    string
	CredentialRef workers.CredentialRef
	Launcher      workers.Launcher
	ProbeDir      string
	// EnvAllowlist names the environment variables the operator grants to
	// probes and sessions. It defaults to empty because the credential
	// variable name is not documented.
	EnvAllowlist []string
	// Models lists the operator-configured models this account may run,
	// reported as non-authoritative capabilities.
	Models []workers.ModelCapability
	// Verification records the operator's attestation of a live smoke run of
	// CLIVersion with this adapter. While zero, the registry will not select
	// this worker.
	Verification Verification
	Logger       *slog.Logger
}

// Verification is the evidence from a live smoke run of an exact CLI release.
type Verification struct {
	At          time.Time
	TestedRange string
}

// New configures a Grok headless worker.
func New(cfg Config) (*headless.Worker, error) {
	if strings.TrimSpace(cfg.CLIVersion) == "" {
		return nil, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderGrok,
			Transport: Transport, Diagnostic: "pin the exact Grok CLI version",
		}
	}
	return headless.New(headless.Spec{
		Provider:      workers.ProviderGrok,
		Transport:     Transport,
		CredentialRef: cfg.CredentialRef,
		Executable:    cfg.Executable,
		Launcher:      cfg.Launcher,
		ProbeDir:      cfg.ProbeDir,
		EnvAllowlist:  append([]string(nil), cfg.EnvAllowlist...),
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
		NewParser:     func() headless.Parser { return headless.NewJSONLParser(mapStreamLine) },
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
			workers.EventProgress:         workers.Unsupported,
			workers.EventToolActivity:     workers.Unknown,
			workers.EventUsage:            workers.Unknown,
			workers.EventQuota:            workers.Unsupported,
			workers.EventRateLimited:      workers.Unknown,
		},
		ControlLimits:  "Runs in Grok's default permission mode with no allow rules, so tool executions that need approval are expected to be denied rather than auto-approved. Headless prompt behavior and sandbox profiles are unverified.",
		ResumeNote:     "Resume is not enabled; `--session-id` and `--resume` are documented but restoration has not been verified against this adapter.",
		AdapterVersion: adapterVersion,
		// Verification is intentionally empty until a pinned CLI build is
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
			Kind: workers.ErrProviderUnavailable, Provider: workers.ProviderGrok,
			Transport: Transport, Diagnostic: "Grok authentication probe failed", Cause: out.Err,
		}
	}
	var status probeStatus
	if err := json.Unmarshal(bytes.TrimSpace(out.Stdout), &status); err != nil ||
		status.Version == "" || status.Authenticated == nil {
		return headless.ProbeResult{}, &workers.Error{
			Kind: workers.ErrAuthenticationRequired, Provider: workers.ProviderGrok,
			Transport: Transport, Diagnostic: "Grok authentication could not be positively verified",
			Cause: safeJSONError(err),
		}
	}
	if !*status.Authenticated {
		return headless.ProbeResult{}, &workers.Error{
			Kind: workers.ErrAuthenticationRequired, Provider: workers.ProviderGrok,
			Transport: Transport, Diagnostic: "Grok is not authenticated for the configured account",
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
	return fmt.Errorf("decode Grok probe response: %w", err)
}

// buildCommand runs a new headless session. The prompt and acceptance criteria
// travel on stdin, so they never appear in process arguments.
func buildCommand(req headless.CommandRequest) (headless.Command, error) {
	if req.Resume != nil {
		return headless.Command{}, &workers.Error{
			Kind: workers.ErrResumeUnsupported, Provider: workers.ProviderGrok,
			Transport: Transport, Diagnostic: "Grok session resume is not enabled",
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
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderGrok,
			Transport: Transport, Diagnostic: "Grok task prompt is empty",
		}
	}
	return headless.Command{
		Args:  []string{"--prompt-file", "/dev/stdin", "--output-format", "streaming-json", "--permission-mode", "default", "--no-auto-update"},
		Stdin: []byte(prompt + "\n"),
	}, nil
}

// streamLine is the subset of Grok's documented streaming-json record shape
// that this adapter reads. Other fields and record types are ignored.
type streamLine struct {
	Type       string `json:"type"`
	Data       string `json:"data"`
	ToolName   string `json:"toolName"`
	Title      string `json:"title"`
	Message    string `json:"message"`
	StopReason string `json:"stopReason"`
	SessionID  string `json:"sessionId"`
	Usage      *struct {
		InputTokens  *int64 `json:"input_tokens"`
		OutputTokens *int64 `json:"output_tokens"`
	} `json:"usage"`
}

// mapStreamLine maps one streaming-json record to adapter items. Thoughts and
// tool result updates are dropped so reasoning and tool output are not
// forwarded. Unknown record types are ignored so Grok can add types.
func mapStreamLine(raw json.RawMessage) ([]headless.Item, error) {
	var l streamLine
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, &workers.Error{Kind: workers.ErrOutputProtocolInvalid, Diagnostic: "output line has invalid fields", Cause: err}
	}
	switch l.Type {
	case "text":
		return []headless.Item{{Event: workers.Event{Kind: workers.EventAssistantMessage, Text: l.Data}}}, nil
	case "tool_call":
		return []headless.Item{{Event: workers.Event{
			Kind: workers.EventToolActivity,
			Tool: &workers.ToolActivity{Name: l.ToolName, Summary: l.Title},
		}}}, nil
	case "usage":
		if l.Usage == nil {
			return nil, nil
		}
		return []headless.Item{{Event: workers.Event{
			Kind: workers.EventUsage,
			Usage: &workers.Usage{
				Input: l.Usage.InputTokens, Output: l.Usage.OutputTokens,
				Unit: "tokens", Source: workers.SourceProvider,
			},
		}}}, nil
	case "error":
		return []headless.Item{{Finish: &workers.SessionResult{
			Outcome: workers.OutcomeFailed,
			Error:   classifyMessage(l.Message),
		}}}, nil
	case "end":
		return []headless.Item{{SessionID: l.SessionID, Finish: &workers.SessionResult{
			Outcome: outcomeFor(l.StopReason),
		}}}, nil
	default:
		return nil, nil
	}
}

// outcomeFor maps Grok's snake_case stop reasons. Unrecognized reasons fail
// closed rather than being reported as success.
func outcomeFor(stopReason string) workers.Outcome {
	switch stopReason {
	case "end_turn":
		return workers.OutcomeSuccess
	case "max_tokens", "max_turn_requests", "cancelled":
		return workers.OutcomeIncomplete
	default:
		return workers.OutcomeFailed
	}
}

// classifyMessage uses the provider error text only to choose a typed error
// kind. The text itself is never copied into the error.
func classifyMessage(message string) *workers.Error {
	for _, rule := range headless.DefaultRules {
		if rule.Pattern.MatchString(message) {
			return &workers.Error{Kind: rule.Kind, Retryable: rule.Retryable, Provider: workers.ProviderGrok, Transport: Transport}
		}
	}
	return &workers.Error{
		Kind: workers.ErrSessionFailed, Provider: workers.ProviderGrok, Transport: Transport,
		Diagnostic: "Grok reported an error",
	}
}
