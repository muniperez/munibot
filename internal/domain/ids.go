package domain

import (
	"database/sql/driver"
	"fmt"

	"github.com/google/uuid"
)

// idKind tags an [ID] with the entity it identifies so IDs of different
// entities cannot be mixed up at compile time.
type idKind interface{ kindName() string }

// ID is an opaque, UUID-backed identifier for an entity of kind K. Its zero
// value means "absent". Use the named aliases such as [UserID] and [JobID].
type ID[K idKind] struct{ u uuid.UUID }

// AnyID is satisfied by every entity ID type, for generic helpers such as
// [ParseID] and [IDFromUUID].
type AnyID interface {
	~struct{ u uuid.UUID }
}

// IDFromUUID converts a UUID into an entity ID.
func IDFromUUID[T AnyID](u uuid.UUID) T { return T(struct{ u uuid.UUID }{u}) }

// ParseID parses the canonical string form of an entity ID, for example
// domain.ParseID[domain.JobID](s). The nil UUID is rejected.
func ParseID[T AnyID](s string) (T, error) {
	u, err := uuid.Parse(s)
	if err != nil {
		var zero T
		return zero, Permanent(KindInvalid, "invalid_id", "invalid identifier", err)
	}
	if u == uuid.Nil {
		var zero T
		return zero, Permanent(KindInvalid, "invalid_id", "identifier must not be nil", nil)
	}
	return IDFromUUID[T](u), nil
}

// UUID returns the underlying UUID.
func (id ID[K]) UUID() uuid.UUID { return id.u }

// IsZero reports whether the ID is absent.
func (id ID[K]) IsZero() bool { return id.u == uuid.Nil }

// String returns the canonical UUID form, or "" for an absent ID.
func (id ID[K]) String() string {
	if id.IsZero() {
		return ""
	}
	return id.u.String()
}

// GoString includes the entity kind for debugging.
func (id ID[K]) GoString() string {
	var k K
	return fmt.Sprintf("%s(%s)", k.kindName(), id.u)
}

// MarshalText implements encoding.TextMarshaler. An absent ID encodes as "".
func (id ID[K]) MarshalText() ([]byte, error) { return []byte(id.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler. "" decodes to an absent ID.
func (id *ID[K]) UnmarshalText(b []byte) error {
	if len(b) == 0 {
		*id = ID[K]{}
		return nil
	}
	u, err := uuid.ParseBytes(b)
	if err != nil {
		return Permanent(KindInvalid, "invalid_id", "invalid identifier", err)
	}
	id.u = u
	return nil
}

// Value implements driver.Valuer. An absent ID is stored as NULL.
func (id ID[K]) Value() (driver.Value, error) {
	if id.IsZero() {
		return nil, nil
	}
	return id.u.String(), nil
}

// Scan implements sql.Scanner. NULL scans to an absent ID.
func (id *ID[K]) Scan(src any) error {
	if src == nil {
		*id = ID[K]{}
		return nil
	}
	var u uuid.UUID
	if err := u.Scan(src); err != nil {
		return fmt.Errorf("scan %T: %w", id, err)
	}
	id.u = u
	return nil
}

type (
	userKind        struct{}
	principalKind   struct{}
	workspaceKind   struct{}
	auditEventKind  struct{}
	projectKind     struct{}
	requestKind     struct{}
	jobKind         struct{}
	subtaskKind     struct{}
	runKind         struct{}
	artifactKind    struct{}
	deliveryKind    struct{}
	quotaKind       struct{}
	usageKind       struct{}
	chatMessageKind struct{}
	receiptKind     struct{}
	codeKind        struct{}
)

func (userKind) kindName() string        { return "UserID" }
func (principalKind) kindName() string   { return "PrincipalID" }
func (workspaceKind) kindName() string   { return "WorkspaceID" }
func (auditEventKind) kindName() string  { return "AuditEventID" }
func (projectKind) kindName() string     { return "ProjectID" }
func (requestKind) kindName() string     { return "RequestID" }
func (jobKind) kindName() string         { return "JobID" }
func (subtaskKind) kindName() string     { return "SubtaskID" }
func (runKind) kindName() string         { return "RunID" }
func (artifactKind) kindName() string    { return "ArtifactID" }
func (deliveryKind) kindName() string    { return "DeliveryID" }
func (quotaKind) kindName() string       { return "QuotaRecordID" }
func (usageKind) kindName() string       { return "UsageObservationID" }
func (chatMessageKind) kindName() string { return "ChatMessageID" }
func (receiptKind) kindName() string     { return "ReceiptID" }
func (codeKind) kindName() string        { return "OneTimeCodeID" }

// Entity identifiers.
type (
	UserID             = ID[userKind]
	PrincipalID        = ID[principalKind]
	WorkspaceID        = ID[workspaceKind]
	AuditEventID       = ID[auditEventKind]
	ProjectID          = ID[projectKind]
	RequestID          = ID[requestKind]
	JobID              = ID[jobKind]
	SubtaskID          = ID[subtaskKind]
	RunID              = ID[runKind]
	ArtifactID         = ID[artifactKind]
	DeliveryID         = ID[deliveryKind]
	QuotaRecordID      = ID[quotaKind]
	UsageObservationID = ID[usageKind]
	ChatMessageID      = ID[chatMessageKind]
	ReceiptID          = ID[receiptKind]
	OneTimeCodeID      = ID[codeKind]
)
