package hetzner

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"

	"github.com/muniperez/munibot/internal/seed"
)

// serverStage creates the server, attached to the planned firewall and SSH
// key, and waits until it is running. It never sends user-data and never
// replaces or deletes an existing server.
type serverStage struct{ a *adapter }

func (s *serverStage) Name() string      { return StageServer }
func (s *serverStage) Phase() seed.State { return seed.StateProvisioning }

func (s *serverStage) Describe(_ context.Context, pc seed.PlanContext) (seed.StagePlan, error) {
	in := pc.Inputs
	n := resolveNames(in)
	sp := seed.StagePlan{
		Name: StageServer, Phase: seed.StateProvisioning,
		Summary: "create the Hetzner server and wait until it is running",
		Resources: []seed.ResourcePlan{{
			Kind: "server", Name: n.server, Action: seed.ActionCreate,
			Desired: map[string]string{
				"server_type": in.Settings[SettingServerType],
				"image":       in.Settings[SettingImage],
				"location":    in.Provider.Region,
				"firewall":    n.firewall,
				"user_data":   "none",
			},
			Risk: "an existing server with this name is never replaced; a name conflict blocks the run",
		}},
		Outputs:      []string{OutputServerID, OutputServerIPv4},
		Compensation: "Retained on failure; the server and any attached data are never deleted implicitly.",
		Checks:       s.a.validateInputs(in),
		Assumptions:  []string{"no user-data is sent; host configuration happens in later stages over a verified channel"},
	}
	if in.Settings[SettingSSHPublicKey] != "" {
		sp.Resources[0].Desired["ssh_key"] = n.sshKey
	}
	return sp, nil
}

func (s *serverStage) find(ctx context.Context, c *hcloud.Client, in seed.Inputs, n names) (*hcloud.Server, error) {
	srv, _, err := c.Server.GetByName(ctx, n.server)
	if err != nil {
		return nil, classify("look up server", err, false)
	}
	if srv != nil && !isOwned(srv.Labels, in.InstanceID) {
		return nil, conflict("server", n.server)
	}
	return srv, nil
}

func firewallAttached(srv *hcloud.Server, firewallID int64) bool {
	for _, f := range srv.PublicNet.Firewalls {
		if f != nil && f.Firewall.ID == firewallID {
			return true
		}
	}
	return false
}

func firewallID(sc *seed.StageContext) (int64, error) {
	v, ok := sc.Output(OutputFirewallID)
	if !ok {
		return 0, seed.Terminal(fmt.Errorf("output %s missing: firewall stage has not completed", OutputFirewallID))
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, seed.Terminal(fmt.Errorf("output %s is not a firewall ID: %w", OutputFirewallID, err))
	}
	return id, nil
}

func (s *serverStage) record(ctx context.Context, sc *seed.StageContext, n names, srv *hcloud.Server) error {
	id := strconv.FormatInt(srv.ID, 10)
	if err := sc.RecordResource(ctx, "server", n.server, id, createdByRun(srv.Labels, sc.RunID)); err != nil {
		return err
	}
	if err := sc.RecordOutput(ctx, OutputServerID, id); err != nil {
		return err
	}
	if srv.PublicNet.IPv4.IP != nil {
		return sc.RecordOutput(ctx, OutputServerIPv4, srv.PublicNet.IPv4.IP.String())
	}
	return nil
}

func (s *serverStage) Check(ctx context.Context, sc *seed.StageContext) (bool, error) {
	in := sc.Plan.Inputs
	fwID, err := firewallID(sc)
	if err != nil {
		return false, err
	}
	c, err := s.a.client(ctx, sc)
	if err != nil {
		return false, err
	}
	n := resolveNames(in)
	srv, err := s.find(ctx, c, in, n)
	if err != nil || srv == nil {
		return false, err
	}
	if srv.Status != hcloud.ServerStatusRunning || srv.PublicNet.IPv4.IP == nil || !firewallAttached(srv, fwID) {
		return false, nil
	}
	return true, s.record(ctx, sc, n, srv)
}

