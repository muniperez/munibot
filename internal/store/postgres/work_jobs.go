package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

const (
	jobCols = `j.id, j.workspace_id, j.owner_id, j.request_id, j.project_id, j.initiator_user_id,
	j.initiator_principal_id, j.state, j.version, j.event_seq, j.resume_phase, j.eligible_at, j.hold_reason,
	j.failure_code, j.repository_id, j.base_ref, j.base_sha, j.head_sha, j.approval_policy, j.gate_timeout_ns,
	j.plan_revision, j.gate, j.approved_plan_revision, j.approved_publish, j.cancellation,
	j.transient_retries, j.corrective_rounds, j.created_at, j.updated_at`

	jobEventCols = `job_id, seq, workspace_id, owner_id, from_state, to_state, reason, actor_user_id,
	gate_kind, decision, cancellation, at`

	defaultJobLimit = 100
	maxJobLimit     = 1000
)

func scanJob(row rowScanner) (domain.Job, error) {
	var (
		j                                domain.Job
		eligible                         *time.Time
		policy                           string
		gateNs                           int64
		gate, approvedPublish, cancelled []byte
	)
	err := row.Scan(&j.ID, &j.WorkspaceID, &j.OwnerID, &j.RequestID, &j.ProjectID, &j.Initiator.UserID,
		&j.Initiator.PrincipalID, &j.State, &j.Version, &j.EventSeq, &j.ResumePhase, &eligible, &j.HoldReason,
		&j.FailureCode, &j.RepositoryID, &j.BaseRef, &j.BaseSHA, &j.HeadSHA, &policy, &gateNs,
		&j.PlanRevision, &gate, &j.ApprovedPlanRevision, &approvedPublish, &cancelled,
		&j.TransientRetries, &j.CorrectiveRounds, &j.CreatedAt, &j.UpdatedAt)
	if err != nil {
		return domain.Job{}, err
	}
	j.Initiator.WorkspaceID = j.WorkspaceID
	j.EligibleAt = timeVal(eligible)
	j.CreatedAt, j.UpdatedAt = utc(j.CreatedAt), utc(j.UpdatedAt)
	j.Policy = domain.PolicySnapshot{Approval: domain.ApprovalPolicy(policy), GateTimeout: durationNs(gateNs)}
	if j.Gate, err = unmarshalOpt[domain.Gate](gate); err != nil {
		return domain.Job{}, err
	}
	if j.ApprovedPublish, err = unmarshalOpt[domain.GateBinding](approvedPublish); err != nil {
		return domain.Job{}, err
	}
	if j.Cancellation, err = unmarshalOpt[domain.CancellationIntent](cancelled); err != nil {
		return domain.Job{}, err
	}
	return j, nil
}

type jobJSON struct{ gate, approvedPublish, cancellation []byte }

func marshalJob(j domain.Job) (jobJSON, error) {
	var out jobJSON
	var err error
	if out.gate, err = optJSON(j.Gate); err != nil {
		return out, err
	}
	if out.approvedPublish, err = optJSON(j.ApprovedPublish); err != nil {
		return out, err
	}
	out.cancellation, err = optJSON(j.Cancellation)
	return out, err
}

func scanJobEvent(row rowScanner) (domain.JobEvent, error) {
	var ev domain.JobEvent
	var cancel []byte
	var at time.Time
	var kind, decision string
	if err := row.Scan(&ev.JobID, &ev.Seq, &ev.WorkspaceID, &ev.OwnerID, &ev.From, &ev.To, &ev.Reason,
		&ev.ActorUserID, &kind, &decision, &cancel, &at); err != nil {
		return domain.JobEvent{}, err
	}
	ev.GateKind, ev.Decision, ev.At = domain.GateKind(kind), domain.GateDecision(decision), utc(at)
	var err error
	ev.Cancellation, err = unmarshalOpt[domain.CancellationIntent](cancel)
	return ev, err
}

