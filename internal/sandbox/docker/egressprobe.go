package docker

import (
	"context"
	"errors"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// removeStaleProbes force-removes this instance's egress readiness probes.
// Probes run only while proxyMu is held, so any probe a caller holding
// proxyMu sees was left by a crash or a failed removal; until removed it
// keeps its per-sandbox egress network in use.
func (m *Manager) removeStaleProbes(ctx context.Context) error {
	res, err := m.engine.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: make(client.Filters).Add("label", LabelEgressProbe+"="+m.opts.Instance),
	})
	if err != nil {
		return engineErr("list stale egress probes", err)
	}
	var errs []error
	for _, c := range res.Items {
		if c.Labels[LabelEgressProbe] != m.opts.Instance {
			continue
		}
		if _, err := m.engine.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			errs = append(errs, engineErr("remove stale egress probe", err))
			continue
		}
		m.opts.Logger.Info("removed stale egress probe", "container", c.ID)
	}
	if err := errors.Join(errs...); err != nil {
		m.opts.Logger.Warn("remove stale egress probes", "error", err)
		return err
	}
	return nil
}

// ReclaimLeftovers removes unattributed egress leftovers of this instance:
// stale readiness probes, then per-sandbox egress networks left without a
// sandbox. Recovery calls it on each pass. It is a no-op without egress or
// while a sandbox's egress is being prepared, which prunes on its own.
func (m *Manager) ReclaimLeftovers(ctx context.Context) error {
	if m.opts.Egress.Network == "" || !m.proxyMu.TryLock() {
		return nil
	}
	defer m.proxyMu.Unlock()
	err := m.removeStaleProbes(ctx)
	m.pruneEgressNetworks(ctx)
	return err
}
