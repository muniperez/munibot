package hetzner

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"

	"github.com/muniperez/munibot/internal/seed"
)

// firewallStage ensures a firewall exists whose inbound rules contain only
// the explicitly planned exceptions. In tailscale and headscale access modes
// that is no inbound rule at all; the daemon is reachable only over the
// tailnet. Outbound traffic is left unrestricted so the host can reach the
// tailnet control plane and package sources.
type firewallStage struct{ a *adapter }

func (s *firewallStage) Name() string      { return StageFirewall }
func (s *firewallStage) Phase() seed.State { return seed.StateProvisioning }

var anyAddress = []net.IPNet{
	{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
	{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)},
}

// bootstrapSources parses the CIDRs allowed to reach the temporary SSH rule.
func bootstrapSources(in seed.Inputs) ([]net.IPNet, error) {
	raw := in.Settings[SettingBootstrapSSHSources]
	if raw == "" {
		return anyAddress, nil
	}
	var out []net.IPNet
	for _, p := range strings.Split(raw, ",") {
		_, n, err := net.ParseCIDR(strings.TrimSpace(p))
		if err != nil {
			return nil, fmt.Errorf("setting bootstrap_ssh_sources has an invalid CIDR %q", strings.TrimSpace(p))
		}
		out = append(out, *n)
	}
	return out, nil
}

func bootstrapSSHEnabled(in seed.Inputs) bool { return in.Settings[SettingBootstrapSSH] == "true" }

// baseRules are the permanent inbound rules and their plan exposures.
func baseRules(in seed.Inputs) ([]hcloud.FirewallRule, []seed.Exposure) {
	if in.Access.Mode != seed.AccessPublic {
		return nil, nil
	}
	port := "443"
	desc := "public HTTPS console"
	return []hcloud.FirewallRule{{
		Direction:   hcloud.FirewallRuleDirectionIn,
		Protocol:    hcloud.FirewallRuleProtocolTCP,
		Port:        &port,
		SourceIPs:   anyAddress,
		Description: &desc,
	}}, []seed.Exposure{{
		Direction: "inbound", Protocol: "tcp", Port: port, Source: "0.0.0.0/0, ::/0",
		Reason: "access mode " + seed.AccessPublic + " serves the console publicly",
	}}
}

// desiredRules adds the temporary SSH rule while bootstrap needs it, that is
// until the close stage has recorded OutputSSHClosed.
func desiredRules(in seed.Inputs, sshClosed bool) ([]hcloud.FirewallRule, []seed.Exposure) {
	rules, exposures := baseRules(in)
	if !bootstrapSSHEnabled(in) || sshClosed {
		return rules, exposures
	}
	srcs, _ := bootstrapSources(in)
	port := "22"
	desc := "temporary bootstrap SSH"
	var names []string
	for _, s := range srcs {
		names = append(names, s.String())
	}
	rules = append(rules, hcloud.FirewallRule{
		Direction: hcloud.FirewallRuleDirectionIn, Protocol: hcloud.FirewallRuleProtocolTCP,
		Port: &port, SourceIPs: srcs, Description: &desc,
	})
	exposures = append(exposures, seed.Exposure{
		Direction: "inbound", Protocol: "tcp", Port: port, Source: strings.Join(names, ", "),
		Reason: "host bootstrap over SSH", Temporary: true,
		RemovalCheck: "stage " + StageCloseSSH + " removes the rule and verifies the firewall has no tcp/22 rule",
	})
	return rules, exposures
}

func sshClosed(sc *seed.StageContext) bool {
	_, ok := sc.Output(OutputSSHClosed)
	return ok
}

// ruleKeys normalizes rules for comparison, ignoring order and descriptions.
func ruleKeys(rules []hcloud.FirewallRule) []string {
	keys := make([]string, 0, len(rules))
	for _, r := range rules {
		port := ""
		if r.Port != nil {
			port = *r.Port
		}
		var src, dst []string
		for _, n := range r.SourceIPs {
			src = append(src, n.String())
		}
		for _, n := range r.DestinationIPs {
			dst = append(dst, n.String())
		}
		slices.Sort(src)
		slices.Sort(dst)
		keys = append(keys, fmt.Sprintf("%s|%s|%s|%s|%s", r.Direction, r.Protocol, port, strings.Join(src, ","), strings.Join(dst, ",")))
	}
	slices.Sort(keys)
	return keys
}

