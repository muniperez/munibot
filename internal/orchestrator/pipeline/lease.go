package pipeline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/sandbox/launchguard"
)

type leaseContextKey struct{}

type leaseGuard struct {
	repo  ports.LeaseRepository
	fence domain.Fence
	ttl   time.Duration
}

func (g leaseGuard) renew(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := g.repo.RenewLease(ctx, g.fence.Key, g.fence.Token, g.ttl); err != nil {
		return fmt.Errorf("renew job lease: %w", err)
	}
	return nil
}

func (p *Pipeline) withLease(ctx context.Context, j domain.Job, kind ports.WakeupKind, fn func(context.Context, domain.Job, domain.Fence) error) error {
	key := domain.LeaseKey{WorkspaceID: j.WorkspaceID, Kind: "job", ID: j.ID.String()}
	repo := p.d.Store.Leases()
	lease, err := repo.AcquireLease(ctx, key, j.OwnerID, p.o.Holder, p.o.LeaseTTL)
	if errors.Is(err, domain.ErrConflict) {
		reason := "lease_busy"
		if kind == ports.WakeNotify {
			// Only issue-status projections need this lease. A lease
			// retry must not turn back into a real event notification.
			reason = issueStatusWakeReason
		}
		return p.schedule(ctx, j, kind, reason, p.d.Clock.Now().Add(p.o.Poll))
	}
	if err != nil {
		return fmt.Errorf("acquire job lease: %w", err)
	}
	guard := leaseGuard{repo: repo, fence: lease.Fence(), ttl: p.o.LeaseTTL}
	ctx = context.WithValue(ctx, leaseContextKey{}, guard)
	leaseCtx, cancel := context.WithCancelCause(launchguard.WithCheck(ctx, guard.renew))
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(p.o.Heartbeat)
		defer t.Stop()
		for {
			select {
			case <-leaseCtx.Done():
				return
			case <-t.C:
				check, stop := context.WithTimeout(leaseCtx, p.o.Heartbeat)
				err := guard.renew(check)
				stop()
				if err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	defer func() {
		cancel(nil)
		<-done
		release, stop := context.WithTimeout(context.WithoutCancel(ctx), p.o.Heartbeat)
		defer stop()
		if err := repo.ReleaseLease(release, key, lease.Token); err != nil {
			p.d.Logger.WarnContext(release, "could not release pipeline job lease", "job_id", j.ID)
		}
	}()
	current, err := p.d.Store.Jobs().GetJob(leaseCtx, j.WorkspaceID, j.ID)
	if err != nil {
		return fmt.Errorf("reload leased job: %w", err)
	}
	return errors.Join(fn(leaseCtx, current, guard.fence), context.Cause(leaseCtx))
}

// Keep lease renewal separate from operation cancellation: the stage must
// return and reconcile its cleanup before the job lease is released.
func (p *Pipeline) watchCancellation(ctx context.Context, j domain.Job) (context.Context, func()) {
	stageCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(p.o.Poll)
		defer t.Stop()
		for {
			select {
			case <-stageCtx.Done():
				return
			case <-t.C:
				fresh, err := p.d.Store.Jobs().GetJob(stageCtx, j.WorkspaceID, j.ID)
				if err != nil || fresh.CancellationPending() || fresh.State != j.State {
					cancel()
					return
				}
			}
		}
	}()
	return stageCtx, func() {
		cancel()
		<-done
	}
}
