package portstest

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

type memberKey struct {
	ws   domain.WorkspaceID
	user domain.UserID
}

type planKey struct {
	job domain.JobID
	rev int
}

type usageKey struct {
	run domain.RunID
	seq int64
}

type quotaKey struct {
	ws                       domain.WorkspaceID
	provider, account, scope string
}

type state struct {
	users        map[domain.UserID]domain.User
	principals   map[domain.PrincipalID]domain.Principal
	workspaces   map[domain.WorkspaceID]domain.Workspace
	memberships  map[memberKey]domain.Membership
	audit        []domain.AuditEvent
	projects     map[domain.ProjectID]domain.Project
	requests     map[domain.RequestID]domain.Request
	jobs         map[domain.JobID]domain.Job
	jobEvents    map[domain.JobID][]domain.JobEvent
	plans        map[planKey]domain.Plan
	subtasks     map[domain.SubtaskID]domain.Subtask
	runs         map[domain.RunID]domain.Run
	workerEvents map[domain.RunID][]domain.WorkerEvent
	artifacts    []domain.Artifact
	deliveries   map[domain.DeliveryID]domain.Delivery
	usage        map[usageKey]domain.UsageObservation
	quota        map[quotaKey]domain.QuotaRecord
	chat         map[memberKey][]domain.ChatMessage
	leases       map[domain.LeaseKey]domain.Lease
	leaseSeq     int64
	slots        map[domain.RunID]ports.SlotRequest
	receipts     map[domain.ReceiptID]domain.Receipt
	codes        map[domain.OneTimeCodeID]domain.OneTimeCode
	wakeups      []ports.Wakeup
}

func newState() *state {
	return &state{
		users:        map[domain.UserID]domain.User{},
		principals:   map[domain.PrincipalID]domain.Principal{},
		workspaces:   map[domain.WorkspaceID]domain.Workspace{},
		memberships:  map[memberKey]domain.Membership{},
		projects:     map[domain.ProjectID]domain.Project{},
		requests:     map[domain.RequestID]domain.Request{},
		jobs:         map[domain.JobID]domain.Job{},
		jobEvents:    map[domain.JobID][]domain.JobEvent{},
		plans:        map[planKey]domain.Plan{},
		subtasks:     map[domain.SubtaskID]domain.Subtask{},
		runs:         map[domain.RunID]domain.Run{},
		workerEvents: map[domain.RunID][]domain.WorkerEvent{},
		deliveries:   map[domain.DeliveryID]domain.Delivery{},
		usage:        map[usageKey]domain.UsageObservation{},
		quota:        map[quotaKey]domain.QuotaRecord{},
		chat:         map[memberKey][]domain.ChatMessage{},
		leases:       map[domain.LeaseKey]domain.Lease{},
		slots:        map[domain.RunID]ports.SlotRequest{},
		receipts:     map[domain.ReceiptID]domain.Receipt{},
		codes:        map[domain.OneTimeCodeID]domain.OneTimeCode{},
	}
}

// clone copies the maps. Stored values are deep-copied on ingress and
// egress, and slices stored in maps are never mutated in place (writers copy
// before modifying), so sharing them with the snapshot is safe.
func (s *state) clone() *state {
	c := *s
	c.users = maps.Clone(s.users)
	c.principals = maps.Clone(s.principals)
	c.workspaces = maps.Clone(s.workspaces)
	c.memberships = maps.Clone(s.memberships)
	c.audit = slices.Clip(s.audit)
	c.projects = maps.Clone(s.projects)
	c.requests = maps.Clone(s.requests)
	c.jobs = maps.Clone(s.jobs)
	c.jobEvents = maps.Clone(s.jobEvents)
	c.plans = maps.Clone(s.plans)
	c.subtasks = maps.Clone(s.subtasks)
	c.runs = maps.Clone(s.runs)
	c.workerEvents = maps.Clone(s.workerEvents)
	c.artifacts = slices.Clip(s.artifacts)
	c.deliveries = maps.Clone(s.deliveries)
	c.usage = maps.Clone(s.usage)
	c.quota = maps.Clone(s.quota)
	c.chat = maps.Clone(s.chat)
	c.leases = maps.Clone(s.leases)
	c.slots = maps.Clone(s.slots)
	c.receipts = maps.Clone(s.receipts)
	c.codes = maps.Clone(s.codes)
	c.wakeups = slices.Clip(s.wakeups)
	return &c
}

type txKey struct{}

// Store is an in-memory implementation of [ports.Store] and [ports.Queue];
// [Store.Recovery] returns its [ports.RecoveryScanner]. It is safe for
// concurrent use; transactions are serialized. Records are deep-copied in
// and out, so callers never alias stored state.
type Store struct {
	mu    sync.Mutex
	st    *state
	clock ports.Clock
}

// NewStore returns an empty store. clock drives lease expiry; nil uses a
// zero-time [Clock].
func NewStore(clock ports.Clock) *Store {
	if clock == nil {
		clock = &Clock{}
	}
	return &Store{st: newState(), clock: clock}
}

var (
	_ ports.Store = (*Store)(nil)
	_ ports.Queue = (*Store)(nil)
)

func (s *Store) inTx(ctx context.Context) bool { return ctx.Value(txKey{}) == s }

