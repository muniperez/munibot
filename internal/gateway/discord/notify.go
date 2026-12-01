// Package discord delivers MuniBot notifications to Discord.
//
// Each Discord-submitted job gets one status thread under its source channel,
// anchored by a bot message. A bot status message inside the thread is edited
// in place with the latest job event. Chat replies go only to the caller's
// verified private destination. All outbound messages disable mentions.
//
// Delivery state (channel, anchor, thread, and status message IDs, plus the
// last delivered sequence) lives in a [StatusStore] owned by the intake that
// created the job. A job without a status record is not a Discord job and is
// skipped.
package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// Session is the subset of the discordgo REST API the notifier uses. A
// *discordgo.Session satisfies it; tests use fakes.
type Session interface {
	ChannelMessages(channelID string, limit int, beforeID, afterID, aroundID string, options ...discordgo.RequestOption) ([]*discordgo.Message, error)
	ChannelMessage(channelID, messageID string, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessageEditComplex(m *discordgo.MessageEdit, options ...discordgo.RequestOption) (*discordgo.Message, error)
	MessageThreadStartComplex(channelID, messageID string, data *discordgo.ThreadStart, options ...discordgo.RequestOption) (*discordgo.Channel, error)
}

var _ Session = (*discordgo.Session)(nil)

// StatusRecord is the durable Discord delivery state for one job. The
// intake that accepts a Discord job creates it with ChannelID set; the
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
}

// StatusStore persists [StatusRecord]s. Load returns domain.ErrNotFound for
// jobs without a record. Save must not lower LastSeq.
type StatusStore interface {
	Load(ctx context.Context, own domain.Ownership, jobID domain.JobID) (StatusRecord, error)
	Save(ctx context.Context, rec StatusRecord) error
}

