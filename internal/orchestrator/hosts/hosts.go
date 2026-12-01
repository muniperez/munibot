// Package hosts runs planner and reviewer sessions and validation check
// checkouts in attributed, isolated resources, and confirms local stops for
// cancellation (docs/specs/orchestration.md: Planner contract, Validate,
// Recovery and cancellation).
//
// [Hosts] implements pipeline.PlanningHost, validate.Checkout,
// validate.ReviewerHost and, through [Hosts.ConfirmStopped], the
// pipeline.ConfirmStopped callback. [Hosts.Sessions] implements
// recovery.SessionStopper for planner and reviewer runs.
//
// Every host verifies the caller's job lease and the job's stage, version,
// candidate and cancellation state; durably records each session's run and
// reserves its work slot in one fenced transaction; and only then creates
// resources attributed to that run. The job is verified again at every
// create boundary (through launchguard). Checkouts are fresh worktrees of
// the exact pinned commit, mounted read-only for sessions. Each session
// runs in its own sandbox that mounts only the selected provider's account
// home, with the worker bound to a launcher restricted to that sandbox. A
// session is always started, never resumed, with no fallback. A run is
// finalized and its slot released only after its sandbox stop and removal
// are confirmed; otherwise it stays open for recovery.
package hosts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"sync"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/pipeline"
	"github.com/muniperez/munibot/internal/orchestrator/planner"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/sandbox/launchguard"
	"github.com/muniperez/munibot/internal/workers"
)

// Store is the subset of ports.Store the hosts use.
type Store interface {
	ports.TxRunner
	Jobs() ports.JobRepository
	Runs() ports.RunRepository
	Leases() ports.LeaseRepository
	Capacity() ports.CapacityRepository
}

// Worktrees creates and removes attributed checkouts
// (internal/sandbox/worktree.Manager).
type Worktrees interface {
	CreateWorktree(context.Context, ports.WorktreeSpec) (ports.Worktree, error)
	RemoveWorktree(ctx context.Context, path string, force bool) error
	ListWorktrees(context.Context) ([]ports.Worktree, error)
}

// Preserver saves a worktree's uncommitted changes as evidence
// (internal/sandbox/worktree.Manager).
type Preserver interface {
	PreserveChanges(ctx context.Context, path string) (string, error)
}

// Sandboxes manages attributed sandboxes (internal/sandbox/docker.Manager).
type Sandboxes interface {
	CreateSandbox(context.Context, ports.SandboxSpec) (ports.Sandbox, error)
	// StopSandbox returns nil only once the stop is confirmed; it is
	// idempotent.
	StopSandbox(ctx context.Context, id string, grace time.Duration) error
	RemoveSandbox(ctx context.Context, id string) error
	ListSandboxes(context.Context) ([]ports.Sandbox, error)
}

// Router selects verified routes (internal/orchestrator/routing).
type Router interface {
	// Route returns the verified manager route for planning the job.
	Route(context.Context, domain.Job, domain.Project) (planner.Route, error)
	// SelectPinned returns the verified selection for exactly route, with
	// no substitution.
	SelectPinned(context.Context, domain.WorkerRoute, workers.PolicyContext) (workers.Selection, error)
}

// Binder constructs the selected worker with a launcher restricted to one
// sandbox (internal/orchestrator/routing). It must never return a worker
// that launches on the host.
type Binder interface {
	Bind(context.Context, workers.Selection, ports.Sandbox) (workers.Worker, error)
}

// Dependencies are the hosts' collaborators. Router is required only for
// planning; Preserver and Eligible are optional.
type Dependencies struct {
	Store     Store
	Worktrees Worktrees
	Preserver Preserver
	Sandboxes Sandboxes
	Router    Router
	Binder    Binder
	// Limits returns the effective work-pool slot limits for a selected
	// route.
	Limits func(domain.WorkerRoute) (ports.SlotLimits, error)
	// Eligible optionally lists the verified provider IDs a plan may
	// suggest.
	Eligible func(context.Context, domain.Job, domain.Project) ([]string, error)
	// Intents optionally persists sandbox launch intents so a restart can
	// reconcile ambiguous creates before confirming a stop. Without it,
	// launch tracking is in-process only.
	Intents LaunchIntents
	Clock   ports.Clock
	IDs     ports.IDGenerator
	Logger  *slog.Logger
}

