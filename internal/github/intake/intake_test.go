package intake

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

var wantJob = domain.IDFromUUID[domain.JobID](uuid.New())

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type fakeGitHub struct {
	mu        sync.Mutex
	timeline  []map[string]any
	pull      bool
	labels    []string
	lastEdit  *time.Time
	title     string
	listCalls int
	list304   int
	getCalls  int
	omitEdit  bool
	repoID    int64
	// pageLink, when set, makes the first list page link to a second page
	// that carries a cursor.
	pageLink bool
	pages    []string
	limitFor int
	reads    int
}

type fakeReceipts struct {
	mu   sync.Mutex
	recs map[string]domain.Receipt
}

func (r *fakeReceipts) RecordReceipt(_ context.Context, rc domain.Receipt) (domain.Receipt, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recs == nil {
		r.recs = map[string]domain.Receipt{}
	}
	if old, ok := r.recs[rc.Source.Key]; ok {
		return old, false, nil
	}
	r.recs[rc.Source.Key] = rc
	return rc, true, nil
}

func (r *fakeReceipts) ReceiptBySource(context.Context, domain.WorkspaceID, domain.Source, string) (domain.Receipt, error) {
	return domain.Receipt{}, domain.ErrNotFound
}

func (f *fakeGitHub) event(id int64, kind string, at time.Time, actor int64, actorType string) map[string]any {
	e := map[string]any{"id": id, "event": kind, "created_at": at.Format(time.RFC3339)}
	if kind == "labeled" || kind == "unlabeled" {
		e["label"] = map[string]any{"name": "munibot"}
	}
	if actor != 0 {
		e["actor"] = map[string]any{"id": actor, "login": "u", "type": actorType}
	}
	return e
}

func (f *fakeGitHub) issue() map[string]any {
	is := map[string]any{"id": 900, "number": 7, "state": "open", "html_url": "https://example.test/o/r/issues/7", "title": f.title}
	if f.pull {
		is["pull_request"] = map[string]any{"url": "x"}
	}
	return is
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	f.reads++
	if f.limitFor > 0 {
		f.limitFor--
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit.","documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`))
		return
	}
	switch {
	case r.URL.Path == "/graphql":
		nodes := []map[string]string{}
		for _, l := range f.labels {
			nodes = append(nodes, map[string]string{"name": l})
		}
		var le any
		if f.lastEdit != nil {
			le = f.lastEdit.Format(time.RFC3339)
		}
		issue := map[string]any{
			"databaseId": 900, "title": f.title, "body": "body text", "state": "OPEN", "updatedAt": t0.Format(time.RFC3339),
			"lastEditedAt": le, "labels": map[string]any{"nodes": nodes},
		}
		if f.omitEdit {
			delete(issue, "lastEditedAt")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{"databaseId": f.repoID, "issue": issue}}})
	case r.URL.Path == "/repos/o/r/issues":
		f.listCalls++
		if f.pageLink {
			f.pages = append(f.pages, r.URL.RawQuery)
			if r.URL.Query().Get("after") == "" {
				w.Header().Set("Link", fmt.Sprintf(`<http://%s/repos/o/r/issues?state=open&per_page=100&labels=munibot&after=CUR>; rel="next"`, r.Host))
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{f.issue()})
			return
		}
		etag := fmt.Sprintf(`"v1-%v"`, f.pull)
		if r.Header.Get("If-None-Match") == etag {
			f.list304++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		var out []map[string]any
		if len(f.labels) > 0 {
			out = append(out, f.issue())
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.URL.Path == "/repos/o/r/issues/7":
		f.getCalls++
		_ = json.NewEncoder(w).Encode(f.issue())
	case r.URL.Path == "/repos/o/r/issues/7/timeline":
		_ = json.NewEncoder(w).Encode(f.timeline)
	default:
		http.NotFound(w, r)
	}
}

type fakeCP struct {
	mu      sync.Mutex
	submits []ports.SubmitWorkInput
	cancels []ports.JobActionInput
	err     error
}

