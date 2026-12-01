// Package recovery restores durable progress after a daemon restart and
// reconciles orphaned resources (docs/specs/orchestration.md Recovery and
// cancellation; docs/architecture.md Job lifecycle and recovery).
//
// A [Recoverer] pass, run at startup and then periodically:
//
//  1. Finds non-terminal runs whose leases are free (holder gone or lease
//     expired). It takes over their leases, which fences the old holder's
//     store writes, and waits until the old holder is provably quiescent
//     (a previous boot at startup, or LaunchGrace without new resources;
//     see [pass.quiescent]) so no in-flight launch is missed. It then lists and stops every attributed sandbox (and, for runs that do
//     not execute only in a sandbox, confirms the host session stopped),
//     and preserves and retires (never forced) the attempt's checkout,
//     found by attribution. Only then, in one transaction, does it mark the
//     run abandoned, return its subtask to pending (or cancelled), release
//     its capacity slot, and enqueue the job's wake-up. Leases are renewed
//     between steps; any unconfirmed step keeps the run open and the slot
//     held.
//  2. Requeues jobs the dispatcher blocked for run reconciliation once no
//     open runs remain, clears expired leases, releases slots leaked by
//     terminal or unrecorded runs, and restores missing wake-ups: on
//     startup (and every pass until a restore completes) for every
//     nonterminal job and unconfirmed delivery, and on every pass for
//     uncertain deliveries. Wake-ups for recovered state are enqueued in
//     the same transaction as the recovery write.
//  3. Reconciles labeled sandboxes and attributed worktrees against records.
//     Resources of inactive (terminal) records are stopped and, after the
//     evidence retention period, removed. Active, unattributed, and
//     unrecorded resources are never touched, and worktrees are never
//     force-removed.
//
// Every record found through [ports.RecoveryScanner] is reloaded and written
// through the workspace-scoped repositories under a lease fence.
package recovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// Store is the subset of [ports.Store] recovery writes through.
type Store interface {
	ports.TxRunner
	Jobs() ports.JobRepository
	Subtasks() ports.SubtaskRepository
	Runs() ports.RunRepository
	Leases() ports.LeaseRepository
	Capacity() ports.CapacityRepository
}

// Sandboxes lists and stops attributed sandboxes.
type Sandboxes interface {
	// StopSandbox returns only after the stop is confirmed.
	StopSandbox(ctx context.Context, id string, grace time.Duration) error
	RemoveSandbox(ctx context.Context, id string) error
	ListSandboxes(ctx context.Context) ([]ports.Sandbox, error)
}

// LeftoverReclaimer is optionally implemented by Sandboxes to remove
// unattributed helper resources of the sandbox manager, such as stale
// egress readiness probes and the networks they pin. Each pass calls it
// after attributed sandboxes are reconciled.
type LeftoverReclaimer interface {
	ReclaimLeftovers(ctx context.Context) error
}

// Worktrees lists and removes attributed worktrees, including pending
// checkouts whose creation intent was recorded.
type Worktrees interface {
	ListWorktrees(ctx context.Context) ([]ports.Worktree, error)
	// RemoveWorktree is always called with force=false.
	RemoveWorktree(ctx context.Context, path string, force bool) error
}

// Preserver saves uncommitted changes of a worktree as evidence so a later
// non-forced removal succeeds (internal/sandbox/worktree.Manager). It
// returns "" when the worktree is clean.
type Preserver interface {
	PreserveChanges(ctx context.Context, path string) (string, error)
}

// SessionStopper confirms that no host process remains for a run that does
// not execute only inside a sandbox (chat, planner, reviewer). It returns
// nil only when the stop is confirmed, terminating leftovers as needed.
type SessionStopper interface {
	ConfirmStopped(ctx context.Context, run domain.Run) error
}

// Options tunes recovery.
type Options struct {
	// Holder identifies this daemon instance on recovery leases.
	Holder string
	// Interval between periodic passes; default 30s.
	Interval time.Duration
	// LeaseTTL for leases recovery takes over; default domain.DefaultLeaseTTL.
	LeaseTTL time.Duration
	// StopGrace passed to StopSandbox; default 10s.
	StopGrace time.Duration
	// Retention keeps inactive resources as evidence before removal; a
	// negative value removes them immediately. Default 24h.
	Retention time.Duration
	// PageSize bounds each scan page; default 100.
	PageSize int
	// Boot identifies this daemon boot in lease holders (see [HolderID]).
	// With it, the startup pass reclaims runs of previous-boot holders
	// without waiting for LaunchGrace.
	Boot string
	// LaunchGrace is how long a run's leases must stay free, with no new
	// attributed resource, before its resources and slot are reclaimed. It
	// must exceed the longest sandbox or checkout launch. Default 5m; a
	// negative value disables the wait.
	LaunchGrace time.Duration
	// SlotGrace is how long a reserved slot may exist without a run record
	// before it is released; default LeaseTTL.
	SlotGrace time.Duration
}

