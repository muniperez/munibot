package postgres

import (
	"context"

	"github.com/muniperez/munibot/internal/domain"
)

const deliveryCols = `id, workspace_id, owner_id, job_id, effect, version, target, expected_revision, status,
	applied_seq, remote_id, number, url, created_at, updated_at`

func scanDelivery(row rowScanner) (domain.Delivery, error) {
	var d domain.Delivery
	err := row.Scan(&d.ID, &d.WorkspaceID, &d.OwnerID, &d.JobID, &d.Effect, &d.Version, &d.Target,
		&d.ExpectedRevision, &d.Status, &d.AppliedSeq, &d.RemoteID, &d.Number, &d.URL, &d.CreatedAt, &d.UpdatedAt)
	d.CreatedAt, d.UpdatedAt = utc(d.CreatedAt), utc(d.UpdatedAt)
	return d, err
}

// CreateDelivery inserts d, or returns the existing intent for the same
// (workspace, job, effect) with created=false.
func (s *WorkStore) CreateDelivery(ctx context.Context, d domain.Delivery) (domain.Delivery, bool, error) {
	if err := checkOwnership(d.Ownership); err != nil {
		return domain.Delivery{}, false, err
	}
	if d.ID.IsZero() || d.JobID.IsZero() || d.Effect == "" || d.Status == "" {
		return domain.Delivery{}, false, domain.Permanent(domain.KindInvalid, "delivery_incomplete",
			"delivery requires id, job, effect and status", nil)
	}
	tag, err := s.db.Querier(ctx).Exec(ctx, `INSERT INTO deliveries (`+deliveryCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
		ON CONFLICT (workspace_id, job_id, effect) DO NOTHING`,
		d.ID, d.WorkspaceID, d.OwnerID, d.JobID, string(d.Effect), d.Version, d.Target, d.ExpectedRevision,
		string(d.Status), d.AppliedSeq, d.RemoteID, d.Number, d.URL, d.CreatedAt.UTC(), d.UpdatedAt.UTC())
	if err != nil {
		return domain.Delivery{}, false, workErr("create delivery", err)
	}
	stored, err := s.GetDelivery(ctx, d.WorkspaceID, d.JobID, d.Effect)
	return stored, err == nil && tag.RowsAffected() == 1, err
}

// GetDelivery returns the intent for (job, effect).
func (s *WorkStore) GetDelivery(ctx context.Context, ws domain.WorkspaceID, job domain.JobID, effect domain.EffectKind) (domain.Delivery, error) {
	d, err := scanDelivery(s.db.Querier(ctx).QueryRow(ctx,
		`SELECT `+deliveryCols+` FROM deliveries WHERE workspace_id = $1 AND job_id = $2 AND effect = $3`,
		ws, job, string(effect)))
	if err != nil {
		return domain.Delivery{}, workErr("get delivery", err)
	}
	return d, nil
}

// ListDeliveries lists a job's intents in creation order.
func (s *WorkStore) ListDeliveries(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) ([]domain.Delivery, error) {
	rows, err := s.db.Querier(ctx).Query(ctx, `SELECT `+deliveryCols+` FROM deliveries
		WHERE workspace_id = $1 AND job_id = $2 ORDER BY created_at, id`, ws, job)
	if err != nil {
		return nil, workErr("list deliveries", err)
	}
	defer rows.Close()
	var out []domain.Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, workErr("scan delivery", err)
		}
		out = append(out, d)
	}
	return out, workErr("list deliveries", rows.Err())
}

// UpdateDelivery is a fenced compare-and-swap write; it doubles as the
// effect claim, so a stale lease holder cannot initiate an effect.
func (s *WorkStore) UpdateDelivery(ctx context.Context, d domain.Delivery, expectedVersion int64, fence domain.Fence) error {
	if d.ID.IsZero() {
		return domain.Permanent(domain.KindInvalid, "delivery_incomplete", "delivery requires an id", nil)
	}
	if fence.IsZero() {
		return domain.Permanent(domain.KindInvalid, "fence_required", "a lease fence is required", nil)
	}
	if err := advance(d.Version, expectedVersion); err != nil {
		return err
	}
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		q := s.db.Querier(ctx)
		var status domain.DeliveryStatus
		var version int64
		var jobID domain.JobID
		err := q.QueryRow(ctx, `SELECT status, version, job_id FROM deliveries WHERE workspace_id = $1 AND id = $2 FOR UPDATE`,
			d.WorkspaceID, d.ID).Scan(&status, &version, &jobID)
		if err != nil {
			return workErr("lock delivery", err)
		}
		if err := s.requireFence(ctx, q, d.WorkspaceID, fence, fenceTarget{"job", jobID.String()}); err != nil {
			return err
		}
		if version != expectedVersion {
			return errConflict("version_mismatch", "delivery was modified concurrently")
		}
		if status == domain.DeliveryConfirmed && d.Status != status {
			return errPrecondition("delivery_confirmed", "a confirmed delivery cannot change status")
		}
		_, err = q.Exec(ctx, `UPDATE deliveries SET version=$3, target=$4, expected_revision=$5, status=$6,
			applied_seq=$7, remote_id=$8, number=$9, url=$10, updated_at=$11 WHERE workspace_id = $1 AND id = $2`,
			d.WorkspaceID, d.ID, d.Version, d.Target, d.ExpectedRevision, string(d.Status), d.AppliedSeq,
			d.RemoteID, d.Number, d.URL, d.UpdatedAt.UTC())
		return workErr("update delivery", err)
	})
}
