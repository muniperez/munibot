package lifecycle

import (
	"context"
	"fmt"
	"strings"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// MaxRequestTextBytes bounds accepted request text.
const MaxRequestTextBytes = 32 << 10

const (
	actionSubmit = "job.submit"
	actionGate   = "gate.decide"
	actionCancel = "job.cancel"
	actionRetry  = "job.retry"
)

// SubmitWork admits an authorized request: it dedupes on the stable source
// key, then persists the request, a job in received that moves to queued, the
// intake receipt, and the planning wake-up in one transaction.
// Replaying the same source key returns the original IDs with Created false.
func (s *Service) SubmitWork(ctx context.Context, in ports.SubmitWorkInput) (ports.SubmitWorkResult, error) {
	var c caller
	replay := func(r domain.Receipt) (ports.SubmitWorkResult, error) { return s.replaySubmit(ctx, c.ws, r) }
	c, rec, err := s.begin(ctx, in.Inbound, actionSubmit)
	if err != nil {
		return settle(s, ctx, c, actionSubmit, "", "", err, replay)
	}
	if rec != nil {
		return s.replaySubmit(ctx, c.ws, *rec)
	}
	text := strings.TrimSpace(in.Text)
	if text == "" && in.Issue == nil {
		return ports.SubmitWorkResult{}, invalid("request_text_required", "request requires text or an issue reference")
	}
	if len(text) > MaxRequestTextBytes {
		return ports.SubmitWorkResult{}, invalid("request_text_too_long", "request text exceeds the size limit")
	}
	projectID := in.ProjectID
	if projectID.IsZero() {
		projectID = c.binding.DefaultProject
	}
	if projectID.IsZero() {
		return ports.SubmitWorkResult{}, invalid("project_required", "request requires a project")
	}
	if err := s.authorize(ctx, c, domain.ActionSubmitWork, "project", projectID.String()); err != nil {
		return settle(s, ctx, c, actionSubmit, "project", projectID.String(), err, replay)
	}
	project, err := s.Store.Projects().GetProject(ctx, c.ws, projectID)
	if err != nil {
		return ports.SubmitWorkResult{}, fmt.Errorf("get project: %w", err)
	}
	if in.Issue != nil && in.Issue.RepositoryID != project.Repository.ID {
		err := precondition("issue_repository_mismatch", "issue does not belong to the project's repository")
		return settle(s, ctx, c, actionSubmit, "project", projectID.String(), err, replay)
	}

	var res ports.SubmitWorkResult
	err = s.withCAS(ctx, func(ctx context.Context) error {
		now := s.Clock.Now()
		req, created, err := s.Store.Requests().CreateRequest(ctx, domain.Request{
			ID:          newID[domain.RequestID](s),
			Ownership:   domain.Ownership{WorkspaceID: c.ws, OwnerID: c.actor.UserID},
			PrincipalID: c.actor.PrincipalID,
			ProjectID:   projectID,
			Source:      in.Event,
			Text:        text,
			Issue:       in.Issue,
			Snapshot:    in.Snapshot,
			ReceivedAt:  now,
		})
		if err != nil {
			return fmt.Errorf("create request: %w", err)
		}
		if !created {
			// A request from this key exists without a receipt: return its job.
			if req.OwnerID != c.actor.UserID {
				return domain.Permanent(domain.KindPermissionDenied, "denied", "access denied", nil)
			}
			job, err := s.Store.Jobs().JobByRequest(ctx, c.ws, req.ID)
			if err != nil {
				return fmt.Errorf("job for request: %w", err)
			}
			res = ports.SubmitWorkResult{RequestID: req.ID, JobID: job.ID}
			return nil
		}
		job, err := domain.NewJob(newID[domain.JobID](s), req, c.actor, project, now)
		if err != nil {
			return fmt.Errorf("new job: %w", err)
		}
		ev, err := job.Transition(domain.JobQueued, now, "admitted", domain.UserID{})
		if err != nil {
			return fmt.Errorf("queue job: %w", err)
		}
		if err := s.Store.Jobs().CreateJob(ctx, job, ev); err != nil {
			return fmt.Errorf("create job: %w", err)
		}
		if err := s.enqueueFor(ctx, job, ev); err != nil {
			return err
		}
		if err := s.receipt(ctx, c, actionSubmit, domain.ReceiptApplied, "job", job.ID.String(), ev.Seq, nil); err != nil {
			return err
		}
		res = ports.SubmitWorkResult{RequestID: req.ID, JobID: job.ID, Created: true}
		return nil
	})
	if err != nil {
		return ports.SubmitWorkResult{}, err
	}
	if res.Created {
		s.Logger.InfoContext(ctx, "job admitted", "job_id", res.JobID.String(), "source", string(in.Event.Source))
	}
	return res, nil
}

func (s *Service) replaySubmit(ctx context.Context, ws domain.WorkspaceID, rec domain.Receipt) (ports.SubmitWorkResult, error) {
	if rec.Outcome == domain.ReceiptDenied {
		return ports.SubmitWorkResult{}, replayDenied(rec)
	}
	id, err := domain.ParseID[domain.JobID](rec.TargetID)
	if err != nil {
		return ports.SubmitWorkResult{}, fmt.Errorf("receipt target: %w", err)
	}
	job, err := s.Store.Jobs().GetJob(ctx, ws, id)
	if err != nil {
		return ports.SubmitWorkResult{}, fmt.Errorf("get job: %w", err)
	}
	return ports.SubmitWorkResult{RequestID: job.RequestID, JobID: job.ID}, nil
}
