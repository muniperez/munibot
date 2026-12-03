package headless

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

const (
	maxLineBytes   = 1 << 20
	stderrTail     = 8 << 10
	finishGrace    = 2 * time.Second
	eventBufferLen = 64
)

var (
	errClosed          = errors.New("session closed")
	errSessionDeadline = errors.New("session deadline reached")
	errOutputLimit     = errors.New("output limit exceeded")
	errLineTooLong     = errors.New("output line too long")
	errPermission      = errors.New("permission request failed")
)

// handshakeMax caps the one startup line exempt from the output budget.
const handshakeMax = 4 << 10

// outputBudget is the shared MaxOutputBytes allowance for stdout and stderr.
// A zero limit is unlimited.
type outputBudget struct {
	limit int64
	used  atomic.Int64
}

func (b *outputBudget) add(n int) (exceeded bool) {
	total := b.used.Add(int64(n))
	return b.limit > 0 && total > b.limit
}

type cancelRequested workers.CancelReason

func (c cancelRequested) Error() string { return "cancel: " + string(c) }

type lineResult struct {
	line []byte
	err  error
}

// readLines splits r into lines and charges every byte, blank lines included,
// to the budget. The first non-blank line, if at most handshakeMax bytes, is
// the startup handshake and is exempt. It always closes out, so consumers can
// drain until closure.
func readLines(r io.Reader, budget *outputBudget, out chan<- lineResult) {
	defer close(out)
	br := bufio.NewReaderSize(r, 64<<10)
	first := true
	for {
		var line []byte
		for {
			chunk, err := br.ReadSlice('\n')
			if len(line)+len(chunk) > maxLineBytes {
				out <- lineResult{err: errLineTooLong}
				return
			}
			line = append(line, chunk...)
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if err != nil {
				if len(line) > 0 && errors.Is(err, io.EOF) {
					if charge(budget, line, &first) {
						out <- lineResult{err: errOutputLimit}
						return
					}
					out <- lineResult{line: line}
				}
				out <- lineResult{err: err}
				return
			}
			break
		}
		if charge(budget, line, &first) {
			out <- lineResult{err: errOutputLimit}
			return
		}
		out <- lineResult{line: line}
	}
}

// charge accounts for one complete line and reports whether the budget is gone.
// The exemption is decided before the counter moves, so concurrent stderr
// never observes the handshake as charged.
func charge(b *outputBudget, line []byte, first *bool) bool {
	if *first && len(trimNewline(line)) > 0 {
		*first = false
		if len(line) <= handshakeMax {
			return b.limit > 0 && b.used.Load() > b.limit
		}
	}
	return b.add(len(line))
}

type pendingPermission struct {
	request workers.PermissionRequest // exposed, opaque ID
	native  string
}

type session struct {
	worker   *Worker
	req      workers.StartRequest
	resuming bool
	id       workers.SessionID
	native   string // native resume ID, never exposed

	ctx      context.Context
	cancel   context.CancelCauseFunc
	closeCtx func()
	proc     workers.Process
	cmd      Command

	events  chan workers.Event
	started chan error
	done    chan struct{}
	closed  chan struct{}
	closeMu sync.Once

	seq uint64 // owned by the run goroutine

	mu        sync.Mutex
	pending   map[string]pendingPermission
	permSeq   int
	denied    bool
	ended     bool
	uncertain bool
}

var _ workers.Session = (*session)(nil)

func newSession(w *Worker, req workers.StartRequest, ref, nativeRef *workers.SessionReference, ctx context.Context,
	cancel context.CancelCauseFunc, closeCtx func(), proc workers.Process, cmd Command) *session {
	s := &session{
		worker: w, req: req, ctx: ctx, cancel: cancel, closeCtx: closeCtx, proc: proc, cmd: cmd,
		events: make(chan workers.Event, eventBufferLen), started: make(chan error, 1),
		done: make(chan struct{}), closed: make(chan struct{}),
		pending: map[string]pendingPermission{},
	}
	if ref != nil {
		s.resuming, s.id, s.native, s.seq = true, ref.ID, string(nativeRef.ID), ref.LastSequence
	}
	return s
}

func (s *session) ID() workers.SessionID        { return s.id }
func (s *session) Events() <-chan workers.Event { return s.events }

func (s *session) Cancel(_ context.Context, reason workers.CancelReason) error {
	s.cancel(cancelRequested(reason))
	return nil
}

func (s *session) Close() error {
	s.closeMu.Do(func() { close(s.closed) })
	s.cancel(errClosed)
	<-s.done
	return nil
}

