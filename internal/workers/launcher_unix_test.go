//go:build darwin || linux

package workers_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

func TestLocalLauncherStdioAndAllowlist(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MUNIBOT_TEST_ALLOWED", "yes")
	t.Setenv("MUNIBOT_TEST_EXCLUDED", "synthetic-secret")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p, err := (workers.LocalLauncher{}).Start(ctx, workers.LaunchRequest{
		Executable: "/bin/sh", WorkingDir: dir,
		Args:         []string{"-c", `read -r line; printf '%s\n%s\n%s\n' "$line" "$MUNIBOT_TEST_ALLOWED" "$MUNIBOT_TEST_EXCLUDED"; printf diagnostic >&2`},
		EnvAllowlist: []string{"MUNIBOT_TEST_ALLOWED"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Kill(); _ = p.Wait() }()
	if _, err := io.WriteString(p.Stdin(), "input\n"); err != nil {
		t.Fatal(err)
	}
	if err := p.Stdin().Close(); err != nil {
		t.Fatal(err)
	}
	stdout, err := io.ReadAll(p.Stdout())
	if err != nil || string(stdout) != "input\nyes\n\n" {
		t.Fatal("child did not receive stdin or inherited an unapproved variable")
	}
	stderr, err := io.ReadAll(p.Stderr())
	if err != nil || string(stderr) != "diagnostic" {
		t.Fatalf("child stderr was not connected: %v", err)
	}
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestLocalLauncherCancellationClosesChildPipes(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p, err := (workers.LocalLauncher{}).Start(ctx, workers.LaunchRequest{
		Executable: "/bin/sh", WorkingDir: dir,
		Args: []string{"-c", `/bin/sleep 60 & printf 'ready\n'; wait`},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Kill(); _ = p.Wait() }()
	_ = p.Stdin().Close()
	stopped := make(chan error, 1)
	go func() {
		r := bufio.NewReader(p.Stdout())
		line, err := r.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "ready" {
			stopped <- errors.New("child did not get ready")
			return
		}
		cancel()
		if _, err := io.Copy(io.Discard, r); err != nil {
			stopped <- err
			return
		}
		_, err = io.Copy(io.Discard, p.Stderr())
		stopped <- err
	}()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not stop the descendant holding stdio open")
	}
	if err := p.Wait(); !errors.Is(err, workers.ErrSessionFailed) {
		t.Fatalf("killed process: %v", err)
	}
	if err := p.Kill(); err != nil {
		t.Fatalf("repeated kill: %v", err)
	}
}