func (c *fakeCP) SubmitWork(_ context.Context, in ports.SubmitWorkInput) (ports.SubmitWorkResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return ports.SubmitWorkResult{}, c.err
	}
	c.submits = append(c.submits, in)
	return ports.SubmitWorkResult{Created: true}, nil
}

func (c *fakeCP) CancelJob(_ context.Context, in ports.JobActionInput) (ports.JobStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancels = append(c.cancels, in)
	return ports.JobStatus{}, nil
}

type fakeJobs struct{ jobs []ActiveJob }

func (j *fakeJobs) ActiveJobs(context.Context, domain.Repository) ([]ActiveJob, error) {
	return j.jobs, nil
}

func setup(t *testing.T) (*fakeGitHub, *fakeCP, *fakeJobs, *Poller, Binding) {
	f, cp, jobs, p, b, _ := setupR(t)
	return f, cp, jobs, p, b
}

func setupR(t *testing.T) (*fakeGitHub, *fakeCP, *fakeJobs, *Poller, Binding, *fakeReceipts) {
	t.Helper()
	f := &fakeGitHub{title: "Fix it", labels: []string{"munibot"}, repoID: 42}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	gh, err := github.NewClient(github.WithURLs(ptr(srv.URL+"/"), nil))
	if err != nil {
		t.Fatal(err)
	}
	b := Binding{
		WorkspaceID: domain.IDFromUUID[domain.WorkspaceID](uuid.New()),
		Repository:  domain.Repository{ID: 42, Owner: "o", Name: "r"},
		ProjectID:   domain.IDFromUUID[domain.ProjectID](uuid.New()),
	}
	cp, jobs, rc := &fakeCP{}, &fakeJobs{}, &fakeReceipts{}
	p, err := New(Options{GitHub: gh, ControlPlane: cp, Jobs: jobs, Receipts: rc, Bindings: []Binding{b}})
	if err != nil {
		t.Fatal(err)
	}
	return f, cp, jobs, p, b, rc
}

func ptr[T any](v T) *T { return &v }