func rulesEqual(a, b []hcloud.FirewallRule) bool {
	return slices.Equal(ruleKeys(a), ruleKeys(b))
}

func (s *firewallStage) Describe(_ context.Context, pc seed.PlanContext) (seed.StagePlan, error) {
	n := resolveNames(pc.Inputs)
	rules, exposures := desiredRules(pc.Inputs, false)
	sp := seed.StagePlan{
		Name: StageFirewall, Phase: seed.StateProvisioning,
		Summary: "ensure a firewall with no public inbound application port",
		Resources: []seed.ResourcePlan{{
			Kind: "firewall", Name: n.firewall, Action: seed.ActionCreate,
			Desired: map[string]string{"inbound_rules": strconv.Itoa(len(rules))},
		}},
		Exposures:    exposures,
		Outputs:      []string{OutputFirewallID},
		Compensation: "Retained on failure; delete explicitly after detaching it from the server.",
		Assumptions:  []string{"outbound traffic is unrestricted (no outbound rules)"},
	}
	if len(exposures) > 0 {
		sp.Summary = "ensure a firewall with the itemized public inbound exceptions"
	}
	return sp, nil
}

func (s *firewallStage) find(ctx context.Context, c *hcloud.Client, in seed.Inputs, n names) (*hcloud.Firewall, error) {
	fw, _, err := c.Firewall.GetByName(ctx, n.firewall)
	if err != nil {
		return nil, classify("look up firewall", err, false)
	}
	if fw != nil && !isOwned(fw.Labels, in.InstanceID) {
		return nil, conflict("firewall", n.firewall)
	}
	return fw, nil
}

func (s *firewallStage) record(ctx context.Context, sc *seed.StageContext, n names, fw *hcloud.Firewall) error {
	id := strconv.FormatInt(fw.ID, 10)
	created := createdByRun(fw.Labels, sc.RunID)
	if err := sc.RecordResource(ctx, "firewall", n.firewall, id, created); err != nil {
		return err
	}
	return sc.RecordOutput(ctx, OutputFirewallID, id)
}

func (s *firewallStage) Check(ctx context.Context, sc *seed.StageContext) (bool, error) {
	in := sc.Plan.Inputs
	c, err := s.a.client(ctx, sc)
	if err != nil {
		return false, err
	}
	n := resolveNames(in)
	fw, err := s.find(ctx, c, in, n)
	if err != nil || fw == nil {
		return false, err
	}
	want, _ := desiredRules(in, sshClosed(sc))
	if !rulesEqual(fw.Rules, want) {
		return false, nil
	}
	return true, s.record(ctx, sc, n, fw)
}

func (s *firewallStage) Apply(ctx context.Context, sc *seed.StageContext) error {
	in := sc.Plan.Inputs
	c, err := s.a.client(ctx, sc)
	if err != nil {
		return err
	}
	n := resolveNames(in)
	want, _ := desiredRules(in, sshClosed(sc))
	if want == nil {
		want = []hcloud.FirewallRule{} // clearing must send [], not null
	}
	fw, err := s.find(ctx, c, in, n)
	if err != nil {
		return err
	}
	if fw == nil {
		res, _, err := c.Firewall.Create(ctx, hcloud.FirewallCreateOpts{
			Name: n.firewall, Rules: want, Labels: resourceLabels(in.InstanceID, sc.RunID),
		})
		if err != nil {
			return classify("create firewall", err, true)
		}
		fw = res.Firewall
		sc.Logger.Info("created hetzner firewall", "name", n.firewall, "id", fw.ID)
		if err := s.record(ctx, sc, n, fw); err != nil {
			return err
		}
		return s.a.waitActions(ctx, c, "firewall create", res.Actions...)
	}
	if err := s.record(ctx, sc, n, fw); err != nil {
		return err
	}
	if !rulesEqual(fw.Rules, want) {
		if err := s.checkExclusive(ctx, c, in, n, fw); err != nil {
			return err
		}
		actions, _, err := c.Firewall.SetRules(ctx, fw, hcloud.FirewallSetRulesOpts{Rules: want})
		if err != nil {
			return classify("set firewall rules", err, true)
		}
		return s.a.waitActions(ctx, c, "firewall rules", actions...)
	}
	return nil
}

