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

// runTurn executes a pending turn under the conversation lease, which is
// renewed until the turn is finalized. It is idempotent: a terminal turn is
// a no-op, and a persisted reply is delivered (keyed by its message ID)
// without running the worker again.
func (s *service) runTurn(ctx context.Context, first domain.ChatMessage) error {
	if first.Role != domain.ChatUser || first.Status != domain.ChatPending {
		return nil
	}
	// One turn at a time per conversation.
	lease, err := s.Store.Leases().AcquireLease(ctx, domain.LeaseKey{WorkspaceID: first.WorkspaceID, Kind: leaseKind, ID: first.OwnerID.String()},
		first.OwnerID, s.Holder, s.LeaseTTL)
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
	tctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lost := s.heartbeat(tctx, cancel, lease)

	err = s.turn(tctx, first, lease)
	if err != nil && lost() {
		return busy("chat_lease_lost", err)
	}
	return err
}

// fenced runs fn in a transaction that first re-checks the lease, so a
// holder that lost the conversation cannot commit. The chat repository has
// no fence parameter; the check and the write share one transaction.
func (s *service) fenced(ctx context.Context, lease domain.Lease, fn func(ctx context.Context) error) error {
	return s.Store.InTx(ctx, func(ctx context.Context) error {
		if _, err := s.Store.Leases().RenewLease(ctx, lease.Key, lease.Token, s.LeaseTTL); err != nil {
			return fmt.Errorf("chat lease lost: %w", err)
		}
		return fn(ctx)
	})
}

func (s *service) turn(ctx context.Context, first domain.ChatMessage, lease domain.Lease) error {
	chat := s.Store.Chat()
	msg, err := chat.GetChatMessage(ctx, first.WorkspaceID, first.OwnerID, first.ID)
	if err != nil {
		return fmt.Errorf("reload chat turn: %w", err)
	}
	if msg.Status != domain.ChatPending {
		return nil
	}

	if err := s.authorize(ctx, msg.OwnerID, msg.WorkspaceID, domain.ActionChat, "chat", msg.ID.String(), msg.Source); err != nil {
		if errors.Is(err, domain.ErrPermissionDenied) {
			// Definitive denial: no worker, no retry, no reply.
			s.Logger.Warn("chat turn denied", "message_id", msg.ID)
			return s.finalize(ctx, lease, msg, domain.ChatFailed)
		}
		return err
	}
	if !msg.Route.Private || msg.Route.Destination == "" {
		s.Logger.Warn("chat turn has no private route", "message_id", msg.ID)
		return s.finalize(ctx, lease, msg, domain.ChatFailed)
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
			ID:        ports.NewID[domain.ChatMessageID](s.IDs),
			Ownership: msg.Ownership,
			Role:      domain.ChatAssistant,
			Status:    out.status,
			Content:   out.content,
			Source:    domain.SourceRef{Source: msg.Source.Source, Key: "reply:" + msg.ID.String()},
			Route:     msg.Route,
			ReplyTo:   msg.ID,
			RunID:     out.runID,
			JobID:     msg.JobID,
			CreatedAt: s.Clock.Now(),
		}
		// CompletedAt stays zero until delivery is confirmed.
		err = s.fenced(ctx, lease, func(ctx context.Context) error {
			stored, _, err := chat.AppendChatMessage(ctx, r)
			reply = &stored
			return err
		})
		if err != nil {
			return fmt.Errorf("persist chat reply: %w", err)
		}
	}

	if reply.CompletedAt.IsZero() {
		// The persisted reply ID is the delivery idempotency key: adapters
		// must treat a repeated Message.ID as the same delivery, so an
		// uncertain send is resent safely until it is marked delivered.
		// Deliver only to the route persisted at admission, never the source.
		if err := s.Notifier.NotifyChat(ctx, ports.ChatReply{Message: *reply, Route: msg.Route}); err != nil {
			return fmt.Errorf("deliver chat reply: %w", err)
		}
		delivered := *reply
		delivered.CompletedAt = s.Clock.Now()
		if err := s.fenced(ctx, lease, func(ctx context.Context) error {
			return chat.UpdateChatMessage(ctx, delivered)
		}); err != nil {
			return fmt.Errorf("mark chat reply delivered: %w", err)
		}
		reply = &delivered
	}
	return s.finalize(ctx, lease, msg, reply.Status)
}

