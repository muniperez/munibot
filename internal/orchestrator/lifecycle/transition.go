package lifecycle

import (
	"context"
	"fmt"
	"time"

	"github.com/muniperez/munibot/internal/domain"
)

// Transition moves a job to state to for a phase executor holding fence,
// enforcing the domain state machine (gates, plan and publish approval,
// resume phase, eligibility, pending cancellation). It commits the job, its
// event, and the implied wake-ups atomically. Entering awaiting_approval and
// leaving it for any outcome other than blocked or cancelled go through
// [Service.OpenGate] and [Service.DecideGate]. This is also how cleanup moves
// a cancellation-pending job to cancelled once local stop is confirmed.
func (s *Service) Transition(ctx context.Context, ws domain.WorkspaceID, id domain.JobID, to domain.JobState, reason string, fence domain.Fence) (domain.Job, error) {
	var job domain.Job
	err := s.withCAS(ctx, func(ctx context.Context) error {
		var err error
		if job, err = s.Store.Jobs().GetJob(ctx, ws, id); err != nil {
			return fmt.Errorf("get job: %w", err)
		}
		before := job.Version
		ev, err := job.Transition(to, s.Clock.Now(), reason, domain.UserID{})
		if err != nil {
			return err
		}
		return s.commitJob(ctx, job, before, fence, ev)
	})
	return job, err
}

// Requeue returns active work to queued with its resume phase and earliest
// start, for retries, capacity waits, and quota waits.
func (s *Service) Requeue(ctx context.Context, ws domain.WorkspaceID, id domain.JobID, phase domain.JobState, eligibleAt time.Time, reason string, fence domain.Fence) (domain.Job, error) {
	var job domain.Job
	err := s.withCAS(ctx, func(ctx context.Context) error {
		var err error
		if job, err = s.Store.Jobs().GetJob(ctx, ws, id); err != nil {
			return fmt.Errorf("get job: %w", err)
		}
		before := job.Version
		ev, err := job.Requeue(phase, eligibleAt, s.Clock.Now(), reason, domain.UserID{})
		if err != nil {
			return err
		}
		return s.commitJob(ctx, job, before, fence, ev)
	})
	return job, err
}
