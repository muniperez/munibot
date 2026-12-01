package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// ReceiptStore implements [ports.ReceiptRepository].
type ReceiptStore struct{ db *DB }

var _ ports.ReceiptRepository = (*ReceiptStore)(nil)

// NewReceiptStore returns a receipt repository backed by db.
func NewReceiptStore(db *DB) *ReceiptStore { return &ReceiptStore{db: db} }

const receiptColumns = `id, workspace_id, source, source_key, source_event, source_url, action,
	actor_user_id, outcome, code, target_type, target_id, job_event_seq, created_at`

func scanReceipt(row pgx.Row) (domain.Receipt, error) {
	var r domain.Receipt
	err := row.Scan(&r.ID, &r.WorkspaceID, &r.Source.Source, &r.Source.Key, &r.Source.EventID, &r.Source.URL,
		&r.Action, &r.ActorUserID, &r.Outcome, &r.Code, &r.TargetType, &r.TargetID, &r.JobEventSeq, &r.CreatedAt)
	r.CreatedAt = utc(r.CreatedAt)
	return r, err
}

// RecordReceipt inserts r or returns the original receipt for its source key.
func (s *ReceiptStore) RecordReceipt(ctx context.Context, r domain.Receipt) (domain.Receipt, bool, error) {
	if err := r.Validate(); err != nil {
		return domain.Receipt{}, false, err
	}
	stored, err := scanReceipt(s.db.Querier(ctx).QueryRow(ctx, `
		INSERT INTO event_receipts (`+receiptColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
		ON CONFLICT (workspace_id, source, source_key) DO NOTHING
		RETURNING `+receiptColumns,
		r.ID, r.WorkspaceID, string(r.Source.Source), r.Source.Key, r.Source.EventID, r.Source.URL,
		r.Action, r.ActorUserID, string(r.Outcome), r.Code, r.TargetType, r.TargetID, r.JobEventSeq, r.CreatedAt.UTC()))
	if errors.Is(err, pgx.ErrNoRows) {
		// A separate statement can see a concurrent insert that committed
		// while ON CONFLICT was waiting under Read Committed.
		stored, err = s.ReceiptBySource(ctx, r.WorkspaceID, r.Source.Source, r.Source.Key)
		return stored, false, err
	}
	if err != nil {
		return domain.Receipt{}, false, mapErr("record receipt", err)
	}
	return stored, true, nil
}

// ReceiptBySource returns the recorded outcome for a workspace event.
func (s *ReceiptStore) ReceiptBySource(ctx context.Context, ws domain.WorkspaceID, source domain.Source, key string) (domain.Receipt, error) {
	r, err := scanReceipt(s.db.Querier(ctx).QueryRow(ctx, `
		SELECT `+receiptColumns+` FROM event_receipts WHERE workspace_id = $1 AND source = $2 AND source_key = $3`,
		ws, string(source), key))
	if err != nil {
		return domain.Receipt{}, mapErr("receipt by source", err)
	}
	return r, nil
}
