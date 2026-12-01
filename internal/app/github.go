package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v93/github"
	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/domain"
	ghclient "github.com/muniperez/munibot/internal/github/client"
	"github.com/muniperez/munibot/internal/github/delivery"
	"github.com/muniperez/munibot/internal/github/intake"
	"github.com/muniperez/munibot/internal/ports"
)

// readOnlyToken returns a contents:read installation token scoped to repo.
func readOnlyToken(c *ghclient.Client) func(context.Context, domain.Repository) (string, error) {
	return func(ctx context.Context, repo domain.Repository) (string, error) {
		t, err := c.InstallationToken(ctx, ghclient.TokenOptions{
			Repositories: []string{repo.Name},
			Permissions:  &github.InstallationPermissions{Contents: github.Ptr("read")},
		})
		return t.Value, err
	}
}

// lazyDelivery builds delivery.Delivery on first use, once the App's bot
// login has been resolved from the GitHub API.
//
// Upstream gap (#25): config has no bot ID or login for delivery.Options.
type lazyDelivery struct {
	resolve func(context.Context) (ports.GitHubDelivery, error)
	mu      sync.Mutex
	d       ports.GitHubDelivery
}

func (l *lazyDelivery) get(ctx context.Context) (ports.GitHubDelivery, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.d != nil {
		return l.d, nil
	}
	d, err := l.resolve(ctx)
	if err != nil {
		return nil, domain.Transient(domain.KindUnavailable, "github_identity_unavailable", "github app identity is unavailable", err)
	}
	l.d = d
	return d, nil
}

func (l *lazyDelivery) RemoteBranchSHA(ctx context.Context, r domain.Repository, b string) (string, error) {
	d, err := l.get(ctx)
	if err != nil {
		return "", err
	}
	return d.RemoteBranchSHA(ctx, r, b)
}
func (l *lazyDelivery) PushBranch(ctx context.Context, req ports.PushRequest) error {
	d, err := l.get(ctx)
	if err != nil {
		return err
	}
	return d.PushBranch(ctx, req)
}
func (l *lazyDelivery) FindPullRequests(ctx context.Context, r domain.Repository, head, base, marker string) ([]ports.PullRequest, error) {
	d, err := l.get(ctx)
	if err != nil {
		return nil, err
	}
	return d.FindPullRequests(ctx, r, head, base, marker)
}
func (l *lazyDelivery) CreateDraftPullRequest(ctx context.Context, req ports.DraftPRRequest) (ports.PullRequest, error) {
	d, err := l.get(ctx)
	if err != nil {
		return ports.PullRequest{}, err
	}
	return d.CreateDraftPullRequest(ctx, req)
}
func (l *lazyDelivery) FindIssueComments(ctx context.Context, r domain.Repository, n int, marker string) ([]ports.IssueComment, error) {
	d, err := l.get(ctx)
	if err != nil {
		return nil, err
	}
	return d.FindIssueComments(ctx, r, n, marker)
}
func (l *lazyDelivery) CreateIssueComment(ctx context.Context, r domain.Repository, n int, body string) (ports.IssueComment, error) {
	d, err := l.get(ctx)
	if err != nil {
		return ports.IssueComment{}, err
	}
	return d.CreateIssueComment(ctx, r, n, body)
}
func (l *lazyDelivery) UpdateIssueComment(ctx context.Context, r domain.Repository, id int64, body string) error {
	d, err := l.get(ctx)
	if err != nil {
		return err
	}
	return d.UpdateIssueComment(ctx, r, id, body)
}

// GitHubEndpoints overrides GitHub's API and git endpoints (tests and
// GitHub Enterprise). Zero values use github.com.
type GitHubEndpoints struct {
	APIURL    string
	GitURL    string
	Transport http.RoundTripper
	// AllowLocalRemotes permits file-path git remotes (tests only).
	AllowLocalRemotes bool
}

// newGitHubDelivery builds delivery for the configured App. The bot identity
// comes from github.bot_id/bot_login when configured; otherwise it is
// resolved lazily from the App's slug.
func newGitHubDelivery(cfg config.GitHub, key []byte, c *ghclient.Client, repoDir func(domain.Repository) (string, error),
	ep GitHubEndpoints, log *slog.Logger) ports.GitHubDelivery {
	opts := delivery.Options{
		ClientFor: func(inst int64) (delivery.Client, error) {
			if inst != cfg.InstallationID {
				return nil, domain.Permanent(domain.KindPermissionDenied, "github_installation_unknown", "repository installation is not configured", nil)
			}
			return c, nil
		},
		RepoDir: repoDir, GitBaseURL: ep.GitURL, BotID: cfg.BotID, BotLogin: cfg.BotLogin, Logger: log,
	}
	if opts.BotID != 0 || opts.BotLogin != "" {
		if d, err := delivery.New(opts); err == nil {
			return d
		}
	}
	return &lazyDelivery{resolve: func(ctx context.Context) (ports.GitHubDelivery, error) {
		base := ep.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		atr, err := ghinstallation.NewAppsTransport(base, cfg.AppID, key)
		if err != nil {
			return nil, err
		}
		urls := github.WithURLs(nil, nil)
		if ep.APIURL != "" {
			atr.BaseURL = strings.TrimRight(ep.APIURL, "/")
			urls = github.WithURLs(&ep.APIURL, nil)
		}
		gh, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: atr, Timeout: 30 * time.Second}), urls)
		if err != nil {
			return nil, err
		}
		app, _, err := gh.Apps.Get(ctx, "")
		if err != nil {
			return nil, err
		}
		if app.GetSlug() == "" {
			return nil, errors.New("github app has no slug")
		}
		o := opts
		o.BotLogin = app.GetSlug() + "[bot]"
		return delivery.New(o)
	}}
}

