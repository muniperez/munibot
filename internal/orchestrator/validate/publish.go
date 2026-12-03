package validate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

func marker(j domain.Job) string {
	return "<!-- munibot-job:" + j.ID.String() + " -->"
}

func unconfirmed(cause error) error {
	return domain.Transient(domain.KindUnavailable, "delivery_unconfirmed", "remote write is not yet verified", cause)
}

func pushUnconfirmed(cause error) error {
	return domain.Transient(domain.KindUnavailable, "push_unconfirmed", "job branch push is not yet verified", cause)
}

// Publish reconciles the recorded remote effects before issuing writes. A
// cancelled job may reconcile prior intents, but can never issue new writes.
func (s Service) Publish(ctx context.Context, f domain.Fence) (domain.Job, error) {
	return s.publish(ctx, f, false)
}

// ReconcileDeliveries reads GitHub and adopts attributable effects. It never
// creates an intent or writes to GitHub.
func (s Service) ReconcileDeliveries(ctx context.Context, f domain.Fence) (domain.Job, error) {
	j, err := s.publish(ctx, f, true)
	statusErr := s.syncIssueStatus(ctx, f, true)
	// A permanent mismatch for one effect must not cancel the retry of
	// a different effect whose write is still uncertain.
	if domain.IsRetryable(statusErr) && !domain.IsRetryable(err) {
		return j, errors.Join(statusErr, err)
	}
	return j, errors.Join(err, statusErr)
}

