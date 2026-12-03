package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/hosts"
	"github.com/muniperez/munibot/internal/ports"
)

// LaunchIntentStore persists sandbox launch intents for hosts.
type LaunchIntentStore struct{ db *DB }

var _ hosts.LaunchIntents = (*LaunchIntentStore)(nil)

func NewLaunchIntentStore(db *DB) *LaunchIntentStore { return &LaunchIntentStore{db: db} }

func (s *LaunchIntentStore) RecordLaunch(ctx context.Context, in hosts.LaunchIntent) error {
	o := in.Owner
	if in.ID == uuid.Nil || o.WorkspaceID.IsZero() || (o.JobID.IsZero() && o.RunID.IsZero()) {
		return domain.Permanent(domain.KindInvalid, "launch_intent_incomplete", "launch intent requires id, workspace and a job or chat run", nil)
	}
	var job *domain.JobID
	if !o.JobID.IsZero() {
		job = &o.JobID
	}
	var run *domain.RunID
	if !o.RunID.IsZero() {
		run = &o.RunID
	}
	_, err := s.db.Querier(ctx).Exec(ctx, `INSERT INTO orch_launch_intents (id, workspace_id, job_id, run_id, created_at)
		VALUES ($1,$2,$3,$4,$5) ON CONFLICT (id) DO NOTHING`, in.ID, o.WorkspaceID, job, run, in.CreatedAt)
	return workErr("record launch intent", err)
}

func (s *LaunchIntentStore) SettleLaunch(ctx context.Context, ws domain.WorkspaceID, id uuid.UUID) error {
	_, err := s.db.Querier(ctx).Exec(ctx, `DELETE FROM orch_launch_intents WHERE workspace_id=$1 AND id=$2`, ws, id)
	return workErr("settle launch intent", err)
}

func (s *LaunchIntentStore) ListLaunches(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) ([]hosts.LaunchIntent, error) {
	return s.list(ctx, ports.ResourceOwner{WorkspaceID: ws, JobID: job}, `job_id=$2`, job)
}

// ListChatLaunches returns the unsettled intents of a jobless chat run.
func (s *LaunchIntentStore) ListChatLaunches(ctx context.Context, ws domain.WorkspaceID, run domain.RunID) ([]hosts.LaunchIntent, error) {
	return s.list(ctx, ports.ResourceOwner{WorkspaceID: ws, RunID: run}, `job_id IS NULL AND run_id=$2`, run)
}

func (s *LaunchIntentStore) list(ctx context.Context, owner ports.ResourceOwner, cond string, key any) ([]hosts.LaunchIntent, error) {
	rows, err := s.db.Querier(ctx).Query(ctx, `SELECT id, run_id, created_at FROM orch_launch_intents
		WHERE workspace_id=$1 AND `+cond+` ORDER BY created_at, id`, owner.WorkspaceID, key)
	if err != nil {
		return nil, workErr("list launch intents", err)
	}
	defer rows.Close()
	var out []hosts.LaunchIntent
	for rows.Next() {
		in := hosts.LaunchIntent{Owner: owner}
		var run *domain.RunID
		if err := rows.Scan(&in.ID, &run, &in.CreatedAt); err != nil {
			return nil, workErr("scan launch intent", err)
		}
		if run != nil {
			in.Owner.RunID = *run
		}
		in.CreatedAt = utc(in.CreatedAt)
		out = append(out, in)
	}
	return out, workErr("iterate launch intents", rows.Err())
}
