package intake

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/go-github/v93/github"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

var errInconsistent = errors.New("inconsistent issue reads; retrying next scan")

// labelEvent is a timeline `labeled` or `unlabeled` event for the label.
type labelEvent struct {
	ID    int64
	At    time.Time
	Actor *github.User
	// Index is the event's position in GitHub's timeline order.
	Index int
}

// epoch is one label addition and the removal that ended it, if any.
type epoch struct {
	Labeled   labelEvent
	Unlabeled *labelEvent
}

// parseTimeline returns label epochs in timeline order, deduplicated by event
// ID, plus the position of the latest rename event.
// consistent is false when the label events contradict each other (an add
// while already added, or a removal with nothing added).
func parseTimeline(evs []*github.Timeline, label string) (epochs []*epoch, lastRename int, lastRenameAt time.Time, consistent bool) {
	consistent = true
	lastRename = -1
	seen := map[int64]bool{}
	var open *epoch
	for i, ev := range evs {
		id := ev.GetID()
		switch ev.GetEvent() {
		case "renamed":
			lastRename, lastRenameAt = i, ev.GetCreatedAt().Time
		case "labeled", "unlabeled":
			if ev.Label.GetName() != label || id == 0 || seen[id] {
				continue
			}
			seen[id] = true
			le := labelEvent{ID: id, At: ev.GetCreatedAt().Time, Actor: ev.Actor, Index: i}
			switch {
			case ev.GetEvent() == "labeled" && open == nil:
				open = &epoch{Labeled: le}
				epochs = append(epochs, open)
			case ev.GetEvent() == "unlabeled" && open != nil:
				open.Unlabeled = &le
				open = nil
			default:
				consistent = false
			}
		}
	}
	return epochs, lastRename, lastRenameAt, consistent
}

func timelineIDs(evs []*github.Timeline) []int64 {
	ids := make([]int64, len(evs))
	for i, ev := range evs {
		ids[i] = ev.GetID()
	}
	return ids
}

func (p *Poller) scanIssue(ctx context.Context, b Binding, st *bindingState, is *github.Issue, active map[int]ActiveJob) error {
	n := is.GetNumber()
	tl, err := p.listTimeline(ctx, b.Repository.Owner, b.Repository.Name, n)
	if err != nil {
		return err
	}
	epochs, _, _, consistent := parseTimeline(tl, p.o.Label)
	if !consistent {
		return errInconsistent
	}
	job, hasJob := active[n]

	// Cancellations first, even when a newer label was added between polls.
	for _, ep := range epochs {
		if ep.Unlabeled == nil || !hasJob || job.LabeledEventID != ep.Labeled.ID || st.settled[ep.Unlabeled.ID] {
			continue
		}
		if err := p.cancel(ctx, b, is, job, *ep.Unlabeled); err != nil {
			return err
		}
		st.settled[ep.Unlabeled.ID] = true
	}

	if len(epochs) == 0 || epochs[len(epochs)-1].Unlabeled != nil || is.GetState() != "open" {
		return nil
	}
	ep := epochs[len(epochs)-1]
	if st.settled[ep.Labeled.ID] || hasJob {
		// Already decided, or an earlier job must reach a terminal state first.
		return nil
	}
	return p.admit(ctx, b, st, is, tl, ep)
}

func (p *Poller) cancel(ctx context.Context, b Binding, is *github.Issue, job ActiveJob, ev labelEvent) error {
	key := unlabelKey(b.Repository.ID, is.GetNumber(), ev.ID)
	if code := nonHuman(ev.Actor); code != "" {
		return p.deny(ctx, b, is, ev, key, "github.unlabel", code)
	}
	_, err := p.o.ControlPlane.CancelJob(ctx, ports.JobActionInput{
		Inbound: p.inbound(b, ev, key, is),
		JobID:   job.JobID,
		Issue:   issueRef(b, is),
		Reason:  "munibot label removed",
	})
	return p.outcome(b, is, ev, "cancel", err)
}

// nonHuman returns a denial code unless the actor is a human GitHub user.
func nonHuman(u *github.User) string {
	switch {
	case u == nil || u.GetID() == 0:
		return "actor_missing"
	case u.GetType() != "User":
		return "actor_not_human"
	}
	return ""
}

// deny durably records a definitive denial decided by the poller, under the
// event key a submission or cancellation would use so replays see it.
func (p *Poller) deny(ctx context.Context, b Binding, is *github.Issue, ev labelEvent, key, action, code string) error {
	_, _, err := p.o.Receipts.RecordReceipt(ctx, domain.Receipt{
		ID:          ports.NewID[domain.ReceiptID](p.o.IDs),
		WorkspaceID: b.WorkspaceID,
		Source:      domain.SourceRef{Source: domain.SourceGitHub, Key: key, EventID: idString(ev.ID), URL: is.GetHTMLURL()},
		Action:      action,
		Outcome:     domain.ReceiptDenied,
		Code:        code,
		TargetType:  "github_issue",
		TargetID:    idString(is.GetID()),
		CreatedAt:   p.o.Clock.Now(),
	})
	if err != nil {
		return fmt.Errorf("record %s denial for event %d: %w", code, ev.ID, err)
	}
	p.log.Warn("github intake denied", "repo", b.Repository.FullName(), "issue", is.GetNumber(), "event", ev.ID, "action", action, "code", code)
	return nil
}

