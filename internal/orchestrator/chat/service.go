// Package chat implements the manager conversation: one conversation per
// (workspace, owner) shared by Discord and the console. Turns are admitted
// with a verified private reply route, run as chat-pool worker sessions with
// no repository, publication, approval or dispatch authority, and answered
// only through the persisted route. A turn never creates a job.
package chat

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

// Limits on persisted text.
const (
	MaxUserBytes  = 16 << 10
	MaxReplyBytes = 16 << 10
	// MaxJobSummaryBytes bounds the job summary included in a prompt.
	MaxJobSummaryBytes = 2 << 10
)

const (
	defaultTurnTimeout = 5 * time.Minute
	leaseKind          = "chat"
)

// Submission is an authenticated, already-bound manager chat turn. The
// control plane resolves WorkspaceID and UserID from the verified identity
// and binding; there is no conversation ID, so a caller can only reach its
// own history.
type Submission struct {
	WorkspaceID domain.WorkspaceID
	UserID      domain.UserID
	Identity    domain.ExternalIdentity
	// Event is the stable source event; its key makes replay idempotent.
	Event domain.SourceRef
	// Route is the adapter-verified private reply destination.
	Route domain.ReplyRoute
	Text  string
	// JobID optionally references a job from a bound job thread.
	JobID domain.JobID
}

// HistoryQuery reads the caller's own transcript.
type HistoryQuery struct {
	WorkspaceID domain.WorkspaceID
	UserID      domain.UserID
	// BeforeSeq pages backwards; 0 means latest.
	BeforeSeq int64
	Limit     int
}

// Service is the port used by the control plane (Discord, console).
type Service interface {
	// Submit admits a turn: it authorizes, persists the pending user turn
	// with its reply route and enqueues a chat.turn wake-up atomically.
	// Replaying the same source event returns the existing turn.
	Submit(ctx context.Context, s Submission) (domain.ChatMessage, error)
	// History returns the caller's own messages in ascending Seq order.
	History(ctx context.Context, q HistoryQuery) ([]domain.ChatMessage, error)
	// HandleWakeup runs the turn referenced by a chat.turn wake-up.
	HandleWakeup(ctx context.Context, w ports.Wakeup) error
}

// Target is the resolved chat route for a workspace.
type Target struct {
	Worker workers.Worker
	// Request is the start template: provider, transport, model, credential
	// reference, env allowlist, limits and an absolute, empty scratch
	// WorkingDir and mediation policy. The service sets identity and prompt.
	Request workers.StartRequest
	// Sandboxed may be set only when Worker is bound to an isolated launcher.
	// A scratch working directory is not sufficient.
	Sandboxed bool
	// Limits are the effective chat-pool caps at each capacity scope.
	Limits ports.SlotLimits
	Route  domain.WorkerRoute
}

// Router resolves the configured chat route for a workspace. Missing or
// unverified routes return an error; the service never falls back.
type Router interface {
	ChatTarget(ctx context.Context, ws domain.WorkspaceID) (Target, error)
}

// Sandbox runs a chat turn's session in an isolated sandbox attributed to
// the turn's chat run (internal/orchestrator/hosts). It serves routes that
// cannot mediate permissions on the host, such as headless CLIs, when the
// workspace policy lets the sandbox be the boundary.
type Sandbox interface {
	// StartChat creates the run's sandbox, binds the run's recorded route to
	// it and starts the session there.
	StartChat(ctx context.Context, run domain.Run, req workers.StartRequest) (workers.Session, error)
	// ReleaseChat stops and removes every sandbox attributed to run; it
	// returns nil only once that is confirmed.
	ReleaseChat(ctx context.Context, run domain.Run) error
}

// Deps are the service dependencies.
type Deps struct {
	Store      ports.Store
	Queue      ports.Queue
	Authorizer ports.Authorizer
	Notifier   ports.Notifier
	Router     Router
	// Sandbox optionally hosts turns whose route cannot mediate
	// permissions on the host. Without it such turns fail closed.
	Sandbox Sandbox
	// SandboxCleanupTimeout bounds sandbox release after a turn; default 1m.
	SandboxCleanupTimeout time.Duration
	Clock                 ports.Clock
	IDs                   ports.IDGenerator
	Logger                *slog.Logger
	// Redact adds operator-specific scrubbing after [DefaultRedact], which
	// is always applied before persistence; nil adds nothing.
	Redact func(string) string
	// Holder identifies this process in conversation leases.
	Holder string
	// TurnTimeout bounds a session when the route sets no timeout.
	TurnTimeout time.Duration
	// LeaseTTL and LeaseHeartbeat default to the domain defaults.
	LeaseTTL       time.Duration
	LeaseHeartbeat time.Duration
}

type service struct {
	Deps
}

var _ Service = (*service)(nil)

