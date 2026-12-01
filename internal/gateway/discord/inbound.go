package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// Slash command names.
const (
	cmdWork    = "work"
	cmdStatus  = "status"
	cmdApprove = "approve"
	cmdReject  = "reject"
	cmdCancel  = "cancel"
	cmdLink    = "link"
)

const (
	defaultTimeout = 30 * time.Second
	dedupeCapacity = 4096
	maxTextBytes   = 8 << 10
)

// LinkRedeemer proves control of a Discord account. A link code is minted by an
// already authenticated user elsewhere (the console); redeeming it attaches
// the Discord identity to that user. Unmapped users may call it.
type LinkRedeemer interface {
	RedeemLinkCode(ctx context.Context, id domain.ExternalIdentity, code string) error
}

// ThreadJobs resolves a trusted thread-to-job binding.
type ThreadJobs interface {
	JobForThread(ctx context.Context, threadID string) (domain.JobID, bool, error)
}

// GateTarget is the gate a button click refers to.
type GateTarget struct {
	JobID domain.JobID
	Kind  domain.GateKind
	// Token is the gate's one-use token. It is resolved server-side and never
	// sent to Discord.
	Token string
}

// GateResolver maps a button's gate ID and revision to the open gate's token.
// It returns a not-found or failed-precondition error when no gate with that
// ID and revision is open, so stale clicks are refused. The control plane
// still validates the token.
type GateResolver interface {
	ResolveGate(ctx context.Context, in ports.Inbound, gateID string, revision int) (GateTarget, error)
}

// InboundConfig holds the explicit parameters of Inbound.
type InboundConfig struct {
	Conn         Conn
	ControlPlane ports.ControlPlane
	// AllowedChannelIDs are the configured workspace channels. Threads whose
	// parent is listed are accepted too.
	AllowedChannelIDs []string
	// Links is optional; /link is refused when nil.
	Links LinkRedeemer
	// Gates resolves approval buttons; clicks are refused when nil.
	Gates GateResolver
	// Threads is optional; without it job commands need an explicit job ID.
	Threads ThreadJobs
	Logger  *slog.Logger
	// Timeout bounds the handling of one event.
	Timeout time.Duration
}

// Inbound turns Discord events into control-plane calls. It carries only the
// verified Discord user ID; resolving it to a principal and authorizing the
// action is the control plane's job, which denies unmapped users.
type Inbound struct {
	cfg     InboundConfig
	allowed map[string]struct{}
	log     *slog.Logger
	seen    *dedupe
}

