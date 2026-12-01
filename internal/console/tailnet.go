package console

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"

	"tailscale.com/client/local"
	"tailscale.com/tsnet"
)

// DefaultHostname is the tailnet machine name of the console.
const DefaultHostname = "munibot"

// TailnetConfig configures the embedded Tailscale node.
type TailnetConfig struct {
	// Hostname defaults to [DefaultHostname].
	Hostname string
	// StateDir persists the node identity; required.
	StateDir string
	// AuthKey enrolls the node on first start. When empty, TS_AUTHKEY is
	// used. It is required unless StateDir already holds an enrolled node;
	// without it tsnet would print an interactive login URL, so the console
	// fails closed instead.
	AuthKey string
	Logger  *slog.Logger
}

// Tailnet owns the tsnet server lifecycle.
type Tailnet struct {
	srv *tsnet.Server
}

const stateFile = "tailscaled.state"

// NewTailnet prepares (but does not start) the tsnet node.
func NewTailnet(cfg TailnetConfig) (*Tailnet, error) {
	if cfg.StateDir == "" {
		return nil, errors.New("console: tailnet state dir is required")
	}
	if cfg.Hostname == "" {
		cfg.Hostname = DefaultHostname
	}
	if cfg.AuthKey == "" {
		cfg.AuthKey = os.Getenv("TS_AUTHKEY")
	}
	if cfg.AuthKey == "" {
		if _, err := os.Stat(filepath.Join(cfg.StateDir, stateFile)); err != nil {
			return nil, errors.New("console: tailnet auth key is required for first start")
		}
	}
	srv := &tsnet.Server{Hostname: cfg.Hostname, Dir: cfg.StateDir, AuthKey: cfg.AuthKey}
	logf := func(format string, args ...any) {}
	userLogf := logf
	if cfg.Logger != nil {
		logf = func(format string, args ...any) {
			logFiltered(cfg.Logger, slog.LevelDebug, fmt.Sprintf(format, args...))
		}
		userLogf = func(format string, args ...any) {
			logFiltered(cfg.Logger, slog.LevelInfo, fmt.Sprintf(format, args...))
		}
	}
	srv.Logf, srv.UserLogf = logf, userLogf
	return &Tailnet{srv: srv}, nil
}

var sensitiveLog = regexp.MustCompile(`(?i)tskey-|login\.tailscale\.com|authurl|auth url|to authenticate|/a/[0-9a-f]{6,}`)

// logFiltered drops tsnet lines that may carry enrollment URLs or auth keys.
func logFiltered(l *slog.Logger, level slog.Level, msg string) {
	if sensitiveLog.MatchString(msg) {
		return
	}
	l.Log(context.Background(), level, msg)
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
