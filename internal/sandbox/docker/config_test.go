package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

func testOwner() ports.ResourceOwner {
	return ports.ResourceOwner{
		WorkspaceID: domain.IDFromUUID[domain.WorkspaceID](uuid.New()),
		JobID:       domain.IDFromUUID[domain.JobID](uuid.New()),
		RunID:       domain.IDFromUUID[domain.RunID](uuid.New()),
	}
}

func realDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func newTestManager(t *testing.T, engine Engine, opts Options) *Manager {
	t.Helper()
	if opts.DockerSocket == "" {
		opts.DockerSocket = "/nonexistent/docker.sock"
	}
	m, err := NewManager(engine, opts)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestBuildCreateIsHardened(t *testing.T) {
	worktree := realDir(t)
	credRoot := realDir(t)
	if err := os.Mkdir(filepath.Join(credRoot, "acct1"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, nopEngine{}, Options{
		Credentials: map[string]CredentialHome{"claude": {Root: credRoot, Target: "/home/worker/.claude"}},
	})
	spec := ports.SandboxSpec{
		Owner: testOwner(), Image: "munibot-worker@sha256:abc", WorktreePath: worktree,
		Provider: "claude", CredentialRef: "acct1",
		Limits: ports.SandboxLimits{CPUs: 1.5, MemoryMiB: 512},
	}
	got, err := m.buildCreate(spec)
	if err != nil {
		t.Fatal(err)
	}
	hc, cfg := got.HostConfig, got.Config
	if cfg.User != "1000:1000" || hc.Privileged || !hc.ReadonlyRootfs || !slices.Equal(hc.CapDrop, []string{"ALL"}) ||
		!slices.Contains(hc.SecurityOpt, "no-new-privileges:true") || hc.IpcMode != container.IPCModePrivate {
		t.Fatalf("container is not hardened: user=%q host=%+v", cfg.User, hc)
	}
	if hc.NetworkMode != "none" || !cfg.NetworkDisabled {
		t.Fatalf("default network = %q, want none", hc.NetworkMode)
	}
	if hc.NanoCPUs != 1.5e9 || hc.Memory != 512<<20 || hc.MemorySwap != hc.Memory || *hc.PidsLimit != 1024 {
		t.Fatalf("limits = cpu %d mem %d swap %d pids %d", hc.NanoCPUs, hc.Memory, hc.MemorySwap, *hc.PidsLimit)
	}
	if len(hc.Mounts) != 2 || len(hc.Binds) != 0 {
		t.Fatalf("mounts = %+v", hc.Mounts)
	}
	if w := hc.Mounts[0]; w.Source != worktree || w.Target != "/workspace" || w.ReadOnly {
		t.Fatalf("worktree mount = %+v", w)
	}
	if c := hc.Mounts[1]; c.Source != filepath.Join(credRoot, "acct1") || c.Target != "/home/worker/.claude" || !c.ReadOnly {
		t.Fatalf("credential mount = %+v", c)
	}
	owner, ok := ownerFromLabels(cfg.Labels)
	if !ok || owner != spec.Owner || cfg.Labels[LabelInstance] != "default" || cfg.Labels[LabelProvider] != "claude" {
		t.Fatalf("labels = %v", cfg.Labels)
	}
	if _, ok := hc.Tmpfs["/tmp"]; !ok {
		t.Fatalf("tmpfs = %v", hc.Tmpfs)
	}

	spec.ReadOnly = true
	spec.Provider, spec.CredentialRef = "", ""
	got, err = m.buildCreate(spec)
	if err != nil || len(got.HostConfig.Mounts) != 1 || !got.HostConfig.Mounts[0].ReadOnly {
		t.Fatalf("read-only worktree: %v %+v", err, got.HostConfig)
	}
}

func TestBuildCreateRejectsUnsafeSpecs(t *testing.T) {
	worktree := realDir(t)
	parent := realDir(t)
	sockDir := filepath.Join(parent, "run")
	if err := os.Mkdir(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credRoot := realDir(t)
	for _, d := range []string{"acct", "acct/nested"} {
		if err := os.Mkdir(filepath.Join(credRoot, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	m := newTestManager(t, nopEngine{}, Options{
		DockerSocket: filepath.Join(sockDir, "docker.sock"),
		Credentials:  map[string]CredentialHome{"codex": {Root: credRoot, Target: "/home/worker/.codex"}},
	})
	base := ports.SandboxSpec{Owner: testOwner(), Image: "img", WorktreePath: worktree}
	cases := []struct {
		name   string
		mutate func(*ports.SandboxSpec)
		want   error
	}{
		{"missing image", func(s *ports.SandboxSpec) { s.Image = "" }, domain.ErrInvalid},
		{"missing owner", func(s *ports.SandboxSpec) { s.Owner = ports.ResourceOwner{} }, domain.ErrInvalid},
		{"relative worktree", func(s *ports.SandboxSpec) { s.WorktreePath = "repo" }, domain.ErrInvalid},
		{"missing worktree", func(s *ports.SandboxSpec) { s.WorktreePath = filepath.Join(worktree, "nope") }, domain.ErrNotFound},
		{"host root", func(s *ports.SandboxSpec) { s.WorktreePath = "/" }, domain.ErrPermissionDenied},
		{"docker socket dir", func(s *ports.SandboxSpec) { s.WorktreePath = sockDir }, domain.ErrPermissionDenied},
		{"docker socket parent", func(s *ports.SandboxSpec) { s.WorktreePath = parent }, domain.ErrPermissionDenied},
		{"worktree in credential root", func(s *ports.SandboxSpec) { s.WorktreePath = filepath.Join(credRoot, "acct") }, domain.ErrPermissionDenied},
		{"unknown provider", func(s *ports.SandboxSpec) { s.Provider, s.CredentialRef = "claude", "acct" }, domain.ErrFailedPrecondition},
		{"credential traversal", func(s *ports.SandboxSpec) { s.Provider, s.CredentialRef = "codex", "../acct" }, domain.ErrInvalid},
		{"credential nested path", func(s *ports.SandboxSpec) { s.Provider, s.CredentialRef = "codex", "acct/nested" }, domain.ErrInvalid},
		{"credential missing", func(s *ports.SandboxSpec) { s.Provider, s.CredentialRef = "codex", "other" }, domain.ErrNotFound},
		{"credential without provider", func(s *ports.SandboxSpec) { s.CredentialRef = "acct" }, domain.ErrInvalid},
		{"allowlist without egress network", func(s *ports.SandboxSpec) { s.Network = ports.NetworkAllowlist }, domain.ErrFailedPrecondition},
		{"hosts with network none", func(s *ports.SandboxSpec) { s.AllowedHosts = []string{"github.com"} }, domain.ErrInvalid},
		{"unknown network", func(s *ports.SandboxSpec) { s.Network = "host" }, domain.ErrInvalid},
		{"negative limits", func(s *ports.SandboxSpec) { s.Limits.MemoryMiB = -1 }, domain.ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := base
			tc.mutate(&spec)
			if _, err := m.buildCreate(spec); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestBuildCreateAllowlistUsesEgressNetwork(t *testing.T) {
	m := newTestManager(t, nopEngine{}, Options{Egress: Egress{Network: "munibot-egress", ProxyURL: "http://proxy:3128"}})
	spec := ports.SandboxSpec{
		Owner: testOwner(), Image: "img", WorktreePath: realDir(t),
		Network: ports.NetworkAllowlist, AllowedHosts: []string{"github.com", "*.npmjs.org:443"},
	}
	got, err := m.buildCreate(spec)
	if err != nil {
		t.Fatal(err)
	}
	if got.HostConfig.NetworkMode != "munibot-egress" || got.Config.NetworkDisabled {
		t.Fatalf("network = %q", got.HostConfig.NetworkMode)
	}
	if got.Config.Labels[LabelAllowedHosts] != "github.com,*.npmjs.org:443" || !slices.Contains(got.Config.Env, "HTTPS_PROXY=http://proxy:3128") {
		t.Fatalf("labels = %v env = %v", got.Config.Labels, got.Config.Env)
	}
	spec.AllowedHosts = []string{"evil.com,other"}
	if _, err := m.buildCreate(spec); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("malformed host err = %v", err)
	}
}

func TestNewManagerRejectsUnsafeOptions(t *testing.T) {
	for name, opts := range map[string]Options{
		"root user":        {User: "0:0"},
		"root group":       {User: "1000:0"},
		"named user":       {User: "worker"},
		"proxy creds":      {Egress: Egress{Network: "n", ProxyURL: "http://u:p@proxy:3128"}},
		"relative cred":    {Credentials: map[string]CredentialHome{"x": {Root: "creds", Target: "/home/worker/.x"}}},
		"negative default": {DefaultLimits: ports.SandboxLimits{PIDs: -1}},
	} {
		if _, err := NewManager(nopEngine{}, opts); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: err = %v, want invalid", name, err)
		}
	}
}

func TestListSandboxesFiltersAttribution(t *testing.T) {
	owner := testOwner()
	good := map[string]string{LabelManaged: "true", LabelInstance: "a", LabelWorkspace: owner.WorkspaceID.String(), LabelJob: owner.JobID.String(), LabelRun: owner.RunID.String()}
	other := map[string]string{LabelManaged: "true", LabelInstance: "b", LabelWorkspace: owner.WorkspaceID.String(), LabelJob: owner.JobID.String()}
	bad := map[string]string{LabelManaged: "true", LabelInstance: "a", LabelWorkspace: "nope"}
	e := &listEngine{items: []container.Summary{{ID: "good", Labels: good}, {ID: "other", Labels: other}, {ID: "bad", Labels: bad}}}
	m := newTestManager(t, e, Options{Instance: "a"})
	got, err := m.ListSandboxes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "good" || got[0].Owner != owner {
		t.Fatalf("got %+v", got)
	}
	if !e.filters["label"][LabelInstance+"=a"] || !e.filters["label"][LabelManaged+"=true"] {
		t.Fatalf("filters = %v", e.filters)
	}
}

func TestLifecycleRefusesUnmanagedContainers(t *testing.T) {
	m := newTestManager(t, &listEngine{}, Options{})
	if err := m.StopSandbox(context.Background(), "foreign", 0); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stop err = %v", err)
	}
	if _, err := m.Exec(context.Background(), "foreign", ports.ExecSpec{Argv: []string{"true"}}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("exec err = %v", err)
	}
	if err := m.RemoveSandbox(context.Background(), "foreign"); err != nil {
		t.Fatalf("remove err = %v", err)
	}
}

type nopEngine struct{ Engine }

type listEngine struct {
	Engine
	items   []container.Summary
	filters client.Filters
}

func (e *listEngine) ContainerList(_ context.Context, o client.ContainerListOptions) (client.ContainerListResult, error) {
	e.filters = o.Filters
	return client.ContainerListResult{Items: e.items}, nil
}

func (e *listEngine) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return client.ContainerInspectResult{Container: container.InspectResponse{
		Config: &container.Config{Labels: map[string]string{"other": "x"}},
		State:  &container.State{Running: true},
	}}, nil
}
