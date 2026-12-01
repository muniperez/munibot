package dispatch

import (
	"context"
	"fmt"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/quota"
	"github.com/muniperez/munibot/internal/workers"
)

// QuotaSignals adapts the quota tracker to dispatch. An alternative is never
// started implicitly: the pipeline must authorize and pin an explicit route
// change before returning the task to dispatch.
type QuotaSignals struct {
	Tracker *quota.Tracker
}

func (q QuotaSignals) Hold(ctx context.Context, owner domain.Ownership, route domain.WorkerRoute) (Hold, error) {
	decision, err := q.Tracker.Decide(ctx, quota.Request{
		Ownership: owner, Provider: route.Provider, AccountRef: route.AccountRef, Model: route.Model, Role: "implementer",
	})
	if err != nil {
		return Hold{}, fmt.Errorf("decide worker quota: %w", err)
	}
	switch decision.Action {
	case quota.ActionProceed:
		return Hold{}, nil
	case quota.ActionWait:
		return Hold{Active: true, Until: decision.EligibleAt}, nil
	case quota.ActionBlock, quota.ActionReroute:
		return Hold{Active: true}, nil
	default:
		return Hold{}, configError("unexpected worker quota decision")
	}
}

func (q QuotaSignals) Observe(ctx context.Context, run domain.Run, event workers.Event) error {
	if event.Kind == workers.EventUsage {
		usage := workers.Usage{}
		if event.Usage != nil {
			usage = *event.Usage
		}
		return q.Tracker.RecordUsage(ctx, run.Ownership, run.ID, int64(event.Sequence), quota.Route{
			Provider: run.Selected.Provider, AccountRef: run.Selected.AccountRef, Model: run.Selected.Model,
		}, usage, event.Timestamp)
	}
	signal, ok := quota.SignalFromEvent(event, run.Ownership, run.Selected.Provider, run.Selected.AccountRef, run.JobID)
	if !ok {
		return nil
	}
	signal.Attempt, signal.Role = run.ID, "implementer"
	_, err := q.Tracker.Observe(ctx, signal)
	return err
}

var _ Signals = QuotaSignals{}
