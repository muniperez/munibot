package console

import (
	"context"
	"fmt"
	"log/slog"
	"net"

	"tailscale.com/client/local"
	"tailscale.com/tsnet"
)

// DefaultHostname is the tailnet machine name of the console.
const DefaultHostname = "munibot"

// TailnetConfig configures the embedded Tailscale node. The auth key is read
// by tsnet from TS_AUTHKEY on first enrollment and is never part of config.
type TailnetConfig struct {
	// Hostname defaults to [DefaultHostname].
	Hostname string
	// StateDir persists the node identity; required.
	StateDir string
	Logger   *slog.Logger
}

// Tailnet owns the tsnet server lifecycle.
type Tailnet struct {
	srv *tsnet.Server
}

// NewTailnet prepares (but does not start) the tsnet node.
func NewTailnet(cfg TailnetConfig) (*Tailnet, error) {
	if cfg.StateDir == "" {
		return nil, fmt.Errorf("console: tailnet state dir is required")
	}
	if cfg.Hostname == "" {
		cfg.Hostname = DefaultHostname
	}
	srv := &tsnet.Server{Hostname: cfg.Hostname, Dir: cfg.StateDir}
	if cfg.Logger != nil {
		srv.Logf = func(format string, args ...any) { cfg.Logger.Debug(fmt.Sprintf(format, args...)) }
		srv.UserLogf = func(format string, args ...any) { cfg.Logger.Info(fmt.Sprintf(format, args...)) }
	}
	return &Tailnet{srv: srv}, nil
}

// ListenTLS starts the node and listens for HTTPS on port 443 with a
// Tailscale-issued certificate.
func (t *Tailnet) ListenTLS(ctx context.Context) (net.Listener, error) {
	if _, err := t.srv.Up(ctx); err != nil {
		return nil, fmt.Errorf("tailnet up: %w", err)
	}
	l, err := t.srv.ListenTLS("tcp", ":443")
	if err != nil {
		return nil, fmt.Errorf("tailnet listen: %w", err)
	}
	return l, nil
}

// LocalClient returns the client used for WhoIs lookups by the Tailscale
// authenticator.
func (t *Tailnet) LocalClient() (*local.Client, error) {
	c, err := t.srv.LocalClient()
	if err != nil {
		return nil, fmt.Errorf("tailnet local client: %w", err)
	}
	return c, nil
}

// Close stops the node.
func (t *Tailnet) Close() error {
	if err := t.srv.Close(); err != nil {
		return fmt.Errorf("tailnet close: %w", err)
	}
	return nil
}
