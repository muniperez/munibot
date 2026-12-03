package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

// testImage is a small public Alpine image with Git; the worker image is
// not required to exercise the sandbox hardening. Sandboxes require digest
// references, so tests use the pulled image's repo digest.
const testImage = "alpine/git:v2.47.2"

// dockerManager returns a manager rooted at a fresh worktree root, plus the
// digest reference of the test image.
func dockerManager(t *testing.T) (m *Manager, root, image string) {
	t.Helper()
	engine := dockerEngine(t)
	image = testImageDigest(t, engine)
	root = realDir(t)
	m, err := NewManager(engine, Options{
		WorktreeRoot: root,
		Instance:     "test-" + newSuffix()[:8],
		Keepalive:    []string{"sleep", "3600"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, root, image
}

// dockerEngine connects to Docker, skipping the test when it is unavailable.
func dockerEngine(t *testing.T) *client.Client {
	t.Helper()
	if !requireDocker() {
		testcontainers.SkipIfProviderIsNotHealthy(t)
	}
	engine, err := NewEngine()
	if err != nil {
		skipDocker(t, "docker client: %v", err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	if _, err := engine.Ping(context.Background(), client.PingOptions{}); err != nil {
		skipDocker(t, "docker ping: %v", err)
	}
	return engine
}

// requireDocker reports whether REQUIRE_DOCKER_TESTS=1 turns Docker test
// skips into failures, as in CI.
func requireDocker() bool { return os.Getenv("REQUIRE_DOCKER_TESTS") == "1" }

func skipDocker(t *testing.T, format string, args ...any) {
	t.Helper()
	if requireDocker() {
		t.Fatalf("REQUIRE_DOCKER_TESTS=1: "+format, args...)
	}
	t.Skipf(format, args...)
}

// testImageDigest pulls the test image if needed and returns its digest
// reference.
func testImageDigest(t *testing.T, engine *client.Client) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if _, err := engine.ImageInspect(ctx, testImage); err != nil {
		rc, err := engine.ImagePull(ctx, testImage, client.ImagePullOptions{})
		if err != nil {
			skipDocker(t, "pull %s: %v", testImage, err)
		}
		_, _ = io.Copy(io.Discard, rc)
		_ = rc.Close()
	}
	inspect, err := engine.ImageInspect(ctx, testImage)
	if err != nil || len(inspect.RepoDigests) == 0 {
		skipDocker(t, "no repo digest for %s: %v", testImage, err)
	}
	return inspect.RepoDigests[0]
}

// writableWorktree creates a worktree the sandbox user can write; on Linux,
// bind mounts keep host ownership and t.TempDir is private to the test user.
func writableWorktree(t *testing.T, root string) string {
	t.Helper()
	w := subdir(t, root, "worktrees/"+newSuffix()[:8])
	if err := os.Chmod(w, 0o777); err != nil {
		t.Fatal(err)
	}
	return w
}

func createSandbox(t *testing.T, m *Manager, spec ports.SandboxSpec) ports.Sandbox {
	t.Helper()
	ctx := context.Background()
	sb, err := m.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.RemoveSandbox(context.Background(), sb.ID); err != nil {
			t.Errorf("remove sandbox: %v", err)
		}
	})
	return sb
}

func run(t *testing.T, m *Manager, id string, argv ...string) ports.ExecResult {
	t.Helper()
	res, err := m.Exec(context.Background(), id, ports.ExecSpec{Argv: argv, Timeout: time.Minute})
	if err != nil {
		t.Fatalf("exec %v: %v", argv, err)
	}
	return res
}

func TestDockerSandboxIsolation(t *testing.T) {
	m, root, image := dockerManager(t)
	ctx := context.Background()
	worktree := writableWorktree(t, root)
	credRoot := realDir(t)
	acct := filepath.Join(credRoot, "acct")
	if err := os.Mkdir(acct, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acct, "token"), []byte("synthetic"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.opts.Credentials = map[string]CredentialHome{"fake": {Root: credRoot, Target: "/home/worker/.fake"}}
	m.res.credRoots = map[string]string{"fake": credRoot}
	owner := testOwner()
	sb := createSandbox(t, m, ports.SandboxSpec{
		Owner: owner, Image: image, WorktreePath: worktree,
		Provider: "fake", CredentialRef: "acct",
		Limits: ports.SandboxLimits{CPUs: 0.5, MemoryMiB: 256, PIDs: 64},
	})

	if out := run(t, m, sb.ID, "id", "-u").Output; strings.TrimSpace(out) != "1000" {
		t.Fatalf("uid = %q", out)
	}
	status := run(t, m, sb.ID, "cat", "/proc/self/status").Output
	if !strings.Contains(status, "CapEff:\t0000000000000000") || !strings.Contains(status, "NoNewPrivs:\t1") {
		t.Fatalf("capabilities not dropped:\n%s", status)
	}
	if res := run(t, m, sb.ID, "touch", "/etc/x"); res.ExitCode == 0 {
		t.Fatal("root filesystem is writable")
	}
	if res := run(t, m, sb.ID, "touch", "/workspace/out"); res.ExitCode != 0 {
		t.Fatalf("worktree not writable: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(worktree, "out")); err != nil {
		t.Fatalf("worktree write not visible on host: %v", err)
	}
	if res := run(t, m, sb.ID, "cat", "/home/worker/.fake/token"); res.Output != "synthetic" {
		t.Fatalf("credential not readable: %+v", res)
	}
	if res := run(t, m, sb.ID, "touch", "/home/worker/.fake/new"); res.ExitCode == 0 {
		t.Fatal("credential home is writable")
	}
	if res := run(t, m, sb.ID, "touch", "/tmp/x", "/home/worker/x"); res.ExitCode != 0 {
		t.Fatalf("tmpfs not writable: %+v", res)
	}
	if out := run(t, m, sb.ID, "cat", "/proc/net/route").Output; strings.Count(strings.TrimSpace(out), "\n") != 0 {
		t.Fatalf("sandbox has IPv4 routes:\n%s", out)
	}
	if res := run(t, m, sb.ID, "ls", "/var/run/docker.sock"); res.ExitCode == 0 {
		t.Fatal("docker socket is reachable")
	}
	if out := run(t, m, sb.ID, "cat", "/sys/fs/cgroup/pids.max").Output; strings.TrimSpace(out) != "64" {
		t.Fatalf("pids.max = %q", out)
	}

	res, err := m.Exec(ctx, sb.ID, ports.ExecSpec{Argv: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}})
	if err != nil || res.ExitCode != 3 || !strings.Contains(res.Output, "out") || !strings.Contains(res.Output, "err") {
		t.Fatalf("exec result = %+v, %v", res, err)
	}
	res, err = m.Exec(ctx, sb.ID, ports.ExecSpec{Argv: []string{"head", "-c", "4096", "/dev/zero"}, MaxOutputBytes: 100})
	if err != nil || len(res.Output) != 100 || !res.Truncated {
		t.Fatalf("bounded output: len=%d truncated=%v err=%v", len(res.Output), res.Truncated, err)
	}

	list, err := m.ListSandboxes(ctx)
	if err != nil || len(list) != 1 || list[0].ID != sb.ID || list[0].Owner != owner {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if err := m.StopSandbox(ctx, sb.ID, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.StopSandbox(ctx, sb.ID, time.Second); err != nil {
		t.Fatalf("second stop: %v", err)
	}
	if _, err := m.Exec(ctx, sb.ID, ports.ExecSpec{Argv: []string{"true"}}); !errors.Is(err, domain.ErrFailedPrecondition) {
		t.Fatalf("exec on stopped sandbox err = %v", err)
	}
}

func TestDockerExecTimeoutKillsSandbox(t *testing.T) {
	m, root, image := dockerManager(t)
	sb := createSandbox(t, m, ports.SandboxSpec{Owner: testOwner(), Image: image, WorktreePath: writableWorktree(t, root)})
	res, err := m.Exec(context.Background(), sb.ID, ports.ExecSpec{Argv: []string{"sleep", "60"}, Timeout: 500 * time.Millisecond})
	if err != nil || !res.TimedOut {
		t.Fatalf("result = %+v, %v", res, err)
	}
	running, err := m.managedRunning(context.Background(), sb.ID)
	if err != nil || running {
		t.Fatalf("sandbox still running after timeout: %v", err)
	}
}

func TestDockerLauncherStdio(t *testing.T) {
	m, root, image := dockerManager(t)
	sb := createSandbox(t, m, ports.SandboxSpec{Owner: testOwner(), Image: image, WorktreePath: writableWorktree(t, root)})
	t.Setenv("MUNIBOT_SANDBOX_TEST", "allowed")
	t.Setenv("MUNIBOT_SANDBOX_HIDDEN", "hidden")
	l := m.Launcher(sb.ID)

	p, err := l.Start(context.Background(), workers.LaunchRequest{
		Executable: "sh", Args: []string{"-c", `cat; echo "env=$MUNIBOT_SANDBOX_TEST/$MUNIBOT_SANDBOX_HIDDEN"; pwd >&2`},
		EnvAllowlist: []string{"MUNIBOT_SANDBOX_TEST"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(p.Stdin(), "hello\n"); err != nil {
		t.Fatal(err)
	}
	if err := p.Stdin().Close(); err != nil {
		t.Fatal(err)
	}
	stdout, stderr := drain(t, p)
	if err := p.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if stdout != "hello\nenv=allowed/\n" || stderr != "/workspace\n" {
		t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
	}

	p, err = l.Start(context.Background(), workers.LaunchRequest{Executable: "/bin/false"})
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Stdin().Close()
	drain(t, p)
	var exit *ExitError
	if err := p.Wait(); !errors.Is(err, workers.ErrSessionFailed) || !errors.As(err, &exit) || exit.Code != 1 {
		t.Fatalf("wait err = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	p, err = l.Start(ctx, workers.LaunchRequest{Executable: "sleep", Args: []string{"60"}})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	_ = p.Stdin().Close()
	done := make(chan error, 1)
	go func() { drain(t, p); done <- p.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled process reported success")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("cancellation did not stop the process")
	}
	if err := p.Kill(); err != nil {
		t.Fatalf("repeat kill: %v", err)
	}
	if _, err := l.Start(context.Background(), workers.LaunchRequest{Executable: "true"}); !errors.Is(err, workers.ErrProviderUnavailable) {
		t.Fatalf("start in killed sandbox err = %v", err)
	}
}

func TestDockerLinkedWorktreeGit(t *testing.T) {
	m, root, image := dockerManager(t)
	if os.Getuid() != 0 {
		// Run as the test user, as the daemon does, so the sandbox can
		// write its private Git dir and the worktree on Linux.
		m.opts.User = fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
		ids, err := parseUser(m.opts.User)
		if err != nil {
			t.Fatal(err)
		}
		m.res.ids = ids
	}
	mirror, worktree := gitLinkedWorktree(t, root)
	sb := createSandbox(t, m, ports.SandboxSpec{Owner: testOwner(), Image: image, WorktreePath: worktree})
	for _, argv := range [][]string{
		{"git", "rev-parse", "--abbrev-ref", "HEAD"},
		{"git", "status", "--porcelain"},
		{"git", "log", "--oneline", "-1"},
	} {
		if res := run(t, m, sb.ID, argv...); res.ExitCode != 0 {
			t.Fatalf("%v: %+v", argv, res)
		}
	}
	if out := run(t, m, sb.ID, "git", "rev-parse", "--abbrev-ref", "HEAD").Output; strings.TrimSpace(out) != "munibot/task/x" {
		t.Fatalf("branch = %q", out)
	}
	mirrorRef := func(ref string) string {
		out, err := runGit(context.Background(), "--git-dir", mirror, "rev-parse", ref)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	base, main := mirrorRef("refs/heads/munibot/task/x"), mirrorRef("refs/heads/main")

	// Implementers commit inside the sandbox; only the task branch is
	// imported into the mirror, and only once the sandbox stops.
	if res := run(t, m, sb.ID, "sh", "-c", "echo hi > f.txt && git add f.txt && git commit -q -m work && git update-ref refs/heads/main HEAD"); res.ExitCode != 0 {
		t.Fatalf("commit in sandbox: %+v", res)
	}
	// A plain commit uses the sandbox's bot identity.
	if out := run(t, m, sb.ID, "git", "log", "-1", "--format=%an <%ae> %cn <%ce>").Output; strings.TrimSpace(out) != "MuniBot <munibot@munibot.invalid> MuniBot <munibot@munibot.invalid>" {
		t.Fatalf("identity = %q", out)
	}
	head := strings.TrimSpace(run(t, m, sb.ID, "git", "rev-parse", "HEAD").Output)
	if head == base || mirrorRef("refs/heads/munibot/task/x") != base {
		t.Fatalf("head=%s base=%s: mirror changed before stop", head, base)
	}
	if err := m.StopSandbox(context.Background(), sb.ID, time.Second); err != nil {
		t.Fatal(err)
	}
	if mirrorRef("refs/heads/munibot/task/x") != head || mirrorRef("refs/heads/main") != main {
		t.Fatal("stop did not import only the task branch")
	}
}

func drain(t *testing.T, p workers.Process) (string, string) {
	t.Helper()
	var errBuf bytes.Buffer
	errDone := make(chan struct{})
	go func() { _, _ = io.Copy(&errBuf, p.Stderr()); close(errDone) }()
	out, err := io.ReadAll(p.Stdout())
	<-errDone
	if err != nil {
		t.Errorf("read stdout: %v", err)
	}
	return string(out), errBuf.String()
}