// New returns a Service.
func New(d Deps) (Service, error) {
	if d.Store == nil || d.Queue == nil || d.Authorizer == nil || d.Notifier == nil || d.Router == nil {
		return nil, domain.Permanent(domain.KindInvalid, "chat_deps_missing", "chat service requires store, queue, authorizer, notifier and router", nil)
	}
	if d.Clock == nil {
		d.Clock = ports.SystemClock{}
	}
	if d.IDs == nil {
		d.IDs = ports.RandomIDs{}
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Holder == "" {
		d.Holder = "munibot"
	}
	if d.SandboxCleanupTimeout <= 0 {
		d.SandboxCleanupTimeout = time.Minute
	}
	if d.TurnTimeout <= 0 {
		d.TurnTimeout = defaultTurnTimeout
	}
	if d.LeaseTTL <= 0 {
		d.LeaseTTL = domain.DefaultLeaseTTL
	}
	if d.LeaseHeartbeat <= 0 {
		d.LeaseHeartbeat = domain.DefaultLeaseHeartbeat
	}
	return &service{Deps: d}, nil
}

func (s *service) authorize(ctx context.Context, user domain.UserID, ws domain.WorkspaceID, action domain.Action, targetType, targetID string, src domain.SourceRef) error {
	err := s.Authorizer.Authorize(ctx, ports.AuthzRequest{
		UserID: user, WorkspaceID: ws, Action: action,
		TargetType: targetType, TargetID: targetID, Source: src,
	})
	if err != nil {
		return fmt.Errorf("authorize %s: %w", action, err)
	}
	return nil
}

func (s *service) Submit(ctx context.Context, in Submission) (domain.ChatMessage, error) {
	own := domain.Ownership{WorkspaceID: in.WorkspaceID, OwnerID: in.UserID}
	if err := own.Validate(); err != nil {
		return domain.ChatMessage{}, err
	}
	if err := in.Event.Validate(); err != nil {
		return domain.ChatMessage{}, err
	}
	if err := in.Identity.Validate(); err != nil {
		return domain.ChatMessage{}, err
	}
	// Without a private destination the turn is not accepted at all.
	if err := in.Route.ValidateFor(in.Identity); err != nil {
		return domain.ChatMessage{}, err
	}
	text := strings.TrimSpace(in.Text)
	if text == "" || len(text) > MaxUserBytes || !utf8.ValidString(text) {
		return domain.ChatMessage{}, domain.Permanent(domain.KindInvalid, "chat_text_invalid", "chat text must be non-empty valid text within the size limit", nil)
	}
	if err := s.authorize(ctx, in.UserID, in.WorkspaceID, domain.ActionChat, "chat", "", in.Event); err != nil {
		return domain.ChatMessage{}, err
	}
	if !in.JobID.IsZero() {
		if err := s.authorize(ctx, in.UserID, in.WorkspaceID, domain.ActionRead, "job", in.JobID.String(), in.Event); err != nil {
			return domain.ChatMessage{}, err
		}
		if _, err := s.Store.Jobs().GetJob(ctx, in.WorkspaceID, in.JobID); err != nil {
			return domain.ChatMessage{}, fmt.Errorf("load referenced job: %w", err)
		}
	}
	msg := domain.ChatMessage{
		ID:        ports.NewID[domain.ChatMessageID](s.IDs),
		Ownership: own,
		Role:      domain.ChatUser,
		Status:    domain.ChatPending,
		Content:   s.redact(text),
		Source:    in.Event,
		Route:     in.Route,
		JobID:     in.JobID,
		CreatedAt: s.Clock.Now(),
	}
	var stored domain.ChatMessage
	err := s.Store.InTx(ctx, func(ctx context.Context) error {
		var err error
		stored, _, err = s.Store.Chat().AppendChatMessage(ctx, msg)
		if err != nil {
			return fmt.Errorf("append chat message: %w", err)
		}
		if stored.Status != domain.ChatPending {
			return nil
		}
		return s.Queue.Enqueue(ctx, wakeup(stored))
	})
	if err != nil {
		return domain.ChatMessage{}, err
	}
	return stored, nil
}

func (s *service) redact(text string) string {
	text = DefaultRedact(text)
	if s.Redact != nil {
		text = s.Redact(text)
	}
	return text
}

func wakeup(m domain.ChatMessage) ports.Wakeup {
	return ports.Wakeup{
		Kind:        ports.WakeChatTurn,
		WorkspaceID: m.WorkspaceID,
		OwnerID:     m.OwnerID,
		TargetID:    m.ID.String(),
		UniqueKey:   "chat.turn:" + m.ID.String(),
	}
}

func (s *service) History(ctx context.Context, q HistoryQuery) ([]domain.ChatMessage, error) {
	if err := (domain.Ownership{WorkspaceID: q.WorkspaceID, OwnerID: q.UserID}).Validate(); err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, q.UserID, q.WorkspaceID, domain.ActionChat, "chat", "", domain.SourceRef{}); err != nil {
		return nil, err
	}
	limit := q.Limit
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	msgs, err := s.Store.Chat().ListChatMessages(ctx, q.WorkspaceID, q.UserID, q.BeforeSeq, limit)
	if err != nil {
		return nil, fmt.Errorf("list chat messages: %w", err)
	}
	return msgs, nil
}

func (s *service) HandleWakeup(ctx context.Context, w ports.Wakeup) error {
	if w.Kind != ports.WakeChatTurn {
		return domain.Permanent(domain.KindInvalid, "wrong_wakeup_kind", "not a chat turn wake-up", nil)
	}
	id, err := domain.ParseID[domain.ChatMessageID](w.TargetID)
	if err != nil {
		return err
	}
	msg, err := s.Store.Chat().GetChatMessage(ctx, w.WorkspaceID, w.OwnerID, id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			// A stale wake-up for a record outside (workspace, owner) is harmless.
			s.Logger.Warn("chat wake-up target not found", "message_id", id)
			return nil
		}
		return fmt.Errorf("load chat turn: %w", err)
	}
	return s.runTurn(ctx, msg)
}
