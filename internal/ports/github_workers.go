package ports

import (
	"context"

	"github.com/muniperez/munibot/internal/domain"
)

// PushRequest pushes one local job ref to the configured repository. It is
// never a force push and never targets the base ref.
type PushRequest struct {
	Repository domain.Repository
	// LocalRef and RemoteBranch name the job branch, e.g. munibot/job/<id>.
	LocalRef     string
	RemoteBranch string
	SHA          string
	// ExpectedRemoteSHA is the remote head expected before the push; ""
	// means the branch must not exist.
	ExpectedRemoteSHA string
}

// PullRequest is a GitHub pull request observed or created by MuniBot.
type PullRequest struct {
	ID      int64
	Number  int
	URL     string
	HeadSHA string
	Head    string
	Base    string
	Draft   bool
	Open    bool
}

// DraftPRRequest opens a draft pull request. Body includes the job marker.
type DraftPRRequest struct {
	Repository domain.Repository
	Head       string
	Base       string
	Title      string
	Body       string
	Marker     string
}

// IssueComment is an App-authored issue comment.
type IssueComment struct {
	ID  int64
	URL string
}

// GitHubDelivery performs GitHub writes for job delivery. Every write is
// reconcilable: callers look up by marker before writing again after an
// uncertain response. It cannot merge, mark ready for review, force-push,
// or write the base ref.
type GitHubDelivery interface {
	// RemoteBranchSHA returns the remote head of branch, or "" if absent.
	RemoteBranchSHA(ctx context.Context, repo domain.Repository, branch string) (string, error)
	PushBranch(ctx context.Context, req PushRequest) error
	// FindPullRequests returns PRs from head to base whose body contains marker.
	FindPullRequests(ctx context.Context, repo domain.Repository, head, base, marker string) ([]PullRequest, error)
	CreateDraftPullRequest(ctx context.Context, req DraftPRRequest) (PullRequest, error)
	// FindIssueComments returns App-authored comments containing marker.
	FindIssueComments(ctx context.Context, repo domain.Repository, issueNumber int, marker string) ([]IssueComment, error)
	CreateIssueComment(ctx context.Context, repo domain.Repository, issueNumber int, body string) (IssueComment, error)
	UpdateIssueComment(ctx context.Context, repo domain.Repository, commentID int64, body string) error
}

// ProviderStatus is the registry's view of one worker provider. Provider
// IDs are the opaque identifiers defined by internal/workers.
type ProviderStatus struct {
	Provider string
	// Ready is true only when the CLI, version, authentication, and a
	// verified transport are all available.
	Ready bool
	// Reason is a safe, actionable reason when not ready.
	Reason string
}

// WorkerRegistry is the control plane's thin read-only view of configured
// workers. Session start, capabilities, and route selection use
// internal/workers directly.
type WorkerRegistry interface {
	Providers(ctx context.Context) ([]ProviderStatus, error)
	// Provider returns one provider's status or domain.ErrNotFound.
	Provider(ctx context.Context, id string) (ProviderStatus, error)
}
