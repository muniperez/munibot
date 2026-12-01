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
	"net/http"
	"net/url"
	"strconv"
	"strings"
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
	JobID          domain.JobID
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
	// WorkspaceID owns the binding's receipts; it is resolved from trusted
	// configuration, never from GitHub data.
	WorkspaceID domain.WorkspaceID
	Repository  domain.Repository
	ProjectID   domain.ProjectID
}

// Options configures a [Poller].
type Options struct {
	// GitHub is the installation-authenticated API client.
	GitHub *github.Client
	// RateLimit optionally reports the last observed rate-limit state.
	RateLimit    func() client.RateLimit
	ControlPlane ControlPlane
	Jobs         Jobs
	// Receipts durably records denials and rejections the poller decides
	// itself (non-human actors, post-label edits), under the same event key a
	// submission would use.
	Receipts ports.ReceiptRepository
	IDs      ports.IDGenerator
	Clock    ports.Clock
	Bindings []Binding
	Label    string
	Interval time.Duration
	Logger   *slog.Logger
}

// Poller scans bindings. Scans of one binding never overlap.
type Poller struct {
	o        Options
	log      *slog.Logger
	bindings map[int64]*bindingState
}

type bindingState struct {
	scan sync.Mutex
	mu   sync.Mutex
	// throttledUntil is the latest server rate-limit hint; no API reads for
	// the binding happen before it.
	throttledUntil time.Time
	// pages caches labeled-issue list pages by request URL for ETag revalidation.
	pages map[string]cachedPage
	// settled holds labeled event IDs whose epoch is definitively decided
	// (accepted, denied, or rejected) in this process.
	settled map[int64]bool
}

type cachedPage struct {
	etag   string
	issues []*github.Issue
	next   string
}

// New validates options and returns a Poller.
func New(o Options) (*Poller, error) {
	if o.GitHub == nil || o.ControlPlane == nil || o.Jobs == nil || o.Receipts == nil {
		return nil, errors.New("intake: GitHub client, control plane, jobs and receipts are required")
	}
	if len(o.Bindings) == 0 {
		return nil, errors.New("intake: at least one binding is required")
	}
	for _, b := range o.Bindings {
		if b.Repository.ID == 0 || b.Repository.Owner == "" || b.Repository.Name == "" || b.ProjectID.IsZero() || b.WorkspaceID.IsZero() {
			return nil, errors.New("intake: binding requires workspace, repository ID, owner, name and project")
		}
	}
	if o.Label == "" {
		o.Label = DefaultLabel
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.IDs == nil {
		o.IDs = ports.RandomIDs{}
	}
	if o.Clock == nil {
		o.Clock = ports.SystemClock{}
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
			p.log.Warn("github intake scan failed", "repo", b.Repository.FullName(), "retry_in", wait, "error", err)
		} else {
			failures = 0
		}
		wait = max(wait, p.throttleWait(p.bindings[b.Repository.ID]))
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// throttleWait is how long the binding must stay idle: the longest of the
// server hints seen and an exhausted primary rate limit. Hints are never capped.
func (p *Poller) throttleWait(st *bindingState) time.Duration {
	st.mu.Lock()
	until := st.throttledUntil
	st.mu.Unlock()
	if p.o.RateLimit != nil {
		if rl := p.o.RateLimit(); rl.Observed && rl.Remaining <= 0 && rl.Reset.After(until) {
			until = rl.Reset
		}
	}
	return max(time.Until(until), 0)
}

// note records a rate-limit hint carried by err and returns err unchanged.
func (p *Poller) note(st *bindingState, err error) error {
	if d, ok := client.IsRateLimited(err); ok {
		d = max(d, time.Second)
		st.mu.Lock()
		st.throttledUntil = latest(st.throttledUntil, time.Now().Add(d))
		st.mu.Unlock()
	}
	return err
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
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

	if d := p.throttleWait(st); d > 0 {
		return fmt.Errorf("intake: rate limited, idle for %s", d.Round(time.Second))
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
		return fmt.Errorf("list labeled issues: %w", p.note(st, err))
	}
	var firstErr error
	seen := map[int]bool{}
	process := func(is *github.Issue) {
		seen[is.GetNumber()] = true
		if p.throttleWait(st) > 0 {
			return
		}
		if err := p.note(st, p.scanIssue(ctx, b, st, is, activeByIssue)); err != nil {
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
		if p.throttleWait(st) > 0 {
			break
		}
		is, _, err := p.o.GitHub.Issues.Get(ctx, b.Repository.Owner, b.Repository.Name, n)
		if err != nil {
			p.note(st, err)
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

// listLabeled enumerates all pages of open issues carrying the label by
// following the full current Link rel="next" URL (keeping cursors), using
// per-URL ETags so unchanged pages cost no rate limit.
func (p *Poller) listLabeled(ctx context.Context, b Binding, st *bindingState) ([]*github.Issue, error) {
	var all []*github.Issue
	u := fmt.Sprintf("repos/%s/%s/issues?state=open&per_page=100&labels=%s",
		b.Repository.Owner, b.Repository.Name, url.QueryEscape(p.o.Label))
	for pages := 0; u != ""; pages++ {
		if pages >= maxPages {
			return nil, errors.New("too many pages")
		}
		req, err := p.o.GitHub.NewRequest(ctx, "GET", u, nil)
		if err != nil {
			return nil, err
		}
		if err := p.sameOrigin(req.URL); err != nil {
			return nil, err
		}
		key := req.URL.String()
		cached, hasCache := st.pages[key]
		if hasCache {
			req.Header.Set("If-None-Match", cached.etag)
		}
		var issues []*github.Issue
		resp, err := p.o.GitHub.Do(req, &issues)
		switch {
		case resp != nil && resp.StatusCode == http.StatusNotModified && hasCache:
			issues = cached.issues
			next := cached.next
			if l := nextLink(resp.Header); l != "" {
				next = l
			}
			cached.next = next
			st.pages[key] = cached
			u = next
		case err != nil:
			return nil, err
		default:
			next := nextLink(resp.Header)
			if etag := resp.Header.Get("ETag"); etag != "" {
				st.pages[key] = cachedPage{etag: etag, issues: issues, next: next}
			} else {
				delete(st.pages, key)
			}
			u = next
		}
		all = append(all, issues...)
	}
	return all, nil
}

const maxPages = 1000

// sameOrigin refuses to follow Link URLs off the API origin.
func (p *Poller) sameOrigin(u *url.URL) error {
	base, err := url.Parse(p.o.GitHub.BaseURL())
	if err != nil || base.Scheme != u.Scheme || base.Host != u.Host {
		return fmt.Errorf("refusing pagination URL outside API origin: %s", u.Host)
	}
	return nil
}

// nextLink returns the rel="next" URL of a Link header, or "".
func nextLink(h http.Header) string {
	for _, v := range h.Values("Link") {
		for _, part := range strings.Split(v, ",") {
			segs := strings.Split(strings.TrimSpace(part), ";")
			if len(segs) < 2 || !strings.HasPrefix(segs[0], "<") || !strings.HasSuffix(segs[0], ">") {
				continue
			}
			for _, a := range segs[1:] {
				if strings.ReplaceAll(strings.TrimSpace(a), " ", "") == `rel="next"` {
					return strings.Trim(segs[0], "<>")
				}
			}
		}
	}
	return ""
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
