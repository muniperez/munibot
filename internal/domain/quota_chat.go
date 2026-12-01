package domain

import "time"

// UsageObservation is a bounded usage signal from a run, unique per
// (RunID, Seq). Value is meaningful only when Known; unknown usage is
// recorded explicitly rather than inferred.
type UsageObservation struct {
	ID UsageObservationID
	Ownership
	RunID       RunID
	Seq         int64
	Provider    string
	AccountRef  string
	Model       string
	ObservedAt  time.Time
	WindowStart time.Time
	WindowEnd   time.Time
	Known       bool
	Value       float64
	Unit        string
	// Provenance is "provider" for provider-reported values or "adapter"
	// for adapter estimates.
	Provenance string
	Complete   bool
}

// QuotaRecord is an active or cleared provider/account limit hold, unique per
// (WorkspaceID, Provider, AccountRef, Scope).
type QuotaRecord struct {
	ID QuotaRecordID
	Ownership
	Provider   string
	AccountRef string
	// Scope is the reported limit scope, e.g. a model or "provider".
	Scope   string
	Version int64
	// ResetAt is the reported reset/retry deadline; zero means unknown.
	ResetAt        time.Time
	LastObservedAt time.Time
	Source         string
	AffectedJobs   []JobID
	ClearedAt      time.Time
}

// Active reports whether the hold is in effect at now. A hold with an
// unknown reset stays active until cleared.
func (q QuotaRecord) Active(now time.Time) bool {
	if !q.ClearedAt.IsZero() {
		return false
	}
	return q.ResetAt.IsZero() || now.Before(q.ResetAt)
}

// ChatRole is the author role of a chat message.
type ChatRole string

// Chat roles.
const (
	ChatUser      ChatRole = "user"
	ChatAssistant ChatRole = "assistant"
)

// ChatStatus is the status of a chat message.
type ChatStatus string

// Chat statuses.
const (
	ChatPending   ChatStatus = "pending"
	ChatCompleted ChatStatus = "completed"
	ChatFailed    ChatStatus = "failed"
)

// ChatMessage is one ordered turn in a manager conversation. In v1 there is
// one conversation per (WorkspaceID, OwnerID); reads must be scoped by both
// so no member can read another member's transcript. Seq orders messages
// within the conversation. User messages are unique per Source key.
type ChatMessage struct {
	ID ChatMessageID
	Ownership
	Seq    int64
	Role   ChatRole
	Status ChatStatus
	// Content is bounded, redacted text.
	Content string
	Source  SourceRef
	// Route is the verified private destination for replies, persisted at
	// admission. Replies are delivered only to Route, never to Source.
	Route ReplyRoute
	// ReplyTo links an assistant message to its user message.
	ReplyTo ChatMessageID
	RunID   RunID
	// JobID optionally references a job whose summary was included.
	JobID       JobID
	CreatedAt   time.Time
	CompletedAt time.Time
}

// Chat history bounds for manager prompts.
const (
	ChatHistoryMaxExchanges = 20
	ChatHistoryMaxBytes     = 32 << 10
)

// ReplyRoute is a verified private reply destination for one user, such as
// the user's Discord DM channel or their console session. The adapter that
// verified it supplies it at admission; the control plane rejects a route
// whose Recipient is not the authenticated identity or that is not private.
type ReplyRoute struct {
	Source Source
	// Destination is the adapter-specific private destination, e.g. a
	// Discord DM channel ID or "console".
	Destination string
	// Recipient is the external identity the destination is private to.
	Recipient ExternalIdentity
	// Private is true only when the adapter verified the destination is
	// visible to Recipient alone.
	Private bool
}

// ValidateFor checks that r is a private route for id.
func (r ReplyRoute) ValidateFor(id ExternalIdentity) error {
	if r.Source == "" || r.Destination == "" {
		return Permanent(KindInvalid, "reply_route_incomplete", "chat requires a reply destination", nil)
	}
	if !r.Private || r.Recipient.Provider != id.Provider || r.Recipient.Subject != id.Subject || id.Subject == "" {
		return Permanent(KindPermissionDenied, "reply_route_not_private", "chat replies require a private destination for the caller", nil)
	}
	return nil
}
