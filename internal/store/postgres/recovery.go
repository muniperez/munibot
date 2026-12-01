package postgres

import (
	"context"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

type recoveryScanner struct {
	db     *DB
	leases *LeaseRepo
}

var _ ports.RecoveryScanner = recoveryScanner{}

func (s recoveryScanner) ScanNonterminalJobs(ctx context.Context, after domain.JobID, limit int) ([]domain.Job, error) {
	return scanRecovery(ctx, s.db, `SELECT `+jobCols+` FROM jobs j
		WHERE j.state NOT IN ('completed', 'rejected', 'failed', 'cancelled')
		  AND ($1::uuid IS NULL OR j.id > $1) ORDER BY j.id LIMIT $2`, after, limit, scanJob)
}

func (s recoveryScanner) ScanActiveRuns(ctx context.Context, after domain.RunID, limit int) ([]domain.Run, error) {
	return scanRecovery(ctx, s.db, `SELECT `+runCols+` FROM runs
		WHERE status IN ('starting', 'running')
		  AND ($1::uuid IS NULL OR id > $1) ORDER BY id LIMIT $2`, after, limit, scanRun)
}

func (s recoveryScanner) ScanUnconfirmedDeliveries(ctx context.Context, after domain.DeliveryID, limit int) ([]domain.Delivery, error) {
	return scanRecovery(ctx, s.db, `SELECT `+deliveryCols+` FROM deliveries
		WHERE status IN ('pending', 'uncertain')
		  AND ($1::uuid IS NULL OR id > $1) ORDER BY id LIMIT $2`, after, limit, scanDelivery)
}

func (s recoveryScanner) ScanExpiredLeases(ctx context.Context, limit int) ([]domain.Lease, error) {
	return s.leases.ScanExpiredLeases(ctx, limit)
}

// A zero cursor encodes as SQL NULL. Read full rows in one statement so
// concurrent changes cannot shorten a page between listing and loading it.
func scanRecovery[T any, ID domain.AnyID](ctx context.Context, db *DB, sql string, after ID, limit int, scan func(rowScanner) (T, error)) ([]T, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	scanError := func(err error) error {
		return domain.Transient(domain.KindUnavailable, "recovery_scan", "recovery scan failed", err)
	}
	rows, err := db.Querier(ctx).Query(ctx, sql, after, limit)
	if err != nil {
		return nil, scanError(err)
	}
	defer rows.Close()
	out := make([]T, 0)
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, scanError(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, scanError(err)
	}
	return out, nil
}
