package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/muniperez/munibot/internal/seed"
)

// tsStatus is the subset of `tailscale status --json` the stages read.
type tsStatus struct {
	BackendState string
	Self         *tsPeer
	Peer         map[string]*tsPeer
	User         map[string]tsUser
}

type tsPeer struct {
	// ID is the stable node ID.
	ID           string
	HostName     string
	DNSName      string
	TailscaleIPs []string
	Online       bool
}

type tsUser struct {
	ID        json.Number
	LoginName string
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

// peerByID returns the peer with stable node ID id.
func (st *tsStatus) peerByID(id string) *tsPeer {
	for _, p := range st.Peer {
		if p != nil && p.ID == id {
			return p
		}
	}
	return nil
}

// daemonPeer finds the daemon node by the stable ID it reports locally and
// requires it to be online under the approved MagicDNS name. A different
// node holding the name, or the daemon under another name, needs the
// operator: seed must never treat some other device as the console.
func (st *tsStatus) daemonPeer(nodeID, hostname string) (*tsPeer, string, error) {
	p := st.peerByID(nodeID)
	if p == nil || !p.Online {
		return nil, fmt.Sprintf("daemon node %s is not online in the tailnet", nodeID), nil
	}
	if got := dnsName(p); !strings.EqualFold(got, hostname) {
		return nil, "", seed.NeedsOperator(fmt.Errorf("daemon node %s joined the tailnet as %q, not the approved %q; remove the stale node holding that name in the Tailscale admin console and resume", nodeID, got, hostname))
	}
	return p, "", nil
}

func dnsName(p *tsPeer) string { return strings.ToLower(strings.TrimSuffix(p.DNSName, ".")) }

// tailscaleKeyFingerprint pins Tailscale's apt repository signing key
// (pkgs.tailscale.com/stable/<distro>/<codename>.noarmor.gpg).
const tailscaleKeyFingerprint = "2596A99EAAB33821893C0A79458CA832957F5868"

// pinnedAptRepo returns script lines that download an apt signing key,
// refuse it unless its only primary key has fingerprint fpr, and install it
// with a signed-by source entry. It expects /etc/os-release to be sourced.
func pinnedAptRepo(name, keyURL, fpr, keyring, source string) []string {
	tmp := "/run/munibot-seed/" + name + ".key"
	return []string{
		`install -d -m 0700 /run/munibot-seed /run/munibot-seed/gnupg`,
		`install -m 0755 -d /etc/apt/keyrings`,
		`curl --fail --silent --show-error --location --proto '=https' "` + keyURL + `" -o ` + tmp,
		`fprs=$(GNUPGHOME=/run/munibot-seed/gnupg gpg --batch --show-keys --with-colons ` + tmp + ` | awk -F: '$1 == "pub" { want = 1; next } $1 == "fpr" && want { print $10; want = 0 }')`,
		`if [ "$fprs" != "` + fpr + `" ]; then echo "` + name + ` apt signing key fingerprint mismatch: got ${fprs:-none}, want ` + fpr + `" >&2; rm -f ` + tmp + `; exit 4; fi`,
		`install -m 0644 ` + tmp + ` ` + keyring,
		`rm -f ` + tmp,
		`echo "` + source + `" > /etc/apt/sources.list.d/` + name + `.list`,
	}
}

// hostKeysScript prints the public halves of the SSH host keys sshd and
// Tailscale SSH may present. Tailscale SSH running as root uses the system
// keys and falls back to keys it generates under /var/lib/tailscale/ssh.
const hostKeysScript = `for k in /etc/ssh/ssh_host_ed25519_key /etc/ssh/ssh_host_ecdsa_key /etc/ssh/ssh_host_rsa_key /var/lib/tailscale/ssh/ssh_host_ed25519_key /var/lib/tailscale/ssh/ssh_host_ecdsa_key /var/lib/tailscale/ssh/ssh_host_rsa_key; do if [ -r "$k" ]; then ssh-keygen -y -f "$k"; fi; done`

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
				Warnings: []string{"Tailscale is installed from its stable apt repository; the repository signing key must have fingerprint " + tailscaleKeyFingerprint + "."},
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
			// The tailnet endpoint's keys are read over the already pinned
			// connection and recorded before its address, so no stage ever
			// targets the tailnet without pinned keys.
			_, keysOut, err := h.probe(ctx, Command{Name: "tailscale_host.host_keys", Script: script(hostKeysScript)})
			if err != nil {
				return false, err
			}
			keys := splitKeys(keysOut)
			if len(keys) == 0 {
				return false, seed.Transient(fmt.Errorf("host reported no SSH host keys for Tailscale SSH"))
			}
			if err := h.sc.RecordOutput(ctx, OutputTailnetSSHKeys, joinKeys(keys)); err != nil {
				return false, err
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
				Script: script(slices.Concat(
					[]string{
						`export DEBIAN_FRONTEND=noninteractive`,
						`. /etc/os-release`,
						`if ! command -v tailscale >/dev/null 2>&1; then`,
					},
					pinnedAptRepo("tailscale", "https://pkgs.tailscale.com/stable/$ID/$VERSION_CODENAME.noarmor.gpg", tailscaleKeyFingerprint,
						"/etc/apt/keyrings/tailscale.gpg", "deb [signed-by=/etc/apt/keyrings/tailscale.gpg] https://pkgs.tailscale.com/stable/$ID $VERSION_CODENAME main"),
					[]string{
						`apt-get update -q`,
						`apt-get install -y -q tailscale`,
						`fi`,
						`umask 077`,
						`systemctl enable --now tailscaled`,
						`install -d -m 0700 /run/munibot-seed`,
						`trap 'rm -f ` + keyFile + `' EXIT`,
						`cat > ` + keyFile,
						`tailscale up --reset --ssh --hostname=` + shellQuote(h.s.hostNode) + ` --auth-key=file:` + keyFile + ` --timeout=120s`,
					})...,
				),
				Stdin: []byte(key.Reveal()),
			})
			return err
		},
	}
}

