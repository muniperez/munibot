package seed

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// RetryPolicy bounds retries of transient and uncertain stage failures
// within one Apply or Resume invocation.
type RetryPolicy struct {
	// MaxAttempts is the total number of attempts per stage, including the
	// first. Values below 1 mean 1.
	MaxAttempts int
	// InitialBackoff is the delay before the first retry; it doubles after
	// each retry up to MaxBackoff.
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
}

// DefaultRetryPolicy is used when Config.Retry is zero.
var DefaultRetryPolicy = RetryPolicy{MaxAttempts: 4, InitialBackoff: 2 * time.Second, MaxBackoff: 30 * time.Second}

// Config configures an [Engine].
type Config struct {
	// Journal stores run events. Required.
	Journal Journal
	// Stages run in order. Phases must be non-decreasing.
	Stages []Stage
	// Secrets resolves plan secret references during apply. Optional.
	Secrets SecretSource
	// Logger receives redacted progress logs. Defaults to slog.Default().
	Logger *slog.Logger
	// Retry bounds transient retries. Defaults to DefaultRetryPolicy.
	Retry RetryPolicy
	// Now returns the current time. Defaults to time.Now.
	Now func() time.Time
	// Sleep waits for d or until ctx is done. Defaults to a timer.
	Sleep func(ctx context.Context, d time.Duration) error
	// NewRunID returns a fresh run ID. Defaults to a timestamped random ID.
	NewRunID func() string
}

// Engine plans, approves, applies, and resumes seed runs.
type Engine struct {
	journal  Journal
	stages   []Stage
	byName   map[string]Stage
	secrets  SecretSource
	logger   *slog.Logger
	retry    RetryPolicy
	now      func() time.Time
	sleep    func(context.Context, time.Duration) error
	newRunID func() string
	redactor *redactor
}

// New validates cfg and returns an engine.
func New(cfg Config) (*Engine, error) {
	if cfg.Journal == nil {
		return nil, errors.New("seed: journal is required")
	}
	e := &Engine{
		journal:  cfg.Journal,
		stages:   cfg.Stages,
		byName:   make(map[string]Stage, len(cfg.Stages)),
		secrets:  cfg.Secrets,
		logger:   cfg.Logger,
		retry:    cfg.Retry,
		now:      cfg.Now,
		sleep:    cfg.Sleep,
		newRunID: cfg.NewRunID,
		redactor: &redactor{},
	}
	if e.logger == nil {
		e.logger = slog.Default()
	}
	if e.retry == (RetryPolicy{}) {
		e.retry = DefaultRetryPolicy
	}
	e.retry.MaxAttempts = max(e.retry.MaxAttempts, 1)
	if e.now == nil {
		e.now = time.Now
	}
	if e.sleep == nil {
		e.sleep = sleepCtx
	}
	if e.newRunID == nil {
		e.newRunID = func() string { return defaultRunID(e.now()) }
	}
	descs := make([]StagePlan, 0, len(cfg.Stages))
	for _, s := range cfg.Stages {
		if s == nil {
			return nil, errors.New("seed: nil stage")
		}
		e.byName[s.Name()] = s
		descs = append(descs, StagePlan{Name: s.Name(), Phase: s.Phase()})
	}
	if err := validateStagePlans(descs); err != nil {
		return nil, err
	}
	return e, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func defaultRunID(now time.Time) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "seed-" + now.UTC().Format("20060102t150405z") + "-" + hex.EncodeToString(b[:])
}

func (e *Engine) append(ctx context.Context, ev Event) (Event, error) {
	if ev.Time.IsZero() {
		ev.Time = e.now().UTC()
	}
	ev.Error = e.redactor.redact(ev.Error)
	out, err := e.journal.Append(ctx, ev)
	if err != nil {
		return Event{}, fmt.Errorf("append %s event: %w", ev.Type, err)
	}
	return out, nil
}

