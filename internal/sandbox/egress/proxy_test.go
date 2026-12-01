package egress

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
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

// startProxy serves the proxy in front of an upstream on loopback, where
// allowed.test and denied.test both resolve to the upstream.
func startProxy(t *testing.T, allowPrivate bool) (proxyAddr, upstreamPort string, logs *bytes.Buffer) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "upstream-ok") }))
	t.Cleanup(up.Close)
	_, port, _ := net.SplitHostPort(up.Listener.Addr().String())
	allow, err := ParseAllowlist([]string{"allowed.test:" + port})
	if err != nil {
		t.Fatal(err)
	}
	lo := netip.MustParseAddr("127.0.0.1")
	logs = &bytes.Buffer{}
	h := New(Options{
		Allow: allow, AllowPrivate: allowPrivate,
		Resolver: fakeResolver{"allowed.test": {lo}, "denied.test": {lo}},
		Logger:   slog.New(slog.NewTextHandler(logs, nil)),
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String(), port, logs
}

// connect issues CONNECT target through the proxy and, on success, a GET
// inside the tunnel. It returns the CONNECT status and the tunneled body.
func connect(t *testing.T, proxyAddr, target string) (int, string) {
	t.Helper()
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("CONNECT %s: %v", target, err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, ""
	}
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", target)
	got, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(got.Body)
	return resp.StatusCode, string(body)
}

func TestProxyEnforcesAllowlist(t *testing.T) {
	proxyAddr, port, logs := startProxy(t, true)

	if code, body := connect(t, proxyAddr, "allowed.test:"+port); code != 200 || body != "upstream-ok" {
		t.Fatalf("allowed CONNECT = %d %q", code, body)
	}
	for _, target := range []string{"denied.test:" + port, "127.0.0.1:" + port, "allowed.test:1"} {
		if code, _ := connect(t, proxyAddr, target); code != http.StatusForbidden {
			t.Errorf("CONNECT %s = %d, want 403", target, code)
		}
	}

	pu, _ := url.Parse("http://" + proxyAddr)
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
	if code, body := get("http://allowed.test:" + port + "/"); code != 200 || body != "upstream-ok" {
		t.Fatalf("allowed GET = %d %q", code, body)
	}
	for _, u := range []string{"http://denied.test:" + port + "/secret?token=abc", "http://127.0.0.1:" + port + "/"} {
		if code, _ := get(u); code != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", u, code)
		}
	}
	if !strings.Contains(logs.String(), "destination=denied.test:"+port) {
		t.Errorf("denials not logged: %s", logs)
	}
	if strings.Contains(logs.String(), "token") || strings.Contains(logs.String(), "secret") {
		t.Errorf("log leaks request path: %s", logs)
	}
}

func TestProxyRefusesNonPublicResolution(t *testing.T) {
	proxyAddr, port, logs := startProxy(t, false)
	if code, _ := connect(t, proxyAddr, "allowed.test:"+port); code != http.StatusForbidden {
		t.Fatalf("CONNECT to allowlisted name on loopback = %d, want 403", code)
	}
	if !strings.Contains(logs.String(), "non-public") {
		t.Errorf("missing non-public denial log: %s", logs)
	}
}
