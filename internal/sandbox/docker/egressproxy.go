package docker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/domain"
)

const (
	proxyMemory = 256 << 20
	proxyPIDs   = 256
	// proxyBinary is the proxy image's entrypoint, also used for probes.
	proxyBinary = "/egress-proxy"
	// orphanNetworkAge is how old an egress network with no sandbox must be
	// before it is pruned, so networks being set up are never touched.
	orphanNetworkAge = 5 * time.Minute
)

var (
	// probeTimeout bounds the readiness probe; a variable for tests.
	probeTimeout = 15 * time.Second
	probePoll    = 100 * time.Millisecond
	// attachAttempts and attachBackoff bound retries of proxy attachment.
	attachAttempts = 3
	attachBackoff  = 200 * time.Millisecond
)

// egressProxyName is this instance's managed proxy container name.
func (m *Manager) egressProxyName() string {
	return "munibot-" + m.opts.Instance + "-egress-proxy"
}

func (m *Manager) proxyAlias() (alias, port string) {
	u, _ := url.Parse(m.opts.Egress.ProxyURL) // validated by NewManager
	return u.Hostname(), u.Port()
}

func proxyImageMissing(image string) error {
	return fmt.Errorf("egress proxy image %q is not present; build it with "+
		"\"docker build -f deploy/egress-proxy/Dockerfile -t %s .\": %w", image, image, domain.ErrFailedPrecondition)
}

// CheckEgress verifies that allowlist sandboxes can be served: the proxy
// image is present and the outbound network exists, and an existing proxy
// container is brought up to the configured policy (see
// reconcileExistingProxy). It is a no-op when egress is not configured. Call
// it at startup to fail fast.
func (m *Manager) CheckEgress(ctx context.Context) error {
	e := m.opts.Egress
	if e.Network == "" {
		return nil
	}
	err := m.checkEgress(ctx)
	if err != nil {
		// The policy could not be validated or applied: fail closed rather
		// than leave surviving sandboxes on a possibly stale proxy.
		if rerr := m.removeOwnedProxy(ctx); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}
	return err
}

func (m *Manager) checkEgress(ctx context.Context) error {
	e := m.opts.Egress
	if _, err := m.engine.ImageInspect(ctx, e.ProxyImage); err != nil {
		if cerrdefs.IsNotFound(err) {
			return proxyImageMissing(e.ProxyImage)
		}
		return engineErr("inspect egress proxy image", err)
	}
	if _, err := m.proxyDeny(ctx); err != nil {
		return err
	}
	return m.reconcileExistingProxy(ctx)
}

// removeOwnedProxy force-removes this instance's proxy, if it has one, with a
// bounded context that survives cancellation of ctx. If Docker rejects the
// removal it stops the proxy and, failing that, disconnects it from every
// sandbox network. It returns an error unless the proxy no longer serves
// sandboxes.
func (m *Manager) removeOwnedProxy(ctx context.Context) error {
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	if err := m.lockProxy(cctx); err != nil {
		return err
	}
	defer m.unlockProxy()
	res, err := m.engine.ContainerInspect(cctx, m.egressProxyName(), client.ContainerInspectOptions{})
	if err != nil || res.Container.Config == nil || res.Container.Config.Labels[LabelEgressProxy] != m.opts.Instance {
		return nil
	}
	id := res.Container.ID
	_, rmErr := m.engine.ContainerRemove(cctx, id, client.ContainerRemoveOptions{Force: true})
	if rmErr == nil || cerrdefs.IsNotFound(rmErr) {
		m.opts.Logger.Warn("removed egress proxy whose policy could not be applied")
		return nil
	}
	m.opts.Logger.Warn("remove egress proxy", "error", rmErr)
	// A fresh context: the removal attempt may have used up cctx.
	fctx, fcancel := cleanupContext(ctx)
	defer fcancel()
	_, stopErr := m.engine.ContainerStop(fctx, id, client.ContainerStopOptions{})
	if stopErr == nil || cerrdefs.IsNotModified(stopErr) {
		return nil
	}
	m.opts.Logger.Warn("stop egress proxy", "error", stopErr)
	nets, listErr := m.egressNetworks(fctx)
	if listErr != nil {
		return fmt.Errorf("fail closed: stale egress proxy could not be removed or stopped, and its networks could not be listed: %w",
			errors.Join(rmErr, stopErr, listErr))
	}
	errs := []error{rmErr, stopErr}
	for _, n := range nets {
		if _, err := m.engine.NetworkDisconnect(fctx, n.Name, client.NetworkDisconnectOptions{Container: id, Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	if len(errs) > 2 {
		return fmt.Errorf("fail closed: stale egress proxy could not be removed, stopped, or detached: %w", errors.Join(errs...))
	}
	return nil
}

// reconcileExistingProxy replaces this instance's proxy when it is stopped or
// its policy hash no longer matches the configuration, then reattaches the
// replacement to the live sandbox networks. A current proxy is left alone
// (create-time reconciliation repairs its attachments) and a missing proxy is
// left for the next allowlist sandbox.
func (m *Manager) reconcileExistingProxy(ctx context.Context) error {
	if err := m.lockProxy(ctx); err != nil {
		return err
	}
	defer m.unlockProxy()
	before, err := m.engine.ContainerInspect(ctx, m.egressProxyName(), client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		return engineErr("inspect egress proxy", err)
	}
	proxyID, _, err := m.ensureEgressProxyLocked(ctx)
	if err != nil {
		return err
	}
	if proxyID != before.Container.ID {
		m.reconcileProxyLocked(ctx, proxyID, "")
	}
	return nil
}

// interfaceAddrs returns the addresses of this host's network interfaces.
func interfaceAddrs() ([]netip.Addr, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr())
		}
	}
	return out, nil
}

