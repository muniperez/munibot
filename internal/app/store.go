package app

import (
	"context"
	"errors"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/store/postgres"
)

// pgStore aggregates the Postgres repositories into ports.Store.
//
// Upstream gap (#25): Postgres has no receipt or capacity tables yet, so
// Receipts and Capacity are process-local and transaction-aware (rolled back
// with the surrounding transaction).
type pgStore struct {
	db         *postgres.DB
	work       *postgres.WorkStore
	users      *postgres.UserStore
	principals *postgres.PrincipalStore
	workspaces *postgres.WorkspaceStore
	members    *postgres.MembershipStore
	audit      *postgres.AuditStore
	codes      *postgres.CodeStore
	quota      *postgres.QuotaRepo
	chat       *postgres.ChatRepo
	leases     *postgres.LeaseRepo
	receipts   *memReceipts
	capacity   ports.CapacityRepository
}

func newPGStore(db *postgres.DB) *pgStore {
	return &pgStore{
		db:         db,
		work:       postgres.NewWorkStore(db, postgres.WithFenceVerifier(postgres.LeaseTableFenceVerifier)),
		users:      postgres.NewUserStore(db),
		principals: postgres.NewPrincipalStore(db),
		workspaces: postgres.NewWorkspaceStore(db),
		members:    postgres.NewMembershipStore(db),
		audit:      postgres.NewAuditStore(db),
		codes:      postgres.NewCodeStore(db),
		quota:      postgres.NewQuotaRepo(db),
		chat:       postgres.NewChatRepo(db),
		leases:     postgres.NewLeaseRepo(db),
		receipts:   newMemReceipts(),
		capacity:   newMemCapacity(),
	}
}

func (s *pgStore) InTx(ctx context.Context, fn func(context.Context) error) error {
	return withUndo(ctx, func(ctx context.Context) error { return s.db.WithTx(ctx, fn) })
}

func (s *pgStore) Users() ports.UserRepository               { return s.users }
func (s *pgStore) Principals() ports.PrincipalRepository     { return s.principals }
func (s *pgStore) Workspaces() ports.WorkspaceRepository     { return s.workspaces }
func (s *pgStore) Memberships() ports.MembershipRepository   { return s.members }
func (s *pgStore) Audit() ports.AuditRepository              { return s.audit }
func (s *pgStore) Projects() ports.ProjectRepository         { return s.work }
func (s *pgStore) Requests() ports.RequestRepository         { return s.work }
func (s *pgStore) Jobs() ports.JobRepository                 { return s.work }
func (s *pgStore) Plans() ports.PlanRepository               { return s.work }
func (s *pgStore) Subtasks() ports.SubtaskRepository         { return s.work }
func (s *pgStore) Runs() ports.RunRepository                 { return s.work }
func (s *pgStore) WorkerEvents() ports.WorkerEventRepository { return s.work }
func (s *pgStore) Artifacts() ports.ArtifactRepository       { return s.work }
func (s *pgStore) Deliveries() ports.DeliveryRepository      { return s.work }
func (s *pgStore) Quota() ports.QuotaRepository              { return s.quota }
func (s *pgStore) Chat() ports.ChatRepository                { return s.chat }
func (s *pgStore) Leases() ports.LeaseRepository             { return s.leases }
func (s *pgStore) Capacity() ports.CapacityRepository        { return s.capacity }
func (s *pgStore) Receipts() ports.ReceiptRepository         { return s.receipts }
func (s *pgStore) Codes() ports.CodeRepository               { return s.codes }

// Recovery returns the cross-workspace scanner over the same database.
func (s *pgStore) Recovery() ports.RecoveryScanner {
	return pgScanner{LeaseRepo: s.leases, db: s.db, work: s.work}
}

// --- transaction-aware process-local state ---

type undoKey struct{}

type undoJournal struct {
	mu  sync.Mutex
	ops []func()
}

// withUndo runs fn with an undo journal; process-local writes made inside it
// are reverted when fn (including its commit) fails. Nested calls join the
// outer journal, matching ports.TxRunner semantics.
func withUndo(ctx context.Context, fn func(context.Context) error) error {
	if _, ok := ctx.Value(undoKey{}).(*undoJournal); ok {
		return fn(ctx)
	}
	j := &undoJournal{}
	err := fn(context.WithValue(ctx, undoKey{}, j))
	if err != nil {
		j.mu.Lock()
		ops := j.ops
		j.ops = nil
		j.mu.Unlock()
		for i := len(ops) - 1; i >= 0; i-- {
			ops[i]()
		}
	}
	return err
}

func onRollback(ctx context.Context, undo func()) {
	if j, ok := ctx.Value(undoKey{}).(*undoJournal); ok {
		j.mu.Lock()
		j.ops = append(j.ops, undo)
		j.mu.Unlock()
	}
}

type receiptKey struct {
	ws     domain.WorkspaceID
	source domain.Source
	key    string
}

type memReceipts struct {
	mu sync.Mutex
	m  map[receiptKey]domain.Receipt
}

func newMemReceipts() *memReceipts { return &memReceipts{m: map[receiptKey]domain.Receipt{}} }

func (r *memReceipts) RecordReceipt(ctx context.Context, rec domain.Receipt) (domain.Receipt, bool, error) {
	if err := rec.Validate(); err != nil {
		return domain.Receipt{}, false, err
	}
	k := receiptKey{rec.WorkspaceID, rec.Source.Source, rec.Source.Key}
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.m[k]; ok {
		return old, false, nil
	}
	r.m[k] = rec
	onRollback(ctx, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if cur, ok := r.m[k]; ok && cur.ID == rec.ID {
			delete(r.m, k)
		}
	})
	return rec, true, nil
}

