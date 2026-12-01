package hosts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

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
	// boxReleased is set once the sandbox and session are confirmed gone.
	boxReleased bool
	hosted      *hostedSession
	startErr    error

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
	box, err := func() (ports.Sandbox, error) {
		end, err := s.h.beginLaunch(s.ctx, spec.Owner)
		if err != nil {
			return ports.Sandbox{}, fmt.Errorf("record launch intent: %w", err)
		}
		settled := false
		defer func() { end(settled) }()
		box, err := s.h.d.Sandboxes.CreateSandbox(s.h.guard(s.ctx, s.stage), spec)
		settled = err == nil
		return box, err
	}()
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
		r.Status, r.SandboxID = domain.RunRunning, s.box.ID
		if s.treeOwned {
			// Only the owning run records the checkout, so recovery's
			// attribution check matches it.
			r.WorktreePath = s.tree.Path
		}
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
	s.hosted = newHostedSession(s.ctx, inner, s.h.o.WorkingDir, hostDir, s.h.o.CleanupTimeout, s.h.d.Logger)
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

// release releases the session's sandbox, then removes an owned checkout.
func (s *session) release(ctx context.Context) error {
	if err := s.releaseSandbox(ctx); err != nil {
		return err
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

// releaseSandbox closes the adapter session and, independently of that
// close, stops and removes the sandbox; then it waits, bounded by ctx, for
// the adapter close and the event stream to end. It is idempotent once
// confirmed.
func (s *session) releaseSandbox(ctx context.Context) error {
	if s.boxReleased {
		return nil
	}
	if s.hosted != nil {
		s.hosted.startClose()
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
		if err := s.hosted.awaitClose(ctx); err != nil {
			s.h.d.Logger.Warn("adapter session close reported an error", "run_id", s.run.ID.String(), "error", err)
			if ctx.Err() != nil {
				return fmt.Errorf("%w: adapter session did not close: %w", errCleanup, err)
			}
		}
		// The session's processes are gone with the sandbox, so its event
		// stream ends.
		if err := s.hosted.wait(ctx); err != nil {
			return fmt.Errorf("%w: session events did not end: %w", errCleanup, err)
		}
	}
	s.boxReleased = true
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
	// ctx is the session's start context; when it ends, forwarding stops
	// so the consumer reaches its bounded cleanup.
	ctx             context.Context
	inner           workers.Session
	container, host string
	out             chan workers.Event
	stop            chan struct{}
	done            chan struct{}

	mu       sync.Mutex
	terminal *workers.SessionResult
	// drainAbandoned is set when the drain timed out before the stream
	// closed, so a missing terminal result is not conclusive.
	drainAbandoned bool

	closeTimeout time.Duration
	// drainTimeout bounds how long the adapter's event stream is drained
	// after forwarding stops; log reports an abandoned drain.
	drainTimeout time.Duration
	log          *slog.Logger
	closeOnce    sync.Once
	closed       chan struct{}
	closeErr     error
}

var _ workers.Session = (*hostedSession)(nil)

func newHostedSession(ctx context.Context, inner workers.Session, container, host string, closeTimeout time.Duration, log *slog.Logger) *hostedSession {
	s := &hostedSession{
		ctx: ctx, inner: inner, container: container, host: host, closeTimeout: closeTimeout,
		drainTimeout: closeTimeout, log: log,
		out: make(chan workers.Event), stop: make(chan struct{}), done: make(chan struct{}),
		closed: make(chan struct{}),
	}
	go s.forward()
	return s
}

func (s *hostedSession) forward() {
	defer close(s.done)
	forwarding := true
	// Once forwarding stops the stream is only drained, and only for
	// drainTimeout: an adapter that never closes its stream must not leak
	// this goroutine.
	var drainExpired <-chan time.Time
	var drain *time.Timer
	stopForwarding := func() {
		if forwarding {
			close(s.out)
			forwarding = false
			drain = time.NewTimer(s.drainTimeout)
			drainExpired = drain.C
		}
	}
	defer func() {
		if drain != nil {
			drain.Stop()
		}
	}()
	defer stopForwarding()
	in, stop, cancelled := s.inner.Events(), s.stop, s.ctx.Done()
	for {
		var ev workers.Event
		var ok bool
		select {
		case ev, ok = <-in:
		case <-stop:
			stopForwarding()
			stop = nil
			continue
		case <-cancelled:
			stopForwarding()
			cancelled = nil
			continue
		case <-drainExpired:
			s.mu.Lock()
			s.drainAbandoned = true
			s.mu.Unlock()
			s.log.Warn("abandoning adapter event drain; stream never closed", "timeout", s.drainTimeout)
			return
		}
		if !ok {
			return
		}
		if ev.Kind == workers.EventSessionFinished && ev.Result != nil {
			r := *ev.Result
			s.mu.Lock()
			s.terminal = &r
			s.mu.Unlock()
		}
		if !forwarding {
			// Keep draining so the terminal result is recorded and the
			// adapter is never blocked.
			continue
		}
		if ev.Permission != nil {
			p := *ev.Permission
			p.Resource = s.hostPath(p.Resource)
			ev.Permission = &p
		}
		select {
		case s.out <- ev:
		case <-stop:
			stopForwarding()
			stop = nil
		case <-cancelled:
			stopForwarding()
			cancelled = nil
		}
	}
}

// outsideMount is what hostPath reports for a sandbox path outside the
// checkout mount. It is absolute and never inside a host checkout, so
// policy refuses it.
const outsideMount = "/nonexistent/munibot-outside-sandbox-mount"

// hostPath maps a path in the sandbox's namespace to the host checkout.
// Absolute paths are confined in the sandbox namespace first: a path with
// a ".." component or outside the mount maps to outsideMount, never to a
// host path. Relative paths are unchanged; policy resolves them against the
// checkout.
func (s *hostedSession) hostPath(resource string) string {
	if !path.IsAbs(resource) {
		return resource
	}
	if slices.Contains(strings.Split(resource, "/"), "..") {
		return outsideMount
	}
	clean := path.Clean(resource)
	if clean == s.container {
		return s.host
	}
	if rest, ok := strings.CutPrefix(clean, s.container+"/"); ok {
		return filepath.Join(s.host, filepath.FromSlash(rest))
	}
	return outsideMount
}

func (s *hostedSession) result() *workers.SessionResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminal
}

// errDrainIncomplete reports that the event drain was abandoned before the
// adapter's terminal result was seen.
var errDrainIncomplete = errors.New("event stream drain abandoned before a terminal result")

func (s *hostedSession) wait(ctx context.Context) error {
	select {
	case <-s.done:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.drainAbandoned && s.terminal == nil {
			return errDrainIncomplete
		}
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

// Close closes the adapter session and stops forwarding, waiting at most
// the cleanup timeout for the adapter; it is idempotent.
func (s *hostedSession) Close() error {
	s.startClose()
	ctx, cancel := context.WithTimeout(context.Background(), s.closeTimeout)
	defer cancel()
	return s.awaitClose(ctx)
}

// startClose stops forwarding and starts closing the adapter session
// without waiting for it.
func (s *hostedSession) startClose() {
	s.closeOnce.Do(func() {
		close(s.stop)
		go func() {
			defer close(s.closed)
			s.closeErr = s.inner.Close()
		}()
	})
}

func (s *hostedSession) awaitClose(ctx context.Context) error {
	select {
	case <-s.closed:
		return s.closeErr
	case <-ctx.Done():
		return fmt.Errorf("adapter session close: %w", ctx.Err())
	}
}
