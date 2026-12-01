package pipeline

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/dispatch"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

func wake(j domain.Job, kind ports.WakeupKind, key string, at time.Time) ports.Wakeup {
	return ports.Wakeup{
		Kind: kind, WorkspaceID: j.WorkspaceID, OwnerID: j.OwnerID, TargetID: j.ID.String(),
		UniqueKey: key, RunAt: at,
	}
}

func (p *Pipeline) schedule(ctx context.Context, j domain.Job, kind ports.WakeupKind, reason string, at time.Time) error {
	key := fmt.Sprintf("pipeline:%s:%s:%s:%d", kind, reason, j.ID, j.Version)
	if err := p.d.Queue.Enqueue(ctx, wake(j, kind, key, at)); err != nil {
		return fmt.Errorf("schedule pipeline wake-up: %w", err)
	}
	return nil
}

// DispatchStore adds the transactional queue handoff to dispatch's job
// updates. Pass it to dispatch.New; run and task repositories are unchanged.
func DispatchStore(s dispatch.Store, q ports.Queue) dispatch.Store {
	return dispatchStore{s, q}
}

type dispatchStore struct {
	dispatch.Store
	q ports.Queue
}

func (s dispatchStore) Jobs() ports.JobRepository {
	return wakingJobs{s.Store.Jobs(), s.Store, s.q}
}

func (s dispatchStore) Subtasks() ports.SubtaskRepository {
	return wakingSubtasks{s.Store.Subtasks(), s.Store, s.q}
}

type wakingSubtasks struct {
	ports.SubtaskRepository
	tx ports.TxRunner
	q  ports.Queue
}

func (s wakingSubtasks) UpdateSubtask(ctx context.Context, t domain.Subtask, prior int64, f domain.Fence) error {
	if t.State != domain.TaskSucceeded {
		return s.SubtaskRepository.UpdateSubtask(ctx, t, prior, f)
	}
	return s.tx.InTx(ctx, func(ctx context.Context) error {
		if err := s.SubtaskRepository.UpdateSubtask(ctx, t, prior, f); err != nil {
			return fmt.Errorf("commit successful task: %w", err)
		}
		w := ports.Wakeup{
			Kind: ports.WakeJobAdvance, WorkspaceID: t.WorkspaceID, OwnerID: t.OwnerID, TargetID: t.JobID.String(),
			UniqueKey: fmt.Sprintf("pipeline:task_result:%s:%d", t.ID, t.Version),
		}
		if err := s.q.Enqueue(ctx, w); err != nil {
			return fmt.Errorf("enqueue task integration: %w", err)
		}
		return nil
	})
}

type wakingJobs struct {
	ports.JobRepository
	tx ports.TxRunner
	q  ports.Queue
}

type dispatchContextKey struct{}

var errDispatchSuperseded = errors.New("job no longer in execution phase")

func (s wakingJobs) GetJob(ctx context.Context, ws domain.WorkspaceID, id domain.JobID) (domain.Job, error) {
	j, err := s.JobRepository.GetJob(ctx, ws, id)
	if err == nil && ctx.Value(dispatchContextKey{}) != nil && j.State != domain.JobRunning {
		return domain.Job{}, errDispatchSuperseded
	}
	return j, err
}

func (s wakingJobs) UpdateJob(ctx context.Context, j domain.Job, prior int64, f domain.Fence, events ...domain.JobEvent) error {
	if len(events) > 0 && j.State == domain.JobBlocked {
		last := events[len(events)-1]
		if last.From.ActivePhase() {
			j.ResumePhase = last.From
		}
	}
	return s.tx.InTx(ctx, func(ctx context.Context) error {
		if err := s.JobRepository.UpdateJob(ctx, j, prior, f, events...); err != nil {
			return fmt.Errorf("commit job checkpoint: %w", err)
		}
		if len(events) == 0 {
			return nil
		}
		ws := make([]ports.Wakeup, 0, len(events)+1)
		for _, ev := range events {
			ws = append(ws, wake(j, ports.WakeNotify, fmt.Sprintf("notify:%s:%d", j.ID, ev.Seq), ev.At))
		}
		if j.State == domain.JobQueued || j.State.ActivePhase() {
			ws = append(ws, wake(j, ports.WakeJobAdvance, fmt.Sprintf("advance:%s:%d", j.ID, j.EventSeq), j.EligibleAt))
		}
		if err := s.q.Enqueue(ctx, ws...); err != nil {
			return fmt.Errorf("enqueue job handoff: %w", err)
		}
		return nil
	})
}

func (p *Pipeline) jobs() wakingJobs {
	return wakingJobs{p.d.Store.Jobs(), p.d.Store, p.d.Queue}
}

