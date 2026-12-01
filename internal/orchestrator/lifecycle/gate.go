package lifecycle

import (
	"context"
	"fmt"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// DecideGate applies an approve or reject decision to the job's open gate.
// The decision, its audit record, the receipt (with the resulting status),
// and the wake-ups commit atomically. A stale token or bound input, an
// expired gate, a pending cancellation, or a second conflicting decision
// fails with a receipted denial; replaying a committed event returns its
// original result to the same, still-authorized actor.
//
// v1 supports approve and reject only. Plan revision needs durable feedback,
// which the domain cannot store yet, so revise is refused as unsupported
// rather than silently dropping the feedback.
func (s *Service) DecideGate(ctx context.Context, in ports.GateDecisionInput) (ports.JobStatus, error) {
	var c caller
	replay := func(r domain.Receipt) (ports.JobStatus, error) { return s.replayJob(ctx, c.ws, r) }
	c, rec, err := s.begin(ctx, in.Inbound, actionGate)
	if err != nil {
		return settle(s, ctx, c, actionGate, "job", in.JobID.String(), err, replay)
	}
	if rec != nil {
		return s.replayJob(ctx, c.ws, *rec)
	}
	if in.JobID.IsZero() {
		return ports.JobStatus{}, invalid("job_required", "gate decision requires a job")
	}
	if in.Decision == domain.GateRevise {
		return ports.JobStatus{}, invalid("revise_unsupported", "plan revision is not supported in v1; approve or reject")
	}
	if err := s.authorize(ctx, c, domain.ActionDecideGate, "job", in.JobID.String()); err != nil {
		return settle(s, ctx, c, actionGate, "job", in.JobID.String(), err, replay)
	}

	var st ports.JobStatus
	err = s.withCAS(ctx, func(ctx context.Context) error {
		job, err := s.Store.Jobs().GetJob(ctx, c.ws, in.JobID)
		if err != nil {
			return fmt.Errorf("get job: %w", err)
		}
		before := job.Version
		ev, err := job.DecideGate(in.Kind, in.Token, in.Decision, s.Clock.Now(), c.actor.UserID)
		if err != nil {
			return err
		}
		if err := s.commitJob(ctx, job, before, domain.Fence{}, ev); err != nil {
			return err
		}
		if err := s.audit(ctx, c, actionGate, "job", job.ID.String(), "gate_"+string(in.Kind)+"_"+string(in.Decision)); err != nil {
			return err
		}
		st = s.status(job)
		return s.receipt(ctx, c, actionGate, domain.ReceiptApplied, "job", job.ID.String(), ev.Seq, &st)
	})
	if err != nil {
		if domain.CodeOf(err) == "gate_expired" {
			// The deadline passed before the wake-up ran; expire now so the
			// job reaches cancelled.
			if xerr := s.ExpireGate(ctx, c.ws, in.JobID); xerr != nil {
				s.Logger.WarnContext(ctx, "expire gate on late decision failed", "job_id", in.JobID.String(), "error", xerr)
			}
		}
		return settle(s, ctx, c, actionGate, "job", in.JobID.String(), err, replay)
	}
	return st, nil
}

// OpenGate opens a gate of kind on a planning (plan) or validating (publish)
// job, generating its one-use token, and moves the job to awaiting_approval.
// A positive policy timeout schedules the expiry wake-up. The caller holds
// the phase lease and passes its fence.
func (s *Service) OpenGate(ctx context.Context, ws domain.WorkspaceID, id domain.JobID, kind domain.GateKind, fence domain.Fence) (domain.Gate, error) {
	token, err := newGateToken()
	if err != nil {
		return domain.Gate{}, err
	}
	var gate domain.Gate
	err = s.withCAS(ctx, func(ctx context.Context) error {
		job, err := s.Store.Jobs().GetJob(ctx, ws, id)
		if err != nil {
			return fmt.Errorf("get job: %w", err)
		}
		before := job.Version
		ev, err := job.OpenGate(kind, token, s.Clock.Now())
		if err != nil {
			return err
		}
		gate = *job.Gate
		return s.commitJob(ctx, job, before, fence, ev)
	})
	return gate, err
}

// ExpireGate handles a gate-expiry wake-up using the clock as database time.
// It is a no-op unless the open gate has expired. The expired gate is
// invalidated and the job takes a policy-driven cancellation with reason
// approval_timeout; no run is active at a gate, so it reaches cancelled in
// the same transaction.
func (s *Service) ExpireGate(ctx context.Context, ws domain.WorkspaceID, id domain.JobID) error {
	return s.withCAS(ctx, func(ctx context.Context) error {
		job, err := s.Store.Jobs().GetJob(ctx, ws, id)
		if err != nil {
			return fmt.Errorf("get job: %w", err)
		}
		before := job.Version
		now := s.Clock.Now()
		ev, ok := job.ExpireGate(now)
		if !ok {
			return nil
		}
		done, err := job.Transition(domain.JobCancelled, now, "approval_timeout", domain.UserID{})
		if err != nil {
			return fmt.Errorf("cancel expired gate: %w", err)
		}
		return s.commitJob(ctx, job, before, domain.Fence{}, ev, done)
	})
}
