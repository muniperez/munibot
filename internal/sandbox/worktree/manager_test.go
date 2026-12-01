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
	"github.com/muniperez/munibot/internal/sandbox/launchguard"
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
	repo := domain.Repository{ID: 42, Owner: "acme", Name: "widgets"}
	m, err := New(Config{
		Root:              t.TempDir(),
		AllowLocalRemotes: true,
		RemoteURL:         func(domain.Repository) string { return origin },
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

func TestWorktreeRechecksFenceBeforeCheckout(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	sha, err := f.m.FetchBase(ctx, f.repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	lost := errors.New("lease taken over")
	guarded := launchguard.WithCheck(ctx, func(context.Context) error { return lost })
	if _, err := f.m.CreateWorktree(guarded, spec(f, sha)); !errors.Is(err, lost) {
		t.Fatalf("create = %v, want lost lease", err)
	}
	if list, err := f.m.ListWorktrees(ctx); err != nil || len(list) != 0 {
		t.Fatalf("fenced launch left a checkout: %+v %v", list, err)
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
	run(t, wt.Path, "add", "a.txt")
	if err := os.WriteFile(filepath.Join(wt.Path, "a.txt"), []byte("three\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir, err := f.m.PreserveChanges(ctx, wt.Path)
	if err != nil || dir == "" {
		t.Fatalf("PreserveChanges = %q, %v", dir, err)
	}
	staged, _ := os.ReadFile(filepath.Join(dir, "staged.patch"))
	unstaged, _ := os.ReadFile(filepath.Join(dir, "unstaged.patch"))
	if !strings.Contains(string(staged), "+two") || strings.Contains(string(staged), "new.txt") {
		t.Fatalf("staged patch wrong:\n%s", staged)
	}
	if !strings.Contains(string(unstaged), "+three") || !strings.Contains(string(unstaged), "new.txt") {
		t.Fatalf("unstaged patch wrong:\n%s", unstaged)
	}
	if got := run(t, wt.Path, "diff", "--cached", "--name-only"); got != "a.txt" {
		t.Fatalf("index was modified: %q", got)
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
	if _, err := f.m.FetchBase(ctx, domain.Repository{ID: 1, Owner: "..", Name: "x"}, "main"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("bad repo err = %v", err)
	}
	sha, _ := f.m.FetchBase(ctx, f.repo, "main")
	s := spec(f, sha)
	s.Branch = "feature/x"
	if _, err := f.m.CreateWorktree(ctx, s); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("bad branch err = %v", err)
	}
}

func TestRemoteValidation(t *testing.T) {
	m, err := New(Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	repo := domain.Repository{ID: 7, Owner: "acme", Name: "w"}
	for _, u := range []string{"--upload-pack=touch x", "http://example.com/a.git", "ssh://example.com/a.git",
		"https://user:pw@example.com/a.git", "/local/path", "file:///tmp/x"} {
		m.cfg.RemoteURL = func(domain.Repository) string { return u }
		if _, err := m.FetchBase(context.Background(), repo, "main"); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("remote %q err = %v, want invalid", u, err)
		}
	}
}

func TestMirrorKeyedByRepositoryID(t *testing.T) {
	f := newFixture(t)
	other := f.repo
	other.Owner, other.Name = "ACME", "Widgets"
	if f.m.mirrorPath(f.repo) != f.m.mirrorPath(other) || f.m.repoLock(f.repo) != f.m.repoLock(other) {
		t.Fatal("case variants must share mirror and lock")
	}
	other.ID = 43
	if f.m.mirrorPath(f.repo) == f.m.mirrorPath(other) {
		t.Fatal("distinct IDs must not share a mirror")
	}
}

func TestHooksDoNotRunAndAmbientConfigIgnored(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	marker := filepath.Join(t.TempDir(), "ran")
	hooks := t.TempDir()
	hook := "#!/bin/sh\ntouch " + marker + "\n"
	if err := os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[core]\n\thooksPath = "+hooks+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_TRACE", "1")
	sha, err := f.m.FetchBase(ctx, f.repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.CreateWorktree(ctx, spec(f, sha)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("host hook executed")
	}
	for _, kv := range f.m.gitEnv() {
		if strings.HasPrefix(kv, "GIT_TRACE") || strings.Contains(kv, global) {
			t.Fatalf("ambient env leaked: %s", kv)
		}
	}
}

func TestCreateRecoversFromCrashAfterIntent(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sha, err := f.m.FetchBase(ctx, f.repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	s := spec(f, sha)
	// Simulate: intent persisted, checkout added, crash before completing the record.
	if _, err := f.m.CreateWorktree(ctx, s); err != nil {
		t.Fatal(err)
	}
	id := worktreeID(s.Owner, s.Repository, s.Branch)
	rec, err := f.m.readRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	rec.Creating = true
	if err := f.m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	list, err := f.m.ListWorktrees(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("pending checkout must be listed: %+v %v", list, err)
	}
	wt, err := f.m.CreateWorktree(ctx, s)
	if err != nil || wt.HeadSHA != sha {
		t.Fatalf("retry = %+v, %v", wt, err)
	}
	if rec, _ := f.m.readRecord(id); rec.Creating {
		t.Fatal("record still pending after retry")
	}
	if got := run(t, wt.Path, "rev-parse", "--abbrev-ref", "HEAD"); got != s.Branch {
		t.Fatalf("HEAD = %q", got)
	}
}

func TestOptionalOwnerIDs(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sha, _ := f.m.FetchBase(ctx, f.repo, "main")
	s := spec(f, sha)
	s.Owner.SubtaskID, s.Owner.RunID = domain.SubtaskID{}, domain.RunID{}
	s.Branch = "munibot/job/j"
	wt, err := f.m.CreateWorktree(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	list, err := f.m.ListWorktrees(ctx)
	if err != nil || len(list) != 1 || list[0].Owner != s.Owner || list[0].Path != wt.Path {
		t.Fatalf("list = %+v, %v", list, err)
	}
}

func TestTamperedDotGitFailsClosed(t *testing.T) {
	cases := map[string]func(t *testing.T, wt, evil string){
		"points elsewhere": func(t *testing.T, wt, evil string) {
			writeFile(t, filepath.Join(wt, ".git"), "gitdir: "+evil+"\n")
		},
		"symlink": func(t *testing.T, wt, evil string) {
			if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(evil, filepath.Join(wt, ".git")); err != nil {
				t.Fatal(err)
			}
		},
		"directory": func(t *testing.T, wt, evil string) {
			if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(wt, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(wt, ".git", "HEAD"), "ref: refs/heads/main\n")
		},
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t)
			sha, err := f.m.FetchBase(ctx, f.repo, "main")
			if err != nil {
				t.Fatal(err)
			}
			wt, err := f.m.CreateWorktree(ctx, spec(f, sha))
			if err != nil {
				t.Fatal(err)
			}
			// Alternate gitdir with a config that would run host code.
			evil := t.TempDir()
			marker := filepath.Join(t.TempDir(), "ran")
			run(t, evil, "init", "-q", "--bare", ".")
			writeFile(t, filepath.Join(evil, "config"), "[core]\n\tbare = true\n\tfsmonitor = touch "+marker+"\n\thooksPath = "+evil+"/hooks\n")
			if err := os.MkdirAll(filepath.Join(evil, "hooks"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(evil, "hooks", "pre-commit"), "#!/bin/sh\ntouch "+marker+"\n")
			if err := os.Chmod(filepath.Join(evil, "hooks", "pre-commit"), 0o755); err != nil {
				t.Fatal(err)
			}
			tamper(t, wt.Path, evil)
			var calls [][]string
			f.m.onGit = func(dir string, args []string) { calls = append(calls, args) }

			if _, err := f.m.PreserveChanges(ctx, wt.Path); !errors.Is(err, domain.ErrPermissionDenied) {
				t.Fatalf("PreserveChanges err = %v, want permission denied", err)
			}
			if err := f.m.RemoveWorktree(ctx, wt.Path, false); !errors.Is(err, domain.ErrPermissionDenied) {
				t.Fatalf("RemoveWorktree err = %v, want permission denied", err)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("alternate gitdir code executed")
			}
			if len(calls) != 0 {
				t.Fatalf("git invoked despite tampering: %v", calls)
			}
			ev := filepath.Join(f.m.cfg.Root, "evidence")
			if ents, _ := os.ReadDir(ev); len(ents) != 1 {
				t.Fatalf("evidence not preserved: %v", ents)
			}
			rec, _ := f.m.recordForPath(wt.Path)
			if !rec.Tainted {
				t.Fatal("worktree not marked tainted")
			}
			// Forced removal deletes the checkout without trusting .git.
			if err := f.m.RemoveWorktree(ctx, wt.Path, true); err != nil {
				t.Fatalf("forced remove: %v", err)
			}
			if _, err := os.Lstat(wt.Path); !os.IsNotExist(err) {
				t.Fatalf("worktree still exists: %v", err)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("alternate gitdir code executed")
			}
		})
	}
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHostGitUsesOnlyTrustedPaths(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sha, err := f.m.FetchBase(ctx, f.repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	wt, err := f.m.CreateWorktree(ctx, spec(f, sha))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt.Path, "x.txt"), "x\n")
	rec, err := f.m.recordForPath(wt.Path)
	if err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	f.m.onGit = func(dir string, args []string) {
		if dir == wt.Path {
			calls = append(calls, args)
		}
	}
	if _, err := f.m.PreserveChanges(ctx, wt.Path); err != nil {
		t.Fatal(err)
	}
	if len(calls) == 0 {
		t.Fatal("expected worktree git calls")
	}
	for _, args := range calls {
		if args[0] != "--git-dir="+f.m.adminDir(rec) || args[1] != "--work-tree="+wt.Path {
			t.Fatalf("untrusted git invocation: %v", args)
		}
	}
}

func TestDotGitTrailingGarbageIsRefused(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sha, _ := f.m.FetchBase(ctx, f.repo, "main")
	wt, err := f.m.CreateWorktree(ctx, spec(f, sha))
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := f.m.recordForPath(wt.Path)
	writeFile(t, filepath.Join(wt.Path, ".git"), "gitdir: "+f.m.adminDir(rec)+"\n"+strings.Repeat("x", 8192))
	if _, err := f.m.PreserveChanges(ctx, wt.Path); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("err = %v, want permission denied", err)
	}
	if _, err := f.m.CreateWorktree(ctx, spec(f, sha)); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("tainted create err = %v", err)
	}
}

func TestForceRemoveFreshlyTamperedCheckout(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sha, _ := f.m.FetchBase(ctx, f.repo, "main")
	wt, err := f.m.CreateWorktree(ctx, spec(f, sha))
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := f.m.recordForPath(wt.Path)
	evil := t.TempDir()
	writeFile(t, filepath.Join(wt.Path, ".git"), "gitdir: "+evil+"\n")
	mirror := f.m.mirrorPath(f.repo)
	var calls [][]string
	f.m.onGit = func(dir string, args []string) { calls = append(calls, append([]string{dir}, args...)) }

	if err := f.m.RemoveWorktree(ctx, wt.Path, true); err != nil {
		t.Fatalf("forced remove: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.m.cfg.Root, "evidence", rec.ID, "dotgit.json")); err != nil {
		t.Fatalf("evidence not saved: %v", err)
	}
	if _, err := os.Lstat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("checkout remains: %v", err)
	}
	if _, err := os.Lstat(f.m.adminDir(rec)); !os.IsNotExist(err) {
		t.Fatalf("admin dir remains: %v", err)
	}
	if len(calls) == 0 {
		t.Fatal("expected a mirror-side prune")
	}
	want := []string{mirror, "--git-dir=" + mirror, "worktree", "prune"}
	if len(calls) != 1 || strings.Join(calls[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("git calls = %v, want exactly %v", calls, want)
	}
	if _, err := f.m.readRecord(rec.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("record should be gone: %v", err)
	}
}

func TestRemoveKeepsRecordAndCheckoutWhenEvidenceFails(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sha, _ := f.m.FetchBase(ctx, f.repo, "main")
	wt, err := f.m.CreateWorktree(ctx, spec(f, sha))
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := f.m.recordForPath(wt.Path)
	writeFile(t, filepath.Join(wt.Path, ".git"), "gitdir: /elsewhere\n")
	// A file where the evidence directory must go makes saving fail.
	writeFile(t, filepath.Join(f.m.cfg.Root, "evidence"), "block")
	if err := f.m.RemoveWorktree(ctx, wt.Path, true); err == nil || isTaintErr(err) {
		t.Fatalf("err = %v, want evidence failure", err)
	}
	if _, err := os.Lstat(filepath.Join(wt.Path, ".git")); err != nil {
		t.Fatalf("checkout deleted despite missing evidence: %v", err)
	}
	got, err := f.m.readRecord(rec.ID)
	if err != nil || !got.Tainted || !got.EvidencePending {
		t.Fatalf("record = %+v, %v; want tainted with evidence pending", got, err)
	}
	// Restoring .git must not make the checkout usable again.
	writeFile(t, filepath.Join(wt.Path, ".git"), "gitdir: "+f.m.adminDir(rec)+"\n")
	if _, err := f.m.PreserveChanges(ctx, wt.Path); err == nil {
		t.Fatal("checkout reusable after restore while evidence pending")
	}
	// Once evidence can be saved, removal proceeds.
	if err := os.Remove(filepath.Join(f.m.cfg.Root, "evidence")); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RemoveWorktree(ctx, wt.Path, true); err != nil {
		t.Fatalf("remove after evidence saved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.m.cfg.Root, "evidence", rec.ID, "dotgit.json")); err != nil {
		t.Fatalf("evidence missing: %v", err)
	}
}

func TestMirrorPathIsTheFetchedMirror(t *testing.T) {
	f := newFixture(t)
	if _, err := f.m.FetchBase(t.Context(), f.repo, "main"); err != nil {
		t.Fatal(err)
	}
	mirror, err := f.m.MirrorPath(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(mirror) {
		t.Fatalf("mirror path %q is not absolute", mirror)
	}
	if _, err := os.Stat(filepath.Join(mirror, "HEAD")); err != nil {
		t.Fatalf("mirror path does not name the fetched mirror: %v", err)
	}
	if _, err := f.m.MirrorPath(domain.Repository{ID: 0, Owner: "acme", Name: "widgets"}); err == nil {
		t.Fatal("invalid repository must be refused")
	}
}
