package postgres

import (
	"context"
	"sort"
	"time"

	"github.com/muniperez/munibot/internal/domain"
)

const (
	maxEventSummaryBytes = 2048
	maxEventAttrs        = 32
	maxEventAttrBytes    = 256
	maxEventKindBytes    = 128
	// maxEventAttrsJSON stays well under the table's 16 KiB check on the
	// jsonb text form, which adds a space after each separator.
	maxEventAttrsJSON = 12288
	defaultEventLimit = 100
	maxEventLimit     = 1000
)

const runCols = `id, workspace_id, owner_id, job_id, subtask_id, kind, attempt, version,
	requested_provider, requested_transport, requested_model, requested_account_ref,
	selected_provider, selected_transport, selected_model, selected_account_ref,
	selection_reason, cli_version, session_ref, sandbox_id, worktree_path, branch, checkpoint_sha,
	last_event_seq, status, failure_category, started_at, finished_at`

func scanRun(row rowScanner) (domain.Run, error) {
	var r domain.Run
	var started, finished *time.Time
	err := row.Scan(&r.ID, &r.WorkspaceID, &r.OwnerID, &r.JobID, &r.SubtaskID, &r.Kind, &r.Attempt, &r.Version,
		&r.Requested.Provider, &r.Requested.Transport, &r.Requested.Model, &r.Requested.AccountRef,
		&r.Selected.Provider, &r.Selected.Transport, &r.Selected.Model, &r.Selected.AccountRef,
		&r.SelectionReason, &r.CLIVersion, &r.SessionRef, &r.SandboxID, &r.WorktreePath, &r.Branch,
		&r.CheckpointSHA, &r.LastEventSeq, &r.Status, &r.FailureCategory, &started, &finished)
	if err != nil {
		return domain.Run{}, err
	}
	r.StartedAt, r.FinishedAt = timeVal(started), timeVal(finished)
	return r, nil
}

// CreateRun inserts a run; a duplicate ID returns domain.ErrConflict.
func (s *WorkStore) CreateRun(ctx context.Context, r domain.Run) error {
	if err := checkOwnership(r.Ownership); err != nil {
		return err
	}
	if r.ID.IsZero() || r.Kind == "" || r.Status == "" {
		return domain.Permanent(domain.KindInvalid, "run_incomplete", "run requires id, kind and status", nil)
	}
	_, err := s.db.Querier(ctx).Exec(ctx, `INSERT INTO runs (`+runCols+`) VALUES
		($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28)`,
		r.ID, r.WorkspaceID, r.OwnerID, r.JobID, r.SubtaskID, string(r.Kind), r.Attempt, r.Version,
		r.Requested.Provider, r.Requested.Transport, r.Requested.Model, r.Requested.AccountRef,
		r.Selected.Provider, r.Selected.Transport, r.Selected.Model, r.Selected.AccountRef,
		r.SelectionReason, r.CLIVersion, r.SessionRef, r.SandboxID, r.WorktreePath, r.Branch, r.CheckpointSHA,
		r.LastEventSeq, string(r.Status), r.FailureCategory, timePtr(r.StartedAt), timePtr(r.FinishedAt))
	return workErr("create run", err)
}

// GetRun returns a run in ws.
func (s *WorkStore) GetRun(ctx context.Context, ws domain.WorkspaceID, id domain.RunID) (domain.Run, error) {
	r, err := scanRun(s.db.Querier(ctx).QueryRow(ctx,
		`SELECT `+runCols+` FROM runs WHERE workspace_id = $1 AND id = $2`, ws, id))
	if err != nil {
		return domain.Run{}, workErr("get run", err)
	}
	return r, nil
}

// ListRuns lists a job's runs ordered by ID.
func (s *WorkStore) ListRuns(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) ([]domain.Run, error) {
	rows, err := s.db.Querier(ctx).Query(ctx,
		`SELECT `+runCols+` FROM runs WHERE workspace_id = $1 AND job_id = $2 ORDER BY started_at NULLS LAST, id`, ws, job)
	if err != nil {
		return nil, workErr("list runs", err)
	}
	defer rows.Close()
	var out []domain.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, workErr("scan run", err)
		}
		out = append(out, r)
	}
	return out, workErr("list runs", rows.Err())
}