// activeJobs lists nonterminal GitHub-label jobs for intake cancellation.
type activeJobs struct {
	store     ports.Store
	workspace domain.WorkspaceID
}

var nonterminalStates = []domain.JobState{
	domain.JobReceived, domain.JobQueued, domain.JobPlanning, domain.JobAwaitingApproval,
	domain.JobRunning, domain.JobValidating, domain.JobPublishing, domain.JobBlocked,
}

func (a activeJobs) ActiveJobs(ctx context.Context, repo domain.Repository) ([]intake.ActiveJob, error) {
	jobs, err := a.store.Jobs().ListJobs(ctx, a.workspace, ports.JobFilter{States: nonterminalStates, Limit: 1000})
	if err != nil {
		return nil, err
	}
	var out []intake.ActiveJob
	for _, j := range jobs {
		if j.RepositoryID != repo.ID {
			continue
		}
		req, err := a.store.Requests().GetRequest(ctx, j.WorkspaceID, j.RequestID)
		if err != nil {
			return nil, err
		}
		if req.Source.Source != domain.SourceGitHub || req.Issue == nil || req.Snapshot == nil {
			continue
		}
		out = append(out, intake.ActiveJob{JobID: j.ID, IssueNumber: req.Issue.Number, LabeledEventID: req.Snapshot.LabeledEventID})
	}
	return out, nil
}

// repoLookup resolves owner/name to the repository's stable numeric ID.
type repoLookup func(ctx context.Context, owner, name string) (int64, error)

// syncProjects creates or updates the configured projects in the workspace
// and returns the intake bindings. The workspace must already be enrolled.
func syncProjects(ctx context.Context, store ports.Store, ids ports.IDGenerator, clock ports.Clock, ws domain.WorkspaceID,
	cfg *config.Config, lookup repoLookup) ([]intake.Binding, error) {
	w, err := store.Workspaces().GetWorkspace(ctx, ws)
	if err != nil {
		return nil, fmt.Errorf("load workspace: %w", err)
	}
	var out []intake.Binding
	for _, p := range cfg.Projects {
		owner, name, ok := strings.Cut(p.Repo, "/")
		if !ok {
			return nil, fmt.Errorf("project %s: invalid repo", p.Name)
		}
		id, err := lookup(ctx, owner, name)
		if err != nil {
			return nil, fmt.Errorf("project %s: resolve repository: %w", p.Name, err)
		}
		policy := p.Policy
		if policy == "" {
			policy = cfg.Policy.Default
		}
		repo := domain.Repository{ID: id, Owner: owner, Name: name, InstallationID: cfg.GitHub.InstallationID}
		now := clock.Now()
		err = store.InTx(ctx, func(ctx context.Context) error {
			cur, err := store.Projects().ProjectByRepository(ctx, ws, id)
			if errors.Is(err, domain.ErrNotFound) {
				cur = domain.Project{
					ID: domain.IDFromUUID[domain.ProjectID](ids.NewUUID()), Ownership: domain.Ownership{WorkspaceID: ws, OwnerID: w.CreatedByUserID},
					Name: p.Name, Repository: repo, BaseRef: p.BaseBranch,
					Policy: domain.PolicySnapshot{Approval: domain.ApprovalPolicy(policy)}, CreatedAt: now, UpdatedAt: now,
				}
				if err := store.Projects().CreateProject(ctx, cur); err != nil {
					return err
				}
			} else if err != nil {
				return err
			} else if cur.Name != p.Name || cur.Repository != repo || cur.BaseRef != p.BaseBranch || string(cur.Policy.Approval) != policy {
				cur.Name, cur.Repository, cur.BaseRef = p.Name, repo, p.BaseBranch
				cur.Policy.Approval, cur.UpdatedAt = domain.ApprovalPolicy(policy), now
				if err := store.Projects().UpdateProject(ctx, cur); err != nil {
					return err
				}
			}
			out = append(out, intake.Binding{WorkspaceID: ws, Repository: repo, ProjectID: cur.ID})
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("project %s: %w", p.Name, err)
		}
	}
	return out, nil
}

func githubRepoLookup(c *github.Client) repoLookup {
	return func(ctx context.Context, owner, name string) (int64, error) {
		r, _, err := c.Repositories.Get(ctx, owner, name)
		if err != nil {
			return 0, err
		}
		if r.GetID() == 0 {
			return 0, errors.New("repository has no id")
		}
		return r.GetID(), nil
	}
}

// retryUntil calls fn until it succeeds or ctx ends, backing off up to max.
func retryUntil(ctx context.Context, log *slog.Logger, what string, max time.Duration, fn func(context.Context) error) error {
	delay := 5 * time.Second
	for {
		err := fn(ctx)
		if err == nil {
			return nil
		}
		log.Warn(what+" failed; retrying", slog.Any("error", err), slog.Duration("retry_in", delay))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, max)
	}
}