func (r *memReceipts) ReceiptBySource(_ context.Context, ws domain.WorkspaceID, source domain.Source, key string) (domain.Receipt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec, ok := r.m[receiptKey{ws, source, key}]; ok {
		return rec, nil
	}
	return domain.Receipt{}, domain.ErrNotFound
}

type memCapacity struct {
	mu    sync.Mutex
	slots map[domain.RunID]ports.SlotRequest
}

func newMemCapacity() *memCapacity { return &memCapacity{slots: map[domain.RunID]ports.SlotRequest{}} }

func (c *memCapacity) ReserveSlot(ctx context.Context, req ports.SlotRequest, l ports.SlotLimits) (bool, error) {
	if req.Holder.IsZero() || req.WorkspaceID.IsZero() {
		return false, domain.Permanent(domain.KindInvalid, "slot_incomplete", "slot requires holder and workspace", nil)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, held := c.slots[req.Holder]; held {
		return true, nil
	}
	var global, ws, prov, acct int
	for _, r := range c.slots {
		if r.Pool != req.Pool {
			continue
		}
		global++
		if r.WorkspaceID == req.WorkspaceID {
			ws++
		}
		if r.Provider == req.Provider {
			prov++
			if r.AccountRef == req.AccountRef {
				acct++
			}
		}
	}
	if global >= l.Global || ws >= l.Workspace || prov >= l.Provider || acct >= l.Account {
		return false, nil
	}
	c.slots[req.Holder] = req
	onRollback(ctx, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.slots, req.Holder)
	})
	return true, nil
}

func (c *memCapacity) ReleaseSlot(ctx context.Context, holder domain.RunID) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev, ok := c.slots[holder]
	delete(c.slots, holder)
	if ok {
		onRollback(ctx, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.slots[holder] = prev
		})
	}
	return nil
}

// pgScanner implements ports.RecoveryScanner with keyset scans over IDs,
// then loads records through the work repository.
//
// Upstream gap (#25): internal/store/postgres has no RecoveryScanner.
type pgScanner struct {
	*postgres.LeaseRepo
	db   *postgres.DB
	work *postgres.WorkStore
}

// A zero cursor ID is encoded as NULL, hence the IS NULL guard.
const (
	scanJobsSQL = `SELECT workspace_id, id FROM jobs
WHERE state NOT IN ('completed', 'rejected', 'failed', 'cancelled')
  AND ($1::uuid IS NULL OR id > $1::uuid) ORDER BY id LIMIT $2`
	scanRunsSQL = `SELECT workspace_id, id FROM runs
WHERE status IN ('starting', 'running')
  AND ($1::uuid IS NULL OR id > $1::uuid) ORDER BY id LIMIT $2`
	scanDeliveriesSQL = `SELECT workspace_id, job_id, effect FROM deliveries
WHERE status <> 'confirmed'
  AND ($1::uuid IS NULL OR id > $1::uuid) ORDER BY id LIMIT $2`
)

func scanLimit(n int) int {
	if n <= 0 || n > 1000 {
		return 100
	}
	return n
}

type scanRef struct {
	ws     domain.WorkspaceID
	job    domain.JobID
	run    domain.RunID
	effect string
}

func (s pgScanner) ScanNonterminalJobs(ctx context.Context, after domain.JobID, limit int) ([]domain.Job, error) {
	refs, err := scanRefs(ctx, s.db, scanJobsSQL, after, limit, func(r pgx.Rows, x *scanRef) error { return r.Scan(&x.ws, &x.job) })
	if err != nil {
		return nil, err
	}
	return loadAll(refs, func(x scanRef) (domain.Job, error) { return s.work.GetJob(ctx, x.ws, x.job) })
}

func (s pgScanner) ScanActiveRuns(ctx context.Context, after domain.RunID, limit int) ([]domain.Run, error) {
	refs, err := scanRefs(ctx, s.db, scanRunsSQL, after, limit, func(r pgx.Rows, x *scanRef) error { return r.Scan(&x.ws, &x.run) })
	if err != nil {
		return nil, err
	}
	return loadAll(refs, func(x scanRef) (domain.Run, error) { return s.work.GetRun(ctx, x.ws, x.run) })
}

func (s pgScanner) ScanUnconfirmedDeliveries(ctx context.Context, after domain.DeliveryID, limit int) ([]domain.Delivery, error) {
	refs, err := scanRefs(ctx, s.db, scanDeliveriesSQL, after, limit, func(r pgx.Rows, x *scanRef) error {
		return r.Scan(&x.ws, &x.job, &x.effect)
	})
	if err != nil {
		return nil, err
	}
	return loadAll(refs, func(x scanRef) (domain.Delivery, error) {
		return s.work.GetDelivery(ctx, x.ws, x.job, domain.EffectKind(x.effect))
	})
}

func scanRefs(ctx context.Context, db *postgres.DB, sql string, after any, limit int, scan func(pgx.Rows, *scanRef) error) ([]scanRef, error) {
	rows, err := db.Querier(ctx).Query(ctx, sql, after, scanLimit(limit))
	if err != nil {
		return nil, domain.Transient(domain.KindUnavailable, "recovery_scan", "recovery scan failed", err)
	}
	defer rows.Close()
	var out []scanRef
	for rows.Next() {
		var x scanRef
		if err := scan(rows, &x); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// loadAll loads each referenced record, skipping ones deleted since the scan.
func loadAll[T any](refs []scanRef, get func(scanRef) (T, error)) ([]T, error) {
	out := make([]T, 0, len(refs))
	for _, x := range refs {
		v, err := get(x)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}
