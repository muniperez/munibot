package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

var safeReason = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// idleCancel reports whether a job in state has no active run, so accepted
// cancellation can reach cancelled immediately. Active phases and blocked
// jobs keep the intent until cleanup confirms the local stop; see
// [Service.Transition].
func idleCancel(st domain.JobState) bool {
	switch st {
	case domain.JobReceived, domain.JobQueued, domain.JobAwaitingApproval:
		return true
	}
	return false
}

// CancelJob records the first cancellation intent (actor, source, time) for
// a nonterminal job. A job with no active run is cancelled in the same
// transaction; otherwise a wake-up lets cleanup finish via
// [Service.Transition]. Cancelling a terminal or already-cancelling job is a
// receipted no-op. GitHub unlabel cancellation supplies Issue instead of
// JobID and is ignored when the issue has no nonterminal job.
func (s *Service) CancelJob(ctx context.Context, in ports.JobActionInput) (ports.JobStatus, error) {
	c, rec, err := s.begin(ctx, in.Inbound, actionCancel)
	if err != nil {
		return ports.JobStatus{}, err
	}
	if rec != nil {
		return s.replayJob(ctx, c.ws, *rec)
	}
	if in.JobID.IsZero() && in.Issue == nil {
		return ports.JobStatus{}, invalid("job_required", "cancel requires a job or issue")
	}
	target := in.JobID.String()
	if in.JobID.IsZero() {
		target = fmt.Sprintf("issue/%d/%d", in.Issue.RepositoryID, in.Issue.Number)
	}
	if err := s.authorize(ctx, c, domain.ActionCancelJob, "job", target); err != nil {
		return ports.JobStatus{}, err
	}
	reason := "cancel_requested"
	if safeReason.MatchString(in.Reason) {
		reason = in.Reason
	}

	var job domain.Job
	err = s.withCAS(ctx, func(ctx context.Context) error {
		job = domain.Job{}
		var err error
		if in.JobID.IsZero() {
			job, err = s.Store.Jobs().NonterminalJobForIssue(ctx, c.ws, in.Issue.RepositoryID, in.Issue.Number)
			if errors.Is(err, domain.ErrNotFound) {
				return s.receipt(ctx, c, actionCancel, domain.ReceiptIgnored, "", "", 0)
			}
		} else {
			job, err = s.Store.Jobs().GetJob(ctx, c.ws, in.JobID)
		}
		if err != nil {
			return fmt.Errorf("get job: %w", err)
		}
		before, now := job.Version, s.Clock.Now()
		var events []domain.JobEvent
		if ev, ok := job.RequestCancel(domain.CancellationIntent{
			ActorUserID: c.actor.UserID, Source: c.event, Reason: reason, RequestedAt: now,
		}); ok {
			events = append(events, ev)
			if idleCancel(job.State) {
				done, err := job.Transition(domain.JobCancelled, now, "cancelled", c.actor.UserID)
				if err != nil {
					return fmt.Errorf("cancel idle job: %w", err)
				}
				events = append(events, done)
			}
			if err := s.commitJob(ctx, job, before, domain.Fence{}, events...); err != nil {
				return err
			}
			if err := s.audit(ctx, c, actionCancel, "job", job.ID.String(), reason); err != nil {
				return err
			}
		}
		var seq int64
		if len(events) > 0 {
			seq = events[len(events)-1].Seq
		}
		return s.receipt(ctx, c, actionCancel, domain.ReceiptApplied, "job", job.ID.String(), seq)
	})
	if err != nil {
		if definitive(err) {
			err = s.deny(ctx, c.ws, c.actor.UserID, actionCancel, "job", target, c.event, err)
		}
		return ports.JobStatus{}, err
	}
	if job.ID.IsZero() {
		return ports.JobStatus{}, nil
	}
	return s.status(job), nil
}

// RetryJob sends a blocked job back through queued to its saved phase. The
// executor rechecks prerequisites when it leaves queued. A retry is refused
// when the job is not blocked or a cancellation is pending.
func (s *Service) RetryJob(ctx context.Context, in ports.JobActionInput) (ports.JobStatus, error) {
	c, rec, err := s.begin(ctx, in.Inbound, actionRetry)
	if err != nil {
		return ports.JobStatus{}, err
	}
	if rec != nil {
		return s.replayJob(ctx, c.ws, *rec)
	}
	if in.JobID.IsZero() {
		return ports.JobStatus{}, invalid("job_required", "retry requires a job")
	}
	if err := s.authorize(ctx, c, domain.ActionRetryJob, "job", in.JobID.String()); err != nil {
		return ports.JobStatus{}, err
	}
	var job domain.Job
	err = s.withCAS(ctx, func(ctx context.Context) error {
		var err error
		if job, err = s.Store.Jobs().GetJob(ctx, c.ws, in.JobID); err != nil {
			return fmt.Errorf("get job: %w", err)
		}
		if job.CancellationPending() {
			return precondition("cancellation_pending", "job has a pending cancellation")
		}
		if job.State != domain.JobBlocked {
			return precondition("not_blocked", "only a blocked job can be retried")
		}
		before := job.Version
		ev, err := job.Requeue(job.ResumePhase, time.Time{}, s.Clock.Now(), "retry_requested", c.actor.UserID)
		if err != nil {
			return err
		}
		if err := s.commitJob(ctx, job, before, domain.Fence{}, ev); err != nil {
			return err
		}
		if err := s.audit(ctx, c, actionRetry, "job", job.ID.String(), "retry_requested"); err != nil {
			return err
		}
		return s.receipt(ctx, c, actionRetry, domain.ReceiptApplied, "job", job.ID.String(), ev.Seq)
	})
	if err != nil {
		if definitive(err) {
			err = s.deny(ctx, c.ws, c.actor.UserID, actionRetry, "job", in.JobID.String(), c.event, err)
		}
		return ports.JobStatus{}, err
	}
	return s.status(job), nil
}

func precondition(code, msg string) error {
	return domain.Permanent(domain.KindFailedPrecondition, code, msg, nil)
}