// InTx implements [ports.TxRunner].
func (s *Store) InTx(ctx context.Context, fn func(ctx context.Context) error) (err error) {
	if s.inTx(ctx) {
		return fn(ctx)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := s.st.clone()
	defer func() {
		if r := recover(); r != nil {
			s.st = snap
			panic(r)
		}
		if err != nil {
			s.st = snap
		}
	}()
	return fn(context.WithValue(ctx, txKey{}, s))
}

func (s *Store) do(ctx context.Context, fn func(st *state) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.inTx(ctx) {
		return fn(s.st)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return fn(s.st)
}

// Repository accessors.
func (s *Store) Users() ports.UserRepository               { return s }
func (s *Store) Principals() ports.PrincipalRepository     { return s }
func (s *Store) Workspaces() ports.WorkspaceRepository     { return s }
func (s *Store) Memberships() ports.MembershipRepository   { return s }
func (s *Store) Audit() ports.AuditRepository              { return s }
func (s *Store) Projects() ports.ProjectRepository         { return s }
func (s *Store) Requests() ports.RequestRepository         { return s }
func (s *Store) Jobs() ports.JobRepository                 { return s }
func (s *Store) Plans() ports.PlanRepository               { return s }
func (s *Store) Subtasks() ports.SubtaskRepository         { return s }
func (s *Store) Runs() ports.RunRepository                 { return s }
func (s *Store) WorkerEvents() ports.WorkerEventRepository { return s }
func (s *Store) Artifacts() ports.ArtifactRepository       { return s }
func (s *Store) Deliveries() ports.DeliveryRepository      { return s }
func (s *Store) Quota() ports.QuotaRepository              { return s }
func (s *Store) Chat() ports.ChatRepository                { return s }
func (s *Store) Leases() ports.LeaseRepository             { return s }
func (s *Store) Capacity() ports.CapacityRepository        { return s }
func (s *Store) Receipts() ports.ReceiptRepository         { return s }
func (s *Store) Codes() ports.CodeRepository               { return s }

// Recovery returns the privileged cross-workspace scanner.
func (s *Store) Recovery() ports.RecoveryScanner { return recovery{s} }

type recovery struct{ s *Store }

// checkFence verifies f names an unexpired lease in ws holding f.Token. A
// zero fence passes only when !required.
func (s *Store) checkFence(st *state, ws domain.WorkspaceID, f domain.Fence, required bool) error {
	if f.IsZero() {
		if required {
			return domain.Permanent(domain.KindInvalid, "fence_required", "write requires a lease fence", nil)
		}
		return nil
	}
	l, ok := st.leases[f.Key]
	if !ok || f.Key.WorkspaceID != ws || l.Token != f.Token || !s.clock.Now().Before(l.ExpiresAt) {
		return conflict("lease_lost")
	}
	return nil
}

func notFound() error {
	return domain.Permanent(domain.KindNotFound, "not_found", "not found", nil)
}

func conflict(code string) error {
	return domain.Permanent(domain.KindConflict, code, "conflict", nil)
}

func idLess[T interface{ UUID() uuid.UUID }](a, b T) bool {
	ua, ub := a.UUID(), b.UUID()
	return bytes.Compare(ua[:], ub[:]) < 0
}

// --- identity ---

// CreateUser implements [ports.UserRepository].
func (s *Store) CreateUser(ctx context.Context, u domain.User) error {
	return s.do(ctx, func(st *state) error {
		if u.ID.IsZero() {
			return domain.Permanent(domain.KindInvalid, "id_required", "user requires id", nil)
		}
		if _, ok := st.users[u.ID]; ok {
			return conflict("duplicate_user")
		}
		st.users[u.ID] = u
		return nil
	})
}

// GetUser implements [ports.UserRepository].
func (s *Store) GetUser(ctx context.Context, id domain.UserID) (u domain.User, err error) {
	err = s.do(ctx, func(st *state) error {
		var ok bool
		if u, ok = st.users[id]; !ok {
			return notFound()
		}
		return nil
	})
	return u, err
}

// CreatePrincipal implements [ports.PrincipalRepository].
func (s *Store) CreatePrincipal(ctx context.Context, p domain.Principal) error {
	return s.do(ctx, func(st *state) error {
		if p.ID.IsZero() || p.UserID.IsZero() || p.Provider == "" || p.ExternalSubject == "" {
			return domain.Permanent(domain.KindInvalid, "principal_incomplete", "principal requires id, user, provider and subject", nil)
		}
		if _, ok := st.users[p.UserID]; !ok {
			return domain.Permanent(domain.KindInvalid, "unknown_user", "principal references unknown user", nil)
		}
		for _, q := range st.principals {
			if q.ID == p.ID || (q.Provider == p.Provider && q.ExternalSubject == p.ExternalSubject) {
				return conflict("duplicate_principal")
			}
		}
		st.principals[p.ID] = p
		return nil
	})
}

// PrincipalByExternal implements [ports.PrincipalRepository].
func (s *Store) PrincipalByExternal(ctx context.Context, provider domain.Provider, subject string) (p domain.Principal, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, q := range st.principals {
			if q.Provider == provider && q.ExternalSubject == subject {
				p = q
				return nil
			}
		}
		return notFound()
	})
	return p, err
}

// ListPrincipals implements [ports.PrincipalRepository].
func (s *Store) ListPrincipals(ctx context.Context, user domain.UserID) (out []domain.Principal, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, p := range st.principals {
			if p.UserID == user {
				out = append(out, p)
			}
		}
		sort.Slice(out, func(i, j int) bool { return idLess(out[i].ID, out[j].ID) })
		return nil
	})
	return out, err
}

// UpdatePrincipalProfile implements [ports.PrincipalRepository].
func (s *Store) UpdatePrincipalProfile(ctx context.Context, id domain.PrincipalID, displayName, loginName string, at time.Time) error {
	return s.do(ctx, func(st *state) error {
		p, ok := st.principals[id]
		if !ok {
			return notFound()
		}
		p.DisplayName, p.LoginName, p.ProfileUpdatedAt = displayName, loginName, at
		st.principals[id] = p
		return nil
	})
}

// CreateWorkspace implements [ports.WorkspaceRepository].
func (s *Store) CreateWorkspace(ctx context.Context, w domain.Workspace) error {
	return s.do(ctx, func(st *state) error {
		if w.ID.IsZero() {
			return domain.Permanent(domain.KindInvalid, "id_required", "workspace requires id", nil)
		}
		if _, ok := st.workspaces[w.ID]; ok {
			return conflict("duplicate_workspace")
		}
		st.workspaces[w.ID] = w
		return nil
	})
}

// GetWorkspace implements [ports.WorkspaceRepository].
func (s *Store) GetWorkspace(ctx context.Context, id domain.WorkspaceID) (w domain.Workspace, err error) {
	err = s.do(ctx, func(st *state) error {
		var ok bool
		if w, ok = st.workspaces[id]; !ok {
			return notFound()
		}
		return nil
	})
	return w, err
}

func activeOwners(st *state, ws domain.WorkspaceID) int {
	n := 0
	for k, m := range st.memberships {
		if k.ws == ws && m.Active() && m.Role == domain.RoleOwner {
			n++
		}
	}
	return n
}

// PutMembership implements [ports.MembershipRepository].
func (s *Store) PutMembership(ctx context.Context, m domain.Membership) error {
	return s.do(ctx, func(st *state) error {
		if !m.Role.Valid() {
			return domain.Permanent(domain.KindInvalid, "unknown_role", "unknown role", nil)
		}
		if _, ok := st.workspaces[m.WorkspaceID]; !ok {
			return notFound()
		}
		if _, ok := st.users[m.UserID]; !ok {
			return domain.Permanent(domain.KindInvalid, "unknown_user", "membership references unknown user", nil)
		}
		k := memberKey{m.WorkspaceID, m.UserID}
		before := activeOwners(st, m.WorkspaceID)
		prev, had := st.memberships[k]
		st.memberships[k] = m
		if before > 0 && activeOwners(st, m.WorkspaceID) == 0 {
			if had {
				st.memberships[k] = prev
			} else {
				delete(st.memberships, k)
			}
			return domain.Permanent(domain.KindFailedPrecondition, "last_owner", "workspace must keep an active owner", nil)
		}
		return nil
	})
}

