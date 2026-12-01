package hosts

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

// session is one sandboxed planner or reviewer attempt and the resources
// attributed to its run.
type session struct {
	h     *Hosts
	stage stage
	run   domain.Run
	// ctx is the start context; its end classifies the attempt as stopped.
	ctx  context.Context
	tree ports.Worktree
	// treeOwned is set when the checkout belongs to this session.
	treeOwned bool
	box       ports.Sandbox
	// boxAttempted is set once CreateSandbox was called; a lost response
	// may still have created the sandbox.
	boxAttempted bool
	hosted       *hostedSession
	startErr     error

	once sync.Once
	err  error
}

func (s *session) owner() ports.ResourceOwner {
	return ports.ResourceOwner{WorkspaceID: s.run.WorkspaceID, JobID: s.run.JobID, RunID: s.run.ID}
}

// sandbox creates the read-only session sandbox that mounts only the
// selected provider's account home.
func (s *session) sandbox(sel workers.Selection) error {
	spec := s.h.o.Sandbox
	spec.AllowedHosts = append([]string(nil), spec.AllowedHosts...)
	spec.Owner, spec.WorktreePath, spec.ReadOnly = s.owner(), s.tree.Path, true
	spec.Provider, spec.CredentialRef = string(sel.Provider), string(sel.Capabilities.CredentialRef)
	s.boxAttempted = true
	box, err := s.h.d.Sandboxes.CreateSandbox(s.h.guard(s.ctx, s.stage), spec)
	if err != nil {
		return fmt.Errorf("create session sandbox: %w", err)
	}
	s.box = box
	if box.ID == "" || box.Owner != spec.Owner {
		return precondition("sandbox_mismatch", "session sandbox attribution did not match intent")
	}
	return nil
}

// start binds the selected worker to the sandbox and starts (never resumes)
// the session. req.WorkingDir is the host checkout; the worker receives the
// sandbox mount path instead.
func (s *session) start(sel workers.Selection, req workers.StartRequest) (*hostedSession, error) {
	w, err := s.h.d.Binder.Bind(s.ctx, sel, s.box)
	if err != nil {
		return nil, fmt.Errorf("bind worker to sandbox: %w", err)
	}
	if w == nil || w.ID() != sel.Provider {
		return nil, precondition("bind_mismatch", "sandbox binding did not return the selected worker")
	}
	hostDir := req.WorkingDir
	req.WorkingDir = s.h.o.WorkingDir
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if err := s.h.verify(s.ctx, s.stage); err != nil {
		return nil, err
	}
	if err := s.h.updateRun(s.ctx, s.stage.fence, &s.run, func(r *domain.Run) {
		r.Status, r.SandboxID, r.WorktreePath = domain.RunRunning, s.box.ID, s.tree.Path
	}); err != nil {
		return nil, err
	}
	inner, err := w.Start(s.ctx, req)
	if err != nil {
		if inner != nil {
			_ = inner.Close()
		}
		return nil, fmt.Errorf("start selected worker (no fallback): %w", err)
	}
	if inner == nil || inner.Events() == nil {
		return nil, precondition("session_invalid", "selected worker returned no session")
	}
	s.hosted = newHostedSession(inner, s.h.o.WorkingDir, hostDir)
	return s.hosted, nil
}

// finalize releases the session's resources and, only once that is
// confirmed, checkpoints the run and frees its slot. Otherwise the run stays
// open for recovery and the returned error wraps errCleanup. It is
// idempotent.
func (s *session) finalize(ctx context.Context) error {
	s.once.Do(func() {
		var result *workers.SessionResult
		if s.hosted != nil {
			result = s.hosted.result()
		}
		if err := s.release(ctx); err != nil {
			s.err = err
		} else if s.hosted != nil {
			result = s.hosted.result()
		}
		if s.err == nil {
			status, category := outcome(s.ctx, result, s.startErr)
			if err := s.h.finish(ctx, s.stage.fence, &s.run, status, category); err != nil {
				s.err = fmt.Errorf("%w: checkpoint attempt: %w", errCleanup, err)
			}
		}
		if s.err != nil {
			s.h.d.Logger.Warn("session cleanup not confirmed; attempt left for recovery",
				"job_id", s.run.JobID.String(), "run_id", s.run.ID.String(), "kind", s.run.Kind, "error", s.err)
		}
	})
	return s.err
}