// Options are trusted operator settings.
type Options struct {
	// Sandbox is the template for planner and reviewer sandboxes (Image,
	// Network, AllowedHosts, Limits). The host sets the owner, the
	// read-only checkout and the selected provider's credential home. The
	// zero Network is NetworkNone.
	Sandbox ports.SandboxSpec
	// WorkingDir is where sandboxes mount the checkout; it must match the
	// sandbox manager. Default "/workspace".
	WorkingDir string
	// SessionLimits bounds each planner session.
	SessionLimits workers.ResourceLimits
	// LeaseTTL renews the caller's job lease when verifying it; it should
	// match the pipeline's. Default domain.DefaultLeaseTTL.
	LeaseTTL time.Duration
	// StopGrace is passed to StopSandbox. Default 10s.
	StopGrace time.Duration
	// CapacityRetry is how long planning waits when no work slot is free.
	// Default 30s.
	CapacityRetry time.Duration
	// LaunchTimeout is how long a registered in-process sandbox creation
	// is trusted to still be in flight when reconciling launch intents.
	// Default 5m.
	LaunchTimeout time.Duration
	// CleanupTimeout bounds cleanup after the caller's context ends.
	// Default 1m.
	CleanupTimeout time.Duration
}

// Hosts implements the session hosts. It is safe for concurrent use.
type Hosts struct {
	d Dependencies
	o Options

	// boot is when this process created the hosts; launch intents left by
	// an earlier process age from it.
	boot time.Time

	mu sync.Mutex
	// launches tracks in-process sandbox creations per job, so
	// ConfirmStopped never confirms while one could still appear.
	launches map[jobKey]*launchCount
}

// jobKey keys the in-process launch registry. run is set only for jobless
// chat launches, which are tracked per chat run.
type jobKey struct {
	ws  domain.WorkspaceID
	job domain.JobID
	run domain.RunID
}

type launchCount struct {
	// inflight counts creations in progress; begun counts every creation
	// ever started.
	inflight, begun int
	// watchers counts stop scans observing the entry; an idle entry nobody
	// watches is retired so the registry stays bounded.
	watchers int
}

// launching registers a sandbox creation for the job; the returned func
// unregisters it once CreateSandbox has returned.
func (h *Hosts) launching(ws domain.WorkspaceID, job domain.JobID) func() {
	return h.launchingKey(jobKey{ws: ws, job: job})
}

func (h *Hosts) launchingKey(k jobKey) func() {
	h.mu.Lock()
	c := h.launches[k]
	if c == nil {
		c = &launchCount{}
		h.launches[k] = c
	}
	c.inflight++
	c.begun++
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		c.inflight--
		h.retire(k, c)
	}
}

// watch keeps the key's registry entry alive, so begun cannot reset under a
// stop scan, until the returned func is called. Take it before the first
// launchState snapshot.
func (h *Hosts) watch(k jobKey) func() {
	h.mu.Lock()
	c := h.launches[k]
	if c == nil {
		c = &launchCount{}
		h.launches[k] = c
	}
	c.watchers++
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		c.watchers--
		h.retire(k, c)
	}
}

// retire drops an idle, unwatched entry. h.mu must be held.
func (h *Hosts) retire(k jobKey, c *launchCount) {
	if c.inflight <= 0 && c.watchers <= 0 && h.launches[k] == c {
		delete(h.launches, k)
	}
}

// launchState reports the job's in-flight creations and how many were ever
// started.
func (h *Hosts) launchState(ws domain.WorkspaceID, job domain.JobID) (inflight, begun int) {
	return h.launchStateKey(jobKey{ws: ws, job: job})
}

func (h *Hosts) launchStateKey(k jobKey) (inflight, begun int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.launches[k]; c != nil {
		return c.inflight, c.begun
	}
	return 0, 0
}

