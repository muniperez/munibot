package pipeline

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/planner"
	"github.com/muniperez/munibot/internal/orchestrator/quota"
	"github.com/muniperez/munibot/internal/ports"
)

var shaPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func (p *Pipeline) plan(ctx context.Context, j domain.Job, f domain.Fence) error {
	project, err := p.d.Store.Projects().GetProject(ctx, j.WorkspaceID, j.ProjectID)
	if err != nil {
		return p.phaseError(ctx, j, f, fmt.Errorf("load planning project: %w", err))
	}
	req, err := p.d.Store.Requests().GetRequest(ctx, j.WorkspaceID, j.RequestID)
	if err != nil {
		return p.phaseError(ctx, j, f, fmt.Errorf("load planning request: %w", err))
	}
	if project.Repository.ID != j.RepositoryID || project.BaseRef != j.BaseRef || req.Ownership != j.Ownership ||
		req.ProjectID != project.ID || (req.Issue != nil && req.Issue.RepositoryID != j.RepositoryID) {
		return p.phaseError(ctx, j, f, domain.Permanent(domain.KindFailedPrecondition, "planning_target_mismatch", "planning target changed", nil))
	}
	if err := p.d.Authorize.Authorize(ctx, ports.AuthzRequest{
		UserID: j.Initiator.UserID, WorkspaceID: j.WorkspaceID, Action: domain.ActionSubmitWork,
		TargetType: "project", TargetID: j.ProjectID.String(), Source: req.Source,
	}); err != nil {
		return p.phaseError(ctx, j, f, fmt.Errorf("authorize planning: %w", err))
	}
	route, err := p.d.Planning.Route(ctx, j, project)
	if err != nil {
		return p.phaseError(ctx, j, f, fmt.Errorf("select planning route: %w", err))
	}
	q := quota.Request{Ownership: j.Ownership, Role: "planner", Provider: string(route.Provider), AccountRef: string(route.CredentialRef), Model: route.Model}
	decision, err := p.d.Quota.Decide(ctx, q)
	if err != nil {
		return fmt.Errorf("check planning quota: %w", err)
	}
	if decision.Action != quota.ActionProceed {
		return p.quotaDecision(ctx, j, f, decision)
	}

	stageCtx, stop := p.watchCancellation(ctx, j)
	defer stop()
	if j.BaseSHA == "" {
		branch := strings.TrimPrefix(j.BaseRef, "refs/heads/")
		if _, err := p.d.Base.FetchBase(stageCtx, project.Repository, branch); err != nil {
			return p.phaseError(ctx, j, f, fmt.Errorf("fetch planning base: %w", err))
		}
		// FetchBase may resolve a same-named tag; only the configured
		// upstream branch is a valid publication base.
		sha, err := p.d.Base.ResolveRef(stageCtx, project.Repository, "refs/remotes/origin/"+branch)
		if err != nil {
			return p.phaseError(ctx, j, f, fmt.Errorf("resolve upstream planning branch: %w", err))
		}
		if !shaPattern.MatchString(sha) || strings.Trim(sha, "0") == "" {
			return p.transition(ctx, j, f, domain.JobBlocked, "invalid_base_commit")
		}
		j.BaseSHA, j.HeadSHA = sha, sha
	}
	// Serialize the planning claim against cancellation before hosting a
	// session, and commit the base pin even if the session requires a retry.
	prior := j.Version
	j.Version++
	j.UpdatedAt = p.d.Clock.Now()
	if err := p.jobs().UpdateJob(stageCtx, j, prior, f); err != nil {
		return p.phaseError(ctx, j, f, fmt.Errorf("claim pinned planning attempt: %w", err))
	}
	result, err := p.d.Planning.Plan(stageCtx, f, planner.Input{Job: j, Project: project, Request: req, Route: route})
	if result.CleanupUncertain {
		return p.blockUncertain(ctx, j, f, "planner_cleanup_uncertain")
	}
	if err != nil {
		signal, limited := quota.SignalFromError(err, j.Ownership, q.AccountRef, j.ID, p.d.Clock.Now())
		if limited {
			// A host with structured events may already have recorded a
			// reset. Never overwrite that hold with a terminal error.
			decision, quotaErr := p.d.Quota.Decide(ctx, q)
			if quotaErr == nil && decision.Action == quota.ActionProceed {
				signal.Provider, signal.Role = q.Provider, q.Role
				decision, quotaErr = p.d.Quota.Observe(ctx, signal)
			}
			if quotaErr != nil {
				return fmt.Errorf("record planning quota: %w", quotaErr)
			}
			if decision.Action != quota.ActionProceed && decision.Action != quota.ActionRetry {
				return p.quotaDecision(ctx, j, f, decision)
			}
		}
		return p.phaseError(ctx, j, f, err)
	}
	if err := stageCtx.Err(); err != nil {
		return p.phaseError(ctx, j, f, err)
	}
	return p.acceptPlan(ctx, j, f, project, result.Plan)
}

