package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"

	"github.com/muniperez/munibot/internal/seed"
)

// tsStatus is the subset of `tailscale status --json` the stages read.
type tsStatus struct {
	BackendState string
	Self         *tsPeer
	Peer         map[string]*tsPeer
}

type tsPeer struct {
	HostName     string
	DNSName      string
	TailscaleIPs []string
	Online       bool
}

func parseStatus(out string) (*tsStatus, error) {
	var st tsStatus
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return nil, fmt.Errorf("parse tailscale status: %w", err)
	}
	return &st, nil
}

func (p *tsPeer) ipv4() string {
	for _, ip := range p.TailscaleIPs {
		if a, err := netip.ParseAddr(ip); err == nil && a.Is4() {
			return ip
		}
	}
	return ""
}

// peer returns the online peer whose node host name is name.
func (st *tsStatus) peer(name string) *tsPeer {
	for _, p := range st.Peer {
		if p != nil && p.Online && p.HostName == name {
			return p
		}
	}
	return nil
}

func dnsName(p *tsPeer) string { return strings.TrimSuffix(p.DNSName, ".") }

func tailscaleHostStage(cfg *Config) *stage {
	check := Command{Name: "tailscale_host.check", Script: script(
		`command -v tailscale >/dev/null 2>&1 || exit 3`,
		`tailscale status --json 2>/dev/null || exit 3`,
	)}
	return &stage{
		cfg: cfg, name: StageTailscaleHost, phase: seed.StateJoiningTailnet,
		plan: func(in seed.Inputs, s settings, _ []error) seed.StagePlan {
			return seed.StagePlan{
				Summary: fmt.Sprintf("Install Tailscale on the host and join the tailnet as %q with Tailscale SSH enabled for maintenance", s.hostNode),
				Checks:  []seed.Check{checkResult("host tailnet auth key", secretDeclared(in, SecretHostAuthKey), true)},
				Outputs: []string{OutputHostTailnetIP, OutputHostDNSName},
				Assumptions: []string{
					"The host auth key is single-use and pre-authorized for the operator's tailnet; it is sent over SSH stdin to a tmpfs file that is removed after `tailscale up`.",
					"The tailnet policy lets the operator reach this node with Tailscale SSH; seed does not change tailnet ACLs.",
				},
				Warnings: []string{"Tailscale is installed with the official script from tailscale.com."},
			}
		},
		check: func(ctx context.Context, h *host) (bool, error) {
			ok, out, err := h.probe(ctx, check)
			if err != nil || !ok {
				return false, err
			}
			st, err := parseStatus(out)
			if err != nil {
				return false, seed.Transient(err)
			}
			if st.BackendState != "Running" || st.Self == nil || st.Self.ipv4() == "" {
				return false, nil
			}
			if err := h.sc.RecordOutput(ctx, OutputHostTailnetIP, st.Self.ipv4()); err != nil {
				return false, err
			}
			return true, h.sc.RecordOutput(ctx, OutputHostDNSName, dnsName(st.Self))
		},
		apply: func(ctx context.Context, h *host) error {
			key, err := h.sc.Secret(ctx, SecretHostAuthKey)
			if err != nil {
				return err
			}
			const keyFile = "/run/munibot-seed/tailscale-host-key"
			_, err = h.exec(ctx, Command{
				Name: "tailscale_host.apply",
				Script: script(
					`umask 077`,
					`if ! command -v tailscale >/dev/null 2>&1; then curl --fail --silent --show-error --location --proto '=https' https://tailscale.com/install.sh | sh; fi`,
					`systemctl enable --now tailscaled`,
					`install -d -m 0700 /run/munibot-seed`,
					`trap 'rm -f `+keyFile+`' EXIT`,
					`cat > `+keyFile,
					`tailscale up --reset --ssh --hostname=`+shellQuote(h.s.hostNode)+` --auth-key=file:`+keyFile+` --timeout=120s`,
				),
				Stdin: []byte(key.Reveal()),
			})
			return err
		},
	}
}