// New validates the dependencies and applies option defaults.
func New(d Dependencies, o Options) (*Hosts, error) {
	invalid := func(msg string) error {
		return domain.Permanent(domain.KindInvalid, "hosts_configuration", msg, nil)
	}
	if d.Store == nil || d.Worktrees == nil || d.Sandboxes == nil || d.Binder == nil || d.Limits == nil {
		return nil, invalid("hosts require a store, worktrees, sandboxes, a binder and slot limits")
	}
	if o.Sandbox.Image == "" {
		return nil, invalid("hosts require a session sandbox image")
	}
	if d.Clock == nil {
		d.Clock = ports.SystemClock{}
	}
	if d.IDs == nil {
		d.IDs = ports.RandomIDs{}
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if o.WorkingDir == "" {
		o.WorkingDir = "/workspace"
	}
	if !path.IsAbs(o.WorkingDir) || path.Clean(o.WorkingDir) != o.WorkingDir || o.WorkingDir == "/" {
		return nil, invalid("session working directory must be a clean absolute path")
	}
	if o.Sandbox.Network == "" {
		o.Sandbox.Network = ports.NetworkNone
	}
	if o.LeaseTTL == 0 {
		o.LeaseTTL = domain.DefaultLeaseTTL
	}
	if o.StopGrace == 0 {
		o.StopGrace = 10 * time.Second
	}
	if o.CapacityRetry == 0 {
		o.CapacityRetry = 30 * time.Second
	}
	if o.LaunchTimeout == 0 {
		o.LaunchTimeout = 5 * time.Minute
	}
	if o.CleanupTimeout == 0 {
		o.CleanupTimeout = time.Minute
	}
	if o.LeaseTTL < 0 || o.StopGrace < 0 || o.CapacityRetry < 0 || o.CleanupTimeout < 0 || o.LaunchTimeout < 0 {
		return nil, invalid("host durations cannot be negative")
	}
	return &Hosts{d: d, o: o, boot: d.Clock.Now(), launches: map[jobKey]*launchCount{}}, nil
}

func precondition(code, msg string) error {
	return domain.Permanent(domain.KindFailedPrecondition, code, msg, nil)
}

// errCleanup marks a failure to confirm that local resources were released.
var errCleanup = errors.New("local cleanup not confirmed")

func (h *Hosts) cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), h.o.CleanupTimeout)
}

// stage is what the caller's job must still look like.
type stage struct {
	job   domain.Job
	fence domain.Fence
	state domain.JobState
	// sha selects the pinned commit the stage works on.
	sha func(domain.Job) string
}

func baseSHA(j domain.Job) string { return j.BaseSHA }
func headSHA(j domain.Job) string { return j.HeadSHA }

// checkFence proves the caller holds the job's lease by renewing it.
func (h *Hosts) checkFence(ctx context.Context, j domain.Job, f domain.Fence) error {
	if f.IsZero() || f.Key.Kind != "job" || f.Key.WorkspaceID != j.WorkspaceID || f.Key.ID != j.ID.String() {
		return domain.Permanent(domain.KindInvalid, "fence_invalid", "host requires the job's lease fence", nil)
	}
	if _, err := h.d.Store.Leases().RenewLease(ctx, f.Key, f.Token, h.o.LeaseTTL); err != nil {
		return domain.Permanent(domain.KindConflict, "lease_lost", "job lease is no longer held", err)
	}
	return nil
}

// verify checks the fence and that the job has not moved on, changed its
// candidate or been cancelled.
func (h *Hosts) verify(ctx context.Context, s stage) error {
	if err := h.checkFence(ctx, s.job, s.fence); err != nil {
		return err
	}
	cur, err := h.d.Store.Jobs().GetJob(ctx, s.job.WorkspaceID, s.job.ID)
	if err != nil {
		return fmt.Errorf("reload job: %w", err)
	}
	if cur.CancellationPending() {
		return precondition("cancellation_pending", "cancelled work cannot start a session")
	}
	if cur.State != s.state || cur.Version != s.job.Version || s.sha(cur) != s.sha(s.job) || s.sha(cur) == "" {
		return precondition("stage_superseded", "job stage or candidate changed")
	}
	return nil
}

// guard rechecks the stage at an adapter's create boundary, after any check
// the caller installed.
func (h *Hosts) guard(ctx context.Context, s stage) context.Context {
	parent := ctx
	return launchguard.WithCheck(ctx, func(c context.Context) error {
		if err := launchguard.Check(parent); err != nil {
			return err
		}
		return h.verify(c, s)
	})
}

func selectedRoute(sel workers.Selection) domain.WorkerRoute {
	return domain.WorkerRoute{
		Provider: string(sel.Provider), Transport: string(sel.Transport), Model: sel.Model,
		AccountRef: string(sel.Capabilities.CredentialRef),
	}
}

