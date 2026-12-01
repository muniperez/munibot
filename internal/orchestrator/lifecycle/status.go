package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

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

const snapshotPrefix = "snapshot:v1:"

// snapshot is the original status stored on a receipt's Code (the domain
// receipt has no dedicated field), so replay never mixes in live job fields.
type snapshot struct {
	Version             int64           `json:"v"`
	Seq                 int64           `json:"seq"`
	State               domain.JobState `json:"state"`
	Reason              string          `json:"reason,omitempty"`
	NextStep            string          `json:"next,omitempty"`
	CancellationPending bool            `json:"cancelling,omitempty"`
}

func encodeSnapshot(st ports.JobStatus) string {
	b, err := json.Marshal(snapshot{st.Version, st.Seq, st.State, st.Reason, st.NextStep, st.CancellationPending})
	if err != nil {
		return ""
	}
	return snapshotPrefix + string(b)
}

// replayJob answers a replayed gate, cancel, or retry event with the status
// recorded when it committed. The gate and its token are never replayed.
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
	var snap snapshot
	raw, ok := strings.CutPrefix(rec.Code, snapshotPrefix)
	if !ok || json.Unmarshal([]byte(raw), &snap) != nil {
		return ports.JobStatus{}, domain.Permanent(domain.KindInternal, "receipt_snapshot_missing", "receipt has no status snapshot", nil)
	}
	return ports.JobStatus{
		JobID: id, WorkspaceID: ws, Version: snap.Version, Seq: snap.Seq, State: snap.State,
		Reason: snap.Reason, NextStep: snap.NextStep, CancellationPending: snap.CancellationPending,
	}, nil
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