// statusMark separates script sections from `tailscale status --json`.
const statusMark = "--- tailscale"

// daemonNodeIDScript prints the stable node ID of the daemon's tsnet node
// from its local state, without reading or printing any key material.
const daemonNodeIDScript = `state=` + tsnetStateDir + `/tailscaled.state
prof=$(jq -er '."_current-profile" | @base64d' "$state" 2>/dev/null) || exit 3
jq -er --arg k "$prof" '.[$k] | @base64d | fromjson | .Config.NodeID' "$state" 2>/dev/null || exit 3`

// daemonStatus runs a check script that prints the daemon's node ID,
// statusMark, and the host's `tailscale status --json`, and returns the
// daemon peer. It enforces that the node ID never changes within a run.
func daemonStatus(ctx context.Context, h *host, c Command) (p *tsPeer, nodeID, reason string, err error) {
	ok, out, err := h.probe(ctx, c)
	if err != nil {
		return nil, "", "", err
	}
	if !ok {
		return nil, "", strings.TrimSpace(out), nil
	}
	return parseDaemon(h, c.Name, out)
}

// parseDaemon evaluates the daemon node ID, statusMark, and status output.
func parseDaemon(h *host, name, out string) (p *tsPeer, nodeID, reason string, err error) {
	id, status, found := strings.Cut(out, statusMark)
	if !found {
		return nil, "", "", seed.Transient(fmt.Errorf("unexpected %s output", name))
	}
	if id = strings.TrimSpace(id); id == "" || strings.ContainsAny(id, " \n") {
		return nil, "", "", seed.Transient(fmt.Errorf("unexpected daemon node ID %q", id))
	}
	if rec, ok := h.sc.Output(OutputDaemonNodeID); ok && rec != "" && rec != id {
		return nil, "", "", seed.NeedsOperator(fmt.Errorf("daemon tailnet node changed from %s to %s since it was recorded; inspect %s before resuming", rec, id, tsnetStateDir))
	}
	st, err := parseStatus(status)
	if err != nil {
		return nil, "", "", seed.Transient(err)
	}
	p, reason, err = st.daemonPeer(id, h.s.hostname)
	return p, id, reason, err
}