// checkExclusive blocks rule changes that would also affect resources other
// than the planned server: SetRules applies to everything the firewall is
// attached to, including label selectors.
func (s *firewallStage) checkExclusive(ctx context.Context, c *hcloud.Client, in seed.Inputs, n names, fw *hcloud.Firewall) error {
	if len(fw.AppliedTo) == 0 {
		return nil
	}
	srv, _, err := c.Server.GetByName(ctx, n.server)
	if err != nil {
		return classify("look up server", err, false)
	}
	for _, r := range fw.AppliedTo {
		if r.Type == hcloud.FirewallResourceTypeServer && r.Server != nil && srv != nil && r.Server.ID == srv.ID {
			continue
		}
		return seed.NeedsOperator(fmt.Errorf("hetzner firewall %q is applied to resources other than the planned server (%s); changing its rules would affect them, so detach them or use a dedicated firewall", n.firewall, r.Type))
	}
	return nil
}

// closeSSHStage removes the temporary bootstrap SSH rule.
type closeSSHStage struct{ a *adapter }

func (s *closeSSHStage) Name() string      { return StageCloseSSH }
func (s *closeSSHStage) Phase() seed.State { return seed.StateVerifying }

func (s *closeSSHStage) Describe(_ context.Context, pc seed.PlanContext) (seed.StagePlan, error) {
	sp := seed.StagePlan{Name: StageCloseSSH, Phase: seed.StateVerifying, Summary: "no temporary bootstrap SSH rule to remove"}
	if !bootstrapSSHEnabled(pc.Inputs) {
		return sp, nil
	}
	n := resolveNames(pc.Inputs)
	rules, _ := baseRules(pc.Inputs)
	sp.Summary = "remove the temporary public SSH rule and verify it is gone"
	sp.Resources = []seed.ResourcePlan{{
		Kind: "firewall", Name: n.firewall, Action: seed.ActionUpdate,
		Desired: map[string]string{"inbound_rules": strconv.Itoa(len(rules)), "bootstrap_ssh": "removed"},
	}}
	sp.Outputs = []string{OutputSSHClosed}
	return sp, nil
}

func (s *closeSSHStage) Check(ctx context.Context, sc *seed.StageContext) (bool, error) {
	in := sc.Plan.Inputs
	if !bootstrapSSHEnabled(in) {
		return true, nil
	}
	c, err := s.a.client(ctx, sc)
	if err != nil {
		return false, err
	}
	n := resolveNames(in)
	fs := &firewallStage{s.a}
	fw, err := fs.find(ctx, c, in, n)
	if err != nil || fw == nil {
		return false, err
	}
	want, _ := baseRules(in)
	if !rulesEqual(fw.Rules, want) {
		return false, nil
	}
	if err := fs.record(ctx, sc, n, fw); err != nil {
		return false, err
	}
	return true, sc.RecordOutput(ctx, OutputSSHClosed, "true")
}

func (s *closeSSHStage) Apply(ctx context.Context, sc *seed.StageContext) error {
	in := sc.Plan.Inputs
	c, err := s.a.client(ctx, sc)
	if err != nil {
		return err
	}
	n := resolveNames(in)
	fs := &firewallStage{s.a}
	fw, err := fs.find(ctx, c, in, n)
	if err != nil {
		return err
	}
	if fw == nil {
		return seed.Terminal(fmt.Errorf("firewall %q not found; cannot close bootstrap SSH", n.firewall))
	}
	want, _ := baseRules(in)
	if want == nil {
		want = []hcloud.FirewallRule{}
	}
	if !rulesEqual(fw.Rules, want) {
		if err := fs.checkExclusive(ctx, c, in, n, fw); err != nil {
			return err
		}
		actions, _, err := c.Firewall.SetRules(ctx, fw, hcloud.FirewallSetRulesOpts{Rules: want})
		if err != nil {
			return classify("remove bootstrap ssh rule", err, true)
		}
		if err := s.a.waitActions(ctx, c, "firewall rules", actions...); err != nil {
			return err
		}
	}
	return nil
}
