// Package tailscale authenticates console HTTP requests by their Tailscale
// identity, using the tsnet LocalClient WhoIs call on the peer's remote
// address. It returns only a stable provider subject; principal resolution
// and authorization happen later in the control plane.
package tailscale

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// WhoIsClient is the subset of the tsnet LocalClient used for identity. The
// *local.Client returned by tsnet.Server.LocalClient satisfies it; tests use a
// fake.
type WhoIsClient interface {
	WhoIs(ctx context.Context, remoteAddr string) (*apitype.WhoIsResponse, error)
}

var (
	_ WhoIsClient             = (*local.Client)(nil)
	_ ports.HTTPAuthenticator = (*Authenticator)(nil)
)

// Authenticator resolves a request's remote address to a Tailscale user. Only
// untagged, unshared peers with a known user are accepted; everything else
// fails closed.
type Authenticator struct {
	who    WhoIsClient
	logger *slog.Logger
}

// New returns an Authenticator backed by who. A nil logger uses slog.Default.
func New(who WhoIsClient, logger *slog.Logger) (*Authenticator, error) {
	if who == nil {
		return nil, errors.New("tailscale authenticator: nil WhoIs client")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Authenticator{who: who, logger: logger}, nil
}

// Authenticate returns the stable Tailscale user ID as the subject. The
// request's forwarded headers are ignored; only RemoteAddr is trusted.
// Unknown, tagged, shared, or incomplete peers return
// domain.ErrUnauthenticated. WhoIs failures return a transient
// domain.ErrUnavailable and never an anonymous identity.
func (a *Authenticator) Authenticate(ctx context.Context, req *http.Request) (domain.ExternalIdentity, error) {
	if req == nil {
		return domain.ExternalIdentity{}, unauthenticated("request_missing")
	}
	addr := strings.TrimSpace(req.RemoteAddr)
	if addr == "" {
		return domain.ExternalIdentity{}, unauthenticated("remote_addr_missing")
	}

	resp, err := a.who.WhoIs(ctx, addr)
	if errors.Is(err, local.ErrPeerNotFound) {
		return domain.ExternalIdentity{}, unauthenticated("peer_unknown")
	}
	if err != nil {
		a.logger.WarnContext(ctx, "tailscale whois failed", "reason", "whois_failed")
		return domain.ExternalIdentity{}, domain.Transient(domain.KindUnavailable, "whois_unavailable",
			"identity provider unavailable", err)
	}

	id, code := identityFrom(resp)
	if code != "" {
		a.logger.InfoContext(ctx, "tailscale identity rejected", "reason", code)
		return domain.ExternalIdentity{}, unauthenticated(code)
	}
	if err := id.Validate(); err != nil {
		return domain.ExternalIdentity{}, fmt.Errorf("tailscale identity: %w", err)
	}
	return id, nil
}

// identityFrom maps a WhoIs response to an identity. It returns a non-empty
// reason code when the peer must be rejected.
func identityFrom(resp *apitype.WhoIsResponse) (domain.ExternalIdentity, string) {
	if resp == nil || resp.Node == nil {
		return domain.ExternalIdentity{}, "node_missing"
	}
	if resp.Node.IsTagged() {
		return domain.ExternalIdentity{}, "tagged_node"
	}
	if resp.Node.Sharer != 0 {
		return domain.ExternalIdentity{}, "shared_node"
	}
	if resp.UserProfile == nil || resp.UserProfile.ID == 0 {
		return domain.ExternalIdentity{}, "user_missing"
	}
	if resp.Node.User != 0 && resp.Node.User != resp.UserProfile.ID {
		return domain.ExternalIdentity{}, "user_mismatch"
	}
	return domain.ExternalIdentity{
		Provider:    domain.ProviderTailscale,
		Subject:     strconv.FormatInt(int64(resp.UserProfile.ID), 10),
		DisplayName: resp.UserProfile.DisplayName,
		LoginName:   resp.UserProfile.LoginName,
	}, ""
}

func unauthenticated(code string) error {
	return domain.Permanent(domain.KindUnauthenticated, code, "unauthenticated", nil)
}
