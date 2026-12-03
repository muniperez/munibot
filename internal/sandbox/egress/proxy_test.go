package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAllowlist(t *testing.T) {
	a, err := ParseAllowlist([]string{"api.example.com", "*.registry.test", "git.test:22", "203.0.113.7:8443"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host string
		port int
		want bool
	}{
		{"api.example.com", 443, true},
		{"API.Example.com.", 443, true},
		{"api.example.com", 80, false},
		{"other.example.com", 443, false},
		{"evil-api.example.com", 443, false},
		{"pkg.registry.test", 443, true},
		{"a.b.registry.test", 443, true},
		{"registry.test", 443, false},
		{"evilregistry.test", 443, false},
		{"git.test", 22, true},
		{"git.test", 443, false},
		{"203.0.113.7", 8443, true},
		{"203.0.113.8", 8443, false},
		{"", 443, false},
	} {
		if got := a.Allows(tc.host, tc.port); got != tc.want {
			t.Errorf("Allows(%q, %d) = %v, want %v", tc.host, tc.port, got, tc.want)
		}
	}
	for _, bad := range [][]string{{"a,b"}, {"http://x"}, {"x:0"}, {"x:99999"}, {"*"}, make([]string, MaxHosts+1)} {
		if _, err := ParseAllowlist(bad); err == nil {
			t.Errorf("ParseAllowlist(%q) succeeded", bad)
		}
	}
}

func TestPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"10.0.0.1": false, "172.17.0.2": false, "192.168.1.1": false, "127.0.0.1": false,
		"169.254.169.254": false, "100.100.100.100": false, "0.0.0.0": false, "::1": false,
		"fd7a:115c:a1e0::1": false, "fe80::1": false, "::ffff:10.0.0.1": false, "224.0.0.1": false,
	} {
		if got := Public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("Public(%s) = %v, want %v", addr, got, want)
		}
	}
}

type fakeResolver map[string][]netip.Addr

