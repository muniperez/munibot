package docker

import (
	"context"
	"errors"
	"math"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/sandbox/launchguard"
	"github.com/muniperez/munibot/internal/workers"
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

const testImageRef = "munibot-worker@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// subdir creates root/name (and parents) and returns it.
func subdir(t *testing.T, root, name string) string {
	t.Helper()
	d := filepath.Join(root, name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}

func newTestManager(t *testing.T, engine Engine, opts Options) *Manager {
	t.Helper()
	if opts.WorktreeRoot == "" {
		opts.WorktreeRoot = realDir(t)
	}
	if opts.DockerSocket == "" {
		opts.DockerSocket = "/nonexistent/docker.sock"
	}
	m, err := NewManager(engine, opts)
	if err != nil {
		t.Fatal(err)
	}
	m.hostAddrs = testHostAddrs
	return m
}

// testHostAddrs stands in for the host's interfaces: loopback and
// link-local entries are dropped from the proxy's deny list.
func testHostAddrs() ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("192.0.2.10"),
		netip.MustParseAddr("fe80::1%eth0"), netip.MustParseAddr("2001:db8::5")}, nil
}

func TestBuildCreateIsHardened(t *testing.T) {
	root := realDir(t)
	worktree := subdir(t, root, "worktrees/w1")
	credRoot := realDir(t)
	subdir(t, credRoot, "acct1")
	m := newTestManager(t, nopEngine{}, Options{
		WorktreeRoot: root,
		Credentials:  map[string]CredentialHome{"claude": {Root: credRoot, Target: "/home/worker/.claude"}},
	})
	spec := ports.SandboxSpec{
		Owner: testOwner(), Image: testImageRef, WorktreePath: worktree,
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
	if !slices.Equal(cfg.Entrypoint, []string{"sleep", "infinity"}) || len(cfg.Cmd) != 0 {
		t.Fatalf("entrypoint = %v cmd = %v", cfg.Entrypoint, cfg.Cmd)
	}

	spec.ReadOnly = true
	spec.Provider, spec.CredentialRef = "", ""
	got, err = m.buildCreate(spec)
	if err != nil || len(got.HostConfig.Mounts) != 1 || !got.HostConfig.Mounts[0].ReadOnly {
		t.Fatalf("read-only worktree: %v %+v", err, got.HostConfig)
	}
}

func TestBuildCreateRejectsUnsafeSpecs(t *testing.T) {
	root := realDir(t)
	worktree := subdir(t, root, "worktrees/w1")
	sockDir := subdir(t, root, "run")
	outside := realDir(t)
	escape := filepath.Join(root, "worktrees", "escape")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	credRoot := realDir(t)
	subdir(t, credRoot, "acct/nested")
	if err := os.Symlink(outside, filepath.Join(credRoot, "linked")); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, nopEngine{}, Options{
		WorktreeRoot: root,
		DockerSocket: filepath.Join(sockDir, "docker.sock"),
		Credentials:  map[string]CredentialHome{"codex": {Root: credRoot, Target: "/home/worker/.codex"}},
	})
	base := ports.SandboxSpec{Owner: testOwner(), Image: testImageRef, WorktreePath: worktree}
	cases := []struct {
		name   string
		mutate func(*ports.SandboxSpec)
		want   error
	}{
		{"missing image", func(s *ports.SandboxSpec) { s.Image = "" }, domain.ErrInvalid},
		{"tag image", func(s *ports.SandboxSpec) { s.Image = "munibot-worker:latest" }, domain.ErrInvalid},
		{"short digest", func(s *ports.SandboxSpec) { s.Image = "munibot-worker@sha256:abc" }, domain.ErrInvalid},
		{"missing owner", func(s *ports.SandboxSpec) { s.Owner = ports.ResourceOwner{} }, domain.ErrInvalid},
		{"jobless owner without run", func(s *ports.SandboxSpec) { s.Owner = ports.ResourceOwner{WorkspaceID: s.Owner.WorkspaceID} }, domain.ErrInvalid},
		{"jobless owner with subtask", func(s *ports.SandboxSpec) {
			s.Owner = ports.ResourceOwner{WorkspaceID: s.Owner.WorkspaceID, RunID: s.Owner.RunID, SubtaskID: domain.IDFromUUID[domain.SubtaskID](uuid.New())}
		}, domain.ErrInvalid},
		{"chat sandbox with repository", func(s *ports.SandboxSpec) {
			s.Owner = ports.ResourceOwner{WorkspaceID: s.Owner.WorkspaceID, RunID: s.Owner.RunID}
		}, domain.ErrInvalid},
		{"relative worktree", func(s *ports.SandboxSpec) { s.WorktreePath = "repo" }, domain.ErrInvalid},
		{"missing worktree", func(s *ports.SandboxSpec) { s.WorktreePath = filepath.Join(worktree, "nope") }, domain.ErrNotFound},
		{"host root", func(s *ports.SandboxSpec) { s.WorktreePath = "/" }, domain.ErrPermissionDenied},
		{"worktree root itself", func(s *ports.SandboxSpec) { s.WorktreePath = root }, domain.ErrPermissionDenied},
		{"outside worktree root", func(s *ports.SandboxSpec) { s.WorktreePath = outside }, domain.ErrPermissionDenied},
		{"symlink escapes worktree root", func(s *ports.SandboxSpec) { s.WorktreePath = escape }, domain.ErrPermissionDenied},
		{"docker socket dir", func(s *ports.SandboxSpec) { s.WorktreePath = sockDir }, domain.ErrPermissionDenied},
		{"worktree in credential root", func(s *ports.SandboxSpec) { s.WorktreePath = filepath.Join(credRoot, "acct") }, domain.ErrPermissionDenied},
		{"unknown provider", func(s *ports.SandboxSpec) { s.Provider, s.CredentialRef = "claude", "acct" }, domain.ErrFailedPrecondition},
		{"credential traversal", func(s *ports.SandboxSpec) { s.Provider, s.CredentialRef = "codex", "../acct" }, domain.ErrInvalid},
		{"credential nested path", func(s *ports.SandboxSpec) { s.Provider, s.CredentialRef = "codex", "acct/nested" }, domain.ErrInvalid},
		{"credential missing", func(s *ports.SandboxSpec) { s.Provider, s.CredentialRef = "codex", "other" }, domain.ErrNotFound},
		{"credential symlink escape", func(s *ports.SandboxSpec) { s.Provider, s.CredentialRef = "codex", "linked" }, domain.ErrPermissionDenied},
		{"credential without provider", func(s *ports.SandboxSpec) { s.CredentialRef = "acct" }, domain.ErrInvalid},
		{"allowlist without egress network", func(s *ports.SandboxSpec) { s.Network = ports.NetworkAllowlist }, domain.ErrFailedPrecondition},
		{"hosts with network none", func(s *ports.SandboxSpec) { s.AllowedHosts = []string{"github.com"} }, domain.ErrInvalid},
		{"unknown network", func(s *ports.SandboxSpec) { s.Network = "host" }, domain.ErrInvalid},
		{"negative limits", func(s *ports.SandboxSpec) { s.Limits.MemoryMiB = -1 }, domain.ErrInvalid},
		{"tiny memory", func(s *ports.SandboxSpec) { s.Limits.MemoryMiB = 1 }, domain.ErrInvalid},
		{"huge memory", func(s *ports.SandboxSpec) { s.Limits.MemoryMiB = 1 << 50 }, domain.ErrInvalid},
		{"huge cpus", func(s *ports.SandboxSpec) { s.Limits.CPUs = 1e12 }, domain.ErrInvalid},
		{"nan cpus", func(s *ports.SandboxSpec) { s.Limits.CPUs = math.NaN() }, domain.ErrInvalid},
		{"tiny cpus", func(s *ports.SandboxSpec) { s.Limits.CPUs = 1e-12 }, domain.ErrInvalid},
		{"tiny pids", func(s *ports.SandboxSpec) { s.Limits.PIDs = 1 }, domain.ErrInvalid},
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
	root := realDir(t)
	m := newTestManager(t, nopEngine{}, Options{WorktreeRoot: root, Egress: Egress{
		Network: "munibot-egress", ProxyURL: "http://proxy:3128", AllowedHosts: []string{"github.com", "*.npmjs.org:443", "api.example.com"},
	}})
	spec := ports.SandboxSpec{
		Owner: testOwner(), Image: testImageRef, WorktreePath: subdir(t, root, "w"),
		Network: ports.NetworkAllowlist, AllowedHosts: []string{"github.com", "*.npmjs.org:443"},
	}
	got, err := m.buildCreate(spec)
	if err != nil {
		t.Fatal(err)
	}
	if n := string(got.HostConfig.NetworkMode); n != got.Config.Labels[LabelEgressNetwork] ||
		n != "munibot-egress-"+strings.TrimPrefix(got.Name, "munibot-") || got.Config.NetworkDisabled {
		t.Fatalf("network = %q", got.HostConfig.NetworkMode)
	}
	if got.Config.Labels[LabelAllowedHosts] != "github.com,*.npmjs.org:443" || !slices.Contains(got.Config.Env, "HTTPS_PROXY=http://proxy:3128") {
		t.Fatalf("labels = %v env = %v", got.Config.Labels, got.Config.Env)
	}
	spec.AllowedHosts = []string{"evil.com,other"}
	if _, err := m.buildCreate(spec); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("malformed host err = %v", err)
	}
	spec.AllowedHosts = []string{"evil.com"}
	if _, err := m.buildCreate(spec); !errors.Is(err, domain.ErrFailedPrecondition) {
		t.Fatalf("host outside the proxy allowlist err = %v", err)
	}
}

