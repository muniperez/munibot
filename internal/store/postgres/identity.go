package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/muniperez/munibot/internal/auth/link"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// Postgres error codes handled by the identity repositories.
const (
	pgUniqueViolation     = "23505"
	pgForeignKeyViolation = "23503"
	pgSerializationFail   = "40001"
)

// UserStore implements [ports.UserRepository].
type UserStore struct{ db *DB }

// PrincipalStore implements [ports.PrincipalRepository].
type PrincipalStore struct{ db *DB }

// WorkspaceStore implements [ports.WorkspaceRepository].
type WorkspaceStore struct{ db *DB }

// MembershipStore implements [ports.MembershipRepository].
type MembershipStore struct{ db *DB }

// AuditStore implements [ports.AuditRepository]. The table is append-only
// at the database level.
type AuditStore struct{ db *DB }

// CodeStore implements [ports.CodeRepository].
type CodeStore struct{ db *DB }

var (
	_ ports.UserRepository       = (*UserStore)(nil)
	_ ports.PrincipalRepository  = (*PrincipalStore)(nil)
	_ link.PrincipalDisabler     = (*PrincipalStore)(nil)
	_ ports.WorkspaceRepository  = (*WorkspaceStore)(nil)
	_ ports.MembershipRepository = (*MembershipStore)(nil)
	_ ports.AuditRepository      = (*AuditStore)(nil)
	_ ports.CodeRepository       = (*CodeStore)(nil)
)

// NewUserStore returns a user repository backed by db.
func NewUserStore(db *DB) *UserStore { return &UserStore{db} }

// NewPrincipalStore returns a principal repository backed by db.
func NewPrincipalStore(db *DB) *PrincipalStore { return &PrincipalStore{db} }

// NewWorkspaceStore returns a workspace repository backed by db.
func NewWorkspaceStore(db *DB) *WorkspaceStore { return &WorkspaceStore{db} }

// NewMembershipStore returns a membership repository backed by db.
func NewMembershipStore(db *DB) *MembershipStore { return &MembershipStore{db} }

// NewAuditStore returns an audit repository backed by db.
func NewAuditStore(db *DB) *AuditStore { return &AuditStore{db} }

// NewCodeStore returns a one-time code repository backed by db.
func NewCodeStore(db *DB) *CodeStore { return &CodeStore{db} }

func notFound() error {
	return domain.Permanent(domain.KindNotFound, "not_found", "not found", nil)
}

// mapErr converts pgx errors to domain errors; other errors are wrapped.
func mapErr(op string, err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound()
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgUniqueViolation:
			return domain.Permanent(domain.KindConflict, "already_exists", "record already exists", err)
		case pgSerializationFail:
			return domain.Transient(domain.KindConflict, "concurrent_update", "concurrent update; retry", err)
		case pgForeignKeyViolation:
			return domain.Permanent(domain.KindInvalid, "unknown_reference", "referenced record does not exist", err)
		}
	}
	return fmt.Errorf("%s: %w", op, err)
}

