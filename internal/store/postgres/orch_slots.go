package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/recovery"
	"github.com/muniperez/munibot/internal/ports"
)

// CapacityStore persists reservations and joins the same transaction as the
// corresponding run creation when composed with the work repositories.
type CapacityStore struct{ db *DB }

var (
	_ ports.CapacityRepository = (*CapacityStore)(nil)
	_ recovery.SlotScanner     = (*CapacityStore)(nil)
)

func NewCapacityStore(db *DB) *CapacityStore { return &CapacityStore{db: db} }

func (s *CapacityStore) ReserveSlot(ctx context.Context, req ports.SlotRequest, limits ports.SlotLimits) (bool, error) {
	if req.Holder.IsZero() || req.WorkspaceID.IsZero() || (req.Pool != ports.PoolChat && req.Pool != ports.PoolWork) {
		return false, domain.Permanent(domain.KindInvalid, "slot_incomplete", "slot requires holder, workspace and valid pool", nil)
	}
	var reserved bool
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		q := s.db.Querier(ctx)
		// Serialize the count-and-insert across all callers. This small
		// table contains only active reservations; ordinary scans don't
		// conflict with this lock.
		if _, err := q.Exec(ctx, `LOCK TABLE orch_capacity_slots IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return workErr("lock capacity slots", err)
		}
		var existing ports.SlotRequest
		existing.Holder = req.Holder
		err := q.QueryRow(ctx, `SELECT workspace_id, pool, provider, account_ref FROM orch_capacity_slots WHERE holder=$1`, req.Holder).
			Scan(&existing.WorkspaceID, &existing.Pool, &existing.Provider, &existing.AccountRef)
		switch {
		case err == nil && existing != req:
			return errConflict("slot_holder_mismatch", "holder is already reserved for another capacity scope")
		case err == nil:
			reserved = true
			return nil
		case !errors.Is(err, pgx.ErrNoRows):
			return workErr("load capacity slot", err)
		}

		var global, workspace, provider, account int
		err = q.QueryRow(ctx, `SELECT count(*),
			count(*) FILTER (WHERE workspace_id=$2),
			count(*) FILTER (WHERE provider=$3),
			count(*) FILTER (WHERE provider=$3 AND account_ref=$4)
			FROM orch_capacity_slots WHERE pool=$1`, req.Pool, req.WorkspaceID, req.Provider, req.AccountRef).
			Scan(&global, &workspace, &provider, &account)
		if err != nil {
			return workErr("count capacity slots", err)
		}
		if global >= limits.Global || workspace >= limits.Workspace || provider >= limits.Provider || account >= limits.Account {
			return nil
		}
		_, err = q.Exec(ctx, `INSERT INTO orch_capacity_slots (holder, workspace_id, pool, provider, account_ref)
			VALUES ($1,$2,$3,$4,$5)`, req.Holder, req.WorkspaceID, req.Pool, req.Provider, req.AccountRef)
		reserved = err == nil
		return workErr("reserve capacity slot", err)
	})
	return reserved && err == nil, err
}

func (s *CapacityStore) ReleaseSlot(ctx context.Context, holder domain.RunID) error {
	_, err := s.db.Querier(ctx).Exec(ctx, `DELETE FROM orch_capacity_slots WHERE holder=$1`, holder)
	return workErr("release capacity slot", err)
}

// ScanSlotHolders pages active reservations across all workspaces. Only
// recovery should call it.
func (s *CapacityStore) ScanSlotHolders(ctx context.Context, after domain.RunID, limit int) ([]recovery.SlotHolder, error) {
	rows, err := s.db.Querier(ctx).Query(ctx, `SELECT workspace_id, pool, holder, reserved_at
		FROM orch_capacity_slots WHERE ($1::uuid IS NULL OR holder > $1) ORDER BY holder LIMIT $2`, after, limit)
	if err != nil {
		return nil, workErr("scan capacity slots", err)
	}
	defer rows.Close()
	var slots []recovery.SlotHolder
	for rows.Next() {
		var slot recovery.SlotHolder
		if err := rows.Scan(&slot.WorkspaceID, &slot.Pool, &slot.Holder, &slot.ReservedAt); err != nil {
			return nil, workErr("scan capacity slot", err)
		}
		slot.ReservedAt = utc(slot.ReservedAt)
		slots = append(slots, slot)
	}
	return slots, workErr("iterate capacity slots", rows.Err())
}
