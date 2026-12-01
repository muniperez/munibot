package app

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/gateway/discord"
	"github.com/muniperez/munibot/internal/orchestrator/chat"
	"github.com/muniperez/munibot/internal/orchestrator/lifecycle"
	"github.com/muniperez/munibot/internal/ports"
)

// bindings maps trusted adapter locations to the single v1 workspace.
type bindings struct {
	workspace domain.WorkspaceID
	projects  ports.ProjectRepository
	// discordChannels are the configured parent channel IDs.
	discordChannels []string
}

func (b bindings) ResolveBinding(ctx context.Context, in ports.Binding) (lifecycle.ResolvedBinding, error) {
	out := lifecycle.ResolvedBinding{WorkspaceID: b.workspace}
	switch in.Source {
	case domain.SourceConsole:
		if in.Key != "console" {
			return lifecycle.ResolvedBinding{}, unboundErr()
		}
	case domain.SourceDiscord:
		_, parent, ok := strings.Cut(in.Key, "/")
		if !ok || !slices.Contains(b.discordChannels, parent) {
			return lifecycle.ResolvedBinding{}, unboundErr()
		}
	case domain.SourceGitHub:
		id, err := strconv.ParseInt(in.Key, 10, 64)
		if err != nil || id <= 0 {
			return lifecycle.ResolvedBinding{}, unboundErr()
		}
		p, err := b.projects.ProjectByRepository(ctx, b.workspace, id)
		if errors.Is(err, domain.ErrNotFound) {
			return lifecycle.ResolvedBinding{}, unboundErr()
		}
		if err != nil {
			return lifecycle.ResolvedBinding{}, err
		}
		out.DefaultProject = p.ID
		return out, nil
	default:
		return lifecycle.ResolvedBinding{}, unboundErr()
	}
	// A chat or console binding has a default project only when exactly one
	// project is configured.
	ps, err := b.projects.ListProjects(ctx, b.workspace)
	if err != nil {
		return lifecycle.ResolvedBinding{}, err
	}
	if len(ps) == 1 {
		out.DefaultProject = ps[0].ID
	}
	return out, nil
}

func unboundErr() error {
	return domain.Permanent(domain.KindPermissionDenied, "binding_not_configured", "this location is not bound to a workspace", nil)
}

// controlPlane is lifecycle plus manager chat admission.
type controlPlane struct {
	*lifecycle.Service
	bindings   lifecycle.BindingResolver
	principals ports.PrincipalResolver
	chat       chat.Service
}

var _ ports.ControlPlane = (*controlPlane)(nil)

func (c *controlPlane) Chat(ctx context.Context, in ports.ChatInput) (domain.ChatMessage, error) {
	b, err := c.bindings.ResolveBinding(ctx, in.Binding)
	if err != nil {
		return domain.ChatMessage{}, err
	}
	p, err := c.principals.ResolvePrincipal(ctx, in.Identity)
	if err != nil {
		return domain.ChatMessage{}, err
	}
	return c.chat.Submit(ctx, chat.Submission{
		WorkspaceID: b.WorkspaceID, UserID: p.User.ID, Identity: in.Identity,
		Event: in.Event, Route: in.Route, Text: in.Text, JobID: in.JobID,
	})
}

// gates exposes open gates to Discord without sending tokens to Discord.
type gates struct {
	jobs     ports.JobRepository
	bindings lifecycle.BindingResolver
}

func (g gates) OpenGate(ctx context.Context, own domain.Ownership, id domain.JobID, kind domain.GateKind) (discord.GateInstance, bool, error) {
	j, err := g.jobs.GetJob(ctx, own.WorkspaceID, id)
	if errors.Is(err, domain.ErrNotFound) {
		return discord.GateInstance{}, false, nil
	}
	if err != nil {
		return discord.GateInstance{}, false, err
	}
	if j.Gate == nil || j.Gate.Kind != kind {
		return discord.GateInstance{}, false, nil
	}
	return discord.GateInstance{GateID: discord.GateID(j.ID, kind), Revision: j.Gate.PlanRevision}, true, nil
}

func (g gates) ResolveGate(ctx context.Context, in ports.Inbound, gateID string, revision int) (discord.GateTarget, error) {
	stale := domain.Permanent(domain.KindFailedPrecondition, "gate_not_open", "this approval is no longer open", nil)
	rawID, rawKind, ok := strings.Cut(gateID, ".")
	if !ok {
		return discord.GateTarget{}, stale
	}
	id, err := domain.ParseID[domain.JobID](rawID)
	if err != nil {
		return discord.GateTarget{}, stale
	}
	b, err := g.bindings.ResolveBinding(ctx, in.Binding)
	if err != nil {
		return discord.GateTarget{}, err
	}
	j, err := g.jobs.GetJob(ctx, b.WorkspaceID, id)
	if errors.Is(err, domain.ErrNotFound) {
		return discord.GateTarget{}, stale
	}
	if err != nil {
		return discord.GateTarget{}, err
	}
	kind := domain.GateKind(rawKind)
	if j.Gate == nil || j.Gate.Kind != kind || j.Gate.PlanRevision != revision {
		return discord.GateTarget{}, stale
	}
	return discord.GateTarget{JobID: j.ID, Kind: kind, Token: j.Gate.Token}, nil
}
