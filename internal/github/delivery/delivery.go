// Package delivery implements ports.GitHubDelivery: branch push, draft pull
// requests, and one status comment per job. It never merges, marks a PR ready
// for review, force-pushes, or writes the base ref. Every write is
// reconcilable by marker so callers can retry after uncertain responses.
package delivery

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/google/go-github/v93/github"

	"github.com/muniperez/munibot/internal/domain"
	ghclient "github.com/muniperez/munibot/internal/github/client"
	"github.com/muniperez/munibot/internal/ports"
)

// JobBranchPrefix is the only branch namespace MuniBot may push to.
const JobBranchPrefix = "munibot/job/"

// ErrForbiddenBranch is returned for pushes outside JobBranchPrefix.
var ErrForbiddenBranch = errors.New("delivery: branch outside munibot/job/")

// ErrRemoteMismatch means the remote head differs from the expected SHA.
var ErrRemoteMismatch = errors.New("delivery: remote branch head does not match expectation")

// Client is the subset of the GitHub App client used here.
type Client interface {
	GitHub() *github.Client
	InstallationToken(ctx context.Context, o ghclient.TokenOptions) (ghclient.Token, error)
}

// Options configures a Delivery.
type Options struct {
	// ClientFor returns the client for a repository's installation.
	ClientFor func(installationID int64) (Client, error)
	// RepoDir returns the local git directory holding the job branch.
	RepoDir func(repo domain.Repository) (string, error)
	// GitBaseURL is the git remote base, default https://github.com. The
	// remote is <base>/<owner>/<name>.git.
	GitBaseURL string
	// BotID and BotLogin identify the configured App's bot user. At least one
	// is required; every set field must match for MuniBot to adopt a comment
	// or pull request as its own.
	BotID    int64
	BotLogin string
	Logger   *slog.Logger
}

// Delivery is the GitHub-backed ports.GitHubDelivery.
type Delivery struct {
	o   Options
	log *slog.Logger
}

var _ ports.GitHubDelivery = (*Delivery)(nil)

// New validates opts and returns a Delivery.
func New(o Options) (*Delivery, error) {
	if o.ClientFor == nil || o.RepoDir == nil {
		return nil, errors.New("delivery: ClientFor and RepoDir are required")
	}
	if o.BotID == 0 && o.BotLogin == "" {
		return nil, errors.New("delivery: BotID or BotLogin is required")
	}
	if o.GitBaseURL == "" {
		o.GitBaseURL = "https://github.com"
	}
	l := o.Logger
	if l == nil {
		l = slog.Default()
	}
	return &Delivery{o: o, log: l}, nil
}

func (d *Delivery) api(repo domain.Repository) (Client, *github.Client, error) {
	if repo.Owner == "" || repo.Name == "" {
		return nil, nil, errors.New("delivery: repository owner and name are required")
	}
	c, err := d.o.ClientFor(repo.InstallationID)
	if err != nil {
		return nil, nil, fmt.Errorf("delivery: client for installation: %w", err)
	}
	return c, c.GitHub(), nil
}

// RemoteBranchSHA implements ports.GitHubDelivery.
func (d *Delivery) RemoteBranchSHA(ctx context.Context, repo domain.Repository, branch string) (string, error) {
	_, gh, err := d.api(repo)
	if err != nil {
		return "", err
	}
	ref, resp, err := gh.Git.GetRef(ctx, repo.Owner, repo.Name, "heads/"+branch)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return "", nil
		}
		return "", fmt.Errorf("delivery: get ref %s: %w", branch, err)
	}
	return ref.GetObject().GetSHA(), nil
}

