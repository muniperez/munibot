package postgres

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/gateway/discord"
)

// DiscordStatusStore persists status progress and resolves thread bindings for
// one Discord gateway workspace.
type DiscordStatusStore struct {
	db        *DB
	workspace domain.WorkspaceID
	channels  map[string]struct{}
}

var (
	_ discord.StatusStore = (*DiscordStatusStore)(nil)
	_ discord.ThreadJobs  = (*DiscordStatusStore)(nil)
)

// NewDiscordStatusStore binds the store to the gateway workspace and source
// channels. The same store serves both the notifier and inbound thread lookup.
func NewDiscordStatusStore(db *DB, workspace domain.WorkspaceID, channels []string) *DiscordStatusStore {
	s := &DiscordStatusStore{db: db, workspace: workspace, channels: make(map[string]struct{}, len(channels))}
	for _, channel := range channels {
		s.channels[channel] = struct{}{}
	}
	return s
}

const discordStatusColumns = `workspace_id, owner_id, job_id, channel_id, anchor_message_id,
	COALESCE(thread_id, ''), status_message_id, last_seq, pending_since, version`

func scanDiscordStatus(row pgx.Row) (discord.StatusRecord, error) {
	var r discord.StatusRecord
	var pending *time.Time
	err := row.Scan(&r.WorkspaceID, &r.OwnerID, &r.JobID, &r.ChannelID, &r.AnchorMessageID,
		&r.ThreadID, &r.StatusMessageID, &r.LastSeq, &pending, &r.Version)
	r.PendingSince = utc(timeOrZero(pending))
	return r, err
}

// Load returns persisted progress, or an initial version-zero record derived
// from an owned Discord request in a configured channel.
func (s *DiscordStatusStore) Load(ctx context.Context, own domain.Ownership, id domain.JobID) (discord.StatusRecord, error) {
	if own.WorkspaceID != s.workspace {
		return discord.StatusRecord{}, notFound()
	}
	q := s.db.Querier(ctx)
	r, err := scanDiscordStatus(q.QueryRow(ctx, `SELECT `+discordStatusColumns+`
		FROM discord_job_status WHERE workspace_id = $1 AND owner_id = $2 AND job_id = $3`,
		own.WorkspaceID, own.OwnerID, id))
	if err == nil {
		return r, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return discord.StatusRecord{}, mapErr("load discord status", err)
	}
	var key string
	err = q.QueryRow(ctx, `
		SELECT r.source_key FROM jobs j
		JOIN requests r ON (r.workspace_id, r.id, r.owner_id) = (j.workspace_id, j.request_id, j.owner_id)
		WHERE j.workspace_id = $1 AND j.owner_id = $2 AND j.id = $3 AND r.source = $4`,
		own.WorkspaceID, own.OwnerID, id, string(domain.SourceDiscord)).Scan(&key)
	if err != nil {
		return discord.StatusRecord{}, mapErr("load discord status source", err)
	}
	// Discord source keys start with guild/<g>/channel/<c>/.
	parts := strings.SplitN(key, "/", 5)
	if len(parts) < 4 || parts[0] != "guild" || parts[2] != "channel" || parts[3] == "" {
		return discord.StatusRecord{}, notFound()
	}
	channel := parts[3]
	if _, ok := s.channels[channel]; !ok {
		return discord.StatusRecord{}, notFound()
	}
	return discord.StatusRecord{Ownership: own, JobID: id, ChannelID: channel}, nil
}

// Save inserts version zero or updates the matching version, never lowering
// the delivered sequence.
func (s *DiscordStatusStore) Save(ctx context.Context, r discord.StatusRecord) (discord.StatusRecord, error) {
	if r.WorkspaceID != s.workspace {
		return discord.StatusRecord{}, notFound()
	}
	q := s.db.Querier(ctx)
	args := []any{r.WorkspaceID, r.OwnerID, r.JobID, r.ChannelID, r.AnchorMessageID,
		r.ThreadID, r.StatusMessageID, r.LastSeq, nullTime(r.PendingSince)}
	var row pgx.Row
	if r.Version == 0 {
		row = q.QueryRow(ctx, `
			INSERT INTO discord_job_status (workspace_id, owner_id, job_id, channel_id, anchor_message_id,
				thread_id, status_message_id, last_seq, pending_since, version)
			SELECT workspace_id, owner_id, id, $4, $5, NULLIF($6, ''), $7, $8, $9, 1
			FROM jobs WHERE workspace_id = $1 AND owner_id = $2 AND id = $3
			ON CONFLICT (workspace_id, job_id) DO NOTHING
			RETURNING `+discordStatusColumns, args...)
	} else {
		row = q.QueryRow(ctx, `
			UPDATE discord_job_status
			SET channel_id = $4, anchor_message_id = $5, thread_id = NULLIF($6, ''), status_message_id = $7,
				last_seq = GREATEST(last_seq, $8), pending_since = $9, version = version + 1
			WHERE workspace_id = $1 AND owner_id = $2 AND job_id = $3 AND version = $10
			RETURNING `+discordStatusColumns, append(args, r.Version)...)
	}
	saved, err := scanDiscordStatus(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return discord.StatusRecord{}, errConflict("status_record_conflict", "discord status record changed concurrently")
	}
	if err != nil {
		return discord.StatusRecord{}, mapErr("save discord status", err)
	}
	return saved, nil
}

// JobForThread resolves a persisted binding in the configured workspace.
func (s *DiscordStatusStore) JobForThread(ctx context.Context, threadID string) (domain.JobID, bool, error) {
	var id domain.JobID
	err := s.db.Querier(ctx).QueryRow(ctx,
		`SELECT job_id FROM discord_job_status WHERE workspace_id = $1 AND thread_id = $2`,
		s.workspace, threadID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.JobID{}, false, nil
	}
	if err != nil {
		return domain.JobID{}, false, mapErr("discord job for thread", err)
	}
	return id, true, nil
}
