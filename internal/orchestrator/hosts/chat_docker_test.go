package hosts

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/recovery"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
	"github.com/muniperez/munibot/internal/sandbox/docker"
	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/fake"
	"github.com/muniperez/munibot/internal/workers/headless"
)

const dockerTestImage = "alpine/git:v2.47.2"

func dockerOrSkip(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("REQUIRE_DOCKER_TESTS") == "1" {
		t.Fatalf("REQUIRE_DOCKER_TESTS=1: "+format, args...)
	}
	t.Skipf(format, args...)
}

// chatDockerManager returns a Docker sandbox manager with an isolated
// credential home for the fake provider's test account, and the test
// image's digest reference.
func chatDockerManager(t *testing.T) (*docker.Manager, string) {
	t.Helper()
	engine, err := docker.NewEngine()
	if err != nil {
		dockerOrSkip(t, "docker client: %v", err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if _, err := engine.Ping(ctx, client.PingOptions{}); err != nil {
		dockerOrSkip(t, "docker ping: %v", err)
	}
	if _, err := engine.ImageInspect(ctx, dockerTestImage); err != nil {
		rc, err := engine.ImagePull(ctx, dockerTestImage, client.ImagePullOptions{})
		if err != nil {
			dockerOrSkip(t, "pull %s: %v", dockerTestImage, err)
		}
		_, _ = io.Copy(io.Discard, rc)
		_ = rc.Close()
	}
	inspect, err := engine.ImageInspect(ctx, dockerTestImage)
	if err != nil || len(inspect.RepoDigests) == 0 {
		dockerOrSkip(t, "no repo digest for %s: %v", dockerTestImage, err)
	}
	dir := func() string {
		d, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	creds := dir()
	if err := os.Mkdir(filepath.Join(creds, string(account)), 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := docker.NewManager(engine, docker.Options{
		WorktreeRoot: dir(),
		Instance:     "chat-" + strings.ReplaceAll(t.Name(), "/", "-")[:8] + "-" + time.Now().Format("150405.000"),
		Keepalive:    []string{"sleep", "3600"},
		Credentials:  map[string]docker.CredentialHome{string(fake.Provider): {Root: creds, Target: "/home/munibot/.fake"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, inspect.RepoDigests[0]
}

// shellBinder binds a headless worker whose "CLI" is a shell script that
// reads the prompt and answers in the neutral JSON-lines schema, run only
// through the sandbox's launcher.
type shellBinder struct{ m *docker.Manager }

func (b shellBinder) Bind(_ context.Context, sel workers.Selection, box ports.Sandbox) (workers.Worker, error) {
	line := func(v map[string]string) string {
		raw, _ := json.Marshal(v)
		return "'" + string(raw) + "'"
	}
	script := strings.Join([]string{
		"read prompt",
		"echo " + line(map[string]string{"type": "session", "session_id": "s1"}),
		`printf '{"type":"message","text":"pwd=%s prompt=%s"}\n' "$(pwd)" "$prompt"`,
		"echo " + line(map[string]string{"type": "result", "outcome": "success"}),
	}, "; ")
	return headless.New(headless.Spec{
		Provider: sel.Provider, Transport: sel.Transport, CredentialRef: sel.Capabilities.CredentialRef,
		Executable: "/bin/sh", Launcher: b.m.Launcher(box.ID), ProbeDir: "/workspace",
		ProbeArgs: []string{"-c", "echo 1.0"},
		ParseProbe: func(out headless.ProbeOutput) (headless.ProbeResult, error) {
			if out.Err != nil {
				return headless.ProbeResult{}, out.Err
			}
			return headless.ProbeResult{CLIVersion: strings.TrimSpace(string(out.Stdout)), Authentication: workers.Supported}, nil
		},
		AcceptVersion: func(v string) bool { return v == "1.0" },
		BuildCommand: func(r headless.CommandRequest) (headless.Command, error) {
			return headless.Command{Args: []string{"-c", script}, Stdin: []byte(r.Prompt + "\n")}, nil
		},
	})
}

func TestDockerChatTurnRunsInJoblessSandbox(t *testing.T) {
	m, image := chatDockerManager(t)
	f := newFixture(t, domain.JobPlanning)
	h, err := New(Dependencies{
		Store: f.store, Worktrees: f.trees, Sandboxes: m, Binder: shellBinder{m},
		Router: fakeRouter{}, Clock: f.clock,
		Limits: func(domain.WorkerRoute) (ports.SlotLimits, error) { return ports.SlotLimits{Global: 1}, nil }, IDs: f.ids, Logger: slog.New(slog.DiscardHandler),
	}, Options{Sandbox: ports.SandboxSpec{Image: image}, CleanupTimeout: 30 * time.Second})
	f.must(err)
	run := f.chatRun()
	t.Cleanup(func() { _ = h.ReleaseChat(context.Background(), run) })

	ctx, cancel := context.WithTimeout(f.ctx, 2*time.Minute)
	defer cancel()
	sess, err := h.StartChat(ctx, run, chatRequest(f, run))
	f.must(err)
	var text string
	for ev := range sess.Events() {
		if ev.Kind == workers.EventAssistantMessage {
			text += ev.Text
		}
	}
	f.must(sess.Close())
	if text != "pwd=/workspace prompt=hello" {
		t.Fatalf("reply = %q", text)
	}

	boxes, err := m.ListSandboxes(ctx)
	f.must(err)
	var mine []ports.Sandbox
	for _, b := range boxes {
		if b.Owner.RunID == run.ID {
			mine = append(mine, b)
		}
	}
	if len(mine) != 1 || mine[0].Owner != ChatOwner(run) {
		t.Fatalf("attributed chat sandboxes = %+v", mine)
	}
	f.must(h.ReleaseChat(ctx, run))
	boxes, err = m.ListSandboxes(ctx)
	f.must(err)
	for _, b := range boxes {
		if b.Owner.RunID == run.ID {
			t.Fatalf("chat sandbox %s survived release", b.ID)
		}
	}
}

type noWorktrees struct{}

func (noWorktrees) CreateWorktree(context.Context, ports.WorktreeSpec) (ports.Worktree, error) {
	return ports.Worktree{}, domain.ErrFailedPrecondition
}
func (noWorktrees) RemoveWorktree(context.Context, string, bool) error      { return nil }
func (noWorktrees) ListWorktrees(context.Context) ([]ports.Worktree, error) { return nil, nil }

func TestDockerRecoveryReclaimsOrphanedChatSandbox(t *testing.T) {
	m, image := chatDockerManager(t)
	clock := portstest.NewClock(time.Now())
	store := portstest.NewStore(clock)
	ids := &portstest.IDs{}
	owner := ports.ResourceOwner{WorkspaceID: ports.NewID[domain.WorkspaceID](ids), RunID: ports.NewID[domain.RunID](ids)}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	box, err := m.CreateSandbox(ctx, ports.SandboxSpec{Image: image, Owner: owner, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.RemoveSandbox(context.Background(), box.ID) })

	r, err := recovery.New(recovery.Dependencies{
		Store: store, Scanner: store.Recovery(), Queue: store, Sandboxes: m, Worktrees: noWorktrees{},
		Clock: clock, Logger: slog.New(slog.DiscardHandler),
	}, recovery.Options{Holder: recovery.HolderID("recovery", "boot"), Boot: "boot", Retention: time.Hour, LaunchGrace: -1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Pass(ctx, true); err != nil {
		t.Fatal(err)
	}
	boxes, err := m.ListSandboxes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range boxes {
		if b.ID == box.ID {
			t.Fatal("orphaned chat sandbox was not reclaimed")
		}
	}
}
