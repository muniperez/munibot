package acp

import (
	"context"
	"errors"
	"testing"
)

type failingWriteCloser struct{}

func (failingWriteCloser) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }
func (failingWriteCloser) Close() error              { return nil }

func TestTrackedWriterOrdersFailureAgainstCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	failedFirst := &trackedWriter{w: failingWriteCloser{}, ctx: ctx}
	_, _ = failedFirst.Write([]byte("x"))
	cancel()
	if !failedFirst.failed.Load() {
		t.Fatal("a write failure before cancellation was not recorded")
	}

	cancelledFirst := &trackedWriter{w: failingWriteCloser{}, ctx: ctx}
	_, _ = cancelledFirst.Write([]byte("x"))
	if cancelledFirst.failed.Load() {
		t.Fatal("a write failure after cancellation must not be recorded")
	}
}
