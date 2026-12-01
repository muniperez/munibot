package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/elazarl/goproxy"
)

// Resolver looks up a host's addresses; *net.Resolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Options configures the proxy.
type Options struct {
	// Allow is the destination allowlist. Nil denies everything.
	Allow *Allowlist
	// AllowPrivate permits destinations that resolve to non-public
	// addresses (private, loopback, link-local, CGNAT and similar). Leave it
	// false in production; it exists for isolated test networks.
	AllowPrivate bool
	// Resolver defaults to net.DefaultResolver.
	Resolver Resolver
	// DialTimeout bounds each upstream connect. Default 10s.
	DialTimeout time.Duration
	// Logger receives one record per denied destination. Records carry the
	// client address and destination host:port only, never paths, queries,
	// or headers. Default slog.Default().
	Logger *slog.Logger
}

// ErrDenied is returned when a destination is not permitted.
var ErrDenied = errors.New("egress destination denied")

// New returns an HTTP forward proxy handler that enforces o.Allow on both
// CONNECT tunnels and plain HTTP requests, and re-checks every upstream dial,
// so no request path reaches an unlisted destination.
func New(o Options) http.Handler {
	if o.Allow == nil {
		o.Allow = &Allowlist{}
	}
	if o.Resolver == nil {
		o.Resolver = net.DefaultResolver
	}
	if o.DialTimeout <= 0 {
		o.DialTimeout = 10 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	d := &dialer{o: o}

	p := goproxy.NewProxyHttpServer()
	p.Logger = log.New(io.Discard, "", 0)
	// Never chain to a proxy from the environment; dial only through the guard.
	p.Tr = &http.Transport{
		DialContext:         d.dial,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConns:        100,
	}
	p.ConnectDial = nil
	p.ConnectDialWithReq = func(r *http.Request, network, addr string) (net.Conn, error) {
		return d.dial(r.Context(), network, addr)
	}
	p.ConnectionErrHandler = func(w io.Writer, _ *goproxy.ProxyCtx, err error) {
		code, msg := http.StatusBadGateway, "egress upstream unreachable\n"
		if errors.Is(err, ErrDenied) {
			code, msg = http.StatusForbidden, "egress denied\n"
		}
		_, _ = fmt.Fprintf(w, "HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			code, http.StatusText(code), len(msg), msg)
	}
	p.OnRequest().HandleConnectFunc(func(host string, ctx *goproxy.ProxyCtx) (*goproxy.ConnectAction, string) {
		if !o.Allow.AllowsAddr(host) {
			d.deny(ctx.Req, host, "not on allowlist")
			ctx.Resp = goproxy.NewResponse(ctx.Req, goproxy.ContentTypeText, http.StatusForbidden, "egress denied\n")
			return goproxy.RejectConnect, host
		}
		return goproxy.OkConnect, host
	})
	p.OnRequest().DoFunc(func(r *http.Request, _ *goproxy.ProxyCtx) (*http.Request, *http.Response) {
		defPort := 80
		if r.URL.Scheme == "https" {
			defPort = 443
		}
		host, port, err := splitHostPort(r.URL.Host, defPort)
		if err != nil || !o.Allow.Allows(host, port) {
			dest := r.URL.Host
			if err == nil {
				dest = net.JoinHostPort(host, fmt.Sprint(port))
			}
			d.deny(r, dest, "not on allowlist")
			return r, goproxy.NewResponse(r, goproxy.ContentTypeText, http.StatusForbidden, "egress denied\n")
		}
		return r, nil
	})
	return p
}

type dialer struct{ o Options }

// dial connects to addr only if it is allowlisted and resolves to a
// permitted address, dialing the checked IP so a second lookup cannot
// redirect the connection.
func (d *dialer) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := splitHostPort(addr, 0)
	if err != nil {
		return nil, err
	}
	if !d.o.Allow.Allows(host, port) {
		d.deny(nil, addr, "not on allowlist")
		return nil, ErrDenied
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		ips, err = d.o.Resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", host, err)
		}
	}
	nd := net.Dialer{Timeout: d.o.DialTimeout}
	var lastErr error
	for _, ip := range ips {
		ip = ip.Unmap()
		if !d.o.AllowPrivate && !Public(ip) {
			continue
		}
		c, err := nd.DialContext(ctx, "tcp", netip.AddrPortFrom(ip, uint16(port)).String())
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	d.deny(nil, net.JoinHostPort(host, fmt.Sprint(port)), "resolves only to non-public addresses")
	return nil, ErrDenied
}

func (d *dialer) deny(r *http.Request, dest, reason string) {
	attrs := []any{"destination", dest, "reason", reason}
	if r != nil {
		attrs = append(attrs, "client", r.RemoteAddr)
	}
	d.o.Logger.Warn("egress denied", attrs...)
}

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT, including Tailscale
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001:db8::/32"),
}

// Public reports whether ip is a globally routable unicast address.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}
