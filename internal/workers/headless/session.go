package headless

import (
	"bufio"
	"context"
	"errors"
	"io"
	"sync"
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
)

type cancelRequested workers.CancelReason

func (c cancelRequested) Error() string { return "cancel: " + string(c) }

type lineResult struct {
	line []byte
	err  error
}

// readLines splits r into lines. The first line is the startup handshake and
// does not count against budget (a zero budget means unlimited). It always
// closes out, so consumers can drain until closure.
func readLines(r io.Reader, budget int64, out chan<- lineResult) {
	defer close(out)
	br := bufio.NewReaderSize(r, 64<<10)
	var total int64
	first := true
	for {
		var line []byte
		for {
			chunk, err := br.ReadSlice('\n')
			if !first {
				total += int64(len(chunk))
				if budget > 0 && total > budget {
					out <- lineResult{err: errOutputLimit}
					return
				}
			}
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
					out <- lineResult{line: line}
				}
				out <- lineResult{err: err}
				return
			}
			break
		}
		if first && len(line) > 0 && string(line) != "\n" {
			first = false
		}
		out <- lineResult{line: line}
	}
}

type session struct {
	worker   *Worker
	req      workers.StartRequest
	resuming bool
	id       workers.SessionID
	resumeID workers.SessionID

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
	pending   map[string]workers.PermissionRequest
	denied    bool
	ended     bool
	uncertain bool
}

var _ workers.Session = (*session)(nil)

func newSession(w *Worker, req workers.StartRequest, ref *workers.SessionReference, ctx context.Context,
	cancel context.CancelCauseFunc, closeCtx func(), proc workers.Process, cmd Command) *session {
	s := &session{
		worker: w, req: req, ctx: ctx, cancel: cancel, closeCtx: closeCtx, proc: proc, cmd: cmd,
		events: make(chan workers.Event, eventBufferLen), started: make(chan error, 1),
		done: make(chan struct{}), closed: make(chan struct{}),
		pending: map[string]workers.PermissionRequest{},
	}
	if ref != nil {
		s.resuming, s.id, s.resumeID, s.seq = true, ref.ID, ref.ID, ref.LastSequence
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
	req, ok := s.pending[requestID]
	if requestID == "" || !ok || s.ended {
		return deny("permission request is unknown, answered or expired")
	}
	delete(s.pending, requestID)
	if !req.ExpiresAt.IsZero() && !req.ExpiresAt.After(time.Now()) {
		return deny("permission request expired")
	}
	if decision == workers.PermissionDeny && req.Required {
		s.denied = true
	}
	data, err := s.worker.spec.Mediation.Respond(requestID, decision)
	if err != nil {
		return deny("permission response could not be encoded")
	}
	if _, err := s.proc.Stdin().Write(data); err != nil {
		return deny("permission response could not be delivered")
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

	go func() {
		_, _ = stdin.Write(s.cmd.Stdin)
		if spec.Mediation == nil {
			_ = stdin.Close()
		}
	}()

	lines := make(chan lineResult)
	go readLines(s.proc.Stdout(), s.req.Limits.MaxOutputBytes, lines)
	var errBuf boundedBuffer
	errBuf.limit = stderrTail
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(&errBuf, s.proc.Stderr())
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

	if final != nil {
		_ = stdin.Close()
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
	for range lines {
	}
	<-stderrDone
	waitErr := s.proc.Wait()
	_ = stdin.Close()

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

func trimNewline(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r' || b[len(b)-1] == ' ' || b[len(b)-1] == '\t') {
		b = b[:len(b)-1]
	}
	return b
}

// startup adopts the native session ID from the first parsed line and
// announces the session. It returns an error if a resumed session changed ID.
func (s *session) startup(items []Item) *workers.Error {
	var native workers.SessionID
	for _, it := range items {
		if it.SessionID != "" {
			native = workers.SessionID(truncate(it.SessionID, maxShortBytes))
			break
		}
	}
	kind := workers.EventSessionStarted
	if s.resuming {
		kind = workers.EventSessionResumed
		if native != "" && native != s.resumeID {
			return s.worker.fail(workers.ErrResumeExpired, "CLI continued a different session", nil)
		}
	} else if native != "" {
		s.id = native
	} else {
		s.id = newSessionID()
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
		s.mu.Lock()
		s.pending[ev.Permission.ID] = *ev.Permission
		s.mu.Unlock()
		if at := ev.Permission.ExpiresAt; !at.IsZero() && (next.IsZero() || at.Before(*next)) {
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
		switch {
		case p.ExpiresAt.IsZero():
		case !p.ExpiresAt.After(now):
			delete(s.pending, id)
			expired = true
		case next.IsZero() || p.ExpiresAt.Before(*next):
			*next = p.ExpiresAt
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
	case errors.Is(cause, errClosed):
		diag = "session closed"
	case errors.As(cause, &req):
		diag = "session cancelled: " + string(req)
	}
	return s.worker.fail(workers.ErrCancelled, diag, cause)
}
