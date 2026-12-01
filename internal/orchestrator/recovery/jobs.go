package recovery

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// maxLeasePages bounds expired-lease cleanup per pass.
const maxLeasePages = 10

// expiredLeases takes over and releases leases whose holders expired, so the
// old holders stay fenced and the scan does not return them again. Jobs whose
// leases expired get their wake-ups restored by [pass.jobs].
func (p *pass) expiredLeases(ctx context.Context) error {
	var errs []error
	for range maxLeasePages {
		page, err := p.r.Scanner.ScanExpiredLeases(ctx, p.r.opts.PageSize)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("scan expired leases: %w", err))...)
		}
		for _, l := range page {
			if l.Key.Kind == leaseJob {
				if id, err := domain.ParseID[domain.JobID](l.Key.ID); err == nil {
					p.touched[jobKey{l.Key.WorkspaceID, id}] = true
				}
			}
			_, release, err := p.leases(ctx, l.OwnerID, l.Key)
			if err != nil && !isConflict(err) {
				errs = append(errs, fmt.Errorf("clear expired %s lease: %w", l.Key.Kind, err))
				continue
			}
			release()
			if err == nil {
				p.r.Logger.Info("expired lease cleared", "workspace", l.Key.WorkspaceID.String(), "kind", l.Key.Kind, "holder", l.Holder)
			}
		}
		if len(page) < p.r.opts.PageSize {
			break
		}
	}
	return errors.Join(errs...)
}

// jobs requeues jobs blocked for run reconciliation whose runs are all
// closed, and restores wake-ups for touched jobs (all jobs at startup).
func (p *pass) jobs(ctx context.Context) error {
	var errs []error
	var after domain.JobID
	for {
		page, err := p.r.Scanner.ScanNonterminalJobs(ctx, after, p.r.opts.PageSize)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("scan nonterminal jobs: %w", err))...)
		}
		var wakes []ports.Wakeup
		for _, j := range page {
			if j.State == domain.JobBlocked && j.HoldReason == ReasonRunReconciliation {
				if err := p.requeueBlocked(ctx, j); err != nil {
					errs = append(errs, fmt.Errorf("requeue job %s: %w", j.ID, err))
				}
				continue
			}
			if !p.startup && !p.touched[jobKey{j.WorkspaceID, j.ID}] {
				continue
			}
			if w, ok := jobWakeup(j); ok {
				wakes = append(wakes, w)
			}
		}
		if err := p.enqueue(ctx, wakes...); err != nil {
			errs = append(errs, err)
		}
		if len(page) < p.r.opts.PageSize {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}

func openRuns(ctx context.Context, s Store, j domain.Job) (bool, error) {
	runs, err := s.Runs().ListRuns(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		return false, fmt.Errorf("list job runs: %w", err)
	}
	for _, r := range runs {
		if !r.Status.Terminal() {
			return true, nil
		}
	}
	return false, nil
}

// requeueBlocked returns a job blocked for run reconciliation to queued
// (resuming running) once every run is closed. With cancellation pending it
// stays blocked and is woken so cancellation completes.
func (p *pass) requeueBlocked(ctx context.Context, scanned domain.Job) error {
	if open, err := openRuns(ctx, p.r.Store, scanned); err != nil || open {
		return err
	}
	key := domain.LeaseKey{WorkspaceID: scanned.WorkspaceID, Kind: leaseJob, ID: scanned.ID.String()}
	held, release, err := p.leases(ctx, scanned.OwnerID, key)
	if isConflict(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("take over job lease: %w", err)
	}
	defer release()
	var requeued bool
	var wakes []ports.Wakeup
	err = p.r.Store.InTx(ctx, func(tx context.Context) error {
		requeued, wakes = false, nil
		j, err := p.r.Store.Jobs().GetJob(tx, scanned.WorkspaceID, scanned.ID)
		if err != nil {
			return err
		}
		if j.State != domain.JobBlocked || j.HoldReason != ReasonRunReconciliation {
			return nil
		}
		if open, err := openRuns(tx, p.r.Store, j); err != nil || open {
			return err
		}
		if !j.CancellationPending() {
			prev, now := j.Version, p.r.Clock.Now()
			ev, err := j.Requeue(domain.JobRunning, now, now, reasonRequeued, domain.UserID{})
			if err != nil {
				return err
			}
			if err := p.r.Store.Jobs().UpdateJob(tx, j, prev, held[0].Fence(), ev); err != nil {
				return err
			}
			requeued = true
			n := ports.Wakeup{Kind: ports.WakeNotify, WorkspaceID: j.WorkspaceID, OwnerID: j.OwnerID, TargetID: j.ID.String()}
			n.UniqueKey = string(n.Kind) + ":" + j.ID.String() + ":" + strconv.FormatInt(j.EventSeq, 10)
			wakes = append(wakes, n)
		}
		if w, ok := jobWakeup(j); ok {
			wakes = append(wakes, w)
		}
		return p.r.Queue.Enqueue(tx, wakes...)
	})
	if err != nil {
		return err
	}
	p.rep.WakeupsRestored += len(wakes)
	if requeued {
		p.rep.JobsRequeued++
		p.r.Logger.Info("job requeued after run reconciliation", "workspace", scanned.WorkspaceID.String(), "job", scanned.ID.String())
	}
	return nil
}

// deliveries wakes reconciliation for uncertain external effects (and, at
// startup, pending ones). The wake-up targets the job: deliveries are
// addressed by (job, effect), and the handler reconciles every unconfirmed
// effect of the job.
func (p *pass) deliveries(ctx context.Context) error {
	var errs []error
	var after domain.DeliveryID
	seen := make(map[jobKey]bool)
	for {
		page, err := p.r.Scanner.ScanUnconfirmedDeliveries(ctx, after, p.r.opts.PageSize)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("scan unconfirmed deliveries: %w", err))...)
		}
		var wakes []ports.Wakeup
		for _, d := range page {
			k := jobKey{d.WorkspaceID, d.JobID}
			if seen[k] || (d.Status != domain.DeliveryUncertain && !p.startup) {
				continue
			}
			seen[k] = true
			wakes = append(wakes, ports.Wakeup{
				Kind: ports.WakeDeliveryReconcile, WorkspaceID: d.WorkspaceID, OwnerID: d.OwnerID,
				TargetID: d.JobID.String(), UniqueKey: string(ports.WakeDeliveryReconcile) + ":" + d.JobID.String(),
			})
		}
		if err := p.enqueue(ctx, wakes...); err != nil {
			errs = append(errs, err)
		}
		if len(page) < p.r.opts.PageSize {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}
