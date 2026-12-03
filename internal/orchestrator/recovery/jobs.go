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
// old holders stay fenced and the scan does not return them again. For a
// job lease, the job's wake-up is enqueued in the same transaction as the
// release: if the enqueue fails, recovery's own lease stays until it
// expires and a later pass retries.
func (p *pass) expiredLeases(ctx context.Context) error {
	var errs []error
	for range maxLeasePages {
		page, err := p.r.Scanner.ScanExpiredLeases(ctx, p.r.opts.PageSize)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("scan expired leases: %w", err))...)
		}
		for _, l := range page {
			if err := p.clearExpired(ctx, l); err != nil {
				errs = append(errs, fmt.Errorf("clear expired %s lease: %w", l.Key.Kind, err))
			}
		}
		if len(page) < p.r.opts.PageSize {
			break
		}
	}
	return errors.Join(errs...)
}

func (p *pass) clearExpired(ctx context.Context, expired domain.Lease) error {
	held, err := p.r.Store.Leases().AcquireLease(ctx, expired.Key, expired.OwnerID, p.r.opts.Holder, p.r.opts.LeaseTTL)
	if isConflict(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var wakes []ports.Wakeup
	err = p.r.Store.InTx(ctx, func(tx context.Context) error {
		wakes = nil
		if expired.Key.Kind == leaseJob {
			id, err := domain.ParseID[domain.JobID](expired.Key.ID)
			if err != nil {
				return fmt.Errorf("parse job lease id: %w", err)
			}
			j, err := p.r.Store.Jobs().GetJob(tx, expired.Key.WorkspaceID, id)
			switch {
			case isNotFound(err):
			case err != nil:
				return err
			default:
				if w, ok := jobWakeup(j); ok {
					wakes = append(wakes, w)
					if err := p.r.Queue.Enqueue(tx, w); err != nil {
						return fmt.Errorf("enqueue job wake-up: %w", err)
					}
				}
			}
		}
		return p.r.Store.Leases().ReleaseLease(tx, held.Key, held.Token)
	})
	if err != nil {
		return err
	}
	p.rep.WakeupsRestored += len(wakes)
	p.r.Logger.Info("expired lease cleared", "workspace", expired.Key.WorkspaceID.String(), "kind", expired.Key.Kind, "holder", expired.Holder)
	return nil
}

// jobs requeues jobs blocked for run reconciliation whose runs are all
// closed and, when restore is set, restores every job's wake-up. It reports
// whether the restore completed.
func (p *pass) jobs(ctx context.Context, restore bool) (bool, error) {
	var errs []error
	complete := true
	var after domain.JobID
	for {
		page, err := p.r.Scanner.ScanNonterminalJobs(ctx, after, p.r.opts.PageSize)
		if err != nil {
			return false, errors.Join(append(errs, fmt.Errorf("scan nonterminal jobs: %w", err))...)
		}
		var wakes []ports.Wakeup
		for _, j := range page {
			if j.State == domain.JobBlocked && j.HoldReason == ReasonRunReconciliation {
				if err := p.requeueBlocked(ctx, j); err != nil {
					errs = append(errs, fmt.Errorf("requeue job %s: %w", j.ID, err))
				}
				continue
			}
			if !restore {
				continue
			}
			if w, ok := jobWakeup(j); ok {
				wakes = append(wakes, w)
			}
		}
		if err := p.enqueue(ctx, wakes...); err != nil {
			complete = false
			errs = append(errs, err)
		}
		if len(page) < p.r.opts.PageSize {
			return complete, errors.Join(errs...)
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
		j, err := p.r.Store.Jobs().GetJob(tx, scanned.WorkspaceID, scanned.ID)
		if err != nil {
			return err
		}
		wakes, requeued, err = p.requeueInTx(tx, j, held[0].Fence())
		return err
	})
	if err != nil {
		return err
	}
	p.rep.WakeupsRestored += len(wakes)
	if requeued {
		p.rep.JobsRequeued++
	}
	return nil
}

// requeueInTx requeues j (read in tx) if it is still blocked for run
// reconciliation and has no open runs, enqueuing its wake-ups in tx.
func (p *pass) requeueInTx(tx context.Context, j domain.Job, fence domain.Fence) ([]ports.Wakeup, bool, error) {
	if j.State != domain.JobBlocked || j.HoldReason != ReasonRunReconciliation {
		return nil, false, nil
	}
	if open, err := openRuns(tx, p.r.Store, j); err != nil || open {
		return nil, false, err
	}
	var wakes []ports.Wakeup
	requeued := false
	if !j.CancellationPending() {
		prev, now := j.Version, p.r.Clock.Now()
		ev, err := j.Requeue(domain.JobRunning, now, now, reasonRequeued, domain.UserID{})
		if err != nil {
			return nil, false, err
		}
		if err := p.r.Store.Jobs().UpdateJob(tx, j, prev, fence, ev); err != nil {
			return nil, false, err
		}
		requeued = true
		n := ports.Wakeup{Kind: ports.WakeNotify, WorkspaceID: j.WorkspaceID, OwnerID: j.OwnerID, TargetID: j.ID.String()}
		n.UniqueKey = string(n.Kind) + ":" + j.ID.String() + ":" + strconv.FormatInt(j.EventSeq, 10)
		wakes = append(wakes, n)
		p.r.Logger.Info("job requeued after run reconciliation", "workspace", j.WorkspaceID.String(), "job", j.ID.String())
	}
	if w, ok := jobWakeup(j); ok {
		wakes = append(wakes, w)
	}
	if err := p.r.Queue.Enqueue(tx, wakes...); err != nil {
		return nil, false, err
	}
	return wakes, requeued, nil
}

// deliveries wakes reconciliation for unconfirmed external effects. Recovery
// never writes delivery records: a pending intent proves the effect was not
// initiated (the writer claims pending → uncertain under its fence before
// the external call), while an uncertain one may have been applied, so its
// handler must only look the effect up by marker or branch and must not
// write again unless the lookup proves non-execution or the write is
// idempotent. An empty lookup is not such proof; the effect stays uncertain
// and is looked up again on the next pass.
//
// Uncertain deliveries are woken on every pass and pending ones when
// restoring. The wake-up targets the job: deliveries are addressed by (job,
// effect), and the handler reconciles every unconfirmed effect of the job.
func (p *pass) deliveries(ctx context.Context, restore bool) (bool, error) {
	var errs []error
	complete := true
	var after domain.DeliveryID
	seen := make(map[jobKey]bool)
	for {
		page, err := p.r.Scanner.ScanUnconfirmedDeliveries(ctx, after, p.r.opts.PageSize)
		if err != nil {
			return false, errors.Join(append(errs, fmt.Errorf("scan unconfirmed deliveries: %w", err))...)
		}
		var wakes []ports.Wakeup
		for _, d := range page {
			k := jobKey{d.WorkspaceID, d.JobID}
			if seen[k] || (d.Status != domain.DeliveryUncertain && !restore) {
				continue
			}
			seen[k] = true
			wakes = append(wakes, ports.Wakeup{
				Kind: ports.WakeDeliveryReconcile, WorkspaceID: d.WorkspaceID, OwnerID: d.OwnerID,
				TargetID: d.JobID.String(), UniqueKey: string(ports.WakeDeliveryReconcile) + ":" + d.JobID.String(),
			})
		}
		if err := p.enqueue(ctx, wakes...); err != nil {
			complete = false
			errs = append(errs, err)
		}
		if len(page) < p.r.opts.PageSize {
			return complete, errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}