func insertJobEvents(ctx context.Context, q Querier, j domain.Job, events []domain.JobEvent) error {
	for _, ev := range events {
		cancel, err := optJSON(ev.Cancellation)
		if err != nil {
			return err
		}
		_, err = q.Exec(ctx, `INSERT INTO job_events (`+jobEventCols+`)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
			ev.JobID, ev.Seq, ev.WorkspaceID, ev.OwnerID, string(ev.From), string(ev.To), ev.Reason,
			ev.ActorUserID, string(ev.GateKind), string(ev.Decision), cancel, ev.At.UTC())
		if err != nil {
			return workErr("insert job event", err)
		}
	}
	return nil
}

// checkEvents verifies that every event belongs to j.
func checkEvents(j domain.Job, events []domain.JobEvent) error {
	for _, ev := range events {
		if ev.JobID != j.ID || ev.Ownership != j.Ownership {
			return domain.Permanent(domain.KindInvalid, "event_mismatch", "job event does not belong to the job", nil)
		}
	}
	return nil
}

// checkEventChain verifies that events extend a job stored at (state, seq):
// consecutive sequence numbers ending at j.EventSeq, each state change legal
// under the domain state machine, and the chain ending in j.State.
func checkEventChain(state domain.JobState, seq int64, j domain.Job, events []domain.JobEvent) error {
	cur := state
	next := seq
	for _, ev := range events {
		next++
		if ev.Seq != next {
			return errPrecondition("event_sequence", "job events must have consecutive sequence numbers")
		}
		if ev.From != cur {
			return errPrecondition("event_chain", "job event does not continue from the current state")
		}
		if ev.From != ev.To && !domain.CanTransition(ev.From, ev.To) {
			return errPrecondition("illegal_transition", fmt.Sprintf("illegal job transition %s -> %s", ev.From, ev.To))
		}
		cur = ev.To
	}
	if next != j.EventSeq {
		return errPrecondition("event_sequence", "job event sequence does not match the recorded events")
	}
	if cur != j.State {
		return errPrecondition("event_chain", "job state does not match its transition events")
	}
	return nil
}

// CreateJob inserts j and its initial events.
func (s *WorkStore) CreateJob(ctx context.Context, j domain.Job, events ...domain.JobEvent) error {
	if err := checkOwnership(j.Ownership); err != nil {
		return err
	}
	if j.ID.IsZero() || j.RequestID.IsZero() || j.ProjectID.IsZero() || j.Initiator.UserID.IsZero() || !j.State.Valid() || j.Version < 1 {
		return domain.Permanent(domain.KindInvalid, "job_incomplete", "job requires ids, initiator, state and version", nil)
	}
	if err := checkEvents(j, events); err != nil {
		return err
	}
	if err := checkEventChain(domain.JobReceived, 0, j, events); err != nil {
		return err
	}
	js, err := marshalJob(j)
	if err != nil {
		return err
	}
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		q := s.db.Querier(ctx)
		_, err := q.Exec(ctx, `INSERT INTO jobs (id, workspace_id, owner_id, request_id, project_id,
			initiator_user_id, initiator_principal_id, state, version, event_seq, resume_phase, eligible_at,
			hold_reason, failure_code, repository_id, base_ref, base_sha, head_sha, approval_policy,
			gate_timeout_ns, plan_revision, gate, approved_plan_revision, approved_publish, cancellation,
			transient_retries, corrective_rounds, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29)`,
			j.ID, j.WorkspaceID, j.OwnerID, j.RequestID, j.ProjectID, j.Initiator.UserID, j.Initiator.PrincipalID,
			string(j.State), j.Version, j.EventSeq, string(j.ResumePhase), timePtr(j.EligibleAt), j.HoldReason,
			j.FailureCode, j.RepositoryID, j.BaseRef, j.BaseSHA, j.HeadSHA, string(j.Policy.Approval),
			int64(j.Policy.GateTimeout), j.PlanRevision, js.gate, j.ApprovedPlanRevision, js.approvedPublish,
			js.cancellation, j.TransientRetries, j.CorrectiveRounds, j.CreatedAt.UTC(), j.UpdatedAt.UTC())
		if err != nil {
			return workErr("create job", err)
		}
		return insertJobEvents(ctx, q, j, events)
	})
}

// GetJob returns a job in ws.
func (s *WorkStore) GetJob(ctx context.Context, ws domain.WorkspaceID, id domain.JobID) (domain.Job, error) {
	j, err := scanJob(s.db.Querier(ctx).QueryRow(ctx,
		`SELECT `+jobCols+` FROM jobs j WHERE j.workspace_id = $1 AND j.id = $2`, ws, id))
	if err != nil {
		return domain.Job{}, workErr("get job", err)
	}
	return j, nil
}

// JobByRequest returns the job created for a request.
func (s *WorkStore) JobByRequest(ctx context.Context, ws domain.WorkspaceID, req domain.RequestID) (domain.Job, error) {
	j, err := scanJob(s.db.Querier(ctx).QueryRow(ctx,
		`SELECT `+jobCols+` FROM jobs j WHERE j.workspace_id = $1 AND j.request_id = $2`, ws, req))
	if err != nil {
		return domain.Job{}, workErr("job by request", err)
	}
	return j, nil
}

// ListJobs lists jobs in ws, newest first.
func (s *WorkStore) ListJobs(ctx context.Context, ws domain.WorkspaceID, f ports.JobFilter) ([]domain.Job, error) {
	states := make([]string, len(f.States))
	for i, st := range f.States {
		states[i] = string(st)
	}
	rows, err := s.db.Querier(ctx).Query(ctx, `SELECT `+jobCols+` FROM jobs j
		WHERE j.workspace_id = $1
		  AND (cardinality($2::text[]) = 0 OR j.state = ANY($2))
		  AND ($3::uuid IS NULL OR j.project_id = $3)
		ORDER BY j.created_at DESC, j.id DESC LIMIT $4`,
		ws, states, f.ProjectID, clampLimit(f.Limit, defaultJobLimit, maxJobLimit))
	if err != nil {
		return nil, workErr("list jobs", err)
	}
	defer rows.Close()
	var out []domain.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, workErr("scan job", err)
		}
		out = append(out, j)
	}
	return out, workErr("list jobs", rows.Err())
}

// UpdateJob stores j if the stored version equals expectedVersion and
// appends events atomically. The events must form a legal chain of
// transitions from the stored state to j.State. A non-zero fence must hold
// an unexpired lease; otherwise the write fails with domain.ErrConflict
// ("lease_lost").
func (s *WorkStore) UpdateJob(ctx context.Context, j domain.Job, expectedVersion int64, fence domain.Fence, events ...domain.JobEvent) error {
	if err := checkOwnership(j.Ownership); err != nil {
		return err
	}
	if j.ID.IsZero() || !j.State.Valid() {
		return domain.Permanent(domain.KindInvalid, "job_incomplete", "job requires id and a valid state", nil)
	}
	if j.Version <= expectedVersion {
		return domain.Permanent(domain.KindInvalid, "version_not_advanced", "updated job must advance its version", nil)
	}
	if err := checkEvents(j, events); err != nil {
		return err
	}
	js, err := marshalJob(j)
	if err != nil {
		return err
	}
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		q := s.db.Querier(ctx)
		var (
			state   domain.JobState
			version int64
			seq     int64
		)
		err := q.QueryRow(ctx, `SELECT state, version, event_seq FROM jobs
			WHERE workspace_id = $1 AND id = $2 FOR UPDATE`, j.WorkspaceID, j.ID).Scan(&state, &version, &seq)
		if err != nil {
			return workErr("lock job", err)
		}
		if !fence.IsZero() {
			if err := s.requireFence(ctx, q, j.WorkspaceID, fence, fenceTarget{"job", j.ID.String()}); err != nil {
				return err
			}
		}
		if version != expectedVersion {
			return errConflict("version_mismatch", "job was modified concurrently")
		}
		if err := checkEventChain(state, seq, j, events); err != nil {
			return err
		}
		_, err = q.Exec(ctx, `UPDATE jobs SET state=$3, version=$4, event_seq=$5, resume_phase=$6, eligible_at=$7,
			hold_reason=$8, failure_code=$9, base_sha=$10, head_sha=$11, plan_revision=$12, gate=$13,
			approved_plan_revision=$14, approved_publish=$15, cancellation=$16, transient_retries=$17,
			corrective_rounds=$18, updated_at=$19 WHERE workspace_id = $1 AND id = $2`,
			j.WorkspaceID, j.ID, string(j.State), j.Version, j.EventSeq, string(j.ResumePhase), timePtr(j.EligibleAt),
			j.HoldReason, j.FailureCode, j.BaseSHA, j.HeadSHA, j.PlanRevision, js.gate,
			j.ApprovedPlanRevision, js.approvedPublish, js.cancellation, j.TransientRetries,
			j.CorrectiveRounds, j.UpdatedAt.UTC())
		if err != nil {
			return workErr("update job", err)
		}
		return insertJobEvents(ctx, q, j, events)
	})
}

// ListJobEvents returns events with Seq > afterSeq in order.
func (s *WorkStore) ListJobEvents(ctx context.Context, ws domain.WorkspaceID, id domain.JobID, afterSeq int64) ([]domain.JobEvent, error) {
	rows, err := s.db.Querier(ctx).Query(ctx, `SELECT `+jobEventCols+` FROM job_events
		WHERE workspace_id = $1 AND job_id = $2 AND seq > $3 ORDER BY seq`, ws, id, afterSeq)
	if err != nil {
		return nil, workErr("list job events", err)
	}
	defer rows.Close()
	var out []domain.JobEvent
	for rows.Next() {
		ev, err := scanJobEvent(rows)
		if err != nil {
			return nil, workErr("scan job event", err)
		}
		out = append(out, ev)
	}
	return out, workErr("list job events", rows.Err())
}

// NonterminalJobForIssue returns the nonterminal GitHub-sourced job for an
// issue, or domain.ErrNotFound.
func (s *WorkStore) NonterminalJobForIssue(ctx context.Context, ws domain.WorkspaceID, repositoryID int64, issueNumber int) (domain.Job, error) {
	j, err := scanJob(s.db.Querier(ctx).QueryRow(ctx, `SELECT `+jobCols+` FROM jobs j
		JOIN requests r ON r.workspace_id = j.workspace_id AND r.id = j.request_id
		WHERE j.workspace_id = $1 AND r.source = 'github'
		  AND r.issue_repository_id = $2 AND r.issue_number = $3
		  AND j.state NOT IN ('completed', 'rejected', 'failed', 'cancelled')
		ORDER BY j.created_at DESC, j.id DESC LIMIT 1`, ws, repositoryID, issueNumber))
	if err != nil {
		return domain.Job{}, workErr("nonterminal job for issue", err)
	}
	return j, nil
}
