package docker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// ContainerList lists the fake's containers matching every "label=k=v"
// filter.
func (e *netEngine) ContainerList(_ context.Context, o client.ContainerListOptions) (client.ContainerListResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out client.ContainerListResult
next:
	for name, c := range e.containers {
		for f := range o.Filters["label"] {
			k, v, _ := strings.Cut(f, "=")
			if got, ok := c.Config.Labels[k]; !ok || got != v {
				continue next
			}
		}
		out.Items = append(out.Items, container.Summary{ID: c.ID, Names: []string{"/" + name}, Labels: c.Config.Labels})
	}
	return out, nil
}

func TestReclaimLeftoversRemovesStaleProbesAndTheirNetworks(t *testing.T) {
	e := newNetEngine()
	m := newTestManager(t, e, Options{Instance: "i1", Egress: testEgress})
	ctx := context.Background()
	for _, n := range []string{"probed", "fresh"} {
		_, _ = e.NetworkCreate(ctx, n, client.NetworkCreateOptions{Labels: map[string]string{LabelEgressNetwork: "i1"}})
	}
	e.networks["probed"].Created = time.Now().Add(-time.Hour)
	probe := func(name, inst, netName string) {
		_, _ = e.ContainerCreate(ctx, client.ContainerCreateOptions{
			Name:       name,
			Config:     &container.Config{Labels: map[string]string{LabelEgressProbe: inst}},
			HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(netName)},
		})
	}
	probe("probed-probe", "i1", "probed") // left by a crash; pins its network
	probe("other-probe", "i2", "")

	m.proxyMu.Lock()
	if err := m.ReclaimLeftovers(ctx); err != nil || e.containers["probed-probe"] == nil {
		t.Fatalf("reclaimed while egress was being prepared: %v", err)
	}
	m.proxyMu.Unlock()

	if err := m.ReclaimLeftovers(ctx); err != nil {
		t.Fatal(err)
	}
	if e.containers["probed-probe"] != nil || e.containers["other-probe"] == nil {
		t.Fatalf("probes after reclaim: %v", e.containers)
	}
	if e.networks["probed"] != nil || e.networks["fresh"] == nil {
		t.Fatal("want the stale probe's network pruned and the fresh one kept")
	}
}
