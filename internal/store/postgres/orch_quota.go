package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// QuotaRepo implements ports.QuotaRepository on Postgres.
type QuotaRepo struct{ db *DB }

// NewQuotaRepo returns a quota repository backed by db.
func NewQuotaRepo(db *DB) *QuotaRepo { return &QuotaRepo{db: db} }

var _ ports.QuotaRepository = (*QuotaRepo)(nil)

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

// RecordUsage stores u; an observation whose (run, seq) exists is ignored.
func (r *QuotaRepo) RecordUsage(ctx context.Context, u domain.UsageObservation) error {
	if err := u.Ownership.Validate(); err != nil {
		return err
	}
	if u.RunID.IsZero() || u.Provider == "" {
		return domain.Permanent(domain.KindInvalid, "usage_invalid", "usage observation requires run and provider", nil)
	}
	id := u.ID
	if id.IsZero() {
		id = domain.IDFromUUID[domain.UsageObservationID](uuid.New())
	}
	_, err := r.db.Querier(ctx).Exec(ctx, `
INSERT INTO orch_usage_observations
  (id, workspace_id, owner_id, run_id, seq, provider, account_ref, model, observed_at,
   window_start, window_end, known, value, unit, provenance, complete)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
ON CONFLICT (run_id, seq) DO NOTHING`,
		id, u.WorkspaceID, u.OwnerID, u.RunID, u.Seq, u.Provider, u.AccountRef, u.Model, u.ObservedAt,
		nullTime(u.WindowStart), nullTime(u.WindowEnd), u.Known, u.Value, u.Unit, u.Provenance, u.Complete)
	if err != nil {
		return fmt.Errorf("record usage: %w", err)
	}
	return nil
}

// PutQuotaRecord creates the hold (expectedVersion 0) or updates it when its
// stored version equals expectedVersion; otherwise it returns ErrConflict.
// The stored version becomes expectedVersion+1.
func (r *QuotaRepo) PutQuotaRecord(ctx context.Context, q domain.QuotaRecord, expectedVersion int64) error {
	if err := q.Ownership.Validate(); err != nil {
		return err
	}
	if q.Provider == "" || q.Scope == "" || expectedVersion < 0 {
		return domain.Permanent(domain.KindInvalid, "quota_invalid", "quota record requires provider and scope", nil)
	}
	jobs := make([]uuid.UUID, len(q.AffectedJobs))
	for i, j := range q.AffectedJobs {
		jobs[i] = j.UUID()
	}
	args := []any{q.WorkspaceID, q.OwnerID, q.Provider, q.AccountRef, q.Scope, nullTime(q.ResetAt),
		nullTime(q.LastObservedAt), q.Source, jobs, nullTime(q.ClearedAt)}
	q2 := r.db.Querier(ctx)
	if expectedVersion == 0 {
		id := q.ID
		if id.IsZero() {
			id = domain.IDFromUUID[domain.QuotaRecordID](uuid.New())
		}
		tag, err := q2.Exec(ctx, `
INSERT INTO orch_quota_records
  (workspace_id, owner_id, provider, account_ref, scope, reset_at, last_observed_at, source, affected_jobs, cleared_at, id, version)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,1)
ON CONFLICT (workspace_id, provider, account_ref, scope) DO NOTHING`, append(args, id)...)
		if err != nil {
			return fmt.Errorf("create quota record: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return domain.Permanent(domain.KindConflict, "quota_version", "quota record already exists", nil)
		}
		return nil
	}
	tag, err := q2.Exec(ctx, `
UPDATE orch_quota_records
   SET reset_at=$6, last_observed_at=$7, source=$8, affected_jobs=$9, cleared_at=$10, version=version+1
 WHERE workspace_id=$1 AND owner_id=$2 AND provider=$3 AND account_ref=$4 AND scope=$5 AND version=$11`,
		append(args, expectedVersion)...)
	if err != nil {
		return fmt.Errorf("update quota record: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.Permanent(domain.KindConflict, "quota_version", "quota record version mismatch", nil)
	}
	return nil
}

const quotaColumns = `id, workspace_id, owner_id, provider, account_ref, scope, version, reset_at, last_observed_at, source, affected_jobs, cleared_at`

func scanQuota(row pgx.Row) (domain.QuotaRecord, error) {
	var (
		q                          domain.QuotaRecord
		reset, observed, clearedAt *time.Time
		jobs                       []uuid.UUID
	)
	err := row.Scan(&q.ID, &q.WorkspaceID, &q.OwnerID, &q.Provider, &q.AccountRef, &q.Scope, &q.Version,
		&reset, &observed, &q.Source, &jobs, &clearedAt)
	if err != nil {
		return domain.QuotaRecord{}, err
	}
	q.ResetAt, q.LastObservedAt, q.ClearedAt = timeOrZero(reset), timeOrZero(observed), timeOrZero(clearedAt)
	for _, j := range jobs {
		q.AffectedJobs = append(q.AffectedJobs, domain.IDFromUUID[domain.JobID](j))
	}
	return q, nil
}

// GetQuotaRecord returns the hold or domain.ErrNotFound.
func (r *QuotaRepo) GetQuotaRecord(ctx context.Context, ws domain.WorkspaceID, provider, accountRef, scope string) (domain.QuotaRecord, error) {
	q, err := scanQuota(r.db.Querier(ctx).QueryRow(ctx, `SELECT `+quotaColumns+`
FROM orch_quota_records WHERE workspace_id=$1 AND provider=$2 AND account_ref=$3 AND scope=$4`,
		ws, provider, accountRef, scope))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.QuotaRecord{}, domain.Permanent(domain.KindNotFound, "not_found", "not found", nil)
	}
	if err != nil {
		return domain.QuotaRecord{}, fmt.Errorf("get quota record: %w", err)
	}
	return q, nil
}

// ListQuotaRecords returns every hold in ws, ordered by provider, account and scope.
func (r *QuotaRepo) ListQuotaRecords(ctx context.Context, ws domain.WorkspaceID) ([]domain.QuotaRecord, error) {
	rows, err := r.db.Querier(ctx).Query(ctx, `SELECT `+quotaColumns+`
FROM orch_quota_records WHERE workspace_id=$1 ORDER BY provider, account_ref, scope`, ws)
	if err != nil {
		return nil, fmt.Errorf("list quota records: %w", err)
	}
	defer rows.Close()
	var out []domain.QuotaRecord
	for rows.Next() {
		q, err := scanQuota(rows)
		if err != nil {
			return nil, fmt.Errorf("scan quota record: %w", err)
		}
		out = append(out, q)
	}
	return out, rows.Err()
}
