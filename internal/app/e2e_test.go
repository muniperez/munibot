package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/console"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/routing"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/queue"
	"github.com/muniperez/munibot/internal/store/postgres"
	"github.com/muniperez/munibot/internal/store/postgres/pgtest"
	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/fake"
)

// TestE2ELabeledIssueReachesDraftPR runs the serve graph (minus the tailnet
// console) against Postgres, a fake GitHub, a local git remote, fake
// sandboxes and a scripted fake worker: a labeled issue must be planned,
// implemented, reviewed and delivered as a draft pull request.
func TestE2ELabeledIssueReachesDraftPR(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	pool := pgtest.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := queue.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	db := postgres.New(pool)
	store := postgres.NewStore(db)
	ws := console.InitialWorkspaceID()
	seedOwner(t, ctx, store, ws, "5")

	remotes := t.TempDir()
	remote := filepath.Join(remotes, "o", "r.git")
	initRemote(t, remote)
	gh := newFakeGitHub(t, remote)

	cfg := routedConfig(t)
	cfg.GitHub = config.GitHub{AppID: 1, InstallationID: 2, PrivateKey: config.SecretRef{File: writeAppKey(t)}, BotID: 99, BotLogin: "munibot[bot]"}
	cfg.Projects = []config.Project{{Name: "p", Repo: "o/r", BaseBranch: "main"}}
	cfg.Policy.Default = config.PolicyNone

	sbx := &fakeSandboxes{boxes: map[string]ports.SandboxSpec{}}
	log := slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelInfo}))
	g, err := Build(ctx, Deps{
		Config: cfg, StateDir: t.TempDir(), Store: store, Slots: store.Slots(),
		NewQueue: func(h queue.Handler) (QueueRunner, error) {
			return queue.New(db, queue.Options{Handler: h, Logger: log})
		},
		Sandboxes: sbx, Registrations: []routing.Registration{fakeRegistration(sbx.worker)}, Intents: postgres.NewLaunchIntentStore(db),
		GitHubEndpoints: GitHubEndpoints{APIURL: gh.URL + "/", GitURL: remotes, AllowLocalRemotes: true},
		Logger:          log,
	})
	if err != nil {
		t.Fatal(err)
	}
	var comps []component
	for _, c := range g.components {
		if c.name != "console" {
			comps = append(comps, c)
		}
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- (&supervisor{log: log, stopTimeout: 10 * time.Second}).Run(runCtx, comps) }()
	defer func() { stop(); <-done }()

	for {
		if pr, ok := gh.draft(); ok {
			if pr.head == "" || pr.headSHA != gitOut(t, remote, "rev-parse", "refs/heads/"+pr.head) {
				t.Fatalf("draft PR head %q at %s does not match the pushed branch", pr.head, pr.headSHA)
			}
			if got := gitOut(t, remote, "show", pr.headSHA+":hello.txt"); got != "hello" {
				t.Fatalf("hello.txt = %q", got)
			}
			return
		}
		select {
		case <-ctx.Done():
			jobs, _ := store.Jobs().ListJobs(context.Background(), ws, ports.JobFilter{Limit: 10})
			t.Fatalf("no draft PR before timeout; jobs = %+v", jobs)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func seedOwner(t *testing.T, ctx context.Context, store *postgres.Store, ws domain.WorkspaceID, githubSubject string) {
	t.Helper()
	now := time.Now().UTC()
	user := domain.User{ID: domain.IDFromUUID[domain.UserID](uuid.New()), CreatedAt: now}
	err := store.InTx(ctx, func(ctx context.Context) error {
		if err := store.Users().CreateUser(ctx, user); err != nil {
			return err
		}
		if err := store.Workspaces().CreateWorkspace(ctx, domain.Workspace{ID: ws, Name: "e2e", CreatedAt: now, CreatedByUserID: user.ID}); err != nil {
			return err
		}
		if err := store.Memberships().PutMembership(ctx, domain.Membership{WorkspaceID: ws, UserID: user.ID, Role: domain.RoleOwner, CreatedAt: now, CreatedByUserID: user.ID}); err != nil {
			return err
		}
		return store.Principals().CreatePrincipal(ctx, domain.Principal{
			ID: domain.IDFromUUID[domain.PrincipalID](uuid.New()), UserID: user.ID, Provider: domain.ProviderGitHub,
			ExternalSubject: githubSubject, LoginName: "u", CreatedAt: now,
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append(gitDirArgs(dir), args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=e2e", "GIT_AUTHOR_EMAIL=e2e@example.invalid",
		"GIT_COMMITTER_NAME=e2e", "GIT_COMMITTER_EMAIL=e2e@example.invalid")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append(gitDirArgs(dir), args...)...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func initRemote(t *testing.T, remote string) {
	t.Helper()
	src := t.TempDir()
	git(t, src, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("e2e\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, src, "add", "-A")
	git(t, src, "commit", "-q", "-m", "init")
	if err := os.MkdirAll(filepath.Dir(remote), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, src, "clone", "-q", "--bare", src, remote)
}

func writeAppKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// --- fake sandboxes and worker ---

// fakeSandboxes records each sandbox's host worktree so the scripted
// implementer can edit and commit it, as a real CLI would inside the
// container.
type fakeSandboxes struct {
	mu    sync.Mutex
	boxes map[string]ports.SandboxSpec
}

func (s *fakeSandboxes) CreateSandbox(_ context.Context, spec ports.SandboxSpec) (ports.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := uuid.NewString()
	s.boxes[id] = spec
	return ports.Sandbox{ID: id, Owner: spec.Owner}, nil
}

func (s *fakeSandboxes) StopSandbox(context.Context, string, time.Duration) error { return nil }

func (s *fakeSandboxes) RemoveSandbox(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.boxes, id)
	return nil
}

func (s *fakeSandboxes) ListSandboxes(context.Context) ([]ports.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ports.Sandbox
	for id, spec := range s.boxes {
		out = append(out, ports.Sandbox{ID: id, Owner: spec.Owner})
	}
	return out, nil
}

// Exec runs the command in the sandbox's host worktree with the container's
// Git identity, as the sandbox would.
func (s *fakeSandboxes) Exec(ctx context.Context, id string, spec ports.ExecSpec) (ports.ExecResult, error) {
	s.mu.Lock()
	box, ok := s.boxes[id]
	s.mu.Unlock()
	if !ok {
		return ports.ExecResult{}, fmt.Errorf("sandbox %s is not running", id)
	}
	cmd := exec.CommandContext(ctx, spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = box.WorktreePath
	cmd.Env = append(os.Environ(), "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=MuniBot",
		"GIT_CONFIG_KEY_1=user.email", "GIT_CONFIG_VALUE_1=munibot@munibot.invalid")
	for k, v := range spec.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return ports.ExecResult{ExitCode: exit.ExitCode(), Output: string(out)}, nil
	}
	return ports.ExecResult{Output: string(out)}, err
}

func (s *fakeSandboxes) Launcher(b ports.Sandbox) workers.Launcher {
	s.mu.Lock()
	defer s.mu.Unlock()
	return boxLauncher{dir: s.boxes[b.ID].WorktreePath}
}

// boxLauncher stands in for the sandbox launcher; the fake worker never
// starts processes.
type boxLauncher struct{ dir string }

func (boxLauncher) Start(context.Context, workers.LaunchRequest) (workers.Process, error) {
	return nil, fmt.Errorf("fake sandbox runs no processes")
}

func (s *fakeSandboxes) worker(l workers.Launcher) workers.Worker {
	caps := fake.DefaultCapabilities(fake.Headless)
	caps.CredentialRef = fakeAccount
	return &scriptedWorker{Worker: fake.New(fake.Options{Provider: workers.ProviderClaudeCode, Transport: fake.Headless, Capabilities: &caps}), caps: caps, dir: l.(boxLauncher).dir}
}

// scriptedWorker answers as planner, implementer or reviewer depending on
// the prompt.
type scriptedWorker struct {
	*fake.Worker
	caps workers.Capabilities
	dir  string
}

const e2ePlan = `{"schema_version":1,"summary":"Add hello.txt","acceptance":["hello.txt exists"],` +
	`"subtasks":[{"id":"hello","title":"Add hello.txt","instructions":"Create hello.txt containing hello.",` +
	`"owned_paths":["hello.txt"],"depends_on":[],"acceptance":["hello.txt contains hello"]}]}`

func (w *scriptedWorker) Start(ctx context.Context, req workers.StartRequest) (workers.Session, error) {
	var answer string
	switch {
	case strings.Contains(req.Prompt, "planning manager"):
		answer = e2ePlan
	case strings.HasPrefix(req.Prompt, "Review the pinned candidate"):
		answer = `{"verdict":"pass","findings":[]}`
	default:
		if err := os.WriteFile(filepath.Join(w.dir, "hello.txt"), []byte("hello"), 0o644); err != nil {
			return nil, err
		}
		// Like many real CLIs, the implementer leaves its edit uncommitted;
		// dispatch commits it after the session.
		answer = "done"
	}
	caps := w.caps
	f := fake.New(fake.Options{Provider: workers.ProviderClaudeCode, Transport: fake.Headless, Capabilities: &caps,
		Script: []workers.Event{{Kind: workers.EventAssistantMessage, Text: answer}}})
	return f.Start(ctx, req)
}

// --- fake GitHub ---

type fakePR struct {
	number            int
	head, headSHA     string
	base, body, title string
	draft             bool
}

type fakeGitHub struct {
	*httptest.Server
	t      *testing.T
	remote string
	// title and body describe the labeled issue.
	title, body string

	mu       sync.Mutex
	prs      []fakePR
	comments []map[string]any
}

func newFakeGitHub(t *testing.T, remote string) *fakeGitHub {
	f := &fakeGitHub{t: t, remote: remote, title: "Add hello", body: "Please add hello.txt"}
	f.Server = httptest.NewServer(f)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeGitHub) draft() (fakePR, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.prs {
		if p.draft {
			return p, true
		}
	}
	return fakePR{}, false
}

var e2eT0 = time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

func (f *fakeGitHub) issue() map[string]any {
	return map[string]any{"id": 900, "number": 7, "state": "open", "html_url": "https://example.test/o/r/issues/7", "title": f.title,
		"body": f.body, "labels": []map[string]any{{"name": "munibot"}}, "updated_at": e2eT0.Format(time.RFC3339)}
}

func (f *fakeGitHub) pr(p fakePR) map[string]any {
	repo := map[string]any{"id": 42, "name": "r", "full_name": "o/r", "owner": map[string]any{"login": "o"}}
	return map[string]any{
		"id": 1000 + p.number, "number": p.number, "state": "open", "draft": p.draft, "title": p.title, "body": p.body,
		"html_url": fmt.Sprintf("https://example.test/o/r/pull/%d", p.number),
		"user":     map[string]any{"id": 99, "login": "munibot[bot]", "type": "Bot"},
		"head":     map[string]any{"ref": p.head, "sha": p.headSHA, "repo": repo},
		"base":     map[string]any{"ref": p.base, "repo": repo},
	}
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	path := strings.TrimSuffix(r.URL.Path, "/")
	switch {
	case path == "/graphql":
		_ = enc.Encode(map[string]any{"data": map[string]any{"repository": map[string]any{"databaseId": 42, "issue": map[string]any{
			"databaseId": 900, "title": f.title, "body": f.body, "state": "OPEN",
			"updatedAt": e2eT0.Format(time.RFC3339), "lastEditedAt": nil,
			"labels": map[string]any{"nodes": []map[string]string{{"name": "munibot"}}},
		}}}})
	case strings.HasPrefix(path, "/app/installations/") && strings.HasSuffix(path, "/access_tokens"):
		w.WriteHeader(http.StatusCreated)
		_ = enc.Encode(map[string]any{"token": "ghs_e2e", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	case path == "/repos/o/r":
		_ = enc.Encode(map[string]any{"id": 42, "name": "r", "full_name": "o/r", "owner": map[string]any{"login": "o"}, "default_branch": "main"})
	case path == "/repos/o/r/issues":
		_ = enc.Encode([]map[string]any{f.issue()})
	case path == "/repos/o/r/issues/7":
		_ = enc.Encode(f.issue())
	case path == "/repos/o/r/issues/7/timeline":
		_ = enc.Encode([]map[string]any{{"id": 11, "event": "labeled", "created_at": e2eT0.Format(time.RFC3339),
			"label": map[string]any{"name": "munibot"}, "actor": map[string]any{"id": 5, "login": "u", "type": "User"}}})
	case path == "/repos/o/r/issues/7/comments" && r.Method == http.MethodGet:
		_ = enc.Encode(f.comments)
	case path == "/repos/o/r/issues/7/comments" && r.Method == http.MethodPost:
		var in struct{ Body string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		c := map[string]any{"id": 500 + len(f.comments), "body": in.Body, "user": map[string]any{"id": 99, "login": "munibot[bot]", "type": "Bot"}}
		f.comments = append(f.comments, c)
		w.WriteHeader(http.StatusCreated)
		_ = enc.Encode(c)
	case strings.HasPrefix(path, "/repos/o/r/issues/comments/"):
		_ = enc.Encode(map[string]any{"id": 1})
	case strings.HasPrefix(path, "/repos/o/r/git/ref/heads/"):
		branch := strings.TrimPrefix(path, "/repos/o/r/git/ref/heads/")
		out, err := exec.Command("git", "--git-dir", f.remote, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).Output()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		_ = enc.Encode(map[string]any{"ref": "refs/heads/" + branch, "object": map[string]any{"sha": strings.TrimSpace(string(out)), "type": "commit"}})
	case path == "/repos/o/r/pulls" && r.Method == http.MethodGet:
		head := strings.TrimPrefix(r.URL.Query().Get("head"), "o:")
		out := []map[string]any{}
		for _, p := range f.prs {
			if p.head == head {
				out = append(out, f.pr(p))
			}
		}
		_ = enc.Encode(out)
	case path == "/repos/o/r/pulls" && r.Method == http.MethodPost:
		var in struct {
			Title, Head, Base, Body string
			Draft                   bool
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		sha, _ := exec.Command("git", "--git-dir", f.remote, "rev-parse", "refs/heads/"+in.Head).Output()
		p := fakePR{number: len(f.prs) + 1, head: in.Head, headSHA: strings.TrimSpace(string(sha)), base: in.Base, body: in.Body, title: in.Title, draft: in.Draft}
		f.prs = append(f.prs, p)
		w.WriteHeader(http.StatusCreated)
		_ = enc.Encode(f.pr(p))
	default:
		f.t.Logf("fake github: unhandled %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

// gitDirArgs selects dir; bare repositories are named explicitly so that
// safe.bareRepository=explicit does not reject them.
func gitDirArgs(dir string) []string {
	if strings.HasSuffix(dir, ".git") {
		return []string{"--git-dir", dir}
	}
	return []string{"-C", dir}
}
