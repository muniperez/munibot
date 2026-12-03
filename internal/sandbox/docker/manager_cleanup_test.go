package docker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/ports"
)

// stalledRemoveEngine fails to start the container, and its removal stalls
// until the caller's context ends.
type stalledRemoveEngine struct{ createEngine }

func (e *stalledRemoveEngine) ContainerStart(context.Context, string, client.ContainerStartOptions) (client.ContainerStartResult, error) {
	return client.ContainerStartResult{}, errors.New("start failed")
}

func (e *stalledRemoveEngine) ContainerRemove(ctx context.Context, _ string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	<-ctx.Done()
	return client.ContainerRemoveResult{}, ctx.Err()
}

func TestFailedStartCleanupIsBoundedAndUncertain(t *testing.T) {
	old := cleanupTimeout
	cleanupTimeout = 50 * time.Millisecond
	t.Cleanup(func() { cleanupTimeout = old })
	m := newTestManager(t, &stalledRemoveEngine{}, Options{})
	owner := ports.ResourceOwner{WorkspaceID: testOwner().WorkspaceID, RunID: testOwner().RunID}

	done := make(chan error, 1)
	go func() {
		_, err := m.CreateSandbox(context.Background(), ports.SandboxSpec{Owner: owner, Image: testImageRef, ReadOnly: true})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrCleanupUncertain) {
			t.Fatalf("err = %v, want cleanup uncertain", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("failed-start cleanup is not bounded")
	}
}
