package workers

import "time"

type EventKind string

const (
	EventSessionStarted      EventKind = "session_started"
	EventSessionResumed      EventKind = "session_resumed"
	EventSessionFinished     EventKind = "session_finished"
	EventAssistantMessage    EventKind = "assistant_message"
	EventProgress            EventKind = "progress"
	EventToolActivity        EventKind = "tool_activity"
	EventPermissionRequested EventKind = "permission_requested"
	EventUsage               EventKind = "usage"
	EventQuota               EventKind = "quota"
	EventRateLimited         EventKind = "rate_limited"
	EventDiagnostic          EventKind = "diagnostic"
	EventHeartbeat           EventKind = "heartbeat"
)

// MaxEventBytes is the upper bound on the JSON encoding of one normalized event.
// Adapters must bound raw input before decoding and sanitize before emitting.
const MaxEventBytes = 64 * 1024

// Event holds only the payload matching its kind. Text and optional provider
// metadata are untrusted even after adapter sanitization; callers must apply
// their own redaction policy before persistence.
type Event struct {
	SessionID       SessionID          `json:"session_id"`
	Sequence        uint64             `json:"sequence"`
	Timestamp       time.Time          `json:"timestamp"`
	Kind            EventKind          `json:"kind"`
	ProviderEventID string             `json:"provider_event_id,omitempty"`
	Text            string             `json:"text,omitempty"`
	Tool            *ToolActivity      `json:"tool,omitempty"`
	Permission      *PermissionRequest `json:"permission,omitempty"`
	Usage           *Usage             `json:"usage,omitempty"`
	Limit           *Limit             `json:"limit,omitempty"`
	Diagnostic      *Diagnostic        `json:"diagnostic,omitempty"`
	Result          *SessionResult     `json:"result,omitempty"`
}

type ToolActivity struct {
	Name    string
	Summary string
}

type PermissionRequest struct {
	ID        string
	Operation string
	Resource  string
	Required  bool
	ExpiresAt time.Time
}

type Provenance string

const (
	SourceUnknown  Provenance = ""
	SourceProvider Provenance = "provider"
	SourceEstimate Provenance = "estimate"
)

// Pointer measurements distinguish absent data from a reported zero.
type Usage struct {
	Input, Output *int64
	Unit          string
	Cost          *string // Exact decimal, only if explicitly reported.
	Currency      string
	Source        Provenance
	IntervalStart time.Time
	IntervalEnd   time.Time
	Complete      Support
}

// Limit describes a quota or rate limit. RetryAfter and ResetAt are absent
// unless the provider reported them.
type Limit struct {
	Remaining  *int64
	Maximum    *int64
	Unit       string
	ResetAt    *time.Time
	RetryAfter *time.Duration
	Source     Provenance
	Confidence string
}

type Diagnostic struct {
	Message      string
	ProviderCode string
}

type Outcome string

const (
	OutcomeSuccess    Outcome = "success"
	OutcomeIncomplete Outcome = "incomplete"
	OutcomeFailed     Outcome = "failed"
)

type SessionResult struct {
	Outcome          Outcome
	Error            *Error `json:",omitempty"`
	CleanupUncertain bool
}
