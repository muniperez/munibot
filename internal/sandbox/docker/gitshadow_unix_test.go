//go:build unix

package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// A FIFO planted in the sandbox's Git metadata must be refused, not block
// the import (and so StopSandbox) forever.
func TestImportGitRefusesFIFOs(t *testing.T) {
	root := realDir(t)
	_, worktree := gitLinkedWorktree(t, root)
	m := newTestManager(t, nopEngine{}, Options{WorktreeRoot: root})
	got, err := m.buildCreate(ports.SandboxSpec{Owner: testOwner(), Image: testImageRef, WorktreePath: worktree})
	if err != nil {
		t.Fatal(err)
	}
	name := got.Config.Labels[LabelGit]
	shadow := filepath.Join(m.shadowDir(name), "git")
	ref := filepath.Join(shadow, "refs", "heads", "munibot", "task", "x")
	if err := os.Remove(ref); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(ref), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(ref, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.importGit(ctx, name) }()
	select {
	case err := <-done:
		if !errors.Is(err, domain.ErrPermissionDenied) {
			t.Fatalf("FIFO ref import err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("import blocked on a FIFO ref")
	}

	obj := filepath.Join(shadow, "objects", "pack", "pack-x.pack")
	if err := syscall.Mkfifo(obj, 0o600); err != nil {
		t.Fatal(err)
	}
	if f, err := openRegular(obj); err == nil || !errors.Is(err, domain.ErrPermissionDenied) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("openRegular(FIFO) err = %v", err)
	}
}
