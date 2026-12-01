package docker

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// netEngine is a small stateful Docker fake covering the egress path:
// networks, the proxy, the readiness probe, and sandbox containers.
type netEngine struct {
	Engine
	mu           sync.Mutex
	imageMissing bool
	probeExit    int
	noAlias      bool
	removeErr    error // fail proxy ContainerRemove
	stopErr      error // fail proxy ContainerStop
	stops        int
	connectErrs  int                                   // fail this many upcoming NetworkConnect calls
	containers   map[string]*container.InspectResponse // by name
	networks     map[string]*network.Inspect
	netCreates   map[string]client.NetworkCreateOptions
	creates      []client.ContainerCreateOptions
	proxyRemoved int
	nextID       int
}

func newNetEngine() *netEngine {
	e := &netEngine{containers: map[string]*container.InspectResponse{}, networks: map[string]*network.Inspect{}, netCreates: map[string]client.NetworkCreateOptions{}}
	e.networks["bridge"] = &network.Inspect{Network: network.Network{Name: "bridge", ID: "bridge", IPAM: network.IPAM{Config: []network.IPAMConfig{
		{Gateway: netip.MustParseAddr("172.17.0.1")}, {Gateway: netip.MustParseAddr("fd00::1")},
	}}}, Containers: map[string]network.EndpointResource{}}
	return e
}

func (e *netEngine) find(ref string) *container.InspectResponse {
	if c, ok := e.containers[ref]; ok {
		return c
	}
	for _, c := range e.containers {
		if c.ID == ref {
			return c
		}
	}
	return nil
}

func (e *netEngine) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	if e.imageMissing {
		return client.ImageInspectResult{}, cerrdefs.ErrNotFound
	}
	return client.ImageInspectResult{InspectResponse: image.InspectResponse{ID: "sha256:proxyimg"}}, nil
}

func (e *netEngine) NetworkInspect(_ context.Context, n string, _ client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, nw := range e.networks {
		if nw.Name == n || nw.ID == n {
			cp := *nw
			cp.Containers = maps.Clone(nw.Containers)
			return client.NetworkInspectResult{Network: cp}, nil
		}
	}
	return client.NetworkInspectResult{}, cerrdefs.ErrNotFound
}

func (e *netEngine) NetworkCreate(_ context.Context, n string, o client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.networks[n]; ok {
		return client.NetworkCreateResult{}, cerrdefs.ErrConflict
	}
	e.netCreates[n] = o
	e.networks[n] = &network.Inspect{Network: network.Network{
		Name: n, ID: "net-" + n, Internal: o.Internal, EnableIPv6: o.EnableIPv6 != nil && *o.EnableIPv6,
		Labels: o.Labels, Created: time.Now(),
	}, Containers: map[string]network.EndpointResource{}}
	return client.NetworkCreateResult{ID: "net-" + n}, nil
}

func (e *netEngine) NetworkList(_ context.Context, o client.NetworkListOptions) (client.NetworkListResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out client.NetworkListResult
	for _, nw := range e.networks {
		if nw.Labels[LabelEgressNetwork] != "" {
			out.Items = append(out.Items, network.Summary{Network: nw.Network})
		}
	}
	return out, nil
}

func (e *netEngine) NetworkRemove(_ context.Context, n string, _ client.NetworkRemoveOptions) (client.NetworkRemoveResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.networks[n]; !ok {
		return client.NetworkRemoveResult{}, cerrdefs.ErrNotFound
	}
	delete(e.networks, n)
	return client.NetworkRemoveResult{}, nil
}

func (e *netEngine) NetworkConnect(_ context.Context, n string, o client.NetworkConnectOptions) (client.NetworkConnectResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.connectErrs > 0 {
		e.connectErrs--
		return client.NetworkConnectResult{}, errors.New("engine hiccup")
	}
	c, nw := e.find(o.Container), e.networks[n]
	if c == nil || nw == nil {
		return client.NetworkConnectResult{}, cerrdefs.ErrNotFound
	}
	if _, ok := nw.Containers[c.ID]; ok {
		return client.NetworkConnectResult{}, cerrdefs.ErrConflict
	}
	e.attach(c, n, o.EndpointConfig.Aliases)
	return client.NetworkConnectResult{}, nil
}

