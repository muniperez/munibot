// Package link implements verified identity linking (docs/specs/auth.md
// Identity linking). An authenticated console user proves control of another
// identity, which is then bound to their internal user as a new principal:
//
//   - Discord: the console issues a short-lived, single-use code; the user
//     sends it to the bot with /link, and [Service.RedeemLinkCode] binds the
//     gateway's verified Discord user ID. Codes are stored only as hashes.
//   - GitHub: the console starts the OAuth device flow with the GitHub App's
//     public client ID; once the user authorizes, the token is used once to
//     read the stable GitHub user ID and then discarded.
//
// A provider subject already bound to another user is never rebound; that
// needs an explicit, audited reassignment. Every link, unlink, and refusal is
// audited without provider tokens or codes.
package link

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// Audit actions.
const (
	AuditLink   = "identity.link"
	AuditUnlink = "identity.unlink"
)

// Defaults.
const (
	DefaultCodeTTL = 10 * time.Minute
	limiterWindow  = 15 * time.Minute
	perKeyAttempts = 5
	globalAttempts = 60
)

// Errors returned to adapters. Messages are safe to show to the caller and
// do not reveal whether another account exists.
var (
	ErrInvalidCode  = domain.Permanent(domain.KindInvalid, "link_code_invalid", "link code is invalid or expired", nil)
	ErrRateLimited  = domain.Permanent(domain.KindQuotaExhausted, "link_rate_limited", "too many link attempts; try again later", nil)
	ErrAlreadyBound = domain.Permanent(domain.KindPermissionDenied, "identity_unavailable", "this identity cannot be linked", nil)
	ErrGitHubOff    = domain.Permanent(domain.KindFailedPrecondition, "github_link_disabled", "GitHub linking is not configured", nil)
	ErrNotLinkable  = domain.Permanent(domain.KindInvalid, "provider_not_linkable", "this identity cannot be linked or unlinked here", nil)
)

// Store is the subset of [ports.Store] the service uses.
type Store interface {
	ports.TxRunner
	Users() ports.UserRepository
	Principals() ports.PrincipalRepository
	Audit() ports.AuditRepository
	Codes() ports.CodeRepository
	// Leases serializes code issuance per user across processes.
	Leases() ports.LeaseRepository
}

// PrincipalDisabler is the optional store capability used by
// [Service.Unlink]. Disabled principals keep their (provider, subject)
// reservation, so the subject cannot be silently rebound to another user.
type PrincipalDisabler interface {
	DisablePrincipal(ctx context.Context, id domain.PrincipalID, at time.Time) error
}

// GitHubConfig configures the device flow. Only the GitHub App's public
// client ID is needed; no client secret is used or accepted.
type GitHubConfig struct {
	ClientID string
	// WebBaseURL defaults to https://github.com.
	WebBaseURL string
	// APIBaseURL defaults to https://api.github.com/.
	APIBaseURL string
	// HTTPClient defaults to a client with a 30 s timeout.
	HTTPClient *http.Client
}

// Config holds the explicit dependencies of [Service].
type Config struct {
	Store Store
	// Disabler enables unlinking; nil disables it.
	Disabler PrincipalDisabler
	Clock    ports.Clock
	IDs      ports.IDGenerator
	Logger   *slog.Logger
	// CodeTTL is the Discord code lifetime; it defaults to [DefaultCodeTTL].
	CodeTTL time.Duration
	// Rand is the code entropy source; it defaults to crypto/rand.
	Rand   io.Reader
	GitHub GitHubConfig
}

// Service issues and redeems link proofs. It is safe for concurrent use.
type Service struct {
	cfg Config
	log *slog.Logger

	issueLimits  *limiter
	redeemLimits *limiter
	redeemGlobal *rate.Limiter
	codeLimits   *limiter
	githubLimits *limiter

	gh      *githubFlow
	mu      sync.Mutex
	pending map[domain.UserID]*deviceLink
	closed  bool // guarded by mu; no device flow starts after Close
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// New validates cfg and returns a Service. Call [Service.Close] to stop
// in-flight GitHub device flows.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("link: store is required")
	}
	if cfg.Clock == nil {
		cfg.Clock = ports.SystemClock{}
	}
	if cfg.IDs == nil {
		cfg.IDs = ports.RandomIDs{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.CodeTTL <= 0 {
		cfg.CodeTTL = DefaultCodeTTL
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		cfg:          cfg,
		log:          cfg.Logger.With("component", "auth.link"),
		issueLimits:  newLimiter(cfg.Clock),
		redeemLimits: newLimiter(cfg.Clock),
		redeemGlobal: rate.NewLimiter(rate.Every(limiterWindow/globalAttempts), globalAttempts),
		githubLimits: newLimiter(cfg.Clock),
		codeLimits:   newLimiter(cfg.Clock),
		pending:      map[domain.UserID]*deviceLink{},
		ctx:          ctx,
		cancel:       cancel,
	}
	if cfg.GitHub.ClientID != "" {
		s.gh = newGitHubFlow(cfg.GitHub)
	}
	return s, nil
}

// Close cancels in-flight device flows and waits for them to stop. Starts
// after Close are refused.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
}

// GitHubEnabled reports whether a client ID is configured.
func (s *Service) GitHubEnabled() bool { return s.gh != nil }

// UnlinkEnabled reports whether the store supports unlinking.
func (s *Service) UnlinkEnabled() bool { return s.cfg.Disabler != nil }

// Linkable reports whether principals of p may be linked or unlinked through
// this service. The console's own provider (Tailscale) never is, so a user
// cannot lock themselves out.
func Linkable(p domain.Provider) bool {
	return p == domain.ProviderDiscord || p == domain.ProviderGitHub
}