func TestSandboxRechecksFenceBeforeCreateAndStart(t *testing.T) {
	root := realDir(t)
	spec := ports.SandboxSpec{Owner: testOwner(), Image: testImageRef, WorktreePath: subdir(t, root, "w"), Network: ports.NetworkNone}
	lost := errors.New("lease taken over")
	for _, loseAt := range []int{1, 2} {
		e := &createEngine{}
		m := newTestManager(t, e, Options{WorktreeRoot: root})
		checks := 0
		ctx := launchguard.WithCheck(t.Context(), func(context.Context) error {
			checks++
			if checks == loseAt {
				return lost
			}
			return nil
		})
		_, err := m.CreateSandbox(ctx, spec)
		if !errors.Is(err, lost) || checks != loseAt || e.created != (loseAt == 2) ||
			e.started || e.removed != (loseAt == 2) {
			t.Fatalf("fence lost at check %d: checks=%d err=%v engine=%+v", loseAt, checks, err, e)
		}
	}
}

func TestNewManagerRejectsUnsafeOptions(t *testing.T) {
	root := realDir(t)
	proxy := "http://proxy:3128"
	for name, opts := range map[string]Options{
		"missing worktree root": {},
		"relative root":         {WorktreeRoot: "worktrees"},
		"root user":             {User: "0:0"},
		"root group":            {User: "1000:0"},
		"named user":            {User: "worker"},
		"proxy creds":           {Egress: Egress{Network: "n", ProxyURL: "http://u:p@proxy:3128"}},
		"proxy without network": {Egress: Egress{ProxyURL: proxy}},
		"network without proxy": {Egress: Egress{Network: "n"}},
		"host network":          {Egress: Egress{Network: "host", ProxyURL: proxy}},
		"bridge network":        {Egress: Egress{Network: "bridge", ProxyURL: proxy}},
		"container network":     {Egress: Egress{Network: "container:abc", ProxyURL: proxy}},
		"https proxy":           {Egress: Egress{Network: "n", ProxyURL: "https://proxy:3128"}},
		"proxy without port":    {Egress: Egress{Network: "n", ProxyURL: "http://proxy"}},
		"proxy IP":              {Egress: Egress{Network: "n", ProxyURL: "http://10.0.0.2:3128"}},
		"bad allowed host":      {Egress: Egress{Network: "n", ProxyURL: proxy, AllowedHosts: []string{"a,b"}}},
		"outbound is egress":    {Egress: Egress{Network: "n", ProxyURL: proxy, OutboundNetwork: "n"}},
		"outbound host":         {Egress: Egress{Network: "n", ProxyURL: proxy, OutboundNetwork: "host"}},
		"relative cred":         {Credentials: map[string]CredentialHome{"x": {Root: "creds", Target: "/home/worker/.x"}}},
		"cred overlaps root":    {Credentials: map[string]CredentialHome{"x": {Root: filepath.Join(root, "c"), Target: "/home/worker/.x"}}},
		"negative default":      {DefaultLimits: ports.SandboxLimits{PIDs: -1}},
		"huge default":          {DefaultLimits: ports.SandboxLimits{MemoryMiB: 1 << 40}},
		"multiline git name":    {GitUserName: "a\nb"},
		"bracketed git email":   {GitUserEmail: "<a@b>"},
	} {
		if name != "missing worktree root" && name != "relative root" {
			opts.WorktreeRoot = root
		}
		if name == "cred overlaps root" {
			subdir(t, root, "c")
		}
		_, err := NewManager(nopEngine{}, opts)
		if !errors.Is(err, domain.ErrInvalid) && !errors.Is(err, domain.ErrPermissionDenied) {
			t.Errorf("%s: err = %v, want rejection", name, err)
		}
	}
}