// UpdateRun is a fenced compare-and-swap write. A terminal run cannot
// change status.
func (s *WorkStore) UpdateRun(ctx context.Context, r domain.Run, expectedVersion int64, fence domain.Fence) error {
	if r.ID.IsZero() {
		return domain.Permanent(domain.KindInvalid, "run_incomplete", "run requires an id", nil)
	}
	if fence.IsZero() {
		return domain.Permanent(domain.KindInvalid, "fence_required", "a lease fence is required", nil)
	}
	if err := advance(r.Version, expectedVersion); err != nil {
		return err
	}
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		q := s.db.Querier(ctx)
		var status domain.RunStatus
		var version int64
		var jobID domain.JobID
		var kind domain.RunKind
		var ownerID domain.UserID
		err := q.QueryRow(ctx, `SELECT status, version, job_id, kind, owner_id FROM runs WHERE workspace_id = $1 AND id = $2 FOR UPDATE`,
			r.WorkspaceID, r.ID).Scan(&status, &version, &jobID, &kind, &ownerID)
		if err != nil {
			return workErr("lock run", err)
		}
		// A run is written under its own lease or its job's lease; a
		// jobless chat run under its owner's conversation lease.
		targets := []fenceTarget{{"run", r.ID.String()}}
		switch {
		case !jobID.IsZero():
			targets = append(targets, fenceTarget{"job", jobID.String()})
		case kind == domain.RunChat:
			targets = append(targets, fenceTarget{"chat", ownerID.String()})
		}
		if err := s.requireFence(ctx, q, r.WorkspaceID, fence, targets...); err != nil {
			return err
		}
		if version != expectedVersion {
			return errConflict("version_mismatch", "run was modified concurrently")
		}
		if status.Terminal() && status != r.Status {
			return errPrecondition("run_terminal", "a finished run cannot change status")
		}
		_, err = q.Exec(ctx, `UPDATE runs SET attempt=$3, version=$4, selected_provider=$5, selected_transport=$6,
			selected_model=$7, selected_account_ref=$8, selection_reason=$9, cli_version=$10, session_ref=$11,
			sandbox_id=$12, worktree_path=$13, branch=$14, checkpoint_sha=$15, last_event_seq=$16, status=$17,
			failure_category=$18, started_at=$19, finished_at=$20 WHERE workspace_id = $1 AND id = $2`,
			r.WorkspaceID, r.ID, r.Attempt, r.Version, r.Selected.Provider, r.Selected.Transport, r.Selected.Model,
			r.Selected.AccountRef, r.SelectionReason, r.CLIVersion, r.SessionRef, r.SandboxID, r.WorktreePath,
			r.Branch, r.CheckpointSHA, r.LastEventSeq, string(r.Status), r.FailureCategory,
			timePtr(r.StartedAt), timePtr(r.FinishedAt))
		return workErr("update run", err)
	})
}

// boundAttributes keeps entries (lowest keys first) that fit within
// maxEventAttrs entries and maxEventAttrsJSON serialized bytes, cleaning and
// truncating keys and values, so a batch can never violate the table checks.
func boundAttributes(in map[string]string) (map[string]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(keys))
	size := 2
	for _, k := range keys {
		if len(out) == maxEventAttrs {
			break
		}
		ck, cv := clean(k, maxEventAttrBytes), clean(in[k], maxEventAttrBytes)
		if ck == "" {
			continue
		}
		if _, dup := out[ck]; dup {
			continue
		}
		b, err := marshalJSON(map[string]string{ck: cv})
		if err != nil {
			return nil, err
		}
		if size+len(b)+1 > maxEventAttrsJSON {
			continue
		}
		size += len(b) + 1
		out[ck] = cv
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// AppendWorkerEvents stores events, ignoring any whose (run, seq) exists.
// Summaries and attributes are truncated to fixed bounds; callers redact
// provider output before appending.
func (s *WorkStore) AppendWorkerEvents(ctx context.Context, events ...domain.WorkerEvent) error {
	for _, ev := range events {
		if err := checkOwnership(ev.Ownership); err != nil {
			return err
		}
		if ev.RunID.IsZero() || clean(ev.Kind, maxEventKindBytes) == "" {
			return domain.Permanent(domain.KindInvalid, "event_incomplete", "worker event requires run and kind", nil)
		}
	}
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		q := s.db.Querier(ctx)
		for _, ev := range events {
			bounded, err := boundAttributes(ev.Attributes)
			if err != nil {
				return err
			}
			attrs, err := attrsJSON(bounded)
			if err != nil {
				return err
			}
			_, err = q.Exec(ctx, `INSERT INTO worker_events (run_id, seq, workspace_id, owner_id, kind,
				provider_event_id, summary, attributes, at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
				ON CONFLICT (run_id, seq) DO NOTHING`,
				ev.RunID, ev.Seq, ev.WorkspaceID, ev.OwnerID, clean(ev.Kind, maxEventKindBytes),
				clean(ev.ProviderEventID, maxEventAttrBytes), clean(ev.Summary, maxEventSummaryBytes), attrs, ev.At.UTC())
			if err != nil {
				return workErr("append worker event", err)
			}
		}
		return nil
	})
}