// Dependencies are recovery's collaborators. Preserver and Sessions are
// optional: without Preserver no patches are saved (dirty worktrees are then
// kept, never forced); without Sessions, runs that need a host stop check
// stay open and keep their slots.
type Dependencies struct {
	Store     Store
	Scanner   ports.RecoveryScanner
	Queue     ports.Queue
	Sandboxes Sandboxes
	Worktrees Worktrees
	Preserver Preserver
	Sessions  SessionStopper
	// Slots reconciles leaked capacity slots; optional.
	Slots  SlotScanner
	Clock  ports.Clock
	Logger *slog.Logger
}

// Recoverer runs recovery passes.
type Recoverer struct {
	Dependencies
	opts Options

	mu sync.Mutex
	// restorePending repeats the full wake-up restore until one completes.
	restorePending bool
	// observed tracks runs waiting out LaunchGrace.
	observed map[domain.RunID]observation
}

// Lease kinds used by other components. Recovery takes over the same keys
// so a live holder makes it back off and a dead holder is fenced.
const (
	leaseJob  = "job"
	leaseRun  = "run"
	leaseChat = "chat" // internal/orchestrator/chat conversation lease, keyed by owner.
)

// ReasonRunReconciliation is the hold reason the dispatcher uses when it
// blocks a job whose attempts need recovery.
const ReasonRunReconciliation = "run_reconciliation_required"

// Reason codes recorded by recovery.
const (
	reasonAbandoned = "abandoned_unconfirmed_stop" // run failure category
	reasonRequeued  = "runs_reconciled"            // job requeue reason
	reasonTaskRetry = "attempt_abandoned"          // subtask retry reason
	reasonCancelled = "cancel_requested"
)

// New validates deps and opts.
func New(deps Dependencies, opts Options) (*Recoverer, error) {
	if deps.Store == nil || deps.Scanner == nil || deps.Queue == nil || deps.Sandboxes == nil ||
		deps.Worktrees == nil || strings.TrimSpace(opts.Holder) == "" {
		return nil, domain.Permanent(domain.KindInvalid, "recovery_configuration",
			"recovery requires store, scanner, queue, sandboxes, worktrees and a lease holder", nil)
	}
	if deps.Clock == nil {
		deps.Clock = ports.SystemClock{}
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if opts.Interval == 0 {
		opts.Interval = 30 * time.Second
	}
	if opts.LeaseTTL == 0 {
		opts.LeaseTTL = domain.DefaultLeaseTTL
	}
	if opts.StopGrace == 0 {
		opts.StopGrace = 10 * time.Second
	}
	if opts.Retention == 0 {
		opts.Retention = 24 * time.Hour
	}
	if opts.Retention < 0 {
		opts.Retention = 0
	}
	if opts.PageSize == 0 {
		opts.PageSize = 100
	}
	if opts.LaunchGrace == 0 {
		opts.LaunchGrace = 5 * time.Minute
	}
	if opts.LaunchGrace < 0 {
		opts.LaunchGrace = 0
	}
	if opts.SlotGrace == 0 {
		opts.SlotGrace = opts.LeaseTTL
	}
	if opts.Interval < 0 || opts.LeaseTTL < 0 || opts.StopGrace < 0 || opts.PageSize < 0 || opts.SlotGrace < 0 {
		return nil, domain.Permanent(domain.KindInvalid, "recovery_configuration", "invalid recovery timing", nil)
	}
	return &Recoverer{Dependencies: deps, opts: opts, observed: make(map[domain.RunID]observation)}, nil
}

// Report summarizes one pass.
type Report struct {
	RunsAbandoned    int // runs confirmed stopped and finalized
	RunsActive       int // runs whose leases are still held
	RunsUncertain    int // runs whose stop could not be confirmed
	RunsQuiescing    int // runs whose previous holder may still be launching
	JobsRequeued     int
	WakeupsRestored  int
	SandboxesStopped int
	SandboxesRemoved int
	WorktreesRemoved int
	SlotsReleased    int
	// ResourcesKept counts unattributed, unrecorded, active, retained, or
	// dirty resources left intact.
	ResourcesKept int
}

// Run performs a startup pass and then a periodic pass every Interval until
// ctx ends. Pass errors are logged; the loop keeps reconciling.
func (r *Recoverer) Run(ctx context.Context) error {
	startup := true
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
		rep, err := r.Pass(ctx, startup)
		if err != nil && ctx.Err() == nil {
			r.Logger.Error("recovery pass incomplete", "startup", startup, "error", err)
		}
		r.Logger.Info("recovery pass", "startup", startup,
			"runs_abandoned", rep.RunsAbandoned, "runs_active", rep.RunsActive, "runs_uncertain", rep.RunsUncertain, "runs_quiescing", rep.RunsQuiescing,
			"jobs_requeued", rep.JobsRequeued, "wakeups_restored", rep.WakeupsRestored,
			"sandboxes_stopped", rep.SandboxesStopped, "sandboxes_removed", rep.SandboxesRemoved,
			"worktrees_removed", rep.WorktreesRemoved, "slots_released", rep.SlotsReleased, "resources_kept", rep.ResourcesKept)
		startup = false
		t.Reset(r.opts.Interval)
	}
}

