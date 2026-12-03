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
// receipted no-op. Cancellation by issue (GitHub unlabel) needs the label
// epoch and must use [Service.CancelIssueJob].
func (s *Service) CancelJob(ctx context.Context, in ports.JobActionInput) (ports.JobStatus, error) {
	if in.JobID.IsZero() && in.Issue != nil {
		return ports.JobStatus{}, invalid("label_epoch_required", "cancel by issue requires the labeled event ID; use CancelIssueJob")
	}
	return s.cancel(ctx, in, 0)
}

// CancelIssueJob handles a GitHub unlabel: it cancels the issue's
// nonterminal job only if that job was admitted by the labeled event
// labeledEventID. A delayed unlabel for an earlier label cycle therefore
// cannot cancel a newer job and is receipted as ignored, as is an issue with
// no nonterminal job.
func (s *Service) CancelIssueJob(ctx context.Context, in ports.JobActionInput, labeledEventID int64) (ports.JobStatus, error) {
	if in.Issue == nil || labeledEventID == 0 {
		return ports.JobStatus{}, invalid("label_epoch_required", "cancel by issue requires the issue and labeled event ID")
	}
	in.JobID = domain.JobID{}
	return s.cancel(ctx, in, labeledEventID)
}

func (s *Service) cancel(ctx context.Context, in ports.JobActionInput, labeledEventID int64) (ports.JobStatus, error) {
	var c caller
	var target string
	replay := func(r domain.Receipt) (ports.JobStatus, error) { return s.replayJob(ctx, c.ws, r) }
	c, rec, err := s.begin(ctx, in.Inbound, actionCancel)
	if err != nil {
		return settle(s, ctx, c, actionCancel, "job", in.JobID.String(), err, replay)
	}
	if rec != nil {
		return s.replayJob(ctx, c.ws, *rec)
	}
	if in.JobID.IsZero() && in.Issue == nil {
		return ports.JobStatus{}, invalid("job_required", "cancel requires a job or issue")
	}
	target = in.JobID.String()
	if in.JobID.IsZero() {
		target = fmt.Sprintf("issue/%d/%d", in.Issue.RepositoryID, in.Issue.Number)
	}
	if err := s.authorize(ctx, c, domain.ActionCancelJob, "job", target); err != nil {
		return settle(s, ctx, c, actionCancel, "job", target, err, replay)
	}
	reason := "cancel_requested"
	if safeReason.MatchString(in.Reason) {
		reason = in.Reason
	}

	var st ports.JobStatus
	err = s.withCAS(ctx, func(ctx context.Context) error {
		st = ports.JobStatus{}
		var job domain.Job
		var err error
		if in.JobID.IsZero() {
			job, err = s.Store.Jobs().NonterminalJobForIssue(ctx, c.ws, in.Issue.RepositoryID, in.Issue.Number)
			if err == nil {
				var req domain.Request
				if req, err = s.Store.Requests().GetRequest(ctx, c.ws, job.RequestID); err == nil &&
					(req.Snapshot == nil || req.Snapshot.LabeledEventID != labeledEventID) {
					err = domain.Permanent(domain.KindNotFound, "stale_label_epoch", "job was admitted by a different label event", nil)
				}
			}
			if errors.Is(err, domain.ErrNotFound) {
				return s.receipt(ctx, c, actionCancel, domain.ReceiptIgnored, "", "", 0, nil)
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
		st = s.status(job)
		return s.receipt(ctx, c, actionCancel, domain.ReceiptApplied, "job", job.ID.String(), seq, &st)
	})
	if err != nil {
		return settle(s, ctx, c, actionCancel, "job", target, err, replay)
	}
	return st, nil
}

// RetryJob sends a blocked job back through queued to its saved phase. The
// executor rechecks prerequisites when it leaves queued. A retry is refused
// when the job is not blocked or a cancellation is pending.
func (s *Service) RetryJob(ctx context.Context, in ports.JobActionInput) (ports.JobStatus, error) {
	var c caller
	replay := func(r domain.Receipt) (ports.JobStatus, error) { return s.replayJob(ctx, c.ws, r) }
	c, rec, err := s.begin(ctx, in.Inbound, actionRetry)
	if err != nil {
		return settle(s, ctx, c, actionRetry, "job", in.JobID.String(), err, replay)
	}
	if rec != nil {
		return s.replayJob(ctx, c.ws, *rec)
	}
	if in.JobID.IsZero() {
		return ports.JobStatus{}, invalid("job_required", "retry requires a job")
	}
	if err := s.authorize(ctx, c, domain.ActionRetryJob, "job", in.JobID.String()); err != nil {
		return settle(s, ctx, c, actionRetry, "job", in.JobID.String(), err, replay)
	}
	var st ports.JobStatus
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
		st = s.status(job)
		return s.receipt(ctx, c, actionRetry, domain.ReceiptApplied, "job", job.ID.String(), ev.Seq, &st)
	})
	if err != nil {
		return settle(s, ctx, c, actionRetry, "job", in.JobID.String(), err, replay)
	}
	return st, nil
}

func precondition(code, msg string) error {
	return domain.Permanent(domain.KindFailedPrecondition, code, msg, nil)
}