func (s Service) publish(ctx context.Context, f domain.Fence, lookupOnly bool) (domain.Job, error) {
	j, err := s.load(ctx, f)
	if err != nil {
		return j, err
	}
	if !lookupOnly && j.State != domain.JobPublishing && j.Cancellation == nil {
		return j, nil
	}
	readOnly := lookupOnly || j.Cancellation != nil
	if lookupOnly {
		records, err := s.Store.Deliveries().ListDeliveries(ctx, j.WorkspaceID, j.ID)
		if err != nil {
			return j, err
		}
		if !slices.ContainsFunc(records, func(d domain.Delivery) bool {
			return d.Effect != domain.EffectIssueComment &&
				(d.Status == domain.DeliveryUncertain || (d.Effect == domain.EffectDraftPR &&
					d.Status == domain.DeliveryConfirmed && j.State == domain.JobPublishing && j.Cancellation == nil))
		}) {
			return j, nil
		}
	}
	if s.Delivery == nil || (!readOnly && (s.Authorizer == nil || s.Refs == nil)) {
		return j, precondition("delivery_unconfigured", "draft delivery requires configured GitHub and authorization adapters")
	}
	p, err := s.project(ctx, j)
	if err != nil {
		return j, err
	}
	req, err := s.Store.Requests().GetRequest(ctx, j.WorkspaceID, j.RequestID)
	if err != nil {
		return j, fmt.Errorf("load authorized source request: %w", err)
	}
	if !readOnly {
		if err := s.publicationAllowed(ctx, j, p, req); err != nil {
			return j, err
		}
	}
	branch := JobBranch(j.ID)
	push, err := s.intent(ctx, j, p, domain.EffectPushBranch, "refs/heads/"+branch, j.HeadSHA, readOnly)
	if readOnly && errors.Is(err, domain.ErrNotFound) {
		return j, nil
	}
	if err != nil {
		return j, err
	}
	if readOnly && !validSHA(j.HeadSHA) {
		return j, precondition("candidate_incomplete", "reconciliation requires a pinned candidate")
	}
	// A confirmed push need not still exist to adopt an attributable PR.
	// The live head is checked again before completing a publishing job.
	if !readOnly || push.Status != domain.DeliveryConfirmed {
		remote, err := s.Delivery.RemoteBranchSHA(ctx, p.Repository, branch)
		if err != nil {
			if push.Status == domain.DeliveryUncertain {
				return j, pushUnconfirmed(err)
			}
			return j, fmt.Errorf("reconcile delivery branch: %w", err)
		}
		// A prior owned head must be recorded, not inferred from the
		// branch name. The adapter also requires a CAS and fast-forward.
		ownedHead := push.Status == domain.DeliveryUncertain && validSHA(push.RemoteID) && remote == push.RemoteID
		switch {
		case remote == j.HeadSHA && push.Status != domain.DeliveryPending:
		case (remote != "" && !ownedHead) || push.Status == domain.DeliveryConfirmed:
			return j, precondition("unexpected_remote_head", "remote job branch does not match the recorded push intent")
		case readOnly && push.Status == domain.DeliveryUncertain:
			return j, pushUnconfirmed(nil)
		case readOnly:
			return j, nil
		default:
			if err := s.claim(ctx, &j, f, &push, p, req); err != nil {
				return j, err
			}
			if err := s.ensureClaimCurrent(ctx, j, f, false); err != nil {
				return j, err
			}
			if err := s.Delivery.PushBranch(ctx, ports.PushRequest{
				Repository: p.Repository, LocalRef: branch, RemoteBranch: branch, SHA: j.HeadSHA, ExpectedRemoteSHA: remote,
			}); err != nil {
				return j, pushUnconfirmed(fmt.Errorf("push job branch: %w", err))
			}
			remote, err = s.Delivery.RemoteBranchSHA(ctx, p.Repository, branch)
			if err != nil {
				return j, pushUnconfirmed(fmt.Errorf("verify pushed job branch: %w", err))
			}
			if remote == "" {
				return j, pushUnconfirmed(nil)
			}
			if remote != j.HeadSHA {
				return j, precondition("unexpected_remote_head", "push did not produce the validated remote SHA")
			}
		}
		if push.Status != domain.DeliveryConfirmed {
			push.RemoteID = remote
			if err := s.updateIntent(ctx, f, &push, domain.DeliveryConfirmed); err != nil {
				return j, err
			}
		}
	}
	base := strings.TrimPrefix(j.BaseRef, "refs/heads/")
	draft, err := s.intent(ctx, j, p, domain.EffectDraftPR, branch+"->"+base, j.HeadSHA, readOnly)
	if readOnly && errors.Is(err, domain.ErrNotFound) {
		return j, nil
	}
	if err != nil {
		return j, err
	}
	pr, found, err := s.findDraft(ctx, j, p, draft, branch, base)
	if err != nil {
		return j, err
	}
	if !found {
		if draft.Status == domain.DeliveryUncertain {
			return j, unconfirmed(nil)
		}
		if readOnly {
			return j, nil
		}
		// Check the target before marking the create uncertain: a failed
		// preflight proves no create was attempted.
		remote, err := s.Delivery.RemoteBranchSHA(ctx, p.Repository, branch)
		if err != nil {
			return j, fmt.Errorf("verify draft head before creation: %w", err)
		}
		if remote != j.HeadSHA {
			return j, precondition("unexpected_remote_head", "remote job branch changed before draft creation")
		}
		if err := s.claim(ctx, &j, f, &draft, p, req); err != nil {
			return j, err
		}
		if err := s.ensureClaimCurrent(ctx, j, f, false); err != nil {
			return j, err
		}
		body := fmt.Sprintf("Validation passed on `%s`: %d configured check(s) and a distinct reviewer session.\n\n%s", j.HeadSHA, len(p.Checks), marker(j))
		if req.Issue != nil && req.Issue.RepositoryID == j.RepositoryID && req.Issue.Number > 0 {
			body = fmt.Sprintf("Refs #%d\n\n%s", req.Issue.Number, body)
		}
		created, err := s.Delivery.CreateDraftPullRequest(ctx, ports.DraftPRRequest{
			Repository: p.Repository, Head: branch, Base: base, Title: "MuniBot job " + j.ID.String(), Body: body, Marker: marker(j),
		})
		if err != nil {
			return j, unconfirmed(fmt.Errorf("create draft pull request: %w", err))
		}
		if created.ID > 0 {
			draft.RemoteID, draft.Number = strconv.FormatInt(created.ID, 10), created.Number
			if err := s.updateIntent(ctx, f, &draft, domain.DeliveryUncertain); err != nil {
				return j, err
			}
		}
		pr, found, err = s.findDraft(ctx, j, p, draft, branch, base)
		if err != nil {
			return j, err
		}
		if !found {
			return j, unconfirmed(nil)
		}
	}
	if draft.Status != domain.DeliveryConfirmed {
		draft.RemoteID, draft.Number, draft.URL = strconv.FormatInt(pr.ID, 10), pr.Number, pr.URL
		if err := s.updateIntent(ctx, f, &draft, domain.DeliveryConfirmed); err != nil {
			return j, err
		}
	}
	if j.Cancellation != nil || j.State != domain.JobPublishing {
		return j, nil
	}
	remote, err := s.Delivery.RemoteBranchSHA(ctx, p.Repository, branch)
	if err != nil {
		return j, fmt.Errorf("verify remote head before completion: %w", err)
	}
	if remote != j.HeadSHA {
		return j, precondition("unexpected_remote_head", "remote head changed before completion")
	}
	err = s.Store.InTx(ctx, func(ctx context.Context) error {
		if err := s.artifact(ctx, j, domain.ArtifactPullRequest, pr.URL, "verified_draft", map[string]string{
			"id": draft.RemoteID, "number": strconv.Itoa(pr.Number), "sha": j.HeadSHA,
		}); err != nil {
			return err
		}
		return s.transition(ctx, &j, f, domain.JobCompleted, "draft_verified")
	})
	if err != nil {
		return j, err
	}
	if s.Logger != nil {
		s.Logger.InfoContext(ctx, "draft delivery verified", "job_id", j.ID.String(), "pull_request_number", pr.Number)
	}
	return j, nil
}

