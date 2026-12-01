package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// ChatRepo implements ports.ChatRepository on Postgres. Every read and write
// is scoped by (workspace, owner), the conversation identity.
type ChatRepo struct{ db *DB }

// NewChatRepo returns a chat repository backed by db.
func NewChatRepo(db *DB) *ChatRepo { return &ChatRepo{db: db} }

var _ ports.ChatRepository = (*ChatRepo)(nil)

const chatColumns = `id, workspace_id, owner_id, seq, role, status, content,
 source, source_key, source_event_id, source_url,
 route_source, route_destination, route_provider, route_subject, route_display_name, route_login_name, route_private,
 reply_to, run_id, job_id, created_at, completed_at`

func scanChat(row pgx.Row) (domain.ChatMessage, error) {
	var (
		m                domain.ChatMessage
		role, status     string
		source, routeSrc string
		routeProvider    string
		completed        *time.Time
		replyTo          *uuid.UUID
		runID, jobID     *uuid.UUID
	)
	err := row.Scan(&m.ID, &m.WorkspaceID, &m.OwnerID, &m.Seq, &role, &status, &m.Content,
		&source, &m.Source.Key, &m.Source.EventID, &m.Source.URL,
		&routeSrc, &m.Route.Destination, &routeProvider, &m.Route.Recipient.Subject,
		&m.Route.Recipient.DisplayName, &m.Route.Recipient.LoginName, &m.Route.Private,
		&replyTo, &runID, &jobID, &m.CreatedAt, &completed)
	if err != nil {
		return domain.ChatMessage{}, err
	}
	m.Role, m.Status = domain.ChatRole(role), domain.ChatStatus(status)
	m.Source.Source = domain.Source(source)
	m.Route.Source = domain.Source(routeSrc)
	m.Route.Recipient.Provider = domain.Provider(routeProvider)
	m.CompletedAt = timeOrZero(completed)
	if replyTo != nil {
		m.ReplyTo = domain.IDFromUUID[domain.ChatMessageID](*replyTo)
	}
	if runID != nil {
		m.RunID = domain.IDFromUUID[domain.RunID](*runID)
	}
	if jobID != nil {
		m.JobID = domain.IDFromUUID[domain.JobID](*jobID)
	}
	return m, nil
}

func uuidPtr(id interface {
	IsZero() bool
	UUID() uuid.UUID
}) *uuid.UUID {
	if id.IsZero() {
		return nil
	}
	u := id.UUID()
	return &u
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func chatNotFound() error {
	return domain.Permanent(domain.KindNotFound, "not_found", "not found", nil)
}

// AppendChatMessage assigns the next Seq in the (workspace, owner)
// conversation and inserts m. A user message whose source key already exists
// returns the stored message with created=false.
func (r *ChatRepo) AppendChatMessage(ctx context.Context, m domain.ChatMessage) (domain.ChatMessage, bool, error) {
	if err := m.Ownership.Validate(); err != nil {
		return domain.ChatMessage{}, false, err
	}
	if m.Role != domain.ChatUser && m.Role != domain.ChatAssistant {
		return domain.ChatMessage{}, false, domain.Permanent(domain.KindInvalid, "chat_invalid", "chat message requires a valid role", nil)
	}
	if m.Role == domain.ChatUser {
		if err := m.Source.Validate(); err != nil {
			return domain.ChatMessage{}, false, err
		}
		if !m.Route.Private || m.Route.Destination == "" {
			return domain.ChatMessage{}, false, domain.Permanent(domain.KindInvalid, "reply_route_not_private", "user turns require a private reply route", nil)
		}
	}
	if m.Status == "" {
		m.Status = domain.ChatPending
	}
	if m.ID.IsZero() {
		m.ID = domain.IDFromUUID[domain.ChatMessageID](uuid.New())
	}
	var (
		stored  domain.ChatMessage
		created bool
	)
	err := r.db.WithTx(ctx, func(ctx context.Context) error {
		q := r.db.Querier(ctx)
		// The conversation row lock serializes appends so Seq stays gapless
		// and duplicate user messages are detected without a race.
		if _, err := q.Exec(ctx, `
INSERT INTO orch_chat_conversations (workspace_id, owner_id) VALUES ($1, $2)
ON CONFLICT (workspace_id, owner_id) DO UPDATE SET last_seq = orch_chat_conversations.last_seq`,
			m.WorkspaceID, m.OwnerID); err != nil {
			return fmt.Errorf("lock conversation: %w", err)
		}
		if err := q.QueryRow(ctx, `SELECT last_seq + 1 FROM orch_chat_conversations
WHERE workspace_id=$1 AND owner_id=$2`, m.WorkspaceID, m.OwnerID).Scan(&m.Seq); err != nil {
			return fmt.Errorf("assign chat seq: %w", err)
		}
		if m.CreatedAt.IsZero() {
			m.CreatedAt = time.Now().UTC()
		}
		// Only the partial unique index on user source keys is an arbiter, so
		// a duplicate is detected atomically without reading any transcript.
		tag, err := q.Exec(ctx, `INSERT INTO orch_chat_messages (`+chatColumns+`)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23)
ON CONFLICT (workspace_id, source, source_key) WHERE role = 'user' DO NOTHING`,
			m.ID, m.WorkspaceID, m.OwnerID, m.Seq, string(m.Role), string(m.Status), m.Content,
			string(m.Source.Source), m.Source.Key, m.Source.EventID, m.Source.URL,
			string(m.Route.Source), m.Route.Destination, string(m.Route.Recipient.Provider), m.Route.Recipient.Subject,
			m.Route.Recipient.DisplayName, m.Route.Recipient.LoginName, m.Route.Private,
			uuidPtr(m.ReplyTo), uuidPtr(m.RunID), uuidPtr(m.JobID),
			m.CreatedAt, nullTime(m.CompletedAt))
		if err != nil {
			if isUniqueViolation(err) {
				return domain.Permanent(domain.KindConflict, "chat_conflict", "chat message already exists", err)
			}
			return fmt.Errorf("insert chat message: %w", err)
		}
		if tag.RowsAffected() == 0 {
			// The key is claimed; replay only the caller's own message.
			existing, err := scanChat(q.QueryRow(ctx, `SELECT `+chatColumns+` FROM orch_chat_messages
WHERE workspace_id=$1 AND owner_id=$2 AND role='user' AND source=$3 AND source_key=$4`,
				m.WorkspaceID, m.OwnerID, string(m.Source.Source), m.Source.Key))
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.Permanent(domain.KindConflict, "chat_source_conflict", "source event is already claimed", nil)
			}
			if err != nil {
				return fmt.Errorf("lookup chat source: %w", err)
			}
			stored = existing
			return nil
		}
		if _, err := q.Exec(ctx, `UPDATE orch_chat_conversations SET last_seq = $3
WHERE workspace_id=$1 AND owner_id=$2`, m.WorkspaceID, m.OwnerID, m.Seq); err != nil {
			return fmt.Errorf("advance chat seq: %w", err)
		}
		stored, created = m, true
		return nil
	})
	if err != nil {
		return domain.ChatMessage{}, false, err
	}
	return stored, created, nil
}

