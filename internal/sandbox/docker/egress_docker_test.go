package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/ports"
)

// buildProxyImage cross-compiles deploy/egress-proxy and imports it as a
// single-file image, avoiding a registry pull or a Docker build.
func buildProxyImage(t *testing.T, engine *client.Client, ref string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "egress-proxy")
	cmd := exec.Command("go", "build", "-trimpath", "-o", bin, "github.com/muniperez/munibot/deploy/egress-proxy")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build egress proxy: %v\n%s", err, out)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "egress-proxy", Mode: 0o755, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(data)
	_ = tw.Close()
	ctx := context.Background()
	rc, err := engine.ImageImport(ctx, client.ImageImportSource{Source: &buf, SourceName: "-"}, ref,
		client.ImageImportOptions{Changes: []string{`ENTRYPOINT ["/egress-proxy"]`, "USER 65534:65534"}})
	if err != nil {
		t.Fatalf("import proxy image: %v", err)
	}
	out, _ := io.ReadAll(rc)
	_ = rc.Close()
	if strings.Contains(string(out), `"error"`) {
		t.Fatalf("import proxy image: %s", out)
	}
	t.Cleanup(func() { _, _ = engine.ImageRemove(context.Background(), ref, client.ImageRemoveOptions{Force: true}) })
}

func createNetwork(t *testing.T, engine *client.Client, name string, internal bool) {
	t.Helper()
	if _, err := engine.NetworkCreate(context.Background(), name, client.NetworkCreateOptions{Driver: "bridge", Internal: internal}); err != nil {
		t.Fatalf("create network %s: %v", name, err)
	}
	t.Cleanup(func() { _, _ = engine.NetworkRemove(context.Background(), name, client.NetworkRemoveOptions{}) })
}

