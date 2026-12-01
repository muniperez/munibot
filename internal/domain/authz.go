package domain

import "time"

// Action is a control-plane action subject to authorization. Actions not
// defined here are denied. The role grants for each action are implemented
// by the authorization policy (internal/auth), following
// docs/specs/auth.md Role and action matrix. Reading secrets is never an
// action and is never granted.
type Action string

// Authorizable actions.
const (
	// ActionRead reads workspace records, job status, and non-secret results.
	ActionRead Action = "workspace.read"
	// ActionChat uses manager chat and reads the caller's own history.
	ActionChat Action = "chat.use"
	// ActionSubmitWork creates a request and job.
	ActionSubmitWork Action = "job.submit"
	// ActionCancelJob cancels a job.
	ActionCancelJob Action = "job.cancel"
	// ActionRetryJob retries a blocked job.
	ActionRetryJob Action = "job.retry"
	// ActionDecideGate approves, rejects, or requests revision at a gate.
	ActionDecideGate Action = "gate.decide"
	// ActionPublish performs an authorized GitHub write for a job.
	ActionPublish Action = "job.publish"
	// ActionConfigureWorkspace changes workspace policy, projects, or integrations.
	ActionConfigureWorkspace Action = "workspace.configure"
	// ActionManageMembers adds, revokes, or changes memberships and roles.
	ActionManageMembers Action = "membership.manage"
	// ActionTransferOwnership transfers ownership or removes an owner.
	ActionTransferOwnership Action = "ownership.transfer"
)

// Valid reports whether a is a defined action.
func (a Action) Valid() bool {
	switch a {
	case ActionRead, ActionChat, ActionSubmitWork, ActionCancelJob, ActionRetryJob,
		ActionDecideGate, ActionPublish, ActionConfigureWorkspace, ActionManageMembers,
		ActionTransferOwnership:
		return true
	}
	return false
}

// Decision is the outcome recorded for an authorization or approval.
type Decision string

// Decisions.
const (
	DecisionAllow Decision = "allow"
	DecisionDeny  Decision = "deny"
)

// AuditEvent is an append-only security audit record. WorkspaceID is absent
// when the event has no resolved workspace, and ActorUserID is absent for
// unauthenticated denials. Never store tokens, secrets, full authentication
// assertions, or unnecessary profile data.
type AuditEvent struct {
	ID          AuditEventID
	WorkspaceID WorkspaceID
	ActorUserID UserID
	// Action is an [Action] or another audited operation such as
	// "identity.link" or "github.push".
	Action     string
	TargetType string
	TargetID   string
	Decision   Decision
	ReasonCode string
	Source     SourceRef
	OccurredAt time.Time
}
