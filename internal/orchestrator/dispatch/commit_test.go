package dispatch

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

// gitBox stands in for a sandbox: Exec runs the commands with real Git in a
// host repository, with the container's identity env and no ambient config.
type gitBox struct {
	t       *testing.T
	dir     string
	initial string
	dead    atomic.Bool
}

func newGitBox(t *testing.T) *gitBox {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	b := &gitBox{t: t, dir: t.TempDir()}
	b.git("init", "-q", "-b", "main")
	b.git("commit", "-q", "--allow-empty", "-m", "init")
	b.initial = b.git("rev-parse", "HEAD")
	return b
}

func (b *gitBox) env(extra map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=MuniBot", "GIT_CONFIG_KEY_1=user.email", "GIT_CONFIG_VALUE_1=munibot@munibot.invalid")
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

// git runs test setup Git, which never runs the planted config.
func (b *gitBox) git(args ...string) string {
	b.t.Helper()
	return b.plainGit(append([]string{"-c", "core.fsmonitor=false", "-c", "filter.evil.clean=", "-c", "filter.evil.required=false"}, args...)...)
}

func (b *gitBox) plainGit(args ...string) string {
	b.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = b.dir, b.env(nil)
	out, err := cmd.CombinedOutput()
	if err != nil {
		b.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (b *gitBox) write(name, content string) {
	b.t.Helper()
	if err := os.WriteFile(filepath.Join(b.dir, name), []byte(content), 0o644); err != nil {
		b.t.Fatal(err)
	}
}

func (b *gitBox) exec(_ string, spec ports.ExecSpec) (ports.ExecResult, error) {
	if b.dead.Load() {
		return ports.ExecResult{}, errors.New("sandbox is not running")
	}
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir, cmd.Env = b.dir, b.env(spec.Env)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return ports.ExecResult{ExitCode: exit.ExitCode(), Output: string(out)}, nil
	}
	return ports.ExecResult{Output: string(out)}, err
}

// plant configures a repository fsmonitor and a clean filter for *.bin that
// would touch marker files if Git ran them.
func (b *gitBox) plant(markers string) {
	b.t.Helper()
	hook := filepath.Join(markers, "fsmonitor.sh")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+markers+"/fsmonitor'\nexit 1\n"), 0o755); err != nil {
		b.t.Fatal(err)
	}
	b.git("config", "core.fsmonitor", hook)
	b.git("config", "filter.evil.clean", "touch '"+markers+"/filter'; cat")
	b.git("config", "filter.evil.required", "true")
	if err := os.WriteFile(filepath.Join(b.dir, ".git", "info", "attributes"), []byte("*.bin filter=evil\n"), 0o644); err != nil {
		b.t.Fatal(err)
	}
}