// ListWorkerEvents returns up to limit events with Seq > afterSeq in order.
func (s *WorkStore) ListWorkerEvents(ctx context.Context, ws domain.WorkspaceID, run domain.RunID, afterSeq int64, limit int) ([]domain.WorkerEvent, error) {
	rows, err := s.db.Querier(ctx).Query(ctx, `SELECT run_id, workspace_id, owner_id, seq, kind, provider_event_id,
		summary, attributes, at FROM worker_events WHERE workspace_id = $1 AND run_id = $2 AND seq > $3
		ORDER BY seq LIMIT $4`, ws, run, afterSeq, clampLimit(limit, defaultEventLimit, maxEventLimit))
	if err != nil {
		return nil, workErr("list worker events", err)
	}
	defer rows.Close()
	var out []domain.WorkerEvent
	for rows.Next() {
		var ev domain.WorkerEvent
		var attrs []byte
		if err := rows.Scan(&ev.RunID, &ev.WorkspaceID, &ev.OwnerID, &ev.Seq, &ev.Kind, &ev.ProviderEventID,
			&ev.Summary, &attrs, &ev.At); err != nil {
			return nil, workErr("scan worker event", err)
		}
		ev.At = utc(ev.At)
		if ev.Attributes, err = attrsFromJSON(attrs); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, workErr("list worker events", rows.Err())
}

// CreateArtifact inserts an artifact reference.
func (s *WorkStore) CreateArtifact(ctx context.Context, a domain.Artifact) error {
	if err := checkOwnership(a.Ownership); err != nil {
		return err
	}
	if a.ID.IsZero() || a.JobID.IsZero() || a.Kind == "" {
		return domain.Permanent(domain.KindInvalid, "artifact_incomplete", "artifact requires id, job and kind", nil)
	}
	attrs, err := attrsJSON(a.Attributes)
	if err != nil {
		return err
	}
	_, err = s.db.Querier(ctx).Exec(ctx, `INSERT INTO artifacts (id, workspace_id, owner_id, job_id, run_id, kind,
		ref, summary, uri, attributes, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		a.ID, a.WorkspaceID, a.OwnerID, a.JobID, a.RunID, string(a.Kind), a.Ref, a.Summary, a.URI, attrs, a.CreatedAt.UTC())
	return workErr("create artifact", err)
}

// ListArtifacts lists a job's artifacts in creation order.
func (s *WorkStore) ListArtifacts(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) ([]domain.Artifact, error) {
	rows, err := s.db.Querier(ctx).Query(ctx, `SELECT id, workspace_id, owner_id, job_id, run_id, kind, ref,
		summary, uri, attributes, created_at FROM artifacts WHERE workspace_id = $1 AND job_id = $2
		ORDER BY created_at, id`, ws, job)
	if err != nil {
		return nil, workErr("list artifacts", err)
	}
	defer rows.Close()
	var out []domain.Artifact
	for rows.Next() {
		var a domain.Artifact
		var attrs []byte
		if err := rows.Scan(&a.ID, &a.WorkspaceID, &a.OwnerID, &a.JobID, &a.RunID, &a.Kind, &a.Ref, &a.Summary,
			&a.URI, &attrs, &a.CreatedAt); err != nil {
			return nil, workErr("scan artifact", err)
		}
		a.CreatedAt = utc(a.CreatedAt)
		if a.Attributes, err = attrsFromJSON(attrs); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, workErr("list artifacts", rows.Err())
}