// NewInbound validates cfg and returns an Inbound.
func NewInbound(cfg InboundConfig) (*Inbound, error) {
	if cfg.Conn == nil || cfg.ControlPlane == nil {
		return nil, errors.New("discord inbound requires a connection and control plane")
	}
	if len(cfg.AllowedChannelIDs) == 0 {
		return nil, errors.New("discord inbound requires at least one allowed channel")
	}
	allowed := make(map[string]struct{}, len(cfg.AllowedChannelIDs))
	for _, id := range cfg.AllowedChannelIDs {
		allowed[id] = struct{}{}
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	return &Inbound{cfg: cfg, allowed: allowed, log: log.With("component", "discord.inbound"), seen: newDedupe(dedupeCapacity)}, nil
}

// location is a verified channel or thread inside a configured channel.
type location struct {
	guildID   string
	channelID string // channel or thread the event happened in
	parentID  string // configured channel
	thread    bool
	job       domain.JobID // trusted binding of a thread; zero in channels
}

func (l location) binding() ports.Binding {
	return ports.Binding{Source: domain.SourceDiscord, Key: l.guildID + "/" + l.parentID}
}

func (in *Inbound) locate(ctx context.Context, guildID, channelID string) (location, bool) {
	if guildID == "" {
		return location{}, false // DMs are never workspace locations
	}
	if _, ok := in.allowed[channelID]; ok {
		return location{guildID: guildID, channelID: channelID, parentID: channelID}, true
	}
	info, err := in.cfg.Conn.Channel(ctx, channelID)
	if err != nil || !info.IsThread {
		return location{}, false
	}
	if _, ok := in.allowed[info.ParentID]; !ok {
		return location{}, false
	}
	// A thread under a configured channel is trusted only when MuniBot bound
	// it to a job; anyone can create other threads.
	job := in.threadJob(ctx, channelID)
	if job.IsZero() {
		return location{}, false
	}
	return location{guildID: guildID, channelID: channelID, parentID: info.ParentID, thread: true, job: job}, true
}

func identity(id, name string) domain.ExternalIdentity {
	return domain.ExternalIdentity{Provider: domain.ProviderDiscord, Subject: id, DisplayName: name}
}

func (l location) event(id string, interaction bool) domain.SourceRef {
	kind := "message"
	if interaction {
		kind = "interaction"
	}
	return domain.SourceRef{
		Source:  domain.SourceDiscord,
		Key:     fmt.Sprintf("guild/%s/channel/%s/%s/%s", l.guildID, l.channelID, kind, id),
		EventID: id,
	}
}

// HandleMessage handles a plain channel message as a manager chat turn. It
// never creates work, and it stays silent for unknown or ineligible senders.
func (in *Inbound) HandleMessage(ctx context.Context, m Message) {
	if m.AuthorIsBot || m.FromWebhook || !m.Regular || m.AuthorID == "" || m.AuthorID == in.cfg.Conn.BotUserID() {
		return
	}
	text := strings.TrimSpace(m.Content)
	if text == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, in.cfg.Timeout)
	defer cancel()
	loc, ok := in.locate(ctx, m.GuildID, m.ChannelID)
	if !ok || !in.seen.add("m:"+m.ID) {
		return
	}
	if len(text) > maxTextBytes {
		text = text[:maxTextBytes]
	}
	id := identity(m.AuthorID, m.AuthorName)
	dm, err := in.cfg.Conn.OpenDM(ctx, m.AuthorID)
	if err != nil {
		in.seen.remove("m:" + m.ID)
		in.log.WarnContext(ctx, "chat turn dropped: no private reply destination", "event", m.ID, "err", err)
		return
	}
	_, err = in.cfg.ControlPlane.Chat(ctx, ports.ChatInput{
		Inbound: ports.Inbound{Identity: id, Binding: loc.binding(), Event: loc.event(m.ID, false)},
		Route:   domain.ReplyRoute{Source: domain.SourceDiscord, Destination: dm, Recipient: id, Private: true},
		Text:    text,
		JobID:   loc.job,
	})
	if err != nil {
		in.forget("m:"+m.ID, err)
		in.log.InfoContext(ctx, "chat turn not accepted", "event", m.ID, "kind", domain.KindOf(err))
	}
}

func (in *Inbound) threadJob(ctx context.Context, threadID string) domain.JobID {
	if in.cfg.Threads == nil {
		return domain.JobID{}
	}
	id, ok, err := in.cfg.Threads.JobForThread(ctx, threadID)
	if err != nil || !ok {
		return domain.JobID{}
	}
	return id
}

func (in *Inbound) forget(key string, err error) {
	if domain.IsRetryable(err) {
		in.seen.remove(key)
	}
}

// HandleInteraction handles a slash command and always answers it.
func (in *Inbound) HandleInteraction(ctx context.Context, i Interaction) {
	if i.UserIsBot || i.UserID == "" {
		return
	}
	if !in.seen.add("i:" + i.ID) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, in.cfg.Timeout)
	defer cancel()
	// Discord drops interactions not acknowledged within 3 seconds, so
	// acknowledge before any lookup or control-plane call.
	if err := in.cfg.Conn.Defer(ctx, i); err != nil {
		in.seen.remove("i:" + i.ID)
		in.log.WarnContext(ctx, "defer interaction failed", "event", i.ID, "err", err)
		return
	}
	loc, ok := in.locate(ctx, i.GuildID, i.ChannelID)
	if !ok {
		in.reply(ctx, i, msgDenied)
		return
	}
	text, err := in.dispatch(ctx, i, loc)
	if err != nil {
		in.forget("i:"+i.ID, err)
		in.log.InfoContext(ctx, "command failed", "command", i.Command, "event", i.ID, "kind", domain.KindOf(err))
		text = errorText(err)
	}
	in.reply(ctx, i, text)
}

func (in *Inbound) reply(ctx context.Context, i Interaction, text string) {
	if err := in.cfg.Conn.Respond(ctx, i, text); err != nil {
		in.log.WarnContext(ctx, "respond to interaction failed", "event", i.ID, "err", err)
	}
}

