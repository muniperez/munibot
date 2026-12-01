package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/gateway/discord"
	"github.com/muniperez/munibot/internal/ports"
)

// discordSource reports whether a source key of the form
// guild/<g>/channel/<c>/<kind>/<id> names a Discord channel.
func discordSource(src domain.SourceRef) bool {
	if src.Source != domain.SourceDiscord {
		return false
	}
	parts := strings.Split(src.Key, "/")
	return len(parts) >= 4 && parts[0] == "guild" && parts[2] == "channel" && parts[3] != ""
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
	if discordSource(jn.Source) && n.discordEnabled {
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