// GetMembership implements [ports.MembershipRepository].
func (s *Store) GetMembership(ctx context.Context, ws domain.WorkspaceID, user domain.UserID) (m domain.Membership, err error) {
	err = s.do(ctx, func(st *state) error {
		var ok bool
		if m, ok = st.memberships[memberKey{ws, user}]; !ok {
			return notFound()
		}
		return nil
	})
	return m, err
}

// ListMemberships implements [ports.MembershipRepository].
func (s *Store) ListMemberships(ctx context.Context, ws domain.WorkspaceID) ([]domain.Membership, error) {
	return s.listMemberships(ctx, func(k memberKey) bool { return k.ws == ws })
}

// ListUserMemberships implements [ports.MembershipRepository].
func (s *Store) ListUserMemberships(ctx context.Context, user domain.UserID) ([]domain.Membership, error) {
	return s.listMemberships(ctx, func(k memberKey) bool { return k.user == user })
}

func (s *Store) listMemberships(ctx context.Context, match func(memberKey) bool) (out []domain.Membership, err error) {
	err = s.do(ctx, func(st *state) error {
		for k, m := range st.memberships {
			if match(k) {
				out = append(out, m)
			}
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].WorkspaceID != out[j].WorkspaceID {
				return idLess(out[i].WorkspaceID, out[j].WorkspaceID)
			}
			return idLess(out[i].UserID, out[j].UserID)
		})
		return nil
	})
	return out, err
}

// AppendAudit implements [ports.AuditRepository].
func (s *Store) AppendAudit(ctx context.Context, e domain.AuditEvent) error {
	return s.do(ctx, func(st *state) error {
		if e.ID.IsZero() || e.Action == "" || e.Decision == "" {
			return domain.Permanent(domain.KindInvalid, "audit_incomplete", "audit event requires id, action and decision", nil)
		}
		st.audit = append(st.audit, e)
		return nil
	})
}

// ListAudit implements [ports.AuditRepository].
func (s *Store) ListAudit(ctx context.Context, ws domain.WorkspaceID, f ports.AuditFilter) (out []domain.AuditEvent, err error) {
	err = s.do(ctx, func(st *state) error {
		for i := len(st.audit) - 1; i >= 0; i-- {
			e := st.audit[i]
			if e.WorkspaceID != ws || (!f.Since.IsZero() && e.OccurredAt.Before(f.Since)) {
				continue
			}
			out = append(out, e)
			if f.Limit > 0 && len(out) == f.Limit {
				break
			}
		}
		return nil
	})
	return out, err
}

// AuditEvents returns every audit event in insertion order, for assertions.
func (s *Store) AuditEvents() []domain.AuditEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.st.audit)
}

// --- work ---

func checkOwned(o domain.Ownership, id interface{ IsZero() bool }) error {
	if err := o.Validate(); err != nil {
		return err
	}
	if id.IsZero() {
		return domain.Permanent(domain.KindInvalid, "id_required", "record requires id", nil)
	}
	return nil
}

// CreateProject implements [ports.ProjectRepository].
func (s *Store) CreateProject(ctx context.Context, p domain.Project) error {
	return s.do(ctx, func(st *state) error {
		if err := checkOwned(p.Ownership, p.ID); err != nil {
			return err
		}
		if _, ok := st.projects[p.ID]; ok {
			return conflict("duplicate_project")
		}
		for _, q := range st.projects {
			if q.WorkspaceID == p.WorkspaceID && p.Repository.ID != 0 && q.Repository.ID == p.Repository.ID {
				return conflict("duplicate_repository")
			}
		}
		st.projects[p.ID] = cloneProject(p)
		return nil
	})
}

func cloneProject(p domain.Project) domain.Project {
	p.Checks = slices.Clone(p.Checks)
	for i := range p.Checks {
		p.Checks[i].Argv = slices.Clone(p.Checks[i].Argv)
	}
	p.ProtectedPathOptIns = slices.Clone(p.ProtectedPathOptIns)
	p.ExtraProtectedPaths = slices.Clone(p.ExtraProtectedPaths)
	return p
}

// GetProject implements [ports.ProjectRepository].
func (s *Store) GetProject(ctx context.Context, ws domain.WorkspaceID, id domain.ProjectID) (p domain.Project, err error) {
	err = s.do(ctx, func(st *state) error {
		q, ok := st.projects[id]
		if !ok || q.WorkspaceID != ws {
			return notFound()
		}
		p = cloneProject(q)
		return nil
	})
	return p, err
}

// ListProjects implements [ports.ProjectRepository].
func (s *Store) ListProjects(ctx context.Context, ws domain.WorkspaceID) (out []domain.Project, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, p := range st.projects {
			if p.WorkspaceID == ws {
				out = append(out, cloneProject(p))
			}
		}
		sort.Slice(out, func(i, j int) bool { return idLess(out[i].ID, out[j].ID) })
		return nil
	})
	return out, err
}

// ProjectByRepository implements [ports.ProjectRepository].
func (s *Store) ProjectByRepository(ctx context.Context, ws domain.WorkspaceID, repositoryID int64) (p domain.Project, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, q := range st.projects {
			if q.WorkspaceID == ws && q.Repository.ID == repositoryID {
				p = cloneProject(q)
				return nil
			}
		}
		return notFound()
	})
	return p, err
}

// UpdateProject implements [ports.ProjectRepository].
func (s *Store) UpdateProject(ctx context.Context, p domain.Project) error {
	return s.do(ctx, func(st *state) error {
		q, ok := st.projects[p.ID]
		if !ok || q.WorkspaceID != p.WorkspaceID {
			return notFound()
		}
		if q.OwnerID != p.OwnerID {
			return domain.Permanent(domain.KindFailedPrecondition, "owner_change", "ownership transfer is an explicit operation", nil)
		}
		st.projects[p.ID] = cloneProject(p)
		return nil
	})
}

// CreateRequest implements [ports.RequestRepository].
func (s *Store) CreateRequest(ctx context.Context, r domain.Request) (stored domain.Request, created bool, err error) {
	err = s.do(ctx, func(st *state) error {
		if err := r.Validate(); err != nil {
			return err
		}
		for _, q := range st.requests {
			if q.WorkspaceID == r.WorkspaceID && q.Source.Source == r.Source.Source && q.Source.Key == r.Source.Key {
				stored = cloneRequest(q)
				return nil
			}
		}
		if _, ok := st.requests[r.ID]; ok {
			return conflict("duplicate_request")
		}
		st.requests[r.ID] = cloneRequest(r)
		stored, created = cloneRequest(r), true
		return nil
	})
	return stored, created, err
}