// describe builds a plan by asking every stage to describe itself. It is
// read-only apart from what stages read. Stage errors are redacted.
func (e *Engine) describe(ctx context.Context, runID string, in Inputs) (*Plan, error) {
	p := &Plan{SchemaVersion: SchemaVersion, RunID: runID, CreatedAt: e.now().UTC(), Inputs: in}
	pc := PlanContext{RunID: runID, Inputs: in, Logger: e.logger.With("run_id", runID)}
	for _, s := range e.stages {
		sp, err := s.Describe(ctx, pc)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("describe stage %q interrupted: %w", s.Name(), ctx.Err())
			}
			return nil, fmt.Errorf("describe stage %q: %w", s.Name(), sanitize(e.redactor, err))
		}
		sp.Name, sp.Phase = s.Name(), s.Phase()
		p.Stages = append(p.Stages, sp)
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return p, nil
}

// Plan builds and journals a new run for in. It performs no mutation outside
// the journal. A plan with failed blocking checks is still journaled for
// review but cannot be applied.
func (e *Engine) Plan(ctx context.Context, in Inputs) (*Plan, Digest, error) {
	if err := in.Validate(); err != nil {
		return nil, "", err
	}
	runID := e.newRunID()
	if err := ValidateRunID(runID); err != nil {
		return nil, "", err
	}
	p, err := e.describe(ctx, runID, in)
	if err != nil {
		return nil, "", err
	}
	d, err := ComputeDigest(p)
	if err != nil {
		return nil, "", err
	}
	if _, err := e.append(ctx, Event{RunID: runID, Type: EventPlanned, State: StatePlanned, Plan: p, Digest: d}); err != nil {
		return nil, "", err
	}
	e.logger.Info("seed plan recorded", "run_id", runID, "digest", d, "stages", len(p.Stages))
	return p, d, nil
}

// Status returns the replayed state of a run. It does not take the run
// lock, so it may observe a run another invocation is applying.
func (e *Engine) Status(ctx context.Context, runID string) (*Run, error) {
	evs, err := e.journal.Events(ctx, runID)
	if err != nil {
		return nil, err
	}
	return Replay(evs)
}

// Runs lists journaled run IDs.
func (e *Engine) Runs(ctx context.Context) ([]string, error) { return e.journal.Runs(ctx) }

// lock acquires the process-shared run lock or fails fast with
// ErrRunLocked.
func (e *Engine) lock(ctx context.Context, runID string) (func(), error) {
	unlock, err := e.journal.Lock(ctx, runID)
	if err != nil {
		return nil, err
	}
	return func() {
		if err := unlock(); err != nil {
			e.logger.Warn("release seed run lock", "run_id", runID, "error", err)
		}
	}, nil
}

// Cancel cancels a planned or approved run that has not started mutating.
func (e *Engine) Cancel(ctx context.Context, runID string) error {
	unlock, err := e.lock(ctx, runID)
	if err != nil {
		return err
	}
	defer unlock()
	run, err := e.Status(ctx, runID)
	if err != nil {
		return err
	}
	if run.Started() {
		return fmt.Errorf("%w: run %s has started stages", ErrInvalidState, runID)
	}
	return e.transition(ctx, run, StateCancelled, "")
}

func (e *Engine) transition(ctx context.Context, run *Run, to State, msg string) error {
	if run.State == to {
		return nil
	}
	if !CanTransition(run.State, to) {
		return fmt.Errorf("%w: %s → %s", ErrInvalidState, run.State, to)
	}
	if _, err := e.append(ctx, Event{RunID: run.ID, Type: EventStateChanged, State: to, Error: msg}); err != nil {
		return err
	}
	e.logger.Info("seed run state changed", "run_id", run.ID, "from", run.State, "to", to)
	run.State = to
	return nil
}

// ApplyRequest identifies the run and the digest the operator approved.
type ApplyRequest struct {
	RunID string
	// Digest is the exact digest shown with the plan.
	Digest string
	// Actor describes the local approver context, for example the OS user.
	// It is recorded but is not proof of identity.
	Actor string
}

