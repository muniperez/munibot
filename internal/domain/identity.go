package domain

import "time"

// Provider is an identity issuer namespace (not merely a protocol). A future
// OIDC provider includes its issuer, for example "oidc:https://issuer".
type Provider string

// Built-in identity providers.
const (
	ProviderTailscale Provider = "tailscale"
	ProviderDiscord   Provider = "discord"
	ProviderGitHub    Provider = "github"
)

// ExternalIdentity is the result of authenticating a source request. Subject
// is the provider's stable, opaque, case-sensitive user identifier. Display
// fields are mutable profile data and must never be used as identity keys or
// for authorization. It carries no role or workspace grant.
type ExternalIdentity struct {
	Provider    Provider
	Subject     string
	DisplayName string
	LoginName   string
}

// Validate rejects an identity without a provider or subject.
func (x ExternalIdentity) Validate() error {
	if x.Provider == "" || x.Subject == "" {
		return Permanent(KindUnauthenticated, "identity_incomplete", "identity is missing provider or subject", nil)
	}
	return nil
}

// User is the internal person record used as the authorization actor and
// ownership reference. It has no provider-specific login key.
type User struct {
	ID         UserID
	CreatedAt  time.Time
	DisabledAt time.Time
}

// Active reports whether the user is enabled.
func (u User) Active() bool { return !u.ID.IsZero() && u.DisabledAt.IsZero() }

// Principal links exactly one (Provider, ExternalSubject) pair to one user.
// The pair is globally unique, including when the principal is disabled.
type Principal struct {
	ID               PrincipalID
	UserID           UserID
	Provider         Provider
	ExternalSubject  string
	DisplayName      string
	LoginName        string
	ProfileUpdatedAt time.Time
	CreatedAt        time.Time
	DisabledAt       time.Time
}

// Active reports whether the principal is enabled.
func (p Principal) Active() bool { return !p.ID.IsZero() && p.DisabledAt.IsZero() }

// Workspace is an authorization and data-isolation boundary. Its ID is the
// workspace_id of every record it scopes.
type Workspace struct {
	ID              WorkspaceID
	Name            string
	CreatedAt       time.Time
	CreatedByUserID UserID
}

// Role is a workspace membership role.
type Role string

// Workspace roles (docs/specs/auth.md Role and action matrix).
const (
	RoleOwner    Role = "owner"
	RoleOperator Role = "operator"
	RoleViewer   Role = "viewer"
)

// Valid reports whether r is a defined role. Unknown roles fail closed.
func (r Role) Valid() bool {
	switch r {
	case RoleOwner, RoleOperator, RoleViewer:
		return true
	}
	return false
}

// ParseRole parses a role, rejecting unknown values.
func ParseRole(s string) (Role, error) {
	r := Role(s)
	if !r.Valid() {
		return "", Permanent(KindInvalid, "unknown_role", "unknown role", nil)
	}
	return r, nil
}

// Membership grants a user a role in one workspace. It is unique per
// (WorkspaceID, UserID). A revoked membership grants nothing. Every usable
// workspace keeps at least one active owner.
type Membership struct {
	WorkspaceID     WorkspaceID
	UserID          UserID
	Role            Role
	CreatedAt       time.Time
	CreatedByUserID UserID
	RevokedAt       time.Time
}

// Active reports whether the membership currently grants its role.
func (m Membership) Active() bool { return m.Role.Valid() && m.RevokedAt.IsZero() }

// Actor is the resolved, immutable context on whose behalf work runs. It is
// derived by the control plane from an authenticated identity and a trusted
// binding, never from message or repository content. Asynchronous work
// carries the initiating Actor forward and is re-authorized before
// protected actions.
type Actor struct {
	UserID      UserID
	PrincipalID PrincipalID
	WorkspaceID WorkspaceID
}

// Validate requires a user and workspace.
func (a Actor) Validate() error {
	if a.UserID.IsZero() || a.WorkspaceID.IsZero() {
		return Permanent(KindInvalid, "actor_incomplete", "actor requires user and workspace", nil)
	}
	return nil
}

// Ownership is embedded in every workspace-owned business record.
type Ownership struct {
	WorkspaceID WorkspaceID
	OwnerID     UserID
}

// Validate requires both a workspace and owner.
func (o Ownership) Validate() error {
	if o.WorkspaceID.IsZero() || o.OwnerID.IsZero() {
		return Permanent(KindInvalid, "ownership_incomplete", "record requires workspace_id and owner_id", nil)
	}
	return nil
}

// CheckWorkspace returns ErrNotFound when the record is outside ws, so a
// cross-workspace reference never reveals whether the target exists.
func (o Ownership) CheckWorkspace(ws WorkspaceID) error {
	if ws.IsZero() || o.WorkspaceID != ws {
		return Permanent(KindNotFound, "not_found", "not found", nil)
	}
	return nil
}
