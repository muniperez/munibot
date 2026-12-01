package hetzner

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"

	"github.com/muniperez/munibot/internal/seed"
)

// serverStage creates the server, attached to the planned firewall and SSH
// key, and waits until it is running. It sends only caller-supplied, secret-free user-data and never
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
				"user_data":   userDataDigest(s.a.cfg.UserData),
			},
			Risk: "an existing server with this name is never replaced; a name conflict blocks the run",
		}},
		Outputs:      []string{OutputServerID, OutputServerIPv4},
		Compensation: "Retained on failure; the server and any attached data are never deleted implicitly.",
		Checks:       s.a.validateInputs(in),
		Assumptions:  []string{"user-data, when given, must be secret-free; host configuration happens in later stages"},
	}
	if in.Settings[SettingSSHPublicKey] != "" {
		sp.Resources[0].Desired["ssh_key"] = n.sshKey
	}
	return sp, nil
}

func (s *serverStage) find(ctx context.Context, c *hcloud.Client, in seed.Inputs, n names, fwID int64) (*hcloud.Server, error) {
	srv, _, err := c.Server.GetByName(ctx, n.server)
	if err != nil {
		return nil, classify("look up server", err, false)
	}
	if srv == nil {
		return nil, nil
	}
	if !isOwned(srv.Labels, in.InstanceID) {
		return nil, conflict("server", n.server)
	}
	if err := validateServer(srv, in, n, fwID); err != nil {
		return nil, err
	}
	return srv, nil
}

// validateServer blocks when a reused server differs from the plan or has
// unplanned firewalls attached (Hetzner unions the allow rules of all
// attached firewalls, so an extra one could open inbound ports). The adapter
// never replaces or reconfigures such a server.
func validateServer(srv *hcloud.Server, in seed.Inputs, n names, fwID int64) error {
	var diffs []string
	if srv.ServerType == nil || srv.ServerType.Name != in.Settings[SettingServerType] {
		diffs = append(diffs, "server_type")
	}
	if srv.Location == nil || srv.Location.Name != in.Provider.Region {
		diffs = append(diffs, "location")
	}
	if srv.Image != nil && srv.Image.Name != "" && srv.Image.Name != in.Settings[SettingImage] {
		diffs = append(diffs, "image")
	}
	if len(diffs) > 0 {
		return seed.NeedsOperator(fmt.Errorf("existing hetzner server %q does not match the plan (%s); MuniBot never replaces servers, so change the plan or remove the server", n.server, strings.Join(diffs, ", ")))
	}
	for _, f := range srv.PublicNet.Firewalls {
		if f != nil && f.Firewall.ID != fwID {
			return seed.NeedsOperator(fmt.Errorf("hetzner server %q has unplanned firewall %d attached; detach it so the planned inbound rules are the only ones in effect", n.server, f.Firewall.ID))
		}
	}
	return nil
}

func firewallAttached(srv *hcloud.Server, firewallID int64) bool {
	for _, f := range srv.PublicNet.Firewalls {
		if f != nil && f.Firewall.ID == firewallID {
			return true
		}
	}
	return false
}

func firewallApplied(srv *hcloud.Server, firewallID int64) bool {
	for _, f := range srv.PublicNet.Firewalls {
		if f != nil && f.Firewall.ID == firewallID && f.Status == hcloud.FirewallStatusApplied {
			return true
		}
	}
	return false
}

func userDataDigest(b []byte) string {
	if len(b) == 0 {
		return "none"
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(b))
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
	srv, err := s.find(ctx, c, in, n, fwID)
	if err != nil || srv == nil {
		return false, err
	}
	if srv.Status != hcloud.ServerStatusRunning || srv.PublicNet.IPv4.IP == nil || !firewallApplied(srv, fwID) {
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
	srv, err := s.find(ctx, c, in, n, fwID)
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

	// Attach and verify the firewall before an existing stopped server is
	// powered on.
	if !firewallAttached(srv, fwID) {
		if err := s.attachFirewall(ctx, c, srv, fwID); err != nil {
			return err
		}
		reloaded, _, err := c.Server.GetByID(ctx, srv.ID)
		if err != nil {
			return classify("reload server", err, false)
		}
		if reloaded == nil || !firewallAttached(reloaded, fwID) {
			return seed.Transient(fmt.Errorf("firewall %d is not attached to server %d yet", fwID, srv.ID))
		}
		srv = reloaded
	}
	if srv, err = s.waitReady(ctx, c, srv, fwID); err != nil {
		return err
	}
	return s.record(ctx, sc, n, srv)
}

func (s *serverStage) attachFirewall(ctx context.Context, c *hcloud.Client, srv *hcloud.Server, fwID int64) error {
	actions, _, err := c.Firewall.ApplyResources(ctx, &hcloud.Firewall{ID: fwID}, []hcloud.FirewallResource{{
		Type: hcloud.FirewallResourceTypeServer, Server: &hcloud.FirewallResourceServer{ID: srv.ID},
	}})
	if err != nil {
		return classify("attach firewall", err, true)
	}
	return s.a.waitActions(ctx, c, "attach firewall", actions...)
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
		UserData:   string(s.a.cfg.UserData),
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
	if err := s.a.waitActions(ctx, c, "server create", actions...); err != nil {
		return nil, err
	}
	return srv, nil
}

// waitReady powers on a stopped server and polls until it is running with a
// public IPv4 address and the planned firewall reports applied. The whole
// wait is bounded by ServerTimeout.
func (s *serverStage) waitReady(ctx context.Context, c *hcloud.Client, srv *hcloud.Server, fwID int64) (*hcloud.Server, error) {
	wctx, cancel := context.WithTimeout(ctx, s.a.cfg.ServerTimeout)
	defer cancel()
	timedOut := func(cur *hcloud.Server) error {
		status := "unknown"
		if cur != nil {
			status = string(cur.Status)
		}
		return seed.Transient(fmt.Errorf("server %d not ready (status %q) within %s", srv.ID, status, s.a.cfg.ServerTimeout))
	}
	powered := false
	var cur *hcloud.Server
	for {
		var err error
		cur, _, err = c.Server.GetByID(wctx, srv.ID)
		if err != nil {
			if ctx.Err() == nil && wctx.Err() != nil {
				return nil, timedOut(cur)
			}
			return nil, classify("poll server", err, false)
		}
		if cur == nil {
			return nil, seed.Terminal(fmt.Errorf("server %d disappeared while waiting for it to run", srv.ID))
		}
		if cur.Status == hcloud.ServerStatusRunning && cur.PublicNet.IPv4.IP != nil && firewallApplied(cur, fwID) {
			return cur, nil
		}
		if cur.Status == hcloud.ServerStatusOff && !powered {
			action, _, err := c.Server.Poweron(wctx, cur)
			if err != nil {
				return nil, classify("power on server", err, true)
			}
			if err := s.a.waitActions(wctx, c, "power on", action); err != nil {
				return nil, err
			}
			powered = true
			continue
		}
		select {
		case <-wctx.Done():
			if ctx.Err() != nil {
				return nil, fmt.Errorf("wait for server: %w", ctx.Err())
			}
			return nil, timedOut(cur)
		case <-time.After(s.a.cfg.PollInterval):
		}
	}
}