func (p *Pipeline) quotaDecision(ctx context.Context, j domain.Job, f domain.Fence, d quota.Decision) error {
	switch {
	case d.Action == quota.ActionWait && d.EligibleAt.After(p.d.Clock.Now()):
		return p.requeue(ctx, j, f, d.EligibleAt, "quota_wait", false)
	case d.Action == quota.ActionReroute:
		return p.transition(ctx, j, f, domain.JobBlocked, "quota_reroute_requires_authorization")
	case d.Action == quota.ActionBlock:
		return p.transition(ctx, j, f, domain.JobBlocked, "quota_unknown_reset")
	default:
		return fmt.Errorf("invalid or stale planning quota decision %q", d.Action)
	}
}

func (p *Pipeline) acceptPlan(ctx context.Context, j domain.Job, f domain.Fence, project domain.Project, plan domain.Plan) error {
	if plan.JobID != j.ID || plan.Ownership != j.Ownership || plan.Revision != j.PlanRevision+1 ||
		plan.BaseSHA != j.BaseSHA || len(plan.Document.Subtasks) == 0 {
		return p.phaseError(ctx, j, f, domain.Permanent(domain.KindInvalid, "plan_invalid", "planner returned an invalid checkpoint", nil))
	}
	return p.d.Store.InTx(ctx, func(ctx context.Context) error {
		fresh, err := p.d.Store.Projects().GetProject(ctx, j.WorkspaceID, j.ProjectID)
		if err != nil {
			return fmt.Errorf("reload planning project: %w", err)
		}
		if !reflect.DeepEqual(fresh, project) {
			return p.transition(ctx, j, f, domain.JobBlocked, "planning_project_changed")
		}
		if err := p.d.Store.Plans().CreatePlan(ctx, plan); err != nil {
			return fmt.Errorf("persist accepted plan: %w", err)
		}
		now := p.d.Clock.Now()
		tasks := make([]domain.Subtask, 0, len(plan.Document.Subtasks))
		for _, spec := range plan.Document.Subtasks {
			tasks = append(tasks, domain.Subtask{
				ID: ports.NewID[domain.SubtaskID](p.d.IDs), Ownership: j.Ownership, JobID: j.ID,
				Key: spec.ID, Spec: spec, PlanRevision: plan.Revision, State: domain.TaskPending,
				Version: 1, CreatedAt: now, UpdatedAt: now,
			})
		}
		if err := p.d.Store.Subtasks().CreateSubtasks(ctx, tasks...); err != nil {
			return fmt.Errorf("persist planned subtasks: %w", err)
		}
		j.PlanRevision, j.TransientRetries = plan.Revision, 0
		if j.NextAfterPlanning() != domain.JobAwaitingApproval {
			return p.transition(ctx, j, f, domain.JobRunning, "plan_accepted")
		}
		prior := j.Version
		j.Version++
		j.UpdatedAt = now
		if err := p.jobs().UpdateJob(ctx, j, prior, f); err != nil {
			return err
		}
		if _, err := p.d.Gates.OpenGate(ctx, j.WorkspaceID, j.ID, domain.GatePlan, f); err != nil {
			return fmt.Errorf("open plan gate: %w", err)
		}
		return nil
	})
}

func (p *Pipeline) blockUncertain(ctx context.Context, j domain.Job, f domain.Fence, code string) error {
	current, err := p.d.Store.Jobs().GetJob(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		return fmt.Errorf("load job for recovery hold: %w", err)
	}
	if current.State != j.State {
		return nil
	}
	return p.d.Store.InTx(ctx, func(ctx context.Context) error {
		if err := p.transition(ctx, current, f, domain.JobBlocked, code); err != nil {
			return err
		}
		if current.CancellationPending() {
			return p.schedule(ctx, current, ports.WakeJobAdvance, "cleanup", p.d.Clock.Now().Add(cleanupPoll))
		}
		return nil
	})
}

func (p *Pipeline) hold(ctx context.Context, j domain.Job, f domain.Fence, cause error) (bool, error) {
	var h *Hold
	if !errors.As(cause, &h) {
		return false, nil
	}
	if h.Until.IsZero() {
		return true, p.transition(ctx, j, f, domain.JobBlocked, "quota_unknown_reset")
	}
	if !h.Until.After(p.d.Clock.Now()) {
		return true, fmt.Errorf("stage hold deadline passed: %w", cause)
	}
	code := "quota_wait"
	if h.Capacity {
		code = "capacity_wait"
	}
	return true, p.requeue(ctx, j, f, h.Until, code, false)
}