func TestAdmitOnceWithSnapshot(t *testing.T) {
	f, cp, _, p, b := setup(t)
	f.timeline = []map[string]any{f.event(11, "labeled", t0, 5, "User")}
	for range 3 {
		if err := p.Scan(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	if len(cp.submits) != 1 {
		t.Fatalf("submits = %d, want 1", len(cp.submits))
	}
	in := cp.submits[0]
	if in.Event.Key != domain.GitHubIntakeKey(42, 7, 11) || in.Identity.Subject != "5" || in.Identity.Provider != domain.ProviderGitHub {
		t.Fatalf("unexpected inbound: %+v", in)
	}
	if in.Snapshot.Title != "Fix it" || in.Snapshot.Body != "body text" || in.Snapshot.LabeledEventID != 11 || in.Issue.IssueID != 900 {
		t.Fatalf("unexpected snapshot: %+v", in.Snapshot)
	}
	if f.list304 == 0 {
		t.Fatal("expected ETag revalidation to hit 304")
	}
}

func TestEditAfterLabelNotAdmitted(t *testing.T) {
	cases := map[string]func(f *fakeGitHub){
		"title renamed after": func(f *fakeGitHub) {
			f.timeline = append(f.timeline, f.event(12, "renamed", t0.Add(time.Minute), 6, "User"))
		},
		"body edited after": func(f *fakeGitHub) { f.lastEdit = ptr(t0.Add(time.Minute)) },
		"body edit tie":     func(f *fakeGitHub) { f.lastEdit = ptr(t0) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f, cp, _, p, b := setup(t)
			f.timeline = []map[string]any{f.event(11, "labeled", t0, 5, "User")}
			mutate(f)
			if err := p.Scan(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			if len(cp.submits) != 0 {
				t.Fatal("edited epoch must not be admitted")
			}
			// A fresh relabel after the edit is admitted.
			f.lastEdit = ptr(t0.Add(time.Minute))
			f.timeline = append(f.timeline,
				f.event(13, "unlabeled", t0.Add(2*time.Minute), 5, "User"),
				f.event(14, "labeled", t0.Add(3*time.Minute), 5, "User"))
			if err := p.Scan(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			if len(cp.submits) != 1 || cp.submits[0].Snapshot.LabeledEventID != 14 {
				t.Fatalf("relabel not admitted once: %d", len(cp.submits))
			}
		})
	}
}

func TestEditBeforeLabelAdmitted(t *testing.T) {
	f, cp, _, p, b := setup(t)
	f.timeline = []map[string]any{
		f.event(10, "renamed", t0.Add(-time.Hour), 6, "User"),
		f.event(11, "labeled", t0, 5, "User"),
	}
	f.lastEdit = ptr(t0.Add(-time.Minute))
	if err := p.Scan(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if len(cp.submits) != 1 || cp.submits[0].Snapshot.BodyEditedAt.IsZero() || cp.submits[0].Snapshot.TitleChangedAt.IsZero() {
		t.Fatalf("expected admission with edit evidence: %+v", cp.submits)
	}
}

func TestOnlyLatestOpenEpochAndPRsIgnored(t *testing.T) {
	f, cp, _, p, b := setup(t)
	f.timeline = []map[string]any{
		f.event(11, "labeled", t0, 5, "User"),
		f.event(12, "unlabeled", t0.Add(time.Minute), 5, "User"),
	}
	if err := p.Scan(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	f.pull = true
	f.timeline = append(f.timeline, f.event(13, "labeled", t0.Add(2*time.Minute), 5, "User"))
	if err := p.Scan(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if len(cp.submits) != 0 {
		t.Fatalf("closed epoch or PR admitted: %d", len(cp.submits))
	}
}

func TestDenialSettledTransientRetried(t *testing.T) {
	f, cp, _, p, b := setup(t)
	f.timeline = []map[string]any{f.event(11, "labeled", t0, 5, "User")}
	cp.err = domain.ErrUnavailable
	if err := p.Scan(t.Context(), b); err == nil {
		t.Fatal("transient error must surface for retry")
	}
	cp.err = fmt.Errorf("wrapped: %w", domain.ErrPermissionDenied)
	if err := p.Scan(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	cp.err = nil
	if err := p.Scan(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if len(cp.submits) != 0 {
		t.Fatal("denied event must not be retried")
	}
}

func TestUnlabelCancelsActiveJobEvenWhenRelabeled(t *testing.T) {
	f, cp, jobs, p, b := setup(t)
	jobs.jobs = []ActiveJob{{JobID: wantJob, IssueNumber: 7, LabeledEventID: 11}}
	f.timeline = []map[string]any{
		f.event(11, "labeled", t0, 5, "User"),
		f.event(12, "unlabeled", t0.Add(time.Minute), 5, "User"),
		f.event(13, "labeled", t0.Add(2*time.Minute), 5, "User"),
	}
	for range 2 {
		if err := p.Scan(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	if len(cp.cancels) != 1 || cp.cancels[0].Event.Key != "repo/42/issue/7/unlabeled/12" || cp.cancels[0].Issue.Number != 7 || cp.cancels[0].JobID != wantJob {
		t.Fatalf("unexpected cancels: %+v", cp.cancels)
	}
	if len(cp.submits) != 0 {
		t.Fatal("new epoch must wait for the previous job to be terminal")
	}
}

func TestUnlabeledIssueWithActiveJobStillInspected(t *testing.T) {
	f, cp, jobs, p, b := setup(t)
	f.labels = nil
	jobs.jobs = []ActiveJob{{JobID: wantJob, IssueNumber: 7, LabeledEventID: 11}}
	f.timeline = []map[string]any{
		f.event(11, "labeled", t0, 5, "User"),
		f.event(12, "unlabeled", t0.Add(time.Minute), 5, "User"),
	}
	if err := p.Scan(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if f.getCalls != 1 || len(cp.cancels) != 1 {
		t.Fatalf("getCalls=%d cancels=%d", f.getCalls, len(cp.cancels))
	}
}

func TestGraphQLURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://api.github.com/":  "https://api.github.com/graphql",
		"https://ghe.test/api/v3/": "https://ghe.test/api/graphql",
		"http://127.0.0.1:1234/":   "http://127.0.0.1:1234/graphql",
	} {
		got, err := graphqlURL(in)
		if err != nil || got != want {
			t.Errorf("graphqlURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestBotActorDeniedDurablyNotSubmitted(t *testing.T) {
	f, cp, _, p, b, rc := setupR(t)
	f.timeline = []map[string]any{f.event(11, "labeled", t0, 5, "Bot")}
	for range 2 {
		if err := p.Scan(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	got := rc.recs[domain.GitHubIntakeKey(42, 7, 11)]
	if len(cp.submits) != 0 || got.Outcome != domain.ReceiptDenied || got.Code != "actor_not_human" {
		t.Fatalf("submits=%d receipt=%+v", len(cp.submits), got)
	}
}

func TestEditRejectionReceiptedUnderSubmissionKey(t *testing.T) {
	f, cp, _, p, b, rc := setupR(t)
	f.timeline = []map[string]any{f.event(11, "labeled", t0, 5, "User")}
	f.lastEdit = ptr(t0.Add(time.Minute))
	if err := p.Scan(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if got := rc.recs[domain.GitHubIntakeKey(42, 7, 11)]; got.Code != "body_edited_after_label" || len(cp.submits) != 0 {
		t.Fatalf("receipt=%+v", got)
	}
}

func TestFailClosed(t *testing.T) {
	t.Run("missing lastEditedAt evidence", func(t *testing.T) {
		f, cp, _, p, b := setup(t)
		f.timeline = []map[string]any{f.event(11, "labeled", t0, 5, "User")}
		f.omitEdit = true
		if err := p.Scan(t.Context(), b); err == nil || len(cp.submits) != 0 {
			t.Fatalf("err=%v submits=%d", err, len(cp.submits))
		}
	})
	t.Run("two adds without removal", func(t *testing.T) {
		f, cp, _, p, b := setup(t)
		f.timeline = []map[string]any{f.event(11, "labeled", t0, 5, "User"), f.event(12, "labeled", t0.Add(time.Minute), 5, "User")}
		if err := p.Scan(t.Context(), b); err == nil || len(cp.submits) != 0 {
			t.Fatalf("err=%v submits=%d", err, len(cp.submits))
		}
	})
	t.Run("repository mismatch", func(t *testing.T) {
		f, cp, _, p, b := setup(t)
		f.timeline = []map[string]any{f.event(11, "labeled", t0, 5, "User")}
		f.repoID = 43
		if err := p.Scan(t.Context(), b); err == nil || len(cp.submits) != 0 {
			t.Fatalf("err=%v submits=%d", err, len(cp.submits))
		}
	})
}

func TestFollowsFullNextLink(t *testing.T) {
	f, _, _, p, b := setup(t)
	f.pageLink = true
	f.timeline = []map[string]any{f.event(11, "labeled", t0, 5, "User")}
	_ = p.Scan(t.Context(), b)
	if len(f.pages) != 2 || !strings.Contains(f.pages[1], "after=CUR") {
		t.Fatalf("pages = %v", f.pages)
	}
}

func TestThrottleStopsReadsAndKeepsHint(t *testing.T) {
	f, _, _, p, b := setup(t)
	f.timeline = []map[string]any{f.event(11, "labeled", t0, 5, "User")}
	f.limitFor = 1
	if err := p.Scan(t.Context(), b); err == nil {
		t.Fatal("expected rate limit error")
	}
	reads := f.reads
	if err := p.Scan(t.Context(), b); err == nil || f.reads != reads {
		t.Fatalf("throttled scan must not read: err=%v reads %d->%d", err, reads, f.reads)
	}
	if w := p.throttleWait(p.bindings[42]); w < 100*time.Second {
		t.Fatalf("hint not preserved: %s", w)
	}
}
