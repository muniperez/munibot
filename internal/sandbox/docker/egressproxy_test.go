package docker

import (
	"context"
	"errors"
	"slices"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/domain"
)

// proxyEngine fakes the engine calls made by ensureEgressProxy, keeping the
// single proxy container it created.
type proxyEngine struct {
	Engine
	imageMissing bool
	existing     *container.InspectResponse
	creates      []client.ContainerCreateOptions
	connects     []client.NetworkConnectOptions
	connectNet   string
	removed      int
}

func (e *proxyEngine) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	if e.imageMissing {
		return client.ImageInspectResult{}, cerrdefs.ErrNotFound
	}
	return client.ImageInspectResult{InspectResponse: image.InspectResponse{ID: "sha256:proxyimg"}}, nil
}

func (e *proxyEngine) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if e.existing == nil {
		return client.ContainerInspectResult{}, cerrdefs.ErrNotFound
	}
	return client.ContainerInspectResult{Container: *e.existing}, nil
}

func (e *proxyEngine) ContainerCreate(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	e.creates = append(e.creates, o)
	e.existing = &container.InspectResponse{ID: "p", Config: o.Config, State: &container.State{Running: true}}
	return client.ContainerCreateResult{ID: "p"}, nil
}

func (e *proxyEngine) NetworkConnect(_ context.Context, n string, o client.NetworkConnectOptions) (client.NetworkConnectResult, error) {
	e.connectNet = n
	e.connects = append(e.connects, o)
	return client.NetworkConnectResult{}, nil
}

func (e *proxyEngine) ContainerStart(context.Context, string, client.ContainerStartOptions) (client.ContainerStartResult, error) {
	return client.ContainerStartResult{}, nil
}

func (e *proxyEngine) ContainerRemove(context.Context, string, client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	e.removed++
	e.existing = nil
	return client.ContainerRemoveResult{}, nil
}

func TestEnsureEgressProxy(t *testing.T) {
	egress := Egress{Network: "munibot-egress", ProxyURL: "http://egress-proxy:3128", AllowedHosts: []string{"api.example.com", "*.example.org"}}
	e := &proxyEngine{}
	m := newTestManager(t, e, Options{Instance: "i1", Egress: egress})
	ctx := context.Background()
	if err := m.ensureEgressProxy(ctx); err != nil {
		t.Fatal(err)
	}
	if len(e.creates) != 1 {
		t.Fatalf("creates = %d", len(e.creates))
	}
	c := e.creates[0]
	if c.Name != "munibot-i1-egress-proxy" || c.Config.Image != "sha256:proxyimg" {
		t.Fatalf("name = %q image = %q", c.Name, c.Config.Image)
	}
	if want := []string{"--listen", ":3128", "--allow", "api.example.com,*.example.org"}; !slices.Equal(c.Config.Cmd, want) {
		t.Fatalf("cmd = %v, want %v", c.Config.Cmd, want)
	}
	if c.Config.Labels[LabelManaged] != "" || c.Config.Labels[LabelEgressProxy] != "i1" {
		t.Fatalf("labels = %v (the proxy must not look like a sandbox)", c.Config.Labels)
	}
	if len(e.connects) != 1 || e.connectNet != "munibot-egress" || e.connects[0].Container != "p" ||
		!slices.Equal(e.connects[0].EndpointConfig.Aliases, []string{"egress-proxy"}) {
		t.Fatalf("egress network connect = %q %+v", e.connectNet, e.connects)
	}
	h := c.HostConfig
	if h.NetworkMode != "bridge" || !h.ReadonlyRootfs || !slices.Equal(h.CapDrop, []string{"ALL"}) || h.Privileged ||
		c.Config.User != "65534:65534" || h.Resources.Memory == 0 || h.Resources.PidsLimit == nil {
		t.Fatalf("proxy not hardened: user=%q host=%+v", c.Config.User, h)
	}

	// Unchanged and running: reused.
	if err := m.ensureEgressProxy(ctx); err != nil || len(e.creates) != 1 || e.removed != 0 {
		t.Fatalf("reuse: err=%v creates=%d removed=%d", err, len(e.creates), e.removed)
	}
	// Stopped: recreated.
	e.existing.State = &container.State{Running: false}
	if err := m.ensureEgressProxy(ctx); err != nil || len(e.creates) != 2 || e.removed != 1 {
		t.Fatalf("stopped: err=%v creates=%d removed=%d", err, len(e.creates), e.removed)
	}
	// Allowlist changed: recreated with the new list.
	egress.AllowedHosts = []string{"api.example.com"}
	m2 := newTestManager(t, e, Options{Instance: "i1", Egress: egress})
	if err := m2.ensureEgressProxy(ctx); err != nil || len(e.creates) != 3 || e.removed != 2 {
		t.Fatalf("changed: err=%v creates=%d removed=%d", err, len(e.creates), e.removed)
	}
	// A foreign container under the proxy name is never replaced.
	e.existing = &container.InspectResponse{ID: "x", Config: &container.Config{Labels: map[string]string{}}, State: &container.State{Running: true}}
	if err := m2.ensureEgressProxy(ctx); !errors.Is(err, domain.ErrFailedPrecondition) || e.removed != 2 {
		t.Fatalf("foreign: err=%v removed=%d", err, e.removed)
	}
	// A missing image fails closed without pulling.
	if err := newTestManager(t, &proxyEngine{imageMissing: true}, Options{Egress: egress}).ensureEgressProxy(ctx); !errors.Is(err, domain.ErrFailedPrecondition) {
		t.Fatalf("missing image: err=%v", err)
	}
}