func (s *session) RespondPermission(_ context.Context, requestID string, decision workers.PermissionDecision) error {
	deny := func(msg string) error { return s.worker.fail(workers.ErrPermissionDenied, msg, nil) }
	if decision != workers.PermissionAllow && decision != workers.PermissionDeny {
		return deny("unrecognized permission decision")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[requestID]
	if requestID == "" || !ok || s.ended {
		return deny("permission request is unknown, answered or expired")
	}
	delete(s.pending, requestID)
	// A request the CLI is blocked on can no longer be answered: fail the
	// session rather than let the CLI continue past an unresolved gate.
	abort := func(msg string) error {
		s.cancel(errPermission)
		return deny(msg)
	}
	if !p.request.ExpiresAt.IsZero() && !p.request.ExpiresAt.After(time.Now()) {
		return abort("permission request expired")
	}
	if decision == workers.PermissionDeny && p.request.Required {
		s.denied = true
	}
	data, err := s.worker.spec.Mediation.Respond(p.native, decision)
	if err != nil {
		return abort("permission response could not be encoded")
	}
	if _, err := s.proc.Stdin().Write(data); err != nil {
		return abort("permission response could not be delivered")
	}
	return nil
}

// emit assigns the envelope and delivers ev. It reports false once the session
// was closed and nobody drains the stream.
func (s *session) emit(ev workers.Event) bool {
	s.seq++
	ev.SessionID, ev.Sequence, ev.Timestamp = s.id, s.seq, time.Now().UTC()
	select {
	case s.events <- ev:
		return true
	case <-s.closed:
		return false
	}
}

// run owns the process from launch to reaping. It is the only writer of
// events and closes the channel after exactly one terminal event.
func (s *session) run() {
	defer close(s.done)
	defer s.closeCtx()
	spec, log := s.worker.spec, s.worker.log
	stdin := s.proc.Stdin()

	// The prompt writer is joined before the session ends so a fast-exiting
	// CLI cannot finish the session before the prompt was delivered.
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		if _, err := stdin.Write(s.cmd.Stdin); err != nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, os.ErrClosed) {
			log.Warn("headless prompt write failed", "error", err)
		}
		if spec.Mediation == nil {
			_ = stdin.Close()
		}
	}()

	budget := &outputBudget{limit: s.req.Limits.MaxOutputBytes}
	lines := make(chan lineResult)
	go readLines(s.proc.Stdout(), budget, lines)
	var errBuf boundedBuffer
	errBuf.limit = stderrTail
	stderrDone := make(chan struct{})
	stderrOver := make(chan struct{}, 1)
	go func() {
		defer close(stderrDone)
		buf := make([]byte, 4096)
		for {
			n, err := s.proc.Stderr().Read(buf)
			if n > 0 {
				_, _ = errBuf.Write(buf[:n])
				if budget.add(n) {
					select {
					case stderrOver <- struct{}{}:
					default:
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	parser := spec.NewParser()
	var startTimer <-chan time.Time
	if d := s.req.Limits.StartupTimeout; d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		startTimer = t.C
	}
	expiry := time.NewTimer(time.Hour)
	expiry.Stop()
	defer expiry.Stop()
	var nextExpiry time.Time

	var (
		ready    bool
		final    *workers.SessionResult
		failure  *workers.Error
		killed   bool
		eof      bool
		killProc = func() {
			killed = true
			if err := s.proc.Kill(); err != nil {
				s.mu.Lock()
				s.uncertain = true
				s.mu.Unlock()
			}
		}
		fail = func(e *workers.Error) { failure = e; killProc() }
	)

loop:
	for final == nil && failure == nil && !eof {
		select {
		case <-startTimer:
			startTimer = nil
			if !ready {
				fail(s.worker.fail(workers.ErrStartupTimeout, "CLI produced no output before the startup timeout", nil))
			}
		case <-s.ctx.Done():
			killProc()
			break loop
		case <-stderrOver:
			fail(s.worker.fail(workers.ErrSessionFailed, "CLI output exceeded the configured limit", errOutputLimit))
		case <-expiry.C:
			if e := s.expirePermissions(&nextExpiry, expiry); e {
				fail(s.worker.fail(workers.ErrPermissionDenied, "permission request expired", nil))
			}
		case lr := <-lines:
			if lr.err != nil {
				switch {
				case errors.Is(lr.err, io.EOF):
					eof = true
				case errors.Is(lr.err, errOutputLimit):
					fail(s.worker.fail(workers.ErrSessionFailed, "CLI output exceeded the configured limit", lr.err))
				case errors.Is(lr.err, errLineTooLong):
					fail(s.worker.fail(workers.ErrOutputProtocolInvalid, "CLI output line is too long", lr.err))
				default:
					eof = true
				}
				continue
			}
			if len(trimNewline(lr.line)) == 0 {
				continue
			}
			items, err := parser.Parse(lr.line)
			if err != nil {
				fail(s.worker.asError(err, workers.ErrOutputProtocolInvalid, "CLI output could not be parsed"))
				continue
			}
			if !ready {
				ready = true
				if e := s.startup(items); e != nil {
					ready = false
					fail(e)
					continue
				}
				startTimer = nil
			}
			for _, it := range items {
				if f, e := s.handle(it, &nextExpiry, expiry); e != nil {
					fail(e)
					break
				} else if f != nil {
					final = f
					break
				}
			}
		}
	}

	graceWait := time.Duration(0)
	if final != nil {
		_ = stdin.Close()
		graceWait = finishGrace
		grace := time.AfterFunc(finishGrace, func() { _ = s.proc.Kill() })
		defer grace.Stop()
	}
	s.mu.Lock()
	s.ended = true
	s.mu.Unlock()
	if s.ctx.Err() != nil && !killed {
		killProc()
	}
	if killed {
		_ = stdin.Close()
	}

	// Drain both streams, keeping any budget overflow seen after a result.
	var overflow error
	ioDone := make(chan struct{})
	go func() {
		defer close(ioDone)
		for lr := range lines {
			if errors.Is(lr.err, errOutputLimit) || errors.Is(lr.err, errLineTooLong) {
				overflow = lr.err
			}
		}
		<-stderrDone
	}()
	t := time.NewTimer(spec.TeardownTimeout + graceWait)
	select {
	case <-ioDone:
	case <-t.C:
		// A surviving descendant holds the pipes: kill again, then close the
		// readers so teardown cannot hang.
		_ = s.proc.Kill()
		_ = s.proc.Stdout().Close()
		_ = s.proc.Stderr().Close()
		<-ioDone
		s.markUncertain()
	}
	t.Stop()
	waitCh := make(chan error, 1)
	go func() { waitCh <- s.proc.Wait() }()
	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-time.After(spec.TeardownTimeout):
		_ = s.proc.Kill()
		s.markUncertain()
		waitErr = errors.New("process was not reaped")
	}
	_ = stdin.Close()
	// A launcher's Close need not interrupt a pending Write, so bound the join.
	select {
	case <-writeDone:
	case <-time.After(spec.TeardownTimeout):
		s.markUncertain()
	}
	select {
	case <-stderrOver:
		overflow = errOutputLimit
	default:
	}
	if failure == nil && overflow != nil {
		if errors.Is(overflow, errLineTooLong) {
			failure = s.worker.fail(workers.ErrOutputProtocolInvalid, "CLI output line is too long", overflow)
		} else {
			failure = s.worker.fail(workers.ErrSessionFailed, "CLI output exceeded the configured limit", overflow)
		}
	}

	result := s.result(final, failure, waitErr, errBuf.Bytes(), ready, eof)
	if !ready {
		log.Debug("headless startup failed", "kind", result.Error.Kind)
		s.started <- result.Error
		close(s.events)
		return
	}
	s.emit(workers.Event{Kind: workers.EventSessionFinished, Result: result})
	close(s.events)
}

func (s *session) markUncertain() {
	s.mu.Lock()
	s.uncertain = true
	s.mu.Unlock()
}

func trimNewline(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r' || b[len(b)-1] == ' ' || b[len(b)-1] == '\t') {
		b = b[:len(b)-1]
	}
	return b
}

// startup adopts the native session ID from the first parsed line and
// announces the session under an opaque ID. A resumed session must positively
// confirm the same native session; absence of an ID is not confirmation.
func (s *session) startup(items []Item) *workers.Error {
	var native string
	for _, it := range items {
		if it.SessionID != "" {
			native = it.SessionID
			break
		}
	}
	if native != "" && !validNativeID(native) {
		return s.worker.fail(workers.ErrOutputProtocolInvalid, "CLI reported an invalid session ID", nil)
	}
	kind := workers.EventSessionStarted
	if s.resuming {
		kind = workers.EventSessionResumed
		if native != s.native {
			return s.worker.fail(workers.ErrResumeExpired, "CLI did not confirm the saved session", nil)
		}
	} else {
		s.id = s.worker.sealSessionID(native)
	}
	s.started <- nil
	s.emit(workers.Event{Kind: kind})
	return nil
}

// handle processes one parsed item. It returns the terminal result when the
// CLI reported one.
func (s *session) handle(it Item, next *time.Time, expiry *time.Timer) (*workers.SessionResult, *workers.Error) {
	if it.Finish != nil {
		return s.sanitizeResult(it.Finish), nil
	}
	switch it.Event.Kind {
	case "", workers.EventSessionStarted, workers.EventSessionResumed, workers.EventSessionFinished:
		return nil, nil
	}
	ev, perr := s.normalize(it.Event)
	if perr != nil {
		return nil, perr
	}
	if ev.Kind == workers.EventPermissionRequested {
		if s.worker.spec.Mediation == nil {
			return nil, s.worker.fail(workers.ErrPermissionDenied, "CLI requested permission that cannot be mediated", nil)
		}
		native := ev.Permission.ID
		s.mu.Lock()
		for _, p := range s.pending {
			if p.native == native {
				s.mu.Unlock()
				return nil, s.worker.fail(workers.ErrOutputProtocolInvalid, "duplicate permission request ID", nil)
			}
		}
		s.permSeq++
		p := *ev.Permission
		p.ID = "perm-" + strconv.Itoa(s.permSeq)
		ev.Permission = &p
		s.pending[p.ID] = pendingPermission{request: p, native: native}
		s.mu.Unlock()
		if at := p.ExpiresAt; !at.IsZero() && (next.IsZero() || at.Before(*next)) {
			*next = at
			expiry.Reset(max(time.Until(at), 0))
		}
	}
	if encodedSize(ev) > workers.MaxEventBytes {
		return nil, s.worker.fail(workers.ErrOutputProtocolInvalid, "normalized event exceeds the size limit", nil)
	}
	s.emit(ev)
	return nil, nil
}

// expirePermissions drops expired requests and rearms the timer for the next
// one. It reports whether an expired request was still unanswered.
func (s *session) expirePermissions(next *time.Time, t *time.Timer) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	*next = time.Time{}
	expired := false
	for id, p := range s.pending {
		at := p.request.ExpiresAt
		switch {
		case at.IsZero():
		case !at.After(now):
			delete(s.pending, id)
			expired = true
		case next.IsZero() || at.Before(*next):
			*next = at
		}
	}
	if !expired && !next.IsZero() {
		t.Reset(time.Until(*next))
	}
	return expired
}

