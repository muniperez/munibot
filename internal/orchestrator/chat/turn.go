package chat

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

// outcome is the result of one manager session.
type outcome struct {
	status  domain.ChatStatus
	content string
	runID   domain.RunID
}

func busy(code string, cause error) error {
	return domain.Transient(domain.KindUnavailable, code, "chat turn cannot start yet", cause)
}

// runTurn executes a pending turn. It is idempotent: a terminal turn is a
// no-op and a reply that was persisted but not yet delivered is redelivered
// without running the worker again.
func (s *service) runTurn(ctx context.Context, ws domain.WorkspaceID, owner domain.UserID, id domain.ChatMessageID) error {
	chat := s.Store.Chat()
	msg, err := chat.GetChatMessage(ctx, ws, owner, id)
	if err != nil {
		return fmt.Errorf("load chat turn: %w", err)
	}
	if msg.Role != domain.ChatUser || msg.Status != domain.ChatPending {
		return nil
	}

	// One turn at a time per conversation.
	lease, err := s.Store.Leases().AcquireLease(ctx, domain.LeaseKey{WorkspaceID: ws, Kind: leaseKind, ID: owner.String()},
		owner, s.Holder, s.LeaseTTL)
	if err != nil {
		if errors.Is(err, domain.ErrConflict) {
			return busy("chat_conversation_busy", err)
		}
		return fmt.Errorf("acquire chat lease: %w", err)
	}
	defer func() {
		if err := s.Store.Leases().ReleaseLease(context.WithoutCancel(ctx), lease.Key, lease.Token); err != nil {
			s.Logger.Warn("release chat lease", "error", err)
		}
	}()

	if msg, err = chat.GetChatMessage(ctx, ws, owner, id); err != nil {
		return fmt.Errorf("reload chat turn: %w", err)
	}
	if msg.Status != domain.ChatPending {
		return nil
	}

	if err := s.authorize(ctx, owner, ws, domain.ActionChat, "chat", id.String(), msg.Source); err != nil {
		if errors.Is(err, domain.ErrPermissionDenied) {
			// Definitive denial: no worker, no retry, no reply.
			s.Logger.Warn("chat turn denied", "message_id", id)
			return s.finalize(ctx, msg, domain.ChatFailed)
		}
		return err
	}
	if !msg.Route.Private || msg.Route.Destination == "" {
		s.Logger.Warn("chat turn has no private route", "message_id", id)
		return s.finalize(ctx, msg, domain.ChatFailed)
	}

	reply, err := s.existingReply(ctx, msg)
	if err != nil {
		return err
	}
	if reply == nil {
		out, err := s.execute(ctx, msg, lease)
		if err != nil {
			return err
		}
		r := domain.ChatMessage{
			ID:          ports.NewID[domain.ChatMessageID](s.IDs),
			Ownership:   msg.Ownership,
			Role:        domain.ChatAssistant,
			Status:      out.status,
			Content:     out.content,
			Source:      domain.SourceRef{Source: msg.Source.Source, Key: "reply:" + msg.ID.String()},
			Route:       msg.Route,
			ReplyTo:     msg.ID,
			RunID:       out.runID,
			JobID:       msg.JobID,
			CreatedAt:   s.Clock.Now(),
			CompletedAt: s.Clock.Now(),
		}
		stored, _, err := chat.AppendChatMessage(ctx, r)
		if err != nil {
			return fmt.Errorf("persist chat reply: %w", err)
		}
		reply = &stored
	}

	// Deliver only to the route persisted at admission, never to the source.
	if err := s.Notifier.NotifyChat(ctx, ports.ChatReply{Message: *reply, Route: msg.Route}); err != nil {
		return fmt.Errorf("deliver chat reply: %w", err)
	}
	return s.finalize(ctx, msg, reply.Status)
}

func (s *service) finalize(ctx context.Context, msg domain.ChatMessage, status domain.ChatStatus) error {
	msg.Status = status
	msg.CompletedAt = s.Clock.Now()
	if err := s.Store.Chat().UpdateChatMessage(ctx, msg); err != nil {
		return fmt.Errorf("finalize chat turn: %w", err)
	}
	return nil
}

