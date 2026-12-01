package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-github/v93/github"

	"github.com/muniperez/munibot/internal/domain"
	ghclient "github.com/muniperez/munibot/internal/github/client"
	"github.com/muniperez/munibot/internal/ports"
)

type fakeClient struct {
	gh   *github.Client
	perm *github.InstallationPermissions
	repo []string
}

func (f *fakeClient) GitHub() *github.Client { return f.gh }
func (f *fakeClient) InstallationToken(_ context.Context, o ghclient.TokenOptions) (ghclient.Token, error) {
	f.perm, f.repo = o.Permissions, o.Repositories
	return ghclient.Token{Value: "tok-secret"}, nil
}

var repo = domain.Repository{ID: 7, Owner: "o", Name: "r", InstallationID: 1}

func newDelivery(t *testing.T, h http.Handler, dir, gitBase string) (*Delivery, *fakeClient) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	base := srv.URL + "/"
	gh, err := github.NewClient(github.WithURLs(&base, nil))
	if err != nil {
		t.Fatal(err)
	}
	fc := &fakeClient{gh: gh}
	d, err := New(Options{
		ClientFor:  func(int64) (Client, error) { return fc, nil },
		RepoDir:    func(domain.Repository) (string, error) { return dir, nil },
		GitBaseURL: gitBase,
		BotID:      42,
		BotLogin:   "munibot[bot]",
	})
	if err != nil {
		t.Fatal(err)
	}
	return d, fc
}

