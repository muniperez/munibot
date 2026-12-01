package hosts

import (
	"context"
	"errors"
	"fmt"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/pipeline"
	"github.com/muniperez/munibot/internal/orchestrator/recovery"
	"github.com/muniperez/munibot/internal/ports"
)

var _ pipeline.ConfirmStopped = (*Hosts)(nil).ConfirmStopped

// stopRounds bounds how often a stop pass is repeated to catch sandboxes
// created concurrently with it.
const stopRounds = 3

// ConfirmStopped is the pipeline.ConfirmStopped callback for a
// cancellation-pending job. While holding the job's lease it stops every
// sandbox attributed to the job and, when a Preserver is configured,
// preserves changes in the job's worktrees as evidence. It does not remove
// resources or checkpoint runs; recovery and the owning stages do. It
// returns true only once no attributed sandbox remains running and no
// in-process sandbox creation for the job was in flight during the stop
// pass. Creations that start afterwards are refused by their launch guard,
// because the job's cancellation is already durable.
func (h *Hosts) ConfirmStopped(ctx context.Context, j domain.Job, f domain.Fence) (bool, error) {
	if err := h.checkFence(ctx, j, f); err != nil {
		return false, err
	}
	defer h.watch(jobKey{ws: j.WorkspaceID, job: j.ID})()
	inflight, begun := h.launchState(j.WorkspaceID, j.ID)
	if inflight > 0 {
		return false, nil
	}
	job := func(o ports.ResourceOwner) bool { return o.WorkspaceID == j.WorkspaceID && o.JobID == j.ID }
	if err := h.stopAll(ctx, job); err != nil {
		return false, err
	}
	if inflight, after := h.launchState(j.WorkspaceID, j.ID); inflight > 0 || after != begun {
		// A creation raced the stop pass; its sandbox may not have been
		// listed.
		return false, nil
	}
	if err := h.reconcileLaunches(ctx, jobKey{ws: j.WorkspaceID, job: j.ID}, job); err != nil {
		return false, fmt.Errorf("reconcile launch intents: %w", err)
	}
	if inflight, after := h.launchState(j.WorkspaceID, j.ID); inflight > 0 || after != begun {
		// A creation began and settled while intents were listed.
		return false, nil
	}
	if h.d.Preserver != nil {
		trees, err := h.d.Worktrees.ListWorktrees(ctx)
		if err != nil {
			return false, fmt.Errorf("list job worktrees: %w", err)
		}
		for _, t := range trees {
			if !job(t.Owner) {
				continue
			}
			if _, err := h.d.Preserver.PreserveChanges(ctx, t.Path); err != nil && !errors.Is(err, domain.ErrNotFound) {
				return false, fmt.Errorf("preserve job worktree: %w", err)
			}
		}
	}
	if err := h.checkFence(ctx, j, f); err != nil {
		return false, err
	}
	return true, nil
}

// stopAll stops matching sandboxes until a pass finds none still to stop.
// StopSandbox is idempotent, so a pass that stops nothing new confirms the
// set.
func (h *Hosts) stopAll(ctx context.Context, match func(ports.ResourceOwner) bool) error {
	stopped := map[string]bool{}
	for range stopRounds {
		boxes, err := h.attributed(ctx, match)
		if err != nil {
			return err
		}
		fresh := false
		for _, b := range boxes {
			if err := h.d.Sandboxes.StopSandbox(ctx, b.ID, h.o.StopGrace); err != nil {
				return fmt.Errorf("stop attributed sandbox: %w", err)
			}
			if !stopped[b.ID] {
				stopped[b.ID], fresh = true, true
			}
		}
		if !fresh {
			return nil
		}
	}
	return precondition("stop_unsettled", "attributed sandboxes kept appearing while stopping")
}

// Sessions returns the recovery.SessionStopper for planner, reviewer and
// sandboxed chat runs. Their sessions execute only inside the run's
// sandbox, so confirming the sandbox stop confirms the session stop.
func (h *Hosts) Sessions() recovery.SessionStopper { return sessionStopper{h} }

type sessionStopper struct{ h *Hosts }

func (s sessionStopper) ConfirmStopped(ctx context.Context, run domain.Run) error {
	if run.ID.IsZero() || run.WorkspaceID.IsZero() {
		return domain.Permanent(domain.KindInvalid, "run_invalid", "stop requires an attributed run", nil)
	}
	match := func(o ports.ResourceOwner) bool { return o.WorkspaceID == run.WorkspaceID && o.RunID == run.ID }
	// With durable intents, a launch that settled and deleted its intent
	// during the scan must not read as quiescent: snapshot the registry
	// before the first scan and recheck after the last.
	track := s.h.d.Intents != nil
	key := ownerKey(ports.ResourceOwner{WorkspaceID: run.WorkspaceID, JobID: run.JobID, RunID: run.ID})
	defer s.h.watch(key)()
	startInflight, begun := s.h.launchStateKey(key)
	if run.JobID.IsZero() && startInflight > 0 {
		return errLaunchUnsettled("a chat sandbox creation is in flight")
	}
	if track && startInflight > 0 {
		return errLaunchUnsettled("a sandbox creation is in flight")
	}
	if err := s.h.stopAll(ctx, match); err != nil {
		return err
	}
	if inflight, after := s.h.launchStateKey(key); track && (inflight > 0 || after != begun) {
		return errLaunchUnsettled("a sandbox creation raced the stop")
	}
	if err := s.h.reconcileLaunches(ctx, key, match); err != nil {
		return fmt.Errorf("reconcile launch intents: %w", err)
	}
	if inflight, after := s.h.launchStateKey(key); track && (inflight > 0 || after != begun) {
		return errLaunchUnsettled("a sandbox creation raced the intent reconciliation")
	}
	return nil
}
