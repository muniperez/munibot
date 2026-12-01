package dispatch

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

type attempt struct {
	job            domain.Job
	project        domain.Project
	task           domain.Subtask
	run            domain.Run
	lease          domain.Lease
	route          Route
	chosen         workers.Selection
	prior          domain.Run
	retries        int
	previousParent string
}

func (d *Dispatcher) scan(j *jobRun, done chan<- completion) error {
	ctx := j.ctx
	job, err := d.Store.Jobs().GetJob(ctx, j.job.WorkspaceID, j.job.ID)
	if err != nil {
		return fmt.Errorf("reload dispatch job: %w", err)
	}
	j.result = Result{JobRef: j.result.JobRef, State: job.State, RecoveryRequired: j.result.RecoveryRequired}
	if !dispatchable(job) {
		j.halt(errStop)
		j.stop = true
		return nil
	}
	tasks, err := d.Store.Subtasks().ListSubtasks(ctx, job.WorkspaceID, job.ID)
	if err != nil {
		return fmt.Errorf("load dispatch tasks: %w", err)
	}
	tasks = slices.DeleteFunc(tasks, func(t domain.Subtask) bool {
		return t.PlanRevision != job.PlanRevision
	})
	runs, err := d.Store.Runs().ListRuns(ctx, job.WorkspaceID, job.ID)
	if err != nil {
		return fmt.Errorf("load dispatch attempts: %w", err)
	}
	active := make(map[domain.SubtaskID]bool)
	history := make(map[domain.SubtaskID][]domain.Run)
	for _, r := range runs {
		if !r.Status.Terminal() {
			active[r.SubtaskID] = true
			if !j.live[r.ID] {
				j.result.RecoveryRequired = true
			}
		}
		history[r.SubtaskID] = append(history[r.SubtaskID], r)
	}
	failed := slices.ContainsFunc(tasks, func(t domain.Subtask) bool { return t.State == domain.TaskFailed })
	if job.CancellationPending() || failed || j.result.RecoveryRequired {
		j.halt(errStop)
		if j.active != 0 {
			return nil
		}
		switch {
		case j.result.RecoveryRequired:
			return d.transition(j, job, domain.JobBlocked, "run_reconciliation_required", time.Time{}, nil)
		case job.CancellationPending():
			return d.transition(j, job, domain.JobCancelled, "cancel_requested", time.Time{}, tasks)
		default:
			return d.transition(j, job, domain.JobFailed, "required_task_failed", time.Time{}, nil)
		}
	}

	if len(tasks) == 0 {
		return d.transition(j, job, domain.JobBlocked, "dispatch_tasks_missing", time.Time{}, nil)
	}
	slices.SortFunc(tasks, func(a, b domain.Subtask) int { return strings.Compare(a.Key, b.Key) })
	states := make(map[string]domain.TaskState, len(tasks))
	var owned []string
	j.result.ReadyForValidation = true
	for _, t := range tasks {
		states[t.Key] = t.State
		if active[t.ID] || t.State == domain.TaskRunning {
			owned = append(owned, t.Spec.OwnedPaths...)
			if !active[t.ID] && !j.result.RecoveryRequired {
				// Reads can straddle an attempt's finish transaction.
				current, err := d.Store.Subtasks().GetSubtask(ctx, job.WorkspaceID, t.ID)
				if err != nil {
					return fmt.Errorf("confirm active task: %w", err)
				}
				j.result.RecoveryRequired = current.State == domain.TaskRunning
			}
		}
		j.result.NeedsIntegration = j.result.NeedsIntegration || t.State == domain.TaskSucceeded
		j.result.ReadyForValidation = j.result.ReadyForValidation && t.State == domain.TaskIntegrated
	}
	if j.result.RecoveryRequired {
		j.halt(errStop)
		if j.active == 0 {
			return d.transition(j, job, domain.JobBlocked, "run_reconciliation_required", time.Time{}, nil)
		}
		return nil
	}
	if j.result.ReadyForValidation {
		return nil
	}
	now := d.Clock.Now()
	var project domain.Project
	var blocker string
	var rescan bool
	for _, task := range tasks {
		if ctx.Err() != nil {
			break
		}
		if (task.State != domain.TaskPending && task.State != domain.TaskWaiting) || active[task.ID] ||
			slices.ContainsFunc(task.Spec.DependsOn, func(dep string) bool { return states[dep] != domain.TaskIntegrated }) ||
			conflicts(task.Spec.OwnedPaths, owned) {
			continue
		}
		if !validPaths(task.Spec.OwnedPaths) {
			blocker = "invalid_task_ownership"
			continue
		}
		prior, retries := retryHistory(history[task.ID])
		if prior.FailureCategory == "quota_check_unavailable" && now.Before(prior.FinishedAt.Add(d.opts.PollInterval)) {
			rescan = true
			j.result.wake(prior.FinishedAt.Add(d.opts.PollInterval))
			continue
		}
		if prior.Status == domain.RunFailed && prior.FailureCategory == "transient" && retries <= 2 {
			at := prior.FinishedAt.Add(retryDelay(retries))
			if now.Before(at) {
				j.result.wake(at)
				continue
			}
		}
		if project.ID.IsZero() {
			project, err = d.Store.Projects().GetProject(ctx, job.WorkspaceID, job.ProjectID)
			if err != nil {
				return fmt.Errorf("load dispatch project: %w", err)
			}
			if project.Repository.ID != job.RepositoryID || !commitSHA(job.BaseSHA) ||
				(job.HeadSHA != "" && !commitSHA(job.HeadSHA)) {
				return d.transition(j, job, domain.JobBlocked, "dispatch_repository_mismatch", time.Time{}, nil)
			}
		}
		route, selected, limits, err := d.selectRoute(ctx, job, project, task)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var workerErr *workers.Error
			if retryable(err) || (errors.As(err, &workerErr) && workerErr.Retryable) {
				rescan = true
				j.result.wake(now.Add(d.opts.PollInterval))
				continue
			}
			blocker = reason(err, "dispatch_route_unavailable")
			continue
		}
		hold, err := d.Signals.Hold(ctx, job.Ownership, selectedRoute(selected))
		if err != nil {
			rescan = true
			j.result.wake(now.Add(d.opts.PollInterval))
			continue
		}
		if hold.Active {
			if hold.Until.IsZero() {
				blocker = "worker_quota_unknown"
			} else {
				j.result.wake(hold.Until)
			}
			continue
		}
		a := attempt{job: job, project: project, task: task, route: route, chosen: selected, prior: prior,
			retries: retries, previousParent: task.ParentSHA}
		ok, err := d.claim(j, &a, limits)
		if errors.Is(err, errQuotaCheck) {
			rescan = true
			j.result.wake(now.Add(d.opts.PollInterval))
			continue
		}
		if errors.Is(err, errRescan) || versionConflict(err) {
			j.result.wake(now.Add(d.opts.PollInterval))
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim task attempt: %w", err)
		}
		if !ok {
			j.result.WaitingForCapacity = true
			continue
		}
		owned = append(owned, task.Spec.OwnedPaths...)
		j.active++
		j.live[a.run.ID] = true
		go func() {
			done <- completion{job: j, run: a.run.ID, err: d.execute(j, a)}
		}()
	}
	if j.active > 0 || j.result.NeedsIntegration || j.result.WaitingForCapacity || rescan {
		if j.result.WaitingForCapacity {
			j.result.wake(now.Add(d.opts.PollInterval))
		}
		return nil
	}
	if !j.result.WakeAt.IsZero() {
		return d.transition(j, job, domain.JobQueued, "dispatch_retry_wait", j.result.WakeAt, nil)
	}
	if blocker == "" {
		blocker = "dispatch_no_ready_tasks"
	}
	return d.transition(j, job, domain.JobBlocked, blocker, time.Time{}, nil)
}