func (s *service) finalize(ctx context.Context, lease domain.Lease, msg domain.ChatMessage, status domain.ChatStatus) error {
	msg.Status = status
	msg.CompletedAt = s.Clock.Now()
	err := s.fenced(ctx, lease, func(ctx context.Context) error {
		return s.Store.Chat().UpdateChatMessage(ctx, msg)
	})
	if err != nil {
		return fmt.Errorf("finalize chat turn: %w", err)
	}
	return nil
}

// existingReply finds the assistant reply for msg. The repository has no
// reply lookup, so it pages backwards over the messages after msg, however
// many later turns were queued.
func (s *service) existingReply(ctx context.Context, msg domain.ChatMessage) (*domain.ChatMessage, error) {
	var before int64
	for {
		page, err := s.Store.Chat().ListChatMessages(ctx, msg.WorkspaceID, msg.OwnerID, before, historyPage)
		if err != nil {
			return nil, fmt.Errorf("list chat messages: %w", err)
		}
		if len(page) == 0 {
			return nil, nil
		}
		for i := len(page) - 1; i >= 0; i-- {
			m := page[i]
			if m.Seq <= msg.Seq {
				return nil, nil
			}
			if m.Role == domain.ChatAssistant && m.ReplyTo == msg.ID {
				return &m, nil
			}
		}
		before = page[0].Seq
	}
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
	run := domain.Run{
		ID: runID, Ownership: msg.Ownership, Kind: domain.RunChat, Attempt: 1, Version: 1,
		Requested: target.Route, Selected: target.Route, Status: domain.RunStarting, StartedAt: s.Clock.Now(),
	}
	if err := s.fenced(ctx, lease, func(tx context.Context) error {
		ok, err := s.Store.Capacity().ReserveSlot(tx, ports.SlotRequest{
			Pool: ports.PoolChat, WorkspaceID: msg.WorkspaceID,
			Provider: target.Route.Provider, AccountRef: target.Route.AccountRef, Holder: runID,
		}, target.Limits)
		if err != nil {
			return fmt.Errorf("reserve chat slot: %w", err)
		}
		if !ok {
			return busy("chat_capacity", nil)
		}
		if err := s.Store.Runs().CreateRun(tx, run); err != nil {
			return fmt.Errorf("create chat run: %w", err)
		}
		return nil
	}); err != nil {
		return outcome{}, err
	}
	holdSlot := false
	// The slot is released only after the session is confirmed stopped; if
	// cleanup is uncertain, the slot stays held until recovery confirms.
	defer func() {
		if holdSlot {
			return
		}
		if err := s.Store.Capacity().ReleaseSlot(context.WithoutCancel(ctx), runID); err != nil {
			s.Logger.Warn("release chat slot", "run_id", runID, "error", err)
		}
	}()

	res, fail := s.session(ctx, target, msg, run, prompt)

	if res.uncertain {
		// Keep the run non-terminal so recovery finds it, and keep the slot.
		holdSlot = true
		s.finishRun(ctx, run, domain.RunRunning, "cleanup_uncertain", lease)
		s.Logger.Error("chat session cleanup uncertain; slot held for recovery", "run_id", runID)
		return failed(runID, "the provider session did not stop cleanly"), nil
	}
	if ctx.Err() != nil {
		s.finishRun(ctx, run, domain.RunCancelled, "cancelled", lease)
		return outcome{}, fmt.Errorf("chat turn interrupted: %w", ctx.Err())
	}
	s.finishRun(ctx, run, res.run, fail.category, lease)
	if res.run != domain.RunSucceeded {
		return failed(runID, fail.public), nil
	}
	return outcome{status: domain.ChatCompleted, content: res.text, runID: runID}, nil
}

type sessionResult struct {
	run  domain.RunStatus
	text string
	// uncertain is set when the adapter could not confirm the session's
	// processes stopped.
	uncertain bool
}

type failure struct{ category, public string }