// release closes the session, stops and removes its sandbox, then removes
// an owned checkout.
func (s *session) release(ctx context.Context) error {
	if s.hosted != nil {
		if err := s.hosted.Close(); err != nil {
			s.h.d.Logger.Warn("adapter session close reported an error", "run_id", s.run.ID.String(), "error", err)
		}
	}
	box := s.box
	if s.boxAttempted && box.ID == "" {
		found, err := s.h.attributed(ctx, func(o ports.ResourceOwner) bool { return o == s.owner() })
		if err != nil {
			return fmt.Errorf("%w: %w", errCleanup, err)
		}
		if len(found) > 1 {
			return fmt.Errorf("%w: ambiguous session sandbox", errCleanup)
		}
		if len(found) == 1 {
			box = found[0]
		}
	}
	if box.ID != "" {
		if err := s.h.d.Sandboxes.StopSandbox(ctx, box.ID, s.h.o.StopGrace); err != nil {
			return fmt.Errorf("%w: stop session sandbox: %w", errCleanup, err)
		}
		if err := s.h.d.Sandboxes.RemoveSandbox(ctx, box.ID); err != nil {
			return fmt.Errorf("%w: remove session sandbox: %w", errCleanup, err)
		}
	}
	if s.hosted != nil {
		// The session's processes are gone with the sandbox, so its event
		// stream ends.
		if err := s.hosted.wait(ctx); err != nil {
			return fmt.Errorf("%w: session events did not end: %w", errCleanup, err)
		}
	}
	if s.treeOwned {
		// Sessions mount the checkout read-only, so it holds no changes.
		if err := s.h.d.Worktrees.RemoveWorktree(ctx, s.tree.Path, false); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("%w: remove session checkout: %w", errCleanup, err)
		}
		s.treeOwned = false
	}
	return nil
}

// attributed lists sandboxes whose owner matches.
func (h *Hosts) attributed(ctx context.Context, match func(ports.ResourceOwner) bool) ([]ports.Sandbox, error) {
	boxes, err := h.d.Sandboxes.ListSandboxes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list sandboxes: %w", err)
	}
	var out []ports.Sandbox
	for _, b := range boxes {
		if match(b.Owner) {
			if b.ID == "" {
				return nil, errors.New("attributed sandbox has no ID")
			}
			out = append(out, b)
		}
	}
	return out, nil
}

// hostedSession forwards a sandboxed session's events, translating
// sandbox paths in permission requests to the host checkout so policy
// evaluates them against the real worktree, and records the terminal
// result.
type hostedSession struct {
	inner           workers.Session
	container, host string
	out             chan workers.Event
	stop            chan struct{}
	done            chan struct{}

	mu       sync.Mutex
	terminal *workers.SessionResult

	closeOnce sync.Once
	closeErr  error
}

var _ workers.Session = (*hostedSession)(nil)

func newHostedSession(inner workers.Session, container, host string) *hostedSession {
	s := &hostedSession{
		inner: inner, container: container, host: host,
		out: make(chan workers.Event), stop: make(chan struct{}), done: make(chan struct{}),
	}
	go s.forward()
	return s
}

func (s *hostedSession) forward() {
	defer close(s.done)
	defer close(s.out)
	stopped := false
	for ev := range s.inner.Events() {
		if ev.Kind == workers.EventSessionFinished && ev.Result != nil {
			r := *ev.Result
			s.mu.Lock()
			s.terminal = &r
			s.mu.Unlock()
		}
		if ev.Permission != nil {
			p := *ev.Permission
			p.Resource = s.hostPath(p.Resource)
			ev.Permission = &p
		}
		if stopped {
			continue
		}
		select {
		case s.out <- ev:
		case <-s.stop:
			stopped = true
		}
	}
}

// hostPath maps a path under the sandbox mount to the host checkout. Other
// paths are unchanged, so policy still sees them outside the worktree.
func (s *hostedSession) hostPath(resource string) string {
	if resource == s.container {
		return s.host
	}
	if rest, ok := strings.CutPrefix(resource, s.container+"/"); ok {
		return filepath.Join(s.host, filepath.FromSlash(rest))
	}
	return resource
}

func (s *hostedSession) result() *workers.SessionResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminal
}

func (s *hostedSession) wait(ctx context.Context) error {
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *hostedSession) ID() workers.SessionID        { return s.inner.ID() }
func (s *hostedSession) Events() <-chan workers.Event { return s.out }
func (s *hostedSession) RespondPermission(ctx context.Context, id string, d workers.PermissionDecision) error {
	return s.inner.RespondPermission(ctx, id, d)
}
func (s *hostedSession) Cancel(ctx context.Context, reason workers.CancelReason) error {
	return s.inner.Cancel(ctx, reason)
}

// Close closes the adapter session and stops forwarding; it is idempotent.
func (s *hostedSession) Close() error {
	s.closeOnce.Do(func() {
		close(s.stop)
		s.closeErr = s.inner.Close()
	})
	return s.closeErr
}
