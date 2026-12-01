package ports

import (
	"context"
	"net/http"
	"time"

	"github.com/muniperez/munibot/internal/domain"
)

// WakeupKind identifies the handler for a durable wake-up.
type WakeupKind string

// Wake-up kinds.
const (
	// WakeJobAdvance asks the orchestrator to reload a job and advance it.
	WakeJobAdvance WakeupKind = "job.advance"
	// WakeGateExpire checks an open gate's expiry deadline.
	WakeGateExpire WakeupKind = "gate.expire"
	// WakeDeliveryReconcile reconciles or retries an external effect.
	WakeDeliveryReconcile WakeupKind = "delivery.reconcile"
	// WakeNotify delivers a job status notification.
	WakeNotify WakeupKind = "notify.job"
	// WakeChatTurn runs a pending manager chat turn.
	WakeChatTurn WakeupKind = "chat.turn"
)

// Wakeup is a durable queue message. It carries references only; consumers
// reload current state and must treat duplicates and stale wake-ups as
// harmless.
type Wakeup struct {
	Kind        WakeupKind
	WorkspaceID domain.WorkspaceID
	// OwnerID is the owner of the target, copied by trusted code from the
	// stored record. It is required for WakeChatTurn, whose target is only
	// readable within (WorkspaceID, OwnerID).
	OwnerID domain.UserID
	// TargetID is the referenced record (job, delivery, chat message).
	TargetID string
	// RunAt is the earliest delivery time; zero means now.
	RunAt time.Time
	// UniqueKey, if set, deduplicates pending wake-ups with the same key.
	UniqueKey string
}

// Queue enqueues durable wake-ups. Called within [TxRunner.InTx], the
// enqueue commits or rolls back with the transaction.
type Queue interface {
	Enqueue(ctx context.Context, w ...Wakeup) error
}

// Link is a named URL in a notification.
type Link struct {
	Label string
	URL   string
}

// JobNotification is a status update for a job's channel destinations
// (Discord status thread, GitHub status comment). Seq is the job event
// sequence; adapters must not overwrite a newer delivered Seq.
type JobNotification struct {
	domain.Ownership
	JobID  domain.JobID
	Seq    int64
	State  domain.JobState
	Source domain.SourceRef
	// Summary, HoldReason, and NextStep are safe, redacted text.
	Summary    string
	HoldReason string
	NextStep   string
	// GateKind is set while a gate is open.
	GateKind domain.GateKind
	Links    []Link
}

// ChatReply is an assistant reply. Adapters deliver it only to Route, the
// private destination verified and persisted when the user turn was
// admitted; never to the turn's (possibly shared) source location.
type ChatReply struct {
	Message domain.ChatMessage
	Route   domain.ReplyRoute
}

// Notifier delivers notifications to a channel. Delivery failures are
// retried independently and never decide job state.
type Notifier interface {
	NotifyJob(ctx context.Context, n JobNotification) error
	NotifyChat(ctx context.Context, r ChatReply) error
}

// Authenticator verifies a source request of type R and returns its stable
// external identity. It never returns a role or workspace grant. A missing
// or invalid identity returns domain.ErrUnauthenticated; provider or
// verification failures must never yield an anonymous or privileged
// identity. The console uses Authenticator[*http.Request].
type Authenticator[R any] interface {
	Authenticate(ctx context.Context, req R) (domain.ExternalIdentity, error)
}

// HTTPAuthenticator authenticates console HTTP requests.
type HTTPAuthenticator = Authenticator[*http.Request]

// ResolvedPrincipal is the result of principal resolution.
type ResolvedPrincipal struct {
	Principal domain.Principal
	User      domain.User
}

// PrincipalResolver maps an exact (provider, subject) pair to an active
// principal and user. Unknown or disabled principals and users return
// domain.ErrPermissionDenied (generic, no account disclosure).
type PrincipalResolver interface {
	ResolvePrincipal(ctx context.Context, id domain.ExternalIdentity) (ResolvedPrincipal, error)
}

// AuthzRequest asks whether user may perform action in workspace.
type AuthzRequest struct {
	UserID      domain.UserID
	WorkspaceID domain.WorkspaceID
	Action      domain.Action
	TargetType  string
	TargetID    string
	Source      domain.SourceRef
}

// Authorizer applies the workspace role policy. It returns nil to allow,
// domain.ErrPermissionDenied to deny (including unknown actions and missing
// or revoked memberships), or domain.ErrUnavailable when authorization
// data is unavailable; callers must fail closed on any error.
type Authorizer interface {
	Authorize(ctx context.Context, req AuthzRequest) error
}
