package postgres

import (
	"context"

	"github.com/muniperez/munibot/internal/domain"
)

// CreatePlan inserts an immutable plan revision; an existing (job,
// revision) returns domain.ErrConflict.
func (s *WorkStore) CreatePlan(ctx context.Context, p domain.Plan) error {
	if err := checkOwnership(p.Ownership); err != nil {
		return err
	}
	if p.JobID.IsZero() || p.Revision < 1 {
		return domain.Permanent(domain.KindInvalid, "plan_incomplete", "plan requires a job and revision >= 1", nil)
	}
	doc, err := marshalJSON(p.Document)
	if err != nil {
		return err
	}
	_, err = s.db.Querier(ctx).Exec(ctx, `INSERT INTO plans (job_id, revision, workspace_id, owner_id, document,
		base_sha, planner_attempt, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		p.JobID, p.Revision, p.WorkspaceID, p.OwnerID, doc, p.BaseSHA, p.PlannerAttempt, p.CreatedAt.UTC())
	return workErr("create plan", err)
}

const planSelect = `SELECT job_id, workspace_id, owner_id, revision, document, base_sha, planner_attempt, created_at FROM plans`

func scanPlan(row rowScanner) (domain.Plan, error) {
	var p domain.Plan
	var doc []byte
	if err := row.Scan(&p.JobID, &p.WorkspaceID, &p.OwnerID, &p.Revision, &doc, &p.BaseSHA, &p.PlannerAttempt, &p.CreatedAt); err != nil {
		return domain.Plan{}, err
	}
	p.CreatedAt = utc(p.CreatedAt)
	if err := unmarshalInto(doc, &p.Document); err != nil {
		return domain.Plan{}, err
	}
	return p, nil
}

// GetPlan returns one plan revision.
func (s *WorkStore) GetPlan(ctx context.Context, ws domain.WorkspaceID, job domain.JobID, revision int) (domain.Plan, error) {
	p, err := scanPlan(s.db.Querier(ctx).QueryRow(ctx,
		planSelect+` WHERE workspace_id = $1 AND job_id = $2 AND revision = $3`, ws, job, revision))
	if err != nil {
		return domain.Plan{}, workErr("get plan", err)
	}
	return p, nil
}

// LatestPlan returns the highest plan revision of a job.
func (s *WorkStore) LatestPlan(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) (domain.Plan, error) {
	p, err := scanPlan(s.db.Querier(ctx).QueryRow(ctx,
		planSelect+` WHERE workspace_id = $1 AND job_id = $2 ORDER BY revision DESC LIMIT 1`, ws, job))
	if err != nil {
		return domain.Plan{}, workErr("latest plan", err)
	}
	return p, nil
}

const subtaskCols = `id, workspace_id, owner_id, job_id, key, plan_revision, corrective_round, spec, state, version,
	parent_sha, result_sha, attempts, route_provider, route_transport, route_model, route_account_ref, reason,
	created_at, updated_at`

func scanSubtask(row rowScanner) (domain.Subtask, error) {
	var t domain.Subtask
	var spec []byte
	err := row.Scan(&t.ID, &t.WorkspaceID, &t.OwnerID, &t.JobID, &t.Key, &t.PlanRevision, &t.CorrectiveRound,
		&spec, &t.State, &t.Version, &t.ParentSHA, &t.ResultSHA, &t.Attempts, &t.Route.Provider,
		&t.Route.Transport, &t.Route.Model, &t.Route.AccountRef, &t.Reason, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return domain.Subtask{}, err
	}
	t.CreatedAt, t.UpdatedAt = utc(t.CreatedAt), utc(t.UpdatedAt)
	if err := unmarshalInto(spec, &t.Spec); err != nil {
		return domain.Subtask{}, err
	}
	return t, nil
}

// CreateSubtasks atomically inserts tasks; a duplicate (job, key) returns
// domain.ErrConflict and inserts nothing.
func (s *WorkStore) CreateSubtasks(ctx context.Context, tasks ...domain.Subtask) error {
	for _, t := range tasks {
		if err := checkOwnership(t.Ownership); err != nil {
			return err
		}
		if t.ID.IsZero() || t.JobID.IsZero() || t.Key == "" || t.State == "" {
			return domain.Permanent(domain.KindInvalid, "subtask_incomplete", "subtask requires id, job, key and state", nil)
		}
	}
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		q := s.db.Querier(ctx)
		for _, t := range tasks {
			spec, err := marshalJSON(t.Spec)
			if err != nil {
				return err
			}
			_, err = q.Exec(ctx, `INSERT INTO subtasks (`+subtaskCols+`)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
				t.ID, t.WorkspaceID, t.OwnerID, t.JobID, t.Key, t.PlanRevision, t.CorrectiveRound, spec,
				string(t.State), t.Version, t.ParentSHA, t.ResultSHA, t.Attempts, t.Route.Provider,
				t.Route.Transport, t.Route.Model, t.Route.AccountRef, t.Reason, t.CreatedAt.UTC(), t.UpdatedAt.UTC())
			if err != nil {
				return workErr("create subtask", err)
			}
		}
		return nil
	})
}

