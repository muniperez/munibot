package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/ports"
)

// importBinaryImage cross-compiles pkg and imports it as a single-file image
// with the binary as entrypoint, avoiding a registry pull or a Docker build.
func importBinaryImage(t *testing.T, engine *client.Client, ref, pkg string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	cmd := exec.Command("go", "build", "-trimpath", "-o", bin, pkg)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, out)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: strings.TrimPrefix(proxyBinary, "/"), Mode: 0o755, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(data)
	_ = tw.Close()
	ctx := context.Background()
	rc, err := engine.ImageImport(ctx, client.ImageImportSource{Source: &buf, SourceName: "-"}, ref,
		client.ImageImportOptions{Changes: []string{`ENTRYPOINT ["` + proxyBinary + `"]`, "USER 65534:65534"}})
	if err != nil {
		t.Fatalf("import %s: %v", ref, err)
	}
	out, _ := io.ReadAll(rc)
	_ = rc.Close()
	if strings.Contains(string(out), `"error"`) {
		t.Fatalf("import %s: %s", ref, out)
	}
	t.Cleanup(func() { _, _ = engine.ImageRemove(context.Background(), ref, client.ImageRemoveOptions{Force: true}) })
}

func createNetwork(t *testing.T, engine *client.Client, name string) {
	t.Helper()
	if _, err := engine.NetworkCreate(context.Background(), name, client.NetworkCreateOptions{Driver: "bridge"}); err != nil {
		t.Fatalf("create network %s: %v", name, err)
	}
	t.Cleanup(func() { _, _ = engine.NetworkRemove(context.Background(), name, client.NetworkRemoveOptions{}) })
}

func startContainer(t *testing.T, engine *client.Client, opts client.ContainerCreateOptions) string {
	t.Helper()
	ctx := context.Background()
	c, err := engine.ContainerCreate(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = engine.ContainerRemove(context.Background(), c.ID, client.ContainerRemoveOptions{Force: true})
	})
	if _, err := engine.ContainerStart(ctx, c.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	return c.ID
}

// cleanupInstance removes an instance's proxy and any egress networks left
// behind, after its sandboxes are removed.
func cleanupInstance(t *testing.T, engine *client.Client, m *Manager) {
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = engine.ContainerRemove(ctx, m.egressProxyName(), client.ContainerRemoveOptions{Force: true})
		nets, _ := m.egressNetworks(ctx)
		for _, n := range nets {
			_, _ = engine.NetworkRemove(ctx, n.ID, client.NetworkRemoveOptions{})
		}
	})
}

