package hosts

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// LaunchIntent durably records that a sandbox creation was about to be sent.
// Without it, a create whose response was lost (for example a restart
// between Docker's create and the caller's receipt) is invisible until the
// sandbox is listed.
type LaunchIntent struct {
	ID        uuid.UUID
	Owner     ports.ResourceOwner
	CreatedAt time.Time
}

// LaunchIntents persists launch intents (internal/store/postgres
// LaunchIntentStore). It is optional: without it launch tracking is
// in-process only.
type LaunchIntents interface {
	// RecordLaunch stores the intent before CreateSandbox is called.
	RecordLaunch(context.Context, LaunchIntent) error
	// SettleLaunch removes an intent once its outcome is known; it is
	// idempotent.
	SettleLaunch(ctx context.Context, ws domain.WorkspaceID, id uuid.UUID) error
	// ListLaunches returns the job's unsettled intents.
	ListLaunches(ctx context.Context, ws domain.WorkspaceID, job domain.JobID) ([]LaunchIntent, error)
	// ListChatLaunches returns the unsettled intents of a jobless chat run.
	ListChatLaunches(ctx context.Context, ws domain.WorkspaceID, run domain.RunID) ([]LaunchIntent, error)
}

// beginLaunch registers a sandbox creation in process and, when intents are
// configured, durably first. The returned func ends the launch; pass
// settled=true only when the outcome is known (a sandbox was returned or
// nothing was sent). An ambiguous failure keeps its intent for
// ConfirmStopped to reconcile.
func (h *Hosts) beginLaunch(ctx context.Context, o ports.ResourceOwner) (func(settled bool), error) {
	end := h.launchingKey(ownerKey(o))
	if h.d.Intents == nil {
		return func(bool) { end() }, nil
	}
	in := LaunchIntent{ID: h.d.IDs.NewUUID(), Owner: o, CreatedAt: h.d.Clock.Now()}
	if err := h.d.Intents.RecordLaunch(ctx, in); err != nil {
		end()
		return nil, err
	}
	return func(settled bool) {
		defer end()
		if !settled {
			return
		}
		cctx, cancel := h.cleanupContext(ctx)
		defer cancel()
		if err := h.d.Intents.SettleLaunch(cctx, o.WorkspaceID, in.ID); err != nil {
			h.d.Logger.Warn("launch intent not settled; reconciled at next stop confirmation",
				"job_id", o.JobID.String(), "run_id", o.RunID.String(), "error", err)
		}
	}, nil
}

// ownerKey keys an owner in the launch registry: by job, or by run for a
// jobless chat owner.
func ownerKey(o ports.ResourceOwner) jobKey {
	if o.JobID.IsZero() {
		return chatKey(o)
	}
	return jobKey{ws: o.WorkspaceID, job: o.JobID}
}

// errLaunchUnsettled asks the caller to retry the stop confirmation later.
func errLaunchUnsettled(msg string) error {
	return domain.Transient(domain.KindUnavailable, "launch_unsettled", msg, nil)
}

// reconcileLaunches settles the job's matching intents once they are
// quiescent, and otherwise returns a retryable error so no caller
// finalizes while a sandbox may still appear.
//
// An intent is retained while an in-process launch for its job is
// registered, however old it is. With none registered (including right
// after a restart, when the registry is empty) it is retained until
// LaunchTimeout has passed since the later of its creation and process
// start, because Docker may still complete a create whose response was
// lost. A Docker listing is only a snapshot, so the matching sandboxes are
// listed and stopped again right before deleting, and a launch that began
// meanwhile also yields the retryable error.
func (h *Hosts) reconcileLaunches(ctx context.Context, key jobKey, match func(ports.ResourceOwner) bool) error {
	if h.d.Intents == nil {
		return nil
	}
	defer h.watch(key)()
	ws := key.ws
	var intents []LaunchIntent
	var err error
	if key.job.IsZero() {
		intents, err = h.d.Intents.ListChatLaunches(ctx, ws, key.run)
	} else {
		intents, err = h.d.Intents.ListLaunches(ctx, ws, key.job)
	}
	if err != nil {
		return err
	}
	var settle []LaunchIntent
	for _, in := range intents {
		if match(in.Owner) {
			settle = append(settle, in)
		}
	}
	if len(settle) == 0 {
		return nil
	}
	inflight, begun := h.launchStateKey(key)
	if inflight > 0 {
		return errLaunchUnsettled("a sandbox creation is still in flight")
	}
	now := h.d.Clock.Now()
	for _, in := range settle {
		since := in.CreatedAt
		if h.boot.After(since) {
			since = h.boot
		}
		if now.Sub(since) < h.o.LaunchTimeout {
			return errLaunchUnsettled("a sandbox creation may still complete")
		}
	}
	if err := h.stopAll(ctx, match); err != nil {
		return err
	}
	if after, begunNow := h.launchStateKey(key); after > 0 || begunNow != begun {
		return errLaunchUnsettled("a sandbox creation raced the reconciliation")
	}
	for _, in := range settle {
		if err := h.d.Intents.SettleLaunch(ctx, ws, in.ID); err != nil {
			return err
		}
	}
	return nil
}