// GetSubtask returns a subtask in ws.
func (s *WorkStore) GetSubtask(ctx context.Context, ws domain.WorkspaceID, id domain.SubtaskID) (domain.Subtask, error) {
	t, err := scanSubtask(s.db.Querier(ctx).QueryRow(ctx,
		`SELECT `+subtaskCols+` FROM subtasks WHERE workspace_id = $1 AND id = $2`, ws, id))
	if err != nil {
		return domain.Subtask{}, workErr("get subtask", err)
	}
	return t, nil
}

// ListSubtasks lists a job's subtasks in creation order.
func (s *WorkStore) ListSubtasks(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) ([]domain.Subtask, error) {
	rows, err := s.db.Querier(ctx).Query(ctx, `SELECT `+subtaskCols+` FROM subtasks
		WHERE workspace_id = $1 AND job_id = $2 ORDER BY created_at, corrective_round, key`, ws, job)
	if err != nil {
		return nil, workErr("list subtasks", err)
	}
	defer rows.Close()
	var out []domain.Subtask
	for rows.Next() {
		t, err := scanSubtask(rows)
		if err != nil {
			return nil, workErr("scan subtask", err)
		}
		out = append(out, t)
	}
	return out, workErr("list subtasks", rows.Err())
}

// UpdateSubtask is a fenced compare-and-swap write. A state change must be
// a legal subtask transition.
func (s *WorkStore) UpdateSubtask(ctx context.Context, t domain.Subtask, expectedVersion int64, fence domain.Fence) error {
	if t.ID.IsZero() {
		return domain.Permanent(domain.KindInvalid, "subtask_incomplete", "subtask requires an id", nil)
	}
	if fence.IsZero() {
		return domain.Permanent(domain.KindInvalid, "fence_required", "a lease fence is required", nil)
	}
	if err := advance(t.Version, expectedVersion); err != nil {
		return err
	}
	spec, err := marshalJSON(t.Spec)
	if err != nil {
		return err
	}
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		q := s.db.Querier(ctx)
		var state domain.TaskState
		var version int64
		var jobID domain.JobID
		err := q.QueryRow(ctx, `SELECT state, version, job_id FROM subtasks WHERE workspace_id = $1 AND id = $2 FOR UPDATE`,
			t.WorkspaceID, t.ID).Scan(&state, &version, &jobID)
		if err != nil {
			return workErr("lock subtask", err)
		}
		if err := s.requireFence(ctx, q, t.WorkspaceID, fence, fenceTarget{"job", jobID.String()}); err != nil {
			return err
		}
		if version != expectedVersion {
			return errConflict("version_mismatch", "subtask was modified concurrently")
		}
		if state != t.State && !domain.CanTransitionTask(state, t.State) {
			return errPrecondition("illegal_transition", "illegal task transition "+string(state)+" -> "+string(t.State))
		}
		_, err = q.Exec(ctx, `UPDATE subtasks SET spec=$3, state=$4, version=$5, parent_sha=$6, result_sha=$7,
			attempts=$8, route_provider=$9, route_transport=$10, route_model=$11, route_account_ref=$12,
			reason=$13, updated_at=$14 WHERE workspace_id = $1 AND id = $2`,
			t.WorkspaceID, t.ID, spec, string(t.State), t.Version, t.ParentSHA, t.ResultSHA, t.Attempts,
			t.Route.Provider, t.Route.Transport, t.Route.Model, t.Route.AccountRef, t.Reason, t.UpdatedAt.UTC())
		return workErr("update subtask", err)
	})
}
