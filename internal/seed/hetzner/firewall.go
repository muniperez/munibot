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

// desiredRules returns the inbound rules and their plan exposures.
func desiredRules(in seed.Inputs) ([]hcloud.FirewallRule, []seed.Exposure) {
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
	rules, exposures := desiredRules(pc.Inputs)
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
	want, _ := desiredRules(in)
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
	want, _ := desiredRules(in)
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
		if err := c.Action.WaitFor(ctx, res.Actions...); err != nil {
			return classify("wait for firewall actions", err, true)
		}
		return nil
	}
	if err := s.record(ctx, sc, n, fw); err != nil {
		return err
	}
	if !rulesEqual(fw.Rules, want) {
		actions, _, err := c.Firewall.SetRules(ctx, fw, hcloud.FirewallSetRulesOpts{Rules: want})
		if err != nil {
			return classify("set firewall rules", err, true)
		}
		if err := c.Action.WaitFor(ctx, actions...); err != nil {
			return classify("wait for firewall rules", err, true)
		}
	}
	return nil
}
