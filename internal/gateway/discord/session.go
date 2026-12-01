// Package discord is the Discord adapter: inbound messages and slash commands
// become authenticated control-plane requests. Outbound notifications live in
// a separate file set.
package discord

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"

	"github.com/bwmarrin/discordgo"
)

// Message is the subset of a Discord message the adapter needs.
type Message struct {
	ID        string
	GuildID   string
	ChannelID string
	// AuthorID is the stable Discord user snowflake. Names are display data.
	AuthorID    string
	AuthorName  string
	AuthorIsBot bool
	// FromWebhook is true for webhook-authored messages.
	FromWebhook bool
	// Regular is false for system messages (joins, pins, ...).
	Regular bool
	Content string
}

// Interaction is a slash-command invocation.
type Interaction struct {
	ID        string
	GuildID   string
	ChannelID string
	UserID    string
	UserName  string
	UserIsBot bool
	// Command is the top-level command name without the slash.
	Command string
	Options map[string]string
	// CustomID is set for button clicks (Component is true).
	Component bool
	CustomID  string

	raw *discordgo.Interaction
}

// ChannelInfo describes a channel or thread.
type ChannelInfo struct {
	ID string
	// ParentID is the parent channel when the channel is a thread.
	ParentID string
	IsThread bool
}

// Conn is the small slice of the Discord API the adapter uses. The production
// implementation wraps discordgo; tests use a fake.
type Conn interface {
	// Open connects to the gateway and delivers events to the handlers.
	Open(ctx context.Context, h Handlers) error
	Close() error
	// BotUserID is the bot's own user ID, used to ignore its own messages.
	BotUserID() string
	Channel(ctx context.Context, id string) (ChannelInfo, error)
	// OpenDM returns the ID of the direct-message channel with a user.
	OpenDM(ctx context.Context, userID string) (string, error)
	// Defer acknowledges an interaction with an ephemeral "thinking" state,
	// which Discord requires within 3 seconds.
	Defer(ctx context.Context, in Interaction) error
	// Respond fills in the deferred response with text that mentions nobody.
	Respond(ctx context.Context, in Interaction, text string) error
	// RegisterCommands installs the slash commands.
	RegisterCommands(ctx context.Context) error
}

// Handlers receives gateway events.
type Handlers struct {
	Message     func(Message)
	Interaction func(Interaction)
}

// Session owns a Conn and routes its events to an Inbound handler.
type Session struct {
	conn    Conn
	inbound *Inbound
}

// NewSession connects inbound to conn.
func NewSession(conn Conn, inbound *Inbound) *Session {
	return &Session{conn: conn, inbound: inbound}
}

// Run registers commands, opens the gateway and blocks until ctx is done, then
// closes the connection.
func (s *Session) Run(ctx context.Context) error {
	if err := s.conn.RegisterCommands(ctx); err != nil {
		return fmt.Errorf("register discord commands: %w", err)
	}
	h := Handlers{
		Message:     func(m Message) { s.inbound.HandleMessage(ctx, m) },
		Interaction: func(i Interaction) { s.inbound.HandleInteraction(ctx, i) },
	}
	if err := s.conn.Open(ctx, h); err != nil {
		return fmt.Errorf("open discord gateway: %w", err)
	}
	<-ctx.Done()
	if err := s.conn.Close(); err != nil {
		return fmt.Errorf("close discord gateway: %w", err)
	}
	return nil
}

// GoConn is the discordgo-backed Conn. Create it with NewGoConn; the caller
// resolves the token from its secret reference, and it is never logged.
type GoConn struct {
	s     *discordgo.Session
	botID atomic.Pointer[string] // set from the Ready event
}

// NewGoConn builds a discordgo session for the token.
func NewGoConn(token string) (*GoConn, error) {
	if token == "" {
		return nil, errors.New("discord bot token is empty")
	}
	s, err := discordgo.New("Bot " + token)
	if err != nil {
		return nil, fmt.Errorf("create discord session: %w", err)
	}
	s.Identify.Intents = discordgo.IntentsGuilds | discordgo.IntentsGuildMessages |
		discordgo.IntentsMessageContent
	return &GoConn{s: s}, nil
}

var noMentions = &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}

// Open implements Conn.
func (c *GoConn) Open(_ context.Context, h Handlers) error {
	c.s.AddHandler(func(_ *discordgo.Session, r *discordgo.Ready) {
		if r.User != nil {
			id := r.User.ID
			c.botID.Store(&id)
		}
	})
	c.s.AddHandler(func(_ *discordgo.Session, m *discordgo.MessageCreate) {
		if m.Message == nil || m.Author == nil {
			return
		}
		h.Message(Message{
			ID:          m.ID,
			GuildID:     m.GuildID,
			ChannelID:   m.ChannelID,
			AuthorID:    m.Author.ID,
			AuthorName:  m.Author.Username,
			AuthorIsBot: m.Author.Bot,
			FromWebhook: m.WebhookID != "",
			Regular:     m.Type == discordgo.MessageTypeDefault || m.Type == discordgo.MessageTypeReply,
			Content:     m.Content,
		})
	})
	c.s.AddHandler(func(_ *discordgo.Session, i *discordgo.InteractionCreate) {
		if i.Interaction == nil || (i.Type != discordgo.InteractionApplicationCommand && i.Type != discordgo.InteractionMessageComponent) {
			return
		}
		user := i.User
		if i.Member != nil && i.Member.User != nil {
			user = i.Member.User
		}
		if user == nil {
			return
		}
		in := Interaction{
			ID:        i.ID,
			GuildID:   i.GuildID,
			ChannelID: i.ChannelID,
			UserID:    user.ID,
			UserName:  user.Username,
			UserIsBot: user.Bot,
			raw:       i.Interaction,
		}
		if i.Type == discordgo.InteractionMessageComponent {
			in.Component = true
			in.CustomID = i.MessageComponentData().CustomID
		} else {
			data := i.ApplicationCommandData()
			in.Command = data.Name
			in.Options = make(map[string]string, len(data.Options))
			for _, o := range data.Options {
				in.Options[o.Name] = o.StringValue()
			}
		}
		h.Interaction(in)
	})
	if err := c.s.Open(); err != nil {
		return fmt.Errorf("open discord websocket: %w", err)
	}
	return nil
}