// result builds the terminal result. failure and cancellation outrank the
// process exit status, and a denied required permission fails the session.
func (s *session) result(final *workers.SessionResult, failure *workers.Error, waitErr error, stderr []byte, ready, eof bool) *workers.SessionResult {
	s.mu.Lock()
	denied, uncertain := s.denied, s.uncertain
	unresolved := false
	for _, p := range s.pending {
		unresolved = unresolved || p.request.Required
	}
	s.mu.Unlock()

	var res *workers.SessionResult
	switch {
	case failure != nil:
		res = &workers.SessionResult{Outcome: workers.OutcomeFailed, Error: failure}
	case final != nil:
		res = final
	case s.ctx.Err() != nil:
		res = &workers.SessionResult{Outcome: workers.OutcomeIncomplete, Error: s.cancelError()}
	case waitErr != nil || !ready:
		info := ExitInfo{Err: waitErr, Stderr: string(stderr), Resuming: s.resuming}
		e := s.worker.stamp(s.worker.spec.Classify(info))
		switch {
		case e.Kind == workers.ErrSessionFailed && s.resuming && !ready:
			e = s.worker.fail(workers.ErrResumeExpired, "session could not be restored", waitErr)
		case e.Kind == workers.ErrSessionFailed && !ready && waitErr == nil:
			e = s.worker.fail(workers.ErrOutputProtocolInvalid, "CLI produced no output", nil)
		}
		res = &workers.SessionResult{Outcome: workers.OutcomeFailed, Error: e}
	default:
		res = &workers.SessionResult{Outcome: workers.OutcomeSuccess}
	}
	if unresolved && res.Outcome == workers.OutcomeSuccess {
		res = &workers.SessionResult{Outcome: workers.OutcomeFailed, Error: s.worker.fail(workers.ErrPermissionDenied, "CLI finished with an unresolved permission request", nil)}
	}
	if denied && (res.Error == nil || res.Error.Kind != workers.ErrCancelled) {
		res = &workers.SessionResult{Outcome: workers.OutcomeFailed, Error: s.worker.fail(workers.ErrPermissionDenied, "required permission was denied", nil)}
	}
	cp := *res
	cp.CleanupUncertain = cp.CleanupUncertain || uncertain
	return &cp
}

func (s *session) cancelError() *workers.Error {
	cause := context.Cause(s.ctx)
	var req cancelRequested
	diag := "session cancelled by caller"
	switch {
	case errors.Is(cause, errSessionDeadline):
		diag = "session deadline reached"
	case errors.Is(cause, errPermission):
		return s.worker.fail(workers.ErrPermissionDenied, "permission request could not be resolved", cause)
	case errors.Is(cause, errClosed):
		diag = "session closed"
	case errors.As(cause, &req):
		diag = "session cancelled: " + string(req)
	}
	return s.worker.fail(workers.ErrCancelled, diag, cause)
}