// GetRequest implements [ports.RequestRepository].
func (s *Store) GetRequest(ctx context.Context, ws domain.WorkspaceID, id domain.RequestID) (r domain.Request, err error) {
	err = s.do(ctx, func(st *state) error {
		q, ok := st.requests[id]
		if !ok || q.WorkspaceID != ws {
			return notFound()
		}
		r = cloneRequest(q)
		return nil
	})
	return r, err
}

// RequestBySource implements [ports.RequestRepository].
func (s *Store) RequestBySource(ctx context.Context, ws domain.WorkspaceID, source domain.Source, key string) (r domain.Request, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, q := range st.requests {
			if q.WorkspaceID == ws && q.Source.Source == source && q.Source.Key == key {
				r = cloneRequest(q)
				return nil
			}
		}
		return notFound()
	})
	return r, err
}

func cloneRequest(r domain.Request) domain.Request {
	r.Issue = clonePtr(r.Issue)
	r.Snapshot = clonePtr(r.Snapshot)
	return r
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneEvent(e domain.JobEvent) domain.JobEvent {
	e.Cancellation = clonePtr(e.Cancellation)
	return e
}

func cloneTask(t domain.PlanTask) domain.PlanTask {
	t.OwnedPaths = slices.Clone(t.OwnedPaths)
	t.DependsOn = slices.Clone(t.DependsOn)
	t.Acceptance = slices.Clone(t.Acceptance)
	return t
}

func clonePlan(p domain.Plan) domain.Plan {
	p.Document.Acceptance = slices.Clone(p.Document.Acceptance)
	p.Document.Subtasks = slices.Clone(p.Document.Subtasks)
	for i := range p.Document.Subtasks {
		p.Document.Subtasks[i] = cloneTask(p.Document.Subtasks[i])
	}
	return p
}

func cloneSubtask(t domain.Subtask) domain.Subtask {
	t.Spec = cloneTask(t.Spec)
	return t
}

func cloneWorkerEvent(e domain.WorkerEvent) domain.WorkerEvent {
	e.Attributes = maps.Clone(e.Attributes)
	return e
}

func cloneArtifact(a domain.Artifact) domain.Artifact {
	a.Attributes = maps.Clone(a.Attributes)
	return a
}

func cloneJob(j domain.Job) domain.Job {
	j.ApprovedPublish = clonePtr(j.ApprovedPublish)
	if j.Gate != nil {
		g := *j.Gate
		j.Gate = &g
	}
	if j.Cancellation != nil {
		c := *j.Cancellation
		j.Cancellation = &c
	}
	return j
}

func appendJobEvents(st *state, j domain.Job, events []domain.JobEvent) error {
	cur := st.jobEvents[j.ID]
	last := int64(0)
	if n := len(cur); n > 0 {
		last = cur[n-1].Seq
	}
	next := slices.Clone(cur)
	for _, e := range events {
		if e.JobID != j.ID || e.WorkspaceID != j.WorkspaceID {
			return domain.Permanent(domain.KindInvalid, "event_mismatch", "event does not belong to job", nil)
		}
		if e.Seq <= last {
			return conflict("stale_event_seq")
		}
		last = e.Seq
		next = append(next, cloneEvent(e))
	}
	st.jobEvents[j.ID] = next
	return nil
}

// CreateJob implements [ports.JobRepository].
func (s *Store) CreateJob(ctx context.Context, j domain.Job, events ...domain.JobEvent) error {
	return s.do(ctx, func(st *state) error {
		if err := checkOwned(j.Ownership, j.ID); err != nil {
			return err
		}
		if _, ok := st.jobs[j.ID]; ok {
			return conflict("duplicate_job")
		}
		if r, ok := st.requests[j.RequestID]; !ok || r.WorkspaceID != j.WorkspaceID {
			return domain.Permanent(domain.KindInvalid, "unknown_request", "job references unknown request", nil)
		}
		for _, q := range st.jobs {
			if q.RequestID == j.RequestID {
				return conflict("duplicate_job_for_request")
			}
		}
		if err := appendJobEvents(st, j, events); err != nil {
			return err
		}
		st.jobs[j.ID] = cloneJob(j)
		return nil
	})
}

// GetJob implements [ports.JobRepository].
func (s *Store) GetJob(ctx context.Context, ws domain.WorkspaceID, id domain.JobID) (j domain.Job, err error) {
	err = s.do(ctx, func(st *state) error {
		q, ok := st.jobs[id]
		if !ok || q.WorkspaceID != ws {
			return notFound()
		}
		j = cloneJob(q)
		return nil
	})
	return j, err
}

// JobByRequest implements [ports.JobRepository].
func (s *Store) JobByRequest(ctx context.Context, ws domain.WorkspaceID, req domain.RequestID) (j domain.Job, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, q := range st.jobs {
			if q.WorkspaceID == ws && q.RequestID == req {
				j = cloneJob(q)
				return nil
			}
		}
		return notFound()
	})
	return j, err
}

// ListJobs implements [ports.JobRepository]. Results are ordered by ID.
func (s *Store) ListJobs(ctx context.Context, ws domain.WorkspaceID, f ports.JobFilter) (out []domain.Job, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, j := range st.jobs {
			if j.WorkspaceID != ws || (!f.ProjectID.IsZero() && j.ProjectID != f.ProjectID) ||
				(len(f.States) > 0 && !slices.Contains(f.States, j.State)) {
				continue
			}
			out = append(out, cloneJob(j))
		}
		sort.Slice(out, func(i, k int) bool { return idLess(out[i].ID, out[k].ID) })
		if f.Limit > 0 && len(out) > f.Limit {
			out = out[:f.Limit]
		}
		return nil
	})
	return out, err
}

// UpdateJob implements [ports.JobRepository].
func (s *Store) UpdateJob(ctx context.Context, j domain.Job, expectedVersion int64, fence domain.Fence, events ...domain.JobEvent) error {
	return s.do(ctx, func(st *state) error {
		q, ok := st.jobs[j.ID]
		if !ok || q.WorkspaceID != j.WorkspaceID {
			return notFound()
		}
		if err := s.checkFence(st, j.WorkspaceID, fence, false); err != nil {
			return err
		}
		if q.Version != expectedVersion {
			return conflict("version_conflict")
		}
		if j.Version <= expectedVersion {
			return domain.Permanent(domain.KindInvalid, "version_not_advanced", "updated job must advance its version", nil)
		}
		if q.OwnerID != j.OwnerID || q.RequestID != j.RequestID {
			return domain.Permanent(domain.KindFailedPrecondition, "immutable_field", "job ownership and request are immutable", nil)
		}
		if err := appendJobEvents(st, j, events); err != nil {
			return err
		}
		st.jobs[j.ID] = cloneJob(j)
		return nil
	})
}

