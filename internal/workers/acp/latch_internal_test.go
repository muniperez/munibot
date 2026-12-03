package acp

import (
	"context"
	"errors"
	"testing"

	"github.com/muniperez/munibot/internal/workers"
)

// gatedFailingWriter blocks each write until released, then fails it.
type gatedFailingWriter struct{ attempt, release chan struct{} }

func (g gatedFailingWriter) Write([]byte) (int, error) {
	g.attempt <- struct{}{}
	<-g.release
	return 0, errors.New("broken pipe")
}
func (gatedFailingWriter) Close() error { return nil }

func terminalKind(t *testing.T, s *session) workers.ErrorKind {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed == nil {
		t.Fatal("no terminal error latched")
	}
	return s.failed.Kind
}

// Each case drives a real write failure and a cancellation in a barrier-controlled
// order and asserts the first commit decides the terminal error.
func TestTerminalErrorLatchOrdering(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cancelFirst  bool
		ctxEndsFirst bool
		want         workers.ErrorKind
	}{
		{"write failure commits before cancellation", false, false, workers.ErrSessionFailed},
		{"cancellation commits before write failure", true, false, workers.ErrCancelled},
		{"write failing after the caller context ended is cancellation", false, true, workers.ErrCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, endParent := context.WithCancel(t.Context())
			defer endParent()
			gw := gatedFailingWriter{attempt: make(chan struct{}), release: make(chan struct{})}
			c := &conn{stdin: &trackedWriter{w: gw}}
			s := newSession(&Worker{cfg: Config{Provider: "test"}}, c, workers.StartRequest{}, parent)

			written := make(chan struct{})
			go func() { _, _ = c.stdin.Write([]byte("x")); close(written) }()
			<-gw.attempt // the write is in flight and will fail once released
			if tc.ctxEndsFirst {
				endParent()
			}
			if tc.cancelFirst {
				s.fail(workers.ErrCancelled, "session cancelled")
			}
			close(gw.release)
			<-written
			if !tc.cancelFirst {
				s.fail(workers.ErrCancelled, "session cancelled")
			}
			if got := terminalKind(t, s); got != tc.want {
				t.Fatalf("terminal error = %s, want %s", got, tc.want)
			}
		})
	}
}
