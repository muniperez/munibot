package bootstrap

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"

	"github.com/muniperez/munibot/internal/seed"
)

var (
	tailnetV4 = netip.MustParsePrefix("100.64.0.0/10")
	tailnetV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// publicListeners returns TCP listeners from `ss -Hltn` output that accept
// connections from outside loopback and the tailnet. sshd on port 22 is
// allowed because the host firewall blocks it outside tailscale0.
func publicListeners(out string) []string {
	var bad []string
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		local := f[3]
		i := strings.LastIndex(local, ":")
		if i < 0 {
			continue
		}
		addr, port := local[:i], local[i+1:]
		if port == "22" {
			continue
		}
		addr = strings.Trim(addr, "[]")
		if j := strings.IndexByte(addr, '%'); j >= 0 {
			addr = addr[:j]
		}
		if a, err := netip.ParseAddr(addr); err == nil {
			a = a.Unmap()
			if a.IsLoopback() || tailnetV4.Contains(a) || tailnetV6.Contains(a) {
				continue
			}
		}
		bad = append(bad, local)
	}
	return bad
}

func verifyStage(cfg *Config) *stage {
	const listenersMark, nodeMark = "--- listeners", "--- node"
	check := Command{Name: "verify.check", Script: script(
		`systemctl is-active --quiet munibot || { echo "munibot service is not active"; exit 3; }`,
		`ufw status | grep -qx 'Status: active' || { echo "host firewall is not active"; exit 3; }`,
		`echo '`+listenersMark+`'`,
		`ss -Hltn`,
		`echo '`+nodeMark+`'`,
		daemonNodeIDScript,
		`echo '`+statusMark+`'`,
		`tailscale status --json`,
	)}
	evaluate := func(ctx context.Context, h *host) (bool, string, error) {
		ok, out, err := h.probe(ctx, check)
		if err != nil {
			return false, "", err
		}
		if !ok {
			return false, strings.TrimSpace(out), nil
		}
		_, rest, found := strings.Cut(out, listenersMark)
		listeners, node, found2 := strings.Cut(rest, nodeMark)
		if !found || !found2 {
			return false, "", seed.Transient(fmt.Errorf("unexpected verify output"))
		}
		if bad := publicListeners(listeners); len(bad) > 0 {
			return false, "", seed.NeedsOperator(fmt.Errorf("public TCP listeners found on the host: %s; application access must stay private", strings.Join(bad, ", ")))
		}
		p, _, reason, err := parseDaemon(h, check.Name, node)
		if err != nil || p == nil {
			return false, reason, err
		}
		url := "https://" + h.s.hostname
		if err := h.cfg.ProbeConsole(ctx, url); err != nil {
			return false, fmt.Sprintf("console %s did not pass its HTTPS health check over the tailnet: %v", url, h.sc.Redact(err.Error())), nil
		}
		return true, "", h.sc.RecordOutput(ctx, OutputConsoleURL, url)
	}
	return &stage{
		cfg: cfg, name: StageVerify, phase: seed.StateVerifying, tailnet: true,
		plan: func(_ seed.Inputs, s settings, _ []error) seed.StagePlan {
			return seed.StagePlan{
				Summary:     fmt.Sprintf("Verify over the tailnet that munibot is active, its node is online as the approved %q, the host firewall is enabled, and no public TCP listener exists other than sshd (blocked by the firewall); then require https://%s%s to answer 200 from this machine with a valid TLS certificate", s.hostname, s.hostname, cfg.HealthPath),
				Outputs:     []string{OutputConsoleURL},
				Assumptions: []string{"This machine is on the tailnet and resolves MagicDNS names, so it can reach the private console."},
			}
		},
		check: func(ctx context.Context, h *host) (bool, error) {
			ok, reason, err := evaluate(ctx, h)
			if !ok && err == nil && reason != "" {
				h.log.Info("verification pending", "reason", reason)
			}
			return ok, err
		},
		apply: func(ctx context.Context, h *host) error {
			ok, reason, err := h.waitFor(ctx, h.cfg.VerifyTimeout, func() (bool, string, error) { return evaluate(ctx, h) })
			if err != nil {
				return err
			}
			if !ok {
				return seed.NeedsOperator(fmt.Errorf("verification did not pass within %s: %s", h.cfg.VerifyTimeout, reason))
			}
			return nil
		},
	}
}

// httpsProbe returns the default console probe: a GET of base+path that
// must return 200 over HTTPS with standard certificate verification.
func httpsProbe(client *http.Client, path string) func(ctx context.Context, base string) error {
	return func(ctx context.Context, base string) error {
		if !strings.HasPrefix(base, "https://") {
			return fmt.Errorf("console URL %q is not HTTPS", base)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		if resp.TLS == nil {
			return fmt.Errorf("%s was not served over TLS", req.URL)
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s returned %s", req.URL, resp.Status)
		}
		return nil
	}
}
