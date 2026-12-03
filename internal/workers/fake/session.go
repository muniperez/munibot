package fake

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

type pendingPermission struct {
	request  workers.PermissionRequest
	decision chan workers.PermissionDecision
	answered bool
}

type session struct {
	worker *Worker
	id     workers.SessionID
	events chan workers.Event
	done   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	pending *pendingPermission
}

var _ workers.Session = (*session)(nil)

func (w *Worker) run(parent context.Context, req workers.StartRequest, id workers.SessionID, sequence uint64, started workers.EventKind) *session {
	deadline := req.Limits.Deadline
	if timeout := req.Limits.SessionTimeout; timeout > 0 {
		end := time.Now().Add(timeout)
		if deadline.IsZero() || end.Before(deadline) {
			deadline = end
		}
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if deadline.IsZero() {
		ctx, cancel = context.WithCancel(parent)
	} else {
		ctx, cancel = context.WithDeadline(parent, deadline)
	}
	var script []workers.Event
	err := json.Unmarshal(w.script, &script)
	if err != nil {
		script = []workers.Event{{Kind: workers.EventSessionFinished, Result: &workers.SessionResult{
			Outcome: workers.OutcomeFailed, Error: w.failure(workers.ErrOutputProtocolInvalid, "fake script could not be decoded", err),
		}}}
	}
	s := &session{
		worker: w, id: id, done: make(chan struct{}), ctx: ctx, cancel: cancel,
		events: make(chan workers.Event, len(script)+2),
	}
	req.RepositoryScope = append([]string(nil), req.RepositoryScope...)
	go s.replay(req, script, sequence, started)
	return s
}

func (s *session) ID() workers.SessionID        { return s.id }
func (s *session) Events() <-chan workers.Event { return s.events }

func (s *session) Cancel(ctx context.Context, _ workers.CancelReason) error {
	s.cancel()
	select {
	case <-s.done:
		return nil
	default:
	}
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return s.worker.failure(workers.ErrCancelled, "cancel wait interrupted", ctx.Err())
	}
}

func (s *session) Close() error {
	s.cancel()
	<-s.done
	return nil
}

func (s *session) RespondPermission(ctx context.Context, id string, decision workers.PermissionDecision) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending
	if ctx.Err() != nil || s.ctx.Err() != nil || p == nil || id == "" || p.request.ID != id ||
		p.answered || (!p.request.ExpiresAt.IsZero() && !time.Now().Before(p.request.ExpiresAt)) ||
		(decision != workers.PermissionAllow && decision != workers.PermissionDeny) {
		return s.worker.failure(workers.ErrPermissionDenied, "permission decision rejected", nil)
	}
	p.answered = true
	p.decision <- decision
	return nil
}

func (s *session) replay(req workers.StartRequest, script []workers.Event, seq uint64, started workers.EventKind) {
	defer s.cancel()
	defer close(s.done)
	defer close(s.events)

	stamp := func(event workers.Event) workers.Event {
		event.SessionID, event.Sequence, event.Timestamp = s.id, seq+1, time.Now().UTC()
		return event
	}
	emit := func(event workers.Event) {
		seq = event.Sequence
		s.events <- event
	}
	emit(stamp(workers.Event{Kind: started}))
	terminal := workers.Event{Kind: workers.EventSessionFinished}
	result := &workers.SessionResult{Outcome: workers.OutcomeSuccess}
	var outputBytes int64
	seenPermissions := make(map[string]bool)
	for _, scripted := range script {
		if s.ctx.Err() != nil {
			break
		}
		event := stamp(scripted)
		wire, err := json.Marshal(event)
		if err != nil || len(wire) > workers.MaxEventBytes {
			result = s.failed(workers.ErrOutputProtocolInvalid, "scripted event exceeds protocol bounds", err)
			break
		}
		outputBytes += int64(len(wire))
		if req.Limits.MaxOutputBytes > 0 && outputBytes > req.Limits.MaxOutputBytes {
			result = s.failed(workers.ErrSessionFailed, "session output limit reached", nil)
			break
		}
		switch event.Kind {
		case workers.EventSessionFinished:
			if event.Result == nil {
				result = s.failed(workers.ErrOutputProtocolInvalid, "terminal event has no result", nil)
			} else {
				result = event.Result
			}
		case workers.EventPermissionRequested:
			if event.Permission == nil || event.Permission.ID == "" || event.Permission.Operation == "" || seenPermissions[event.Permission.ID] {
				result = s.failed(workers.ErrOutputProtocolInvalid, "malformed permission request", nil)
			} else {
				seenPermissions[event.Permission.ID] = true
				result = s.mediate(event, func() { emit(event) })
			}
			if result == nil {
				continue
			}
		case workers.EventAssistantMessage, workers.EventProgress, workers.EventToolActivity, workers.EventUsage,
			workers.EventQuota, workers.EventRateLimited, workers.EventDiagnostic, workers.EventHeartbeat:
			emit(event)
			continue
		default:
			result = s.failed(workers.ErrOutputProtocolInvalid, "unexpected event kind in script", nil)
		}
		break
	}
	if err := s.ctx.Err(); err != nil {
		result = &workers.SessionResult{Outcome: workers.OutcomeIncomplete, Error: s.worker.failure(workers.ErrCancelled, "session cancelled", err)}
	} else if result == nil {
		result = &workers.SessionResult{Outcome: workers.OutcomeSuccess}
	}
	terminal.Result = result
	terminal = stamp(terminal)
	s.worker.mu.Lock()
	s.worker.sessions[s.id] = record{scope: req.RepositoryScope, ref: workers.SessionReference{
		ID: s.id, WorkspaceID: req.WorkspaceID, TaskID: req.TaskID, AttemptID: req.AttemptID, WorkingDir: req.WorkingDir,
		RepositoryRevision: req.RepositoryRevision, CredentialRef: req.CredentialRef, Provider: req.Provider,
		Transport: req.Transport, CLIVersion: s.worker.caps.Runtime.CLIVersion, Model: req.Model, LastSequence: terminal.Sequence,
	}}
	s.worker.mu.Unlock()
	emit(terminal)
}

func (s *session) failed(kind workers.ErrorKind, diagnostic string, cause error) *workers.SessionResult {
	return &workers.SessionResult{Outcome: workers.OutcomeFailed, Error: s.worker.failure(kind, diagnostic, cause)}
}

func (s *session) mediate(event workers.Event, emit func()) *workers.SessionResult {
	if s.worker.caps.Features[workers.FeaturePermissionRequests] != workers.Supported ||
		s.worker.caps.Features[workers.FeaturePermissionPause] != workers.Supported {
		return s.failed(workers.ErrPermissionDenied, "permission mediation unavailable", nil)
	}
	p := &pendingPermission{request: *event.Permission, decision: make(chan workers.PermissionDecision, 1)}
	s.mu.Lock()
	s.pending = p
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.pending = nil
		s.mu.Unlock()
	}()
	emit()
	var expiration <-chan time.Time
	if !p.request.ExpiresAt.IsZero() {
		timer := time.NewTimer(time.Until(p.request.ExpiresAt))
		defer timer.Stop()
		expiration = timer.C
	}
	select {
	case decision := <-p.decision:
		if decision == workers.PermissionAllow || !p.request.Required {
			return nil
		}
		return s.failed(workers.ErrPermissionDenied, "required permission denied", nil)
	case <-expiration:
		return s.failed(workers.ErrPermissionDenied, "permission request expired", nil)
	case <-s.ctx.Done():
		return nil
	}
}
