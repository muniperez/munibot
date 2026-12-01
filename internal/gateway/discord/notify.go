// Package discord delivers MuniBot notifications to Discord.
//
// Each Discord-submitted job gets one status thread under its source channel,
// anchored by a bot message. A bot status message inside the thread is edited
// in place with the latest job event. Chat replies go only to the caller's
// verified private destination. All outbound messages disable mentions.
//
// Delivery state lives in a [StatusStore] owned by the intake that created the
// job. A job without a status record is not a Discord job and is skipped.
package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// NotifyAPI is the subset of the discordgo REST API the notifier uses. A
// *discordgo.Session satisfies it; tests use fakes.
type NotifyAPI interface {
	ChannelMessages(channelID string, limit int, beforeID, afterID, aroundID string, options ...discordgo.RequestOption) ([]*discordgo.Message, error)
	ChannelMessage(channelID, messageID string, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessageEditComplex(m *discordgo.MessageEdit, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelEditComplex(channelID string, data *discordgo.ChannelEdit, options ...discordgo.RequestOption) (*discordgo.Channel, error)
	MessageThreadStartComplex(channelID, messageID string, data *discordgo.ThreadStart, options ...discordgo.RequestOption) (*discordgo.Channel, error)
}

var _ NotifyAPI = (*discordgo.Session)(nil)

// StatusRecord is the durable Discord delivery state for one job. The intake
// that accepts a Discord job creates it with ChannelID set and Version 0; the
// notifier fills in the rest as it delivers.
type StatusRecord struct {
	domain.Ownership
	JobID domain.JobID
	// ChannelID is the configured source channel the job's thread goes under.
	ChannelID       string
	AnchorMessageID string
	ThreadID        string
	StatusMessageID string
	// LastSeq is the highest job event sequence delivered. Older or equal
	// notifications are no-ops.
	LastSeq int64
	// PendingSince is set before a message is created and cleared once its ID
	// is saved. A retry searches for a marked message sent at or after it.
	PendingSince time.Time
	// Version is the optimistic-concurrency version checked by Save.
	Version int64
}

// StatusStore persists [StatusRecord]s.
type StatusStore interface {
	// Load returns domain.ErrNotFound for jobs without a record.
	Load(ctx context.Context, own domain.Ownership, jobID domain.JobID) (StatusRecord, error)
	// Save stores rec if its Version matches the stored one (0 when no record
	// exists) and returns it with the next version. A mismatch returns
	// domain.ErrConflict. Save must never lower LastSeq.
	Save(ctx context.Context, rec StatusRecord) (StatusRecord, error)
}

// GateInstance identifies one open gate. Its revision binds decisions to the
// plan revision the gate was opened for.
type GateInstance struct {
	GateID   string
	Revision int
}

// GateSource reports the open gate of a kind for a job. The orchestrator
// implements it; the notifier never handles gate tokens.
type GateSource interface {
	// OpenGate returns ok=false when no gate of kind is open.
	OpenGate(ctx context.Context, own domain.Ownership, jobID domain.JobID, kind domain.GateKind) (GateInstance, bool, error)
}

// Config configures a [Notifier].
type Config struct {
	API   NotifyAPI
	Store StatusStore
	Gates GateSource
	// BotUserID is the authenticated bot's user ID. Only messages it authored
	// can be adopted during reconciliation.
	BotUserID string
	// Clock defaults to ports.SystemClock.
	Clock ports.Clock
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

// Notifier implements [ports.Notifier] for Discord.
type Notifier struct {
	api   NotifyAPI
	store StatusStore
	gates GateSource
	bot   string
	clock ports.Clock
	log   *slog.Logger

	mu       sync.Mutex
	jobLocks map[domain.JobID]*sync.Mutex
}

var _ ports.Notifier = (*Notifier)(nil)

// NewNotifier returns a Discord notifier.
func NewNotifier(cfg Config) (*Notifier, error) {
	if cfg.API == nil || cfg.Store == nil || cfg.Gates == nil || cfg.BotUserID == "" {
		return nil, errors.New("discord notifier requires an API, a status store, a gate source, and the bot user ID")
	}
	clock := cfg.Clock
	if clock == nil {
		clock = ports.SystemClock{}
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Notifier{
		api: cfg.API, store: cfg.Store, gates: cfg.Gates, bot: cfg.BotUserID,
		clock: clock, log: log, jobLocks: map[domain.JobID]*sync.Mutex{},
	}, nil
}

// NotifyJob posts or edits the job's status thread. Notifications for one job
// are serialized, so an older edit can never land after a newer one. Each
// Discord write is saved before the next step, so a retry resumes from stored
// IDs.
func (n *Notifier) NotifyJob(ctx context.Context, jn ports.JobNotification) error {
	if err := jn.Ownership.Validate(); err != nil {
		return err
	}
	unlock := n.lockJob(jn.JobID)
	defer unlock()

	rec, err := n.store.Load(ctx, jn.Ownership, jn.JobID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return domain.Transient(domain.KindUnavailable, "status_store_unavailable", "load discord status record", err)
	}
	if jn.Seq <= rec.LastSeq {
		return nil
	}
	if rec.ChannelID == "" {
		return domain.Permanent(domain.KindInvalid, "status_channel_missing", "discord status record has no channel", nil)
	}

	gate, err := n.openGate(ctx, jn)
	if err != nil {
		return err
	}
	content, components, err := statusMessage(jn, gate)
	if err != nil {
		return err
	}

	if rec.AnchorMessageID == "" {
		anchor := &discordgo.MessageSend{Content: anchorContent(jn.JobID), AllowedMentions: noMentions()}
		if _, _, err := n.createMessage(ctx, &rec, rec.ChannelID, "", anchor, &rec.AnchorMessageID); err != nil {
			return err
		}
	}
	if rec.ThreadID == "" {
		if err := n.ensureThread(ctx, &rec); err != nil {
			return err
		}
	}

	if rec.StatusMessageID == "" {
		data := &discordgo.MessageSend{Content: content, Components: components, AllowedMentions: noMentions()}
		_, created, err := n.createMessage(ctx, &rec, rec.ThreadID, rec.ThreadID, data, &rec.StatusMessageID)
		if err != nil {
			return err
		}
		if created {
			rec.LastSeq = jn.Seq
			return n.save(ctx, &rec)
		}
	}

	if err := n.editStatus(ctx, &rec, content, components); err != nil {
		return err
	}
	rec.LastSeq = jn.Seq
	return n.save(ctx, &rec)
}

// NotifyChat sends an assistant reply to the caller's private route. It never
// posts to a shared channel or thread.
func (n *Notifier) NotifyChat(_ context.Context, r ports.ChatReply) error {
	if r.Route.Source != domain.SourceDiscord || !r.Route.Private || r.Route.Destination == "" {
		return domain.Permanent(domain.KindPermissionDenied, "reply_route_not_private", "chat replies require a private discord destination", nil)
	}
	if r.Message.Role != domain.ChatAssistant {
		return domain.Permanent(domain.KindInvalid, "chat_not_reply", "only assistant messages are delivered", nil)
	}
	text := redact(r.Message.Content)
	if strings.TrimSpace(text) == "" {
		return domain.Permanent(domain.KindInvalid, "reply_empty", "chat reply has no content", nil)
	}
	for _, chunk := range chunkContent(text) {
		data := &discordgo.MessageSend{Content: chunk, AllowedMentions: noMentions()}
		if _, err := n.api.ChannelMessageSendComplex(r.Route.Destination, data); err != nil {
			return classify("discord_send_failed", "send discord chat reply", err)
		}
	}
	return nil
}

// lockJob serializes work on one job and returns its unlock function.
func (n *Notifier) lockJob(id domain.JobID) func() {
	n.mu.Lock()
	m, ok := n.jobLocks[id]
	if !ok {
		m = &sync.Mutex{}
		n.jobLocks[id] = m
	}
	n.mu.Unlock()
	m.Lock()
	return m.Unlock
}

func (n *Notifier) openGate(ctx context.Context, jn ports.JobNotification) (*GateInstance, error) {
	if jn.GateKind == "" {
		return nil, nil
	}
	g, ok, err := n.gates.OpenGate(ctx, jn.Ownership, jn.JobID, jn.GateKind)
	if err != nil {
		return nil, domain.Transient(domain.KindUnavailable, "gate_lookup_failed", "look up open gate", err)
	}
	if !ok {
		// The gate closed since the notification was produced; show no buttons.
		return nil, nil
	}
	return &g, nil
}

// save persists rec with an optimistic version check, then advances its version.
func (n *Notifier) save(ctx context.Context, rec *StatusRecord) error {
	saved, err := n.store.Save(ctx, *rec)
	if errors.Is(err, domain.ErrConflict) {
		return domain.Transient(domain.KindConflict, "status_record_conflict", "discord status record changed concurrently", err)
	}
	if err != nil {
		return domain.Transient(domain.KindUnavailable, "status_store_unavailable", "save discord status record", err)
	}
	*rec = saved
	return nil
}

// createMessage ensures one marked message exists in channelID, sending it
// only when a search of the window since the last attempt finds none. The
// window start is persisted before sending, so a lost response cannot cause
// a duplicate. It stores the ID in field and reports whether it sent the
// message. threadID, if set, is unarchived once on error 50083.
func (n *Notifier) createMessage(ctx context.Context, rec *StatusRecord, channelID, threadID string, data *discordgo.MessageSend, field *string) (string, bool, error) {
	if rec.PendingSince.IsZero() {
		rec.PendingSince = n.clock.Now()
		if err := n.save(ctx, rec); err != nil {
			return "", false, err
		}
	}
	id, found, err := n.findMarked(channelID, markerLine(rec.JobID), rec.PendingSince)
	if err != nil {
		return "", false, err
	}
	created := !found
	if !found {
		var msg *discordgo.Message
		err := n.withUnarchive(threadID, func() error {
			m, err := n.api.ChannelMessageSendComplex(channelID, data)
			msg = m
			return err
		})
		if err != nil {
			return "", false, classify("discord_send_failed", "send discord message", err)
		}
		id = msg.ID
	}
	*field = id
	rec.PendingSince = time.Time{}
	if err := n.save(ctx, rec); err != nil {
		return "", false, err
	}
	return id, created, nil
}

// maxLookupPages bounds the search of one reconciliation window.
const maxLookupPages = 20

// windowSkew absorbs clock difference between this host and Discord.
const windowSkew = time.Minute

// findMarked searches channelID, newest first, for a message this bot
// authored that carries the exact marker line and was sent at or after since.
// It returns an error rather than reporting absence when the window is not
// fully covered, so the caller never creates a duplicate.
func (n *Notifier) findMarked(channelID, marker string, since time.Time) (string, bool, error) {
	before := ""
	for page := 0; page < maxLookupPages; page++ {
		msgs, err := n.api.ChannelMessages(channelID, 100, before, "", "")
		if err != nil {
			return "", false, classify("discord_lookup_failed", "list discord messages", err)
		}
		for _, m := range msgs {
			if m != nil && m.Author != nil && m.Author.ID == n.bot && hasMarkerLine(m.Content, marker) {
				return m.ID, true, nil
			}
		}
		if len(msgs) < 100 {
			return "", false, nil
		}
		oldest := msgs[len(msgs)-1]
		if oldest.Timestamp.Before(since.Add(-windowSkew)) {
			return "", false, nil
		}
		before = oldest.ID
	}
	return "", false, domain.Transient(domain.KindUnavailable, "discord_lookup_window", "reconciliation window not fully searched", nil)
}

// ensureThread records the thread started from the anchor message, reusing
// one Discord already created so a lost response cannot start a second.
func (n *Notifier) ensureThread(ctx context.Context, rec *StatusRecord) error {
	anchor, err := n.api.ChannelMessage(rec.ChannelID, rec.AnchorMessageID)
	if err != nil {
		return classify("discord_lookup_failed", "read discord anchor message", err)
	}
	if anchor.Thread != nil && anchor.Thread.ID != "" {
		rec.ThreadID = anchor.Thread.ID
		return n.save(ctx, rec)
	}
	th, err := n.api.MessageThreadStartComplex(rec.ChannelID, rec.AnchorMessageID, &discordgo.ThreadStart{
		Name:                threadName(rec.JobID),
		AutoArchiveDuration: 10080,
		Type:                discordgo.ChannelTypeGuildPublicThread,
	})
	if err != nil {
		return classify("discord_thread_failed", "start discord job thread", err)
	}
	rec.ThreadID = th.ID
	return n.save(ctx, rec)
}

// editStatus brings the status message up to date. A deleted message is
// forgotten so the next attempt recreates it.
func (n *Notifier) editStatus(ctx context.Context, rec *StatusRecord, content string, components []discordgo.MessageComponent) error {
	edit := &discordgo.MessageEdit{
		ID:              rec.StatusMessageID,
		Channel:         rec.ThreadID,
		Content:         &content,
		Components:      &components,
		AllowedMentions: noMentions(),
	}
	err := n.withUnarchive(rec.ThreadID, func() error {
		_, err := n.api.ChannelMessageEditComplex(edit)
		return err
	})
	if err == nil {
		return nil
	}
	if isAPIError(err, 10008) {
		rec.StatusMessageID = ""
		if serr := n.save(ctx, rec); serr != nil {
			return serr
		}
		return domain.Transient(domain.KindUnavailable, "discord_status_missing", "discord status message was deleted; recreating", err)
	}
	return classify("discord_edit_failed", "edit discord status message", err)
}

// withUnarchive runs op. If Discord reports the thread archived (50083), it
// unarchives threadID once and retries op once.
func (n *Notifier) withUnarchive(threadID string, op func() error) error {
	err := op()
	if err == nil || threadID == "" || !isAPIError(err, 50083) {
		return err
	}
	n.log.Info("unarchiving discord job thread", "thread_id", threadID)
	archived := false
	if _, uerr := n.api.ChannelEditComplex(threadID, &discordgo.ChannelEdit{Archived: &archived}); uerr != nil {
		return uerr
	}
	return op()
}

// isAPIError reports whether err is a Discord REST error with the given code.
func isAPIError(err error, code int) bool {
	var rest *discordgo.RESTError
	return errors.As(err, &rest) && rest.Message != nil && rest.Message.Code == code
}

// classify maps a discordgo error to a domain error. Rate limits and server
// errors are transient. Other client errors (missing access, unknown channel)
// will not succeed on retry, so they are permanent.
func classify(code, op string, err error) error {
	msg := fmt.Sprintf("%s failed", op)
	var rest *discordgo.RESTError
	if errors.As(err, &rest) && rest.Response != nil {
		status := rest.Response.StatusCode
		if status == http.StatusTooManyRequests || status >= 500 {
			return domain.Transient(domain.KindUnavailable, code, msg, err)
		}
		if status >= 400 {
			return domain.Permanent(domain.KindUnavailable, code, msg, err)
		}
	}
	return domain.Transient(domain.KindUnavailable, code, msg, err)
}
