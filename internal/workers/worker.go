// Package workers defines the provider-neutral boundary between orchestration
// and native CLI adapters. The caller authorizes every request and owns durable
// state, retries, and publishing. Adapters own only the selected CLI session.
package workers

import (
	"context"
	"path/filepath"
	"time"
)

type (
	ProviderID    string
	Transport     string
	TaskID        string
	AttemptID     string
	WorkspaceID   string
	SessionID     string
	CredentialRef string
)

const (
	ProviderClaudeCode ProviderID = "claude-code"
	ProviderCodex      ProviderID = "codex"
	ProviderCopilot    ProviderID = "copilot"
	ProviderGemini     ProviderID = "gemini"
	ProviderGrok       ProviderID = "grok"
	ProviderMuse       ProviderID = "muse"
	ProviderOpenCode   ProviderID = "opencode"

	// ACP is reserved. All other nonempty transports name a specific headless mode.
	ACP Transport = "acp"
)

// Worker is configured for one transport and account, and performs no fallback.
// Start and Resume return only after startup checks pass or a typed error occurs.
// The supplied context governs both startup and the lifetime of the session.
type Worker interface {
	ID() ProviderID
	Capabilities(context.Context) (Capabilities, error)
	Start(context.Context, StartRequest) (Session, error)
	Resume(context.Context, ResumeRequest) (Session, error)
}

// Session owns one attempt's local resources. The caller must drain Events
// through its single terminal event and channel closure. Close and Cancel are
// idempotent and safe to call concurrently with the event drain.
type Session interface {
	ID() SessionID
	Events() <-chan Event
	RespondPermission(ctx context.Context, requestID string, decision PermissionDecision) error
	Cancel(context.Context, CancelReason) error
	Close() error
}

type Role string

const (
	RoleManager   Role = "manager"
	RoleDelegated Role = "delegated"
)

type ApprovalMode string

const (
	ApprovalNone           ApprovalMode = "none"
	ApprovalPlan           ApprovalMode = "plan"
	ApprovalPlanAndPublish ApprovalMode = "plan_and_publish"
)

type PolicyContext struct {
	Role Role
	// The zero approval mode is equivalent to ApprovalNone.
	ApprovalMode               ApprovalMode
	RequirePermissionMediation bool
}

type ResourceLimits struct {
	StartupTimeout time.Duration
	SessionTimeout time.Duration
	Deadline       time.Time
	MaxOutputBytes int64
	MaxProcesses   int
}

// StartRequest contains an already authorized task and worktree. EnvAllowlist
// contains names, not values; CredentialRef is an opaque account reference, not
// credential material. Neither prompts nor runtime arguments may contain secrets.
type StartRequest struct {
	Provider           ProviderID
	Transport          Transport
	Model              string
	WorkspaceID        WorkspaceID
	TaskID             TaskID
	AttemptID          AttemptID
	WorkingDir         string
	RepositoryScope    []string
	RepositoryRevision string
	Prompt             string
	AcceptanceCriteria []string
	EnvAllowlist       []string
	Limits             ResourceLimits
	CredentialRef      CredentialRef
	Policy             PolicyContext
	// Finalize, if set, is called after a successful turn while the agent's
	// sandbox is still alive, by adapters whose teardown may stop that
	// sandbox (ACP terminates its long-lived process). An error fails the
	// session. Callers must still finalize themselves if it was not called.
	Finalize func(context.Context) error `json:"-"`
}

// Validate checks request shape, not authorization. Adapters still verify that
// the request matches their configured provider, transport and account.
func (r StartRequest) Validate() error {
	fail := func(diagnostic string) error {
		return &Error{Kind: ErrConfigurationInvalid, Provider: r.Provider, Transport: r.Transport, Diagnostic: diagnostic}
	}
	if r.Provider == "" || r.Transport == "" || r.WorkspaceID == "" || r.TaskID == "" ||
		r.AttemptID == "" || !filepath.IsAbs(r.WorkingDir) {
		return fail("start requires selected provider, transport and authorized workspace, task, attempt and absolute worktree")
	}
	switch r.Policy.ApprovalMode {
	case "", ApprovalNone, ApprovalPlan, ApprovalPlanAndPublish:
	default:
		return fail("unrecognized approval mode")
	}
	switch r.Policy.Role {
	case RoleManager, RoleDelegated:
	default:
		return fail("unrecognized session role")
	}
	if r.Limits.StartupTimeout < 0 || r.Limits.SessionTimeout < 0 || r.Limits.MaxOutputBytes < 0 || r.Limits.MaxProcesses < 0 {
		return fail("resource limits cannot be negative")
	}
	return nil
}

// ResumeRequest names the durable reference and the authorized new attempt.
// Resume must not create a replacement CLI conversation if restoration fails.
type ResumeRequest struct {
	StartRequest
	Reference SessionReference
}

// SessionReference is saved by the caller alongside the previous attempt. The
// adapter verifies the account, workspace, repository revision and runtime
// identity against restored state before continuing the conversation.
type SessionReference struct {
	ID                 SessionID
	WorkspaceID        WorkspaceID
	TaskID             TaskID
	AttemptID          AttemptID
	WorkingDir         string
	RepositoryRevision string
	CredentialRef      CredentialRef
	Provider           ProviderID
	Transport          Transport
	CLIVersion         string
	Model              string
	LastSequence       uint64
}

type PermissionDecision string

const (
	PermissionAllow PermissionDecision = "allow"
	PermissionDeny  PermissionDecision = "deny"
)

type CancelReason string

const (
	CancelRequested CancelReason = "requested"
	CancelDeadline  CancelReason = "deadline"
	CancelShutdown  CancelReason = "shutdown"
)