// Pass runs one recovery pass. startup also restores wake-ups for every
// nonterminal job and unconfirmed delivery; a restore that fails is repeated
// on later passes until it completes. Per-record failures are joined
// and do not stop the pass; the next pass retries them.
func (r *Recoverer) Pass(ctx context.Context, startup bool) (Report, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	restore := startup || r.restorePending
	p := &pass{r: r, startup: startup}
	errs := []error{p.recoverRuns(ctx), p.expiredLeases(ctx), p.slots(ctx)}
	jobsDone, err := p.jobs(ctx, restore)
	errs = append(errs, err)
	deliveriesDone, err := p.deliveries(ctx, restore)
	errs = append(errs, err)
	r.restorePending = restore && !(jobsDone && deliveriesDone)
	if boxes, err := r.Sandboxes.ListSandboxes(ctx); err != nil {
		errs = append(errs, fmt.Errorf("list sandboxes: %w", err))
	} else {
		errs = append(errs, p.sandboxes(ctx, boxes))
		if rc, ok := r.Sandboxes.(LeftoverReclaimer); ok {
			if err := rc.ReclaimLeftovers(ctx); err != nil {
				errs = append(errs, fmt.Errorf("reclaim sandbox leftovers: %w", err))
			}
		}
		// Re-list: sandboxes removed above no longer pin their worktrees.
		if boxes, err := r.Sandboxes.ListSandboxes(ctx); err != nil {
			errs = append(errs, fmt.Errorf("list sandboxes: %w", err))
		} else {
			errs = append(errs, p.worktrees(ctx, boxes))
		}
	}
	return p.rep, errors.Join(errs...)
}

type jobKey struct {
	ws  domain.WorkspaceID
	job domain.JobID
}

type pass struct {
	r       *Recoverer
	startup bool
	rep     Report
	// expired holds the expired leases seen at the start of the pass.
	expired map[domain.LeaseKey]domain.Lease
}

// leases acquires keys in order and returns a release func. A key held by a
// live holder returns domain.ErrConflict.
func (p *pass) leases(ctx context.Context, owner domain.UserID, keys ...domain.LeaseKey) ([]domain.Lease, func(), error) {
	var held []domain.Lease
	release := func() {
		cctx := context.WithoutCancel(ctx)
		for i := len(held) - 1; i >= 0; i-- {
			if err := p.r.Store.Leases().ReleaseLease(cctx, held[i].Key, held[i].Token); err != nil {
				p.r.Logger.Warn("release recovery lease", "kind", held[i].Key.Kind, "error", err)
			}
		}
	}
	for _, k := range keys {
		l, err := p.r.Store.Leases().AcquireLease(ctx, k, owner, p.r.opts.Holder, p.r.opts.LeaseTTL)
		if err != nil {
			release()
			return nil, func() {}, err
		}
		held = append(held, l)
	}
	return held, release, nil
}

func (p *pass) enqueue(ctx context.Context, w ...ports.Wakeup) error {
	if len(w) == 0 {
		return nil
	}
	if err := p.r.Queue.Enqueue(ctx, w...); err != nil {
		return fmt.Errorf("enqueue recovery wake-ups: %w", err)
	}
	p.rep.WakeupsRestored += len(w)
	return nil
}

// jobWakeup returns the wake-up that resumes j from its durable state, if any.
// Unique keys follow the kind:job:eventSeq convention so a pending wake-up
// for the same checkpoint is not duplicated.
func jobWakeup(j domain.Job) (ports.Wakeup, bool) {
	w := ports.Wakeup{WorkspaceID: j.WorkspaceID, OwnerID: j.OwnerID, TargetID: j.ID.String()}
	switch {
	case j.State.Terminal():
		return w, false
	case j.State == domain.JobAwaitingApproval:
		// Gates are woken only for a configured expiry deadline.
		if j.Gate == nil || j.Gate.ExpiresAt.IsZero() {
			return w, false
		}
		w.Kind, w.RunAt = ports.WakeGateExpire, j.Gate.ExpiresAt
	case j.State == domain.JobBlocked && !j.CancellationPending():
		return w, false
	default:
		w.Kind = ports.WakeJobAdvance
		if j.State == domain.JobQueued {
			w.RunAt = j.EligibleAt
		}
	}
	w.UniqueKey = string(w.Kind) + ":" + j.ID.String() + ":" + strconv.FormatInt(j.EventSeq, 10)
	return w, true
}

func isNotFound(err error) bool { return errors.Is(err, domain.ErrNotFound) }
func isConflict(err error) bool { return errors.Is(err, domain.ErrConflict) }