// nullTime maps the zero time to NULL.
func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func timeOrZero(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// Users

// CreateUser inserts u. A zero CreatedAt defaults to the database time.
func (s *UserStore) CreateUser(ctx context.Context, u domain.User) error {
	if u.ID.IsZero() {
		return domain.Permanent(domain.KindInvalid, "user_incomplete", "user requires an id", nil)
	}
	_, err := s.db.Querier(ctx).Exec(ctx,
		`INSERT INTO users (id, created_at, disabled_at) VALUES ($1, COALESCE($2, now()), $3)`,
		u.ID, nullTime(u.CreatedAt), nullTime(u.DisabledAt))
	if err != nil {
		return mapErr("create user", err)
	}
	return nil
}

// GetUser returns the user or domain.ErrNotFound.
func (s *UserStore) GetUser(ctx context.Context, id domain.UserID) (domain.User, error) {
	var u domain.User
	var disabled *time.Time
	err := s.db.Querier(ctx).QueryRow(ctx,
		`SELECT id, created_at, disabled_at FROM users WHERE id = $1`, id).
		Scan(&u.ID, &u.CreatedAt, &disabled)
	if err != nil {
		return domain.User{}, mapErr("get user", err)
	}
	u.DisabledAt = timeOrZero(disabled)
	return u, nil
}

// Principals

const principalColumns = `id, user_id, provider, external_subject, display_name, login_name,
	profile_updated_at, created_at, disabled_at`

func scanPrincipal(row pgx.Row) (domain.Principal, error) {
	var p domain.Principal
	var provider string
	var profileAt, disabled *time.Time
	err := row.Scan(&p.ID, &p.UserID, &provider, &p.ExternalSubject, &p.DisplayName, &p.LoginName,
		&profileAt, &p.CreatedAt, &disabled)
	if err != nil {
		return domain.Principal{}, err
	}
	p.Provider = domain.Provider(provider)
	p.ProfileUpdatedAt = timeOrZero(profileAt)
	p.DisabledAt = timeOrZero(disabled)
	return p, nil
}

// CreatePrincipal inserts p. A duplicate (provider, subject) returns
// domain.ErrConflict, even if the existing principal is disabled.
func (s *PrincipalStore) CreatePrincipal(ctx context.Context, p domain.Principal) error {
	if p.ID.IsZero() || p.UserID.IsZero() || p.Provider == "" || p.ExternalSubject == "" {
		return domain.Permanent(domain.KindInvalid, "principal_incomplete",
			"principal requires id, user, provider, and subject", nil)
	}
	_, err := s.db.Querier(ctx).Exec(ctx,
		`INSERT INTO principals (id, user_id, provider, external_subject, display_name, login_name,
			profile_updated_at, created_at, disabled_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, COALESCE($8, now()), $9)`,
		p.ID, p.UserID, string(p.Provider), p.ExternalSubject, p.DisplayName, p.LoginName,
		nullTime(p.ProfileUpdatedAt), nullTime(p.CreatedAt), nullTime(p.DisabledAt))
	if err != nil {
		return mapErr("create principal", err)
	}
	return nil
}

// PrincipalByExternal looks up the exact, case-sensitive (provider, subject) pair.
func (s *PrincipalStore) PrincipalByExternal(ctx context.Context, provider domain.Provider, subject string) (domain.Principal, error) {
	p, err := scanPrincipal(s.db.Querier(ctx).QueryRow(ctx,
		`SELECT `+principalColumns+` FROM principals WHERE provider = $1 AND external_subject = $2`,
		string(provider), subject))
	if err != nil {
		return domain.Principal{}, mapErr("principal by external", err)
	}
	return p, nil
}

// DisablePrincipal marks an identity disabled without releasing its external
// subject or changing an existing disable timestamp.
func (s *PrincipalStore) DisablePrincipal(ctx context.Context, id domain.PrincipalID, at time.Time) error {
	tag, err := s.db.Querier(ctx).Exec(ctx,
		`UPDATE principals SET disabled_at = COALESCE(disabled_at, $2, now()) WHERE id = $1`, id, nullTime(at))
	if err != nil {
		return mapErr("disable principal", err)
	}
	if tag.RowsAffected() == 0 {
		return notFound()
	}
	return nil
}

// ListPrincipals returns the user's principals, oldest first.
func (s *PrincipalStore) ListPrincipals(ctx context.Context, user domain.UserID) ([]domain.Principal, error) {
	rows, err := s.db.Querier(ctx).Query(ctx,
		`SELECT `+principalColumns+` FROM principals WHERE user_id = $1 ORDER BY created_at, id`, user)
	if err != nil {
		return nil, mapErr("list principals", err)
	}
	defer rows.Close()
	var out []domain.Principal
	for rows.Next() {
		p, err := scanPrincipal(rows)
		if err != nil {
			return nil, mapErr("scan principal", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, mapErr("list principals", err)
	}
	return out, nil
}

// UpdatePrincipalProfile refreshes the display-only fields.
func (s *PrincipalStore) UpdatePrincipalProfile(ctx context.Context, id domain.PrincipalID, displayName, loginName string, at time.Time) error {
	tag, err := s.db.Querier(ctx).Exec(ctx,
		`UPDATE principals SET display_name = $2, login_name = $3, profile_updated_at = $4 WHERE id = $1`,
		id, displayName, loginName, nullTime(at))
	if err != nil {
		return mapErr("update principal profile", err)
	}
	if tag.RowsAffected() == 0 {
		return notFound()
	}
	return nil
}

// Workspaces

// CreateWorkspace inserts w.
func (s *WorkspaceStore) CreateWorkspace(ctx context.Context, w domain.Workspace) error {
	if w.ID.IsZero() || w.CreatedByUserID.IsZero() {
		return domain.Permanent(domain.KindInvalid, "workspace_incomplete",
			"workspace requires id and creating user", nil)
	}
	_, err := s.db.Querier(ctx).Exec(ctx,
		`INSERT INTO workspaces (id, name, created_at, created_by_user_id) VALUES ($1, $2, COALESCE($3, now()), $4)`,
		w.ID, w.Name, nullTime(w.CreatedAt), w.CreatedByUserID)
	if err != nil {
		return mapErr("create workspace", err)
	}
	return nil
}

// GetWorkspace returns the workspace or domain.ErrNotFound.
func (s *WorkspaceStore) GetWorkspace(ctx context.Context, id domain.WorkspaceID) (domain.Workspace, error) {
	var w domain.Workspace
	err := s.db.Querier(ctx).QueryRow(ctx,
		`SELECT id, name, created_at, created_by_user_id FROM workspaces WHERE id = $1`, id).
		Scan(&w.ID, &w.Name, &w.CreatedAt, &w.CreatedByUserID)
	if err != nil {
		return domain.Workspace{}, mapErr("get workspace", err)
	}
	return w, nil
}

// Memberships

const membershipColumns = `workspace_id, user_id, role, created_at, created_by_user_id, revoked_at`

func scanMembership(row pgx.Row) (domain.Membership, error) {
	var m domain.Membership
	var role string
	var revoked *time.Time
	if err := row.Scan(&m.WorkspaceID, &m.UserID, &role, &m.CreatedAt, &m.CreatedByUserID, &revoked); err != nil {
		return domain.Membership{}, err
	}
	m.Role = domain.Role(role)
	m.RevokedAt = timeOrZero(revoked)
	return m, nil
}

// PutMembership creates or replaces the (workspace, user) membership's role
// and revocation. The workspace row is locked for the transaction so
// concurrent changes cannot each remove a different owner; if the change
// would leave the workspace without an active owner it returns
// domain.ErrFailedPrecondition with code "last_owner" and changes nothing.
func (s *MembershipStore) PutMembership(ctx context.Context, m domain.Membership) error {
	if m.WorkspaceID.IsZero() || m.UserID.IsZero() {
		return domain.Permanent(domain.KindInvalid, "membership_incomplete",
			"membership requires workspace and user", nil)
	}
	if !m.Role.Valid() {
		return domain.Permanent(domain.KindInvalid, "unknown_role", "unknown role", nil)
	}
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		q := s.db.Querier(ctx)
		// Bumping the guard row serializes membership changes per workspace
		// and makes a stale snapshot (REPEATABLE READ) fail with a
		// serialization error instead of committing a conflicting change.
		var locked uuid.UUID
		if err := q.QueryRow(ctx, `UPDATE workspaces SET version = version + 1 WHERE id = $1 RETURNING id`, m.WorkspaceID).Scan(&locked); err != nil {
			return mapErr("lock workspace", err)
		}
		// Check before writing so a rejected change never stays pending in
		// an outer transaction.
		var owners int
		if err := q.QueryRow(ctx,
			`SELECT count(*) FROM memberships m JOIN users u ON u.id = m.user_id
			 WHERE m.workspace_id = $1 AND m.user_id <> $2 AND m.role = 'owner'
			   AND m.revoked_at IS NULL AND u.disabled_at IS NULL`,
			m.WorkspaceID, m.UserID).Scan(&owners); err != nil {
			return mapErr("count owners", err)
		}
		if m.Role == domain.RoleOwner && m.RevokedAt.IsZero() {
			var active bool
			if err := q.QueryRow(ctx, `SELECT disabled_at IS NULL FROM users WHERE id = $1`, m.UserID).Scan(&active); err != nil {
				return mapErr("get user", err)
			}
			if active {
				owners++
			}
		}
		if owners == 0 {
			return domain.Permanent(domain.KindFailedPrecondition, "last_owner",
				"workspace must keep an active owner", nil)
		}
		_, err := q.Exec(ctx,
			`INSERT INTO memberships (workspace_id, user_id, role, created_at, created_by_user_id, revoked_at)
			 VALUES ($1, $2, $3, COALESCE($4, now()), $5, $6)
			 ON CONFLICT (workspace_id, user_id) DO UPDATE SET role = EXCLUDED.role, revoked_at = EXCLUDED.revoked_at`,
			m.WorkspaceID, m.UserID, string(m.Role), nullTime(m.CreatedAt), m.CreatedByUserID, nullTime(m.RevokedAt))
		if err != nil {
			return mapErr("put membership", err)
		}
		return nil
	})
}

// GetMembership returns the membership (including a revoked one) or
// domain.ErrNotFound.
func (s *MembershipStore) GetMembership(ctx context.Context, ws domain.WorkspaceID, user domain.UserID) (domain.Membership, error) {
	m, err := scanMembership(s.db.Querier(ctx).QueryRow(ctx,
		`SELECT `+membershipColumns+` FROM memberships WHERE workspace_id = $1 AND user_id = $2`, ws, user))
	if err != nil {
		return domain.Membership{}, mapErr("get membership", err)
	}
	return m, nil
}

func (s *MembershipStore) list(ctx context.Context, op, where string, arg any) ([]domain.Membership, error) {
	rows, err := s.db.Querier(ctx).Query(ctx,
		`SELECT `+membershipColumns+` FROM memberships WHERE `+where+` ORDER BY created_at, workspace_id, user_id`, arg)
	if err != nil {
		return nil, mapErr(op, err)
	}
	defer rows.Close()
	var out []domain.Membership
	for rows.Next() {
		m, err := scanMembership(rows)
		if err != nil {
			return nil, mapErr(op, err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, mapErr(op, err)
	}
	return out, nil
}

// ListMemberships returns every membership of the workspace.
func (s *MembershipStore) ListMemberships(ctx context.Context, ws domain.WorkspaceID) ([]domain.Membership, error) {
	return s.list(ctx, "list memberships", `workspace_id = $1`, ws)
}

// ListUserMemberships returns every membership of the user.
func (s *MembershipStore) ListUserMemberships(ctx context.Context, user domain.UserID) ([]domain.Membership, error) {
	return s.list(ctx, "list user memberships", `user_id = $1`, user)
}

// Audit

const defaultAuditLimit = 100

// AppendAudit inserts e. A zero ID is generated and a zero OccurredAt
// defaults to the database time.
func (s *AuditStore) AppendAudit(ctx context.Context, e domain.AuditEvent) error {
	if e.Action == "" || (e.Decision != domain.DecisionAllow && e.Decision != domain.DecisionDeny) {
		return domain.Permanent(domain.KindInvalid, "audit_incomplete",
			"audit event requires an action and decision", nil)
	}
	id := e.ID
	if id.IsZero() {
		id = domain.IDFromUUID[domain.AuditEventID](uuid.New())
	}
	_, err := s.db.Querier(ctx).Exec(ctx,
		`INSERT INTO audit_events (id, workspace_id, actor_user_id, action, target_type, target_id, decision,
			reason_code, source, source_key, source_event, source_url, occurred_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, COALESCE($13, now()))`,
		id, e.WorkspaceID, e.ActorUserID, e.Action, e.TargetType, e.TargetID, string(e.Decision),
		e.ReasonCode, string(e.Source.Source), e.Source.Key, e.Source.EventID, e.Source.URL, nullTime(e.OccurredAt))
	if err != nil {
		return mapErr("append audit", err)
	}
	return nil
}

// ListAudit returns events in ws, newest first. A zero ws selects events
// without a workspace, such as unauthenticated denials. A zero Limit means 100.
func (s *AuditStore) ListAudit(ctx context.Context, ws domain.WorkspaceID, f ports.AuditFilter) ([]domain.AuditEvent, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = defaultAuditLimit
	}
	rows, err := s.db.Querier(ctx).Query(ctx,
		`SELECT id, workspace_id, actor_user_id, action, target_type, target_id, decision, reason_code,
			source, source_key, source_event, source_url, occurred_at
		 FROM audit_events
		 WHERE workspace_id IS NOT DISTINCT FROM $1::uuid AND ($2::timestamptz IS NULL OR occurred_at >= $2)
		 ORDER BY occurred_at DESC, id DESC LIMIT $3`,
		ws, nullTime(f.Since), limit)
	if err != nil {
		return nil, mapErr("list audit", err)
	}
	defer rows.Close()
	var out []domain.AuditEvent
	for rows.Next() {
		var e domain.AuditEvent
		var decision, source string
		if err := rows.Scan(&e.ID, &e.WorkspaceID, &e.ActorUserID, &e.Action, &e.TargetType, &e.TargetID,
			&decision, &e.ReasonCode, &source, &e.Source.Key, &e.Source.EventID, &e.Source.URL, &e.OccurredAt); err != nil {
			return nil, mapErr("scan audit", err)
		}
		e.Decision = domain.Decision(decision)
		e.Source.Source = domain.Source(source)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, mapErr("list audit", err)
	}
	return out, nil
}

// Codes

// CreateCode inserts c; a duplicate hash returns domain.ErrConflict.
func (s *CodeStore) CreateCode(ctx context.Context, c domain.OneTimeCode) error {
	if err := c.Validate(); err != nil {
		return err
	}
	_, err := s.db.Querier(ctx).Exec(ctx,
		`INSERT INTO one_time_codes (id, purpose, hash, workspace_id, owner_id, created_at, expires_at, consumed_at)
		 VALUES ($1, $2, $3, $4, $5, COALESCE($6, now()), $7, $8)`,
		c.ID, string(c.Purpose), c.Hash[:], c.WorkspaceID, c.OwnerID, nullTime(c.CreatedAt), c.ExpiresAt, nullTime(c.ConsumedAt))
	if err != nil {
		return mapErr("create code", err)
	}
	return nil
}

// ConsumeCode atomically consumes the usable code with purpose and hash,
// using database time. Every failure mode returns domain.ErrNotFound.
func (s *CodeStore) ConsumeCode(ctx context.Context, purpose domain.CodePurpose, hash domain.CodeHash) (domain.OneTimeCode, error) {
	var c domain.OneTimeCode
	var p string
	var h []byte
	var consumed *time.Time
	err := s.db.Querier(ctx).QueryRow(ctx,
		`UPDATE one_time_codes SET consumed_at = clock_timestamp()
		 WHERE hash = $1 AND purpose = $2 AND consumed_at IS NULL AND expires_at > clock_timestamp()
		 RETURNING id, purpose, hash, workspace_id, owner_id, created_at, expires_at, consumed_at`,
		hash[:], string(purpose)).
		Scan(&c.ID, &p, &h, &c.WorkspaceID, &c.OwnerID, &c.CreatedAt, &c.ExpiresAt, &consumed)
	if err != nil {
		return domain.OneTimeCode{}, mapErr("consume code", err)
	}
	c.Purpose = domain.CodePurpose(p)
	copy(c.Hash[:], h)
	c.ConsumedAt = timeOrZero(consumed)
	return c, nil
}

// RevokeCodes consumes every usable code of purpose for owner.
func (s *CodeStore) RevokeCodes(ctx context.Context, purpose domain.CodePurpose, owner domain.UserID) (int, error) {
	tag, err := s.db.Querier(ctx).Exec(ctx,
		`UPDATE one_time_codes SET consumed_at = clock_timestamp()
		 WHERE purpose = $1 AND owner_id IS NOT DISTINCT FROM $2::uuid AND consumed_at IS NULL AND expires_at > clock_timestamp()`,
		string(purpose), owner)
	if err != nil {
		return 0, mapErr("revoke codes", err)
	}
	return int(tag.RowsAffected()), nil
}