// proxyDeny returns the addresses the proxy must refuse beyond its built-in
// policy: the outbound network's gateways, which are the Docker host's own
// addresses on it, and the host's interface addresses (MuniBot runs on the
// Docker host). Loopback and link-local addresses are refused anyway.
func (m *Manager) proxyDeny(ctx context.Context) ([]string, error) {
	n := m.opts.Egress.OutboundNetwork
	res, err := m.engine.NetworkInspect(ctx, n, client.NetworkInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil, fmt.Errorf("egress outbound network %q does not exist: %w", n, domain.ErrFailedPrecondition)
		}
		return nil, engineErr("inspect egress outbound network", err)
	}
	if res.Network.Internal {
		return nil, fmt.Errorf("egress outbound network %q is internal and has no route out: %w", n, domain.ErrFailedPrecondition)
	}
	var deny []string
	for _, c := range res.Network.IPAM.Config {
		if c.Gateway.IsValid() {
			deny = append(deny, c.Gateway.Unmap().String())
		}
	}
	host, err := m.hostAddrs()
	if err != nil {
		return nil, fmt.Errorf("list host addresses for the egress proxy: %w", errors.Join(err, domain.ErrUnavailable))
	}
	for _, a := range host {
		a = a.Unmap().WithZone("")
		if a.IsValid() && !a.IsLoopback() && !a.IsLinkLocalUnicast() && !a.IsUnspecified() {
			deny = append(deny, a.String())
		}
	}
	for _, c := range m.opts.Egress.DenyCIDRs {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return nil, fmt.Errorf("egress deny CIDR %q: %w", c, domain.ErrInvalid)
		}
		deny = append(deny, p.Masked().String())
	}
	slices.Sort(deny)
	return slices.Compact(deny), nil
}

// prepareEgressNetwork creates netName as a private internal network for one
// allowlist sandbox, makes sure the proxy runs and is attached to it under
// the proxy alias, and waits until the proxy accepts connections from that
// network. On error, nothing is left behind.
func (m *Manager) prepareEgressNetwork(ctx context.Context, netName string) (err error) {
	if err := m.lockProxy(ctx); err != nil {
		return err
	}
	defer m.unlockProxy()
	m.pruneEgressNetworks(ctx)

	ipv6 := false
	_, err = m.engine.NetworkCreate(ctx, netName, client.NetworkCreateOptions{
		Driver:     "bridge",
		Internal:   true,
		EnableIPv6: &ipv6,
		Options: map[string]string{
			// No address on the host side of the bridge: nothing on the
			// host is reachable from the sandbox.
			"com.docker.network.bridge.inhibit_ipv4": "true",
		},
		Labels: map[string]string{LabelEgressNetwork: m.opts.Instance},
	})
	if err != nil {
		return engineErr("create sandbox egress network", err)
	}
	defer func() {
		if err != nil {
			cctx, cancel := cleanupContext(ctx)
			defer cancel()
			m.releaseEgressNetworkLocked(cctx, netName)
		}
	}()
	proxyID, img, err := m.ensureEgressProxyLocked(ctx)
	if err != nil {
		return err
	}
	m.reconcileProxyLocked(ctx, proxyID, netName)
	if err := m.attachProxy(ctx, proxyID, netName); err != nil {
		return err
	}
	if err := m.verifyEgressNetwork(ctx, proxyID, netName); err != nil {
		return err
	}
	return m.probeEgress(ctx, img, netName)
}

