package postgres

import (
	"context"

	"github.com/muniperez/munibot/internal/ports"
)

// Store aggregates repositories sharing the same Postgres transaction runner.
type Store struct {
	db         *DB
	work       *WorkStore
	users      *UserStore
	principals *PrincipalStore
	workspaces *WorkspaceStore
	members    *MembershipStore
	audit      *AuditStore
	codes      *CodeStore
	quota      *QuotaRepo
	chat       *ChatRepo
	leases     *LeaseRepo
	receipts   *ReceiptStore
	capacity   *CapacityStore
}

var _ ports.Store = (*Store)(nil)

// NewStore uses database-backed lease verification for fenced work writes.
func NewStore(db *DB) *Store {
	return &Store{
		db:         db,
		work:       NewWorkStore(db, WithFenceVerifier(LeaseTableFenceVerifier)),
		users:      NewUserStore(db),
		principals: NewPrincipalStore(db),
		workspaces: NewWorkspaceStore(db),
		members:    NewMembershipStore(db),
		audit:      NewAuditStore(db),
		codes:      NewCodeStore(db),
		quota:      NewQuotaRepo(db),
		chat:       NewChatRepo(db),
		leases:     NewLeaseRepo(db),
		receipts:   NewReceiptStore(db),
		capacity:   NewCapacityStore(db),
	}
}

func (s *Store) InTx(ctx context.Context, fn func(context.Context) error) error {
	return s.db.WithTx(ctx, fn)
}

func (s *Store) Users() ports.UserRepository               { return s.users }
func (s *Store) Principals() ports.PrincipalRepository     { return s.principals }
func (s *Store) Workspaces() ports.WorkspaceRepository     { return s.workspaces }
func (s *Store) Memberships() ports.MembershipRepository   { return s.members }
func (s *Store) Audit() ports.AuditRepository              { return s.audit }
func (s *Store) Projects() ports.ProjectRepository         { return s.work }
func (s *Store) Requests() ports.RequestRepository         { return s.work }
func (s *Store) Jobs() ports.JobRepository                 { return s.work }
func (s *Store) Plans() ports.PlanRepository               { return s.work }
func (s *Store) Subtasks() ports.SubtaskRepository         { return s.work }
func (s *Store) Runs() ports.RunRepository                 { return s.work }
func (s *Store) WorkerEvents() ports.WorkerEventRepository { return s.work }
func (s *Store) Artifacts() ports.ArtifactRepository       { return s.work }
func (s *Store) Deliveries() ports.DeliveryRepository      { return s.work }
func (s *Store) Quota() ports.QuotaRepository              { return s.quota }
func (s *Store) Chat() ports.ChatRepository                { return s.chat }
func (s *Store) Leases() ports.LeaseRepository             { return s.leases }
func (s *Store) Capacity() ports.CapacityRepository        { return s.capacity }
func (s *Store) Receipts() ports.ReceiptRepository         { return s.receipts }
func (s *Store) Codes() ports.CodeRepository               { return s.codes }

// Recovery returns the privileged scanner for the same database.
func (s *Store) Recovery() ports.RecoveryScanner {
	return recoveryScanner{db: s.db, leases: s.leases}
}

// Slots exposes recovery scans over the same store as Capacity.
func (s *Store) Slots() *CapacityStore { return s.capacity }
