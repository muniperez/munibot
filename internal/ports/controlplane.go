package ports

import (
	"context"

	"github.com/muniperez/munibot/internal/domain"
)

// Binding is the trusted location an inbound action arrived at; the control
// plane resolves it to a workspace (and default project) from configuration.
// Adapters never supply a workspace ID.
type Binding struct {
	Source domain.Source
	// Key is the configured location, e.g. a Discord channel ID, a GitHub
	// repository ID, or "console".
	Key string
}

// Inbound is the verified context every control-plane action carries.
type Inbound struct {
	Identity domain.ExternalIdentity
	Binding  Binding
	// Event is the stable source event; its Key is the idempotency key.
	Event domain.SourceRef
}

// SubmitWorkInput submits a work request.
type SubmitWorkInput struct {
	Inbound
	// ProjectID selects a project; zero uses the binding's unambiguous default.
	ProjectID domain.ProjectID
	Text      string
	Issue     *domain.IssueRef
	// Snapshot is set only by GitHub intake.
	Snapshot *domain.IssueSnapshot
}

// SubmitWorkResult identifies the request and job; replay returns the same IDs.
type SubmitWorkResult struct {
	RequestID domain.RequestID
	JobID     domain.JobID
	Created   bool
}

// GateDecisionInput decides an open gate.
type GateDecisionInput struct {
	Inbound
	JobID    domain.JobID
	Kind     domain.GateKind
	Token    string
	Decision domain.GateDecision
	// Feedback is required for GateRevise.
	Feedback string
}

// JobActionInput cancels or retries a job.
type JobActionInput struct {
	Inbound
	// JobID selects the job. GitHub unlabel cancellation instead sets Issue
	// and leaves JobID zero; the control plane resolves the issue's
	// nonterminal job and receipts the event (ignored when none exists).
	JobID  domain.JobID
	Issue  *domain.IssueRef
	Reason string
}

// ChatInput submits one manager chat turn for the caller's own conversation.
type ChatInput struct {
	Inbound
	// Route is the adapter-verified private reply destination for the
	// caller. Admission rejects a route that fails
	// [domain.ReplyRoute.ValidateFor] the authenticated identity, and
	// persists it on the user turn for reply delivery.
	Route domain.ReplyRoute
	Text  string
	// JobID optionally references a job from a bound job thread.
	JobID domain.JobID
}

// JobStatus is an authorized, safe projection of a job.
type JobStatus struct {
	JobID       domain.JobID
	WorkspaceID domain.WorkspaceID
	Version     int64
	Seq         int64
	State       domain.JobState
	Reason      string
	NextStep    string
	// Gate is set while a gate is open.
	Gate                *domain.Gate
	CancellationPending bool
	Links               []Link
}

// ControlPlane is the inbound port that Discord, GitHub intake, and the
// console call. Implementations authenticate the identity, resolve the
// binding, authorize, and commit durably; adapters hold no job state.
//
// Replay: every mutating action records a [domain.Receipt] for
// Inbound.Event in the same transaction as its effects, and a definitive
// denial (including denied GitHub label/unlabel events) records a denied
// receipt as its only write. Replaying the same event key returns the
// receipted result (or the same denial) without re-evaluating; conflicting
// decisions on a gate fail. Transient failures are not receipted and may be
// retried.
type ControlPlane interface {
	SubmitWork(ctx context.Context, in SubmitWorkInput) (SubmitWorkResult, error)
	DecideGate(ctx context.Context, in GateDecisionInput) (JobStatus, error)
	CancelJob(ctx context.Context, in JobActionInput) (JobStatus, error)
	RetryJob(ctx context.Context, in JobActionInput) (JobStatus, error)
	// Chat records the user turn and returns it pending; the assistant
	// reply is delivered through Notifier.NotifyChat.
	Chat(ctx context.Context, in ChatInput) (domain.ChatMessage, error)
	JobStatus(ctx context.Context, in Inbound, job domain.JobID) (JobStatus, error)
}