// Config configures a [Notifier].
type Config struct {
	Session Session
	Store   StatusStore
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

// Notifier implements [ports.Notifier] for Discord.
type Notifier struct {
	session Session
	store   StatusStore
	log     *slog.Logger
}

var _ ports.Notifier = (*Notifier)(nil)

// NewNotifier returns a Discord notifier.
func NewNotifier(cfg Config) (*Notifier, error) {
	if cfg.Session == nil || cfg.Store == nil {
		return nil, errors.New("discord notifier requires a session and a status store")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Notifier{session: cfg.Session, store: cfg.Store, log: log}, nil
}

// NotifyJob posts or edits the job's status thread. Duplicate and stale
// notifications are no-ops. Each Discord write is recorded before the next
// step, so a retry resumes from the stored IDs instead of creating duplicates.
func (n *Notifier) NotifyJob(ctx context.Context, jn ports.JobNotification) error {
	if err := jn.Ownership.Validate(); err != nil {
		return err
	}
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

	if rec.AnchorMessageID == "" {
		id, err := n.findOrSend(rec.ChannelID, jn.JobID, anchorContent(jn.JobID))
		if err != nil {
			return err
		}
		rec.AnchorMessageID = id
		if err := n.save(ctx, rec); err != nil {
			return err
		}
	}

	if rec.ThreadID == "" {
		id, err := n.ensureThread(rec)
		if err != nil {
			return err
		}
		rec.ThreadID = id
		if err := n.save(ctx, rec); err != nil {
			return err
		}
	}

	content, components := statusContent(jn)
	if rec.StatusMessageID == "" {
		id, created, err := n.findOrSendComplex(rec.ThreadID, jn.JobID, &discordgo.MessageSend{
			Content:         content,
			Components:      components,
			AllowedMentions: noMentions(),
		})
		if err != nil {
			return err
		}
		rec.StatusMessageID = id
		if err := n.save(ctx, rec); err != nil {
			return err
		}
		if created {
			rec.LastSeq = jn.Seq
			return n.save(ctx, rec)
		}
	}

	if err := n.editStatus(ctx, rec, content, components); err != nil {
		return err
	}
	rec.LastSeq = jn.Seq
	return n.save(ctx, rec)
}

// editStatus brings the status message up to date. A deleted message is
// forgotten so the next attempt recreates it.
func (n *Notifier) editStatus(ctx context.Context, rec StatusRecord, content string, components []discordgo.MessageComponent) error {
	_, err := n.session.ChannelMessageEditComplex(&discordgo.MessageEdit{
		ID:              rec.StatusMessageID,
		Channel:         rec.ThreadID,
		Content:         &content,
		Components:      &components,
		AllowedMentions: noMentions(),
	})
	if err == nil {
		return nil
	}
	if isUnknownMessage(err) {
		rec.StatusMessageID = ""
		if serr := n.save(ctx, rec); serr != nil {
			return serr
		}
		return domain.Transient(domain.KindUnavailable, "discord_status_missing", "discord status message was deleted; recreating", err)
	}
	return classify("discord_edit_failed", "edit discord status message", err)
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
		if _, err := n.session.ChannelMessageSendComplex(r.Route.Destination, &discordgo.MessageSend{
			Content:         chunk,
			AllowedMentions: noMentions(),
		}); err != nil {
			return classify("discord_send_failed", "send discord chat reply", err)
		}
	}
	return nil
}

func (n *Notifier) save(ctx context.Context, rec StatusRecord) error {
	if err := n.store.Save(ctx, rec); err != nil {
		return domain.Transient(domain.KindUnavailable, "status_store_unavailable", "save discord status record", err)
	}
	return nil
}

// findOrSend returns the bot message in channelID carrying the job marker, or
// sends content as a new message if none exists. A lookup failure is retried
// as a lookup, never as a create.
func (n *Notifier) findOrSend(channelID string, jobID domain.JobID, content string) (string, error) {
	id, _, err := n.findOrSendComplex(channelID, jobID, &discordgo.MessageSend{
		Content:         content,
		AllowedMentions: noMentions(),
	})
	return id, err
}

// findOrSendComplex returns the ID of the job's marked bot message in
// channelID and whether this call created it.
func (n *Notifier) findOrSendComplex(channelID string, jobID domain.JobID, data *discordgo.MessageSend) (string, bool, error) {
	marker := jobMarker(jobID)
	recent, err := n.session.ChannelMessages(channelID, 50, "", "", "")
	if err != nil {
		return "", false, classify("discord_lookup_failed", "list discord messages", err)
	}
	for _, m := range recent {
		if m != nil && m.Author != nil && m.Author.Bot && strings.Contains(m.Content, marker) {
			return m.ID, false, nil
		}
	}
	msg, err := n.session.ChannelMessageSendComplex(channelID, data)
	if err != nil {
		return "", false, classify("discord_send_failed", "send discord message", err)
	}
	return msg.ID, true, nil
}

// ensureThread returns the thread started from the anchor message, reusing an
// existing one if Discord already created it.
func (n *Notifier) ensureThread(rec StatusRecord) (string, error) {
	anchor, err := n.session.ChannelMessage(rec.ChannelID, rec.AnchorMessageID)
	if err != nil {
		return "", classify("discord_lookup_failed", "read discord anchor message", err)
	}
	if anchor.Thread != nil && anchor.Thread.ID != "" {
		return anchor.Thread.ID, nil
	}
	th, err := n.session.MessageThreadStartComplex(rec.ChannelID, rec.AnchorMessageID, &discordgo.ThreadStart{
		Name:                threadName(rec.JobID),
		AutoArchiveDuration: 10080,
		Type:                discordgo.ChannelTypeGuildPublicThread,
	})
	if err != nil {
		return "", classify("discord_thread_failed", "start discord job thread", err)
	}
	return th.ID, nil
}

// isUnknownMessage reports Discord's "Unknown Message" (10008) error.
func isUnknownMessage(err error) bool {
	var rest *discordgo.RESTError
	return errors.As(err, &rest) && rest.Message != nil && rest.Message.Code == 10008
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

func noMentions() *discordgo.MessageAllowedMentions {
	return &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
}
