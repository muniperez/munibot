package portstest

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

var (
	_ ports.Clock                 = (*Clock)(nil)
	_ ports.IDGenerator           = (*IDs)(nil)
	_ ports.Notifier              = (*Notifier)(nil)
	_ ports.Authenticator[string] = (*Authenticator[string])(nil)
	_ ports.PrincipalResolver     = (*PrincipalResolver)(nil)
	_ ports.Authorizer            = (*Authorizer)(nil)
	_ ports.WorkerRegistry        = (*WorkerRegistry)(nil)
	_ ports.WorktreeManager       = (*Worktrees)(nil)
	_ ports.SandboxManager        = (*Sandboxes)(nil)
	_ ports.GitHubDelivery        = (*GitHub)(nil)
	_ ports.ControlPlane          = (*ControlPlane)(nil)
)

// Notifier records notifications. Set Err to make deliveries fail.
type Notifier struct {
	mu    sync.Mutex
	Err   error
	Jobs  []ports.JobNotification
	Chats []ports.ChatReply
}

// NotifyJob records n.
func (n *Notifier) NotifyJob(_ context.Context, x ports.JobNotification) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.Err != nil {
		return n.Err
	}
	n.Jobs = append(n.Jobs, x)
	return nil
}

// NotifyChat records r. It rejects a reply without a private route.
func (n *Notifier) NotifyChat(_ context.Context, r ports.ChatReply) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.Err != nil {
		return n.Err
	}
	if !r.Route.Private || r.Route.Destination == "" {
		return domain.Permanent(domain.KindInvalid, "reply_route_not_private", "chat replies require a private route", nil)
	}
	n.Chats = append(n.Chats, r)
	return nil
}

// Authenticator maps requests to identities with Func. A nil Func, or Func
// returning an error, fails closed with domain.ErrUnauthenticated.
type Authenticator[R any] struct {
	Func func(R) (domain.ExternalIdentity, error)
}

// Authenticate implements [ports.Authenticator].
func (a *Authenticator[R]) Authenticate(_ context.Context, req R) (domain.ExternalIdentity, error) {
	if a.Func == nil {
		return domain.ExternalIdentity{}, domain.Permanent(domain.KindUnauthenticated, "unauthenticated", "unauthenticated", nil)
	}
	id, err := a.Func(req)
	if err != nil {
		return domain.ExternalIdentity{}, fmt.Errorf("authenticate: %w", err)
	}
	if err := id.Validate(); err != nil {
		return domain.ExternalIdentity{}, err
	}
	return id, nil
}

// PrincipalResolver resolves identities against a [Store]'s principals and
// users, failing closed for unknown or disabled records.
type PrincipalResolver struct {
	Store *Store
}

// ResolvePrincipal implements [ports.PrincipalResolver].
func (r *PrincipalResolver) ResolvePrincipal(ctx context.Context, id domain.ExternalIdentity) (ports.ResolvedPrincipal, error) {
	deny := domain.Permanent(domain.KindPermissionDenied, "unknown_principal", "access denied", nil)
	if err := id.Validate(); err != nil {
		return ports.ResolvedPrincipal{}, err
	}
	p, err := r.Store.PrincipalByExternal(ctx, id.Provider, id.Subject)
	if err != nil || !p.Active() {
		return ports.ResolvedPrincipal{}, deny
	}
	u, err := r.Store.GetUser(ctx, p.UserID)
	if err != nil || !u.Active() {
		return ports.ResolvedPrincipal{}, deny
	}
	return ports.ResolvedPrincipal{Principal: p, User: u}, nil
}

// Grant is an (user, workspace, action) triple allowed by [Authorizer].
type Grant struct {
	UserID      domain.UserID
	WorkspaceID domain.WorkspaceID
	Action      domain.Action
}

// Authorizer allows only explicit grants and records every request. Set Err
// to simulate unavailable authorization data.
type Authorizer struct {
	mu       sync.Mutex
	grants   map[Grant]bool
	Err      error
	Requests []ports.AuthzRequest
}

// Allow grants actions to user in ws.
func (a *Authorizer) Allow(user domain.UserID, ws domain.WorkspaceID, actions ...domain.Action) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.grants == nil {
		a.grants = map[Grant]bool{}
	}
	for _, x := range actions {
		a.grants[Grant{user, ws, x}] = true
	}
}

// Revoke removes every grant for user in ws.
func (a *Authorizer) Revoke(user domain.UserID, ws domain.WorkspaceID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for g := range a.grants {
		if g.UserID == user && g.WorkspaceID == ws {
			delete(a.grants, g)
		}
	}
}