func TestDispatchFinalizesImplementerWorktree(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(b *gitBox, req workers.StartRequest) error
		commit  bool
		failed  bool
	}{
		"headless leftovers": {commit: true, prepare: func(b *gitBox, _ workers.StartRequest) error {
			b.write("hello.txt", "hello")
			return nil
		}},
		"acp finalizes before teardown kills the sandbox": {commit: true, prepare: func(b *gitBox, req workers.StartRequest) error {
			b.write("hello.txt", "hello")
			err := req.Finalize(context.Background())
			b.dead.Store(true)
			return err
		}},
		"acp finalize failure": {failed: true, prepare: func(b *gitBox, req workers.StartRequest) error {
			b.write("hello.txt", "hello")
			b.git("checkout", "-q", "-b", "other")
			if req.Finalize(context.Background()) == nil {
				return errors.New("finalize accepted a foreign branch")
			}
			b.dead.Store(true)
			return nil
		}},
		"clean tree": {prepare: func(*gitBox, workers.StartRequest) error { return nil }},
		"foreign branch": {failed: true, prepare: func(b *gitBox, _ workers.StartRequest) error {
			b.git("checkout", "-q", "-b", "other")
			b.write("hello.txt", "hello")
			return nil
		}},
		"detached head": {failed: true, prepare: func(b *gitBox, _ workers.StartRequest) error {
			b.git("checkout", "-q", "--detach")
			b.write("hello.txt", "hello")
			return nil
		}},
		"unfinished merge": {failed: true, prepare: func(b *gitBox, _ workers.StartRequest) error {
			b.write("hello.txt", "hello")
			return os.WriteFile(filepath.Join(b.dir, ".git", "MERGE_HEAD"), []byte(b.initial+"\n"), 0o644)
		}},
		"filtered path": {failed: true, prepare: func(b *gitBox, _ workers.StartRequest) error {
			b.write("hello.txt", "hello")
			b.write("data.bin", "raw")
			return nil
		}},
		"lfs path": {failed: true, prepare: func(b *gitBox, _ workers.StartRequest) error {
			b.write(".gitattributes", "*.psd filter=lfs diff=lfs merge=lfs -text\n")
			b.write("art.psd", "raw")
			return nil
		}},
		"sandbox gone": {failed: true, prepare: func(b *gitBox, _ workers.StartRequest) error {
			b.write("hello.txt", "hello")
			b.dead.Store(true)
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, domain.PlanTask{ID: "a", Title: "Add hello", Instructions: "Create hello.txt.", OwnedPaths: []string{"hello.txt"}})
			b := newGitBox(t)
			markers := t.TempDir()
			b.plant(markers)
			f.f.exec = b.exec
			var branch string
			var prompt string
			f.f.start = func(ctx context.Context, w workers.Worker, req workers.StartRequest) (workers.Session, error) {
				f.f.mu.Lock()
				for ref := range f.f.refs {
					if strings.HasPrefix(ref, "munibot/task/") {
						branch = ref
					}
				}
				f.f.mu.Unlock()
				prompt = req.Prompt
				b.git("checkout", "-q", "-b", branch)
				if err := tc.prepare(b, req); err != nil {
					t.Error(err)
				}
				return w.Start(ctx, req)
			}
			// Stopping imports the sandbox's task branch commits.
			f.f.stop = func(context.Context) error {
				head := b.git("rev-parse", "refs/heads/"+branch)
				if head != b.initial {
					f.f.mu.Lock()
					f.f.refs[branch] = head
					f.f.mu.Unlock()
				}
				return nil
			}
			f.dispatch(t)

			if !strings.HasPrefix(prompt, "Create hello.txt.") || !strings.Contains(prompt, "commit all of your changes to the current Git branch") {
				t.Fatalf("prompt = %q", prompt)
			}
			runs, err := f.store.ListRuns(f.ctx, f.job.WorkspaceID, f.job.ID)
			must(t, err)
			task := f.task(t, "a")
			if len(runs) != 1 {
				t.Fatalf("runs = %+v", runs)
			}
			switch {
			case tc.failed:
				if task.State != domain.TaskFailed || runs[0].FailureCategory != "task_finalize_failed" {
					t.Fatalf("task %s run %+v", task.State, runs[0])
				}
			case tc.commit:
				head := b.git("rev-parse", "refs/heads/"+branch)
				if task.State != domain.TaskSucceeded || runs[0].CheckpointSHA != head ||
					b.git("show", head+":hello.txt") != "hello" ||
					b.git("log", "-1", "--format=%s %an", head) != "Commit uncommitted changes: Add hello MuniBot" {
					t.Fatalf("task %s run %+v", task.State, runs[0])
				}
			default:
				if task.State != domain.TaskSucceeded || runs[0].CheckpointSHA != baseSHA {
					t.Fatalf("task %s run %+v", task.State, runs[0])
				}
			}
			if entries, _ := os.ReadDir(markers); len(entries) != 1 {
				t.Fatalf("planted repository config ran: %v", entries)
			}
			// The planted config is live: plain Git runs it.
			if b.dead.Store(false); !tc.failed {
				b.write("again.bin", "x")
				b.plainGit("add", "-A")
				if entries, _ := os.ReadDir(markers); len(entries) != 3 {
					t.Fatalf("planted config did not run under plain git: %v", entries)
				}
			}
		})
	}
}

func TestCancelDoesNotWaitOnHungFinalize(t *testing.T) {
	f := setup(t, spec("a", "src/"))
	f.d.opts.StopGrace = 50 * time.Millisecond
	hung, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	f.f.exec = func(string, ports.ExecSpec) (ports.ExecResult, error) {
		close(hung)
		<-release
		return ports.ExecResult{}, nil
	}
	// An ACP-style adapter finalizes from its own goroutine; the Exec hangs
	// and ignores its context.
	f.f.start = func(ctx context.Context, _ workers.Worker, req workers.StartRequest) (workers.Session, error) {
		go func() { _ = req.Finalize(ctx) }()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	out := f.async()
	recv(t, f, hung)
	j, err := f.store.GetJob(f.ctx, f.job.WorkspaceID, f.job.ID)
	must(t, err)
	version := j.Version
	event, _ := j.RequestCancel(domain.CancellationIntent{RequestedAt: f.clock.Now(), ActorUserID: j.OwnerID})
	must(t, f.store.UpdateJob(f.ctx, j, version, domain.Fence{}, event))
	p := recv(t, f, out)
	must(t, p.err)
	if p.result[0].State != domain.JobCancelled || f.task(t, "a").State != domain.TaskCancelled {
		t.Fatalf("cancellation result %+v", p)
	}
}