// releaseEgressNetwork detaches the proxy from netName and removes it.
// If ctx ends first, the network is left for pruning.
func (m *Manager) releaseEgressNetwork(ctx context.Context, netName string) {
	if err := m.lockProxy(ctx); err != nil {
		m.opts.Logger.Warn("release sandbox egress network", "network", netName, "error", err)
		return
	}
	defer m.unlockProxy()
	m.releaseEgressNetworkLocked(ctx, netName)
}

func (m *Manager) releaseEgressNetworkLocked(ctx context.Context, netName string) {
	if _, err := m.engine.NetworkDisconnect(ctx, netName, client.NetworkDisconnectOptions{
		Container: m.egressProxyName(), Force: true,
	}); err != nil && !cerrdefs.IsNotFound(err) {
		m.opts.Logger.Debug("detach egress proxy", "network", netName, "error", err)
	}
	if _, err := m.engine.NetworkRemove(ctx, netName, client.NetworkRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
		m.opts.Logger.Warn("remove sandbox egress network", "network", netName, "error", err)
	}
}

// egressNetworks lists this instance's per-sandbox egress networks.
func (m *Manager) egressNetworks(ctx context.Context) ([]network.Summary, error) {
	res, err := m.engine.NetworkList(ctx, client.NetworkListOptions{
		Filters: make(client.Filters).Add("label", LabelEgressNetwork+"="+m.opts.Instance),
	})
	if err != nil {
		return nil, engineErr("list sandbox egress networks", err)
	}
	return res.Items, nil
}

// pruneEgressNetworks removes egress networks left without a sandbox, for
// example after a crash between creating a network and its sandbox.
func (m *Manager) pruneEgressNetworks(ctx context.Context) {
	_ = m.removeStaleProbes(ctx) // they would keep their networks in use
	nets, err := m.egressNetworks(ctx)
	if err != nil {
		m.opts.Logger.Warn("list egress networks for pruning", "error", err)
		return
	}
	proxy := m.egressProxyName()
	for _, n := range nets {
		if time.Since(n.Created) < orphanNetworkAge {
			continue
		}
		res, err := m.engine.NetworkInspect(ctx, n.ID, client.NetworkInspectOptions{})
		if err != nil {
			continue
		}
		inUse := false
		for _, ep := range res.Network.Containers {
			if ep.Name != proxy {
				inUse = true
			}
		}
		if !inUse {
			m.opts.Logger.Info("pruning orphaned egress network", "network", n.Name)
			m.releaseEgressNetworkLocked(ctx, n.Name)
		}
	}
}

// attachProxy connects the proxy to netName under the proxy alias, retrying
// transient failures. Already being attached is success.
func (m *Manager) attachProxy(ctx context.Context, proxyID, netName string) error {
	alias, _ := m.proxyAlias()
	var err error
	for attempt := range attachAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return engineErr("connect egress proxy to the sandbox network", errors.Join(err, ctx.Err()))
			case <-time.After(time.Duration(attempt) * attachBackoff):
			}
		}
		_, err = m.engine.NetworkConnect(ctx, netName, client.NetworkConnectOptions{
			Container: proxyID, EndpointConfig: &network.EndpointSettings{Aliases: []string{alias}},
		})
		if err == nil || cerrdefs.IsConflict(err) || cerrdefs.IsPermissionDenied(err) {
			return nil
		}
		if cerrdefs.IsNotFound(err) {
			break
		}
	}
	return engineErr("connect egress proxy to the sandbox network", err)
}