func (s Service) publicationAllowed(ctx context.Context, j domain.Job, p domain.Project, req domain.Request) error {
	if j.State != domain.JobPublishing || j.Cancellation != nil {
		return precondition("publication_not_allowed", "job is not eligible to publish")
	}
	if _, err := s.plan(ctx, j); err != nil {
		return err
	}
	if j.Policy.Approval.RequiresGate(domain.GatePublish) &&
		(j.ApprovedPublish == nil || !j.ApprovedPublish.Matches(domain.GatePublish, j.Candidate())) {
		return precondition("publish_not_approved", "the exact validated candidate requires approval")
	}
	if err := s.authorizeWrite(ctx, j, req); err != nil {
		return err
	}
	if err := s.verifyHead(ctx, p, j); err != nil {
		return err
	}
	artifacts, err := s.Store.Artifacts().ListArtifacts(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		return fmt.Errorf("load validation certificate: %w", err)
	}
	if !slices.ContainsFunc(artifacts, func(a domain.Artifact) bool { return certificate(a, j, p) }) {
		return precondition("validation_required", "draft delivery requires a certificate for this exact candidate and project configuration")
	}
	return nil
}

func (s Service) authorizeWrite(ctx context.Context, j domain.Job, req domain.Request) error {
	if err := s.Authorizer.Authorize(ctx, ports.AuthzRequest{
		UserID: j.Initiator.UserID, WorkspaceID: j.WorkspaceID, Action: domain.ActionPublish,
		TargetType: "job", TargetID: j.ID.String(), Source: req.Source,
	}); err != nil {
		return fmt.Errorf("authorize job GitHub write: %w", err)
	}
	return nil
}

func (s Service) intent(ctx context.Context, j domain.Job, p domain.Project, effect domain.EffectKind, ref, expected string, lookupOnly bool) (d domain.Delivery, err error) {
	target := fmt.Sprintf("%d:%s#%s", p.Repository.ID, p.Repository.FullName(), ref)
	if lookupOnly {
		d, err = s.Store.Deliveries().GetDelivery(ctx, j.WorkspaceID, j.ID, effect)
	} else {
		now := s.clock().Now()
		d, _, err = s.Store.Deliveries().CreateDelivery(ctx, domain.Delivery{
			ID: ports.NewID[domain.DeliveryID](s.ids()), Ownership: j.Ownership, JobID: j.ID, Effect: effect,
			Target: target, ExpectedRevision: expected, Status: domain.DeliveryPending, Version: 1, CreatedAt: now, UpdatedAt: now,
		})
	}
	if err != nil {
		return d, fmt.Errorf("load or persist %s intent: %w", effect, err)
	}
	if d.Target != target || (effect != domain.EffectIssueComment && d.ExpectedRevision != expected) {
		return d, precondition("delivery_intent_mismatch", "delivery intent no longer matches the trusted target and version")
	}
	return d, nil
}