// verifyDigest loads a run and checks d against its journaled plan.
func (e *Engine) verifyDigest(ctx context.Context, req ApplyRequest) (*Run, Digest, error) {
	d, err := ParseDigest(req.Digest)
	if err != nil {
		return nil, "", err
	}
	run, err := e.Status(ctx, req.RunID)
	if err != nil {
		return nil, "", err
	}
	if err := run.Plan.Validate(); err != nil {
		return nil, "", err
	}
	actual, err := ComputeDigest(run.Plan)
	if err != nil {
		return nil, "", err
	}
	if actual != run.Digest {
		return nil, "", fmt.Errorf("%w: journaled plan does not hash to its recorded digest", ErrDigestMismatch)
	}
	if d != run.Digest {
		return nil, "", fmt.Errorf("%w: run %s has digest %s", ErrDigestMismatch, run.ID, run.Digest)
	}
	if run.Approval != nil && run.Approval.Digest != d {
		return nil, "", fmt.Errorf("%w: run %s was approved with a different digest", ErrDigestMismatch, run.ID)
	}
	for _, s := range run.Plan.Stages {
		if _, ok := e.byName[s.Name]; !ok {
			return nil, "", fmt.Errorf("%w: plan stage %q is not available in this engine", ErrUnsupportedPlan, s.Name)
		}
	}
	return run, d, nil
}

// preflight rejects a blocked or stale plan. It runs before approval and
// again on resume until a stage attempt has been durably recorded.
func (e *Engine) preflight(ctx context.Context, run *Run, d Digest) error {
	if b := run.Plan.Blockers(); len(b) > 0 {
		return &BlockedError{Blockers: b}
	}
	fresh, err := e.describe(ctx, run.ID, run.Plan.Inputs)
	if err != nil {
		return fmt.Errorf("re-check plan preconditions: %w", err)
	}
	// A precondition that now fails, such as a pinned artifact that has
	// disappeared, is reported with its details rather than as a stale plan.
	if b := fresh.Blockers(); len(b) > 0 {
		return &BlockedError{Blockers: b}
	}
	fd, err := ComputeDigest(fresh)
	if err != nil {
		return err
	}
	if fd != d {
		return &StaleError{Changes: Diff(run.Plan, fresh)}
	}
	return nil
}

// recheckBlockers re-runs every stage's Describe and refuses to continue
// while a blocking check fails. The digest is not compared: approved effects
// are fixed and stages re-check their own postconditions.
func (e *Engine) recheckBlockers(ctx context.Context, run *Run) error {
	fresh, err := e.describe(ctx, run.ID, run.Plan.Inputs)
	if err != nil {
		return fmt.Errorf("re-check plan preconditions: %w", err)
	}
	if b := fresh.Blockers(); len(b) > 0 {
		return &BlockedError{Blockers: b}
	}
	return nil
}

