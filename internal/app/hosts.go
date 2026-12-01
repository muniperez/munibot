package app

import (
	"context"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/chat"
	"github.com/muniperez/munibot/internal/orchestrator/dispatch"
	"github.com/muniperez/munibot/internal/orchestrator/planner"
	"github.com/muniperez/munibot/internal/orchestrator/validate"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

// Upstream gap (#25): no package implements the planning host, dispatch
// routing, the validation checkout or reviewer host, or the chat router, and
// config has no worker route section. These hosts fail closed with a
// permanent route_not_configured error so jobs hold instead of running on an
// unverified route. Replace each stub when its implementation lands.

func routeNotConfigured(what string) error {
	return domain.Permanent(domain.KindFailedPrecondition, "route_not_configured", what+" route is not configured", nil)
}

type unconfiguredPlanning struct{}

func (unconfiguredPlanning) Route(context.Context, domain.Job, domain.Project) (planner.Route, error) {
	return planner.Route{}, routeNotConfigured("planning")
}

func (unconfiguredPlanning) Plan(context.Context, domain.Fence, planner.Input) (planner.Result, error) {
	return planner.Result{}, routeNotConfigured("planning")
}

type unconfiguredRouting struct{}

func (unconfiguredRouting) Resolve(context.Context, domain.Job, domain.Project, domain.Subtask, domain.WorkerRoute) (dispatch.Route, error) {
	return dispatch.Route{}, routeNotConfigured("work")
}

func (unconfiguredRouting) Bind(context.Context, workers.Selection, ports.Sandbox) (workers.Worker, error) {
	return nil, routeNotConfigured("work")
}

type unconfiguredCheckout struct{}

func (unconfiguredCheckout) Open(context.Context, validate.CheckRun) (ports.Worktree, func(context.Context) error, error) {
	return ports.Worktree{}, nil, routeNotConfigured("check")
}

type unconfiguredReviewer struct{}

func (unconfiguredReviewer) Review(context.Context, validate.ReviewInput) (validate.ReviewOutput, error) {
	return validate.ReviewOutput{}, routeNotConfigured("review")
}

type unconfiguredChat struct{}

func (unconfiguredChat) ChatTarget(context.Context, domain.WorkspaceID) (chat.Target, error) {
	return chat.Target{}, routeNotConfigured("chat")
}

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
