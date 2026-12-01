// Package intake polls bound GitHub repositories for issues that a mapped
// user labeled `munibot` and submits them to the control plane
// (docs/specs/orchestration.md#github-intake).
//
// The poller holds no durable state of its own. Requests, jobs, idempotency
// receipts and denial audits are committed by the control plane, keyed by the
// stable (repository, issue, labeled event) key; replaying a poll is harmless.
// Process-local memory only avoids redundant API reads.
package intake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/go-github/v93/github"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/github/client"
	"github.com/muniperez/munibot/internal/ports"
)

// Defaults.
const (
	DefaultLabel    = "munibot"
	DefaultInterval = 60 * time.Second
	maxBackoff      = 10 * time.Minute
	maxTitleBytes   = 1 << 10
	maxBodyBytes    = 64 << 10
	maxRateWait     = 15 * time.Minute
)

// ControlPlane is the subset of [ports.ControlPlane] intake uses. The control
// plane authenticates and authorizes the label actor and records applied and
// denied receipts.
type ControlPlane interface {
	SubmitWork(ctx context.Context, in ports.SubmitWorkInput) (ports.SubmitWorkResult, error)
	CancelJob(ctx context.Context, in ports.JobActionInput) (ports.JobStatus, error)
}

// ActiveJob is a nonterminal GitHub-triggered job.
type ActiveJob struct {
	IssueNumber    int
	LabeledEventID int64
}

// Jobs lists nonterminal label-triggered jobs for a repository, so the poller
// can inspect issues that are no longer labeled and detect cancellations.
type Jobs interface {
	ActiveJobs(ctx context.Context, repo domain.Repository) ([]ActiveJob, error)
}

// Binding connects one repository to a project. The control plane resolves
// the repository ID (the binding key) to a workspace.
type Binding struct {
	Repository domain.Repository
	ProjectID  domain.ProjectID
}

// Options configures a [Poller].
type Options struct {
	// GitHub is the installation-authenticated API client.
	GitHub *github.Client
	// RateLimit optionally reports the last observed rate-limit state.
	RateLimit    func() client.RateLimit
	ControlPlane ControlPlane
	Jobs         Jobs
	Bindings     []Binding
	Label        string
	Interval     time.Duration
	Logger       *slog.Logger
}

// Poller scans bindings. Scans of one binding never overlap.
type Poller struct {
	o        Options
	log      *slog.Logger
	bindings map[int64]*bindingState
}

type bindingState struct {
	scan sync.Mutex
	// pages caches labeled-issue list pages by request URL for ETag revalidation.
	pages map[string]cachedPage
	// settled holds labeled event IDs whose epoch is definitively decided
	// (accepted, denied, or rejected) in this process.
	settled map[int64]bool
}

type cachedPage struct {
	etag   string
	issues []*github.Issue
	next   int
}

// New validates options and returns a Poller.
func New(o Options) (*Poller, error) {
	if o.GitHub == nil || o.ControlPlane == nil || o.Jobs == nil {
		return nil, errors.New("intake: GitHub client, control plane and jobs are required")
	}
	if len(o.Bindings) == 0 {
		return nil, errors.New("intake: at least one binding is required")
	}
	for _, b := range o.Bindings {
		if b.Repository.ID == 0 || b.Repository.Owner == "" || b.Repository.Name == "" || b.ProjectID.IsZero() {
			return nil, errors.New("intake: binding requires repository ID, owner, name and project")
		}
	}
	if o.Label == "" {
		o.Label = DefaultLabel
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	p := &Poller{o: o, log: log, bindings: map[int64]*bindingState{}}
	for _, b := range o.Bindings {
		p.bindings[b.Repository.ID] = &bindingState{pages: map[string]cachedPage{}, settled: map[int64]bool{}}
	}
	return p, nil
}

// Run scans every binding immediately and then every Interval until ctx ends.
// Errors back off exponentially; rate-limit hints are honored.
func (p *Poller) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for _, b := range p.o.Bindings {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.runBinding(ctx, b)
		}()
	}
	wg.Wait()
	return ctx.Err()
}