// Authorize implements [ports.Authorizer].
func (a *Authorizer) Authorize(_ context.Context, req ports.AuthzRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Requests = append(a.Requests, req)
	if a.Err != nil {
		return a.Err
	}
	if !req.Action.Valid() || !a.grants[Grant{req.UserID, req.WorkspaceID, req.Action}] {
		return domain.Permanent(domain.KindPermissionDenied, "denied", "access denied", nil)
	}
	return nil
}

// WorkerRegistry serves a fixed provider list.
type WorkerRegistry struct {
	List []ports.ProviderStatus
}

// Providers implements [ports.WorkerRegistry].
func (w *WorkerRegistry) Providers(context.Context) ([]ports.ProviderStatus, error) {
	return slices.Clone(w.List), nil
}

// Provider implements [ports.WorkerRegistry].
func (w *WorkerRegistry) Provider(_ context.Context, id string) (ports.ProviderStatus, error) {
	for _, p := range w.List {
		if p.Provider == id {
			return p, nil
		}
	}
	return ports.ProviderStatus{}, notFound()
}

// Worktrees is an in-memory [ports.WorktreeManager]. Refs maps
// "<repoID>:<ref>" to a SHA; seed base refs with SetRef.
type Worktrees struct {
	mu    sync.Mutex
	Root  string
	refs  map[string]string
	trees map[string]ports.Worktree
}

func refKey(repo domain.Repository, ref string) string { return fmt.Sprintf("%d:%s", repo.ID, ref) }

// SetRef sets a ref in the fake mirror.
func (w *Worktrees) SetRef(repo domain.Repository, ref, sha string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.refs == nil {
		w.refs = map[string]string{}
	}
	w.refs[refKey(repo, ref)] = sha
}

// FetchBase implements [ports.WorktreeManager].
func (w *Worktrees) FetchBase(ctx context.Context, repo domain.Repository, ref string) (string, error) {
	return w.ResolveRef(ctx, repo, ref)
}

// CreateWorktree implements [ports.WorktreeManager].
func (w *Worktrees) CreateWorktree(_ context.Context, spec ports.WorktreeSpec) (ports.Worktree, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.trees == nil {
		w.trees = map[string]ports.Worktree{}
	}
	path := strings.TrimSuffix(w.Root, "/") + "/" + spec.Branch
	if t, ok := w.trees[path]; ok {
		if t.Owner != spec.Owner {
			return ports.Worktree{}, conflict("worktree_owned")
		}
		return t, nil
	}
	t := ports.Worktree{Owner: spec.Owner, Path: path, Branch: spec.Branch, HeadSHA: spec.StartSHA}
	w.trees[path] = t
	return t, nil
}

// RemoveWorktree implements [ports.WorktreeManager].
func (w *Worktrees) RemoveWorktree(_ context.Context, path string, _ bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.trees, path)
	return nil
}

// ListWorktrees implements [ports.WorktreeManager].
func (w *Worktrees) ListWorktrees(context.Context) ([]ports.Worktree, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]ports.Worktree, 0, len(w.trees))
	for _, t := range w.trees {
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b ports.Worktree) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// ResolveRef implements [ports.WorktreeManager].
func (w *Worktrees) ResolveRef(_ context.Context, repo domain.Repository, ref string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	sha, ok := w.refs[refKey(repo, ref)]
	if !ok {
		return "", notFound()
	}
	return sha, nil
}

// UpdateRef implements [ports.WorktreeManager] with compare-and-swap.
func (w *Worktrees) UpdateRef(_ context.Context, repo domain.Repository, ref, expectedOld, newSHA string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.refs == nil {
		w.refs = map[string]string{}
	}
	k := refKey(repo, ref)
	if w.refs[k] != expectedOld {
		return conflict("ref_moved")
	}
	w.refs[k] = newSHA
	return nil
}

// Sandboxes is an in-memory [ports.SandboxManager]. ExecFunc, if set,
// produces Exec results; otherwise Exec succeeds with exit code 0.
type Sandboxes struct {
	mu       sync.Mutex
	n        int
	live     map[string]ports.Sandbox
	stopped  map[string]bool
	Specs    []ports.SandboxSpec
	ExecFunc func(id string, spec ports.ExecSpec) (ports.ExecResult, error)
}

// CreateSandbox implements [ports.SandboxManager].
func (s *Sandboxes) CreateSandbox(_ context.Context, spec ports.SandboxSpec) (ports.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live == nil {
		s.live, s.stopped = map[string]ports.Sandbox{}, map[string]bool{}
	}
	s.n++
	sb := ports.Sandbox{ID: fmt.Sprintf("sandbox-%d", s.n), Owner: spec.Owner}
	s.live[sb.ID] = sb
	s.Specs = append(s.Specs, spec)
	return sb, nil
}

