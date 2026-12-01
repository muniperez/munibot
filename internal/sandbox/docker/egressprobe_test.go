package docker

import (
	"context"
	"errors"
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

	if !m.tryLockProxy() {
		t.Fatal("lock")
	}
	if err := m.ReclaimLeftovers(ctx); err != nil || e.containers["probed-probe"] == nil {
		t.Fatalf("reclaimed while egress was being prepared: %v", err)
	}
	m.unlockProxy()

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

// stalledNetEngine stalls NetworkCreate, ignoring cancellation, until
// release is closed.
type stalledNetEngine struct {
	*netEngine
	entered chan struct{}
	release chan struct{}
}

func (e *stalledNetEngine) NetworkCreate(ctx context.Context, n string, o client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	select {
	case e.entered <- struct{}{}:
	default:
	}
	<-e.release
	return e.netEngine.NetworkCreate(ctx, n, o)
}

func TestStalledEgressCallDoesNotBlockOtherCallersBeyondTheirContext(t *testing.T) {
	root := realDir(t)
	e := &stalledNetEngine{netEngine: newNetEngine(), entered: make(chan struct{}, 1), release: make(chan struct{})}
	m := newTestManager(t, e, Options{Instance: "i1", WorktreeRoot: root, Egress: testEgress})
	first := make(chan error, 1)
	go func() {
		_, err := m.CreateSandbox(context.Background(), allowlistSpec(t, root))
		first <- err
	}()
	<-e.entered // the first caller holds the proxy lock in a stalled call

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := m.CreateSandbox(ctx, allowlistSpec(t, root))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second caller err = %v", err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("second caller waited %v past its context", waited)
	}
	// Releasing a network also gives up with the caller's context.
	rctx, rcancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer rcancel()
	m.releaseEgressNetwork(rctx, "other")

	close(e.release)
	if err := <-first; err != nil {
		t.Fatalf("first caller: %v", err)
	}
}
