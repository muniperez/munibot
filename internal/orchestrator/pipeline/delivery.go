package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

const issueStatusWakeReason = "issue_status"

func isIssueStatusWake(w ports.Wakeup) bool {
	prefix := "pipeline:" + string(ports.WakeNotify) + ":"
	return strings.HasPrefix(w.UniqueKey, prefix+issueStatusWakeReason+":") ||
		strings.HasPrefix(w.UniqueKey, prefix+"reconciled:") ||
		strings.HasPrefix(w.UniqueKey, prefix+"lease_busy:")
}

func (p *Pipeline) deliveryError(ctx context.Context, j domain.Job, err error) error {
	if domain.CodeOf(err) != "delivery_unconfirmed" {
		return err
	}
	// Match recovery's key so only one pending lookup stream is needed.
	key := string(ports.WakeDeliveryReconcile) + ":" + j.ID.String()
	return p.d.Queue.Enqueue(ctx, wake(j, ports.WakeDeliveryReconcile, key, p.d.Clock.Now().Add(5*time.Second)))
}

func (p *Pipeline) reconcileDeliveries(ctx context.Context, j domain.Job, f domain.Fence) error {
	_, reconcileErr := p.d.Phases.ReconcileDeliveries(ctx, f)
	j, err := p.d.Store.Jobs().GetJob(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		return errors.Join(reconcileErr, err)
	}
	records, err := p.d.Store.Deliveries().ListDeliveries(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		return errors.Join(reconcileErr, err)
	}
	var pendingPublication, waitingPublication, confirmedPush, uncertainPush, hasDraft bool
	var wakeErr error
	for _, d := range records {
		if d.Effect == domain.EffectIssueComment {
			if d.Status == domain.DeliveryPending || (d.Status == domain.DeliveryConfirmed && d.AppliedSeq < j.EventSeq) {
				wakeErr = p.schedule(ctx, j, ports.WakeNotify, issueStatusWakeReason, time.Time{})
			}
			continue
		}
		waitingPublication = waitingPublication || d.Status == domain.DeliveryUncertain
		pendingPublication = pendingPublication || d.Status == domain.DeliveryPending
		confirmedPush = confirmedPush || (d.Effect == domain.EffectPushBranch && d.Status == domain.DeliveryConfirmed)
		uncertainPush = uncertainPush || (d.Effect == domain.EffectPushBranch && d.Status == domain.DeliveryUncertain)
		hasDraft = hasDraft || d.Effect == domain.EffectDraftPR
	}
	mayPublish := pendingPublication || (confirmedPush && !hasDraft)
	if j.State == domain.JobPublishing && j.Cancellation == nil {
		if mayPublish && !waitingPublication {
			wakeErr = errors.Join(wakeErr, p.schedule(ctx, j, ports.WakeJobAdvance, "reconciled", time.Time{}))
		} else if uncertainPush && domain.CodeOf(reconcileErr) == "push_unconfirmed" {
			wakeErr = errors.Join(wakeErr, p.schedule(ctx, j, ports.WakeJobAdvance, "retry_push", p.d.Clock.Now().Add(5*time.Second)))
		}
	}
	// River backs off retryable lookup errors up to its configured attempt
	// limit. Periodic recovery can recreate a discarded wake-up.
	return errors.Join(reconcileErr, wakeErr)
}

// FenceDelivery wraps the delivery adapter passed to validate.Service. Each
// call rechecks the live lease; branch and PR writes also recheck the job's
// publication state and cancellation. The validator still owns the durable
// intent claim and its authorization checks.
func FenceDelivery(jobs ports.JobRepository, downstream ports.GitHubDelivery) ports.GitHubDelivery {
	return fencedDelivery{jobs, downstream}
}

type fencedDelivery struct {
	jobs ports.JobRepository
	next ports.GitHubDelivery
}

func (d fencedDelivery) check(ctx context.Context, writePublication bool) error {
	g, ok := ctx.Value(leaseContextKey{}).(leaseGuard)
	if !ok {
		return domain.Permanent(domain.KindFailedPrecondition, "delivery_fence_required", "delivery requires a pipeline job lease", nil)
	}
	if err := g.renew(ctx); err != nil {
		return err
	}
	if !writePublication {
		return nil
	}
	id, err := domain.ParseID[domain.JobID](g.fence.Key.ID)
	if err != nil {
		return fmt.Errorf("resolve delivery lease: %w", err)
	}
	j, err := d.jobs.GetJob(ctx, g.fence.Key.WorkspaceID, id)
	if err != nil {
		return fmt.Errorf("reload delivery job: %w", err)
	}
	if j.State != domain.JobPublishing || j.CancellationPending() {
		return domain.Permanent(domain.KindFailedPrecondition, "publication_superseded", "publication may not start in the current job state", nil)
	}
	return ctx.Err()
}

func (d fencedDelivery) RemoteBranchSHA(ctx context.Context, repo domain.Repository, branch string) (string, error) {
	if err := d.check(ctx, false); err != nil {
		return "", err
	}
	return d.next.RemoteBranchSHA(ctx, repo, branch)
}

func (d fencedDelivery) PushBranch(ctx context.Context, req ports.PushRequest) error {
	if err := d.check(ctx, true); err != nil {
		return err
	}
	return d.next.PushBranch(ctx, req)
}

func (d fencedDelivery) FindPullRequests(ctx context.Context, repo domain.Repository, head, base, marker string) ([]ports.PullRequest, error) {
	if err := d.check(ctx, false); err != nil {
		return nil, err
	}
	return d.next.FindPullRequests(ctx, repo, head, base, marker)
}

func (d fencedDelivery) CreateDraftPullRequest(ctx context.Context, req ports.DraftPRRequest) (ports.PullRequest, error) {
	if err := d.check(ctx, true); err != nil {
		return ports.PullRequest{}, err
	}
	return d.next.CreateDraftPullRequest(ctx, req)
}

func (d fencedDelivery) FindIssueComments(ctx context.Context, repo domain.Repository, issue int, marker string) ([]ports.IssueComment, error) {
	if err := d.check(ctx, false); err != nil {
		return nil, err
	}
	return d.next.FindIssueComments(ctx, repo, issue, marker)
}

func (d fencedDelivery) CreateIssueComment(ctx context.Context, repo domain.Repository, issue int, body string) (ports.IssueComment, error) {
	if err := d.check(ctx, false); err != nil {
		return ports.IssueComment{}, err
	}
	return d.next.CreateIssueComment(ctx, repo, issue, body)
}

func (d fencedDelivery) UpdateIssueComment(ctx context.Context, repo domain.Repository, comment int64, body string) error {
	if err := d.check(ctx, false); err != nil {
		return err
	}
	return d.next.UpdateIssueComment(ctx, repo, comment, body)
}