func (s Service) updateIntent(ctx context.Context, f domain.Fence, d *domain.Delivery, state domain.DeliveryStatus) error {
	prior := d.Version
	d.Version++
	d.UpdatedAt = s.clock().Now()
	d.Status = state
	if err := s.Store.Deliveries().UpdateDelivery(ctx, *d, prior, f); err != nil {
		return fmt.Errorf("checkpoint %s intent: %w", d.Effect, err)
	}
	return nil
}

func (s Service) claim(ctx context.Context, j *domain.Job, f domain.Fence, d *domain.Delivery, p domain.Project, req domain.Request) error {
	return s.Store.InTx(ctx, func(ctx context.Context) error {
		fresh, err := s.project(ctx, *j)
		if err != nil {
			return err
		}
		if projectRevision(fresh) != projectRevision(p) {
			return precondition("target_mismatch", "project changed before the effect claim")
		}
		if d.Effect != domain.EffectIssueComment {
			if err := s.publicationAllowed(ctx, *j, fresh, req); err != nil {
				return err
			}
		} else if err := s.authorizeWrite(ctx, *j, req); err != nil {
			return err
		}
		prior := j.Version
		j.Version++
		j.UpdatedAt = s.clock().Now()
		if err := s.update(ctx, *j, prior, f); err != nil {
			return err
		}
		status := domain.DeliveryUncertain
		if d.Effect == domain.EffectIssueComment && d.Status == domain.DeliveryConfirmed {
			status = domain.DeliveryConfirmed
		}
		return s.updateIntent(ctx, f, d, status)
	})
}

func (s Service) findDraft(ctx context.Context, j domain.Job, p domain.Project, d domain.Delivery, branch, base string) (ports.PullRequest, bool, error) {
	prs, err := s.Delivery.FindPullRequests(ctx, p.Repository, branch, base, marker(j))
	if err != nil {
		return ports.PullRequest{}, false, fmt.Errorf("reconcile marked GitHub draft: %w", err)
	}
	if len(prs) == 0 && (d.Status == domain.DeliveryUncertain || (d.Status == domain.DeliveryPending && d.RemoteID == "")) {
		return ports.PullRequest{}, false, nil
	}
	if len(prs) != 1 || d.Status == domain.DeliveryPending {
		return ports.PullRequest{}, false, precondition("draft_identity_mismatch", "no unique attributable GitHub draft was found")
	}
	pr := prs[0]
	if pr.ID <= 0 || pr.Number <= 0 || pr.URL == "" || !pr.Draft || !pr.Open ||
		pr.Head != branch || pr.Base != base || pr.HeadSHA != j.HeadSHA ||
		(d.RemoteID != "" && d.RemoteID != strconv.FormatInt(pr.ID, 10)) || (d.Number > 0 && d.Number != pr.Number) {
		return ports.PullRequest{}, false, precondition("draft_target_mismatch", "existing pull request is not the expected open draft")
	}
	return pr, true, nil
}

func (s Service) ensureClaimCurrent(ctx context.Context, j domain.Job, f domain.Fence, allowCancelled bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fresh, err := s.load(ctx, f)
	if err != nil {
		return err
	}
	if fresh.Version != j.Version || (!allowCancelled && fresh.Cancellation != nil) {
		return precondition("publication_superseded", "the delivery claim has been superseded")
	}
	return nil
}

// SyncIssueStatus maintains one App-authored comment for a GitHub-admitted
// job. Notify/recovery calls it independently of validation and publication.
func (s Service) SyncIssueStatus(ctx context.Context, f domain.Fence) error {
	return s.syncIssueStatus(ctx, f, false)
}