func (s *service) existingReply(ctx context.Context, msg domain.ChatMessage) (*domain.ChatMessage, error) {
	recent, err := s.Store.Chat().ListChatMessages(ctx, msg.WorkspaceID, msg.OwnerID, 0, 4*domain.ChatHistoryMaxExchanges)
	if err != nil {
		return nil, fmt.Errorf("list chat messages: %w", err)
	}
	for i := len(recent) - 1; i >= 0; i-- {
		if recent[i].Role == domain.ChatAssistant && recent[i].ReplyTo == msg.ID {
			m := recent[i]
			return &m, nil
		}
	}
	return nil, nil
}

func failed(runID domain.RunID, reason string) outcome {
	return outcome{status: domain.ChatFailed, runID: runID, content: "The manager could not answer this message (" + reason + "). Nothing was changed; you can send it again."}
}

// execute runs the manager session. A returned error means the turn should
// stay pending and be retried; provider failures are returned as a failed
// outcome instead.
func (s *service) execute(ctx context.Context, msg domain.ChatMessage, lease domain.Lease) (outcome, error) {
	target, err := s.Router.ChatTarget(ctx, msg.WorkspaceID)
	if err != nil {
		s.Logger.Warn("chat route unavailable", "message_id", msg.ID, "error", err)
		return failed(domain.RunID{}, "chat route unavailable"), nil
	}
	prompt, err := s.buildPrompt(ctx, msg)
	if err != nil {
		return outcome{}, err
	}

	runID := ports.NewID[domain.RunID](s.IDs)
	ok, err := s.Store.Capacity().ReserveSlot(ctx, ports.SlotRequest{
		Pool: ports.PoolChat, WorkspaceID: msg.WorkspaceID,
		Provider: target.Route.Provider, AccountRef: target.Route.AccountRef, Holder: runID,
	}, target.Limits)
	if err != nil {
		return outcome{}, fmt.Errorf("reserve chat slot: %w", err)
	}
	if !ok {
		return outcome{}, busy("chat_capacity", nil)
	}
	// The slot is released only after the session is confirmed stopped.
	defer func() {
		if err := s.Store.Capacity().ReleaseSlot(context.WithoutCancel(ctx), runID); err != nil {
			s.Logger.Warn("release chat slot", "run_id", runID, "error", err)
		}
	}()

	run := domain.Run{
		ID: runID, Ownership: msg.Ownership, Kind: domain.RunChat, Attempt: 1, Version: 1,
		Requested: target.Route, Selected: target.Route, Status: domain.RunStarting, StartedAt: s.Clock.Now(),
	}
	if err := s.Store.Runs().CreateRun(ctx, run); err != nil {
		return outcome{}, fmt.Errorf("create chat run: %w", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	leaseLost := s.heartbeat(runCtx, cancel, lease)

	status, reason := s.session(runCtx, target, msg, runID, prompt)

	if leaseLost() {
		return outcome{}, busy("chat_lease_lost", nil)
	}
	if ctx.Err() != nil {
		s.finishRun(ctx, run, domain.RunCancelled, "cancelled", lease)
		return outcome{}, fmt.Errorf("chat turn interrupted: %w", ctx.Err())
	}
	s.finishRun(ctx, run, status.run, reason.category, lease)
	if status.run != domain.RunSucceeded {
		return failed(runID, reason.public), nil
	}
	return outcome{status: domain.ChatCompleted, content: status.text, runID: runID}, nil
}

type sessionResult struct {
	run  domain.RunStatus
	text string
}

type failure struct{ category, public string }

func (s *service) finishRun(ctx context.Context, run domain.Run, status domain.RunStatus, category string, lease domain.Lease) {
	next := run
	next.Status, next.FailureCategory, next.FinishedAt, next.Version = status, category, s.Clock.Now(), run.Version+1
	if err := s.Store.Runs().UpdateRun(context.WithoutCancel(ctx), next, run.Version, lease.Fence()); err != nil {
		s.Logger.Warn("update chat run", "run_id", run.ID, "error", err)
	}
}

// heartbeat renews the conversation lease and cancels the session if it is
// lost, so a stale holder cannot keep running or commit.
func (s *service) heartbeat(ctx context.Context, cancel context.CancelFunc, lease domain.Lease) func() bool {
	lost := make(chan struct{})
	go func() {
		t := time.NewTicker(s.LeaseHeartbeat)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if _, err := s.Store.Leases().RenewLease(ctx, lease.Key, lease.Token, s.LeaseTTL); err != nil && ctx.Err() == nil {
					s.Logger.Warn("chat lease lost", "error", err)
					close(lost)
					cancel()
					return
				}
			}
		}
	}()
	return func() bool {
		select {
		case <-lost:
			return true
		default:
			return false
		}
	}
}