// PushBranch implements ports.GitHubDelivery. It is a plain (fast-forward
// only) push of SHA to a munibot/job/* branch; a matching remote is a no-op.
func (d *Delivery) PushBranch(ctx context.Context, req ports.PushRequest) error {
	if err := validBranch(req.RemoteBranch); err != nil {
		return err
	}
	if !oidRE.MatchString(req.SHA) {
		return fmt.Errorf("delivery: push SHA must be a full hex object ID")
	}
	if req.ExpectedRemoteSHA != "" && !oidRE.MatchString(req.ExpectedRemoteSHA) {
		return fmt.Errorf("delivery: expected remote SHA must be a full hex object ID")
	}
	repo := req.Repository
	c, _, err := d.api(repo)
	if err != nil {
		return err
	}
	cur, err := d.RemoteBranchSHA(ctx, repo, req.RemoteBranch)
	if err != nil {
		return err
	}
	if cur == req.SHA {
		return nil
	}
	if cur != req.ExpectedRemoteSHA {
		return fmt.Errorf("%w: have %q want %q", ErrRemoteMismatch, cur, req.ExpectedRemoteSHA)
	}
	dir, err := d.o.RepoDir(repo)
	if err != nil {
		return fmt.Errorf("delivery: repo dir: %w", err)
	}
	// The lease below can overwrite non-descendants, so the update must be a
	// fast-forward from the expected head.
	if req.ExpectedRemoteSHA != "" {
		anc := exec.CommandContext(ctx, "git", "-C", dir, "merge-base", "--is-ancestor", req.ExpectedRemoteSHA, req.SHA)
		anc.Env = gitEnv()
		if err := anc.Run(); err != nil {
			return fmt.Errorf("%w: push is not a fast-forward of %s", ErrRemoteMismatch, req.ExpectedRemoteSHA)
		}
	}
	tok, err := c.InstallationToken(ctx, ghclient.TokenOptions{
		Repositories: []string{repo.Name},
		Permissions:  &github.InstallationPermissions{Contents: github.Ptr("write")},
	})
	if err != nil {
		return fmt.Errorf("delivery: mint push token: %w", err)
	}
	remote := strings.TrimRight(d.o.GitBaseURL, "/") + "/" + repo.Owner + "/" + repo.Name + ".git"
	// The credential travels in the environment, never in arguments.
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok.Value))
	ref := "refs/heads/" + req.RemoteBranch
	// The push itself enforces the expected remote head (empty = must not
	// exist), closing the race with the API read above.
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "push", "--no-verify", "--no-follow-tags",
		"--recurse-submodules=no", "--force-with-lease="+ref+":"+req.ExpectedRemoteSHA,
		remote, req.SHA+":"+ref)
	cmd.Env = append(gitEnv(),
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic "+basic,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.ReplaceAll(string(out), tok.Value, "***")
		msg = strings.ReplaceAll(msg, basic, "***")
		return fmt.Errorf("delivery: git push %s: %w: %s", req.RemoteBranch, err, strings.TrimSpace(msg))
	}
	d.log.Info("pushed job branch", "repo", repo.FullName(), "branch", req.RemoteBranch)
	return nil
}

