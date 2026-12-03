// Package dispatch runs the execution portion of a job. It never integrates
// task commits or updates the job branch after creating it from the pinned base.
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/policy"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

type JobRef struct {
	WorkspaceID domain.WorkspaceID
	JobID       domain.JobID
}

type Store interface {
	ports.TxRunner
	Jobs() ports.JobRepository
	Projects() ports.ProjectRepository
	Subtasks() ports.SubtaskRepository
	Runs() ports.RunRepository
	WorkerEvents() ports.WorkerEventRepository
	Audit() ports.AuditRepository
	Leases() ports.LeaseRepository
	Capacity() ports.CapacityRepository
}

type Worktrees interface {
	CreateWorktree(context.Context, ports.WorktreeSpec) (ports.Worktree, error)
	RemoveWorktree(context.Context, string, bool) error
	ResolveRef(context.Context, domain.Repository, string) (string, error)
	UpdateRef(context.Context, domain.Repository, string, string, string) error
}

type Sandboxes interface {
	CreateSandbox(context.Context, ports.SandboxSpec) (ports.Sandbox, error)
	StopSandbox(context.Context, string, time.Duration) error
	RemoveSandbox(context.Context, string) error
	ListSandboxes(context.Context) ([]ports.Sandbox, error)
	// Exec runs trusted commands such as the post-session commit; see
	// commitLeftovers.
	Exec(context.Context, string, ports.ExecSpec) (ports.ExecResult, error)
}

type Selector interface {
	Select(context.Context, workers.SelectionRequest) (workers.Selection, error)
}

// Route is trusted operator configuration, not a planner or worker response.
// VerifiedProvider and VerifiedAccount are combined work/chat limits for the
// route; reserve chat's share of each shared scope before admitting work.
type Route struct {
	Selection                             workers.SelectionRequest
	VerifiedProvider, VerifiedAccount     int
	SharedChatProvider, SharedChatAccount bool
	Sandbox                               ports.SandboxSpec
	WorkingDir                            string // Absolute path inside the sandbox.
	Policy                                policy.ProjectPolicy
	Limits                                workers.ResourceLimits
	EnvAllowlist                          []string
}

type Routing interface {
	// Resolve may use a plan suggestion only if configured to allow it. Pinned
	// is nonzero for retries and constrains provider, transport, model/account.
	Resolve(ctx context.Context, job domain.Job, project domain.Project, task domain.Subtask, pinned domain.WorkerRoute) (Route, error)
	// Bind constructs the selected worker with a launcher restricted to this
	// sandbox. It must not return a worker that launches on the host.
	Bind(context.Context, workers.Selection, ports.Sandbox) (workers.Worker, error)
}

type Hold struct {
	Active bool
	Until  time.Time // Zero means no verified deadline.
}

// Signals is the quota stage's hook. Observe participates in the fenced event
// transaction; callers must make it idempotent for a run and sequence.
type Signals interface {
	Hold(context.Context, domain.Ownership, domain.WorkerRoute) (Hold, error)
	Observe(context.Context, domain.Run, workers.Event) error
}

// RetryPreparation optionally preserves evidence and prepares the stable task
// ref for a fresh attempt. It may only touch the previous, confirmed stopped
// attempt's attributed resources. Without it dispatch only removes a clean
// checkout and only moves a branch still at its previously recorded parent.
type RetryPreparation interface {
	Prepare(context.Context, domain.Repository, domain.Run, string) error
}

type Options struct {
	Holder                  string // Unique daemon instance identity.
	Capacity                config.Capacity
	LeaseTTL, Heartbeat     time.Duration
	PollInterval, StopGrace time.Duration
}

type Dependencies struct {
	Store     Store
	Worktrees Worktrees
	Sandboxes Sandboxes
	Selector  Selector
	Routing   Routing
	Signals   Signals
	Retry     RetryPreparation
	Clock     ports.Clock
	IDs       ports.IDGenerator
	Logger    *slog.Logger
}

type Dispatcher struct {
	Dependencies
	opts Options
}

