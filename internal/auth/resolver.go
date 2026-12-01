package auth

import (
	"context"
	"errors"
	"log/slog"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// Audit actions and reason codes recorded by this package.
const (
	AuditResolve = "identity.resolve"

	ReasonUnknownPrincipal = "unknown_principal"
	ReasonNoMembership     = "no_membership"
	ReasonRoleDenied       = "role_denied"
	ReasonUnknownAction    = "unknown_action"
	ReasonInvalidRequest   = "invalid_request"
	ReasonInactiveUser     = "inactive_user"
	ReasonAllowed          = "allowed"
)

// Resolver implements [ports.PrincipalResolver] over repositories.
type Resolver struct {
	Principals ports.PrincipalRepository
	Users      ports.UserRepository
	Audit      ports.AuditRepository
	Clock      ports.Clock
	IDs        ports.IDGenerator
	Logger     *slog.Logger
}

var _ ports.PrincipalResolver = (*Resolver)(nil)

func denyUnknown() error {
	return domain.Permanent(domain.KindPermissionDenied, ReasonUnknownPrincipal, "access denied", nil)
}

// ResolvePrincipal maps the exact (provider, subject) pair to an active
// principal and user. Display fields are never used. Missing, disabled, or
// inconsistent records return one generic permission denial that does not
// disclose whether another account exists; store failures return
// domain.ErrUnavailable.
func (r *Resolver) ResolvePrincipal(ctx context.Context, id domain.ExternalIdentity) (ports.ResolvedPrincipal, error) {
	if err := id.Validate(); err != nil {
		return ports.ResolvedPrincipal{}, err
	}
	p, err := r.Principals.PrincipalByExternal(ctx, id.Provider, id.Subject)
	if err != nil {
		return ports.ResolvedPrincipal{}, r.fail(ctx, err, "principal_missing")
	}
	if !p.Active() || p.Provider != id.Provider || p.ExternalSubject != id.Subject {
		return ports.ResolvedPrincipal{}, r.fail(ctx, nil, "principal_inactive")
	}
	u, err := r.Users.GetUser(ctx, p.UserID)
	if err != nil {
		return ports.ResolvedPrincipal{}, r.fail(ctx, err, "user_missing")
	}
	if !u.Active() {
		return ports.ResolvedPrincipal{}, r.fail(ctx, nil, "user_inactive")
	}
	return ports.ResolvedPrincipal{Principal: p, User: u}, nil
}

// fail converts a lookup outcome to a fail-closed error and audits denials.
func (r *Resolver) fail(ctx context.Context, err error, reason string) error {
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		logger(r.Logger).WarnContext(ctx, "principal resolution unavailable", "error", err)
		return domain.Transient(domain.KindUnavailable, "identity_unavailable", "identity data unavailable", err)
	}
	// The audit event deliberately carries no provider subject.
	ev := domain.AuditEvent{
		ID:         ports.NewID[domain.AuditEventID](r.IDs),
		Action:     AuditResolve,
		Decision:   domain.DecisionDeny,
		ReasonCode: reason,
		OccurredAt: r.Clock.Now(),
	}
	if aerr := r.Audit.AppendAudit(ctx, ev); aerr != nil {
		logger(r.Logger).ErrorContext(ctx, "audit append failed", "error", aerr)
	}
	return denyUnknown()
}

func logger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}