const (
	msgDenied = "Not available here."
	msgNoJob  = "Provide a valid job ID, or run this inside the job's thread."
)

// errorText maps errors to replies that reveal nothing about other records.
func errorText(err error) string {
	switch domain.KindOf(err) {
	case domain.KindUnauthenticated, domain.KindPermissionDenied, domain.KindNotFound:
		return "Not authorized, or not found."
	case domain.KindInvalid:
		return "Invalid request."
	case domain.KindConflict, domain.KindFailedPrecondition:
		return "That is not possible in the job's current state."
	case domain.KindQuotaExhausted, domain.KindUnavailable:
		return "MuniBot is busy; try again shortly."
	}
	return "Something went wrong."
}

func (in *Inbound) dispatch(ctx context.Context, i Interaction, loc location) (string, error) {
	base := ports.Inbound{Identity: identity(i.UserID, i.UserName), Binding: loc.binding(), Event: loc.event(i.ID, true)}
	if i.Component {
		return in.button(ctx, i, loc, base)
	}
	switch i.Command {
	case cmdWork:
		return in.work(ctx, i, base)
	case cmdStatus:
		jobID, ok := in.jobArg(ctx, i, loc)
		if !ok {
			return msgNoJob, nil
		}
		st, err := in.cfg.ControlPlane.JobStatus(ctx, base, jobID)
		if err != nil {
			return "", fmt.Errorf("job status: %w", err)
		}
		return formatStatus(st), nil
	case cmdApprove, cmdReject:
		return in.gate(ctx, i, loc, base)
	case cmdCancel:
		jobID, ok := in.jobArg(ctx, i, loc)
		if !ok {
			return msgNoJob, nil
		}
		st, err := in.cfg.ControlPlane.CancelJob(ctx, ports.JobActionInput{Inbound: base, JobID: jobID, Reason: i.Options["reason"]})
		if err != nil {
			return "", fmt.Errorf("cancel job: %w", err)
		}
		return "Cancellation requested. " + formatStatus(st), nil
	case cmdLink:
		return in.link(ctx, i, base)
	}
	return "", domain.Permanent(domain.KindInvalid, "unknown_command", "unknown command", nil)
}

func (in *Inbound) work(ctx context.Context, i Interaction, base ports.Inbound) (string, error) {
	req := strings.TrimSpace(i.Options["request"])
	if req == "" || len(req) > maxTextBytes {
		return "", domain.Permanent(domain.KindInvalid, "request_invalid", "request text is required", nil)
	}
	input := ports.SubmitWorkInput{Inbound: base, Text: req}
	if p := i.Options["project"]; p != "" {
		pid, err := domain.ParseID[domain.ProjectID](p)
		if err != nil {
			return "", err
		}
		input.ProjectID = pid
	}
	if raw := i.Options["issue"]; raw != "" {
		ref, err := parseIssueURL(raw)
		if err != nil {
			return "", err
		}
		input.Issue = &ref
	}
	res, err := in.cfg.ControlPlane.SubmitWork(ctx, input)
	if err != nil {
		return "", fmt.Errorf("submit work: %w", err)
	}
	return "Job " + res.JobID.String() + " created.", nil
}

func (in *Inbound) gate(ctx context.Context, i Interaction, loc location, base ports.Inbound) (string, error) {
	jobID, ok := in.jobArg(ctx, i, loc)
	if !ok {
		return msgNoJob, nil
	}
	kind := domain.GatePlan
	switch k := strings.ToLower(i.Options["kind"]); k {
	case "", string(domain.GatePlan):
	case string(domain.GatePublish):
		kind = domain.GatePublish
	default:
		return "", domain.Permanent(domain.KindInvalid, "gate_kind_invalid", "unknown gate kind", nil)
	}
	decision := domain.GateApprove
	if i.Command == cmdReject {
		decision = domain.GateReject
	}
	token := strings.TrimSpace(i.Options["token"])
	if token == "" {
		return "", domain.Permanent(domain.KindInvalid, "gate_token_required", "gate token is required", nil)
	}
	st, err := in.cfg.ControlPlane.DecideGate(ctx, ports.GateDecisionInput{
		Inbound: base, JobID: jobID, Kind: kind, Token: token, Decision: decision, Feedback: i.Options["feedback"],
	})
	if err != nil {
		return "", fmt.Errorf("decide gate: %w", err)
	}
	return "Recorded " + string(decision) + ". " + formatStatus(st), nil
}