func (p *Poller) runBinding(ctx context.Context, b Binding) {
	failures := 0
	for {
		wait := p.o.Interval
		if err := p.Scan(ctx, b); err != nil && ctx.Err() == nil {
			failures++
			wait = max(wait, min(p.o.Interval<<min(failures, 8), maxBackoff))
			if d, ok := client.IsRateLimited(err); ok {
				wait = max(wait, min(d, maxRateWait))
			}
			p.log.Warn("github intake scan failed", "repo", b.Repository.FullName(), "retry_in", wait, "error", err)
		} else {
			failures = 0
		}
		wait = max(wait, p.rateWait())
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// rateWait is how long to pause when the primary rate limit is exhausted.
func (p *Poller) rateWait() time.Duration {
	if p.o.RateLimit == nil {
		return 0
	}
	rl := p.o.RateLimit()
	if !rl.Observed || rl.Remaining > 0 {
		return 0
	}
	return min(max(time.Until(rl.Reset), 0), maxRateWait)
}

// Scan performs one scan of a binding. A failure on one issue does not stop
// the others; the first error (if any) is returned after the scan.
func (p *Poller) Scan(ctx context.Context, b Binding) error {
	st := p.bindings[b.Repository.ID]
	if st == nil {
		return fmt.Errorf("intake: unknown binding for repository %d", b.Repository.ID)
	}
	st.scan.Lock()
	defer st.scan.Unlock()

	if d := p.rateWait(); d > 0 {
		return fmt.Errorf("intake: rate limit exhausted, resets in %s", d.Round(time.Second))
	}
	active, err := p.o.Jobs.ActiveJobs(ctx, b.Repository)
	if err != nil {
		return fmt.Errorf("list active jobs: %w", err)
	}
	activeByIssue := map[int]ActiveJob{}
	for _, a := range active {
		activeByIssue[a.IssueNumber] = a
	}

	labeled, err := p.listLabeled(ctx, b, st)
	if err != nil {
		return fmt.Errorf("list labeled issues: %w", err)
	}
	var firstErr error
	seen := map[int]bool{}
	process := func(is *github.Issue) {
		seen[is.GetNumber()] = true
		if err := p.scanIssue(ctx, b, st, is, activeByIssue); err != nil {
			p.log.Warn("github intake issue skipped", "repo", b.Repository.FullName(), "issue", is.GetNumber(), "error", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	for _, is := range labeled {
		if !is.IsPullRequest() {
			process(is)
		}
	}
	for n := range activeByIssue {
		if seen[n] {
			continue
		}
		is, _, err := p.o.GitHub.Issues.Get(ctx, b.Repository.Owner, b.Repository.Name, n)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("get issue #%d: %w", n, err)
			}
			continue
		}
		if !is.IsPullRequest() {
			process(is)
		}
	}
	return firstErr
}

// listLabeled enumerates all pages of open issues carrying the label, using
// ETags so unchanged pages cost no rate limit.
func (p *Poller) listLabeled(ctx context.Context, b Binding, st *bindingState) ([]*github.Issue, error) {
	var all []*github.Issue
	page := 1
	for page > 0 {
		u := fmt.Sprintf("repos/%s/%s/issues?state=open&per_page=100&page=%d&labels=%s",
			b.Repository.Owner, b.Repository.Name, page, url.QueryEscape(p.o.Label))
		req, err := p.o.GitHub.NewRequest(ctx, "GET", u, nil)
		if err != nil {
			return nil, err
		}
		cached, hasCache := st.pages[u]
		if hasCache {
			req.Header.Set("If-None-Match", cached.etag)
		}
		var issues []*github.Issue
		resp, err := p.o.GitHub.Do(req, &issues)
		switch {
		case resp != nil && resp.StatusCode == 304 && hasCache:
			issues, page = cached.issues, cached.next
		case err != nil:
			return nil, err
		default:
			if etag := resp.Header.Get("ETag"); etag != "" {
				st.pages[u] = cachedPage{etag: etag, issues: issues, next: resp.NextPage}
			} else {
				delete(st.pages, u)
			}
			page = resp.NextPage
		}
		all = append(all, issues...)
	}
	return all, nil
}

func idString(id int64) string { return strconv.FormatInt(id, 10) }

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