// Exec implements [ports.SandboxManager].
func (s *Sandboxes) Exec(_ context.Context, id string, spec ports.ExecSpec) (ports.ExecResult, error) {
	s.mu.Lock()
	_, ok := s.live[id]
	stopped := s.stopped[id]
	fn := s.ExecFunc
	s.mu.Unlock()
	if !ok || stopped {
		return ports.ExecResult{}, notFound()
	}
	if fn != nil {
		return fn(id, spec)
	}
	return ports.ExecResult{}, nil
}

// StopSandbox implements [ports.SandboxManager].
func (s *Sandboxes) StopSandbox(_ context.Context, id string, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.live[id]; ok {
		s.stopped[id] = true
	}
	return nil
}

// RemoveSandbox implements [ports.SandboxManager].
func (s *Sandboxes) RemoveSandbox(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.live, id)
	delete(s.stopped, id)
	return nil
}

// ListSandboxes implements [ports.SandboxManager].
func (s *Sandboxes) ListSandboxes(context.Context) ([]ports.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ports.Sandbox, 0, len(s.live))
	for _, sb := range s.live {
		out = append(out, sb)
	}
	slices.SortFunc(out, func(a, b ports.Sandbox) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// GitHub is an in-memory [ports.GitHubDelivery]. Branches, pull requests,
// and comments are scoped by repository ID, as on GitHub. It refuses force
// pushes (ExpectedRemoteSHA mismatch) and records every write. Set FailNext
// to make the next write return that error after applying it, simulating a
// lost response.
type GitHub struct {
	mu       sync.Mutex
	branches map[string]string
	prs      []fakePR
	comments map[int64]fakeComment
	nextID   int64
	FailNext error
	Writes   int
}

type fakePR struct {
	repo int64
	pr   ports.PullRequest
	body string
}

type fakeComment struct {
	repo  int64
	issue int
	body  string
}

func (g *GitHub) init() {
	if g.branches == nil {
		g.branches, g.comments = map[string]string{}, map[int64]fakeComment{}
	}
}

func (g *GitHub) wrote() error {
	g.Writes++
	err := g.FailNext
	g.FailNext = nil
	return err
}

// RemoteBranchSHA implements [ports.GitHubDelivery].
func (g *GitHub) RemoteBranchSHA(_ context.Context, repo domain.Repository, branch string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.init()
	return g.branches[refKey(repo, branch)], nil
}

// PushBranch implements [ports.GitHubDelivery].
func (g *GitHub) PushBranch(_ context.Context, req ports.PushRequest) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.init()
	k := refKey(req.Repository, req.RemoteBranch)
	if g.branches[k] != req.ExpectedRemoteSHA {
		return conflict("remote_head_moved")
	}
	g.branches[k] = req.SHA
	return g.wrote()
}

// FindPullRequests implements [ports.GitHubDelivery].
func (g *GitHub) FindPullRequests(_ context.Context, repo domain.Repository, head, base, marker string) ([]ports.PullRequest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []ports.PullRequest
	for _, p := range g.prs {
		if p.repo == repo.ID && p.pr.Head == head && p.pr.Base == base && strings.Contains(p.body, marker) {
			out = append(out, p.pr)
		}
	}
	return out, nil
}

// PullRequests returns the pull requests created in repositoryID, for
// assertions.
func (g *GitHub) PullRequests(repositoryID int64) []ports.PullRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []ports.PullRequest
	for _, p := range g.prs {
		if p.repo == repositoryID {
			out = append(out, p.pr)
		}
	}
	return out
}

// CreateDraftPullRequest implements [ports.GitHubDelivery].
func (g *GitHub) CreateDraftPullRequest(_ context.Context, req ports.DraftPRRequest) (ports.PullRequest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.init()
	if req.Repository.ID == 0 {
		return ports.PullRequest{}, domain.Permanent(domain.KindInvalid, "repository_required", "repository ID required", nil)
	}
	number := 1
	for _, p := range g.prs {
		if p.repo == req.Repository.ID {
			number++
		}
	}
	g.nextID++
	pr := ports.PullRequest{
		ID: g.nextID, Number: number, Head: req.Head, Base: req.Base,
		HeadSHA: g.branches[refKey(req.Repository, req.Head)], Draft: true, Open: true,
		URL: fmt.Sprintf("https://github.example/%s/pull/%d", req.Repository.FullName(), number),
	}
	g.prs = append(g.prs, fakePR{repo: req.Repository.ID, pr: pr, body: req.Body})
	return pr, g.wrote()
}