func daemonTailnetStage(cfg *Config) *stage {
	check := Command{Name: "daemon_tailnet.check", Script: script(
		`systemctl is-active --quiet munibot || exit 3`,
		`test -s `+tsnetStateDir+`/tailscaled.state || exit 3`,
		`tailscale status --json`,
	)}
	evaluate := func(ctx context.Context, h *host) (bool, string, error) {
		ok, out, err := h.probe(ctx, check)
		if err != nil || !ok {
			return false, "munibot service is not active or has no tsnet state yet", err
		}
		status, err := parseStatus(out)
		if err != nil {
			return false, "", seed.Transient(err)
		}
		p := status.peer(h.s.daemonNode)
		if p == nil || p.DNSName == "" {
			return false, fmt.Sprintf("daemon node %q is not online in the tailnet", h.s.daemonNode), nil
		}
		return true, "", h.sc.RecordOutput(ctx, OutputDaemonDNSName, dnsName(p))
	}
	return &stage{
		cfg: cfg, name: StageDaemonTailnet, phase: seed.StateJoiningTailnet, tailnet: true,
		plan: func(in seed.Inputs, s settings, _ []error) seed.StagePlan {
			return seed.StagePlan{
				Summary: fmt.Sprintf("Write the daemon auth key to %s (0640 root:munibot), start munibot, and wait for its tsnet node %q to join the tailnet", daemonAuthKeyPath, s.daemonNode),
				Checks:  []seed.Check{checkResult("daemon tailnet auth key", secretDeclared(in, SecretDaemonAuthKey), true)},
				Outputs: []string{OutputDaemonDNSName},
				Warnings: []string{
					fmt.Sprintf("The daemon auth key stays in %s until rotated; use a single-use key so it is inert once the node has joined. Node state persists in %s.", daemonAuthKeyPath, tsnetStateDir),
				},
			}
		},
		check: func(ctx context.Context, h *host) (bool, error) {
			ok, _, err := evaluate(ctx, h)
			return ok, err
		},
		apply: func(ctx context.Context, h *host) error {
			key, err := h.sc.Secret(ctx, SecretDaemonAuthKey)
			if err != nil {
				return err
			}
			if _, err := h.exec(ctx, Command{
				Name: "daemon_tailnet.apply",
				Script: script(
					`install -d -o root -g munibot -m 0750 `+secretsDir,
					`umask 077`,
					`cat > `+daemonAuthKeyPath+`.seed`,
					`chown root:munibot `+daemonAuthKeyPath+`.seed`,
					`chmod 0640 `+daemonAuthKeyPath+`.seed`,
					`mv -f `+daemonAuthKeyPath+`.seed `+daemonAuthKeyPath,
					`systemctl restart munibot`,
				),
				Stdin: []byte(key.Reveal()),
			}); err != nil {
				return err
			}
			ok, reason, err := h.waitFor(ctx, h.cfg.JoinTimeout, func() (bool, string, error) { return evaluate(ctx, h) })
			if err != nil {
				return err
			}
			if !ok {
				return seed.Transient(fmt.Errorf("%s after %s; inspect `journalctl -u munibot` over Tailscale SSH", reason, h.cfg.JoinTimeout))
			}
			return nil
		},
	}
}

// ufwState is the parsed `ufw status verbose` output.
type ufwState struct {
	active      bool
	denyIn      bool
	tailnetRule bool
	// publicAllows are ALLOW IN rules not bound to tailscale0.
	publicAllows []string
}

func parseUFW(out string) ufwState {
	var u ufwState
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		switch {
		case line == "Status: active":
			u.active = true
		case strings.HasPrefix(line, "Default:"):
			u.denyIn = strings.Contains(line, "deny (incoming)")
		case strings.Contains(line, "ALLOW IN"):
			if strings.Contains(line, "on tailscale0") {
				u.tailnetRule = true
			} else {
				u.publicAllows = append(u.publicAllows, line)
			}
		}
	}
	return u
}

func firewallStage(cfg *Config) *stage {
	check := Command{Name: "firewall.check", Script: script(
		`command -v ufw >/dev/null 2>&1 || exit 3`,
		`ufw status verbose`,
	)}
	return &stage{
		cfg: cfg, name: StageFirewall, phase: seed.StateJoiningTailnet, tailnet: true,
		plan: func(seed.Inputs, settings, []error) seed.StagePlan {
			return seed.StagePlan{
				Summary: "Enable the host firewall (ufw): deny all inbound traffic except on tailscale0 and allow outbound. Runs over Tailscale SSH, so the private maintenance path is proven before public SSH is blocked.",
				Assumptions: []string{
					"Removing the provider-level temporary SSH exception is owned by the provider stages.",
					"Tailnet traffic uses NAT traversal or DERP relays; no public inbound Tailscale port is opened.",
				},
				Warnings: []string{
					"Ports published by Docker bypass ufw; MuniBot worker sandboxes do not publish ports.",
					"If Tailscale SSH is later lost, recover through the provider console; seed never reopens public SSH.",
				},
				Compensation: "To undo manually from the provider console: `ufw disable`.",
			}
		},
		check: func(ctx context.Context, h *host) (bool, error) {
			ok, out, err := h.probe(ctx, check)
			if err != nil || !ok {
				return false, err
			}
			u := parseUFW(out)
			if len(u.publicAllows) > 0 {
				return false, seed.NeedsOperator(fmt.Errorf("host firewall allows inbound traffic outside the tailnet (%s); remove these rules or plan the exposure explicitly", strings.Join(u.publicAllows, "; ")))
			}
			return u.active && u.denyIn && u.tailnetRule, nil
		},
		apply: func(ctx context.Context, h *host) error {
			_, err := h.exec(ctx, Command{Name: "firewall.apply", Script: script(
				`ufw default deny incoming`,
				`ufw default allow outgoing`,
				`ufw allow in on tailscale0`,
				`ufw --force enable`,
			)})
			return err
		},
	}
}
