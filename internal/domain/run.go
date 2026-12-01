package domain

import "time"

// RunKind is the role of a worker session attempt.
type RunKind string

// Run kinds.
const (
	RunPlanner  RunKind = "planner"
	RunWorker   RunKind = "worker"
	RunReviewer RunKind = "reviewer"
	RunChat     RunKind = "chat"
)

// RunStatus is the status of one attempt.
type RunStatus string

// Run statuses.
const (
	RunStarting  RunStatus = "starting"
	RunRunning   RunStatus = "running"
	RunSucceeded RunStatus = "succeeded"
	// RunIncomplete: the session ended without completing (e.g. quota stop).
	RunIncomplete RunStatus = "incomplete"
	RunFailed     RunStatus = "failed"
	RunCancelled  RunStatus = "cancelled"
	// RunAbandoned: recovery found the attempt's lease expired and the
	// process stopped without a terminal event.
	RunAbandoned RunStatus = "abandoned"
)

// Terminal reports whether the run status is final.
func (s RunStatus) Terminal() bool {
	switch s {
	case RunSucceeded, RunIncomplete, RunFailed, RunCancelled, RunAbandoned:
		return true
	}
	return false
}

// Run is one worker session attempt. Resource ownership (sandbox, worktree,
// branch) is persisted before the resources are created so recovery can
// reconcile them.
type Run struct {
	ID RunID
	Ownership
	// JobID is absent for chat runs; SubtaskID is absent for planner,
	// reviewer, and chat runs.
	JobID     JobID
	SubtaskID SubtaskID
	Kind      RunKind
	Attempt   int
	Version   int64

	Requested       WorkerRoute
	Selected        WorkerRoute
	SelectionReason string
	CLIVersion      string
	// SessionRef is the adapter's opaque session reference, if resumable.
	SessionRef string

	SandboxID    string
	WorktreePath string
	Branch       string
	// CheckpointSHA is the last verified durable commit.
	CheckpointSHA string
	LastEventSeq  int64

	Status RunStatus
	// FailureCategory is a typed worker error category, if any.
	FailureCategory string
	StartedAt       time.Time
	FinishedAt      time.Time
}

// Lease is a database-backed claim with a fencing token. OwnerID is the
// user who owns the leased resource (ownership semantics); Holder is the
// process instance holding the claim. Stale holders are fenced by Token:
// fenced writes commit only while the lease is unexpired and still carries
// that token.
type Lease struct {
	Key       LeaseKey
	OwnerID   UserID
	Holder    string
	Token     int64
	ExpiresAt time.Time
}

// Fence proves a writer holds a lease. It is checked atomically with the
// write it guards.
type Fence struct {
	Key   LeaseKey
	Token int64
}

// IsZero reports whether f carries no lease.
func (f Fence) IsZero() bool { return f.Token == 0 }

// Fence returns the fence for l.
func (l Lease) Fence() Fence { return Fence{Key: l.Key, Token: l.Token} }

// LeaseKey names a leased resource within a workspace, for example
// {ws, "job", jobID} or {ws, "run", runID}.
type LeaseKey struct {
	WorkspaceID WorkspaceID
	Kind        string
	ID          string
}

// Default lease timings (docs/specs/orchestration.md Recovery).
const (
	DefaultLeaseTTL       = 60 * time.Second
	DefaultLeaseHeartbeat = 20 * time.Second
)

// WorkerEvent is a bounded, redacted, persisted worker session event. Kind is
// the worker event kind name from internal/workers (e.g. "Progress",
// "PermissionRequested"). Events are unique per (RunID, Seq).
type WorkerEvent struct {
	RunID RunID
	Ownership
	Seq             int64
	Kind            string
	ProviderEventID string
	// Summary is redacted, bounded, untrusted text.
	Summary string
	// Attributes holds small, redacted structured fields.
	Attributes map[string]string
	At         time.Time
}

// ArtifactKind classifies a result artifact.
type ArtifactKind string

// Artifact kinds.
const (
	ArtifactBranch      ArtifactKind = "branch"
	ArtifactCommit      ArtifactKind = "commit"
	ArtifactPullRequest ArtifactKind = "pull_request"
	ArtifactCheckResult ArtifactKind = "check_result"
	ArtifactReview      ArtifactKind = "review"
	ArtifactLog         ArtifactKind = "log"
	ArtifactPatch       ArtifactKind = "patch"
)

// Artifact references a job result: a branch, commit, PR, check summary,
// review verdict, or a link to a bounded log. Large or sensitive content is
// referenced by URI, not copied.
type Artifact struct {
	ID ArtifactID
	Ownership
	JobID JobID
	RunID RunID
	Kind  ArtifactKind
	// Ref is a branch name, SHA, or URL depending on Kind.
	Ref        string
	Summary    string
	URI        string
	Attributes map[string]string
	CreatedAt  time.Time
}

// EffectKind is the kind of external side effect.
type EffectKind string

// Effect kinds.
const (
	EffectPushBranch    EffectKind = "push_branch"
	EffectDraftPR       EffectKind = "draft_pr"
	EffectIssueComment  EffectKind = "issue_comment"
	EffectDiscordThread EffectKind = "discord_thread"
	EffectDiscordStatus EffectKind = "discord_status"
)

// DeliveryStatus is the state of an external effect intent.
type DeliveryStatus string

// Delivery statuses.
const (
	DeliveryPending   DeliveryStatus = "pending"
	DeliveryUncertain DeliveryStatus = "uncertain"
	DeliveryConfirmed DeliveryStatus = "confirmed"
)

// Delivery is the intent record persisted before an external write, unique
// per (WorkspaceID, JobID, Effect). On retry, reconcile the remote state by
// marker before writing again.
type Delivery struct {
	ID DeliveryID
	Ownership
	JobID   JobID
	Effect  EffectKind
	Version int64
	// Target is the remote target, e.g. "owner/repo#refs/heads/...".
	Target string
	// ExpectedRevision is the SHA or content revision to apply.
	ExpectedRevision string
	Status           DeliveryStatus
	// AppliedSeq is the last job event sequence reflected by an update.
	AppliedSeq int64
	// RemoteID, Number, and URL record the confirmed remote object.
	RemoteID  string
	Number    int
	URL       string
	CreatedAt time.Time
	UpdatedAt time.Time
}