func (e *netEngine) attach(c *container.InspectResponse, n string, aliases []string) {
	if e.noAlias {
		aliases = nil
	}
	e.networks[n].Containers[c.ID] = network.EndpointResource{Name: strings.TrimPrefix(c.Name, "/")}
	c.NetworkSettings.Networks[n] = &network.EndpointSettings{IPAddress: netip.MustParseAddr("10.9.0.2"), Aliases: aliases}
}

func (e *netEngine) NetworkDisconnect(_ context.Context, n string, o client.NetworkDisconnectOptions) (client.NetworkDisconnectResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, nw := e.find(o.Container), e.networks[n]
	if c == nil || nw == nil {
		return client.NetworkDisconnectResult{}, cerrdefs.ErrNotFound
	}
	delete(nw.Containers, c.ID)
	delete(c.NetworkSettings.Networks, n)
	return client.NetworkDisconnectResult{}, nil
}

func (e *netEngine) ContainerCreate(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.containers[o.Name] != nil {
		return client.ContainerCreateResult{}, cerrdefs.ErrConflict
	}
	e.nextID++
	id := "c" + strconv.Itoa(e.nextID)
	c := &container.InspectResponse{ID: id, Name: "/" + o.Name, Config: o.Config, State: &container.State{Status: container.StateCreated},
		NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{}}}
	e.containers[o.Name] = c
	e.creates = append(e.creates, o)
	if nm := string(o.HostConfig.NetworkMode); e.networks[nm] != nil {
		e.attach(c, nm, nil)
	}
	return client.ContainerCreateResult{ID: id}, nil
}

func (e *netEngine) ContainerStart(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.find(id)
	if c.Config.Labels[LabelEgressProbe] != "" {
		c.State = &container.State{Status: container.StateExited, ExitCode: e.probeExit}
	} else {
		c.State = &container.State{Status: container.StateRunning, Running: true}
	}
	return client.ContainerStartResult{}, nil
}

func (e *netEngine) ContainerInspect(_ context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.find(id)
	if c == nil {
		return client.ContainerInspectResult{}, cerrdefs.ErrNotFound
	}
	return client.ContainerInspectResult{Container: *c}, nil
}

func (e *netEngine) ContainerStop(_ context.Context, id string, _ client.ContainerStopOptions) (client.ContainerStopResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopErr != nil {
		return client.ContainerStopResult{}, e.stopErr
	}
	if c := e.find(id); c != nil {
		e.stops++
		c.State = &container.State{Status: container.StateExited}
	}
	return client.ContainerStopResult{}, nil
}

func (e *netEngine) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.removeErr != nil {
		return client.ContainerRemoveResult{}, e.removeErr
	}
	for name, c := range e.containers {
		if c.ID == id || name == id {
			if c.Config.Labels[LabelEgressProxy] != "" {
				e.proxyRemoved++
			}
			for _, nw := range e.networks {
				delete(nw.Containers, c.ID)
			}
			delete(e.containers, name)
		}
	}
	return client.ContainerRemoveResult{}, nil
}

func (e *netEngine) proxy() *container.InspectResponse {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.containers {
		if c.Config.Labels[LabelEgressProxy] != "" {
			return c
		}
	}
	return nil
}

func (e *netEngine) proxyCreates() []client.ContainerCreateOptions {
	var out []client.ContainerCreateOptions
	for _, c := range e.creates {
		if c.Config.Labels[LabelEgressProxy] != "" {
			out = append(out, c)
		}
	}
	return out
}

var testEgress = Egress{Network: "munibot-egress", ProxyURL: "http://egress-proxy:3128", AllowedHosts: []string{"api.example.com", "*.example.org"}}

