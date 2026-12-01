package ports

import (
	"context"
	"time"

	"github.com/muniperez/munibot/internal/domain"
)

// UserRepository stores internal users.
type UserRepository interface {
	CreateUser(ctx context.Context, u domain.User) error
	GetUser(ctx context.Context, id domain.UserID) (domain.User, error)
}

// PrincipalRepository stores external identity links. (Provider,
// ExternalSubject) is unique, including for disabled principals; a duplicate
// returns domain.ErrConflict.
type PrincipalRepository interface {
	CreatePrincipal(ctx context.Context, p domain.Principal) error
	// PrincipalByExternal looks up the exact (provider, subject) pair.
	PrincipalByExternal(ctx context.Context, provider domain.Provider, subject string) (domain.Principal, error)
	ListPrincipals(ctx context.Context, user domain.UserID) ([]domain.Principal, error)
	// UpdatePrincipalProfile refreshes display-only fields.
	UpdatePrincipalProfile(ctx context.Context, id domain.PrincipalID, displayName, loginName string, at time.Time) error
}

// WorkspaceRepository stores workspaces.
type WorkspaceRepository interface {
	CreateWorkspace(ctx context.Context, w domain.Workspace) error
	GetWorkspace(ctx context.Context, id domain.WorkspaceID) (domain.Workspace, error)
}

// MembershipRepository stores memberships, unique per (workspace, user).
type MembershipRepository interface {
	// PutMembership creates or replaces a membership. It returns
	// domain.ErrFailedPrecondition (code "last_owner") if the change would
	// leave the workspace without an active owner.
	PutMembership(ctx context.Context, m domain.Membership) error
	GetMembership(ctx context.Context, ws domain.WorkspaceID, user domain.UserID) (domain.Membership, error)
	ListMemberships(ctx context.Context, ws domain.WorkspaceID) ([]domain.Membership, error)
	ListUserMemberships(ctx context.Context, user domain.UserID) ([]domain.Membership, error)
}

// AuditFilter bounds an audit listing.
type AuditFilter struct {
	Since time.Time
	Limit int
}

// AuditRepository is an append-only audit log.
type AuditRepository interface {
	AppendAudit(ctx context.Context, e domain.AuditEvent) error
	// ListAudit returns events in ws, newest first.
	ListAudit(ctx context.Context, ws domain.WorkspaceID, f AuditFilter) ([]domain.AuditEvent, error)
}

// ProjectRepository stores projects.
type ProjectRepository interface {
	CreateProject(ctx context.Context, p domain.Project) error
	GetProject(ctx context.Context, ws domain.WorkspaceID, id domain.ProjectID) (domain.Project, error)
	ListProjects(ctx context.Context, ws domain.WorkspaceID) ([]domain.Project, error)
	// ProjectByRepository finds the workspace's project for a GitHub repository ID.
	ProjectByRepository(ctx context.Context, ws domain.WorkspaceID, repositoryID int64) (domain.Project, error)
	UpdateProject(ctx context.Context, p domain.Project) error
}

// RequestRepository stores requests, unique per (workspace, source, key).
type RequestRepository interface {
	// CreateRequest inserts r, or returns the existing request with the same
	// source key and created=false.
	CreateRequest(ctx context.Context, r domain.Request) (stored domain.Request, created bool, err error)
	GetRequest(ctx context.Context, ws domain.WorkspaceID, id domain.RequestID) (domain.Request, error)
	RequestBySource(ctx context.Context, ws domain.WorkspaceID, source domain.Source, key string) (domain.Request, error)
}

// JobFilter selects jobs within a workspace.
type JobFilter struct {
	States    []domain.JobState
	ProjectID domain.ProjectID
	// Limit of 0 means an adapter-defined default.
	Limit int
}

