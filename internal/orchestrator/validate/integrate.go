package validate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

const integrationIntent = "integration_intent"

// Integrate reconciles an earlier intent before accepting the next successful
// task. It prepares the merge without touching the ref, then commits the
// intent before updating the job ref and checkpointing the integrated task.
func (s Service) Integrate(ctx context.Context, f domain.Fence, taskID domain.SubtaskID) (domain.Job, error) {
	j, err := s.load(ctx, f)
	if err != nil {
		return j, err
	}
	if j.State != domain.JobRunning || j.CancellationPending() {
		task, err := s.Store.Subtasks().GetSubtask(ctx, j.WorkspaceID, taskID)
		if err == nil && task.JobID == j.ID && task.State == domain.TaskIntegrated {
			return j, nil
		}
		return j, precondition("integration_not_running", "job cannot integrate in its current state")
	}
	p, err := s.project(ctx, j)
	if err != nil {
		return j, err
	}
	plan, err := s.plan(ctx, j)
	if err != nil {
		return j, err
	}
	tasks, err := s.Store.Subtasks().ListSubtasks(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		return j, fmt.Errorf("load job tasks: %w", err)
	}
	artifacts, err := s.Store.Artifacts().ListArtifacts(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		return j, fmt.Errorf("load integration checkpoints: %w", err)
	}
	var selected domain.Subtask
	var pending domain.Artifact
	for _, task := range tasks {
		if task.ID == taskID && pending.ID.IsZero() {
			selected = task
		}
		if task.State != domain.TaskSucceeded {
			continue
		}
		for _, a := range artifacts {
			if a.Kind != domain.ArtifactCommit || a.Summary != integrationIntent ||
				a.Attributes["task"] != task.ID.String() || a.Attributes["task_version"] != strconv.FormatInt(task.Version, 10) {
				continue
			}
			if !pending.ID.IsZero() {
				return s.blockIntegration(ctx, j, f, "ambiguous_integration_intent")
			}
			pending, selected = a, task
		}
	}
	if selected.ID.IsZero() {
		return j, domain.ErrNotFound
	}
	if selected.State == domain.TaskIntegrated {
		return j, nil
	}
	if selected.State != domain.TaskSucceeded {
		return j, precondition("task_not_succeeded", "only a successful task can be integrated")
	}
	if err := verifyTask(j, plan, selected, tasks); err != nil {
		if domain.CodeOf(err) == "task_result_mismatch" {
			return s.blockIntegration(ctx, j, f, "task_result_mismatch")
		}
		return j, err
	}
	if pending.ID.IsZero() {
		if err := s.verifyHead(ctx, p, j); err != nil {
			if domain.CodeOf(err) == "unexpected_job_head" {
				return s.blockIntegration(ctx, j, f, "unexpected_job_head")
			}
			return j, err
		}
		result, err := s.prepare(ctx, j, p, selected, artifacts)
		if err != nil {
			if errors.Is(err, domain.ErrConflict) {
				return s.blockIntegration(ctx, j, f, "integration_conflict")
			}
			if errors.Is(err, domain.ErrPermissionDenied) || domain.CodeOf(err) == "invalid_task_history" ||
				domain.CodeOf(err) == "task_result_mismatch" || domain.CodeOf(err) == "empty_task_unverified" {
				return s.blockIntegration(ctx, j, f, domain.CodeOf(err))
			}
			return j, err
		}
		attrs := map[string]string{
			"task": selected.ID.String(), "task_version": strconv.FormatInt(selected.Version, 10),
			"old_head": j.HeadSHA, "source": selected.ResultSHA, "project_revision": projectRevision(p),
		}
		err = s.Store.InTx(ctx, func(ctx context.Context) error {
			prior := j.Version
			j.Version++
			j.UpdatedAt = s.clock().Now()
			if err := s.update(ctx, j, prior, f); err != nil {
				return err
			}
			return s.artifact(ctx, j, domain.ArtifactCommit, result, integrationIntent, attrs)
		})
		if err != nil {
			return j, fmt.Errorf("persist integration intent: %w", err)
		}
		pending.Ref, pending.Attributes = result, attrs
	}
	if pending.Attributes["old_head"] != j.HeadSHA || pending.Attributes["source"] != selected.ResultSHA ||
		pending.Attributes["project_revision"] != projectRevision(p) || !validSHA(pending.Ref) {
		return s.blockIntegration(ctx, j, f, "stale_integration_intent")
	}
	err = s.advanceRef(ctx, &j, p, selected, pending.Ref, plan, f)
	if code := domain.CodeOf(err); code == "unexpected_job_head" || code == "stale_integration_intent" {
		return s.blockIntegration(ctx, j, f, code)
	}
	return j, err
}

