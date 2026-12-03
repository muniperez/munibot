package egress

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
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
	// AllowPrivate permits destinations in private ranges (RFC 1918, IPv6
	// ULA, CGNAT and similar). Loopback, link-local (including cloud
	// metadata), multicast, unspecified, and Deny addresses stay refused.
	// Leave it false in production; it exists for isolated test networks.
	AllowPrivate bool
	// Deny lists further refused destinations, such as the Docker host's
	// bridge gateway addresses.
	Deny []netip.Prefix
	// Resolver defaults to net.DefaultResolver.
	Resolver Resolver
	// DialTimeout bounds each upstream connect. Default 10s.
	DialTimeout time.Duration
	// HelloTimeout bounds how long a CONNECT client may take to send its
	// TLS ClientHello. Default 10s.
	HelloTimeout time.Duration
	// Logger receives one record per denied destination. Records carry the
	// client address, destination host:port, and TLS server name only,
	// never paths, queries, or headers. Default slog.Default().
	Logger *slog.Logger

	// allowLoopback lets in-package tests reach httptest upstreams.
	allowLoopback bool
}

// ErrDenied is returned when a destination is not permitted.
var ErrDenied = errors.New("egress destination denied")

// New returns an HTTP forward proxy handler. CONNECT tunnels are accepted
// only to allowlisted host:port destinations and must carry TLS whose
// ClientHello names the CONNECT host (SNI), so a tunnel to an allowlisted
// name cannot reach another virtual host on a shared address. Plain HTTP
// requests are forwarded only to allowlisted destinations. Every upstream
// dial resolves once, refuses non-permitted addresses, and connects to the
// vetted IP, so DNS rebinding cannot redirect it.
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
	if o.HelloTimeout <= 0 {
		o.HelloTimeout = 10 * time.Second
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
	p.OnRequest().DoFunc(func(r *http.Request, _ *goproxy.ProxyCtx) (*http.Request, *http.Response) {
		defPort := 80
		if r.URL.Scheme == "https" {
			defPort = 443
		}
		host, port, err := splitHostPort(r.URL.Host, defPort)
		if err != nil || !o.Allow.Allows(host, port) {
			dest := r.URL.Host
			if err == nil {
				dest = net.JoinHostPort(host, strconv.Itoa(port))
			}
			d.deny(r, dest, "not on allowlist")
			return r, goproxy.NewResponse(r, goproxy.ContentTypeText, http.StatusForbidden, "egress denied\n")
		}
		return r, nil
	})
	return &handler{d: d, http: p}
}

type handler struct {
	d    *dialer
	http http.Handler
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		h.http.ServeHTTP(w, r)
		return
	}
	h.connect(w, r)
}

// connect serves a CONNECT tunnel. The upstream is dialed before the client
// is told the tunnel is up, then the client's first bytes must be a TLS
// ClientHello whose server name equals the CONNECT host. An IP-literal
// CONNECT host (allowed only when listed) must send no server name, since
// SNI cannot carry addresses.
func (h *handler) connect(w http.ResponseWriter, r *http.Request) {
	target := r.Host
	if r.URL != nil && r.URL.Host != "" {
		target = r.URL.Host
	}
	host, port, err := splitHostPort(target, 0)
	if err != nil || !h.d.o.Allow.Allows(host, port) {
		h.d.deny(r, target, "not on allowlist")
		http.Error(w, "egress denied", http.StatusForbidden)
		return
	}
	dest := net.JoinHostPort(host, strconv.Itoa(port))
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "CONNECT requires HTTP/1.1", http.StatusHTTPVersionNotSupported)
		return
	}
	client, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = client.Close() }()
	// The hijacked connection no longer cancels the request context, and a
	// client may half-close after sending CONNECT; bound the dial instead.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), h.d.o.DialTimeout)
	up, err := h.d.dial(dctx, "tcp", dest)
	cancel()
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, ErrDenied) {
			code = http.StatusForbidden
		} else {
			h.d.o.Logger.Warn("egress upstream unreachable", "destination", dest, "client", r.RemoteAddr, "error", err)
		}
		_, _ = fmt.Fprintf(client, "HTTP/1.1 %d %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", code, http.StatusText(code))
		return
	}
	defer func() { _ = up.Close() }()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		return
	}
	_ = client.SetReadDeadline(time.Now().Add(h.d.o.HelloTimeout))
	sni, hello, err := readClientHello(rw.Reader)
	_ = client.SetReadDeadline(time.Time{})
	_, ipErr := netip.ParseAddr(host)
	isIP := ipErr == nil
	switch {
	case err != nil:
		h.d.deny(r, dest, "tunnel did not start with a TLS ClientHello")
		return
	case isIP && sni != "":
		h.d.deny(r, dest, "TLS server name set for an IP destination", "sni", sni)
		return
	case !isIP && !strings.EqualFold(strings.TrimSuffix(sni, "."), host):
		h.d.deny(r, dest, "TLS server name does not match the CONNECT host", "sni", sni)
		return
	}
	if _, err := up.Write(hello); err != nil {
		return
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(up, rw.Reader)
		closeWrite(up)
	}()
	_, _ = io.Copy(client, up)
	closeWrite(client)
	wg.Wait()
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	} else {
		_ = c.Close()
	}
}