func (r *Result) wake(at time.Time) {
	if r.WakeAt.IsZero() || at.Before(r.WakeAt) {
		r.WakeAt = at
	}
}

func (d *Dispatcher) transition(j *jobRun, snapshot domain.Job, to domain.JobState, code string, at time.Time, cancelTasks []domain.Subtask) error {
	if snapshot.State == to {
		return nil
	}
	err := d.Store.InTx(j.ctx, func(tx context.Context) error {
		job, err := d.Store.Jobs().GetJob(tx, snapshot.WorkspaceID, snapshot.ID)
		if err != nil {
			return err
		}
		if job.State != snapshot.State || job.CancellationPending() != snapshot.CancellationPending() {
			return errRescan
		}
		version, now := job.Version, d.Clock.Now()
		var event domain.JobEvent
		if to == domain.JobQueued {
			event, err = job.Requeue(domain.JobRunning, at, now, code, domain.UserID{})
		} else {
			event, err = job.Transition(to, now, code, domain.UserID{})
		}
		if err != nil {
			return err
		}
		if err := d.Store.Jobs().UpdateJob(tx, job, version, j.lease.Fence(), event); err != nil {
			return err
		}
		for _, t := range cancelTasks {
			if !domain.CanTransitionTask(t.State, domain.TaskCancelled) {
				continue
			}
			version := t.Version
			if err := t.Transition(domain.TaskCancelled, now, code); err != nil {
				return err
			}
			if err := d.Store.Subtasks().UpdateSubtask(tx, t, version, j.lease.Fence()); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, errRescan) || versionConflict(err) {
		j.result.wake(d.Clock.Now())
		return nil
	}
	if err != nil {
		return fmt.Errorf("record dispatch job outcome: %w", err)
	}
	j.result.State = to
	j.stop = true
	return nil
}

func (d *Dispatcher) selectRoute(ctx context.Context, job domain.Job, project domain.Project, task domain.Subtask) (Route, workers.Selection, ports.SlotLimits, error) {
	r, err := d.Routing.Resolve(ctx, job, project, task, task.Route)
	if err != nil {
		return r, workers.Selection{}, ports.SlotLimits{}, err
	}
	r.Selection.Policy.Role = workers.RoleDelegated
	r.Selection.Policy.ApprovalMode = workers.ApprovalMode(job.Policy.Approval)
	r.Policy.ProtectedPaths = slices.Clone(project.ExtraProtectedPaths)
	r.Policy.AllowedProtectedPaths = slices.Clone(project.ProtectedPathOptIns)
	r.Policy.AllowedNetworkHosts = slices.Clone(r.Sandbox.AllowedHosts)
	s, err := d.Selector.Select(ctx, r.Selection)
	if err != nil {
		return r, s, ports.SlotLimits{}, err
	}
	if s.Worker == nil || s.Provider == "" || s.Transport == "" || s.Capabilities.CredentialRef != r.Selection.CredentialRef ||
		(r.Selection.Provider != "" && s.Provider != r.Selection.Provider) ||
		(r.Selection.Policy.RequirePermissionMediation &&
			(s.Capabilities.Features[workers.FeaturePermissionRequests] != workers.Supported ||
				s.Capabilities.Features[workers.FeaturePermissionPause] != workers.Supported)) {
		return r, s, ports.SlotLimits{}, configError("selection does not satisfy the delegated route and permission policy")
	}
	if task.Route.Provider != "" && selectedRoute(s) != task.Route {
		return r, s, ports.SlotLimits{}, configError("retry would change the selected route")
	}
	work, chat := d.opts.Capacity.Work, d.opts.Capacity.Chat
	provider, account := r.VerifiedProvider, r.VerifiedAccount
	if r.SharedChatProvider || r.SharedChatAccount {
		provider -= min(chat.Global, chat.Provider)
	}
	if r.SharedChatAccount {
		account -= min(chat.Global, chat.Provider, chat.Account)
	}
	limits := ports.SlotLimits{Global: work.Global, Workspace: work.Workspace, Provider: min(work.Provider, provider), Account: min(work.Account, account)}
	if min(limits.Global, limits.Workspace, limits.Provider, limits.Account) <= 0 {
		return r, s, limits, configError("no verified work capacity after reserving chat slots")
	}
	return r, s, limits, nil
}

func selectedRoute(s workers.Selection) domain.WorkerRoute {
	return domain.WorkerRoute{Provider: string(s.Provider), Transport: string(s.Transport), Model: s.Model, AccountRef: string(s.Capabilities.CredentialRef)}
}

func (d *Dispatcher) claim(j *jobRun, a *attempt, limits ports.SlotLimits) (bool, error) {
	var claimed bool
	err := d.Store.InTx(j.ctx, func(tx context.Context) error {
		job, err := d.Store.Jobs().GetJob(tx, a.job.WorkspaceID, a.job.ID)
		if err != nil {
			return err
		}
		if job.State != domain.JobRunning || job.CancellationPending() ||
			job.PlanRevision != a.job.PlanRevision || jobHead(job) != jobHead(a.job) {
			return errRescan
		}
		task := a.task
		selected := selectedRoute(a.chosen)
		hold, err := d.Signals.Hold(tx, job.Ownership, selected)
		if err != nil {
			return fmt.Errorf("%w: %w", errQuotaCheck, err)
		}
		if hold.Active {
			return errRescan
		}
		id := ports.NewID[domain.RunID](d.IDs)
		ok, err := d.Store.Capacity().ReserveSlot(tx, ports.SlotRequest{
			Pool: ports.PoolWork, WorkspaceID: job.WorkspaceID, Provider: selected.Provider,
			AccountRef: selected.AccountRef, Holder: id,
		}, limits)
		if err != nil || !ok {
			return err
		}
		job.HeadSHA = jobHead(job)
		if err := d.claimEffect(tx, job, j.lease); err != nil {
			return err
		}
		tasks, err := d.Store.Subtasks().ListSubtasks(tx, job.WorkspaceID, job.ID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(tasks, func(t domain.Subtask) bool {
			return t.PlanRevision == job.PlanRevision && t.State == domain.TaskFailed
		}) {
			return errRescan
		}
		parent := job.HeadSHA
		now, version := d.Clock.Now(), task.Version
		if task.State == domain.TaskWaiting {
			if err := task.Transition(domain.TaskPending, now, "retry"); err != nil {
				return err
			}
		}
		if err := task.Transition(domain.TaskRunning, now, ""); err != nil {
			return err
		}
		task.ParentSHA, task.Route, task.ResultSHA = parent, selected, ""
		if err := d.Store.Subtasks().UpdateSubtask(tx, task, version, j.lease.Fence()); err != nil {
			return err
		}
		key := domain.LeaseKey{WorkspaceID: job.WorkspaceID, Kind: "run", ID: id.String()}
		lease, err := d.Store.Leases().AcquireLease(tx, key, job.OwnerID, d.opts.Holder, d.opts.LeaseTTL)
		if err != nil {
			return err
		}
		run := domain.Run{
			ID: id, Ownership: task.Ownership, JobID: job.ID, SubtaskID: task.ID,
			Kind: domain.RunWorker, Attempt: task.Attempts, Version: 1, Status: domain.RunStarting,
			Requested: domain.WorkerRoute{Provider: string(a.route.Selection.Provider), Model: a.route.Selection.Model,
				Transport: string(a.route.Selection.Headless), AccountRef: string(a.route.Selection.CredentialRef)},
			Selected: selected, SelectionReason: a.chosen.Reason, CLIVersion: a.chosen.Capabilities.Runtime.CLIVersion,
			Branch: "munibot/task/" + job.ID.String() + "/" + task.ID.String(), CheckpointSHA: parent, StartedAt: now,
		}
		if err := d.Store.Runs().CreateRun(tx, run); err != nil {
			return err
		}
		a.job, a.task, a.run, a.lease, claimed = job, task, run, lease, true
		return nil
	})
	return claimed, err
}

func jobHead(job domain.Job) string {
	if job.HeadSHA == "" {
		return job.BaseSHA
	}
	return job.HeadSHA
}

// A job CAS orders this authorization against a concurrent cancellation
// intent. Bump the version without inventing a job state transition.
func (d *Dispatcher) claimEffect(ctx context.Context, job domain.Job, lease domain.Lease) error {
	version := job.Version
	job.Version++
	return d.Store.Jobs().UpdateJob(ctx, job, version, lease.Fence())
}

func retryHistory(runs []domain.Run) (latest domain.Run, transient int) {
	for _, r := range runs {
		if r.Kind != domain.RunWorker {
			continue
		}
		if r.Attempt > latest.Attempt {
			latest = r
		}
		if r.Status == domain.RunFailed && r.FailureCategory == "transient" {
			transient++
		}
	}
	return latest, transient
}

func retryDelay(failures int) time.Duration {
	if failures < 2 {
		return 5 * time.Second
	}
	return 30 * time.Second
}

func validPaths(entries []string) bool {
	if len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		p := strings.TrimSuffix(entry, "/")
		if p == "" || p == "." || p == ".." || path.IsAbs(p) || p != path.Clean(p) ||
			strings.HasPrefix(p, "../") || strings.ContainsAny(p, "\\\x00") {
			return false
		}
	}
	return true
}

func conflicts(left, right []string) bool {
	for _, a := range left {
		a = strings.ToLower(a)
		for _, b := range right {
			b = strings.ToLower(b)
			x, y := strings.TrimSuffix(a, "/"), strings.TrimSuffix(b, "/")
			// A file at an ancestor also conflicts with creating any child.
			if x == y || strings.HasPrefix(x, y+"/") || strings.HasPrefix(y, x+"/") {
				return true
			}
		}
	}
	return false
}
