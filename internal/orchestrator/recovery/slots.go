package recovery

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// SlotHolder is one reserved capacity slot.
type SlotHolder struct {
	WorkspaceID domain.WorkspaceID
	Pool        ports.SlotPool
	Holder      domain.RunID
	ReservedAt  time.Time
}

// SlotScanner lists reserved slots across workspaces so recovery can
// reconcile them against runs. It belongs with [ports.RecoveryScanner]
// (privileged, recovery-only).
type SlotScanner interface {
	ScanSlotHolders(ctx context.Context, after domain.RunID, limit int) ([]SlotHolder, error)
}

// slots releases slots whose holders can no longer own a process: the run
// is terminal (its stop was confirmed before it was finalized), or no run
// record exists past SlotGrace (every launcher records its run before it
// starts anything, so a reservation without a run never launched). Slots
// of open runs are left to [pass.recoverRuns].
func (p *pass) slots(ctx context.Context) error {
	if p.r.Slots == nil {
		return nil
	}
	var errs []error
	var after domain.RunID
	now := p.r.Clock.Now()
	for {
		page, err := p.r.Slots.ScanSlotHolders(ctx, after, p.r.opts.PageSize)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("scan slot holders: %w", err))...)
		}
		for _, s := range page {
			run, err := p.r.Store.Runs().GetRun(ctx, s.WorkspaceID, s.Holder)
			switch {
			case isNotFound(err):
				if now.Before(s.ReservedAt.Add(p.r.opts.SlotGrace)) {
					continue
				}
			case err != nil:
				errs = append(errs, fmt.Errorf("slot %s: load run: %w", s.Holder, err))
				continue
			case !run.Status.Terminal():
				continue
			}
			if err := p.r.Store.Capacity().ReleaseSlot(ctx, s.Holder); err != nil {
				errs = append(errs, fmt.Errorf("release leaked slot %s: %w", s.Holder, err))
				continue
			}
			p.rep.SlotsReleased++
			p.r.Logger.Info("leaked slot released", "workspace", s.WorkspaceID.String(), "pool", string(s.Pool), "holder", s.Holder.String())
		}
		if len(page) < p.r.opts.PageSize {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].Holder
	}
}
