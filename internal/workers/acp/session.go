package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
)

const eventBuffer = 16

type pendingPermission struct {
	request  workers.PermissionRequest
	decision chan workers.PermissionDecision
	answered bool
}

// session is one ACP prompt turn in an owned CLI process.
type session struct {
	w      *Worker
	conn   *conn
	parent context.Context
	req    workers.StartRequest
	id     workers.SessionID
	acpID  acpsdk.SessionId
	start  time.Time

	events   chan workers.Event
	stopping chan struct{}
	closing  chan struct{}
	turnDone chan struct{}
	done     chan struct{}

	stopOnce  sync.Once
	closeOnce sync.Once

	emitMu      sync.Mutex
	seq         uint64
	outputBytes int64
	terminated  bool

	mu      sync.Mutex
	failed  *workers.Error
	pending map[string]*pendingPermission
	tools   map[acpsdk.ToolCallId]string
	permSeq atomic.Uint64
}

var _ workers.Session = (*session)(nil)

func newSession(w *Worker, c *conn, req workers.StartRequest, parent context.Context) *session {
	req.RepositoryScope = append([]string(nil), req.RepositoryScope...)
	req.AcceptanceCriteria = append([]string(nil), req.AcceptanceCriteria...)
	return &session{
		w: w, conn: c, parent: parent, req: req,
		events:   make(chan workers.Event, eventBuffer),
		stopping: make(chan struct{}),
		closing:  make(chan struct{}),
		turnDone: make(chan struct{}),
		done:     make(chan struct{}),
		pending:  make(map[string]*pendingPermission),
		tools:    make(map[acpsdk.ToolCallId]string),
	}
}

func (s *session) ID() workers.SessionID        { return s.id }
func (s *session) Events() <-chan workers.Event { return s.events }

// begin emits the lifecycle event and runs the prompt turn. Updates that
// arrive during session setup, before begin, are dropped.
func (s *session) begin(id acpsdk.SessionId, seq uint64, first workers.EventKind, text string) {
	s.emitMu.Lock()
	s.id, s.acpID, s.seq, s.start = workers.SessionID(id), id, seq, s.w.cfg.Now()
	s.emitLocked(workers.Event{Kind: first})
	s.emitMu.Unlock()
	go s.run(text)
}

func (s *session) run(text string) {
	defer close(s.done)
	go s.watch()
	resp, err := s.conn.sdk.Prompt(s.conn.ctx, acpsdk.PromptRequest{
		SessionId: s.acpID, Prompt: []acpsdk.ContentBlock{acpsdk.TextBlock(text)},
	})
	close(s.turnDone)
	result := s.result(resp, err)
	if err == nil && resp.Usage != nil {
		in, out := resp.Usage.InputTokens, resp.Usage.OutputTokens
		s.emit(workers.Event{Kind: workers.EventUsage, Usage: &workers.Usage{
			Input: &in, Output: &out, Unit: "tokens", Source: workers.SourceProvider,
		}})
	}
	s.conn.shutdown(s.w.cfg.CancelGrace)
	s.emit(workers.Event{Kind: workers.EventSessionFinished, Result: result})

	attrs := []any{"provider", s.w.cfg.Provider, "session", s.id, "attempt", s.req.AttemptID,
		"outcome", result.Outcome, "duration", s.w.cfg.Now().Sub(s.start)}
	if result.Error != nil {
		attrs = append(attrs, "error", result.Error.Kind)
	}
	s.w.cfg.Logger.Info("acp session finished", attrs...)
}

// watch enforces the session deadline and the caller's context.
func (s *session) watch() {
	var expired <-chan time.Time
	if d := deadline(s.req, s.start); !d.IsZero() {
		timer := time.NewTimer(d.Sub(s.w.cfg.Now()))
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case <-expired:
		s.stop(workers.ErrCancelled, "session deadline exceeded")
	case <-s.parent.Done():
		s.stop(workers.ErrCancelled, "session context ended")
	case <-s.turnDone:
	}
}