// outcome classifies a control-plane result: nil and definitive denials are
// settled (the control plane receipted them); anything else is retried.
func (p *Poller) outcome(b Binding, is *github.Issue, ev labelEvent, what string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, domain.ErrPermissionDenied), errors.Is(err, domain.ErrUnauthenticated):
		p.log.Info("github intake denied", "repo", b.Repository.FullName(), "issue", is.GetNumber(), "event", ev.ID, "action", what)
		return nil
	default:
		return fmt.Errorf("%s event %d: %w", what, ev.ID, err)
	}
}

func (p *Poller) admit(ctx context.Context, b Binding, st *bindingState, is *github.Issue, tl []*github.Timeline, ep *epoch) error {
	ev := ep.Labeled
	key := domain.GitHubIntakeKey(b.Repository.ID, is.GetNumber(), ev.ID)
	if code := nonHuman(ev.Actor); code != "" {
		if err := p.deny(ctx, b, is, ev, key, "github.label", code); err != nil {
			return err
		}
		st.settled[ev.ID] = true
		return nil
	}

	// Consistent read: state, timeline, state, timeline must all agree.
	s1, err := p.readIssueState(ctx, b.Repository.Owner, b.Repository.Name, is.GetNumber())
	if err != nil {
		return err
	}
	tl2, err := p.listTimeline(ctx, b.Repository.Owner, b.Repository.Name, is.GetNumber())
	if err != nil {
		return err
	}
	s2, err := p.readIssueState(ctx, b.Repository.Owner, b.Repository.Name, is.GetNumber())
	if err != nil {
		return err
	}
	if !s1.equal(s2) || !slices.Equal(timelineIDs(tl), timelineIDs(tl2)) {
		return errInconsistent
	}
	if s1.RepositoryID != b.Repository.ID || s1.IssueID != is.GetID() {
		return fmt.Errorf("issue #%d identity mismatch: repository %d/issue %d does not match binding", is.GetNumber(), s1.RepositoryID, s1.IssueID)
	}
	if s1.State != "OPEN" || !slices.Contains(s1.Labels, p.o.Label) {
		return errInconsistent
	}

	_, renameIdx, renameAt, _ := parseTimeline(tl, p.o.Label)
	code := ""
	switch {
	case renameIdx > ev.Index:
		code = "title_edited_after_label"
	case s1.LastEditedAt != nil && !s1.LastEditedAt.Before(ev.At):
		// A tie is ambiguous, so it is treated as an edit.
		code = "body_edited_after_label"
	}
	if code != "" {
		if err := p.deny(ctx, b, is, ev, key, "github.label", code); err != nil {
			return err
		}
		st.settled[ev.ID] = true
		return nil
	}

	snap := &domain.IssueSnapshot{
		Title:             truncate(s1.Title, maxTitleBytes),
		Body:              truncate(s1.Body, maxBodyBytes),
		LabeledEventID:    ev.ID,
		LabeledAt:         ev.At,
		LabelActorSubject: idString(ev.Actor.GetID()),
	}
	if renameIdx >= 0 {
		snap.TitleChangedAt = renameAt
	}
	if s1.LastEditedAt != nil {
		snap.BodyEditedAt = *s1.LastEditedAt
	}
	text := snap.Title
	if snap.Body != "" {
		text += "\n\n" + snap.Body
	}
	_, err = p.o.ControlPlane.SubmitWork(ctx, ports.SubmitWorkInput{
		Inbound:   p.inbound(b, ev, key, is),
		ProjectID: b.ProjectID,
		Text:      text,
		Issue:     issueRef(b, is),
		Snapshot:  snap,
	})
	if err := p.outcome(b, is, ev, "submit", err); err != nil {
		return err
	}
	st.settled[ev.ID] = true
	return nil
}

func (p *Poller) inbound(b Binding, ev labelEvent, key string, is *github.Issue) ports.Inbound {
	return ports.Inbound{
		Identity: domain.ExternalIdentity{
			Provider:    domain.ProviderGitHub,
			Subject:     idString(ev.Actor.GetID()),
			LoginName:   ev.Actor.GetLogin(),
			DisplayName: ev.Actor.GetName(),
		},
		Binding: ports.Binding{Source: domain.SourceGitHub, Key: idString(b.Repository.ID)},
		Event: domain.SourceRef{
			Source:  domain.SourceGitHub,
			Key:     key,
			EventID: idString(ev.ID),
			URL:     is.GetHTMLURL(),
		},
	}
}

func issueRef(b Binding, is *github.Issue) *domain.IssueRef {
	return &domain.IssueRef{
		RepositoryID: b.Repository.ID,
		IssueID:      is.GetID(),
		Number:       is.GetNumber(),
		URL:          is.GetHTMLURL(),
	}
}

// unlabelKey is the dedup key for a label-removal cancellation, scoped like
// [domain.GitHubIntakeKey].
func unlabelKey(repositoryID int64, issueNumber int, unlabeledEventID int64) string {
	return fmt.Sprintf("repo/%d/issue/%d/unlabeled/%d", repositoryID, issueNumber, unlabeledEventID)
}