// ListJobEvents implements [ports.JobRepository].
func (s *Store) ListJobEvents(ctx context.Context, ws domain.WorkspaceID, id domain.JobID, afterSeq int64) (out []domain.JobEvent, err error) {
	err = s.do(ctx, func(st *state) error {
		j, ok := st.jobs[id]
		if !ok || j.WorkspaceID != ws {
			return notFound()
		}
		for _, e := range st.jobEvents[id] {
			if e.Seq > afterSeq {
				out = append(out, cloneEvent(e))
			}
		}
		return nil
	})
	return out, err
}

// NonterminalJobForIssue implements [ports.JobRepository].
func (s *Store) NonterminalJobForIssue(ctx context.Context, ws domain.WorkspaceID, repositoryID int64, issueNumber int) (j domain.Job, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, q := range st.jobs {
			if q.WorkspaceID != ws || q.State.Terminal() {
				continue
			}
			r := st.requests[q.RequestID]
			if r.Source.Source == domain.SourceGitHub && r.Issue != nil &&
				r.Issue.RepositoryID == repositoryID && r.Issue.Number == issueNumber {
				j = cloneJob(q)
				return nil
			}
		}
		return notFound()
	})
	return j, err
}

// ScanNonterminalJobs implements [ports.RecoveryScanner].
func (r recovery) ScanNonterminalJobs(ctx context.Context, after domain.JobID, limit int) (out []domain.Job, err error) {
	err = r.s.do(ctx, func(st *state) error {
		for _, j := range st.jobs {
			if !j.State.Terminal() && idLess(after, j.ID) {
				out = append(out, cloneJob(j))
			}
		}
		sort.Slice(out, func(i, k int) bool { return idLess(out[i].ID, out[k].ID) })
		if limit > 0 && len(out) > limit {
			out = out[:limit]
		}
		return nil
	})
	return out, err
}

// CreatePlan implements [ports.PlanRepository].
func (s *Store) CreatePlan(ctx context.Context, p domain.Plan) error {
	return s.do(ctx, func(st *state) error {
		if err := checkOwned(p.Ownership, p.JobID); err != nil {
			return err
		}
		if p.Revision < 1 {
			return domain.Permanent(domain.KindInvalid, "invalid_revision", "plan revisions start at 1", nil)
		}
		if j, ok := st.jobs[p.JobID]; !ok || j.WorkspaceID != p.WorkspaceID {
			return notFound()
		}
		k := planKey{p.JobID, p.Revision}
		if _, ok := st.plans[k]; ok {
			return conflict("duplicate_plan_revision")
		}
		st.plans[k] = clonePlan(p)
		return nil
	})
}

// GetPlan implements [ports.PlanRepository].
func (s *Store) GetPlan(ctx context.Context, ws domain.WorkspaceID, job domain.JobID, revision int) (p domain.Plan, err error) {
	err = s.do(ctx, func(st *state) error {
		q, ok := st.plans[planKey{job, revision}]
		if !ok || q.WorkspaceID != ws {
			return notFound()
		}
		p = clonePlan(q)
		return nil
	})
	return p, err
}

// LatestPlan implements [ports.PlanRepository].
func (s *Store) LatestPlan(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) (p domain.Plan, err error) {
	err = s.do(ctx, func(st *state) error {
		found := false
		for k, q := range st.plans {
			if k.job == job && q.WorkspaceID == ws && (!found || q.Revision > p.Revision) {
				p, found = q, true
			}
		}
		if !found {
			return notFound()
		}
		p = clonePlan(p)
		return nil
	})
	return p, err
}

// CreateSubtasks implements [ports.SubtaskRepository].
func (s *Store) CreateSubtasks(ctx context.Context, tasks ...domain.Subtask) error {
	return s.do(ctx, func(st *state) error {
		for i, t := range tasks {
			if err := checkOwned(t.Ownership, t.ID); err != nil {
				return err
			}
			if j, ok := st.jobs[t.JobID]; !ok || j.WorkspaceID != t.WorkspaceID {
				return notFound()
			}
			if _, ok := st.subtasks[t.ID]; ok {
				return conflict("duplicate_subtask")
			}
			for _, q := range st.subtasks {
				if q.JobID == t.JobID && q.Key == t.Key {
					return conflict("duplicate_subtask_key")
				}
			}
			for _, q := range tasks[:i] {
				if q.JobID == t.JobID && q.Key == t.Key {
					return conflict("duplicate_subtask_key")
				}
			}
		}
		for _, t := range tasks {
			st.subtasks[t.ID] = cloneSubtask(t)
		}
		return nil
	})
}

// GetSubtask implements [ports.SubtaskRepository].
func (s *Store) GetSubtask(ctx context.Context, ws domain.WorkspaceID, id domain.SubtaskID) (t domain.Subtask, err error) {
	err = s.do(ctx, func(st *state) error {
		q, ok := st.subtasks[id]
		if !ok || q.WorkspaceID != ws {
			return notFound()
		}
		t = cloneSubtask(q)
		return nil
	})
	return t, err
}

// ListSubtasks implements [ports.SubtaskRepository]. Results are ordered by Key.
func (s *Store) ListSubtasks(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) (out []domain.Subtask, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, t := range st.subtasks {
			if t.WorkspaceID == ws && t.JobID == job {
				out = append(out, cloneSubtask(t))
			}
		}
		sort.Slice(out, func(i, k int) bool { return out[i].Key < out[k].Key })
		return nil
	})
	return out, err
}

// UpdateSubtask implements [ports.SubtaskRepository].
func (s *Store) UpdateSubtask(ctx context.Context, t domain.Subtask, expectedVersion int64, fence domain.Fence) error {
	return s.do(ctx, func(st *state) error {
		q, ok := st.subtasks[t.ID]
		if !ok || q.WorkspaceID != t.WorkspaceID {
			return notFound()
		}
		if err := s.checkFence(st, t.WorkspaceID, fence, true); err != nil {
			return err
		}
		if q.Version != expectedVersion {
			return conflict("version_conflict")
		}
		st.subtasks[t.ID] = cloneSubtask(t)
		return nil
	})
}

// CreateRun implements [ports.RunRepository].
func (s *Store) CreateRun(ctx context.Context, r domain.Run) error {
	return s.do(ctx, func(st *state) error {
		if err := checkOwned(r.Ownership, r.ID); err != nil {
			return err
		}
		if _, ok := st.runs[r.ID]; ok {
			return conflict("duplicate_run")
		}
		st.runs[r.ID] = r
		return nil
	})
}