func (in *Inbound) button(ctx context.Context, i Interaction, loc location, base ports.Inbound) (string, error) {
	btn, err := ParseGateButtonID(i.CustomID)
	if err != nil || in.cfg.Gates == nil {
		return "", domain.Permanent(domain.KindInvalid, "unknown_component", "unknown component", nil)
	}
	target, err := in.cfg.Gates.ResolveGate(ctx, base, btn.GateID, btn.Revision)
	if err != nil {
		return "", fmt.Errorf("resolve gate: %w", err)
	}
	if loc.thread && target.JobID != loc.job {
		return "", domain.Permanent(domain.KindNotFound, "not_found", "not found", nil)
	}
	st, err := in.cfg.ControlPlane.DecideGate(ctx, ports.GateDecisionInput{
		Inbound: base, JobID: target.JobID, Kind: target.Kind, Token: target.Token, Decision: btn.Decision,
	})
	if err != nil {
		return "", fmt.Errorf("decide gate: %w", err)
	}
	return "Recorded " + string(btn.Decision) + ". " + formatStatus(st), nil
}

func (in *Inbound) link(ctx context.Context, i Interaction, base ports.Inbound) (string, error) {
	code := strings.TrimSpace(i.Options["code"])
	if in.cfg.Links == nil || code == "" {
		return "", domain.Permanent(domain.KindInvalid, "link_unavailable", "linking unavailable", nil)
	}
	if err := in.cfg.Links.RedeemLinkCode(ctx, base.Identity, code); err != nil {
		return "", fmt.Errorf("redeem link code: %w", err)
	}
	return "Discord account linked.", nil
}

// jobArg returns the job a command targets. In a bound thread it is always the
// thread's job; an explicit option naming another job is refused.
func (in *Inbound) jobArg(_ context.Context, i Interaction, loc location) (domain.JobID, bool) {
	raw := strings.TrimSpace(i.Options["job"])
	if loc.thread {
		if raw != "" && raw != loc.job.String() {
			return domain.JobID{}, false
		}
		return loc.job, true
	}
	if raw == "" {
		return domain.JobID{}, false
	}
	id, err := domain.ParseID[domain.JobID](raw)
	return id, err == nil
}

// parseIssueURL accepts only a github.com issue URL and keeps reference
// metadata; the control plane checks the repository against the project.
func parseIssueURL(raw string) (domain.IssueRef, error) {
	bad := domain.Permanent(domain.KindInvalid, "issue_url_invalid", "invalid issue URL", nil)
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host != "github.com" {
		return domain.IssueRef{}, bad
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 4 || parts[2] != "issues" {
		return domain.IssueRef{}, bad
	}
	n, err := strconv.Atoi(parts[3])
	if err != nil || n <= 0 {
		return domain.IssueRef{}, bad
	}
	return domain.IssueRef{Number: n, URL: "https://github.com/" + strings.Join(parts[:4], "/")}, nil
}

func formatStatus(s ports.JobStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Job %s: %s", s.JobID, s.State)
	if s.CancellationPending {
		b.WriteString(" (cancellation pending)")
	}
	if s.Reason != "" {
		b.WriteString("\nReason: " + s.Reason)
	}
	if s.NextStep != "" {
		b.WriteString("\nNext: " + s.NextStep)
	}
	for _, l := range s.Links {
		b.WriteString("\n" + l.Label + ": " + l.URL)
	}
	return b.String()
}

// dedupe is a bounded set of recently seen event IDs.
type dedupe struct {
	mu    sync.Mutex
	max   int
	set   map[string]struct{}
	order []string
}

func newDedupe(max int) *dedupe { return &dedupe{max: max, set: make(map[string]struct{}, max)} }

// add reports whether key was new.
func (d *dedupe) add(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.set[key]; ok {
		return false
	}
	d.set[key] = struct{}{}
	d.order = append(d.order, key)
	if len(d.order) > d.max {
		delete(d.set, d.order[0])
		d.order = d.order[1:]
	}
	return true
}

func (d *dedupe) remove(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.set, key)
}