// gitLinkedWorktree builds root/mirrors/r.git with a linked worktree at
// root/worktrees/w, matching the worktree manager's layout.
func gitLinkedWorktree(t *testing.T, root string) (mirror, worktree string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	src := subdir(t, root, "src")
	mirror = filepath.Join(root, "mirrors", "r.git")
	worktree = filepath.Join(root, "worktrees", "w")
	gitEnv := []string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
	for _, args := range [][]string{
		{"-C", src, "init", "-q", "-b", "main"},
		{"-C", src, "commit", "-q", "--allow-empty", "-m", "init"},
		{"clone", "-q", "--bare", src, mirror},
		{"--git-dir", mirror, "worktree", "add", "-q", "-b", "munibot/task/x", worktree, "main"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), gitEnv...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return mirror, worktree
}

func TestBuildCreateMountsLinkedWorktreeGitMetadata(t *testing.T) {
	root := realDir(t)
	mirror, worktree := gitLinkedWorktree(t, root)
	m := newTestManager(t, nopEngine{}, Options{WorktreeRoot: root})
	spec := ports.SandboxSpec{Owner: testOwner(), Image: testImageRef, WorktreePath: worktree}
	got, err := m.buildCreate(spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.HostConfig.Mounts) != 3 {
		t.Fatalf("mounts = %+v", got.HostConfig.Mounts)
	}
	if g := got.HostConfig.Mounts[1]; g.Source != mirror || g.Target != mirror || !g.ReadOnly {
		t.Fatalf("git mount = %+v", g)
	}
	name := got.Config.Labels[LabelGit]
	if g := got.HostConfig.Mounts[2]; g.Source != filepath.Join(m.shadowDir(name), "git") || g.Target != shadowTarget || g.ReadOnly {
		t.Fatalf("sandbox git mount = %+v", g)
	}
	if !slices.Contains(got.Config.Env, "GIT_DIR="+shadowTarget) || !slices.Contains(got.Config.Env, "GIT_WORK_TREE=/workspace") {
		t.Fatalf("env = %v", got.Config.Env)
	}
	for _, kv := range []string{"GIT_CONFIG_COUNT=3", "GIT_CONFIG_KEY_1=user.name", "GIT_CONFIG_VALUE_1=MuniBot",
		"GIT_CONFIG_KEY_2=user.email", "GIT_CONFIG_VALUE_2=munibot@munibot.invalid"} {
		if !slices.Contains(got.Config.Env, kv) {
			t.Fatalf("env %v lacks bot git identity %q", got.Config.Env, kv)
		}
	}
	if err := m.removeShadow(name); err != nil {
		t.Fatal(err)
	}
	ro := spec
	ro.ReadOnly = true
	if got, err := m.buildCreate(ro); err != nil || len(got.HostConfig.Mounts) != 2 || got.Config.Labels[LabelGit] != "" {
		t.Fatalf("read-only sandbox: %v %+v", err, got.HostConfig.Mounts)
	}

	// A .git file pointing at another checkout's admin dir is refused.
	admin := filepath.Join(mirror, "worktrees", "w")
	if err := os.WriteFile(filepath.Join(admin, "gitdir"), []byte(filepath.Join(root, "other", ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.buildCreate(spec); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("foreign back-pointer err = %v", err)
	}
	// A .git file pointing outside the worktree root is refused.
	outside := realDir(t)
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+outside+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.buildCreate(spec); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("outside gitdir err = %v", err)
	}
	// A symlinked .git is refused.
	if err := os.Remove(filepath.Join(worktree, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(admin, filepath.Join(worktree, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.buildCreate(spec); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("symlinked .git err = %v", err)
	}
}

// sandboxGit runs Git the way a sandbox process would: with the per-sandbox
// Git dir, whose alternates name the mirror at its literal host path.
func sandboxGit(t *testing.T, shadow, worktree string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = worktree
	cmd.Env = append(os.Environ(), "GIT_DIR="+shadow, "GIT_WORK_TREE="+worktree, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestImportGitFastForwardsTaskBranchOnly(t *testing.T) {
	root := realDir(t)
	mirror, worktree := gitLinkedWorktree(t, root)
	m := newTestManager(t, nopEngine{}, Options{WorktreeRoot: root})
	spec := ports.SandboxSpec{Owner: testOwner(), Image: testImageRef, WorktreePath: worktree}
	mirrorRef := func(ref string) string {
		out, err := runGit(context.Background(), "--git-dir", mirror, "rev-parse", ref)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	base, main := mirrorRef("refs/heads/munibot/task/x"), mirrorRef("refs/heads/main")

	got, err := m.buildCreate(spec)
	if err != nil {
		t.Fatal(err)
	}
	name := got.Config.Labels[LabelGit]
	shadow := filepath.Join(m.shadowDir(name), "git")
	if err := os.WriteFile(filepath.Join(worktree, "f.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sandboxGit(t, shadow, worktree, "add", "f.txt")
	sandboxGit(t, shadow, worktree, "commit", "-q", "-m", "work")
	head := sandboxGit(t, shadow, worktree, "rev-parse", "HEAD")
	// Refs outside the task branch never reach the mirror.
	sandboxGit(t, shadow, worktree, "update-ref", "refs/heads/main", head)
	if mirrorRef("refs/heads/munibot/task/x") != base {
		t.Fatal("mirror changed before import")
	}
	for range 2 {
		if err := m.importGit(context.Background(), name); err != nil {
			t.Fatal(err)
		}
	}
	if mirrorRef("refs/heads/munibot/task/x") != head || mirrorRef("refs/heads/main") != main {
		t.Fatal("import did not fast-forward only the task branch")
	}
	if out, err := runGit(context.Background(), "-C", worktree, "status", "--porcelain"); err != nil || out != "" {
		t.Fatalf("host worktree status = %q %v", out, err)
	}

	// A rewritten (non-fast-forward) task branch is refused.
	got, err = m.buildCreate(spec)
	if err != nil {
		t.Fatal(err)
	}
	name = got.Config.Labels[LabelGit]
	shadow = filepath.Join(m.shadowDir(name), "git")
	sandboxGit(t, shadow, worktree, "update-ref", "refs/heads/munibot/task/x", base)
	sandboxGit(t, shadow, worktree, "commit", "-q", "--allow-empty", "-m", "rewrite")
	if err := m.importGit(context.Background(), name); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("non-fast-forward import err = %v", err)
	}
	// A symlinked task ref is refused.
	ref := filepath.Join(shadow, "refs", "heads", "munibot", "task", "x")
	if err := os.Remove(ref); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mirror, "refs", "heads", "main"), ref); err != nil {
		t.Fatal(err)
	}
	if err := m.importGit(context.Background(), name); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("symlinked ref import err = %v", err)
	}
	if mirrorRef("refs/heads/munibot/task/x") != head {
		t.Fatal("refused import changed the mirror")
	}
}

func TestBuildCreateChatSandbox(t *testing.T) {
	credRoot := realDir(t)
	subdir(t, credRoot, "acct1")
	m := newTestManager(t, nopEngine{}, Options{
		Credentials: map[string]CredentialHome{"claude": {Root: credRoot, Target: "/home/worker/.claude"}},
	})
	full := testOwner()
	owner := ports.ResourceOwner{WorkspaceID: full.WorkspaceID, RunID: full.RunID}
	got, err := m.buildCreate(ports.SandboxSpec{Owner: owner, Image: testImageRef, Provider: "claude", CredentialRef: "acct1"})
	if err != nil {
		t.Fatal(err)
	}
	hc, cfg := got.HostConfig, got.Config
	if len(hc.Mounts) != 1 || hc.Mounts[0].Target != "/home/worker/.claude" || !hc.Mounts[0].ReadOnly {
		t.Fatalf("chat sandbox must mount only the credential home read-only: %+v", hc.Mounts)
	}
	if _, ok := hc.Tmpfs["/workspace"]; !ok {
		t.Fatalf("chat working directory is not scratch tmpfs: %v", hc.Tmpfs)
	}
	if cfg.Labels[LabelOwnerKind] != OwnerKindChat || cfg.Labels[LabelJob] != "" {
		t.Fatalf("labels = %v", cfg.Labels)
	}
	if o, ok := ownerFromLabels(cfg.Labels); !ok || o != owner {
		t.Fatalf("owner = %+v, %v", o, ok)
	}
	for name, labels := range map[string]map[string]string{
		"chat with job":    {LabelOwnerKind: OwnerKindChat, LabelWorkspace: owner.WorkspaceID.String(), LabelRun: owner.RunID.String(), LabelJob: full.JobID.String()},
		"chat without run": {LabelOwnerKind: OwnerKindChat, LabelWorkspace: owner.WorkspaceID.String()},
		"unknown kind":     {LabelOwnerKind: "other", LabelWorkspace: owner.WorkspaceID.String(), LabelRun: owner.RunID.String()},
	} {
		if _, ok := ownerFromLabels(labels); ok {
			t.Errorf("%s: malformed attribution accepted", name)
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

func TestExecAttachFailureKillsSandbox(t *testing.T) {
	e := &createEngine{managed: true, attachErr: errors.New("connection reset")}
	m := newTestManager(t, e, Options{})
	if _, err := m.Exec(context.Background(), "sb", ports.ExecSpec{Argv: []string{"true"}}); err == nil || e.kills != 1 {
		t.Fatalf("err = %v kills = %d", err, e.kills)
	}
	e.killErr = errors.New("engine down")
	if _, err := m.Exec(context.Background(), "sb", ports.ExecSpec{Argv: []string{"true"}}); !errors.Is(err, ErrCleanupUncertain) {
		t.Fatalf("err = %v, want cleanup uncertain", err)
	}
}

func TestWaitReportsCleanupUncertainWhenExitUnconfirmed(t *testing.T) {
	e := &createEngine{managed: true, inspectErr: errors.New("engine down"), killErr: errors.New("engine down")}
	m := newTestManager(t, e, Options{})
	conn, peer := net.Pipe()
	_ = peer.Close()
	p := &process{
		l: m.Launcher("sb"), execID: "exec", hijack: &client.HijackedResponse{Conn: conn},
		copied: make(chan struct{}), done: make(chan struct{}),
	}
	close(p.copied)
	if err := p.Wait(); !errors.Is(err, ErrCleanupUncertain) || !errors.Is(err, workers.ErrSessionFailed) {
		t.Fatalf("wait err = %v", err)
	}
	if err := p.Kill(); err == nil {
		t.Fatal("kill reported success while the engine is down")
	}
	e.killErr = nil
	if err := p.Kill(); err != nil {
		t.Fatalf("retried kill: %v", err)
	}
	if e.kills != 3 {
		t.Fatalf("kills = %d, want 3", e.kills)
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

// createEngine fakes the calls made by CreateSandbox and exec startup.
type createEngine struct {
	Engine
	internal, managed, created bool
	proxies                    int
	started, removed           bool
	attachErr, inspectErr      error
	killErr                    error
	kills                      int
}

func (e *createEngine) NetworkInspect(context.Context, string, client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	return client.NetworkInspectResult{Network: network.Inspect{Network: network.Network{Internal: e.internal}}}, nil
}

func (e *createEngine) ContainerCreate(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if o.Config.Labels[LabelEgressProxy] != "" {
		e.proxies++
		return client.ContainerCreateResult{ID: "proxy"}, nil
	}
	e.created = true
	return client.ContainerCreateResult{ID: "sb"}, nil
}

func (e *createEngine) NetworkConnect(context.Context, string, client.NetworkConnectOptions) (client.NetworkConnectResult, error) {
	return client.NetworkConnectResult{}, nil
}

func (e *createEngine) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	return client.ImageInspectResult{InspectResponse: image.InspectResponse{ID: "sha256:proxy"}}, nil
}

func (e *createEngine) ContainerStart(context.Context, string, client.ContainerStartOptions) (client.ContainerStartResult, error) {
	e.started = true
	return client.ContainerStartResult{}, nil
}

func (e *createEngine) ContainerRemove(context.Context, string, client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	e.removed = true
	return client.ContainerRemoveResult{}, nil
}

func (e *createEngine) ContainerInspect(_ context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if strings.HasSuffix(id, "-egress-proxy") {
		return client.ContainerInspectResult{}, cerrdefs.ErrNotFound
	}
	labels := map[string]string{LabelManaged: "true", LabelInstance: "default"}
	return client.ContainerInspectResult{Container: container.InspectResponse{
		Config: &container.Config{Labels: labels},
		State:  &container.State{Running: e.managed},
	}}, nil
}

func (e *createEngine) ContainerKill(context.Context, string, client.ContainerKillOptions) (client.ContainerKillResult, error) {
	e.kills++
	return client.ContainerKillResult{}, e.killErr
}

func (e *createEngine) ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error) {
	return client.ExecCreateResult{ID: "exec"}, nil
}

func (e *createEngine) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	return client.ExecAttachResult{}, e.attachErr
}

func (e *createEngine) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return client.ExecInspectResult{}, e.inspectErr
}

func TestBuildCreateMountsPerAccountCredentialHome(t *testing.T) {
	root := realDir(t)
	worktree := subdir(t, root, "worktrees/w1")
	home := subdir(t, realDir(t), "claude/main")
	m := newTestManager(t, nopEngine{}, Options{
		WorktreeRoot: root,
		AccountCredentials: map[string]AccountCredential{
			"claude-main": {Provider: "claude-code", Home: home, Target: "/run/munibot/credentials/claude"},
			"codex-main":  {Provider: "codex", Home: filepath.Join(filepath.Dir(home), "missing")},
			"bad-home":    {Provider: "claude-code", Home: worktree, Target: "/run/x"},
		},
	})
	spec := ports.SandboxSpec{Owner: testOwner(), Image: testImageRef, WorktreePath: worktree, Provider: "claude-code", CredentialRef: "claude-main"}
	got, err := m.buildCreate(spec)
	if err != nil {
		t.Fatal(err)
	}
	mounts := got.HostConfig.Mounts
	if c := mounts[len(mounts)-1]; c.Source != home || c.Target != "/run/munibot/credentials/claude" || !c.ReadOnly {
		t.Fatalf("credential mount = %+v", c)
	}
	// An account without a mount target gets no credentials, even when its
	// home does not exist yet.
	spec.Provider, spec.CredentialRef = "codex", "codex-main"
	if got, err = m.buildCreate(spec); err != nil || len(got.HostConfig.Mounts) != 1 || got.Config.Labels[LabelProvider] != "codex" {
		t.Fatalf("no-mount account: %v %+v", err, got.HostConfig.Mounts)
	}
	for name, s := range map[string]ports.SandboxSpec{
		"other provider":    {Provider: "codex", CredentialRef: "claude-main"},
		"home in worktrees": {Provider: "claude-code", CredentialRef: "bad-home"},
	} {
		s.Owner, s.Image, s.WorktreePath = testOwner(), testImageRef, worktree
		if _, err := m.buildCreate(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := NewManager(nopEngine{}, Options{WorktreeRoot: root, AccountCredentials: map[string]AccountCredential{"a": {Provider: "x", Home: "rel"}}}); err == nil {
		t.Error("relative account home accepted")
	}
	nested := map[string]AccountCredential{"a": {Provider: "x", Home: home}, "b": {Provider: "x", Home: filepath.Join(home, "b")}}
	if _, err := NewManager(nopEngine{}, Options{WorktreeRoot: root, AccountCredentials: nested}); err == nil {
		t.Error("nested account homes accepted")
	}
	// A symlink alias of another account's home is refused when binding.
	alias := filepath.Join(realDir(t), "alias")
	if err := os.Symlink(filepath.Dir(home), alias); err != nil {
		t.Fatal(err)
	}
	m = newTestManager(t, nopEngine{}, Options{WorktreeRoot: root, AccountCredentials: map[string]AccountCredential{
		"claude-main": {Provider: "claude-code", Home: home, Target: "/run/a"},
		"alias":       {Provider: "claude-code", Home: alias, Target: "/run/b"},
	}})
	spec = ports.SandboxSpec{Owner: testOwner(), Image: testImageRef, WorktreePath: worktree, Provider: "claude-code", CredentialRef: "alias"}
	if _, err := m.buildCreate(spec); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Errorf("aliased account home err = %v", err)
	}
}
