package app

import (
	"context"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// unconfiguredDelivery stands in for GitHub delivery when no GitHub App is
// configured.
type unconfiguredDelivery struct{}

func githubOff() error {
	return domain.Permanent(domain.KindFailedPrecondition, "github_not_configured", "github app is not configured", nil)
}

func (unconfiguredDelivery) RemoteBranchSHA(context.Context, domain.Repository, string) (string, error) {
	return "", githubOff()
}
func (unconfiguredDelivery) PushBranch(context.Context, ports.PushRequest) error { return githubOff() }
func (unconfiguredDelivery) FindPullRequests(context.Context, domain.Repository, string, string, string) ([]ports.PullRequest, error) {
	return nil, githubOff()
}
func (unconfiguredDelivery) CreateDraftPullRequest(context.Context, ports.DraftPRRequest) (ports.PullRequest, error) {
	return ports.PullRequest{}, githubOff()
}
func (unconfiguredDelivery) FindIssueComments(context.Context, domain.Repository, int, string) ([]ports.IssueComment, error) {
	return nil, githubOff()
}
func (unconfiguredDelivery) CreateIssueComment(context.Context, domain.Repository, int, string) (ports.IssueComment, error) {
	return ports.IssueComment{}, githubOff()
}
func (unconfiguredDelivery) UpdateIssueComment(context.Context, domain.Repository, int64, string) error {
	return githubOff()
}