func (s Service) syncIssueStatus(ctx context.Context, f domain.Fence, lookupOnly bool) error {
	j, err := s.load(ctx, f)
	if err != nil {
		return err
	}
	if lookupOnly {
		d, err := s.Store.Deliveries().GetDelivery(ctx, j.WorkspaceID, j.ID, domain.EffectIssueComment)
		if errors.Is(err, domain.ErrNotFound) || (err == nil && d.Status != domain.DeliveryUncertain) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	req, err := s.Store.Requests().GetRequest(ctx, j.WorkspaceID, j.RequestID)
	if err != nil {
		return fmt.Errorf("load status source request: %w", err)
	}
	if req.Source.Source != domain.SourceGitHub {
		return nil
	}
	p, err := s.project(ctx, j)
	if err != nil {
		return err
	}
	if s.Delivery == nil || (!lookupOnly && s.Authorizer == nil) || req.Issue == nil || req.Issue.RepositoryID != j.RepositoryID || req.Issue.Number <= 0 {
		return precondition("issue_status_target_invalid", "status comment requires an authorized GitHub issue target")
	}
	seq := strconv.FormatInt(j.EventSeq, 10)
	d, err := s.intent(ctx, j, p, domain.EffectIssueComment, "issue/"+strconv.Itoa(req.Issue.Number), seq, lookupOnly)
	if err != nil {
		return err
	}
	if d.Status == domain.DeliveryConfirmed && d.AppliedSeq >= j.EventSeq {
		return nil
	}
	comments, err := s.Delivery.FindIssueComments(ctx, p.Repository, req.Issue.Number, marker(j))
	if err != nil {
		return fmt.Errorf("reconcile job issue comment: %w", err)
	}
	if len(comments) == 0 && d.Status == domain.DeliveryUncertain {
		return unconfirmed(nil)
	}
	if len(comments) > 1 || (len(comments) == 0 && (d.Status == domain.DeliveryConfirmed || d.RemoteID != "")) || (len(comments) == 1 &&
		(d.Status == domain.DeliveryPending || comments[0].ID <= 0 || (d.RemoteID != "" && d.RemoteID != strconv.FormatInt(comments[0].ID, 10)))) {
		return precondition("issue_comment_mismatch", "cannot identify one attributable job issue comment")
	}
	if len(comments) == 1 {
		d.RemoteID, d.URL = strconv.FormatInt(comments[0].ID, 10), comments[0].URL
		if lookupOnly {
			// A marker proves the comment's identity, not which projection
			// reached it. Notify can safely edit this exact ID afterwards.
			return s.updateIntent(ctx, f, &d, domain.DeliveryConfirmed)
		}
		d.Status = domain.DeliveryConfirmed
	}
	body := fmt.Sprintf("%s\n\nMuniBot job state: `%s`.", marker(j), j.State)
	if code := j.HoldReason + j.FailureCode; taskKey.MatchString(strings.ReplaceAll(code, "_", "-")) {
		body += "\n\nReason: `" + code + "`."
	}
	pr, err := s.Store.Deliveries().GetDelivery(ctx, j.WorkspaceID, j.ID, domain.EffectDraftPR)
	if err == nil && pr.Status == domain.DeliveryConfirmed && pr.Number > 0 {
		body += fmt.Sprintf("\n\nDraft pull request: #%d.", pr.Number)
	} else if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("load draft for issue comment: %w", err)
	}
	d.ExpectedRevision = seq
	if err := s.claim(ctx, &j, f, &d, p, req); err != nil {
		return err
	}
	if err := s.ensureClaimCurrent(ctx, j, f, true); err != nil {
		return err
	}
	if len(comments) == 0 {
		created, err := s.Delivery.CreateIssueComment(ctx, p.Repository, req.Issue.Number, body)
		if err != nil {
			return unconfirmed(fmt.Errorf("create issue status comment: %w", err))
		}
		if created.ID > 0 {
			d.RemoteID = strconv.FormatInt(created.ID, 10)
			if err := s.updateIntent(ctx, f, &d, domain.DeliveryUncertain); err != nil {
				return err
			}
		}
		comments, err = s.Delivery.FindIssueComments(ctx, p.Repository, req.Issue.Number, marker(j))
		if err != nil {
			return fmt.Errorf("verify created status comment: %w", err)
		}
		if len(comments) != 1 || comments[0].ID <= 0 ||
			(d.RemoteID != "" && d.RemoteID != strconv.FormatInt(comments[0].ID, 10)) {
			return unconfirmed(nil)
		}
	} else if err := s.Delivery.UpdateIssueComment(ctx, p.Repository, comments[0].ID, body); err != nil {
		return fmt.Errorf("update issue status comment: %w", err)
	}
	d.AppliedSeq, d.RemoteID, d.URL = j.EventSeq, strconv.FormatInt(comments[0].ID, 10), comments[0].URL
	return s.updateIntent(ctx, f, &d, domain.DeliveryConfirmed)
}
