package lifecycle

import (
	"context"
	"fmt"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// JobStatus returns the authorized, safe projection of a job.
func (s *Service) JobStatus(ctx context.Context, in ports.Inbound, id domain.JobID) (ports.JobStatus, error) {
	c, _, err := s.begin(ctx, in, "")
	if err != nil {
		return ports.JobStatus{}, err
	}
	if id.IsZero() {
		return ports.JobStatus{}, invalid("job_required", "status requires a job")
	}
	if err := s.Authorizer.Authorize(ctx, ports.AuthzRequest{
		UserID: c.actor.UserID, WorkspaceID: c.ws, Action: domain.ActionRead,
		TargetType: "job", TargetID: id.String(), Source: in.Event,
	}); err != nil {
		return ports.JobStatus{}, fmt.Errorf("authorize read: %w", err)
	}
	job, err := s.Store.Jobs().GetJob(ctx, c.ws, id)
	if err != nil {
		return ports.JobStatus{}, fmt.Errorf("get job: %w", err)
	}
	return s.status(job), nil
}

// status projects job. It never exposes the gate token to anyone but
// callers already authorized to read the job; adapters render it only to the
// owner or approver.
func (s *Service) status(job domain.Job) ports.JobStatus {
	st := ports.JobStatus{
		JobID: job.ID, WorkspaceID: job.WorkspaceID, Version: job.Version, Seq: job.EventSeq,
		State: job.State, Reason: job.HoldReason, NextStep: nextStep(job),
		CancellationPending: job.CancellationPending(),
	}
	if job.FailureCode != "" {
		st.Reason = job.FailureCode
	}
	if job.Gate != nil {
		g := *job.Gate
		st.Gate = &g
	}
	return st
}

// replayJob answers a replayed gate, cancel, or retry event with the job
// status as of the event it committed.
func (s *Service) replayJob(ctx context.Context, ws domain.WorkspaceID, rec domain.Receipt) (ports.JobStatus, error) {
	if rec.Outcome == domain.ReceiptDenied {
		return ports.JobStatus{}, replayDenied(rec)
	}
	if rec.Outcome == domain.ReceiptIgnored {
		return ports.JobStatus{}, nil
	}
	id, err := domain.ParseID[domain.JobID](rec.TargetID)
	if err != nil {
		return ports.JobStatus{}, fmt.Errorf("receipt target: %w", err)
	}
	job, err := s.Store.Jobs().GetJob(ctx, ws, id)
	if err != nil {
		return ports.JobStatus{}, fmt.Errorf("get job: %w", err)
	}
	st := s.status(job)
	if rec.JobEventSeq > 0 && rec.JobEventSeq < job.EventSeq {
		evs, err := s.Store.Jobs().ListJobEvents(ctx, ws, id, rec.JobEventSeq-1)
		if err != nil {
			return ports.JobStatus{}, fmt.Errorf("list job events: %w", err)
		}
		if len(evs) > 0 {
			st.Seq, st.State, st.Reason, st.Gate = evs[0].Seq, evs[0].To, evs[0].Reason, nil
			st.NextStep = nextStep(domain.Job{State: evs[0].To})
		}
	}
	return st, nil
}

func nextStep(j domain.Job) string {
	if j.CancellationPending() {
		return "Cancellation is in progress."
	}
	switch j.State {
	case domain.JobReceived, domain.JobQueued:
		return "Waiting to start."
	case domain.JobPlanning, domain.JobRunning, domain.JobValidating, domain.JobPublishing:
		return "In progress."
	case domain.JobAwaitingApproval:
		return "Waiting for an approval decision."
	case domain.JobBlocked:
		return "Operator action required; retry once resolved."
	}
	return ""
}