// FindIssueComments implements [ports.GitHubDelivery].
func (g *GitHub) FindIssueComments(_ context.Context, repo domain.Repository, issueNumber int, marker string) ([]ports.IssueComment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []ports.IssueComment
	for id, c := range g.comments {
		if c.repo == repo.ID && c.issue == issueNumber && strings.Contains(c.body, marker) {
			out = append(out, ports.IssueComment{ID: id})
		}
	}
	slices.SortFunc(out, func(a, b ports.IssueComment) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

// CreateIssueComment implements [ports.GitHubDelivery].
func (g *GitHub) CreateIssueComment(_ context.Context, repo domain.Repository, issueNumber int, body string) (ports.IssueComment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.init()
	if repo.ID == 0 {
		return ports.IssueComment{}, domain.Permanent(domain.KindInvalid, "repository_required", "repository ID required", nil)
	}
	g.nextID++
	g.comments[g.nextID] = fakeComment{repo: repo.ID, issue: issueNumber, body: body}
	return ports.IssueComment{ID: g.nextID}, g.wrote()
}

// UpdateIssueComment implements [ports.GitHubDelivery]. A comment in another
// repository is not found.
func (g *GitHub) UpdateIssueComment(_ context.Context, repo domain.Repository, commentID int64, body string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.init()
	c, ok := g.comments[commentID]
	if !ok || c.repo != repo.ID {
		return notFound()
	}
	c.body = body
	g.comments[commentID] = c
	return g.wrote()
}

// CommentBody returns a comment's body, for assertions.
func (g *GitHub) CommentBody(id int64) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.comments[id].body
}

// ControlPlane records calls and delegates to optional funcs; unset funcs
// return domain.ErrUnavailable. Adapter tests use it to assert what they submit.
type ControlPlane struct {
	mu            sync.Mutex
	Calls         []any
	SubmitFunc    func(ports.SubmitWorkInput) (ports.SubmitWorkResult, error)
	DecideFunc    func(ports.GateDecisionInput) (ports.JobStatus, error)
	CancelFunc    func(ports.JobActionInput) (ports.JobStatus, error)
	RetryFunc     func(ports.JobActionInput) (ports.JobStatus, error)
	ChatFunc      func(ports.ChatInput) (domain.ChatMessage, error)
	JobStatusFunc func(ports.Inbound, domain.JobID) (ports.JobStatus, error)
}

func unavailable() error {
	return domain.Transient(domain.KindUnavailable, "not_configured", "fake not configured", nil)
}

func call[I, O any](c *ControlPlane, in I, fn func(I) (O, error)) (O, error) {
	c.mu.Lock()
	c.Calls = append(c.Calls, in)
	c.mu.Unlock()
	if fn == nil {
		var zero O
		return zero, unavailable()
	}
	return fn(in)
}

// SubmitWork implements [ports.ControlPlane].
func (c *ControlPlane) SubmitWork(_ context.Context, in ports.SubmitWorkInput) (ports.SubmitWorkResult, error) {
	return call(c, in, c.SubmitFunc)
}

// DecideGate implements [ports.ControlPlane].
func (c *ControlPlane) DecideGate(_ context.Context, in ports.GateDecisionInput) (ports.JobStatus, error) {
	return call(c, in, c.DecideFunc)
}

// CancelJob implements [ports.ControlPlane].
func (c *ControlPlane) CancelJob(_ context.Context, in ports.JobActionInput) (ports.JobStatus, error) {
	return call(c, in, c.CancelFunc)
}

// RetryJob implements [ports.ControlPlane].
func (c *ControlPlane) RetryJob(_ context.Context, in ports.JobActionInput) (ports.JobStatus, error) {
	return call(c, in, c.RetryFunc)
}

// Chat implements [ports.ControlPlane].
func (c *ControlPlane) Chat(_ context.Context, in ports.ChatInput) (domain.ChatMessage, error) {
	return call(c, in, c.ChatFunc)
}

// JobStatusInput is recorded in Calls for JobStatus.
type JobStatusInput struct {
	Inbound ports.Inbound
	JobID   domain.JobID
}

// JobStatus implements [ports.ControlPlane].
func (c *ControlPlane) JobStatus(_ context.Context, in ports.Inbound, job domain.JobID) (ports.JobStatus, error) {
	var fn func(JobStatusInput) (ports.JobStatus, error)
	if c.JobStatusFunc != nil {
		fn = func(x JobStatusInput) (ports.JobStatus, error) { return c.JobStatusFunc(x.Inbound, x.JobID) }
	}
	return call(c, JobStatusInput{in, job}, fn)
}