// TestDockerEgressAllowlist runs real sandboxes, each on its own internal
// network behind the managed proxy. The upstream is a container on the
// proxy's outbound network, reachable as allowed.test and denied.test, so
// the test needs no internet access. A host-network listener stands in for
// services on the Docker host.
func TestDockerEgressAllowlist(t *testing.T) {
	engine := dockerEngine(t)
	image := testImageDigest(t, engine)
	ctx := context.Background()
	sfx := newSuffix()[:8]
	proxyImage, upImage := "munibot-egress-proxy:test-"+sfx, "munibot-egress-upstream:test-"+sfx
	importBinaryImage(t, engine, proxyImage, "github.com/muniperez/munibot/deploy/egress-proxy")
	importBinaryImage(t, engine, upImage, "./testdata/upstream")
	outNet := "munibot-out-" + sfx
	createNetwork(t, engine, outNet)

	up := startContainer(t, engine, client.ContainerCreateOptions{
		Name:       "munibot-upstream-" + sfx,
		Config:     &container.Config{Image: upImage},
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(outNet)},
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
			outNet: {Aliases: []string{"allowed.test", "denied.test"}},
		}},
	})
	ins, err := engine.ContainerInspect(ctx, up, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	upIP := ins.Container.NetworkSettings.Networks[outNet].IPAddress.String()
	outIns, err := engine.NetworkInspect(ctx, outNet, client.NetworkInspectOptions{})
	if err != nil || len(outIns.Network.IPAM.Config) == 0 {
		t.Fatalf("inspect %s: %v", outNet, err)
	}
	outGW := outIns.Network.IPAM.Config[0].Gateway.String()
	hostPort := strconv.Itoa(20000 + rand.IntN(20000))
	startContainer(t, engine, client.ContainerCreateOptions{
		Name:       "munibot-hostsvc-" + sfx,
		Config:     &container.Config{Image: upImage, Cmd: []string{"-http", ":" + hostPort, "-https", ""}},
		HostConfig: &container.HostConfig{NetworkMode: "host"},
	})

	root := realDir(t)
	proxyHost := "egress-proxy-" + sfx
	allowed := []string{"allowed.test:8080", "allowed.test:8443", "169.254.169.254:80", outGW + ":" + hostPort}
	// One of the host's own interface addresses, where the host-network
	// listener is reachable on Linux.
	var hostIP string
	addrs, err := interfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if a.Is4() && !a.IsLoopback() && !a.IsLinkLocalUnicast() && a.String() != outGW {
			hostIP = a.String()
			allowed = append(allowed, hostIP+":"+hostPort)
			break
		}
	}
	m, err := NewManager(engine, Options{
		WorktreeRoot: root, Instance: "test-" + sfx, Keepalive: []string{"sleep", "3600"},
		Egress: Egress{
			Network: "munibot-egress-" + sfx, ProxyURL: "http://" + proxyHost + ":3128",
			AllowedHosts: allowed, ProxyImage: proxyImage,
			OutboundNetwork: outNet, AllowPrivateDestinations: true, // the upstream has a private bridge address
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.CheckEgress(ctx); err != nil {
		t.Fatal(err)
	}
	cleanupInstance(t, engine, m)
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := exec.Command("docker", "logs", "--tail", "50", m.egressProxyName()).CombinedOutput()
			t.Logf("proxy logs:\n%s", out)
		}
	})
	newSandbox := func() ports.Sandbox {
		return createSandbox(t, m, ports.SandboxSpec{
			Owner: testOwner(), Image: image, WorktreePath: writableWorktree(t, root),
			Network: ports.NetworkAllowlist, AllowedHosts: []string{"allowed.test:8080"},
		})
	}
	sb := newSandbox()
	sbNet := egressNetworkOf(t, engine, sb.ID)

	// connect issues one CONNECT through the proxy and returns its status
	// line. No retries: the sandbox must be usable as soon as it exists.
	connect := func(id, target string) string {
		script := fmt.Sprintf(`printf 'CONNECT %[1]s HTTP/1.1\r\nHost: %[1]s\r\n\r\n' | nc -w 3 %[2]s 3128 | head -n 1`, target, proxyHost)
		out := strings.TrimSpace(run(t, m, id, "sh", "-c", script).Output)
		t.Logf("CONNECT %s -> %q", target, out)
		return out
	}
	sh := func(id, script string) ports.ExecResult {
		res := run(t, m, id, "sh", "-c", script+" 2>&1")
		t.Logf("%s -> exit %d %q", script, res.ExitCode, res.Output)
		return res
	}
	if got := connect(sb.ID, "allowed.test:8080"); !strings.Contains(got, " 200") {
		t.Fatalf("CONNECT allowlisted host = %q, want 200", got)
	}
	refused := []string{
		"denied.test:8080", upIP + ":8080", "allowed.test:9090",
		"169.254.169.254:80",   // cloud metadata, even when allowlisted
		outGW + ":" + hostPort, // Docker host gateway, even when allowlisted
	}
	if hostIP != "" {
		refused = append(refused, hostIP+":"+hostPort) // host interface, even when allowlisted
	}
	for _, target := range refused {
		if got := connect(sb.ID, target); !strings.Contains(got, " 403") {
			t.Errorf("CONNECT %s = %q, want 403", target, got)
		}
	}
	// HTTPS end to end: git honors HTTPS_PROXY, the proxy checks the SNI,
	// and the upstream's 418 proves the TLS session reached it.
	if got := sh(sb.ID, "git -c http.sslVerify=false ls-remote https://allowed.test:8443/r").Output; !strings.Contains(got, "418") {
		t.Errorf("HTTPS to allowlisted host = %q, want the upstream's 418", got)
	}
	if got := sh(sb.ID, "git -c http.sslVerify=false ls-remote https://denied.test:8443/r").Output; !strings.Contains(got, "403") {
		t.Errorf("HTTPS to unlisted host = %q, want 403", got)
	}
	// A tunnel that does not start with TLS is closed.
	if got := sh(sb.ID, fmt.Sprintf(`printf 'CONNECT allowed.test:8443 HTTP/1.1\r\n\r\nGET / HTTP/1.1\r\nHost: x\r\n\r\n' | nc -w 3 %s 3128`, proxyHost)).Output; strings.Contains(got, "418") || strings.Contains(got, "400") {
		t.Errorf("non-TLS tunnel reached the upstream: %q", got)
	}
	// Plain HTTP through HTTP_PROXY.
	if got := sh(sb.ID, "wget -q -O- http://allowed.test:8080/").Output; !strings.Contains(got, "418") {
		t.Errorf("GET allowlisted host via HTTP_PROXY = %q, want the upstream's 418", got)
	}
	if got := sh(sb.ID, "wget -q -O- http://denied.test:8080/").Output; !strings.Contains(got, "403") {
		t.Errorf("GET unlisted host via HTTP_PROXY = %q, want 403", got)
	}

	// Bypassing the proxy: no route out, to the upstream, the internet, the
	// host's gateways, or cloud metadata.
	sbIns, err := engine.NetworkInspect(ctx, sbNet, client.NetworkInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	targets := []string{upIP + " 8080", "allowed.test 8080", "1.1.1.1 443", "169.254.169.254 80",
		outGW + " " + hostPort, "172.17.0.1 " + hostPort}
	for _, c := range sbIns.Network.IPAM.Config {
		if c.Gateway.IsValid() {
			targets = append(targets, c.Gateway.String()+" "+hostPort)
		}
	}
	for _, target := range targets {
		if res := sh(sb.ID, "nc -z -w 3 "+target); res.ExitCode == 0 {
			t.Errorf("direct connect to %s succeeded; the sandbox bypassed the proxy", target)
		}
	}
	// DNS: only Docker's embedded resolver for the proxy alias; nothing else
	// resolves, so DNS cannot carry data out.
	if res := sh(sb.ID, "nslookup "+proxyHost); res.ExitCode != 0 {
		t.Errorf("proxy alias does not resolve: %q", res.Output)
	}
	for _, name := range []string{"example.com", "allowed.test"} {
		if res := sh(sb.ID, "nslookup "+name); res.ExitCode == 0 && !strings.Contains(res.Output, "can't find") && !strings.Contains(res.Output, "SERVFAIL") {
			t.Errorf("sandbox resolved %s: %q", name, res.Output)
		}
	}
	// IPv6 is off: no addresses at all, not even link-local.
	if got := strings.TrimSpace(sh(sb.ID, "cat /proc/sys/net/ipv6/conf/all/disable_ipv6; wc -l < /proc/net/if_inet6 || echo 0").Output); !strings.HasPrefix(got, "1") || !strings.HasSuffix(got, "0") {
		t.Errorf("IPv6 state = %q, want disabled with no addresses", got)
	}

	// Sandboxes cannot reach each other.
	sb2 := newSandbox()
	sh(sb2.ID, "(while true; do nc -l -p 9000 </dev/null; done) >/dev/null 2>&1 &")
	sb2Ins, err := engine.ContainerInspect(ctx, sb2.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sb2IP := sb2Ins.Container.NetworkSettings.Networks[egressNetworkOf(t, engine, sb2.ID)].IPAddress.String()
	if res := sh(sb2.ID, "sleep 0.5; nc -z -w 3 "+sb2IP+" 9000"); res.ExitCode != 0 {
		t.Fatalf("listener in second sandbox not up")
	}
	if res := sh(sb.ID, "nc -z -w 3 "+sb2IP+" 9000"); res.ExitCode == 0 {
		t.Error("one sandbox reached another")
	}

	// The proxy is reused across sandboxes and never listed as one.
	list, err := m.ListSandboxes(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	p, err := engine.ContainerInspect(ctx, m.egressProxyName(), client.ContainerInspectOptions{})
	if err != nil || p.Container.NetworkSettings.Networks[sbNet] == nil {
		t.Fatalf("proxy: %v", err)
	}
	proxyID := p.Container.ID

	// Proxy restart recovery: an engine restart keeps its attachments, and
	// a removed proxy is recreated and reattached to surviving sandboxes'
	// networks by the next allowlist sandbox.
	if _, err := engine.ContainerRestart(ctx, proxyID, client.ContainerRestartOptions{}); err != nil {
		t.Fatal(err)
	}
	if res := sh(sb.ID, fmt.Sprintf("for i in $(seq 1 50); do nc -z -w 1 %s 3128 && exit 0; sleep 0.2; done; exit 1", proxyHost)); res.ExitCode != 0 {
		t.Fatal("proxy unreachable after restart")
	}
	if got := connect(sb.ID, "allowed.test:8080"); !strings.Contains(got, " 200") {
		t.Errorf("CONNECT after proxy restart = %q, want 200", got)
	}
	if _, err := engine.ContainerRemove(ctx, proxyID, client.ContainerRemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if got := connect(sb.ID, "allowed.test:8080"); strings.Contains(got, " 200") {
		t.Fatalf("CONNECT with the proxy removed = %q", got)
	}
	newSandbox()
	if got := connect(sb.ID, "allowed.test:8080"); !strings.Contains(got, " 200") {
		t.Errorf("CONNECT from an existing sandbox after proxy recreation = %q, want 200", got)
	}

	// Removing a sandbox removes its network.
	if err := m.RemoveSandbox(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.NetworkInspect(ctx, sbNet, client.NetworkInspectOptions{}); err == nil {
		t.Errorf("egress network %s outlived its sandbox", sbNet)
	}

	// The default outbound network is Docker's default bridge, which cannot
	// be combined with a user-defined network at create.
	m2, err := NewManager(engine, Options{
		WorktreeRoot: root, Instance: "test-bridge-" + sfx, Keepalive: []string{"sleep", "3600"},
		Egress: Egress{Network: "munibot-egress-b-" + sfx, ProxyURL: "http://bridge-proxy-" + sfx + ":3128", ProxyImage: proxyImage},
	})
	if err != nil {
		t.Fatal(err)
	}
	cleanupInstance(t, engine, m2)
	sb3 := createSandbox(t, m2, ports.SandboxSpec{Owner: testOwner(), Image: image, WorktreePath: writableWorktree(t, root), Network: ports.NetworkAllowlist})
	p, err = engine.ContainerInspect(ctx, m2.egressProxyName(), client.ContainerInspectOptions{})
	if err != nil || p.Container.NetworkSettings.Networks["bridge"] == nil || p.Container.NetworkSettings.Networks[egressNetworkOf(t, engine, sb3.ID)] == nil {
		t.Fatalf("proxy networks = %+v, %v", p.Container.NetworkSettings, err)
	}
}

func egressNetworkOf(t *testing.T, engine *client.Client, id string) string {
	t.Helper()
	res, err := engine.ContainerInspect(context.Background(), id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	n := res.Container.Config.Labels[LabelEgressNetwork]
	if n == "" || res.Container.NetworkSettings.Networks[n] == nil {
		t.Fatalf("sandbox %s is not on its egress network %q", id, n)
	}
	return n
}
