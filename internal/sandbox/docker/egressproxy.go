package docker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/domain"
)

const (
	proxyMemory = 256 << 20
	proxyPIDs   = 256
)

// egressProxyName is this instance's managed proxy container name.
func (m *Manager) egressProxyName() string {
	return "munibot-" + m.opts.Instance + "-egress-proxy"
}

// ensureEgressProxy makes sure this instance's egress proxy is running with
// the current configuration, (re)creating it when it is missing, stopped, or
// was created from a different image or configuration. The proxy is the
// sandboxes' only route out: it joins the internal egress network under the
// ProxyURL host name and the outbound network for upstream access. It is not
// labeled as a sandbox, so reconciliation never lists or removes it.
func (m *Manager) ensureEgressProxy(ctx context.Context) error {
	m.proxyMu.Lock()
	defer m.proxyMu.Unlock()
	e := m.opts.Egress
	img, err := m.engine.ImageInspect(ctx, e.ProxyImage)
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return fmt.Errorf("egress proxy image %q is not present; build it with "+
				"\"docker build -f deploy/egress-proxy/Dockerfile -t %s .\": %w", e.ProxyImage, e.ProxyImage, domain.ErrFailedPrecondition)
		}
		return engineErr("inspect egress proxy image", err)
	}
	u, err := url.Parse(e.ProxyURL)
	if err != nil {
		return fmt.Errorf("egress proxy URL: %w", domain.ErrInvalid)
	}
	alias := u.Hostname()
	args := []string{"--listen", ":" + u.Port(), "--allow", strings.Join(e.AllowedHosts, ",")}
	if e.AllowPrivateDestinations {
		args = append(args, "--allow-private")
	}
	sum := sha256.Sum256([]byte(strings.Join(append([]string{img.ID, e.Network, e.OutboundNetwork, alias}, args...), "\x00")))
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
			return fmt.Errorf("container %q exists but is not this instance's egress proxy: %w", name, domain.ErrFailedPrecondition)
		}
		if labels[LabelEgressConfig] == hash && res.Container.State != nil && res.Container.State.Running {
			return nil
		}
		if _, err := m.engine.ContainerRemove(ctx, res.Container.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return engineErr("remove stale egress proxy", err)
		}
	case !cerrdefs.IsNotFound(err):
		return engineErr("inspect egress proxy", err)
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
		return engineErr("create egress proxy", err)
	}
	// Joined after create: Docker refuses to create a container on the
	// default bridge and a user-defined network at once.
	_, err = m.engine.NetworkConnect(ctx, e.Network, client.NetworkConnectOptions{
		Container: created.ID, EndpointConfig: &network.EndpointSettings{Aliases: []string{alias}},
	})
	if err != nil {
		err = engineErr("connect egress proxy to the egress network", err)
	} else if _, startErr := m.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); startErr != nil {
		err = engineErr("start egress proxy", startErr)
	}
	if err != nil {
		_, _ = m.engine.ContainerRemove(context.WithoutCancel(ctx), created.ID, client.ContainerRemoveOptions{Force: true})
		return err
	}
	m.opts.Logger.Info("egress proxy started", "container", created.ID, "network", e.Network,
		"alias", alias, "allowed_hosts", e.AllowedHosts)
	return nil
}