// verifyEgressNetwork checks that netName is internal with only the proxy
// attached, and that the proxy is running on both it (under the alias) and
// the outbound network.
func (m *Manager) verifyEgressNetwork(ctx context.Context, proxyID, netName string) error {
	nres, err := m.engine.NetworkInspect(ctx, netName, client.NetworkInspectOptions{})
	if err != nil {
		return engineErr("inspect sandbox egress network", err)
	}
	if !nres.Network.Internal || nres.Network.EnableIPv6 {
		return fmt.Errorf("sandbox egress network %q is not internal IPv4-only: %w", netName, domain.ErrFailedPrecondition)
	}
	for id := range nres.Network.Containers {
		if id != proxyID {
			return fmt.Errorf("sandbox egress network %q has unexpected endpoints: %w", netName, domain.ErrFailedPrecondition)
		}
	}
	cres, err := m.engine.ContainerInspect(ctx, proxyID, client.ContainerInspectOptions{})
	if err != nil {
		return engineErr("inspect egress proxy", err)
	}
	c := cres.Container
	if c.State == nil || !c.State.Running || c.NetworkSettings == nil {
		return fmt.Errorf("egress proxy is not running: %w", domain.ErrUnavailable)
	}
	alias, _ := m.proxyAlias()
	ep := c.NetworkSettings.Networks[netName]
	if ep == nil || !ep.IPAddress.IsValid() || !(slices.Contains(ep.Aliases, alias) || slices.Contains(ep.DNSNames, alias)) {
		return fmt.Errorf("egress proxy is not reachable as %q on %q: %w", alias, netName, domain.ErrUnavailable)
	}
	if out := c.NetworkSettings.Networks[m.opts.Egress.OutboundNetwork]; out == nil || !out.IPAddress.IsValid() {
		return fmt.Errorf("egress proxy is not attached to outbound network %q: %w", m.opts.Egress.OutboundNetwork, domain.ErrUnavailable)
	}
	return nil
}

// probeEgress runs a short-lived probe on netName, configured like a
// sandbox, that must resolve the proxy alias and connect to its port.
func (m *Manager) probeEgress(ctx context.Context, img, netName string) error {
	alias, port := m.proxyAlias()
	init := false
	created, err := m.engine.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: netName + "-probe",
		Config: &container.Config{
			Image:  img,
			Cmd:    []string{"--probe", alias + ":" + port, "--probe-timeout", probeTimeout.String()},
			User:   "65534:65534",
			Labels: map[string]string{LabelEgressProbe: m.opts.Instance},
		},
		HostConfig: &container.HostConfig{
			NetworkMode:    container.NetworkMode(netName),
			DNS:            []netip.Addr{netip.MustParseAddr("127.0.0.1")},
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			ReadonlyRootfs: true,
			Init:           &init,
		},
	})
	if err != nil {
		return engineErr("create egress probe", err)
	}
	defer func() {
		cctx, cancel := cleanupContext(ctx)
		defer cancel()
		_, _ = m.engine.ContainerRemove(cctx, created.ID, client.ContainerRemoveOptions{Force: true})
	}()
	if _, err := m.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return engineErr("start egress probe", err)
	}
	wctx, cancel := context.WithTimeout(ctx, probeTimeout+5*time.Second)
	defer cancel()
	for {
		res, err := m.engine.ContainerInspect(wctx, created.ID, client.ContainerInspectOptions{})
		if err != nil {
			return engineErr("inspect egress probe", err)
		}
		if st := res.Container.State; st != nil && !st.Running && st.Status != container.StateCreated {
			if st.ExitCode != 0 {
				return fmt.Errorf("egress proxy did not accept connections from the sandbox network (probe exit %d): %w", st.ExitCode, domain.ErrUnavailable)
			}
			return nil
		}
		select {
		case <-wctx.Done():
			return fmt.Errorf("wait for egress probe: %w", errors.Join(wctx.Err(), domain.ErrUnavailable))
		case <-time.After(probePoll):
		}
	}
}