var errHelloRead = errors.New("client hello captured")

// readClientHello parses the client's TLS ClientHello from r and returns its
// server name together with every byte consumed, which the caller forwards
// upstream unchanged. Non-TLS input is an error.
func readClientHello(r io.Reader) (string, []byte, error) {
	var buf bytes.Buffer
	var sni string
	seen := false
	err := tls.Server(helloConn{r: io.TeeReader(r, &buf)}, &tls.Config{
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			sni, seen = h.ServerName, true
			return nil, errHelloRead
		},
	}).Handshake()
	if !seen {
		return "", nil, fmt.Errorf("read TLS ClientHello: %w", err)
	}
	return sni, buf.Bytes(), nil
}

// helloConn is a read-only net.Conn for parsing a ClientHello.
type helloConn struct{ r io.Reader }

func (c helloConn) Read(p []byte) (int, error)     { return c.r.Read(p) }
func (helloConn) Write(p []byte) (int, error)      { return 0, io.ErrClosedPipe }
func (helloConn) Close() error                     { return nil }
func (helloConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (helloConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (helloConn) SetDeadline(time.Time) error      { return nil }
func (helloConn) SetReadDeadline(time.Time) error  { return nil }
func (helloConn) SetWriteDeadline(time.Time) error { return nil }

type dialer struct{ o Options }

// dial connects to addr only if it is allowlisted and resolves to a
// permitted address, dialing the vetted IP so a second lookup cannot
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
		if !d.permitted(ip) {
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
	d.deny(nil, net.JoinHostPort(host, strconv.Itoa(port)), "resolves only to refused addresses")
	return nil, ErrDenied
}

func (d *dialer) deny(r *http.Request, dest, reason string, extra ...any) {
	attrs := append([]any{"destination", dest, "reason", reason}, extra...)
	if r != nil {
		attrs = append(attrs, "client", r.RemoteAddr)
	}
	d.o.Logger.Warn("egress denied", attrs...)
}

var (
	// alwaysRefused are never valid upstreams, whatever AllowPrivate says.
	alwaysRefused = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"), // link-local, cloud metadata
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("fe80::/10"),
	}
	// nonPublic are refused unless AllowPrivate.
	nonPublic = []netip.Prefix{
		netip.MustParsePrefix("100.64.0.0/10"), // CGNAT, including Tailscale
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("2001:db8::/32"),
	}
)

func (d *dialer) permitted(ip netip.Addr) bool {
	if d.o.allowLoopback && ip.IsLoopback() && !contains(d.o.Deny, ip) {
		return true
	}
	if !ip.IsValid() || ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() ||
		ip == netip.IPv4Unspecified().Prev() /* 255.255.255.255 */ || contains(alwaysRefused, ip) || contains(d.o.Deny, ip) {
		return false
	}
	return d.o.AllowPrivate || Public(ip)
}

func contains(ps []netip.Prefix, ip netip.Addr) bool {
	for _, p := range ps {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// Public reports whether ip is a globally routable unicast address.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	return !contains(alwaysRefused, ip) && !contains(nonPublic, ip)
}