// Apply approves and executes a planned run. It rejects a missing,
// malformed, mismatched, blocked, or stale plan before any mutation. A stale
// plan returns a [*StaleError] listing changed effect-bearing fields. It
// fails fast with ErrRunLocked if another invocation holds the run.
func (e *Engine) Apply(ctx context.Context, req ApplyRequest) (*Run, error) {
	if err := ValidateRunID(req.RunID); err != nil {
		return nil, err
	}
	unlock, err := e.lock(ctx, req.RunID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	run, d, err := e.verifyDigest(ctx, req)
	if err != nil {
		return nil, err
	}
	if run.State != StatePlanned && run.State != StateApproved {
		if run.State.IsResumable() {
			return run, fmt.Errorf("%w: run %s is %s; use resume", ErrInvalidState, run.ID, run.State)
		}
		return run, fmt.Errorf("%w: run %s is %s", ErrInvalidState, run.ID, run.State)
	}
	if err := e.preflight(ctx, run, d); err != nil {
		return run, err
	}
	if run.State == StatePlanned {
		if _, err := e.append(ctx, Event{RunID: run.ID, Type: EventApproved, State: StateApproved, Digest: d, Actor: req.Actor}); err != nil {
			return run, err
		}
		run.State = StateApproved
		run.Approval = &Approval{Digest: d, Actor: req.Actor, At: e.now().UTC()}
		e.logger.Info("seed plan approved", "run_id", run.ID, "digest", d)
	}
	return e.execute(ctx, run, false)
}

// Resume continues an interrupted, blocked, or recoverably failed run that
// was approved with the same digest. Every stage's postcondition is
// re-checked; execution continues from the first unsatisfied one. Resume
// never re-plans: if desired effects must change, create a new plan. If no
// stage attempt was recorded yet, the full apply preflight runs again;
// otherwise blocking checks are re-run before the first provisioning Apply
// (see execute).
func (e *Engine) Resume(ctx context.Context, req ApplyRequest) (*Run, error) {
	if err := ValidateRunID(req.RunID); err != nil {
		return nil, err
	}
	unlock, err := e.lock(ctx, req.RunID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	run, d, err := e.verifyDigest(ctx, req)
	if err != nil {
		return nil, err
	}
	if run.Approval == nil {
		return run, fmt.Errorf("%w: run %s was never approved; use apply", ErrInvalidState, run.ID)
	}
	if !run.State.IsResumable() && run.State != StateApproved {
		return run, fmt.Errorf("%w: run %s is %s", ErrInvalidState, run.ID, run.State)
	}
	if !run.Started() {
		if err := e.preflight(ctx, run, d); err != nil {
			return run, err
		}
		e.logger.Info("seed run resuming", "run_id", run.ID, "state", run.State)
		return e.execute(ctx, run, false)
	}
	e.logger.Info("seed run resuming", "run_id", run.ID, "state", run.State)
	return e.execute(ctx, run, true)
}

// execute runs the plan's stages in order. With recheck, which resume of a
// started run sets, blocking checks are re-run once before the first
// provisioning Apply, including drift repair of a stage that had succeeded,
// so a precondition that failed since approval stops the run before any
// provider mutation.
func (e *Engine) execute(ctx context.Context, run *Run, recheck bool) (*Run, error) {
	gate := func() error {
		if !recheck {
			return nil
		}
		recheck = false
		return e.recheckBlockers(ctx, run)
	}
	for _, sp := range run.Plan.Stages {
		stage := e.byName[sp.Name]
		rec := run.Stage(sp.Name)
		if err := e.runStage(ctx, run, stage, sp, rec, gate); err != nil {
			var blocked *BlockedError
			if errors.As(err, &blocked) {
				return run, blocked
			}
			return run, e.fail(ctx, run, sp.Name, err)
		}
	}
	if err := e.transition(ctx, run, StateComplete, ""); err != nil {
		return run, err
	}
	e.logger.Info("seed run complete", "run_id", run.ID)
	return run, nil
}

func (e *Engine) stageContext(run *Run, sp StagePlan, attempt int) *StageContext {
	return &StageContext{
		RunID: run.ID, Plan: run.Plan, Stage: sp, Attempt: attempt,
		Logger: e.logger.With("run_id", run.ID, "stage", sp.Name, "attempt", attempt),
		engine: e, run: run,
	}
}

// missingRecords lists declared resources and outputs of sp that the run
// has not journaled.
func missingRecords(run *Run, sp StagePlan) []string {
	var missing []string
	for _, r := range sp.Resources {
		found := false
		for _, ref := range run.Resources {
			if ref.Stage == sp.Name && ref.Kind == r.Kind && ref.Name == r.Name {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, "resource "+r.Kind+"/"+r.Name)
		}
	}
	for _, k := range sp.Outputs {
		if _, ok := run.Outputs[k]; !ok {
			missing = append(missing, "output "+k)
		}
	}
	return missing
}

func (e *Engine) runStage(ctx context.Context, run *Run, stage Stage, sp StagePlan, rec *StageRecord, gate func() error) error {
	if rec.Status == StageSucceeded {
		ok, err := stage.Check(ctx, e.stageContext(run, sp, rec.Attempts))
		if err == nil && ok && len(missingRecords(run, sp)) == 0 {
			e.logger.Debug("seed stage still satisfied", "run_id", run.ID, "stage", sp.Name)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if err := e.transition(ctx, run, sp.Phase, ""); err != nil {
		return err
	}
	backoff := e.retry.InitialBackoff
	for try := 1; ; try++ {
		rec.Attempts++
		rec.Status = StageStarted
		sc := e.stageContext(run, sp, rec.Attempts)
		if _, err := e.append(ctx, Event{RunID: run.ID, Type: EventStageStarted, Stage: sp.Name, Attempt: rec.Attempts}); err != nil {
			return err
		}
		applied, err := e.attempt(ctx, stage, sc, gate)
		if err == nil {
			if missing := missingRecords(run, sp); len(missing) > 0 {
				err = fmt.Errorf("%w: %s", ErrMissingRecord, strings.Join(missing, ", "))
			}
		}
		if err == nil {
			rec.Status, rec.Reconciled, rec.LastError = StageSucceeded, !applied, ""
			_, err := e.append(ctx, Event{RunID: run.ID, Type: EventStageSucceeded, Stage: sp.Name, Attempt: rec.Attempts, Reconciled: !applied})
			return err
		}
		if ctx.Err() != nil {
			// Interrupted by the caller: leave the stage started so resume
			// reconciles it.
			return ctx.Err()
		}
		if !(errors.Is(err, ErrTransient) || errors.Is(err, ErrUncertain)) || try >= e.retry.MaxAttempts {
			return err
		}
		msg := e.redactor.redact(err.Error())
		sc.Logger.Warn("seed stage failed; retrying after reconciliation", "error", msg, "backoff", backoff)
		if _, aerr := e.append(ctx, Event{RunID: run.ID, Type: EventStageFailed, Stage: sp.Name, Attempt: rec.Attempts, Error: msg}); aerr != nil {
			return aerr
		}
		if err := e.sleep(ctx, backoff); err != nil {
			return err
		}
		backoff = min(backoff*2, max(e.retry.MaxBackoff, e.retry.InitialBackoff))
	}
}

// attempt runs one Check → Apply → Check cycle. applied reports whether
// Apply was called.
func (e *Engine) attempt(ctx context.Context, stage Stage, sc *StageContext, gate func() error) (applied bool, err error) {
	ok, err := stage.Check(ctx, sc)
	if err != nil {
		return false, fmt.Errorf("check: %w", err)
	}
	if ok {
		return false, nil
	}
	if sc.Stage.Phase == StateProvisioning {
		if err := gate(); err != nil {
			return false, err
		}
	}
	if err := stage.Apply(ctx, sc); err != nil {
		return true, fmt.Errorf("apply: %w", err)
	}
	ok, err = stage.Check(ctx, sc)
	if err != nil {
		return true, fmt.Errorf("verify: %w", err)
	}
	if !ok {
		return true, Uncertain(ErrPostcondition)
	}
	return true, nil
}

// fail records a stage failure and moves the run to blocked,
// failed_recoverable, or failed_terminal in a single journal event.
// Cancellation of the caller's context leaves the run in its current phase
// for resume. Any other error, including a provider timeout that wraps
// context.DeadlineExceeded, is classified and redacted.
func (e *Engine) fail(ctx context.Context, run *Run, stageName string, cause error) error {
	if ctx.Err() != nil {
		e.logger.Warn("seed run interrupted; resume to continue", "run_id", run.ID, "stage", stageName)
		return fmt.Errorf("seed run %s interrupted at stage %q: %w", run.ID, stageName, ctx.Err())
	}
	msg := e.redactor.redact(cause.Error())
	var (
		to    State
		evt   = EventStageFailed
		class error
	)
	switch {
	case errors.Is(cause, ErrNeedsOperator):
		to, evt, class = StateBlocked, EventStageNeedsOp, ErrNeedsOperator
	case errors.Is(cause, ErrTerminal):
		to, class = StateFailedTerminal, ErrTerminal
	default:
		to, class = StateFailedRecoverable, ErrRecoverable
	}
	report := &FailureReport{RunID: run.ID, State: to, Stage: stageName, Message: msg, class: class}
	if !CanTransition(run.State, to) {
		return errors.Join(fmt.Errorf("%w: %s → %s", ErrInvalidState, run.State, to), report)
	}
	rec := run.Stage(stageName)
	if _, err := e.append(ctx, Event{RunID: run.ID, Type: evt, Stage: stageName, Attempt: rec.Attempts, State: to, Error: msg}); err != nil {
		return errors.Join(err, report)
	}
	rec.Status, rec.LastError = StageFailed, msg
	if evt == EventStageNeedsOp {
		rec.Status = StageNeedsOperator
	}
	run.State, run.LastError = to, msg
	for _, s := range run.Stages {
		if s.Status == StageSucceeded {
			report.Completed = append(report.Completed, s.Name)
		}
	}
	report.Retained = run.Resources
	e.logger.Error("seed run stopped", "run_id", run.ID, "stage", stageName, "state", to, "error", msg,
		"retained_resources", len(report.Retained))
	return report
}