// Close implements Conn.
func (c *GoConn) Close() error { return c.s.Close() }

// BotUserID implements Conn.
func (c *GoConn) BotUserID() string {
	if id := c.botID.Load(); id != nil {
		return *id
	}
	return ""
}

// Channel implements Conn.
func (c *GoConn) Channel(_ context.Context, id string) (ChannelInfo, error) {
	ch, err := c.s.State.Channel(id)
	if err != nil {
		ch, err = c.s.Channel(id)
		if err != nil {
			return ChannelInfo{}, restErr("get discord channel", err)
		}
	}
	return ChannelInfo{ID: ch.ID, ParentID: ch.ParentID, IsThread: ch.IsThread()}, nil
}

// OpenDM implements Conn.
func (c *GoConn) OpenDM(_ context.Context, userID string) (string, error) {
	ch, err := c.s.UserChannelCreate(userID)
	if err != nil {
		return "", restErr("open discord dm", err)
	}
	return ch.ID, nil
}

// Defer implements Conn.
func (c *GoConn) Defer(_ context.Context, in Interaction) error {
	if in.raw == nil {
		return errors.New("interaction has no response handle")
	}
	err := c.s.InteractionRespond(in.raw, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	})
	if err != nil {
		return restErr("defer discord interaction", err)
	}
	return nil
}

// Respond implements Conn.
func (c *GoConn) Respond(_ context.Context, in Interaction, text string) error {
	if in.raw == nil {
		return errors.New("interaction has no response handle")
	}
	_, err := c.s.InteractionResponseEdit(in.raw, &discordgo.WebhookEdit{
		Content:         &text,
		AllowedMentions: noMentions,
	})
	if err != nil {
		return restErr("respond to discord interaction", err)
	}
	return nil
}

// restErr drops the request URL, which embeds the interaction token for
// callbacks, keeping only the operation and the HTTP status.
func restErr(op string, err error) error {
	var re *discordgo.RESTError
	if errors.As(err, &re) && re.Response != nil {
		return fmt.Errorf("%s: discord http %d %s", op, re.Response.StatusCode, http.StatusText(re.Response.StatusCode))
	}
	return fmt.Errorf("%s: discord request failed", op)
}

func strOpt(name, desc string, required bool) *discordgo.ApplicationCommandOption {
	return &discordgo.ApplicationCommandOption{
		Type: discordgo.ApplicationCommandOptionString, Name: name, Description: desc, Required: required,
	}
}

// Commands returns the slash-command definitions the adapter handles.
func Commands() []*discordgo.ApplicationCommand {
	gate := func() []*discordgo.ApplicationCommandOption {
		return []*discordgo.ApplicationCommandOption{
			strOpt("token", "Gate token from the approval prompt", true),
			strOpt("job", "Job ID (optional inside a job thread)", false),
			strOpt("kind", "Gate kind: plan or publish (default plan)", false),
		}
	}
	return []*discordgo.ApplicationCommand{
		{Name: cmdWork, Description: "Submit a new job", Options: []*discordgo.ApplicationCommandOption{
			strOpt("request", "What should MuniBot do?", true),
			strOpt("project", "Project ID (default: the channel's project)", false),
			strOpt("issue", "GitHub issue URL for context", false),
		}},
		{Name: cmdStatus, Description: "Show job status", Options: []*discordgo.ApplicationCommandOption{
			strOpt("job", "Job ID (optional inside a job thread)", false),
		}},
		{Name: cmdApprove, Description: "Approve an open gate", Options: gate()},
		{Name: cmdReject, Description: "Reject an open gate", Options: append(gate(), strOpt("feedback", "Why", false))},
		{Name: cmdCancel, Description: "Cancel a job", Options: []*discordgo.ApplicationCommandOption{
			strOpt("job", "Job ID (optional inside a job thread)", false),
			strOpt("reason", "Why", false),
		}},
		{Name: cmdLink, Description: "Link this Discord account with a code from the console", Options: []*discordgo.ApplicationCommandOption{
			strOpt("code", "Link code", true),
		}},
	}
}

// RegisterCommands implements Conn by bulk-overwriting the global commands.
func (c *GoConn) RegisterCommands(_ context.Context) error {
	me, err := c.s.User("@me")
	if err != nil {
		return fmt.Errorf("look up discord bot user: %w", err)
	}
	if _, err := c.s.ApplicationCommandBulkOverwrite(me.ID, "", Commands()); err != nil {
		return fmt.Errorf("register discord commands: %w", err)
	}
	return nil
}
