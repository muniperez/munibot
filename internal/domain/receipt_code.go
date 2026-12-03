package domain

import (
	"crypto/sha256"
	"time"
)

// ReceiptOutcome is the durable outcome of one inbound control-plane event.
type ReceiptOutcome string

// Receipt outcomes.
const (
	// ReceiptApplied: the action committed; replay returns its result.
	ReceiptApplied ReceiptOutcome = "applied"
	// ReceiptDenied: the action was definitively denied (unauthenticated,
	// unauthorized, unbound, stale gate, ...); replay returns the same denial
	// without re-evaluating it.
	ReceiptDenied ReceiptOutcome = "denied"
	// ReceiptIgnored: the event was valid but had no effect, e.g. an
	// unlabel with no matching job.
	ReceiptIgnored ReceiptOutcome = "ignored"
)

// Receipt records the result of one inbound event, unique per
// (WorkspaceID, Source.Source, Source.Key). It is committed in the same
// transaction as the action's effects, so a replay either finds the receipt
// and returns its result or re-runs an action that never committed.
// Transient failures (unavailable, internal) are never receipted.
//
// Receipts are workspace-owned system records: ActorUserID is the resolved
// user when known and is zero for events from unknown identities.
type Receipt struct {
	ID          ReceiptID
	WorkspaceID WorkspaceID
	Source      SourceRef
	// Action is the control-plane action, e.g. "gate.decide", "job.cancel",
	// or "github.unlabel".
	Action      string
	ActorUserID UserID
	Outcome     ReceiptOutcome
	// Code is the safe error code for denied outcomes.
	Code string
	// TargetType and TargetID identify the affected record, if any.
	TargetType string
	TargetID   string
	// JobEventSeq is the job event committed by the action, if any; replay
	// reports status as of that event.
	JobEventSeq int64
	CreatedAt   time.Time
}

// Validate checks required fields.
func (r Receipt) Validate() error {
	if r.ID.IsZero() || r.WorkspaceID.IsZero() || r.Action == "" {
		return Permanent(KindInvalid, "receipt_incomplete", "receipt requires id, workspace, and action", nil)
	}
	switch r.Outcome {
	case ReceiptApplied, ReceiptIgnored:
	case ReceiptDenied:
		if r.Code == "" {
			return Permanent(KindInvalid, "receipt_incomplete", "denied receipt requires a code", nil)
		}
	default:
		return Permanent(KindInvalid, "receipt_incomplete", "unknown receipt outcome", nil)
	}
	return r.Source.Validate()
}

// CodePurpose scopes a single-use code.
type CodePurpose string

// Code purposes.
const (
	// CodeOwnerEnrollment enrolls the first owner (docs/specs/seed.md).
	// It is issued before the workspace exists, so WorkspaceID may be zero.
	CodeOwnerEnrollment CodePurpose = "owner_enrollment"
	// CodeDiscordLink links a Discord identity to the issuing user.
	CodeDiscordLink CodePurpose = "discord_link"
)

// CodeHash is the SHA-256 digest of a single-use code. Codes are stored and
// looked up only by hash.
type CodeHash [32]byte

// HashCode hashes a code secret. Codes must carry enough entropy for an
// unsalted digest; short human-typed codes also rely on expiry and
// attempt limits enforced by the caller.
func HashCode(secret string) CodeHash { return sha256.Sum256([]byte(secret)) }

// OneTimeCode is an expiring, single-use code stored by hash, unique per
// Hash. OwnerID is the user the code acts for (the issuing user for a link
// code); it is zero for owner enrollment.
type OneTimeCode struct {
	ID          OneTimeCodeID
	Purpose     CodePurpose
	Hash        CodeHash
	WorkspaceID WorkspaceID
	OwnerID     UserID
	CreatedAt   time.Time
	ExpiresAt   time.Time
	// ConsumedAt is set once; a consumed code never validates again.
	ConsumedAt time.Time
}

// Validate checks required fields.
func (c OneTimeCode) Validate() error {
	if c.ID.IsZero() || c.Hash == (CodeHash{}) || c.ExpiresAt.IsZero() {
		return Permanent(KindInvalid, "code_incomplete", "code requires id, hash, and expiry", nil)
	}
	switch c.Purpose {
	case CodeOwnerEnrollment:
	case CodeDiscordLink:
		if err := (Ownership{WorkspaceID: c.WorkspaceID, OwnerID: c.OwnerID}).Validate(); err != nil {
			return err
		}
	default:
		return Permanent(KindInvalid, "unknown_code_purpose", "unknown code purpose", nil)
	}
	return nil
}

// Usable reports whether the code is unconsumed and unexpired at now.
func (c OneTimeCode) Usable(now time.Time) bool {
	return c.ConsumedAt.IsZero() && now.Before(c.ExpiresAt)
}