func New(deps Dependencies, opts Options) (*Dispatcher, error) {
	if deps.Store == nil || deps.Worktrees == nil || deps.Sandboxes == nil || deps.Selector == nil ||
		deps.Routing == nil || deps.Signals == nil || strings.TrimSpace(opts.Holder) == "" {
		return nil, configError("dispatch requires store, sandboxes, worktrees, routing, quota and a lease holder")
	}
	if deps.Clock == nil {
		deps.Clock = ports.SystemClock{}
	}
	if deps.IDs == nil {
		deps.IDs = ports.RandomIDs{}
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if opts.LeaseTTL == 0 {
		opts.LeaseTTL = domain.DefaultLeaseTTL
	}
	if opts.Heartbeat == 0 {
		opts.Heartbeat = domain.DefaultLeaseHeartbeat
	}
	if opts.StopGrace == 0 {
		opts.StopGrace = 10 * time.Second
	}
	if opts.PollInterval == 0 {
		opts.PollInterval = time.Second
	}
	if opts.Heartbeat <= 0 || opts.LeaseTTL <= opts.Heartbeat || opts.StopGrace < 0 || opts.PollInterval < 0 {
		return nil, configError("invalid dispatch timing configuration")
	}
	return &Dispatcher{Dependencies: deps, opts: opts}, nil
}

// Result describes the next useful action for the pipeline. A result cannot
// authorize an effect: the next stage must reload the records under its lease.
type Result struct {
	JobRef
	State              domain.JobState
	NeedsIntegration   bool
	ReadyForValidation bool
	RecoveryRequired   bool
	WaitingForCapacity bool
	WakeAt             time.Time
}

type jobRun struct {
	job     domain.Job
	lease   domain.Lease
	ctx     context.Context
	release func()
	active  int
	result  Result
	stop    bool
	workers context.Context
	halt    context.CancelCauseFunc
	live    map[domain.RunID]bool
	scanErr error
}

type completion struct {
	job *jobRun
	run domain.RunID
	err error
}

// Dispatch scans candidates in enqueue order (CreatedAt, then job ID), then
// by plan task key. It drains owned attempts and rescans when slots are freed.
// Integration is external: a later pass observes integrated dependencies.
func (d *Dispatcher) Dispatch(ctx context.Context, refs ...JobRef) ([]Result, error) {
	jobs := make([]*jobRun, 0, len(refs))
	seen := make(map[JobRef]bool)
	for _, ref := range refs {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		job, err := d.Store.Jobs().GetJob(ctx, ref.WorkspaceID, ref.JobID)
		if err != nil {
			return nil, fmt.Errorf("load dispatch job: %w", err)
		}
		jobs = append(jobs, &jobRun{job: job, result: Result{JobRef: ref, State: job.State}})
	}
	slices.SortFunc(jobs, func(a, b *jobRun) int {
		if c := a.job.CreatedAt.Compare(b.job.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.job.ID.String(), b.job.ID.String())
	})
	for _, j := range jobs {
		if !dispatchable(j.job) {
			continue
		}
		key := domain.LeaseKey{WorkspaceID: j.job.WorkspaceID, Kind: "job", ID: j.job.ID.String()}
		lease, err := d.Store.Leases().AcquireLease(ctx, key, j.job.OwnerID, d.opts.Holder, d.opts.LeaseTTL)
		if errors.Is(err, domain.ErrConflict) {
			j.result.WakeAt = d.Clock.Now().Add(d.opts.PollInterval)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("claim dispatch job: %w", err)
		}
		j.lease = lease
		j.ctx, j.release = d.keepLease(ctx, lease)
		j.workers, j.halt = context.WithCancelCause(j.ctx)
		j.live = make(map[domain.RunID]bool)
		defer j.release()
	}

	done := make(chan completion)
	ticker := time.NewTicker(d.opts.PollInterval)
	defer ticker.Stop()
	var dispatchErr error
	for {
		active := 0
		for _, j := range jobs {
			if j.ctx != nil && j.ctx.Err() == nil && !j.stop {
				j.scanErr = d.scan(j, done)
				if j.scanErr != nil {
					// Admission failure does not invalidate already-authorized
					// attempts. Keep polling while they finish.
					j.result.wake(d.Clock.Now().Add(d.opts.PollInterval))
				}
			}
			active += j.active
		}
		if active == 0 {
			break
		}
		select {
		case c := <-done:
			c.job.active--
			delete(c.job.live, c.run)
			if c.err != nil {
				dispatchErr = errors.Join(dispatchErr, c.err)
				c.job.result.RecoveryRequired = true
				c.job.halt(errStop)
			}
		case <-ticker.C:
		}
	}
	out := make([]Result, 0, len(jobs))
	for _, j := range jobs {
		if j.ctx != nil && errors.Is(context.Cause(j.ctx), errLeaseLost) {
			j.result.RecoveryRequired = true
			dispatchErr = errors.Join(dispatchErr, context.Cause(j.ctx))
		}
		dispatchErr = errors.Join(dispatchErr, j.scanErr)
		out = append(out, j.result)
	}
	return out, errors.Join(dispatchErr, ctx.Err())
}

func dispatchable(j domain.Job) bool {
	return j.State == domain.JobRunning || j.CancellationPending()
}

var (
	errLeaseLost  = errors.New("dispatch lease lost")
	errCleanup    = errors.New("attempt cleanup cannot be confirmed")
	errStop       = errors.New("job stopped")
	errRescan     = errors.New("dispatch snapshot changed")
	errQuotaCheck = errors.New("task quota check unavailable")
)

func configError(message string) error {
	return domain.Permanent(domain.KindFailedPrecondition, "dispatch_configuration", message, nil)
}

func versionConflict(err error) bool {
	switch domain.CodeOf(err) {
	case "version_conflict", "version_mismatch":
		return true
	default:
		return false
	}
}

func (d *Dispatcher) keepLease(parent context.Context, lease domain.Lease) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(d.opts.Heartbeat)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := d.renew(ctx, lease); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	return ctx, func() {
		cancel(nil)
		<-done
		cleanup, stop := d.cleanupContext(parent)
		defer stop()
		if err := d.Store.Leases().ReleaseLease(cleanup, lease.Key, lease.Token); err != nil {
			d.Logger.Warn("could not release dispatch lease", "kind", lease.Key.Kind)
		}
	}
}

func (d *Dispatcher) renew(ctx context.Context, lease domain.Lease) error {
	// An unavailable DB is also a loss of authority until reconciled.
	ctx, cancel := context.WithTimeout(ctx, d.opts.Heartbeat)
	defer cancel()
	if _, err := d.Store.Leases().RenewLease(ctx, lease.Key, lease.Token, d.opts.LeaseTTL); err != nil {
		return fmt.Errorf("%w: %w", errLeaseLost, err)
	}
	return nil
}

func (d *Dispatcher) cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d.opts.StopGrace+5*time.Second)
}
