package ports

import (
	"context"
	"time"

	"github.com/muniperez/munibot/internal/domain"
)

// ResourceOwner attributes sandbox and worktree resources to durable records
// so recovery reconciles only attributed resources.
type ResourceOwner struct {
	WorkspaceID domain.WorkspaceID
	JobID       domain.JobID
	SubtaskID   domain.SubtaskID
	RunID       domain.RunID
}

// WorktreeSpec requests an isolated checkout.
type WorktreeSpec struct {
	Owner      ResourceOwner
	Repository domain.Repository
	// Branch is the local branch to create, e.g. munibot/task/<job>/<task>.
	Branch string
	// StartSHA is the commit to check out.
	StartSHA string
}

// Worktree is an isolated checkout.
type Worktree struct {
	Owner   ResourceOwner
	Path    string
	Branch  string
	HeadSHA string
}

// WorktreeManager manages per-repository mirrors, per-task worktrees, and
// local refs. Only one live attempt owns a worktree.
type WorktreeManager interface {
	// FetchBase updates the mirror and resolves ref to a commit SHA.
	FetchBase(ctx context.Context, repo domain.Repository, ref string) (sha string, err error)
	// CreateWorktree creates a worktree; repeating the same spec returns
	// the existing worktree.
	CreateWorktree(ctx context.Context, spec WorktreeSpec) (Worktree, error)
	// RemoveWorktree removes a worktree. It refuses (domain.ErrFailedPrecondition)
	// when the worktree has unpreserved changes unless force is set.
	RemoveWorktree(ctx context.Context, path string, force bool) error
	// ListWorktrees lists attributed worktrees for reconciliation.
	ListWorktrees(ctx context.Context) ([]Worktree, error)
	// ResolveRef returns the commit SHA of a local ref in the mirror.
	ResolveRef(ctx context.Context, repo domain.Repository, ref string) (string, error)
	// UpdateRef moves a local ref from expectedOld to newSHA atomically
	// ("" expectedOld creates it); a mismatch returns domain.ErrConflict.
	UpdateRef(ctx context.Context, repo domain.Repository, ref, expectedOld, newSHA string) error
}

// NetworkPolicy selects a sandbox egress policy.
type NetworkPolicy string

// Network policies.
const (
	NetworkNone      NetworkPolicy = "none"
	NetworkAllowlist NetworkPolicy = "allowlist"
)

// SandboxLimits bounds a sandbox's resources.
type SandboxLimits struct {
	CPUs      float64
	MemoryMiB int64
	PIDs      int64
}

// SandboxSpec requests an isolated execution environment for one attempt
// or validation run.
type SandboxSpec struct {
	Owner        ResourceOwner
	Image        string
	WorktreePath string
	ReadOnly     bool
	// Provider is the worker provider ID whose isolated credential home is
	// mounted read-only; empty mounts no credentials.
	Provider string
	// CredentialRef is a non-secret reference to the provider account home.
	CredentialRef string
	Network       NetworkPolicy
	AllowedHosts  []string
	Limits        SandboxLimits
}

// Sandbox is a running sandbox.
type Sandbox struct {
	ID    string
	Owner ResourceOwner
}

// ExecSpec runs a trusted command (e.g. a configured check) in a sandbox.
type ExecSpec struct {
	Argv    []string
	Dir     string
	Env     map[string]string
	Timeout time.Duration
	// MaxOutputBytes bounds captured output.
	MaxOutputBytes int
}

// ExecResult is a bounded command result.
type ExecResult struct {
	ExitCode  int
	Output    string
	Truncated bool
	Duration  time.Duration
	TimedOut  bool
}

// SandboxManager manages per-attempt containers. It never exposes the
// Docker socket to the sandbox. Worker processes are launched through the
// internal/workers launcher contract, implemented by the sandbox adapter.
type SandboxManager interface {
	CreateSandbox(ctx context.Context, spec SandboxSpec) (Sandbox, error)
	Exec(ctx context.Context, id string, spec ExecSpec) (ExecResult, error)
	// StopSandbox signals, waits up to grace, then kills; it returns only
	// after the stop is confirmed. Stopping a stopped sandbox is a no-op.
	StopSandbox(ctx context.Context, id string, grace time.Duration) error
	RemoveSandbox(ctx context.Context, id string) error
	// ListSandboxes lists attributed sandboxes for reconciliation.
	ListSandboxes(ctx context.Context) ([]Sandbox, error)
}
