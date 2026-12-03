package docker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/workers"
)

type execCapture struct {
	*createEngine
	opts client.ExecCreateOptions
}

func (e *execCapture) ExecCreate(_ context.Context, _ string, o client.ExecCreateOptions) (client.ExecCreateResult, error) {
	e.opts = o
	return client.ExecCreateResult{ID: "exec"}, nil
}

func TestLauncherDoesNotForwardHostOnlyEnv(t *testing.T) {
	t.Setenv("PATH", "/host/only/bin")
	t.Setenv("HOME", "/Users/host")
	t.Setenv("MUNIBOT_TEST_VAR", "kept")
	eng := &execCapture{createEngine: &createEngine{managed: true, attachErr: errors.New("stop")}}
	m := newTestManager(t, eng, Options{WorkspaceDir: "/workspace"})
	_, _ = m.Launcher("sb").Start(context.Background(), workers.LaunchRequest{
		Executable:   "go",
		EnvAllowlist: []string{"PATH", "HOME", "MUNIBOT_TEST_VAR"},
	})
	if !slices.Contains(eng.opts.Env, "MUNIBOT_TEST_VAR=kept") {
		t.Fatalf("env = %v, want allowlisted variable forwarded", eng.opts.Env)
	}
	for _, kv := range eng.opts.Env {
		if strings.HasPrefix(kv, "PATH=") || strings.HasPrefix(kv, "HOME=") {
			t.Fatalf("host-only variable forwarded: %v", eng.opts.Env)
		}
	}
}
