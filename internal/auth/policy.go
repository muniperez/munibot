package auth

import (
	"context"
	"errors"
	"log/slog"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// Policy implements [ports.Authorizer] using the role and action matrix.
// Authorization requires an active user and an active membership in the
// requested workspace whose role grants the action.
type Policy struct {
	Users       ports.UserRepository
	Memberships ports.MembershipRepository
	Audit       ports.AuditRepository
	Clock       ports.Clock
	IDs         ports.IDGenerator
	Logger      *slog.Logger
}

var _ ports.Authorizer = (*Policy)(nil)

// Authorize returns nil to allow. It returns domain.ErrPermissionDenied for
// unknown actions, malformed requests, inactive users, and missing, revoked,
// or insufficient memberships, and domain.ErrUnavailable when authorization
// data cannot be read. Every denial and every allowed sensitive action is
// audited; if an allowed sensitive action cannot be audited, it is refused.
func (p *Policy) Authorize(ctx context.Context, req ports.AuthzRequest) error {
	reason, err := p.decide(ctx, req)
	if err != nil {
		if aerr := p.record(ctx, req, domain.DecisionDeny, ReasonUnavailable); aerr != nil {
			logger(p.Logger).ErrorContext(ctx, "audit append failed", "action", req.Action, "error", aerr)
		}
		return err
	}
	if reason == ReasonAllowed {
		if !auditedOnAllow(req.Action) {
			return nil
		}
		if aerr := p.record(ctx, req, domain.DecisionAllow, reason); aerr != nil {
			logger(p.Logger).ErrorContext(ctx, "audit append failed; refusing action", "action", req.Action, "error", aerr)
			return domain.Transient(domain.KindUnavailable, "audit_unavailable", "authorization unavailable", aerr)
		}
		return nil
	}
	if aerr := p.record(ctx, req, domain.DecisionDeny, reason); aerr != nil {
		logger(p.Logger).ErrorContext(ctx, "audit append failed", "action", req.Action, "error", aerr)
	}
	return domain.Permanent(domain.KindPermissionDenied, reason, "access denied", nil)
}

// decide returns a reason code, or an error when data is unavailable.
func (p *Policy) decide(ctx context.Context, req ports.AuthzRequest) (string, error) {
	if !validAction(req.Action) {
		return ReasonUnknownAction, nil
	}
	if req.UserID.IsZero() || req.WorkspaceID.IsZero() {
		return ReasonInvalidRequest, nil
	}
	u, err := p.Users.GetUser(ctx, req.UserID)
	if err != nil {
		return p.lookupFailure(ctx, err, ReasonInactiveUser)
	}
	if !u.Active() {
		return ReasonInactiveUser, nil
	}
	m, err := p.Memberships.GetMembership(ctx, req.WorkspaceID, req.UserID)
	if err != nil {
		return p.lookupFailure(ctx, err, ReasonNoMembership)
	}
	if !m.Active() {
		return ReasonNoMembership, nil
	}
	if !roleAllows(m.Role, req.Action) {
		return ReasonRoleDenied, nil
	}
	return ReasonAllowed, nil
}

func (p *Policy) lookupFailure(ctx context.Context, err error, notFoundReason string) (string, error) {
	if errors.Is(err, domain.ErrNotFound) {
		return notFoundReason, nil
	}
	logger(p.Logger).WarnContext(ctx, "authorization data unavailable", "error", err)
	return "", domain.Transient(domain.KindUnavailable, "authz_unavailable", "authorization data unavailable", err)
}

func (p *Policy) record(ctx context.Context, req ports.AuthzRequest, d domain.Decision, reason string) error {
	action := string(req.Action)
	if action == "" {
		// The audit log requires a non-empty action.
		action = AuditInvalidRequest
	}
	return p.Audit.AppendAudit(ctx, domain.AuditEvent{
		ID:          ports.NewID[domain.AuditEventID](p.IDs),
		WorkspaceID: req.WorkspaceID,
		ActorUserID: req.UserID,
		Action:      action,
		TargetType:  req.TargetType,
		TargetID:    req.TargetID,
		Decision:    d,
		ReasonCode:  reason,
		Source:      req.Source,
		OccurredAt:  p.Clock.Now(),
	})
}
