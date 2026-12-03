// Package egress implements the allowlisting HTTP(S) forward proxy that is
// the only route out of a worker sandbox's internal Docker network.
//
// Sandboxes reach the internet solely through this proxy (HTTP_PROXY and
// HTTPS_PROXY). It tunnels CONNECT and forwards plain HTTP requests only to
// destinations on its allowlist, and by default refuses destinations that
// resolve to private, loopback, link-local, or other non-public addresses, so
// an allowlisted name cannot be pointed at the host, the LAN, or the tailnet.
package egress

import (
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// DefaultPort is the only port allowed for an entry without an explicit port.
const DefaultPort = 443

// MaxHosts bounds the allowlist, matching the sandbox.egress.allowed_hosts limit.
const MaxHosts = 64

var hostPattern = regexp.MustCompile(`^(\*\.)?[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?$`)

type rule struct {
	host     string // lower-case; for wildcards, the suffix without "*."
	wildcard bool
	port     int
}

// Allowlist decides which host:port destinations the proxy may reach.
//
// Entries are "host", "*.domain", or either with ":port". An entry without a
// port allows only port 443. "*.domain" matches any subdomain of domain but
// not domain itself. Host matching is case-insensitive and ignores a trailing
// dot. An IP literal is allowed only if listed exactly.
type Allowlist struct {
	rules   []rule
	entries []string
}

// ParseAllowlist validates entries and builds an Allowlist. An empty list
// denies every destination.
func ParseAllowlist(entries []string) (*Allowlist, error) {
	if len(entries) > MaxHosts {
		return nil, fmt.Errorf("egress allowlist has %d entries, at most %d allowed", len(entries), MaxHosts)
	}
	a := &Allowlist{}
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if !hostPattern.MatchString(e) {
			return nil, fmt.Errorf("invalid egress allowlist entry %q", e)
		}
		r := rule{port: DefaultPort}
		host := e
		if h, p, ok := strings.Cut(e, ":"); ok {
			port, err := strconv.Atoi(p)
			if err != nil || port < 1 || port > 65535 {
				return nil, fmt.Errorf("invalid port in egress allowlist entry %q", e)
			}
			host, r.port = h, port
		}
		if s, ok := strings.CutPrefix(host, "*."); ok {
			r.wildcard, host = true, s
		}
		r.host = normalizeHost(host)
		a.rules = append(a.rules, r)
		a.entries = append(a.entries, e)
	}
	return a, nil
}

// Entries returns the validated entries in their original order.
func (a *Allowlist) Entries() []string { return slices.Clone(a.entries) }

// Allows reports whether host:port is on the allowlist.
func (a *Allowlist) Allows(host string, port int) bool {
	host = normalizeHost(host)
	if host == "" {
		return false
	}
	_, ipErr := netip.ParseAddr(host)
	isIP := ipErr == nil
	for _, r := range a.rules {
		if r.port != port {
			continue
		}
		if !r.wildcard && r.host == host {
			return true
		}
		if r.wildcard && !isIP && strings.HasSuffix(host, "."+r.host) {
			return true
		}
	}
	return false
}

// AllowsAddr reports whether a "host:port" address is on the allowlist.
func (a *Allowlist) AllowsAddr(addr string) bool {
	host, port, err := splitHostPort(addr, 0)
	return err == nil && a.Allows(host, port)
}

func normalizeHost(h string) string {
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	return strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
}

// splitHostPort splits addr, using defPort when addr has no port; defPort 0
// requires a port.
func splitHostPort(addr string, defPort int) (string, int, error) {
	host, p, err := net.SplitHostPort(addr)
	if err != nil {
		if defPort == 0 || strings.Count(addr, ":") == 1 {
			return "", 0, fmt.Errorf("invalid address %q", addr)
		}
		return normalizeHost(addr), defPort, nil
	}
	port, err := strconv.Atoi(p)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("invalid port in %q", addr)
	}
	return normalizeHost(host), port, nil
}