// JobRepository stores jobs and their event log.
type JobRepository interface {
	// CreateJob inserts j and its initial events.
	CreateJob(ctx context.Context, j domain.Job, events ...domain.JobEvent) error
	GetJob(ctx context.Context, ws domain.WorkspaceID, id domain.JobID) (domain.Job, error)
	JobByRequest(ctx context.Context, ws domain.WorkspaceID, req domain.RequestID) (domain.Job, error)
	ListJobs(ctx context.Context, ws domain.WorkspaceID, f JobFilter) ([]domain.Job, error)
	// UpdateJob stores j if the stored version equals expectedVersion and
	// appends events atomically; otherwise domain.ErrConflict.
	UpdateJob(ctx context.Context, j domain.Job, expectedVersion int64, events ...domain.JobEvent) error
	// ListJobEvents returns events with Seq > afterSeq in order.
	ListJobEvents(ctx context.Context, ws domain.WorkspaceID, id domain.JobID, afterSeq int64) ([]domain.JobEvent, error)
	// NonterminalJobForIssue returns the nonterminal GitHub-sourced job for
	// an issue, or domain.ErrNotFound.
	NonterminalJobForIssue(ctx context.Context, ws domain.WorkspaceID, repositoryID int64, issueNumber int) (domain.Job, error)
	// ScanNonterminalJobs is a system recovery scan across workspaces,
	// ordered by job ID, returning up to limit jobs after the cursor.
	ScanNonterminalJobs(ctx context.Context, after domain.JobID, limit int) ([]domain.Job, error)
}

// PlanRepository stores immutable plan revisions.
type PlanRepository interface {
	// CreatePlan inserts a revision; an existing (job, revision) returns
	// domain.ErrConflict.
	CreatePlan(ctx context.Context, p domain.Plan) error
	GetPlan(ctx context.Context, ws domain.WorkspaceID, job domain.JobID, revision int) (domain.Plan, error)
	LatestPlan(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) (domain.Plan, error)
}

// SubtaskRepository stores durable subtasks.
type SubtaskRepository interface {
	// CreateSubtasks inserts tasks; a duplicate (job, key) returns domain.ErrConflict.
	CreateSubtasks(ctx context.Context, tasks ...domain.Subtask) error
	GetSubtask(ctx context.Context, ws domain.WorkspaceID, id domain.SubtaskID) (domain.Subtask, error)
	ListSubtasks(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) ([]domain.Subtask, error)
	UpdateSubtask(ctx context.Context, s domain.Subtask, expectedVersion int64) error
}

// RunRepository stores worker session attempts.
type RunRepository interface {
	CreateRun(ctx context.Context, r domain.Run) error
	GetRun(ctx context.Context, ws domain.WorkspaceID, id domain.RunID) (domain.Run, error)
	ListRuns(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) ([]domain.Run, error)
	UpdateRun(ctx context.Context, r domain.Run, expectedVersion int64) error
	// ScanActiveRuns is a system recovery scan of non-terminal runs.
	ScanActiveRuns(ctx context.Context, after domain.RunID, limit int) ([]domain.Run, error)
}

// WorkerEventRepository stores bounded worker events, unique per (run, seq).
type WorkerEventRepository interface {
	// AppendWorkerEvents ignores events whose (run, seq) already exists.
	AppendWorkerEvents(ctx context.Context, events ...domain.WorkerEvent) error
	ListWorkerEvents(ctx context.Context, ws domain.WorkspaceID, run domain.RunID, afterSeq int64, limit int) ([]domain.WorkerEvent, error)
}

// ArtifactRepository stores result artifacts.
type ArtifactRepository interface {
	CreateArtifact(ctx context.Context, a domain.Artifact) error
	ListArtifacts(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) ([]domain.Artifact, error)
}

// DeliveryRepository stores external-effect intents, unique per
// (workspace, job, effect).
type DeliveryRepository interface {
	// CreateDelivery inserts d, or returns the existing intent and created=false.
	CreateDelivery(ctx context.Context, d domain.Delivery) (stored domain.Delivery, created bool, err error)
	GetDelivery(ctx context.Context, ws domain.WorkspaceID, job domain.JobID, effect domain.EffectKind) (domain.Delivery, error)
	ListDeliveries(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) ([]domain.Delivery, error)
	UpdateDelivery(ctx context.Context, d domain.Delivery, expectedVersion int64) error
	// ScanUnconfirmedDeliveries is a system recovery scan of pending and
	// uncertain intents.
	ScanUnconfirmedDeliveries(ctx context.Context, after domain.DeliveryID, limit int) ([]domain.Delivery, error)
}