// nextAttempt returns the next durable attempt number for kind. It refuses
// while any earlier attempt of the job is unresolved: recovery confirms its
// stop and retires its resources before a replacement may start.
func (h *Hosts) nextAttempt(ctx context.Context, j domain.Job, kind domain.RunKind) (int, error) {
	runs, err := h.d.Store.Runs().ListRuns(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		return 0, fmt.Errorf("list job attempts: %w", err)
	}
	if slices.ContainsFunc(runs, func(r domain.Run) bool { return !r.Status.Terminal() }) {
		return 0, precondition("run_reconciliation_required", "an earlier attempt has not been confirmed stopped")
	}
	n := 0
	for _, r := range runs {
		if r.Kind == kind {
			n = max(n, r.Attempt)
		}
	}
	return n + 1, nil
}

func (h *Hosts) newRun(j domain.Job, kind domain.RunKind, attempt int, sel workers.Selection) domain.Run {
	return domain.Run{
		ID: ports.NewID[domain.RunID](h.d.IDs), Ownership: j.Ownership, JobID: j.ID, Kind: kind,
		Attempt: attempt, Version: 1, Status: domain.RunStarting,
		Requested:       domain.WorkerRoute{Provider: string(sel.RequestedProvider), Model: sel.RequestedModel},
		Selected:        selectedRoute(sel),
		SelectionReason: sel.Reason, CLIVersion: sel.Capabilities.Runtime.CLIVersion,
		StartedAt: h.d.Clock.Now(),
	}
}

// claim records run and reserves its work slot in one fenced transaction,
// before any resource attributed to it exists. When no slot is free it
// returns a capacity *pipeline.Hold, never a failure.
func (h *Hosts) claim(ctx context.Context, s stage, run domain.Run) error {
	limits, err := h.d.Limits(run.Selected)
	if err != nil {
		return fmt.Errorf("resolve work capacity: %w", err)
	}
	return h.d.Store.InTx(ctx, func(tx context.Context) error {
		if err := h.verify(tx, s); err != nil {
			return err
		}
		ok, err := h.d.Store.Capacity().ReserveSlot(tx, ports.SlotRequest{
			Pool: ports.PoolWork, WorkspaceID: run.WorkspaceID, Provider: run.Selected.Provider,
			AccountRef: run.Selected.AccountRef, Holder: run.ID,
		}, limits)
		if err != nil {
			return fmt.Errorf("reserve work slot: %w", err)
		}
		if !ok {
			return &pipeline.Hold{Until: h.d.Clock.Now().Add(h.o.CapacityRetry), Capacity: true}
		}
		if err := h.d.Store.Runs().CreateRun(tx, run); err != nil {
			return fmt.Errorf("record attempt: %w", err)
		}
		return nil
	})
}

func (h *Hosts) updateRun(ctx context.Context, f domain.Fence, run *domain.Run, mutate func(*domain.Run)) error {
	next := *run
	mutate(&next)
	next.Version++
	if err := h.d.Store.Runs().UpdateRun(ctx, next, run.Version, f); err != nil {
		return fmt.Errorf("update attempt: %w", err)
	}
	*run = next
	return nil
}

// finish checkpoints a run whose local resources are confirmed released and
// frees its slot.
func (h *Hosts) finish(ctx context.Context, f domain.Fence, run *domain.Run, status domain.RunStatus, category string) error {
	return h.d.Store.InTx(ctx, func(tx context.Context) error {
		if err := h.updateRun(tx, f, run, func(r *domain.Run) {
			r.Status, r.FailureCategory, r.FinishedAt = status, category, h.d.Clock.Now()
		}); err != nil {
			return err
		}
		return h.d.Store.Capacity().ReleaseSlot(tx, run.ID)
	})
}

// outcome maps a session's end to a run checkpoint.
func outcome(ctx context.Context, result *workers.SessionResult, err error) (domain.RunStatus, string) {
	if result != nil {
		switch {
		case result.Outcome == workers.OutcomeSuccess:
			return domain.RunSucceeded, ""
		case result.Error != nil && result.Error.Kind == workers.ErrCancelled:
			return domain.RunCancelled, string(result.Error.Kind)
		case result.Outcome == workers.OutcomeIncomplete:
			return domain.RunIncomplete, "session_incomplete"
		case result.Error != nil:
			return domain.RunFailed, string(result.Error.Kind)
		}
		return domain.RunFailed, "session_failed"
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return domain.RunCancelled, "stopped"
	}
	var we *workers.Error
	if errors.As(err, &we) {
		return domain.RunFailed, string(we.Kind)
	}
	if code := domain.CodeOf(err); code != "" {
		return domain.RunFailed, code
	}
	return domain.RunFailed, "session_failed"
}