// GetRun implements [ports.RunRepository].
func (s *Store) GetRun(ctx context.Context, ws domain.WorkspaceID, id domain.RunID) (r domain.Run, err error) {
	err = s.do(ctx, func(st *state) error {
		q, ok := st.runs[id]
		if !ok || q.WorkspaceID != ws {
			return notFound()
		}
		r = q
		return nil
	})
	return r, err
}

// ListRuns implements [ports.RunRepository].
func (s *Store) ListRuns(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) (out []domain.Run, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, r := range st.runs {
			if r.WorkspaceID == ws && r.JobID == job {
				out = append(out, r)
			}
		}
		sort.Slice(out, func(i, k int) bool { return idLess(out[i].ID, out[k].ID) })
		return nil
	})
	return out, err
}

// UpdateRun implements [ports.RunRepository].
func (s *Store) UpdateRun(ctx context.Context, r domain.Run, expectedVersion int64, fence domain.Fence) error {
	return s.do(ctx, func(st *state) error {
		q, ok := st.runs[r.ID]
		if !ok || q.WorkspaceID != r.WorkspaceID {
			return notFound()
		}
		if err := s.checkFence(st, r.WorkspaceID, fence, true); err != nil {
			return err
		}
		if q.Version != expectedVersion {
			return conflict("version_conflict")
		}
		st.runs[r.ID] = r
		return nil
	})
}

// ScanActiveRuns implements [ports.RecoveryScanner].
func (r recovery) ScanActiveRuns(ctx context.Context, after domain.RunID, limit int) (out []domain.Run, err error) {
	err = r.s.do(ctx, func(st *state) error {
		for _, r := range st.runs {
			if !r.Status.Terminal() && idLess(after, r.ID) {
				out = append(out, r)
			}
		}
		sort.Slice(out, func(i, k int) bool { return idLess(out[i].ID, out[k].ID) })
		if limit > 0 && len(out) > limit {
			out = out[:limit]
		}
		return nil
	})
	return out, err
}

// AppendWorkerEvents implements [ports.WorkerEventRepository].
func (s *Store) AppendWorkerEvents(ctx context.Context, events ...domain.WorkerEvent) error {
	return s.do(ctx, func(st *state) error {
		for _, e := range events {
			r, ok := st.runs[e.RunID]
			if !ok || r.WorkspaceID != e.WorkspaceID {
				return notFound()
			}
			cur := st.workerEvents[e.RunID]
			if slices.ContainsFunc(cur, func(x domain.WorkerEvent) bool { return x.Seq == e.Seq }) {
				continue
			}
			next := append(slices.Clone(cur), cloneWorkerEvent(e))
			sort.Slice(next, func(i, k int) bool { return next[i].Seq < next[k].Seq })
			st.workerEvents[e.RunID] = next
		}
		return nil
	})
}

// ListWorkerEvents implements [ports.WorkerEventRepository].
func (s *Store) ListWorkerEvents(ctx context.Context, ws domain.WorkspaceID, run domain.RunID, afterSeq int64, limit int) (out []domain.WorkerEvent, err error) {
	err = s.do(ctx, func(st *state) error {
		r, ok := st.runs[run]
		if !ok || r.WorkspaceID != ws {
			return notFound()
		}
		for _, e := range st.workerEvents[run] {
			if e.Seq > afterSeq {
				out = append(out, cloneWorkerEvent(e))
				if limit > 0 && len(out) == limit {
					break
				}
			}
		}
		return nil
	})
	return out, err
}

// CreateArtifact implements [ports.ArtifactRepository].
func (s *Store) CreateArtifact(ctx context.Context, a domain.Artifact) error {
	return s.do(ctx, func(st *state) error {
		if err := checkOwned(a.Ownership, a.ID); err != nil {
			return err
		}
		st.artifacts = append(st.artifacts, cloneArtifact(a))
		return nil
	})
}

// ListArtifacts implements [ports.ArtifactRepository].
func (s *Store) ListArtifacts(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) (out []domain.Artifact, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, a := range st.artifacts {
			if a.WorkspaceID == ws && a.JobID == job {
				out = append(out, cloneArtifact(a))
			}
		}
		return nil
	})
	return out, err
}

// CreateDelivery implements [ports.DeliveryRepository].
func (s *Store) CreateDelivery(ctx context.Context, d domain.Delivery) (stored domain.Delivery, created bool, err error) {
	err = s.do(ctx, func(st *state) error {
		if err := checkOwned(d.Ownership, d.ID); err != nil {
			return err
		}
		for _, q := range st.deliveries {
			if q.WorkspaceID == d.WorkspaceID && q.JobID == d.JobID && q.Effect == d.Effect {
				stored = q
				return nil
			}
		}
		st.deliveries[d.ID] = d
		stored, created = d, true
		return nil
	})
	return stored, created, err
}

// GetDelivery implements [ports.DeliveryRepository].
func (s *Store) GetDelivery(ctx context.Context, ws domain.WorkspaceID, job domain.JobID, effect domain.EffectKind) (d domain.Delivery, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, q := range st.deliveries {
			if q.WorkspaceID == ws && q.JobID == job && q.Effect == effect {
				d = q
				return nil
			}
		}
		return notFound()
	})
	return d, err
}

// ListDeliveries implements [ports.DeliveryRepository].
func (s *Store) ListDeliveries(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) (out []domain.Delivery, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, d := range st.deliveries {
			if d.WorkspaceID == ws && d.JobID == job {
				out = append(out, d)
			}
		}
		sort.Slice(out, func(i, k int) bool { return out[i].Effect < out[k].Effect })
		return nil
	})
	return out, err
}

// UpdateDelivery implements [ports.DeliveryRepository].
func (s *Store) UpdateDelivery(ctx context.Context, d domain.Delivery, expectedVersion int64, fence domain.Fence) error {
	return s.do(ctx, func(st *state) error {
		q, ok := st.deliveries[d.ID]
		if !ok || q.WorkspaceID != d.WorkspaceID {
			return notFound()
		}
		if err := s.checkFence(st, d.WorkspaceID, fence, true); err != nil {
			return err
		}
		if q.Version != expectedVersion {
			return conflict("version_conflict")
		}
		st.deliveries[d.ID] = d
		return nil
	})
}