func verifyTask(j domain.Job, p domain.Plan, t domain.Subtask, tasks []domain.Subtask) error {
	if t.PlanRevision != j.PlanRevision || !taskKey.MatchString(t.Key) || t.Spec.ID != t.Key ||
		!validSHA(t.ParentSHA) || !validSHA(t.ResultSHA) || len(t.Spec.OwnedPaths) == 0 {
		return precondition("task_result_mismatch", "task is not bound to this plan and two pinned commits")
	}
	if t.CorrectiveRound == 0 {
		if !slices.ContainsFunc(p.Document.Subtasks, func(spec domain.PlanTask) bool {
			return spec.ID == t.Key && slices.Equal(spec.OwnedPaths, t.Spec.OwnedPaths) && slices.Equal(spec.DependsOn, t.Spec.DependsOn)
		}) {
			return precondition("task_result_mismatch", "task scope differs from the accepted plan")
		}
	} else if t.CorrectiveRound != j.CorrectiveRounds || !scopedToPlan(t.Spec.OwnedPaths, p) {
		return precondition("task_result_mismatch", "corrective task scope exceeds the accepted plan")
	}
	for _, key := range t.Spec.DependsOn {
		if !slices.ContainsFunc(tasks, func(dep domain.Subtask) bool {
			return dep.Key == key && dep.State == domain.TaskIntegrated && dep.CorrectiveRound == t.CorrectiveRound
		}) {
			return precondition("task_dependency_unintegrated", "task dependencies must already be integrated")
		}
	}
	return nil
}