func allowlistSpec(t *testing.T, root string) ports.SandboxSpec {
	return ports.SandboxSpec{Owner: testOwner(), Image: testImageRef, WorktreePath: subdir(t, root, "w"), Network: ports.NetworkAllowlist}
}

func TestAllowlistSandboxGetsPrivateEgressNetwork(t *testing.T) {
	root := realDir(t)
	e := newNetEngine()
	m := newTestManager(t, e, Options{Instance: "i1", WorktreeRoot: root, Egress: testEgress})
	ctx := context.Background()
	sb, err := m.CreateSandbox(ctx, allowlistSpec(t, root))
	if err != nil {
		t.Fatal(err)
	}
	sbx := e.find(sb.ID)
	netName := sbx.Config.Labels[LabelEgressNetwork]
	if !strings.HasPrefix(netName, "munibot-egress-") {
		t.Fatalf("sandbox egress network label = %q", netName)
	}
	var create client.ContainerCreateOptions
	for _, c := range e.creates {
		if c.Name == strings.TrimPrefix(sbx.Name, "/") {
			create = c
		}
	}
	h := create.HostConfig
	if string(h.NetworkMode) != netName || !slices.Equal(h.DNS, []netip.Addr{netip.MustParseAddr("127.0.0.1")}) || !slices.Equal(h.DNSSearch, []string{"."}) ||
		h.Sysctls["net.ipv6.conf.all.disable_ipv6"] != "1" {
		t.Fatalf("sandbox host config: network=%q dns=%v sysctls=%v", h.NetworkMode, h.DNS, h.Sysctls)
	}
	nc := e.netCreates[netName]
	if !nc.Internal || nc.EnableIPv6 == nil || *nc.EnableIPv6 || nc.Options["com.docker.network.bridge.inhibit_ipv4"] != "true" ||
		nc.Labels[LabelEgressNetwork] != "i1" {
		t.Fatalf("egress network options = %+v", nc)
	}

	proxies := e.proxyCreates()
	if len(proxies) != 1 {
		t.Fatalf("proxy creates = %d", len(proxies))
	}
	p := proxies[0]
	if p.Name != "munibot-i1-egress-proxy" || p.Config.Image != "sha256:proxyimg" {
		t.Fatalf("proxy name = %q image = %q", p.Name, p.Config.Image)
	}
	if want := []string{"--listen", ":3128", "--allow", "api.example.com,*.example.org", "--deny", "172.17.0.1,192.0.2.10,2001:db8::5,fd00::1"}; !slices.Equal(p.Config.Cmd, want) {
		t.Fatalf("proxy cmd = %v, want %v", p.Config.Cmd, want)
	}
	if p.Config.Labels[LabelManaged] != "" || p.Config.Labels[LabelEgressProxy] != "i1" {
		t.Fatalf("proxy labels = %v (the proxy must not look like a sandbox)", p.Config.Labels)
	}
	ph := p.HostConfig
	if ph.NetworkMode != "bridge" || !ph.ReadonlyRootfs || !slices.Equal(ph.CapDrop, []string{"ALL"}) || ph.Privileged ||
		p.Config.User != "65534:65534" || ph.Resources.Memory == 0 || ph.Resources.PidsLimit == nil {
		t.Fatalf("proxy not hardened: user=%q host=%+v", p.Config.User, ph)
	}
	if ep := e.proxy().NetworkSettings.Networks[netName]; ep == nil || !slices.Equal(ep.Aliases, []string{"egress-proxy"}) {
		t.Fatalf("proxy endpoint on sandbox network = %+v", ep)
	}
	probes := 0
	for _, c := range e.creates {
		if c.Config.Labels[LabelEgressProbe] != "" {
			probes++
			if string(c.HostConfig.NetworkMode) != netName || !slices.Equal(c.Config.Cmd[:2], []string{"--probe", "egress-proxy:3128"}) {
				t.Fatalf("probe = %+v %v", c.HostConfig.NetworkMode, c.Config.Cmd)
			}
		}
	}
	if probes != 1 || e.find(netName+"-probe") != nil {
		t.Fatalf("probes = %d (and must be removed)", probes)
	}

	// A second sandbox gets its own network; the proxy is reused.
	sb2, err := m.CreateSandbox(ctx, allowlistSpec(t, root))
	if err != nil {
		t.Fatal(err)
	}
	net2 := e.find(sb2.ID).Config.Labels[LabelEgressNetwork]
	if net2 == netName || len(e.proxyCreates()) != 1 || e.proxy().NetworkSettings.Networks[net2] == nil {
		t.Fatalf("second sandbox network = %q proxies = %d", net2, len(e.proxyCreates()))
	}

	// Removing the sandbox removes its network and detaches the proxy.
	if err := m.RemoveSandbox(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if e.networks[netName] != nil || e.proxy().NetworkSettings.Networks[netName] != nil {
		t.Fatal("sandbox egress network outlived the sandbox")
	}
}

func TestEgressProxyDeniesConfiguredCIDRs(t *testing.T) {
	root := realDir(t)
	e := newNetEngine()
	eg := testEgress
	eg.DenyCIDRs = []string{"203.0.113.7/24", "2001:db8:abcd::/48"}
	m := newTestManager(t, e, Options{Instance: "i1", WorktreeRoot: root, Egress: eg})
	if _, err := m.CreateSandbox(context.Background(), allowlistSpec(t, root)); err != nil {
		t.Fatal(err)
	}
	cmd := e.proxyCreates()[0].Config.Cmd
	i := slices.Index(cmd, "--deny")
	if i < 0 {
		t.Fatalf("proxy cmd = %v, want --deny", cmd)
	}
	for _, want := range []string{"203.0.113.0/24", "2001:db8:abcd::/48", "172.17.0.1"} {
		if !slices.Contains(strings.Split(cmd[i+1], ","), want) {
			t.Errorf("--deny %q lacks %q", cmd[i+1], want)
		}
	}
}

func TestEgressRejectsInvalidDenyCIDR(t *testing.T) {
	eg := testEgress
	for _, c := range []string{"not-a-cidr", "::ffff:10.0.0.0/104"} {
		eg.DenyCIDRs = []string{c}
		if _, err := NewManager(newNetEngine(), Options{Instance: "i1", Egress: eg}); err == nil {
			t.Errorf("NewManager accepted deny CIDR %q", c)
		}
	}
}

func TestEgressProxyRecreateReattachesNetworks(t *testing.T) {
	root := realDir(t)
	e := newNetEngine()
	m := newTestManager(t, e, Options{Instance: "i1", WorktreeRoot: root, Egress: testEgress})
	ctx := context.Background()
	sb, err := m.CreateSandbox(ctx, allowlistSpec(t, root))
	if err != nil {
		t.Fatal(err)
	}
	old := e.find(sb.ID).Config.Labels[LabelEgressNetwork]

	// Proxy stopped: recreated and reattached to the surviving network.
	e.proxy().State = &container.State{Status: container.StateExited}
	if _, err := m.CreateSandbox(ctx, allowlistSpec(t, root)); err != nil {
		t.Fatal(err)
	}
	if len(e.proxyCreates()) != 2 || e.proxyRemoved != 1 {
		t.Fatalf("stopped: creates=%d removed=%d", len(e.proxyCreates()), e.proxyRemoved)
	}
	if ep := e.proxy().NetworkSettings.Networks[old]; ep == nil || !slices.Contains(ep.Aliases, "egress-proxy") {
		t.Fatalf("recreated proxy not reattached to %q", old)
	}

	// Allowlist changed: recreated with the new list.
	changed := testEgress
	changed.AllowedHosts = []string{"api.example.com"}
	m2 := newTestManager(t, e, Options{Instance: "i1", WorktreeRoot: root, Egress: changed})
	if _, err := m2.CreateSandbox(ctx, allowlistSpec(t, root)); err != nil {
		t.Fatal(err)
	}
	ps := e.proxyCreates()
	if len(ps) != 3 || !slices.Contains(ps[2].Config.Cmd, "api.example.com") || slices.Contains(ps[2].Config.Cmd, "api.example.com,*.example.org") {
		t.Fatalf("changed: creates=%d cmd=%v", len(ps), ps[len(ps)-1].Config.Cmd)
	}
}

func TestCheckEgressReplacesStaleProxyAndReattaches(t *testing.T) {
	root := realDir(t)
	e := newNetEngine()
	m := newTestManager(t, e, Options{Instance: "i1", WorktreeRoot: root, Egress: testEgress})
	ctx := context.Background()
	if err := m.CheckEgress(ctx); err != nil || len(e.proxyCreates()) != 0 {
		t.Fatalf("no proxy: err=%v creates=%d", err, len(e.proxyCreates()))
	}
	sb, err := m.CreateSandbox(ctx, allowlistSpec(t, root))
	if err != nil {
		t.Fatal(err)
	}
	live := e.find(sb.ID).Config.Labels[LabelEgressNetwork]

	// Same policy: a no-op, even with an attachment missing.
	delete(e.proxy().NetworkSettings.Networks, live)
	if err := m.CheckEgress(ctx); err != nil || len(e.proxyCreates()) != 1 || e.proxy().NetworkSettings.Networks[live] != nil {
		t.Fatalf("current: err=%v creates=%d", err, len(e.proxyCreates()))
	}

	// Restart with a changed allowlist: the running proxy is replaced.
	changed := testEgress
	changed.AllowedHosts = []string{"api.example.com"}
	m2 := newTestManager(t, e, Options{Instance: "i1", WorktreeRoot: root, Egress: changed})
	if err := m2.CheckEgress(ctx); err != nil {
		t.Fatal(err)
	}
	ps := e.proxyCreates()
	if len(ps) != 2 || e.proxyRemoved != 1 || slices.Contains(ps[1].Config.Cmd, "api.example.com,*.example.org") {
		t.Fatalf("stale: creates=%d removed=%d", len(ps), e.proxyRemoved)
	}
	if ep := e.proxy().NetworkSettings.Networks[live]; ep == nil || !slices.Contains(ep.Aliases, "egress-proxy") {
		t.Fatalf("replacement not reattached to %q", live)
	}
}

func TestCheckEgressStoppedProxyReplacedAndReattachFailureTolerated(t *testing.T) {
	attachBackoff = time.Millisecond
	root := realDir(t)
	e := newNetEngine()
	m := newTestManager(t, e, Options{Instance: "i1", WorktreeRoot: root, Egress: testEgress})
	ctx := context.Background()
	sb, err := m.CreateSandbox(ctx, allowlistSpec(t, root))
	if err != nil {
		t.Fatal(err)
	}
	live := e.find(sb.ID).Config.Labels[LabelEgressNetwork]
	e.proxy().State = &container.State{Status: container.StateExited}
	e.connectErrs = attachAttempts
	if err := m.CheckEgress(ctx); err != nil {
		t.Fatal(err)
	}
	if len(e.proxyCreates()) != 2 || e.proxy().NetworkSettings.Networks[live] != nil {
		t.Fatalf("creates=%d attached=%v", len(e.proxyCreates()), e.proxy().NetworkSettings.Networks[live] != nil)
	}
}

func TestCheckEgressFailureRemovesOwnedProxy(t *testing.T) {
	root := realDir(t)
	e := newNetEngine()
	m := newTestManager(t, e, Options{Instance: "i1", WorktreeRoot: root, Egress: testEgress})
	ctx := context.Background()
	if _, err := m.CreateSandbox(ctx, allowlistSpec(t, root)); err != nil {
		t.Fatal(err)
	}
	e.imageMissing = true
	if err := m.CheckEgress(ctx); !errors.Is(err, domain.ErrFailedPrecondition) {
		t.Fatalf("err = %v", err)
	}
	if e.proxy() != nil {
		t.Fatal("stale proxy still present after failed policy check")
	}
}

func TestCheckEgressRejectedRemoveStopsOrDetachesProxy(t *testing.T) {
	root := realDir(t)
	for name, stopFails := range map[string]bool{"stop": false, "detach": true} {
		t.Run(name, func(t *testing.T) {
			e := newNetEngine()
			m := newTestManager(t, e, Options{Instance: "i1", WorktreeRoot: root, Egress: testEgress})
			ctx := context.Background()
			sb, err := m.CreateSandbox(ctx, allowlistSpec(t, root))
			if err != nil {
				t.Fatal(err)
			}
			live := e.find(sb.ID).Config.Labels[LabelEgressNetwork]
			e.imageMissing = true
			e.removeErr = errors.New("removal in progress")
			if stopFails {
				e.stopErr = errors.New("stop rejected")
			}
			err = m.CheckEgress(ctx)
			if !errors.Is(err, domain.ErrFailedPrecondition) {
				t.Fatalf("err = %v, want the policy failure", err)
			}
			if stopFails {
				if e.proxy().NetworkSettings.Networks[live] != nil {
					t.Fatal("proxy still attached to a sandbox network")
				}
			} else if e.stops != 1 || e.proxy().State.Running {
				t.Fatalf("stops=%d state=%v", e.stops, e.proxy().State)
			}
		})
	}
}

func TestEgressProxyReattachmentIsRetried(t *testing.T) {
	attachBackoff = time.Millisecond
	root := realDir(t)
	e := newNetEngine()
	m := newTestManager(t, e, Options{Instance: "i1", WorktreeRoot: root, Egress: testEgress})
	ctx := context.Background()
	sb, err := m.CreateSandbox(ctx, allowlistSpec(t, root))
	if err != nil {
		t.Fatal(err)
	}
	old := e.find(sb.ID).Config.Labels[LabelEgressNetwork]

	// The proxy is replaced and every attempt to reattach it to the old
	// sandbox's network fails; the new sandbox still gets a verified proxy.
	e.proxy().State = &container.State{Status: container.StateExited}
	e.connectErrs = attachAttempts
	if _, err := m.CreateSandbox(ctx, allowlistSpec(t, root)); err != nil {
		t.Fatal(err)
	}
	if e.proxy().NetworkSettings.Networks[old] != nil {
		t.Fatal("reattachment unexpectedly succeeded")
	}

	// The proxy is reused next time, and the missing attachment is retried.
	if _, err := m.CreateSandbox(ctx, allowlistSpec(t, root)); err != nil {
		t.Fatal(err)
	}
	if len(e.proxyCreates()) != 2 {
		t.Fatalf("proxy creates = %d, want reuse", len(e.proxyCreates()))
	}
	if ep := e.proxy().NetworkSettings.Networks[old]; ep == nil || !slices.Contains(ep.Aliases, "egress-proxy") {
		t.Fatalf("reused proxy not reattached to %q", old)
	}

	// A transient failure on the new sandbox's own network is retried.
	e.connectErrs = attachAttempts - 1
	if _, err := m.CreateSandbox(ctx, allowlistSpec(t, root)); err != nil {
		t.Fatal(err)
	}
}

func TestAllowlistSandboxFailsClosed(t *testing.T) {
	attachBackoff = time.Millisecond
	root := realDir(t)
	for name, tc := range map[string]struct {
		setup func(*netEngine)
		want  error
	}{
		"missing image": {func(e *netEngine) { e.imageMissing = true }, domain.ErrFailedPrecondition},
		"probe fails":   {func(e *netEngine) { e.probeExit = 1 }, domain.ErrUnavailable},
		"no alias":      {func(e *netEngine) { e.noAlias = true }, domain.ErrUnavailable},
		"foreign proxy name": {func(e *netEngine) {
			e.containers["munibot-i1-egress-proxy"] = &container.InspectResponse{ID: "x", Config: &container.Config{Labels: map[string]string{}},
				State: &container.State{Running: true}, NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{}}}
		}, domain.ErrFailedPrecondition},
		"internal outbound": {func(e *netEngine) { e.networks["bridge"].Internal = true }, domain.ErrFailedPrecondition},
		"attach fails":      {func(e *netEngine) { e.connectErrs = attachAttempts }, domain.ErrUnavailable},
		"host addresses":    {nil, domain.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			e := newNetEngine()
			m := newTestManager(t, e, Options{Instance: "i1", WorktreeRoot: root, Egress: testEgress})
			if tc.setup != nil {
				tc.setup(e)
			} else {
				m.hostAddrs = func() ([]netip.Addr, error) { return nil, errors.New("no interfaces") }
			}
			if _, err := m.CreateSandbox(context.Background(), allowlistSpec(t, root)); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			for n, nw := range e.networks {
				if nw.Labels[LabelEgressNetwork] != "" {
					t.Errorf("egress network %q left behind", n)
				}
			}
			for n, c := range e.containers {
				if c.Config.Labels[LabelManaged] != "" || c.Config.Labels[LabelEgressProbe] != "" {
					t.Errorf("container %q left behind", n)
				}
			}
			if name == "missing image" && !strings.Contains(m.CheckEgress(context.Background()).Error(), "docker build -f deploy/egress-proxy/Dockerfile") {
				t.Error("CheckEgress does not explain how to build the image")
			}
		})
	}
}