// Principals lists the user's principals.
func (s *Service) Principals(ctx context.Context, user domain.UserID) ([]domain.Principal, error) {
	ps, err := s.cfg.Store.Principals().ListPrincipals(ctx, user)
	if err != nil {
		return nil, fmt.Errorf("list principals: %w", err)
	}
	return ps, nil
}

// bind creates a principal for id owned by actor.UserID, inside the caller's
// transaction. Binding an identity the user already holds is a no-op;
// binding one held by anyone else, or a disabled one, is refused.
func (s *Service) bind(ctx context.Context, actor domain.Actor, id domain.ExternalIdentity, src domain.SourceRef, reason string) (domain.Principal, error) {
	if err := id.Validate(); err != nil || !Linkable(id.Provider) {
		return domain.Principal{}, ErrNotLinkable
	}
	user, err := s.cfg.Store.Users().GetUser(ctx, actor.UserID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return domain.Principal{}, fmt.Errorf("load user: %w", err)
	}
	if err != nil || !user.Active() {
		return domain.Principal{}, ErrInvalidCode
	}
	existing, err := s.cfg.Store.Principals().PrincipalByExternal(ctx, id.Provider, id.Subject)
	switch {
	case err == nil:
		if existing.UserID == actor.UserID && existing.Active() {
			return existing, nil
		}
		return domain.Principal{}, ErrAlreadyBound
	case !errors.Is(err, domain.ErrNotFound):
		return domain.Principal{}, fmt.Errorf("look up principal: %w", err)
	}
	now := s.cfg.Clock.Now()
	p := domain.Principal{
		ID:               ports.NewID[domain.PrincipalID](s.cfg.IDs),
		UserID:           actor.UserID,
		Provider:         id.Provider,
		ExternalSubject:  id.Subject,
		DisplayName:      id.DisplayName,
		LoginName:        id.LoginName,
		ProfileUpdatedAt: now,
		CreatedAt:        now,
	}
	if err := s.cfg.Store.Principals().CreatePrincipal(ctx, p); err != nil {
		if errors.Is(err, domain.ErrConflict) {
			return domain.Principal{}, ErrAlreadyBound
		}
		return domain.Principal{}, fmt.Errorf("create principal: %w", err)
	}
	if err := s.audit(ctx, actor, AuditLink, p.ID.String(), domain.DecisionAllow, reason, src); err != nil {
		return domain.Principal{}, err
	}
	return p, nil
}

func (s *Service) audit(ctx context.Context, actor domain.Actor, action, target string, d domain.Decision, reason string, src domain.SourceRef) error {
	e := domain.AuditEvent{
		ID:          ports.NewID[domain.AuditEventID](s.cfg.IDs),
		WorkspaceID: actor.WorkspaceID,
		ActorUserID: actor.UserID,
		Action:      action,
		TargetType:  "principal",
		TargetID:    target,
		Decision:    d,
		ReasonCode:  reason,
		Source:      src,
		OccurredAt:  s.cfg.Clock.Now(),
	}
	if err := s.cfg.Store.Audit().AppendAudit(ctx, e); err != nil {
		return fmt.Errorf("append audit: %w", err)
	}
	return nil
}

// auditDenial records a refused link outside any rolled-back transaction.
// Failure to audit is logged; the refusal stands.
func (s *Service) auditDenial(ctx context.Context, actor domain.Actor, err error, src domain.SourceRef) {
	if aerr := s.audit(ctx, actor, AuditLink, "", domain.DecisionDeny, domain.CodeOf(err), src); aerr != nil {
		s.log.WarnContext(ctx, "audit link denial failed", "error", aerr)
	}
}

// Unlink disables one of the user's Discord or GitHub principals.
func (s *Service) Unlink(ctx context.Context, actor domain.Actor, id domain.PrincipalID) error {
	if s.cfg.Disabler == nil {
		return domain.Permanent(domain.KindFailedPrecondition, "unlink_unavailable", "unlinking is not available", nil)
	}
	return s.cfg.Store.InTx(ctx, func(ctx context.Context) error {
		ps, err := s.cfg.Store.Principals().ListPrincipals(ctx, actor.UserID)
		if err != nil {
			return fmt.Errorf("list principals: %w", err)
		}
		for _, p := range ps {
			if p.ID != id || !p.Active() {
				continue
			}
			if !Linkable(p.Provider) {
				return ErrNotLinkable
			}
			if err := s.cfg.Disabler.DisablePrincipal(ctx, p.ID, s.cfg.Clock.Now()); err != nil {
				return fmt.Errorf("disable principal: %w", err)
			}
			return s.audit(ctx, actor, AuditUnlink, p.ID.String(), domain.DecisionAllow, string(p.Provider),
				domain.SourceRef{Source: domain.SourceConsole, Key: "unlink:" + p.ID.String()})
		}
		return domain.Permanent(domain.KindNotFound, "not_found", "not found", nil)
	})
}

// limiter is a per-key token bucket allowing perKeyAttempts per window.
type limiter struct {
	clock ports.Clock
	mu    sync.Mutex
	keys  map[string]*rate.Limiter
}

func newLimiter(c ports.Clock) *limiter {
	return &limiter{clock: c, keys: map[string]*rate.Limiter{}}
}

func (l *limiter) allow(key string) bool {
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.keys) > 10000 {
		for k, v := range l.keys {
			if v.TokensAt(now) >= perKeyAttempts {
				delete(l.keys, k)
			}
		}
	}
	lim, ok := l.keys[key]
	if !ok {
		lim = rate.NewLimiter(rate.Every(limiterWindow/perKeyAttempts), perKeyAttempts)
		l.keys[key] = lim
	}
	return lim.AllowN(now, 1)
}