func scopedToPlan(paths []string, plan domain.Plan) bool {
	for _, scope := range paths {
		if !safePath(strings.TrimSuffix(scope, "/")) {
			return false
		}
		found := false
		for _, t := range plan.Document.Subtasks {
			for _, allowed := range t.OwnedPaths {
				if owns(allowed, scope) {
					found = true
				}
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (s Service) prepare(ctx context.Context, j domain.Job, p domain.Project, t domain.Subtask, artifacts []domain.Artifact) (string, error) {
	actual, err := s.Refs.ResolveRef(ctx, p.Repository, TaskBranch(j.ID, t.ID.String()))
	if err != nil {
		return "", fmt.Errorf("resolve successful task ref: %w", err)
	}
	if actual != t.ResultSHA {
		return "", precondition("task_result_mismatch", "task ref does not match the recorded result")
	}
	ancestor, err := s.Git.IsAncestor(ctx, p.Repository, t.ParentSHA, j.HeadSHA)
	if err != nil {
		return "", fmt.Errorf("verify recorded task parent: %w", err)
	}
	if !ancestor {
		return "", precondition("invalid_task_history", "recorded task parent is not an ancestor of the job head")
	}
	commits, err := s.Git.LinearHistory(ctx, p.Repository, t.ParentSHA, t.ResultSHA)
	if err != nil {
		return "", fmt.Errorf("verify task history: %w", err)
	}
	check := func(from, to string) (int, error) {
		changes, err := s.Git.Changes(ctx, p.Repository, from, to)
		if err != nil {
			return 0, fmt.Errorf("inspect task changes: %w", err)
		}
		return len(changes), checkChanges(p, t.Spec.OwnedPaths, changes)
	}
	parent := t.ParentSHA
	for _, commit := range commits {
		if _, err := check(parent, commit); err != nil {
			return "", err
		}
		parent = commit
	}
	n, err := check(t.ParentSHA, t.ResultSHA)
	if err != nil {
		return "", err
	}
	if n == 0 && !slices.ContainsFunc(artifacts, func(a domain.Artifact) bool {
		return a.Kind == domain.ArtifactCheckResult && a.Ref == t.ResultSHA &&
			a.Attributes["task"] == t.ID.String() && a.Attributes["task_version"] == strconv.FormatInt(t.Version, 10) &&
			a.Attributes["acceptance"] == "verified"
	}) {
		return "", precondition("empty_task_unverified", "an empty task result requires verified acceptance evidence")
	}
	result, err := s.Git.PrepareMerge(ctx, p.Repository, j.HeadSHA, t.ResultSHA, t.Key)
	if err != nil {
		return "", fmt.Errorf("prepare integration commit: %w", err)
	}
	if !validSHA(result) {
		return "", precondition("merge_result_invalid", "merge did not return a valid commit")
	}
	if _, err := check(j.HeadSHA, result); err != nil {
		return "", err
	}
	return result, nil
}

func allIntegrated(j domain.Job, p domain.Plan, tasks []domain.Subtask) bool {
	for _, t := range tasks {
		if t.PlanRevision != j.PlanRevision || t.State != domain.TaskIntegrated {
			return false
		}
	}
	for _, spec := range p.Document.Subtasks {
		if !slices.ContainsFunc(tasks, func(t domain.Subtask) bool { return t.CorrectiveRound == 0 && t.Key == spec.ID }) {
			return false
		}
	}
	return len(tasks) > 0
}

func (s Service) advanceRef(ctx context.Context, j *domain.Job, p domain.Project, task domain.Subtask, result string, plan domain.Plan, f domain.Fence) error {
	before := *j
	return s.Store.InTx(ctx, func(ctx context.Context) error {
		current, err := s.Store.Subtasks().GetSubtask(ctx, before.WorkspaceID, task.ID)
		if err != nil {
			return fmt.Errorf("reload task before integration: %w", err)
		}
		if current.Version != task.Version {
			return precondition("task_changed", "task changed since its integration intent")
		}
		fresh, err := s.project(ctx, before)
		if err != nil {
			return err
		}
		if projectRevision(fresh) != projectRevision(p) {
			return precondition("stale_integration_intent", "project changed since the integration intent")
		}
		next := before
		next.Version++
		next.UpdatedAt = s.clock().Now()
		if err := s.update(ctx, next, before.Version, f); err != nil {
			return err
		}
		branch := JobBranch(before.ID)
		head, err := s.Refs.ResolveRef(ctx, p.Repository, branch)
		if err != nil {
			return fmt.Errorf("inspect job ref for integration recovery: %w", err)
		}
		switch head {
		case result:
		case before.HeadSHA:
			if err := s.Refs.UpdateRef(ctx, p.Repository, branch, before.HeadSHA, result); err != nil {
				if errors.Is(err, domain.ErrConflict) {
					return precondition("unexpected_job_head", "job ref moved concurrently")
				}
				return fmt.Errorf("advance job ref: %w", err)
			}
		default:
			return precondition("unexpected_job_head", "job ref does not match either side of the integration intent")
		}
		if err := current.Transition(domain.TaskIntegrated, s.clock().Now(), "integrated"); err != nil {
			return fmt.Errorf("transition task: %w", err)
		}
		if err := s.Store.Subtasks().UpdateSubtask(ctx, current, task.Version, f); err != nil {
			return fmt.Errorf("mark task integrated: %w", err)
		}
		next.HeadSHA = result
		tasks, err := s.Store.Subtasks().ListSubtasks(ctx, next.WorkspaceID, next.ID)
		if err != nil {
			return fmt.Errorf("reload tasks after integration: %w", err)
		}
		if allIntegrated(next, plan, tasks) {
			if err := s.transition(ctx, &next, f, domain.JobValidating, "tasks_integrated"); err != nil {
				return err
			}
		} else {
			prior := next.Version
			next.Version++
			if err := s.update(ctx, next, prior, f); err != nil {
				return err
			}
			if s.Queue != nil {
				if err := s.Queue.Enqueue(ctx, integrationWake(next)); err != nil {
					return fmt.Errorf("enqueue dependent work: %w", err)
				}
			}
		}
		*j = next
		return nil
	})
}

func (s Service) blockIntegration(ctx context.Context, j domain.Job, f domain.Fence, code string) (domain.Job, error) {
	err := s.Store.InTx(ctx, func(ctx context.Context) error {
		if err := s.artifact(ctx, j, domain.ArtifactCommit, j.HeadSHA, code, nil); err != nil {
			return err
		}

		return s.transition(ctx, &j, f, domain.JobBlocked, code)
	})
	return j, err
}

func integrationWake(j domain.Job) ports.Wakeup {
	return ports.Wakeup{
		Kind: ports.WakeJobAdvance, WorkspaceID: j.WorkspaceID, OwnerID: j.OwnerID, TargetID: j.ID.String(),
		UniqueKey: fmt.Sprintf("job.integrated:%s:%d", j.ID, j.Version),
	}
}