// session starts the worker and drains its events through the terminal one.
func (s *service) session(ctx context.Context, t Target, msg domain.ChatMessage, runID domain.RunID, prompt string) (sessionResult, failure) {
	req := t.Request
	req.WorkspaceID = workers.WorkspaceID(msg.WorkspaceID.String())
	req.TaskID = workers.TaskID(msg.ID.String())
	req.AttemptID = workers.AttemptID(runID.String())
	req.Prompt = prompt
	req.RepositoryScope = nil
	req.AcceptanceCriteria = nil
	req.Policy = workers.PolicyContext{Role: workers.RoleManager, ApprovalMode: workers.ApprovalNone, RequirePermissionMediation: true}
	if req.Limits.SessionTimeout <= 0 {
		req.Limits.SessionTimeout = s.TurnTimeout
	}

	sess, err := t.Worker.Start(ctx, req)
	if err != nil {
		return sessionResult{run: domain.RunFailed}, classify(err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			s.Logger.Warn("close chat session", "run_id", runID, "error", err)
		}
	}()

	var parts []string
	var finished *workers.SessionResult
	cancelled := false
	events := sess.Events()
	for events != nil {
		select {
		case <-ctx.Done():
			if !cancelled {
				cancelled = true
				cctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				if err := sess.Cancel(cctx, workers.CancelShutdown); err != nil {
					s.Logger.Warn("cancel chat session", "run_id", runID, "error", err)
				}
				stop()
			}
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			switch ev.Kind {
			case workers.EventAssistantMessage:
				if text := strings.TrimSpace(ev.Text); text != "" {
					parts = append(parts, text)
				}
			case workers.EventPermissionRequested:
				// Chat sessions hold no tool authority.
				if ev.Permission != nil {
					if err := sess.RespondPermission(ctx, ev.Permission.ID, workers.PermissionDeny); err != nil {
						s.Logger.Warn("deny chat permission", "run_id", runID, "error", err)
					}
				}
			case workers.EventSessionFinished:
				finished = ev.Result
			}
		}
	}

	if cancelled {
		return sessionResult{run: domain.RunCancelled}, failure{"cancelled", "cancelled"}
	}
	if finished == nil || finished.Outcome != workers.OutcomeSuccess {
		f := failure{"session_failed", "the provider session did not complete"}
		if finished != nil && finished.Error != nil {
			f = classify(finished.Error)
		}
		return sessionResult{run: domain.RunFailed}, f
	}
	text := truncate(s.Redact(strings.Join(parts, "\n\n")), MaxReplyBytes)
	if text == "" {
		return sessionResult{run: domain.RunFailed}, failure{"empty_reply", "the provider returned no reply"}
	}
	return sessionResult{run: domain.RunSucceeded, text: text}, failure{}
}

// classify maps a worker error to a safe category and public reason. Provider
// diagnostics are untrusted and never copied into replies.
func classify(err error) failure {
	var we *workers.Error
	if errors.As(err, &we) {
		pub := "the provider session failed"
		switch we.Kind {
		case workers.ErrQuotaExhausted, workers.ErrRateLimited:
			pub = "the provider is out of quota or rate limited"
		case workers.ErrAuthenticationRequired, workers.ErrAuthenticationRejected,
			workers.ErrConfigurationInvalid, workers.ErrCapabilityUnsupported,
			workers.ErrProviderUnavailable, workers.ErrTransportUnavailable:
			pub = "the chat provider is not available"
		case workers.ErrStartupTimeout:
			pub = "the provider timed out"
		}
		return failure{string(we.Kind), pub}
	}
	return failure{"session_failed", "the provider session failed"}
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
