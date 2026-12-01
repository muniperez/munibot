package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

type fixture struct {
	m      *Manager
	origin string
	repo   domain.Repository
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	origin := t.TempDir()
	run(t, origin, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(origin, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, origin, "add", ".")
	run(t, origin, "commit", "-q", "-m", "init")
	repo := domain.Repository{Owner: "acme", Name: "widgets"}
	m, err := New(Config{
		Root:      t.TempDir(),
		RemoteURL: func(domain.Repository) string { return origin },
	})
	if err != nil {
		t.Fatal(err)
	}
	return fixture{m: m, origin: origin, repo: repo}
}

func spec(f fixture, sha string) ports.WorktreeSpec {
	return ports.WorktreeSpec{
		Owner: ports.ResourceOwner{
			WorkspaceID: domain.IDFromUUID[domain.WorkspaceID](uuid.MustParse("00000000-0000-4000-8000-000000000001")),
			JobID:       domain.IDFromUUID[domain.JobID](uuid.MustParse("00000000-0000-4000-8000-000000000002")),
			SubtaskID:   domain.IDFromUUID[domain.SubtaskID](uuid.MustParse("00000000-0000-4000-8000-000000000003")),
			RunID:       domain.IDFromUUID[domain.RunID](uuid.MustParse("00000000-0000-4000-8000-000000000004")),
		},
		Repository: f.repo,
		Branch:     "munibot/task/j/t",
		StartSHA:   sha,
	}
}

func TestFetchAndWorktreeLifecycle(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	want := run(t, f.origin, "rev-parse", "HEAD")
	sha, err := f.m.FetchBase(ctx, f.repo, "main")
	if err != nil || sha != want {
		t.Fatalf("FetchBase = %q, %v; want %q", sha, err, want)
	}

	s := spec(f, sha)
	wt, err := f.m.CreateWorktree(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	if wt.HeadSHA != sha || wt.Branch != s.Branch {
		t.Fatalf("worktree = %+v", wt)
	}
	again, err := f.m.CreateWorktree(ctx, s)
	if err != nil || again.Path != wt.Path {
		t.Fatalf("repeat create = %+v, %v", again, err)
	}
	list, err := f.m.ListWorktrees(ctx)
	if err != nil || len(list) != 1 || list[0].Path != wt.Path || list[0].Owner != s.Owner {
		t.Fatalf("list = %+v, %v", list, err)
	}

	// Fetching again must not disturb the local task branch.
	if _, err := f.m.FetchBase(ctx, f.repo, "main"); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(wt.Path, "a.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "new.txt"), []byte("n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RemoveWorktree(ctx, wt.Path, false); !errors.Is(err, domain.ErrFailedPrecondition) {
		t.Fatalf("dirty remove err = %v, want failed precondition", err)
	}
	patch, err := f.m.PreserveChanges(ctx, wt.Path)
	if err != nil || patch == "" {
		t.Fatalf("PreserveChanges = %q, %v", patch, err)
	}
	if b, _ := os.ReadFile(patch); !strings.Contains(string(b), "new.txt") || !strings.Contains(string(b), "+two") {
		t.Fatalf("patch missing changes:\n%s", b)
	}
	// Further edits after preservation are unpreserved again.
	if err := os.WriteFile(filepath.Join(wt.Path, "late.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RemoveWorktree(ctx, wt.Path, false); !errors.Is(err, domain.ErrFailedPrecondition) {
		t.Fatalf("remove after later edit err = %v", err)
	}
	if err := os.Remove(filepath.Join(wt.Path, "late.txt")); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RemoveWorktree(ctx, wt.Path, false); err != nil {
		t.Fatalf("remove preserved: %v", err)
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}
	if list, _ := f.m.ListWorktrees(ctx); len(list) != 0 {
		t.Fatalf("list after remove = %+v", list)
	}
	if got, err := f.m.ResolveRef(ctx, f.repo, s.Branch); err != nil || got != sha {
		t.Fatalf("branch not retained: %q %v", got, err)
	}
}

func TestRemoveRefusesUnrecorded(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(f.m.cfg.Root, "worktrees", "stray")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RemoveWorktree(context.Background(), dir, true); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want not found", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("unrecorded dir must not be deleted")
	}
	if err := f.m.RemoveWorktree(context.Background(), f.origin, true); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("outside path err = %v", err)
	}
}

func TestUpdateRef(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sha, err := f.m.FetchBase(ctx, f.repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	ref := "munibot/job/j"
	if err := f.m.UpdateRef(ctx, f.repo, ref, "", sha); err != nil {
		t.Fatal(err)
	}
	if err := f.m.UpdateRef(ctx, f.repo, ref, "", sha); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("create-existing err = %v", err)
	}
	if err := f.m.UpdateRef(ctx, f.repo, ref, strings.Repeat("1", 40), sha); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("stale old err = %v", err)
	}
	if got, err := f.m.ResolveRef(ctx, f.repo, ref); err != nil || got != sha {
		t.Fatalf("ResolveRef = %q, %v", got, err)
	}
	if _, err := f.m.ResolveRef(ctx, f.repo, "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing ref err = %v", err)
	}
}

func TestTokenNotInArgsOrConfig(t *testing.T) {
	f := newFixture(t)
	const token = "ghs_synthetic_token"
	f.m.cfg.Token = func(context.Context, domain.Repository) (string, error) { return token, nil }
	if _, err := f.m.FetchBase(context.Background(), f.repo, "main"); err != nil {
		t.Fatal(err)
	}
	cfg, err := os.ReadFile(filepath.Join(f.m.mirrorPath(f.repo), "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfg), token) {
		t.Fatal("token written to mirror config")
	}
	env := strings.Join(authEnv(token), "\n")
	if strings.Contains(env, token) && !strings.Contains(env, "Authorization: Basic") {
		t.Fatal("unexpected env shape")
	}
}

func TestInvalidInputs(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.m.FetchBase(ctx, domain.Repository{Owner: "..", Name: "x"}, "main"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("bad repo err = %v", err)
	}
	sha, _ := f.m.FetchBase(ctx, f.repo, "main")
	s := spec(f, sha)
	s.Branch = "feature/x"
	if _, err := f.m.CreateWorktree(ctx, s); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("bad branch err = %v", err)
	}
}