func TestPruneOrphanedEgressNetworks(t *testing.T) {
	e := newNetEngine()
	m := newTestManager(t, e, Options{Instance: "i1", Egress: testEgress})
	ctx := context.Background()
	for _, n := range []string{"old-orphan", "old-used", "fresh"} {
		_, _ = e.NetworkCreate(ctx, n, client.NetworkCreateOptions{Labels: map[string]string{LabelEgressNetwork: "i1"}})
	}
	e.networks["old-orphan"].Created = time.Now().Add(-time.Hour)
	e.networks["old-used"].Created = time.Now().Add(-time.Hour)
	e.networks["old-used"].Containers["sb"] = network.EndpointResource{Name: "munibot-sb"}
	m.pruneEgressNetworks(ctx)
	if e.networks["old-orphan"] != nil || e.networks["old-used"] == nil || e.networks["fresh"] == nil {
		t.Fatalf("networks after prune: %v", slices.Collect(maps.Keys(e.networks)))
	}
}

// hostEngine reports a daemon host, like *client.Client.
type hostEngine struct {
	Engine
	host string
}

func (e hostEngine) DaemonHost() string { return e.host }

func TestEgressRequiresLocalEngine(t *testing.T) {
	for host, local := range map[string]bool{
		"unix:///var/run/docker.sock":         true,
		"npipe:////./pipe/docker_engine":      true,
		"npipe:////server/pipe/docker_engine": false,
		"tcp://10.0.0.5:2376":                 false,
		"tcp://localhost:2375":                false,
		"ssh://user@docker.example.com":       false,
		"http://docker.example.com:2375":      false,
	} {
		_, err := NewManager(hostEngine{host: host}, Options{Instance: "i1", WorktreeRoot: realDir(t), DockerSocket: "/nonexistent/docker.sock", Egress: testEgress})
		if local != (err == nil) || (err != nil && (!errors.Is(err, domain.ErrFailedPrecondition) || !strings.Contains(err.Error(), "local Docker Engine"))) {
			t.Errorf("%s: err = %v, want local=%v", host, err, local)
		}
		// Without egress, any engine is fine.
		if _, err := NewManager(hostEngine{host: host}, Options{Instance: "i1", WorktreeRoot: realDir(t), DockerSocket: "/nonexistent/docker.sock"}); err != nil {
			t.Errorf("%s without egress: %v", host, err)
		}
	}
}