func (s *session) result(resp acpsdk.PromptResponse, err error) *workers.SessionResult {
	s.mu.Lock()
	failed := s.failed
	s.mu.Unlock()
	if failed == nil && s.parent.Err() != nil {
		failed = s.w.failure(workers.ErrCancelled, "session context ended", s.parent.Err())
	}
	if failed == nil && err != nil {
		failed = s.w.classify(err, s.conn, "ACP prompt failed")
	}
	if failed == nil {
		switch resp.StopReason {
		case acpsdk.StopReasonEndTurn:
			return &workers.SessionResult{Outcome: workers.OutcomeSuccess}
		case acpsdk.StopReasonCancelled:
			failed = s.w.failure(workers.ErrCancelled, "agent cancelled the turn", nil)
		case acpsdk.StopReasonMaxTokens, acpsdk.StopReasonMaxTurnRequests:
			failed = s.w.failure(workers.ErrSessionFailed, "agent reached its turn limit", nil)
			failed.ProviderCode = string(resp.StopReason)
			return &workers.SessionResult{Outcome: workers.OutcomeIncomplete, Error: failed}
		case acpsdk.StopReasonRefusal:
			failed = s.w.failure(workers.ErrSessionFailed, "agent refused the request", nil)
			failed.ProviderCode = string(resp.StopReason)
		default:
			failed = s.w.failure(workers.ErrOutputProtocolInvalid, "agent returned an unknown stop reason", nil)
		}
	}
	switch failed.Kind {
	case workers.ErrCancelled:
		// The adapter cannot verify that provider-side work or billing stopped.
		return &workers.SessionResult{Outcome: workers.OutcomeIncomplete, Error: failed, CleanupUncertain: true}
	case workers.ErrQuotaExhausted, workers.ErrRateLimited:
		return &workers.SessionResult{Outcome: workers.OutcomeIncomplete, Error: failed}
	}
	return &workers.SessionResult{Outcome: workers.OutcomeFailed, Error: failed}
}

// stop records the terminal error (the first one wins), asks the agent to
// cancel the turn, and kills the process if it does not finish within grace.
func (s *session) stop(kind workers.ErrorKind, diagnostic string) {
	s.mu.Lock()
	if s.failed == nil {
		s.failed = s.w.failure(kind, diagnostic, nil)
	}
	s.mu.Unlock()
	s.stopOnce.Do(func() {
		close(s.stopping)
		go func() {
			grace := s.w.cfg.CancelGrace
			ctx, cancel := context.WithTimeout(context.Background(), grace)
			defer cancel()
			go func() { _ = s.conn.sdk.Cancel(ctx, acpsdk.CancelNotification{SessionId: s.acpID}) }()
			select {
			case <-s.turnDone:
			case <-ctx.Done():
				_ = s.conn.proc.Kill()
			}
		}()
	})
}

func (s *session) Cancel(ctx context.Context, _ workers.CancelReason) error {
	s.stop(workers.ErrCancelled, "session cancelled")
	select {
	case <-s.done:
		return nil
	default:
	}
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return s.w.failure(workers.ErrCancelled, "cancel wait interrupted", ctx.Err())
	}
}

// Close stops the session if it is still running, drops undelivered events,
// and waits until the process is reaped.
func (s *session) Close() error {
	select {
	case <-s.done:
		return nil
	default:
	}
	s.closeOnce.Do(func() { close(s.closing) })
	s.stop(workers.ErrCancelled, "session closed")
	<-s.done
	return nil
}

// emit stamps, bounds and delivers an event. Provider-derived events count
// toward the output budget; exceeding it stops the session. Nothing is
// delivered after the terminal event, which closes the stream.
func (s *session) emit(e workers.Event) bool {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	if s.id == "" {
		return false
	}
	return s.emitLocked(e)
}

func (s *session) emitLocked(e workers.Event) bool {
	if s.terminated {
		return false
	}
	e.SessionID, e.Sequence, e.Timestamp = s.id, s.seq+1, s.w.cfg.Now().UTC()
	terminal := e.Kind == workers.EventSessionFinished
	wire, err := json.Marshal(e)
	if err != nil || len(wire) > workers.MaxEventBytes {
		if !terminal {
			return false
		}
		e.Result = &workers.SessionResult{Outcome: workers.OutcomeFailed, Error: s.w.failure(workers.ErrInternalAdapter, "terminal event exceeded bounds", nil)}
	}
	switch e.Kind {
	case workers.EventSessionStarted, workers.EventSessionResumed, workers.EventSessionFinished:
	default:
		if limit := s.req.Limits.MaxOutputBytes; limit > 0 {
			if s.outputBytes+int64(len(wire)) > limit {
				s.stop(workers.ErrSessionFailed, "session output limit reached")
				return false
			}
		}
		s.outputBytes += int64(len(wire))
	}
	s.seq = e.Sequence
	delivered := true
	select {
	case s.events <- e:
	case <-s.closing:
		delivered = false
	}
	if terminal {
		s.terminated = true
		close(s.events)
	}
	return delivered
}

