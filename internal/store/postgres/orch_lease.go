package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// LeaseRepo implements ports.LeaseRepository on Postgres. All expiry
// comparisons use database time.
type LeaseRepo struct{ db *DB }

// NewLeaseRepo returns a lease repository backed by db.
func NewLeaseRepo(db *DB) *LeaseRepo { return &LeaseRepo{db: db} }

var _ ports.LeaseRepository = (*LeaseRepo)(nil)

func leaseConflict(code string) error {
	return domain.Permanent(domain.KindConflict, code, "lease is held or was lost", nil)
}

const leaseColumns = `workspace_id, owner_id, kind, id, holder, token, expires_at`

func scanLease(row pgx.Row) (domain.Lease, error) {
	var l domain.Lease
	err := row.Scan(&l.Key.WorkspaceID, &l.OwnerID, &l.Key.Kind, &l.Key.ID, &l.Holder, &l.Token, &l.ExpiresAt)
	return l, err
}

// AcquireLease claims key if it is free, released or expired. The fencing
// token increases on every successful acquisition. On conflict the existing
// row is locked before its expiry is checked, and the new deadline is computed
// after the lock is obtained, so a concurrent renewal is never overwritten.
func (r *LeaseRepo) AcquireLease(ctx context.Context, key domain.LeaseKey, owner domain.UserID, holder string, ttl time.Duration) (domain.Lease, error) {
	if key.WorkspaceID.IsZero() || key.Kind == "" || key.ID == "" || owner.IsZero() || holder == "" || ttl <= 0 {
		return domain.Lease{}, domain.Permanent(domain.KindInvalid, "lease_invalid", "lease requires workspace, kind, id, owner, holder and a positive ttl", nil)
	}
	l, err := scanLease(r.db.Querier(ctx).QueryRow(ctx, `
INSERT INTO orch_leases (workspace_id, kind, id, owner_id, holder, token, expires_at, heartbeat_at)
VALUES ($1, $2, $3, $4, $5, 1, clock_timestamp() + $6::interval, clock_timestamp())
ON CONFLICT (workspace_id, kind, id) DO UPDATE
   SET owner_id = EXCLUDED.owner_id, holder = EXCLUDED.holder,
       token = orch_leases.token + 1, expires_at = clock_timestamp() + $6::interval,
       heartbeat_at = clock_timestamp(), released_at = NULL
 WHERE orch_leases.released_at IS NOT NULL OR orch_leases.expires_at <= clock_timestamp()
RETURNING `+leaseColumns,
		key.WorkspaceID, key.Kind, key.ID, owner, holder, ttl))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Lease{}, leaseConflict("lease_held")
	}
	if err != nil {
		return domain.Lease{}, fmt.Errorf("acquire lease: %w", err)
	}
	return l, nil
}

// RenewLease extends an unexpired lease held with token.
func (r *LeaseRepo) RenewLease(ctx context.Context, key domain.LeaseKey, token int64, ttl time.Duration) (domain.Lease, error) {
	if ttl <= 0 {
		return domain.Lease{}, domain.Permanent(domain.KindInvalid, "lease_invalid", "lease ttl must be positive", nil)
	}
	l, err := scanLease(r.db.Querier(ctx).QueryRow(ctx, `
WITH cur AS (
  SELECT workspace_id, kind, id FROM orch_leases
   WHERE workspace_id = $1 AND kind = $2 AND id = $3 FOR UPDATE)
UPDATE orch_leases l
   SET expires_at = clock_timestamp() + $5::interval, heartbeat_at = clock_timestamp()
  FROM cur
 WHERE l.workspace_id = cur.workspace_id AND l.kind = cur.kind AND l.id = cur.id
   AND l.token = $4 AND l.released_at IS NULL AND l.expires_at > clock_timestamp()
RETURNING l.workspace_id, l.owner_id, l.kind, l.id, l.holder, l.token, l.expires_at`,
		key.WorkspaceID, key.Kind, key.ID, token, ttl))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Lease{}, leaseConflict("lease_lost")
	}
	if err != nil {
		return domain.Lease{}, fmt.Errorf("renew lease: %w", err)
	}
	return l, nil
}

// ReleaseLease releases a lease held with token; a lease no longer held is a
// no-op.
func (r *LeaseRepo) ReleaseLease(ctx context.Context, key domain.LeaseKey, token int64) error {
	_, err := r.db.Querier(ctx).Exec(ctx, `
UPDATE orch_leases SET released_at = clock_timestamp(), expires_at = clock_timestamp()
 WHERE workspace_id = $1 AND kind = $2 AND id = $3 AND token = $4 AND released_at IS NULL`,
		key.WorkspaceID, key.Kind, key.ID, token)
	if err != nil {
		return fmt.Errorf("release lease: %w", err)
	}
	return nil
}

// ScanExpiredLeases returns unreleased leases that expired at database time,
// oldest first. It is the lease part of ports.RecoveryScanner and spans
// workspaces; only recovery should call it.
func (r *LeaseRepo) ScanExpiredLeases(ctx context.Context, limit int) ([]domain.Lease, error) {
	rows, err := r.db.Querier(ctx).Query(ctx, `
SELECT `+leaseColumns+` FROM orch_leases
 WHERE released_at IS NULL AND expires_at <= clock_timestamp()
 ORDER BY expires_at, workspace_id, kind, id LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("scan expired leases: %w", err)
	}
	defer rows.Close()
	var out []domain.Lease
	for rows.Next() {
		l, err := scanLease(rows)
		if err != nil {
			return nil, fmt.Errorf("scan expired lease: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