// ensureEgressProxyLocked makes sure this instance's egress proxy is
// running with the current configuration, (re)creating it when it is
// missing, stopped, or was created from a different image or configuration.
// It is on the outbound network for
// upstream access, refuses the host's addresses, and is not labeled as a
// sandbox, so reconciliation never lists or removes it. It returns the proxy
// container and image IDs. Callers hold proxyMu.
func (m *Manager) ensureEgressProxyLocked(ctx context.Context) (string, string, error) {
	e := m.opts.Egress
	img, err := m.engine.ImageInspect(ctx, e.ProxyImage)
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return "", "", proxyImageMissing(e.ProxyImage)
		}
		return "", "", engineErr("inspect egress proxy image", err)
	}
	deny, err := m.proxyDeny(ctx)
	if err != nil {
		return "", "", err
	}
	alias, port := m.proxyAlias()
	args := []string{"--listen", ":" + port, "--allow", strings.Join(e.AllowedHosts, ",")}
	if len(deny) > 0 {
		args = append(args, "--deny", strings.Join(deny, ","))
	}
	if e.AllowPrivateDestinations {
		args = append(args, "--allow-private")
	}
	sum := sha256.Sum256([]byte(strings.Join(append([]string{img.ID, e.OutboundNetwork, alias}, args...), "\x00")))
	hash := hex.EncodeToString(sum[:])
	name := m.egressProxyName()

	res, err := m.engine.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	switch {
	case err == nil:
		var labels map[string]string
		if res.Container.Config != nil {
			labels = res.Container.Config.Labels
		}
		if labels[LabelEgressProxy] != m.opts.Instance {
			return "", "", fmt.Errorf("container %q exists but is not this instance's egress proxy: %w", name, domain.ErrFailedPrecondition)
		}
		if labels[LabelEgressConfig] == hash && res.Container.State != nil && res.Container.State.Running {
			return res.Container.ID, img.ID, nil
		}
		// Bounded but not tied to ctx, so cancellation cannot leave the
		// stale proxy running and attached.
		cctx, cancel := cleanupContext(ctx)
		defer cancel()
		if _, err := m.engine.ContainerRemove(cctx, res.Container.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return "", "", engineErr("remove stale egress proxy", err)
		}
	case !cerrdefs.IsNotFound(err):
		return "", "", engineErr("inspect egress proxy", err)
	}

	memory, pids, restart := int64(proxyMemory), int64(proxyPIDs), container.RestartPolicy{Name: container.RestartPolicyUnlessStopped}
	created, err := m.engine.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: name,
		Config: &container.Config{
			Image:  img.ID,
			Cmd:    args,
			User:   "65534:65534",
			Labels: map[string]string{LabelEgressProxy: m.opts.Instance, LabelEgressConfig: hash},
		},
		HostConfig: &container.HostConfig{
			NetworkMode:    container.NetworkMode(e.OutboundNetwork),
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			ReadonlyRootfs: true,
			IpcMode:        container.IPCModePrivate,
			RestartPolicy:  restart,
			Resources: container.Resources{
				NanoCPUs:   1e9,
				Memory:     memory,
				MemorySwap: memory,
				PidsLimit:  &pids,
			},
		},
	})
	if err != nil {
		return "", "", engineErr("create egress proxy", err)
	}
	if _, err := m.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		cctx, cancel := cleanupContext(ctx)
		_, _ = m.engine.ContainerRemove(cctx, created.ID, client.ContainerRemoveOptions{Force: true})
		cancel()
		return "", "", engineErr("start egress proxy", err)
	}
	m.opts.Logger.Info("egress proxy started", "container", created.ID, "alias", alias,
		"allowed_hosts", e.AllowedHosts, "denied_addresses", deny)
	return created.ID, img.ID, nil
}

// reconcileProxyLocked attaches the proxy to every existing sandbox egress
// network it is missing from, such as after the proxy was replaced or an
// earlier attachment failed, so running sandboxes regain egress. It runs on
// every allowlist create, which retries failures; skip is the network being
// prepared, whose attachment the caller verifies. Callers hold proxyMu.
func (m *Manager) reconcileProxyLocked(ctx context.Context, proxyID, skip string) {
	nets, err := m.egressNetworks(ctx)
	if err != nil {
		m.opts.Logger.Warn("list egress networks to reattach the proxy", "error", err)
		return
	}
	res, err := m.engine.ContainerInspect(ctx, proxyID, client.ContainerInspectOptions{})
	if err != nil {
		m.opts.Logger.Warn("inspect egress proxy to reattach it", "error", err)
		return
	}
	var attached map[string]*network.EndpointSettings
	if res.Container.NetworkSettings != nil {
		attached = res.Container.NetworkSettings.Networks
	}
	for _, n := range nets {
		if n.Name == skip || attached[n.Name] != nil {
			continue
		}
		if err := m.attachProxy(ctx, proxyID, n.Name); err != nil {
			m.opts.Logger.Warn("reattach egress proxy", "network", n.Name, "error", err)
		} else {
			m.opts.Logger.Info("reattached egress proxy", "network", n.Name)
		}
	}
}