var (
	oidRE    = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	branchRE = regexp.MustCompile(`^munibot/job/[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

func validBranch(b string) error {
	if !branchRE.MatchString(b) || strings.Contains(b, "..") || strings.HasSuffix(b, ".lock") || strings.HasSuffix(b, ".") {
		return fmt.Errorf("%w: %q", ErrForbiddenBranch, b)
	}
	return nil
}

// gitEnv is an allowlisted environment: no inherited GIT_* variables or user
// and system configuration.
func gitEnv() []string {
	env := []string{"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
	for _, k := range []string{"PATH", "TMPDIR", "SSL_CERT_FILE", "SSL_CERT_DIR", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func (d *Delivery) isBot(u *github.User) bool {
	if u == nil {
		return false
	}
	if d.o.BotID != 0 && u.GetID() != d.o.BotID {
		return false
	}
	return d.o.BotLogin == "" || u.GetLogin() == d.o.BotLogin
}

// ownPR reports whether p is a PR authored by the App inside repo itself
// (not a fork), with matching repository IDs when known.
func (d *Delivery) ownPR(p *github.PullRequest, repo domain.Repository) bool {
	if !d.isBot(p.GetUser()) {
		return false
	}
	if repo.ID != 0 && (p.GetBase().GetRepo().GetID() != repo.ID || p.GetHead().GetRepo().GetID() != repo.ID) {
		return false
	}
	return true
}

func toPR(p *github.PullRequest) ports.PullRequest {
	return ports.PullRequest{
		ID: p.GetID(), Number: p.GetNumber(), URL: p.GetHTMLURL(),
		HeadSHA: p.GetHead().GetSHA(), Head: p.GetHead().GetRef(), Base: p.GetBase().GetRef(),
		Draft: p.GetDraft(), Open: p.GetState() == "open",
	}
}

// FindPullRequests implements ports.GitHubDelivery. It scans open and closed
// PRs from head to base in the repository only.
func (d *Delivery) FindPullRequests(ctx context.Context, repo domain.Repository, head, base, marker string) ([]ports.PullRequest, error) {
	_, gh, err := d.api(repo)
	if err != nil {
		return nil, err
	}
	opt := &github.PullRequestListOptions{
		State: "all", Head: repo.Owner + ":" + head, Base: base,
		ListOptions: github.ListOptions{PerPage: 100},
	}
	var out []ports.PullRequest
	for {
		prs, resp, err := gh.PullRequests.List(ctx, repo.Owner, repo.Name, opt)
		if err != nil {
			return nil, fmt.Errorf("delivery: list pull requests: %w", err)
		}
		for _, p := range prs {
			if strings.Contains(p.GetBody(), marker) && d.ownPR(p, repo) {
				out = append(out, toPR(p))
			}
		}
		if resp.NextPage == 0 {
			return out, nil
		}
		opt.Page = resp.NextPage
	}
}

// CreateDraftPullRequest implements ports.GitHubDelivery. It always creates a
// draft and rejects heads outside munibot/job/ or bodies missing the marker.
func (d *Delivery) CreateDraftPullRequest(ctx context.Context, req ports.DraftPRRequest) (ports.PullRequest, error) {
	if err := validBranch(req.Head); err != nil {
		return ports.PullRequest{}, err
	}
	if req.Marker == "" || !strings.Contains(req.Body, req.Marker) {
		return ports.PullRequest{}, errors.New("delivery: pull request body must contain the job marker")
	}
	_, gh, err := d.api(req.Repository)
	if err != nil {
		return ports.PullRequest{}, err
	}
	p, _, err := gh.PullRequests.Create(ctx, req.Repository.Owner, req.Repository.Name, github.CreatePullRequest{
		Title: github.Ptr(req.Title), Head: req.Head, Base: req.Base,
		Body: github.Ptr(req.Body), Draft: github.Ptr(true),
	})
	if err != nil {
		return ports.PullRequest{}, fmt.Errorf("delivery: create draft pull request: %w", err)
	}
	return toPR(p), nil
}

// FindIssueComments implements ports.GitHubDelivery. Only comments authored
// by the configured App's bot identity are returned.
func (d *Delivery) FindIssueComments(ctx context.Context, repo domain.Repository, issueNumber int, marker string) ([]ports.IssueComment, error) {
	_, gh, err := d.api(repo)
	if err != nil {
		return nil, err
	}
	opt := &github.IssueListCommentsOptions{ListOptions: github.ListOptions{PerPage: 100}}
	var out []ports.IssueComment
	for {
		cs, resp, err := gh.Issues.ListComments(ctx, repo.Owner, repo.Name, issueNumber, opt)
		if err != nil {
			return nil, fmt.Errorf("delivery: list comments: %w", err)
		}
		for _, c := range cs {
			if d.isBot(c.GetUser()) && strings.Contains(c.GetBody(), marker) {
				out = append(out, ports.IssueComment{ID: c.GetID(), URL: c.GetHTMLURL()})
			}
		}
		if resp.NextPage == 0 {
			return out, nil
		}
		opt.Page = resp.NextPage
	}
}

// CreateIssueComment implements ports.GitHubDelivery.
func (d *Delivery) CreateIssueComment(ctx context.Context, repo domain.Repository, issueNumber int, body string) (ports.IssueComment, error) {
	_, gh, err := d.api(repo)
	if err != nil {
		return ports.IssueComment{}, err
	}
	c, _, err := gh.Issues.CreateComment(ctx, repo.Owner, repo.Name, issueNumber, github.IssueCommentRequest{Body: sanitizeBody(body)})
	if err != nil {
		return ports.IssueComment{}, fmt.Errorf("delivery: create comment: %w", err)
	}
	return ports.IssueComment{ID: c.GetID(), URL: c.GetHTMLURL()}, nil
}

// UpdateIssueComment implements ports.GitHubDelivery.
func (d *Delivery) UpdateIssueComment(ctx context.Context, repo domain.Repository, commentID int64, body string) error {
	_, gh, err := d.api(repo)
	if err != nil {
		return err
	}
	if _, _, err := gh.Issues.UpdateComment(ctx, repo.Owner, repo.Name, commentID, github.IssueCommentRequest{Body: sanitizeBody(body)}); err != nil {
		return fmt.Errorf("delivery: update comment: %w", err)
	}
	return nil
}