func (s *service) finishRun(ctx context.Context, run domain.Run, status domain.RunStatus, category string, lease domain.Lease) {
	next := run
	next.Status, next.FailureCategory, next.Version = status, category, run.Version+1
	if status.Terminal() {
		next.FinishedAt = s.Clock.Now()
	}
	if err := s.Store.Runs().UpdateRun(context.WithoutCancel(ctx), next, run.Version, lease.Fence()); err != nil {
		s.Logger.Warn("update chat run", "run_id", run.ID, "error", err)
	}
}

// heartbeat renews the conversation lease and cancels the turn if it is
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
//
// A route bound to an isolated launcher (Target.Sandboxed) runs as is. An
// ACP route runs on the host only with permission mediation. Any other
// (headless) route runs in a per-turn sandbox, unless the workspace policy
// requires mediation, which a headless CLI cannot provide.
func (s *service) session(ctx context.Context, t Target, msg domain.ChatMessage, run domain.Run, prompt string) (res sessionResult, fail failure) {
	runID := run.ID
	req := t.Request
	req.WorkspaceID = workers.WorkspaceID(msg.WorkspaceID.String())
	req.TaskID = workers.TaskID(msg.ID.String())
	req.AttemptID = workers.AttemptID(runID.String())
	req.Prompt = prompt
	req.RepositoryScope = nil
	req.AcceptanceCriteria = nil
	req.Policy.Role = workers.RoleManager
	req.Policy.ApprovalMode = workers.ApprovalNone
	if req.Limits.SessionTimeout <= 0 {
		req.Limits.SessionTimeout = s.TurnTimeout
	}
	var start func(context.Context, workers.StartRequest) (workers.Session, error)
	if t.Worker != nil {
		start = t.Worker.Start
	}
	switch {
	case t.Sandboxed:
	case req.Transport == workers.ACP:
		req.Policy.RequirePermissionMediation = true
	case req.Policy.RequirePermissionMediation:
		return sessionResult{run: domain.RunFailed}, failure{
			category: string(workers.ErrCapabilityUnsupported), public: "the workspace policy requires permission mediation, which headless chat cannot provide",
		}
	case s.Sandbox == nil:
		return sessionResult{run: domain.RunFailed}, failure{
			category: string(workers.ErrCapabilityUnsupported), public: "headless chat requires a Docker sandbox",
		}
	default:
		start = func(ctx context.Context, req workers.StartRequest) (workers.Session, error) {
			return s.Sandbox.StartChat(ctx, run, req)
		}
		// The sandbox is released after the session closes, whatever the
		// outcome. A confirmed release proves every process of the session
		// is gone, which settles any cleanup uncertainty the adapter
		// reported; the session's own outcome and failure are kept. An
		// unconfirmed release keeps the run for recovery.
		defer func() {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.SandboxCleanupTimeout)
			defer cancel()
			if err := s.Sandbox.ReleaseChat(cctx, run); err != nil {
				res.uncertain = true
				s.Logger.Warn("release chat sandbox", "run_id", runID, "error", err)
				return
			}
			res.uncertain = false
		}()
	}

	if start == nil {
		return sessionResult{run: domain.RunFailed}, failure{category: string(workers.ErrCapabilityUnsupported), public: "no worker is available for chat"}
	}
	sess, err := start(ctx, req)
	if err != nil {
		return sessionResult{run: domain.RunFailed}, classify(err)
	}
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
	uncertain := finished != nil && finished.CleanupUncertain
	if err := sess.Close(); err != nil {
		uncertain = true
		s.Logger.Warn("close chat session", "run_id", runID, "error", err)
	}

	if cancelled {
		return sessionResult{run: domain.RunCancelled, uncertain: uncertain}, failure{"cancelled", "cancelled"}
	}
	if finished == nil || finished.Outcome != workers.OutcomeSuccess {
		f := failure{"session_failed", "the provider session did not complete"}
		if finished != nil && finished.Error != nil {
			f = classify(finished.Error)
		}
		return sessionResult{run: domain.RunFailed, uncertain: uncertain}, f
	}
	text := truncate(s.redact(strings.Join(parts, "\n\n")), MaxReplyBytes)
	if text == "" {
		return sessionResult{run: domain.RunFailed, uncertain: uncertain}, failure{"empty_reply", "the provider returned no reply"}
	}
	return sessionResult{run: domain.RunSucceeded, text: text, uncertain: uncertain}, failure{}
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
