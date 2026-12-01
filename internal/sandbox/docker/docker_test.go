package docker

import (
	"bytes"
	"context"
	"errors"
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

// testImage is a small public image; the worker image is not required to
// exercise the sandbox hardening.
const testImage = "alpine:3.20"

func dockerManager(t *testing.T) (*Manager, *client.Client) {
	t.Helper()
	testcontainers.SkipIfProviderIsNotHealthy(t)
	engine, err := NewEngine()
	if err != nil {
		t.Skipf("docker client: %v", err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if _, err := engine.ImageInspect(ctx, testImage); err != nil {
		rc, err := engine.ImagePull(ctx, testImage, client.ImagePullOptions{})
		if err != nil {
			t.Skipf("pull %s: %v", testImage, err)
		}
		_, _ = io.Copy(io.Discard, rc)
		_ = rc.Close()
	}
	m, err := NewManager(engine, Options{
		Instance:  "test-" + newSuffix()[:8],
		Keepalive: []string{"sleep", "3600"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, engine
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
	m, _ := dockerManager(t)
	ctx := context.Background()
	worktree := realDir(t)
	// The sandbox user must be able to write the worktree; on Linux, bind
	// mounts keep host ownership and t.TempDir is private to the test user.
	if err := os.Chmod(worktree, 0o777); err != nil {
		t.Fatal(err)
	}
	credRoot := realDir(t)
	acct := filepath.Join(credRoot, "acct")
	if err := os.Mkdir(acct, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acct, "token"), []byte("synthetic"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.opts.Credentials = map[string]CredentialHome{"fake": {Root: credRoot, Target: "/home/worker/.fake"}}
	owner := testOwner()
	sb := createSandbox(t, m, ports.SandboxSpec{
		Owner: owner, Image: testImage, WorktreePath: worktree,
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
	m, _ := dockerManager(t)
	sb := createSandbox(t, m, ports.SandboxSpec{Owner: testOwner(), Image: testImage, WorktreePath: realDir(t)})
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
	m, _ := dockerManager(t)
	sb := createSandbox(t, m, ports.SandboxSpec{Owner: testOwner(), Image: testImage, WorktreePath: realDir(t)})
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