func daemonTailnetStage(cfg *Config) *stage {
	check := Command{Name: "daemon_tailnet.check", Script: script(
		`systemctl is-active --quiet munibot || { echo "munibot service is not active"; exit 3; }`,
		`test -s `+tsnetStateDir+`/tailscaled.state || { echo "daemon has no tsnet state yet"; exit 3; }`,
		daemonNodeIDScript,
		`echo '`+statusMark+`'`,
		`tailscale status --json`,
	)}
	evaluate := func(ctx context.Context, h *host) (bool, string, error) {
		p, id, reason, err := daemonStatus(ctx, h, check)
		if err != nil || p == nil {
			return false, reason, err
		}
		if err := h.sc.RecordOutput(ctx, OutputDaemonNodeID, id); err != nil {
			return false, "", err
		}
		return true, "", h.sc.RecordOutput(ctx, OutputDaemonDNSName, dnsName(p))
	}
	return &stage{
		cfg: cfg, name: StageDaemonTailnet, phase: seed.StateJoiningTailnet, tailnet: true,
		plan: func(in seed.Inputs, s settings, _ []error) seed.StagePlan {
			return seed.StagePlan{
				Summary: fmt.Sprintf("Write the daemon auth key to %s (0640 root:munibot), start munibot, and wait for its tsnet node %q to come online as %q; the node is identified by the stable node ID in its local state", daemonAuthKeyPath, s.daemonNode, s.hostname),
				Checks:  []seed.Check{checkResult("daemon tailnet auth key", secretDeclared(in, SecretDaemonAuthKey), true)},
				Outputs: []string{OutputDaemonNodeID, OutputDaemonDNSName},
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
					`install -d -o munibot -g munibot -m 0700 `+secretsDir,
					`umask 077`,
					`cat > `+daemonAuthKeyPath+`.seed`,
					`chown munibot:munibot `+daemonAuthKeyPath+`.seed`,
					`chmod 0600 `+daemonAuthKeyPath+`.seed`,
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

// addedMark separates `ufw status verbose` from `ufw show added`.
const addedMark = "--- added"

// unapprovedSavedRules returns saved ufw allow or limit rules from
// `ufw show added` other than the tailscale0 rule. They take effect as soon
// as ufw is enabled, so they are rejected even while ufw is inactive.
func unapprovedSavedRules(out string) []string {
	var bad []string
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "ufw" || line == "ufw allow in on tailscale0" {
			continue
		}
		if f[1] == "route" && len(f) > 2 {
			f = f[1:]
		}
		if f[1] == "allow" || f[1] == "limit" {
			bad = append(bad, line)
		}
	}
	return bad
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
		`echo '`+addedMark+`'`,
		`ufw show added`,
	)}
	return &stage{
		cfg: cfg, name: StageFirewall, phase: seed.StateJoiningTailnet, tailnet: true,
		plan: func(seed.Inputs, settings, []error) seed.StagePlan {
			return seed.StagePlan{
				Summary: "Enable the host firewall (ufw): deny all inbound traffic except on tailscale0 and allow outbound. Runs over Tailscale SSH, so the private maintenance path is proven before public SSH is blocked. Saved allow or limit rules other than tailscale0 stop seed before ufw is enabled.",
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
			status, added, found := strings.Cut(out, addedMark)
			if !found {
				return false, seed.Transient(fmt.Errorf("unexpected firewall.check output"))
			}
			if bad := unapprovedSavedRules(added); len(bad) > 0 {
				return false, seed.NeedsOperator(fmt.Errorf("host firewall has saved rules that would allow inbound traffic outside the tailnet (%s); delete them with `ufw delete` or plan the exposure explicitly", strings.Join(bad, "; ")))
			}
			u := parseUFW(status)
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
