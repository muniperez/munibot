// Package domain defines MuniBot's entities, identifiers, the job and task
// state machines, and typed errors.
//
// The package is pure: it depends only on the standard library and
// github.com/google/uuid and performs no I/O. Adapters and services exchange
// these types through the interfaces in internal/ports.
//
// Ownership rules (docs/specs/auth.md):
//   - Every workspace-owned business record embeds [Ownership], carrying a
//     non-zero WorkspaceID and OwnerID from creation. OwnerID is the user who
//     owns the record, not the last editor or the service identity.
//   - Identity-directory records (User, Principal) and the Workspace root are
//     not workspace-owned business records and do not embed Ownership.
//   - Memberships are authorization associations identified by
//     (WorkspaceID, UserID).
//
// Optional values use their zero value to mean "absent": a zero ID
// ([ID.IsZero]), a zero time.Time, or an empty string. Optional nested
// structures are pointers.
package domain
