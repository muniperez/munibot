package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/gateway/discord"
	"github.com/muniperez/munibot/internal/ports"
)

// memStatusStore keeps Discord status records in process memory.
//
// Upstream gap (#25): there is no durable discord.StatusStore and nothing
// creates the initial record at intake. Load therefore synthesizes the initial
// record (Version 0) for jobs whose request came from a configured Discord
// channel. After a restart, the notifier starts a new status thread.
type memStatusStore struct {
	jobs     ports.JobRepository
	requests ports.RequestRepository
	channels []string

	mu      sync.Mutex
	recs    map[domain.JobID]discord.StatusRecord
	threads map[string]domain.JobID
}

func newMemStatusStore(jobs ports.JobRepository, requests ports.RequestRepository, channels []string) *memStatusStore {
	return &memStatusStore{
		jobs: jobs, requests: requests, channels: channels,
		recs: map[domain.JobID]discord.StatusRecord{}, threads: map[string]domain.JobID{},
	}
}

func (s *memStatusStore) Load(ctx context.Context, own domain.Ownership, id domain.JobID) (discord.StatusRecord, error) {
	s.mu.Lock()
	rec, ok := s.recs[id]
	s.mu.Unlock()
	if ok {
		if rec.WorkspaceID != own.WorkspaceID {
			return discord.StatusRecord{}, domain.ErrNotFound
		}
		return rec, nil
	}
	j, err := s.jobs.GetJob(ctx, own.WorkspaceID, id)
	if err != nil {
		return discord.StatusRecord{}, err
	}
	req, err := s.requests.GetRequest(ctx, own.WorkspaceID, j.RequestID)
	if err != nil {
		return discord.StatusRecord{}, err
	}
	channel, ok := discordChannel(req.Source)
	if !ok || !slices.Contains(s.channels, channel) {
		return discord.StatusRecord{}, domain.ErrNotFound
	}
	return discord.StatusRecord{Ownership: j.Ownership, JobID: j.ID, ChannelID: channel}, nil
}

func (s *memStatusStore) Save(_ context.Context, rec discord.StatusRecord) (discord.StatusRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.recs[rec.JobID]
	if (ok && cur.Version != rec.Version) || (!ok && rec.Version != 0) {
		return discord.StatusRecord{}, domain.ErrConflict
	}
	if ok && rec.LastSeq < cur.LastSeq {
		rec.LastSeq = cur.LastSeq
	}
	rec.Version++
	s.recs[rec.JobID] = rec
	if rec.ThreadID != "" {
		s.threads[rec.ThreadID] = rec.JobID
	}
	return rec, nil
}

func (s *memStatusStore) JobForThread(_ context.Context, thread string) (domain.JobID, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.threads[thread]
	return id, ok, nil
}

// discordChannel extracts the channel from a Discord source key of the form
// guild/<g>/channel/<c>/<kind>/<id>.
func discordChannel(src domain.SourceRef) (string, bool) {
	if src.Source != domain.SourceDiscord {
		return "", false
	}
	parts := strings.Split(src.Key, "/")
	if len(parts) < 4 || parts[0] != "guild" || parts[2] != "channel" || parts[3] == "" {
		return "", false
	}
	return parts[3], true
}

// notifier fans out ports.Notifier calls to the adapter that owns the route.
// The Discord notifier is attached once the bot identity is known; until
// then Discord-bound updates fail retryably instead of being dropped.
type notifier struct {
	discord        atomic.Pointer[discord.Notifier]
	discordEnabled bool
	console        *chatBroker
}

func discordUnavailable() error {
	return domain.Transient(domain.KindUnavailable, "discord_unavailable", "discord is not connected", nil)
}

var _ ports.Notifier = (*notifier)(nil)

func (n *notifier) NotifyJob(ctx context.Context, jn ports.JobNotification) error {
	if d := n.discord.Load(); d != nil {
		return d.NotifyJob(ctx, jn)
	}
	if _, ok := discordChannel(jn.Source); ok && n.discordEnabled {
		return discordUnavailable()
	}
	return nil
}

func (n *notifier) NotifyChat(ctx context.Context, r ports.ChatReply) error {
	switch r.Route.Source {
	case domain.SourceConsole:
		return n.console.NotifyChat(ctx, r)
	case domain.SourceDiscord:
		if d := n.discord.Load(); d != nil {
			return d.NotifyChat(ctx, r)
		}
		return discordUnavailable()
	}
	return domain.Permanent(domain.KindInvalid, "reply_route_unsupported", "no adapter for reply route", nil)
}

// jobNotifier builds the pipeline's notify.job handler.
func jobNotifier(store ports.Store, n ports.Notifier) func(context.Context, ports.Wakeup) error {
	return func(ctx context.Context, w ports.Wakeup) error {
		id, err := domain.ParseID[domain.JobID](w.TargetID)
		if err != nil {
			return domain.Permanent(domain.KindInvalid, "notify_job_ref", "invalid job reference", err)
		}
		j, err := store.Jobs().GetJob(ctx, w.WorkspaceID, id)
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		req, err := store.Requests().GetRequest(ctx, j.WorkspaceID, j.RequestID)
		if err != nil {
			return err
		}
		jn := ports.JobNotification{
			Ownership: j.Ownership, JobID: j.ID, Seq: j.EventSeq, State: j.State, Source: req.Source,
			Summary: fmt.Sprintf("Job is %s.", j.State), HoldReason: j.HoldReason,
		}
		if j.Gate != nil {
			jn.GateKind = j.Gate.Kind
			jn.NextStep = fmt.Sprintf("Waiting for %s approval.", j.Gate.Kind)
		}
		return n.NotifyJob(ctx, jn)
	}
}