// RespondPermission answers the pending request with the given ID. Unknown,
// repeated, expired or post-stop decisions fail closed.
func (s *session) RespondPermission(ctx context.Context, id string, decision workers.PermissionDecision) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending[id]
	if ctx.Err() != nil || p == nil || id == "" || p.answered ||
		(decision != workers.PermissionAllow && decision != workers.PermissionDeny) ||
		!s.w.cfg.Now().Before(p.request.ExpiresAt) {
		return s.w.failure(workers.ErrPermissionDenied, "permission decision rejected", nil)
	}
	select {
	case <-s.stopping:
		return s.w.failure(workers.ErrPermissionDenied, "session is stopping", nil)
	default:
	}
	p.answered = true
	p.decision <- decision
	return nil
}

// requestPermission surfaces an ACP permission request to the manager and
// blocks the agent's tool call until a decision, expiry or stop. Every ACP
// permission gates a tool call, so each is required; denial, expiry and the
// absence of a single-use allow option stop the session with PermissionDenied.
func (s *session) requestPermission(ctx context.Context, p acpsdk.RequestPermissionRequest) acpsdk.RequestPermissionResponse {
	cancelled := acpsdk.RequestPermissionResponse{Outcome: acpsdk.NewRequestPermissionOutcomeCancelled()}
	pick := func(kind acpsdk.PermissionOptionKind) (acpsdk.RequestPermissionResponse, bool) {
		for _, o := range p.Options {
			if o.Kind == kind && o.OptionId != "" {
				return acpsdk.RequestPermissionResponse{Outcome: acpsdk.NewRequestPermissionOutcomeSelected(o.OptionId)}, true
			}
		}
		return cancelled, false
	}
	reject := func(diagnostic string) acpsdk.RequestPermissionResponse {
		s.stop(workers.ErrPermissionDenied, diagnostic)
		resp, _ := pick(acpsdk.PermissionOptionKindRejectOnce)
		return resp
	}

	id := fmt.Sprintf("permission-%d", s.permSeq.Add(1))
	request := workers.PermissionRequest{
		ID: id, Operation: "tool_call", Required: true,
		ExpiresAt: s.w.cfg.Now().Add(s.w.cfg.PermissionTimeout),
	}
	if kind, ok := p.ToolCall.Kind.Value(); ok && identifier(string(kind)) != "" {
		request.Operation = string(kind)
	}
	if title, ok := p.ToolCall.Title.Value(); ok {
		request.Resource = s.text(title)
	} else if locations, ok := p.ToolCall.Locations.Value(); ok && len(locations) > 0 {
		request.Resource = s.text(locations[0].Path)
	}
	pending := &pendingPermission{request: request, decision: make(chan workers.PermissionDecision, 1)}
	s.mu.Lock()
	s.pending[id] = pending
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()

	copy := request
	if !s.emit(workers.Event{Kind: workers.EventPermissionRequested, Permission: &copy, ProviderEventID: identifier(string(p.ToolCall.ToolCallId))}) {
		return reject("permission request could not be delivered")
	}
	timer := time.NewTimer(request.ExpiresAt.Sub(s.w.cfg.Now()))
	defer timer.Stop()
	select {
	case decision := <-pending.decision:
		if decision != workers.PermissionAllow {
			return reject("required permission denied")
		}
		if resp, ok := pick(acpsdk.PermissionOptionKindAllowOnce); ok {
			return resp
		}
		// Never widen a single decision into a remembered grant.
		return reject("agent offered no single-use allow option")
	case <-timer.C:
		return reject("permission request expired")
	case <-s.stopping:
		return cancelled
	case <-ctx.Done():
		return cancelled
	}
}