// TestDockerEgressAllowlist runs a real sandbox on an internal network behind
// the managed proxy. The upstream is another container on the proxy's
// outbound network, reachable as allowed.test and denied.test, so the test
// needs no internet access.
func TestDockerEgressAllowlist(t *testing.T) {
	engine := dockerEngine(t)
	image := testImageDigest(t, engine)
	ctx := context.Background()
	sfx := newSuffix()[:8]
	proxyImage := "munibot-egress-proxy:test-" + sfx
	buildProxyImage(t, engine, proxyImage)
	internalNet, outNet := "munibot-egress-"+sfx, "munibot-out-"+sfx
	createNetwork(t, engine, outNet, false)
	createNetwork(t, engine, internalNet, true)

	// The upstream is the proxy binary itself; any HTTP reply proves a connection.
	up, err := engine.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:       "munibot-upstream-" + sfx,
		Config:     &container.Config{Image: proxyImage, Cmd: []string{"--listen", ":8080"}},
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(outNet)},
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
			outNet: {Aliases: []string{"allowed.test", "denied.test"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = engine.ContainerRemove(context.Background(), up.ID, client.ContainerRemoveOptions{Force: true})
	})
	if _, err := engine.ContainerStart(ctx, up.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := engine.ContainerInspect(ctx, up.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	upIP := ins.Container.NetworkSettings.Networks[outNet].IPAddress.String()

	root := realDir(t)
	proxyHost := "egress-proxy-" + sfx
	m, err := NewManager(engine, Options{
		WorktreeRoot: root, Instance: "test-" + sfx, Keepalive: []string{"sleep", "3600"},
		Egress: Egress{
			Network: internalNet, ProxyURL: "http://" + proxyHost + ":3128",
			AllowedHosts: []string{"allowed.test:8080"}, ProxyImage: proxyImage,
			OutboundNetwork: outNet, AllowPrivateDestinations: true, // the upstream has a private bridge address
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = engine.ContainerRemove(context.Background(), m.egressProxyName(), client.ContainerRemoveOptions{Force: true})
	})
	sb := createSandbox(t, m, ports.SandboxSpec{
		Owner: testOwner(), Image: image, WorktreePath: writableWorktree(t, root),
		Network: ports.NetworkAllowlist, AllowedHosts: []string{"allowed.test:8080"},
	})

	// connect issues CONNECT target through the proxy, retrying while the
	// proxy starts, and returns the proxy's status line.
	connect := func(target string) string {
		script := fmt.Sprintf(`for i in $(seq 1 50); do
  out=$(printf 'CONNECT %[1]s HTTP/1.1\r\nHost: %[1]s\r\n\r\n' | nc -w 3 %[2]s 3128 | head -n 1)
  [ -n "$out" ] && { echo "$out"; exit 0; }
  sleep 0.2
done`, target, proxyHost)
		out := strings.TrimSpace(run(t, m, sb.ID, "sh", "-c", script).Output)
		t.Logf("CONNECT %s -> %q", target, out)
		return out
	}
	if got := connect("allowed.test:8080"); !strings.Contains(got, " 200") {
		t.Fatalf("CONNECT allowlisted host = %q, want 200", got)
	}
	for _, target := range []string{"denied.test:8080", upIP + ":8080", "allowed.test:9090"} {
		if got := connect(target); !strings.Contains(got, " 403") {
			t.Errorf("CONNECT %s = %q, want 403", target, got)
		}
	}
	// Plain HTTP through HTTP_PROXY: the upstream (itself a proxy) answers a
	// non-proxy request with 500, which proves the request reached it.
	if got := run(t, m, sb.ID, "sh", "-c", "wget -q -O- http://allowed.test:8080/ 2>&1").Output; !strings.Contains(got, "500") {
		t.Errorf("GET allowlisted host via HTTP_PROXY = %q, want the upstream's 500", got)
	}
	if got := run(t, m, sb.ID, "sh", "-c", "wget -q -O- http://denied.test:8080/ 2>&1").Output; !strings.Contains(got, "403") {
		t.Errorf("GET unlisted host via HTTP_PROXY = %q, want 403", got)
	}
	// Bypassing the proxy: no route out of the internal network, even to an
	// address the proxy itself can reach.
	for _, target := range []string{upIP + " 8080", "allowed.test 8080", "1.1.1.1 443"} {
		res := run(t, m, sb.ID, "sh", "-c", "nc -z -w 3 "+target+" 2>&1")
		t.Logf("direct %s -> exit %d %q", target, res.ExitCode, res.Output)
		if res.ExitCode == 0 {
			t.Errorf("direct connect to %s succeeded; the sandbox bypassed the proxy", target)
		}
	}

	// The proxy is reused across sandboxes and never listed as one.
	start := time.Now()
	list, err := m.ListSandboxes(ctx)
	if err != nil || len(list) != 1 || list[0].ID != sb.ID {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if err := m.ensureEgressProxy(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := engine.ContainerInspect(ctx, m.egressProxyName(), client.ContainerInspectOptions{})
	if err != nil || !p.Container.State.Running || p.Container.State.StartedAt == "" {
		t.Fatalf("proxy: %+v, %v", p.Container.State, err)
	}
	if started, _ := time.Parse(time.RFC3339Nano, p.Container.State.StartedAt); started.After(start) {
		t.Fatal("unchanged proxy was recreated")
	}

	// The default outbound network is Docker's default bridge, which cannot
	// be combined with a user-defined network at create.
	m2, err := NewManager(engine, Options{
		WorktreeRoot: root, Instance: "test-bridge-" + sfx,
		Egress: Egress{Network: internalNet, ProxyURL: "http://bridge-proxy-" + sfx + ":3128", ProxyImage: proxyImage},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = engine.ContainerRemove(context.Background(), m2.egressProxyName(), client.ContainerRemoveOptions{Force: true})
	})
	if err := m2.ensureEgressProxy(ctx); err != nil {
		t.Fatalf("proxy on the default bridge: %v", err)
	}
	p, err = engine.ContainerInspect(ctx, m2.egressProxyName(), client.ContainerInspectOptions{})
	if err != nil || p.Container.NetworkSettings.Networks["bridge"] == nil || p.Container.NetworkSettings.Networks[internalNet] == nil {
		t.Fatalf("proxy networks = %+v, %v", p.Container.NetworkSettings, err)
	}
}