func TestCommentsAndPRs(t *testing.T) {
	var mu sync.Mutex
	var created map[string]any
	var updated string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/r/issues/5/comments", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[
		{"id":1,"body":"<!-- m:j1 --> hi","user":{"id":5,"login":"someone","type":"User"}},
		{"id":4,"body":"<!-- m:j1 --> hi","user":{"id":43,"login":"other[bot]","type":"Bot"}},
		{"id":2,"body":"<!-- m:j1 --> hi","user":{"id":42,"login":"munibot[bot]","type":"Bot"},"html_url":"u2"},
		{"id":3,"body":"other","user":{"id":42,"login":"munibot[bot]"}}]`))
	})
	mux.HandleFunc("PATCH /repos/o/r/issues/comments/2", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		updated = b["body"]
		mu.Unlock()
		_, _ = w.Write([]byte(`{"id":2}`))
	})
	mux.HandleFunc("GET /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("head") != "o:munibot/job/j1" || r.URL.Query().Get("base") != "main" {
			t.Errorf("query %v", r.URL.Query())
		}
		_, _ = w.Write([]byte(`[{"id":9,"number":3,"state":"open","draft":true,"body":"x <!-- m:j1 -->","user":{"id":42,"login":"munibot[bot]"},"head":{"ref":"munibot/job/j1","sha":"abc","repo":{"id":7}},"base":{"ref":"main","repo":{"id":7}}},
		{"id":10,"number":4,"body":"nomarker","user":{"id":42,"login":"munibot[bot]"},"head":{"repo":{"id":7}},"base":{"repo":{"id":7}}},
		{"id":12,"number":8,"body":"x <!-- m:j1 -->","user":{"id":42,"login":"munibot[bot]"},"head":{"repo":{"id":99}},"base":{"repo":{"id":7}}},
		{"id":13,"number":9,"body":"x <!-- m:j1 -->","user":{"id":5,"login":"mallory"},"head":{"repo":{"id":7}},"base":{"repo":{"id":7}}}]`))
	})
	mux.HandleFunc("POST /repos/o/r/issues/5/comments", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":50}`))
	})
	mux.HandleFunc("POST /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&created)
		_, _ = w.Write([]byte(`{"id":11,"number":6,"draft":true,"state":"open"}`))
	})
	d, _ := newDelivery(t, mux, "", "")
	ctx := context.Background()

	cs, err := d.FindIssueComments(ctx, repo, 5, "<!-- m:j1 -->")
	if err != nil || len(cs) != 1 || cs[0].ID != 2 {
		t.Fatalf("comments %v %v", cs, err)
	}
	if err := d.UpdateIssueComment(ctx, repo, 2, "new"); err != nil || updated != "new" {
		t.Fatalf("update %q %v", updated, err)
	}
	prs, err := d.FindPullRequests(ctx, repo, "munibot/job/j1", "main", "<!-- m:j1 -->")
	if err != nil || len(prs) != 1 || prs[0].Number != 3 || !prs[0].Draft || !prs[0].Open || prs[0].HeadSHA != "abc" {
		t.Fatalf("prs %+v %v", prs, err)
	}
	pr, err := d.CreateDraftPullRequest(ctx, ports.DraftPRRequest{Repository: repo, Head: "munibot/job/j1", Base: "main", Title: "t", Body: "b <!-- m:j1 -->", Marker: "<!-- m:j1 -->"})
	if err != nil || pr.Number != 6 || created["draft"] != true {
		t.Fatalf("create %+v %v %v", pr, created, err)
	}
	if _, err := d.CreateIssueComment(ctx, repo, 5, "x"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []ports.DraftPRRequest{
		{Repository: repo, Head: "feature", Base: "main", Body: "m", Marker: "m"},
		{Repository: repo, Head: "munibot/job/j1", Base: "main", Body: "no", Marker: "m"},
	} {
		if _, err := d.CreateDraftPullRequest(ctx, bad); err == nil {
			t.Errorf("expected rejection for %+v", bad)
		}
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPushBranch(t *testing.T) {
	root := t.TempDir()
	bare := root + "/o/r.git"
	git(t, root, "init", "--bare", "-q", bare)
	work := t.TempDir()
	git(t, work, "init", "-q")
	git(t, work, "commit", "--allow-empty", "-qm", "c1")
	sha := git(t, work, "rev-parse", "HEAD")

	var remote string // current remote SHA served by fake API
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/r/git/ref/heads/{b...}", func(w http.ResponseWriter, r *http.Request) {
		if remote == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"ref":"refs/heads/x","object":{"sha":"` + remote + `"}}`))
	})
	d, fc := newDelivery(t, mux, work, "file://"+root)
	ctx := context.Background()
	br := "munibot/job/j1"

	for _, b := range []string{"main", "munibot/job/x:refs/heads/main", "munibot/job/../main", "munibot/job/-x y"} {
		if err := d.PushBranch(ctx, ports.PushRequest{Repository: repo, RemoteBranch: b, SHA: sha}); !errors.Is(err, ErrForbiddenBranch) {
			t.Fatalf("%q: want forbidden, got %v", b, err)
		}
	}
	for _, bad := range []string{"HEAD", "main", sha + ":refs/heads/main", "--delete"} {
		if err := d.PushBranch(ctx, ports.PushRequest{Repository: repo, RemoteBranch: br, SHA: bad}); err == nil {
			t.Fatalf("SHA %q accepted", bad)
		}
	}
	if err := d.PushBranch(ctx, ports.PushRequest{Repository: repo, RemoteBranch: br, SHA: sha, ExpectedRemoteSHA: strings.Repeat("a", 40)}); !errors.Is(err, ErrRemoteMismatch) {
		t.Fatalf("want mismatch, got %v", err)
	}
	if err := d.PushBranch(ctx, ports.PushRequest{Repository: repo, RemoteBranch: br, SHA: sha}); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(gitDir(t, bare, "rev-parse", "refs/heads/"+br)); got != sha {
		t.Fatalf("remote %s want %s", got, sha)
	}
	if fc.perm == nil || fc.perm.GetContents() != "write" || len(fc.repo) != 1 || fc.repo[0] != "r" {
		t.Fatalf("token scope %+v %v", fc.perm, fc.repo)
	}
	// Lease: remote advanced behind the API's back; the push itself refuses.
	git(t, work, "commit", "--allow-empty", "-qm", "c2")
	sha2 := git(t, work, "rev-parse", "HEAD")
	if err := d.PushBranch(ctx, ports.PushRequest{Repository: repo, RemoteBranch: br, SHA: sha2, ExpectedRemoteSHA: strings.Repeat("b", 40)}); err == nil {
		t.Fatal("stale API view must not push")
	}
	remote = strings.Repeat("c", 40) // API stale vs real remote (sha)
	if err := d.PushBranch(ctx, ports.PushRequest{Repository: repo, RemoteBranch: br, SHA: sha2, ExpectedRemoteSHA: remote}); err == nil {
		t.Fatal("lease must reject")
	}
	if got := strings.TrimSpace(gitDir(t, bare, "rev-parse", "refs/heads/"+br)); got != sha {
		t.Fatalf("remote moved to %s", got)
	}
	// Retry after success is a no-op.
	remote = sha
	if err := d.PushBranch(ctx, ports.PushRequest{Repository: repo, RemoteBranch: br, SHA: sha}); err != nil {
		t.Fatal(err)
	}
	got, err := d.RemoteBranchSHA(ctx, repo, br)
	if err != nil || got != sha {
		t.Fatalf("RemoteBranchSHA %q %v", got, err)
	}
}

func gitDir(t *testing.T, gitDir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"--git-dir", gitDir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

func TestRenderStatus(t *testing.T) {
	body, err := StatusComment{JobID: "j1", State: "running", Summary: "ok @user <b>\nAuthorization: Bearer abcdefghij1234 ghp_" + strings.Repeat("A", 30),
		Branch: "munibot/job/j1", PRURL: "https://github.com/o/r/pull/1"}.Render()
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"abcdefghij1234", "ghp_", "<b>", "@user"} {
		if strings.Contains(body, bad) {
			t.Errorf("body leaks %q: %s", bad, body)
		}
	}
	if !strings.HasPrefix(body, "<!-- munibot:job:j1 -->") {
		t.Errorf("marker missing: %s", body)
	}
	if _, err := (StatusComment{JobID: "j 1", State: "x"}).Render(); err == nil {
		t.Error("bad job ID accepted")
	}
}