// ScanUnconfirmedDeliveries implements [ports.RecoveryScanner].
func (r recovery) ScanUnconfirmedDeliveries(ctx context.Context, after domain.DeliveryID, limit int) (out []domain.Delivery, err error) {
	err = r.s.do(ctx, func(st *state) error {
		for _, d := range st.deliveries {
			if d.Status != domain.DeliveryConfirmed && idLess(after, d.ID) {
				out = append(out, d)
			}
		}
		sort.Slice(out, func(i, k int) bool { return idLess(out[i].ID, out[k].ID) })
		if limit > 0 && len(out) > limit {
			out = out[:limit]
		}
		return nil
	})
	return out, err
}

// --- orchestration extras ---

// RecordUsage implements [ports.QuotaRepository].
func (s *Store) RecordUsage(ctx context.Context, u domain.UsageObservation) error {
	return s.do(ctx, func(st *state) error {
		if err := checkOwned(u.Ownership, u.ID); err != nil {
			return err
		}
		k := usageKey{u.RunID, u.Seq}
		if _, ok := st.usage[k]; !ok {
			st.usage[k] = u
		}
		return nil
	})
}

// Usage returns recorded usage observations, for assertions.
func (s *Store) Usage() []domain.UsageObservation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Values(s.st.usage))
}

// PutQuotaRecord implements [ports.QuotaRepository].
func (s *Store) PutQuotaRecord(ctx context.Context, q domain.QuotaRecord, expectedVersion int64) error {
	return s.do(ctx, func(st *state) error {
		if err := checkOwned(q.Ownership, q.ID); err != nil {
			return err
		}
		k := quotaKey{q.WorkspaceID, q.Provider, q.AccountRef, q.Scope}
		cur, ok := st.quota[k]
		switch {
		case !ok && expectedVersion != 0, ok && cur.Version != expectedVersion:
			return conflict("version_conflict")
		}
		q.AffectedJobs = slices.Clone(q.AffectedJobs)
		st.quota[k] = q
		return nil
	})
}

// GetQuotaRecord implements [ports.QuotaRepository].
func (s *Store) GetQuotaRecord(ctx context.Context, ws domain.WorkspaceID, provider, accountRef, scope string) (q domain.QuotaRecord, err error) {
	err = s.do(ctx, func(st *state) error {
		var ok bool
		if q, ok = st.quota[quotaKey{ws, provider, accountRef, scope}]; !ok {
			return notFound()
		}
		q.AffectedJobs = slices.Clone(q.AffectedJobs)
		return nil
	})
	return q, err
}

// ListQuotaRecords implements [ports.QuotaRepository].
func (s *Store) ListQuotaRecords(ctx context.Context, ws domain.WorkspaceID) (out []domain.QuotaRecord, err error) {
	err = s.do(ctx, func(st *state) error {
		for k, q := range st.quota {
			if k.ws == ws {
				q.AffectedJobs = slices.Clone(q.AffectedJobs)
				out = append(out, q)
			}
		}
		sort.Slice(out, func(i, j int) bool { return idLess(out[i].ID, out[j].ID) })
		return nil
	})
	return out, err
}

// AppendChatMessage implements [ports.ChatRepository].
func (s *Store) AppendChatMessage(ctx context.Context, m domain.ChatMessage) (stored domain.ChatMessage, created bool, err error) {
	err = s.do(ctx, func(st *state) error {
		if err := checkOwned(m.Ownership, m.ID); err != nil {
			return err
		}
		if m.Role == domain.ChatUser && (!m.Route.Private || m.Route.Destination == "") {
			return domain.Permanent(domain.KindInvalid, "reply_route_not_private", "user turns require a private reply route", nil)
		}
		k := memberKey{m.WorkspaceID, m.OwnerID}
		cur := st.chat[k]
		if m.Role == domain.ChatUser && m.Source.Key != "" {
			for _, q := range cur {
				if q.Role == domain.ChatUser && q.Source.Source == m.Source.Source && q.Source.Key == m.Source.Key {
					stored = q
					return nil
				}
			}
		}
		m.Seq = int64(len(cur)) + 1
		st.chat[k] = append(slices.Clip(cur), m)
		stored, created = m, true
		return nil
	})
	return stored, created, err
}

// GetChatMessage implements [ports.ChatRepository].
func (s *Store) GetChatMessage(ctx context.Context, ws domain.WorkspaceID, owner domain.UserID, id domain.ChatMessageID) (m domain.ChatMessage, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, q := range st.chat[memberKey{ws, owner}] {
			if q.ID == id {
				m = q
				return nil
			}
		}
		return notFound()
	})
	return m, err
}

// ListChatMessages implements [ports.ChatRepository].
func (s *Store) ListChatMessages(ctx context.Context, ws domain.WorkspaceID, owner domain.UserID, beforeSeq int64, limit int) (out []domain.ChatMessage, err error) {
	err = s.do(ctx, func(st *state) error {
		cur := st.chat[memberKey{ws, owner}]
		end := len(cur)
		if beforeSeq > 0 && int(beforeSeq-1) < end {
			end = int(beforeSeq - 1)
		}
		start := 0
		if limit > 0 && end-limit > 0 {
			start = end - limit
		}
		out = slices.Clone(cur[start:end])
		return nil
	})
	return out, err
}

// UpdateChatMessage implements [ports.ChatRepository].
func (s *Store) UpdateChatMessage(ctx context.Context, m domain.ChatMessage) error {
	return s.do(ctx, func(st *state) error {
		k := memberKey{m.WorkspaceID, m.OwnerID}
		cur := st.chat[k]
		for i, q := range cur {
			if q.ID == m.ID {
				if q.Seq != m.Seq || q.Role != m.Role {
					return domain.Permanent(domain.KindFailedPrecondition, "immutable_field", "chat seq and role are immutable", nil)
				}
				next := slices.Clone(cur)
				next[i] = m
				st.chat[k] = next
				return nil
			}
		}
		return notFound()
	})
}

// AcquireLease implements [ports.LeaseRepository].
func (s *Store) AcquireLease(ctx context.Context, key domain.LeaseKey, owner domain.UserID, holder string, ttl time.Duration) (l domain.Lease, err error) {
	err = s.do(ctx, func(st *state) error {
		if key.WorkspaceID.IsZero() || owner.IsZero() || holder == "" || ttl <= 0 {
			return domain.Permanent(domain.KindInvalid, "lease_incomplete", "lease requires workspace, owner, holder, and ttl", nil)
		}
		now := s.clock.Now()
		if cur, ok := st.leases[key]; ok && now.Before(cur.ExpiresAt) {
			return conflict("lease_held")
		}
		st.leaseSeq++
		l = domain.Lease{Key: key, OwnerID: owner, Holder: holder, Token: st.leaseSeq, ExpiresAt: now.Add(ttl)}
		st.leases[key] = l
		return nil
	})
	return l, err
}