func (p *Pipeline) startPhase(ctx context.Context, j domain.Job, f domain.Fence) error {
	prior := j.Version
	if !j.ResumePhase.ActivePhase() {
		return p.transition(ctx, j, f, domain.JobBlocked, "invalid_resume_phase")
	}
	ev, err := j.Transition(j.ResumePhase, p.d.Clock.Now(), "phase_started", domain.UserID{})
	if err != nil {
		return p.transition(ctx, j, f, domain.JobBlocked, safeCode(err, "phase_start_refused"))
	}
	return p.jobs().UpdateJob(ctx, j, prior, f, ev)
}

func (p *Pipeline) resetRetryBudget(ctx context.Context, j domain.Job, f domain.Fence) (domain.Job, error) {
	if !j.State.ActivePhase() || j.TransientRetries == 0 || j.EventSeq == 0 {
		return j, nil
	}
	events, err := p.d.Store.Jobs().ListJobEvents(ctx, j.WorkspaceID, j.ID, j.EventSeq-1)
	if err != nil {
		return j, fmt.Errorf("load phase entry event: %w", err)
	}
	if len(events) != 1 || events[0].To != j.State || events[0].From == domain.JobQueued {
		return j, nil
	}
	prior := j.Version
	j.Version++
	j.UpdatedAt = p.d.Clock.Now()
	j.TransientRetries = 0
	return j, p.jobs().UpdateJob(ctx, j, prior, f)
}

func (p *Pipeline) transition(ctx context.Context, j domain.Job, f domain.Fence, to domain.JobState, reason string) error {
	prior := j.Version
	if to == domain.JobBlocked && j.State.ActivePhase() {
		j.ResumePhase = j.State
	}
	ev, err := j.Transition(to, p.d.Clock.Now(), reason, domain.UserID{})
	if err != nil {
		return err
	}
	return p.jobs().UpdateJob(ctx, j, prior, f, ev)
}

func (p *Pipeline) requeue(ctx context.Context, j domain.Job, f domain.Fence, at time.Time, code string, retry bool) error {
	prior := j.Version
	if retry {
		j.TransientRetries++
	}
	ev, err := j.Requeue(j.State, at, p.d.Clock.Now(), code, domain.UserID{})
	if err != nil {
		return err
	}
	return p.jobs().UpdateJob(ctx, j, prior, f, ev)
}

var reasonCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func safeCode(err error, fallback string) string {
	code := domain.CodeOf(err)
	if reasonCode.MatchString(code) {
		return code
	}
	return fallback
}

// Hold is a trusted host's capacity or quota wait before an attempt starts.
// Zero Until represents an unknown quota reset.
type Hold struct {
	Until    time.Time
	Capacity bool
}

func (*Hold) Error() string { return "stage capacity or quota hold" }

func (p *Pipeline) phaseError(ctx context.Context, original domain.Job, f domain.Fence, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cause == nil {
		return nil
	}
	j, err := p.d.Store.Jobs().GetJob(ctx, original.WorkspaceID, original.ID)
	if err != nil {
		return fmt.Errorf("load job after stage failure: %w", err)
	}
	if j.CancellationPending() {
		return p.cancel(ctx, j, f)
	}
	if j.State != original.State {
		return nil
	}
	if errors.Is(cause, domain.ErrConflict) {
		return fmt.Errorf("stage checkpoint changed: %w", cause)
	}
	if (j.State == domain.JobPlanning || j.State == domain.JobValidating) && !errors.Is(cause, domain.ErrNotFound) {
		if proceed, err := p.checkPreviousRuns(ctx, j, f); !proceed {
			return err
		}
	}
	if held, err := p.hold(ctx, j, f, cause); held {
		return err
	}
	code := safeCode(cause, "stage_failed")
	p.d.Logger.WarnContext(ctx, "pipeline stage did not finish", "job_id", j.ID, "phase", j.State, "code", code)
	if code == "plan_invalid" {
		return p.transition(ctx, j, f, domain.JobFailed, code)
	}
	if errors.Is(cause, domain.ErrQuotaExhausted) || errors.Is(cause, workers.ErrQuotaExhausted) {
		return p.transition(ctx, j, f, domain.JobBlocked, "quota_unknown_reset")
	}
	var de *domain.Error
	var we *workers.Error
	transient := domain.IsRetryable(cause) || errors.Is(cause, domain.ErrUnavailable) ||
		errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, context.Canceled) ||
		errors.Is(cause, workers.ErrRateLimited) || (errors.As(cause, &we) && we.Retryable) ||
		(!errors.As(cause, &de) && !errors.As(cause, &we) && domain.KindOf(cause) == domain.KindInternal)
	if !transient {
		return p.transition(ctx, j, f, domain.JobBlocked, code)
	}
	delays := [...]time.Duration{5 * time.Second, 30 * time.Second}
	if j.TransientRetries >= len(delays) {
		return p.transition(ctx, j, f, domain.JobFailed, "stage_retries_exhausted")
	}
	at := p.d.Clock.Now().Add(delays[j.TransientRetries])
	return p.requeue(ctx, j, f, at, "stage_retry", true)
}