// GetChatMessage returns a message in the caller's own conversation or
// domain.ErrNotFound.
func (r *ChatRepo) GetChatMessage(ctx context.Context, ws domain.WorkspaceID, owner domain.UserID, id domain.ChatMessageID) (domain.ChatMessage, error) {
	m, err := scanChat(r.db.Querier(ctx).QueryRow(ctx, `SELECT `+chatColumns+` FROM orch_chat_messages
WHERE workspace_id=$1 AND owner_id=$2 AND id=$3`, ws, owner, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ChatMessage{}, chatNotFound()
	}
	if err != nil {
		return domain.ChatMessage{}, fmt.Errorf("get chat message: %w", err)
	}
	return m, nil
}

// ListChatMessages returns up to limit messages with Seq < beforeSeq
// (0 = latest) in ascending Seq order.
func (r *ChatRepo) ListChatMessages(ctx context.Context, ws domain.WorkspaceID, owner domain.UserID, beforeSeq int64, limit int) ([]domain.ChatMessage, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := r.db.Querier(ctx).Query(ctx, `SELECT `+chatColumns+` FROM (
  SELECT * FROM orch_chat_messages
  WHERE workspace_id=$1 AND owner_id=$2 AND ($3 = 0 OR seq < $3)
  ORDER BY seq DESC LIMIT $4) t ORDER BY seq`, ws, owner, beforeSeq, limit)
	if err != nil {
		return nil, fmt.Errorf("list chat messages: %w", err)
	}
	defer rows.Close()
	var out []domain.ChatMessage
	for rows.Next() {
		m, err := scanChat(rows)
		if err != nil {
			return nil, fmt.Errorf("scan chat message: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// UpdateChatMessage updates the mutable fields (status, content, run, job,
// reply link, completion time) of an existing message in the caller's
// conversation.
func (r *ChatRepo) UpdateChatMessage(ctx context.Context, m domain.ChatMessage) error {
	tag, err := r.db.Querier(ctx).Exec(ctx, `
UPDATE orch_chat_messages
   SET status=$4, content=$5, reply_to=$6, run_id=$7, job_id=$8, completed_at=$9
 WHERE workspace_id=$1 AND owner_id=$2 AND id=$3`,
		m.WorkspaceID, m.OwnerID, m.ID, string(m.Status), m.Content,
		uuidPtr(m.ReplyTo), uuidPtr(m.RunID), uuidPtr(m.JobID),
		nullTime(m.CompletedAt))
	if err != nil {
		return fmt.Errorf("update chat message: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return chatNotFound()
	}
	return nil
}
