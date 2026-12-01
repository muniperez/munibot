package hosts

import (
	"context"
	"errors"
	"fmt"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/validate"
	"github.com/muniperez/munibot/internal/workers"
)

var _ validate.ReviewerHost = (*Hosts)(nil)

// StartReview implements validate.ReviewerHost. It records a reviewer run
// and reserves its work slot, opens a fresh read-only checkout of the exact
// candidate, and starts the selected worker bound to a dedicated sandbox.
// The host fills req's AttemptID and WorkingDir. The returned release
// closes the session, stops and removes the sandbox and checkout, and
// checkpoints the run; if any step is not confirmed the run stays open for
// recovery and release returns an error.
func (h *Hosts) StartReview(ctx context.Context, run validate.CheckRun, sel workers.Selection, req workers.StartRequest) (workers.Session, func(context.Context) error, error) {
	s := stage{job: run.Job, fence: run.Fence, state: domain.JobValidating, sha: headSHA}
	if run.Project.ID != run.Job.ProjectID || run.Project.WorkspaceID != run.Job.WorkspaceID {
		return nil, nil, precondition("review_target_mismatch", "review project does not belong to the job")
	}
	if req.Provider != sel.Provider || req.Transport != sel.Transport || req.Model != sel.Model ||
		req.CredentialRef != sel.Capabilities.CredentialRef || req.RepositoryRevision != run.Job.HeadSHA ||
		req.WorkspaceID != workers.WorkspaceID(run.Job.WorkspaceID.String()) || req.Policy.Role != workers.RoleManager {
		return nil, nil, precondition("review_request_mismatch", "review request does not match the selection and candidate")
	}
	if sel.Provider == "" || sel.Capabilities.CredentialRef == "" {
		return nil, nil, precondition("review_selection_invalid", "review requires a verified selection")
	}
	if err := h.verify(ctx, s); err != nil {
		return nil, nil, err
	}
	attempt, err := h.nextAttempt(ctx, run.Job, domain.RunReviewer)
	if err != nil {
		return nil, nil, err
	}
	sess := &session{h: h, stage: s, run: h.newRun(run.Job, domain.RunReviewer, attempt, sel), ctx: ctx}
	if err := h.claim(ctx, s, sess.run); err != nil {
		return nil, nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			sess.startErr = fmt.Errorf("reviewer startup panicked: %v", r)
			clean, cancel := h.cleanupContext(ctx)
			defer cancel()
			_ = sess.finalize(clean)
			panic(r)
		}
	}()
	hosted, err := h.startReview(sess, run.Project.Repository, sel, req)
	if err != nil {
		sess.startErr = err
		clean, cancel := h.cleanupContext(ctx)
		defer cancel()
		return nil, nil, errors.Join(err, sess.finalize(clean))
	}
	return hosted, sess.finalize, nil
}

func (h *Hosts) startReview(s *session, repo domain.Repository, sel workers.Selection, req workers.StartRequest) (*hostedSession, error) {
	tree, err := h.checkout(s.ctx, s.stage, repo, s.owner(), "review")
	if err != nil {
		return nil, err
	}
	s.tree, s.treeOwned = tree, true
	if err := s.sandbox(sel); err != nil {
		return nil, err
	}
	req.AttemptID = workers.AttemptID(fmt.Sprintf("%s:review:%d", s.run.JobID, s.run.Attempt))
	req.WorkingDir = tree.Path
	return s.start(sel, req)
}