// RenewLease implements [ports.LeaseRepository].
func (s *Store) RenewLease(ctx context.Context, key domain.LeaseKey, token int64, ttl time.Duration) (l domain.Lease, err error) {
	err = s.do(ctx, func(st *state) error {
		now := s.clock.Now()
		cur, ok := st.leases[key]
		if !ok || cur.Token != token || !now.Before(cur.ExpiresAt) {
			return conflict("lease_lost")
		}
		cur.ExpiresAt = now.Add(ttl)
		st.leases[key] = cur
		l = cur
		return nil
	})
	return l, err
}

// ReleaseLease implements [ports.LeaseRepository].
func (s *Store) ReleaseLease(ctx context.Context, key domain.LeaseKey, token int64) error {
	return s.do(ctx, func(st *state) error {
		if cur, ok := st.leases[key]; ok && cur.Token == token {
			delete(st.leases, key)
		}
		return nil
	})
}

// ScanExpiredLeases implements [ports.RecoveryScanner].
func (r recovery) ScanExpiredLeases(ctx context.Context, limit int) (out []domain.Lease, err error) {
	err = r.s.do(ctx, func(st *state) error {
		now := r.s.clock.Now()
		for _, l := range st.leases {
			if !now.Before(l.ExpiresAt) {
				out = append(out, l)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Token < out[j].Token })
		if limit > 0 && len(out) > limit {
			out = out[:limit]
		}
		return nil
	})
	return out, err
}

// ReserveSlot implements [ports.CapacityRepository]. Counts are per pool.
func (s *Store) ReserveSlot(ctx context.Context, req ports.SlotRequest, limits ports.SlotLimits) (ok bool, err error) {
	err = s.do(ctx, func(st *state) error {
		if req.Holder.IsZero() || req.WorkspaceID.IsZero() {
			return domain.Permanent(domain.KindInvalid, "slot_incomplete", "slot requires holder and workspace", nil)
		}
		if _, held := st.slots[req.Holder]; held {
			ok = true
			return nil
		}
		var global, ws, prov, acct int
		for _, r := range st.slots {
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
		if global >= limits.Global || ws >= limits.Workspace || prov >= limits.Provider || acct >= limits.Account {
			return nil
		}
		st.slots[req.Holder] = req
		ok = true
		return nil
	})
	return ok, err
}

// ReleaseSlot implements [ports.CapacityRepository].
func (s *Store) ReleaseSlot(ctx context.Context, holder domain.RunID) error {
	return s.do(ctx, func(st *state) error {
		delete(st.slots, holder)
		return nil
	})
}

// Enqueue implements [ports.Queue]; within InTx it commits with the transaction.
func (s *Store) Enqueue(ctx context.Context, w ...ports.Wakeup) error {
	return s.do(ctx, func(st *state) error {
		for _, x := range w {
			if x.Kind == "" || x.TargetID == "" {
				return domain.Permanent(domain.KindInvalid, "wakeup_incomplete", "wake-up requires kind and target", nil)
			}
			if x.WorkspaceID.IsZero() || (x.Kind == ports.WakeChatTurn && x.OwnerID.IsZero()) {
				return domain.Permanent(domain.KindInvalid, "wakeup_incomplete", "wake-up requires workspace (and owner for chat turns)", nil)
			}
			if x.UniqueKey != "" && slices.ContainsFunc(st.wakeups, func(y ports.Wakeup) bool { return y.UniqueKey == x.UniqueKey }) {
				continue
			}
			st.wakeups = append(st.wakeups, x)
		}
		return nil
	})
}

// Wakeups returns committed, not yet taken wake-ups in enqueue order.
func (s *Store) Wakeups() []ports.Wakeup {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.st.wakeups)
}

// TakeWakeups returns and removes committed wake-ups.
func (s *Store) TakeWakeups() []ports.Wakeup {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.st.wakeups
	s.st.wakeups = nil
	return w
}

// RecordReceipt implements [ports.ReceiptRepository].
func (s *Store) RecordReceipt(ctx context.Context, r domain.Receipt) (stored domain.Receipt, created bool, err error) {
	err = s.do(ctx, func(st *state) error {
		if err := r.Validate(); err != nil {
			return err
		}
		for _, q := range st.receipts {
			if q.WorkspaceID == r.WorkspaceID && q.Source.Source == r.Source.Source && q.Source.Key == r.Source.Key {
				stored = q
				return nil
			}
		}
		if _, ok := st.receipts[r.ID]; ok {
			return conflict("duplicate_receipt")
		}
		st.receipts[r.ID] = r
		stored, created = r, true
		return nil
	})
	return stored, created, err
}

// ReceiptBySource implements [ports.ReceiptRepository].
func (s *Store) ReceiptBySource(ctx context.Context, ws domain.WorkspaceID, source domain.Source, key string) (r domain.Receipt, err error) {
	err = s.do(ctx, func(st *state) error {
		for _, q := range st.receipts {
			if q.WorkspaceID == ws && q.Source.Source == source && q.Source.Key == key {
				r = q
				return nil
			}
		}
		return notFound()
	})
	return r, err
}

// CreateCode implements [ports.CodeRepository].
func (s *Store) CreateCode(ctx context.Context, c domain.OneTimeCode) error {
	return s.do(ctx, func(st *state) error {
		if err := c.Validate(); err != nil {
			return err
		}
		if _, ok := st.codes[c.ID]; ok {
			return conflict("duplicate_code")
		}
		for _, q := range st.codes {
			if q.Hash == c.Hash {
				return conflict("duplicate_code")
			}
		}
		st.codes[c.ID] = c
		return nil
	})
}

// ConsumeCode implements [ports.CodeRepository].
func (s *Store) ConsumeCode(ctx context.Context, purpose domain.CodePurpose, hash domain.CodeHash) (c domain.OneTimeCode, err error) {
	err = s.do(ctx, func(st *state) error {
		now := s.clock.Now()
		for id, q := range st.codes {
			if q.Hash == hash && q.Purpose == purpose && q.Usable(now) {
				q.ConsumedAt = now
				st.codes[id] = q
				c = q
				return nil
			}
		}
		return notFound()
	})
	return c, err
}

// RevokeCodes implements [ports.CodeRepository].
func (s *Store) RevokeCodes(ctx context.Context, purpose domain.CodePurpose, owner domain.UserID) (n int, err error) {
	err = s.do(ctx, func(st *state) error {
		now := s.clock.Now()
		for id, q := range st.codes {
			if q.Purpose == purpose && q.OwnerID == owner && q.Usable(now) {
				q.ConsumedAt = now
				st.codes[id] = q
				n++
			}
		}
		return nil
	})
	return n, err
}