// QuotaRepository stores usage observations and limit holds.
type QuotaRepository interface {
	// RecordUsage ignores an observation whose (run, seq) already exists.
	RecordUsage(ctx context.Context, u domain.UsageObservation) error
	// PutQuotaRecord creates or CAS-updates the hold for (workspace,
	// provider, account, scope). expectedVersion 0 means create.
	PutQuotaRecord(ctx context.Context, q domain.QuotaRecord, expectedVersion int64) error
	GetQuotaRecord(ctx context.Context, ws domain.WorkspaceID, provider, accountRef, scope string) (domain.QuotaRecord, error)
	ListQuotaRecords(ctx context.Context, ws domain.WorkspaceID) ([]domain.QuotaRecord, error)
}

// ChatRepository stores manager conversations. The conversation is
// identified by (workspace, owner); there is no client-supplied
// conversation ID.
type ChatRepository interface {
	// AppendChatMessage assigns the next Seq and inserts m. A user message
	// whose source key already exists returns the existing message and
	// created=false.
	AppendChatMessage(ctx context.Context, m domain.ChatMessage) (stored domain.ChatMessage, created bool, err error)
	GetChatMessage(ctx context.Context, ws domain.WorkspaceID, owner domain.UserID, id domain.ChatMessageID) (domain.ChatMessage, error)
	// ListChatMessages returns up to limit messages with Seq < beforeSeq
	// (0 = latest), in ascending Seq order.
	ListChatMessages(ctx context.Context, ws domain.WorkspaceID, owner domain.UserID, beforeSeq int64, limit int) ([]domain.ChatMessage, error)
	UpdateChatMessage(ctx context.Context, m domain.ChatMessage) error
}

// LeaseRepository manages database-backed leases with fencing tokens,
// compared against database time.
type LeaseRepository interface {
	// AcquireLease claims key for owner if free or expired, returning a lease
	// with a strictly greater fencing token; otherwise domain.ErrConflict.
	AcquireLease(ctx context.Context, key domain.LeaseKey, owner string, ttl time.Duration) (domain.Lease, error)
	// RenewLease extends a lease held with token; otherwise domain.ErrConflict.
	RenewLease(ctx context.Context, key domain.LeaseKey, token int64, ttl time.Duration) (domain.Lease, error)
	// ReleaseLease releases a lease held with token. Releasing a lease no
	// longer held is a no-op.
	ReleaseLease(ctx context.Context, key domain.LeaseKey, token int64) error
	// ScanExpiredLeases is a system recovery scan.
	ScanExpiredLeases(ctx context.Context, limit int) ([]domain.Lease, error)
}

// SlotPool separates work and chat capacity.
type SlotPool string

// Slot pools.
const (
	PoolWork SlotPool = "work"
	PoolChat SlotPool = "chat"
)

// SlotRequest asks for one session slot across all capacity scopes.
type SlotRequest struct {
	Pool        SlotPool
	WorkspaceID domain.WorkspaceID
	Provider    string
	AccountRef  string
	// Holder is the run that will own the slot.
	Holder domain.RunID
}

// SlotLimits are the effective caps for a request; zero means no slot.
type SlotLimits struct {
	Global, Workspace, Provider, Account int
}

// CapacityRepository reserves concurrency slots atomically across the
// global, workspace, provider, and credential-account scopes.
type CapacityRepository interface {
	// ReserveSlot returns true if a slot was reserved for req.Holder within
	// limits at every scope. Reserving again for the same holder is a no-op
	// returning true.
	ReserveSlot(ctx context.Context, req SlotRequest, limits SlotLimits) (bool, error)
	// ReleaseSlot releases the holder's slot after its process is confirmed
	// stopped. Releasing an absent slot is a no-op.
	ReleaseSlot(ctx context.Context, holder domain.RunID) error
}

// Store aggregates every repository plus the transaction runner, for
// composition and fakes.
type Store interface {
	TxRunner
	Users() UserRepository
	Principals() PrincipalRepository
	Workspaces() WorkspaceRepository
	Memberships() MembershipRepository
	Audit() AuditRepository
	Projects() ProjectRepository
	Requests() RequestRepository
	Jobs() JobRepository
	Plans() PlanRepository
	Subtasks() SubtaskRepository
	Runs() RunRepository
	WorkerEvents() WorkerEventRepository
	Artifacts() ArtifactRepository
	Deliveries() DeliveryRepository
	Quota() QuotaRepository
	Chat() ChatRepository
	Leases() LeaseRepository
	Capacity() CapacityRepository
}
