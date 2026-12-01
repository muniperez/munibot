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
}

// beginLaunch registers a sandbox creation in process and, when intents are
// configured, durably first. The returned func ends the launch; pass
// settled=true only when the outcome is known (a sandbox was returned or
// nothing was sent). An ambiguous failure keeps its intent for
// ConfirmStopped to reconcile.
func (h *Hosts) beginLaunch(ctx context.Context, o ports.ResourceOwner) (func(settled bool), error) {
	end := h.launching(o.WorkspaceID, o.JobID)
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
				"job_id", o.JobID.String(), "error", err)
		}
	}, nil
}

// reconcileLaunches settles the job's intents that match. Call it only
// after stopAll succeeded for the same scope with no creation in flight:
// every sandbox a lost response may have created is then listed, stopped,
// and attributed.
func (h *Hosts) reconcileLaunches(ctx context.Context, ws domain.WorkspaceID, job domain.JobID, match func(ports.ResourceOwner) bool) error {
	if h.d.Intents == nil {
		return nil
	}
	intents, err := h.d.Intents.ListLaunches(ctx, ws, job)
	if err != nil {
		return err
	}
	for _, in := range intents {
		if match(in.Owner) {
			if err := h.d.Intents.SettleLaunch(ctx, ws, in.ID); err != nil {
				return err
			}
		}
	}
	return nil
}
