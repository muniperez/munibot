// Package headless implements workers.Worker for native CLIs that have a
// non-interactive mode. It runs the CLI over a workers.Launcher, feeds the
// prompt on stdin, parses stdout line by line and normalizes the output into
// worker events.
//
// The adapter is provider neutral. Provider adapters supply a Spec with the
// hooks that differ per CLI: the probe and version check, the command builder,
// the output parser, error classification and redaction. Nothing here encodes a
// provider command line.
package headless

import (
	"log/slog"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

// Command is the process invocation for one session. Prompts and acceptance
// criteria belong in Stdin, never in Args, so they cannot leak through process
// listings. Neither field may contain credentials.
type Command struct {
	Args  []string
	Stdin []byte
}

// CommandRequest is passed to Spec.BuildCommand. Resume is nil for a new
// session; otherwise it holds the verified reference whose ID is the native
// session identifier the CLI reported earlier.
type CommandRequest struct {
	workers.StartRequest
	Resume *workers.SessionReference
}

// ProbeOutput is what the version/status probe produced. Err is the process
// exit error, if any. Output is bounded and untrusted.
type ProbeOutput struct {
	Stdout, Stderr []byte
	Err            error
}

// ProbeResult is the verified runtime and account state. Authentication must be
// Supported for a session to start.
type ProbeResult struct {
	CLIVersion     string
	Authentication workers.Support
	Models         []workers.ModelCapability
}

// Mediation enables mid-session permission mediation. Only parsers whose CLI
// can request permission and pause for an answer should set it. Respond
// encodes the decision as bytes written to the CLI's stdin.
type Mediation struct {
	Respond func(requestID string, decision workers.PermissionDecision) ([]byte, error)
}

// Spec configures one headless worker: a provider, transport and account.
type Spec struct {
	Provider      workers.ProviderID
	Transport     workers.Transport
	CredentialRef workers.CredentialRef

	// Executable is the pinned absolute path of the CLI.
	Executable string
	// Launcher defaults to workers.LocalLauncher.
	Launcher workers.Launcher
	// EnvAllowlist names variables used when probing without a request.
	EnvAllowlist []string
	// ProbeDir is the absolute working directory for probes in Capabilities.
	// It defaults to the process working directory.
	ProbeDir string

	// ProbeArgs runs a non-interactive version/status command. ParseProbe
	// interprets it, must positively verify authentication (Supported) and
	// returns typed errors (e.g. authentication required). AcceptVersion
	// reports whether the exact installed version is verified. All three are
	// required: the adapter fails closed rather than assume either.
	ProbeArgs     []string
	ParseProbe    func(ProbeOutput) (ProbeResult, error)
	AcceptVersion func(version string) bool

	// BuildCommand builds the session command.
	BuildCommand func(CommandRequest) (Command, error)
	// SupportsResume declares that BuildCommand honors CommandRequest.Resume.
	SupportsResume bool
	// SessionIDKey (32+ bytes of operator-held key material, never a provider
	// credential) seals native session IDs into opaque exposed IDs. It is
	// required with SupportsResume so references survive restarts.
	SessionIDKey []byte
	// TeardownTimeout bounds waiting for a killed CLI's output to close; after
	// it the pipes are closed even if a descendant still holds them. Default 2s.
	TeardownTimeout time.Duration
	// NewParser returns a fresh parser per session. The default is the neutral
	// JSON-lines schema (NewJSONLParser(NeutralMapper)).
	NewParser func() Parser
	// Classify maps a failed process exit to a typed error. The default is
	// DefaultClassify.
	Classify func(ExitInfo) *workers.Error
	// Redact scrubs untrusted text before it is emitted. It runs after the
	// built-in token redaction.
	Redact func(string) string
	// Mediation, when set, declares permission requests and pausing.
	Mediation *Mediation

	// Capability declarations merged over the adapter defaults.
	Features          map[workers.Feature]workers.Support
	Events            map[workers.EventKind]workers.Support
	UsageSignals      []workers.SignalCapability
	QuotaSignals      []workers.SignalCapability
	RateLimitSignals  []workers.SignalCapability
	ControlLimits     string
	ResumeNote        string
	CancellationBound time.Duration
	TestedRange       string
	AdapterVersion    string
	VerifiedAt        time.Time

	Logger *slog.Logger
}

// ExitInfo describes how the process ended, for error classification. Stderr is
// a bounded tail used only to classify; it must never be copied into errors.
type ExitInfo struct {
	Err      error
	Stderr   string
	Resuming bool
}