func (s *serverStage) Apply(ctx context.Context, sc *seed.StageContext) error {
	in := sc.Plan.Inputs
	fwID, err := firewallID(sc)
	if err != nil {
		return err
	}
	c, err := s.a.client(ctx, sc)
	if err != nil {
		return err
	}
	n := resolveNames(in)
	srv, err := s.find(ctx, c, in, n)
	if err != nil {
		return err
	}
	if srv == nil {
		if srv, err = s.create(ctx, c, sc, n, fwID); err != nil {
			return err
		}
	} else if err := s.record(ctx, sc, n, srv); err != nil {
		return err
	}

	if srv, err = s.waitRunning(ctx, c, sc, srv); err != nil {
		return err
	}
	if !firewallAttached(srv, fwID) {
		actions, _, err := c.Firewall.ApplyResources(ctx, &hcloud.Firewall{ID: fwID}, []hcloud.FirewallResource{{
			Type: hcloud.FirewallResourceTypeServer, Server: &hcloud.FirewallResourceServer{ID: srv.ID},
		}})
		if err != nil {
			return classify("attach firewall", err, true)
		}
		if err := c.Action.WaitFor(ctx, actions...); err != nil {
			return classify("wait for firewall attach", err, true)
		}
		reloaded, _, err := c.Server.GetByID(ctx, srv.ID)
		if err != nil {
			return classify("reload server", err, false)
		}
		if reloaded == nil {
			return seed.Terminal(fmt.Errorf("server %d disappeared after attaching the firewall", srv.ID))
		}
		srv = reloaded
	}
	return s.record(ctx, sc, n, srv)
}

func (s *serverStage) create(ctx context.Context, c *hcloud.Client, sc *seed.StageContext, n names, fwID int64) (*hcloud.Server, error) {
	in := sc.Plan.Inputs
	opts := hcloud.ServerCreateOpts{
		Name:       n.server,
		ServerType: &hcloud.ServerType{Name: in.Settings[SettingServerType]},
		Image:      &hcloud.Image{Name: in.Settings[SettingImage]},
		Location:   &hcloud.Location{Name: in.Provider.Region},
		Labels:     resourceLabels(in.InstanceID, sc.RunID),
		Firewalls:  []*hcloud.ServerCreateFirewall{{Firewall: hcloud.Firewall{ID: fwID}}},
		PublicNet:  &hcloud.ServerCreatePublicNet{EnableIPv4: true, EnableIPv6: true},
	}
	if v, ok := sc.Output(OutputSSHKeyID); ok {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, seed.Terminal(fmt.Errorf("output %s is not an SSH key ID: %w", OutputSSHKeyID, err))
		}
		opts.SSHKeys = []*hcloud.SSHKey{{ID: id}}
	}
	res, _, err := c.Server.Create(ctx, opts)
	if err != nil {
		return nil, classify("create server", err, true)
	}
	srv := res.Server
	sc.Logger.Info("created hetzner server", "name", n.server, "id", srv.ID)
	// Record before waiting so a crash during the wait still attributes it.
	if err := s.record(ctx, sc, n, srv); err != nil {
		return nil, err
	}
	actions := append([]*hcloud.Action{res.Action}, res.NextActions...)
	if err := c.Action.WaitFor(ctx, actions...); err != nil {
		return nil, classify("wait for server create", err, false)
	}
	return srv, nil
}

// waitRunning powers on an off server and polls until it is running with a
// public IPv4 address.
func (s *serverStage) waitRunning(ctx context.Context, c *hcloud.Client, sc *seed.StageContext, srv *hcloud.Server) (*hcloud.Server, error) {
	deadline := time.Now().Add(s.a.cfg.ServerTimeout)
	powered := false
	for {
		cur, _, err := c.Server.GetByID(ctx, srv.ID)
		if err != nil {
			return nil, classify("poll server", err, false)
		}
		if cur == nil {
			return nil, seed.Terminal(fmt.Errorf("server %d disappeared while waiting for it to run", srv.ID))
		}
		switch {
		case cur.Status == hcloud.ServerStatusRunning && cur.PublicNet.IPv4.IP != nil:
			return cur, nil
		case cur.Status == hcloud.ServerStatusOff && !powered:
			action, _, err := c.Server.Poweron(ctx, cur)
			if err != nil {
				return nil, classify("power on server", err, true)
			}
			if err := c.Action.WaitFor(ctx, action); err != nil {
				return nil, classify("wait for power on", err, false)
			}
			powered = true
			continue
		}
		if time.Now().After(deadline) {
			return nil, seed.Transient(fmt.Errorf("server %d is %q after %s, not running", cur.ID, cur.Status, s.a.cfg.ServerTimeout))
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for server: %w", ctx.Err())
		case <-time.After(s.a.cfg.PollInterval):
		}
	}
}