func (f fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if ips, ok := f[host]; ok {
		return ips, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

type testProxy struct {
	addr, tlsPort, httpPort string
	logs                    *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

// waitLog waits briefly for the proxy to log want, since denials are logged
// concurrently with the client observing the closed tunnel.
func waitLog(logs *syncBuffer, want string) bool {
	for range 100 {
		if strings.Contains(logs.String(), want) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// startProxy serves the proxy in front of a TLS and a plain HTTP upstream on
// loopback. allowed.test, other.test and denied.test resolve to loopback;
// extra entries are appended to the allowlist.
func startProxy(t *testing.T, o Options, extra ...string) *testProxy {
	t.Helper()
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "upstream-ok") })
	tlsUp := httptest.NewTLSServer(ok)
	t.Cleanup(tlsUp.Close)
	plainUp := httptest.NewServer(ok)
	t.Cleanup(plainUp.Close)
	_, tlsPort, _ := net.SplitHostPort(tlsUp.Listener.Addr().String())
	_, httpPort, _ := net.SplitHostPort(plainUp.Listener.Addr().String())
	entries := append([]string{"allowed.test:" + tlsPort, "other.test:" + tlsPort, "allowed.test:" + httpPort}, extra...)
	allow, err := ParseAllowlist(entries)
	if err != nil {
		t.Fatal(err)
	}
	lo := netip.MustParseAddr("127.0.0.1")
	logs := &syncBuffer{}
	o.Allow = allow
	o.Resolver = fakeResolver{"allowed.test": {lo}, "other.test": {lo}, "denied.test": {lo}}
	o.Logger = slog.New(slog.NewTextHandler(logs, nil))
	srv := httptest.NewServer(New(o))
	t.Cleanup(srv.Close)
	return &testProxy{addr: srv.Listener.Addr().String(), tlsPort: tlsPort, httpPort: httpPort, logs: logs}
}

// connect issues CONNECT target through the proxy and, on success, sends
// first (raw bytes) or, when first is nil, performs a TLS handshake with
// server name sni and a GET. It returns the CONNECT status and the tunneled
// body, or "" with the tunnel error.
func connect(t *testing.T, proxyAddr, target, sni string, first []byte) (int, string, error) {
	t.Helper()
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("CONNECT %s: %v", target, err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, "", nil
	}
	if first != nil {
		_, _ = c.Write(first)
		b, err := io.ReadAll(br)
		switch {
		case err == nil && len(b) > 0:
			err = fmt.Errorf("tunnel returned %q", b)
		case err == nil:
			err = io.EOF
		}
		return resp.StatusCode, "", err
	}
	tc := tls.Client(&bufConn{Conn: c, r: br}, &tls.Config{ServerName: sni, InsecureSkipVerify: true}) //nolint:gosec // self-signed test upstream
	if err := tc.Handshake(); err != nil {
		return resp.StatusCode, "", err
	}
	fmt.Fprintf(tc, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", target)
	got, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		return resp.StatusCode, "", err
	}
	body, _ := io.ReadAll(got.Body)
	return resp.StatusCode, string(body), nil
}

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func TestProxyEnforcesAllowlist(t *testing.T) {
	p := startProxy(t, Options{allowLoopback: true})

	if code, body, err := connect(t, p.addr, "allowed.test:"+p.tlsPort, "allowed.test", nil); code != 200 || body != "upstream-ok" {
		t.Fatalf("allowed CONNECT = %d %q %v", code, body, err)
	}
	for _, target := range []string{"denied.test:" + p.tlsPort, "127.0.0.1:" + p.tlsPort, "allowed.test:1"} {
		if code, _, _ := connect(t, p.addr, target, "allowed.test", nil); code != http.StatusForbidden {
			t.Errorf("CONNECT %s = %d, want 403", target, code)
		}
	}

	pu, _ := url.Parse("http://" + p.addr)
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	get := func(u string) (int, string) {
		resp, err := hc.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get("http://allowed.test:" + p.httpPort + "/"); code != 200 || body != "upstream-ok" {
		t.Fatalf("allowed GET = %d %q", code, body)
	}
	for _, u := range []string{"http://denied.test:" + p.httpPort + "/secret?token=abc", "http://127.0.0.1:" + p.httpPort + "/"} {
		if code, _ := get(u); code != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", u, code)
		}
	}
	if !strings.Contains(p.logs.String(), "destination=denied.test:"+p.httpPort) {
		t.Errorf("denials not logged: %s", p.logs)
	}
	if strings.Contains(p.logs.String(), "token") || strings.Contains(p.logs.String(), "secret") {
		t.Errorf("log leaks request path: %s", p.logs)
	}
}

func TestProxyRequiresMatchingSNI(t *testing.T) {
	p := startProxy(t, Options{allowLoopback: true})
	target := "allowed.test:" + p.tlsPort
	for name, tc := range map[string]struct {
		sni    string
		first  []byte
		reason string
	}{
		"mismatched": {sni: "other.test", reason: "does not match"},
		"missing":    {sni: "", reason: "does not match"},
		"not TLS":    {first: []byte("GET / HTTP/1.1\r\nHost: other.test\r\n\r\n"), reason: "ClientHello"},
	} {
		t.Run(name, func(t *testing.T) {
			p.logs.Reset()
			code, body, err := connect(t, p.addr, target, tc.sni, tc.first)
			if code != 200 || err == nil || body != "" {
				t.Fatalf("CONNECT = %d %q %v, want tunnel closed", code, body, err)
			}
			if !waitLog(p.logs, tc.reason) {
				t.Errorf("missing %q denial log: %s", tc.reason, p.logs)
			}
		})
	}
	if code, body, err := connect(t, p.addr, "ALLOWED.test:"+p.tlsPort, "allowed.test.", nil); body != "upstream-ok" {
		t.Errorf("case-insensitive SNI = %d %q %v", code, body, err)
	}
}

func TestProxyIPLiteralRequiresNoSNI(t *testing.T) {
	p := startProxy(t, Options{allowLoopback: true}, "127.0.0.1:1")
	// List the loopback upstream by address.
	allow, _ := ParseAllowlist([]string{"127.0.0.1:" + p.tlsPort})
	srv := httptest.NewServer(New(Options{Allow: allow, allowLoopback: true, Logger: slog.New(slog.NewTextHandler(p.logs, nil))}))
	t.Cleanup(srv.Close)
	target := "127.0.0.1:" + p.tlsPort
	if code, body, err := connect(t, srv.Listener.Addr().String(), target, "", nil); body != "upstream-ok" {
		t.Fatalf("IP CONNECT without SNI = %d %q %v", code, body, err)
	}
	if _, body, err := connect(t, srv.Listener.Addr().String(), target, "allowed.test", nil); body != "" || err == nil {
		t.Fatalf("IP CONNECT with SNI tunneled: %q", body)
	}
}

func TestProxyRefusesNonPublicResolution(t *testing.T) {
	p := startProxy(t, Options{})
	if code, _, _ := connect(t, p.addr, "allowed.test:"+p.tlsPort, "allowed.test", nil); code != http.StatusForbidden {
		t.Fatalf("CONNECT to allowlisted name on loopback = %d, want 403", code)
	}
	if !strings.Contains(p.logs.String(), "refused addresses") {
		t.Errorf("missing refused-address denial log: %s", p.logs)
	}
}

func TestDialerRefusesConfiguredDenyRanges(t *testing.T) {
	deny := []netip.Prefix{netip.MustParsePrefix("8.8.8.0/24"), netip.MustParsePrefix("2606:4700::/32")}
	res := fakeResolver{"v4.test": {netip.MustParseAddr("8.8.8.8")}, "v6.test": {netip.MustParseAddr("2606:4700::1111")}}
	allow, err := ParseAllowlist([]string{"v4.test", "v6.test"})
	if err != nil {
		t.Fatal(err)
	}
	for host, ip := range map[string]string{"v4.test": "8.8.8.8", "v6.test": "2606:4700::1111"} {
		a := netip.MustParseAddr(ip)
		if !(&dialer{o: Options{}}).permitted(a) {
			t.Fatalf("%s is refused without a deny range; the test would prove nothing", ip)
		}
		d := &dialer{o: Options{Allow: allow, Resolver: res, Deny: deny, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}}
		if d.permitted(a) {
			t.Errorf("permitted(%s) with deny %v", ip, deny)
		}
		if _, err := d.dial(context.Background(), "tcp", host+":443"); !errors.Is(err, ErrDenied) {
			t.Errorf("dial %s = %v, want ErrDenied", host, err)
		}
	}
}

func TestDialerPermitted(t *testing.T) {
	gw := []netip.Prefix{netip.MustParsePrefix("172.17.0.1/32"), netip.MustParsePrefix("fd00:dead::1/128")}
	strict := &dialer{o: Options{Deny: gw}}
	private := &dialer{o: Options{Deny: gw, AllowPrivate: true}}
	for addr, want := range map[string][2]bool{ // strict, AllowPrivate
		"8.8.8.8":         {true, true},
		"2606:4700::1111": {true, true},
		"10.1.2.3":        {false, true},
		"172.18.0.5":      {false, true},
		"192.168.1.1":     {false, true},
		"100.100.100.100": {false, true},
		"fd7a:115c::1":    {false, true},
		"172.17.0.1":      {false, false}, // bridge gateway
		"fd00:dead::1":    {false, false},
		"127.0.0.1":       {false, false},
		"::1":             {false, false},
		"169.254.169.254": {false, false},
		"169.254.170.2":   {false, false},
		"fe80::1":         {false, false},
		"224.0.0.251":     {false, false},
		"ff02::1":         {false, false},
		"0.0.0.0":         {false, false},
		"::":              {false, false},
		"255.255.255.255": {false, false},
	} {
		ip := netip.MustParseAddr(addr)
		if got := [2]bool{strict.permitted(ip), private.permitted(ip)}; got != want {
			t.Errorf("permitted(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestProxyDialsVettedAddress(t *testing.T) {
	// A name resolving to the metadata address and a public address must
	// never dial the metadata address, even with AllowPrivate.
	var mu sync.Mutex
	var lookups int
	res := resolverFunc(func(host string) []netip.Addr {
		mu.Lock()
		defer mu.Unlock()
		lookups++
		return []netip.Addr{netip.MustParseAddr("169.254.169.254")}
	})
	allow, _ := ParseAllowlist([]string{"meta.test:80", "169.254.169.254:80"})
	logs := &syncBuffer{}
	srv := httptest.NewServer(New(Options{Allow: allow, AllowPrivate: true, Resolver: res, Logger: slog.New(slog.NewTextHandler(logs, nil))}))
	t.Cleanup(srv.Close)
	for _, target := range []string{"meta.test:80", "169.254.169.254:80"} {
		if code, _, _ := connect(t, srv.Listener.Addr().String(), target, "", nil); code != http.StatusForbidden {
			t.Errorf("CONNECT %s = %d, want 403", target, code)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if lookups != 1 {
		t.Errorf("lookups = %d, want 1 (IP literal must not resolve)", lookups)
	}
}

type resolverFunc func(string) []netip.Addr

func (f resolverFunc) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	return f(host), nil
}
