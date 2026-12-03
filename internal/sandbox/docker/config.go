package docker

import (
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/sandbox/egress"
)

// Container labels used to attribute sandboxes for reconciliation.
const (
	LabelManaged   = "io.munibot.managed"
	LabelInstance  = "io.munibot.instance"
	LabelWorkspace = "io.munibot.workspace"
	LabelJob       = "io.munibot.job"
	LabelSubtask   = "io.munibot.subtask"
	LabelRun       = "io.munibot.run"
	LabelProvider  = "io.munibot.provider"
	LabelNetwork   = "io.munibot.network"
	// LabelAllowedHosts lists the requested egress hosts, comma separated.
	// The managed egress proxy enforces them (see Egress).
	LabelAllowedHosts = "io.munibot.allowed-hosts"
	// LabelEgressProxy marks this instance's managed egress proxy container;
	// LabelEgressConfig records the configuration it was created with.
	LabelEgressProxy  = "io.munibot.egress-proxy"
	LabelEgressConfig = "io.munibot.egress-config"
	// LabelEgressNetwork names an allowlist sandbox's private egress
	// network on the sandbox container, and marks that network with the
	// owning instance.
	LabelEgressNetwork = "io.munibot.egress-network"
	// LabelEgressProbe marks the short-lived egress readiness probe.
	LabelEgressProbe = "io.munibot.egress-probe"
	// LabelGit names a writable sandbox's per-sandbox Git metadata, whose
	// task-branch commits are imported into the mirror on stop.
	LabelGit = "io.munibot.git"
	// LabelOwnerKind distinguishes sandboxes that belong to no job. It is
	// absent on job sandboxes; OwnerKindChat marks a chat turn's sandbox,
	// attributed to its workspace and chat run only.
	LabelOwnerKind = "io.munibot.owner-kind"
)

// OwnerKindChat is the LabelOwnerKind value of a chat turn's sandbox.
const OwnerKindChat = "chat"

// CredentialHome locates one provider's isolated per-account credential
// homes. The account home for CredentialRef r is Root/r on the host and is
// mounted read-only at Target in the container.
type CredentialHome struct {
	Root   string
	Target string
}

// AccountCredential is one provider account's own isolated credential home,
// for accounts whose homes do not share a per-provider root. Home is the
// account's host directory; it is resolved when a sandbox is created, so it
// need not exist (be logged in) at construction. Target is the mount point
// in the container; empty mounts no credentials for the account. The mount
// is read-only unless Writable is set, for a CLI that must persist refreshed
// tokens in its home (Codex).
type AccountCredential struct {
	Provider string
	Home     string
	Target   string
	Writable bool
}

// Egress configures NetworkAllowlist sandboxes. Docker cannot filter by
// host name, so the manager runs an allowlisting forward proxy (see
// internal/sandbox/egress and deploy/egress-proxy) as the only route out.
// Each allowlist sandbox gets its own Docker network, created with
// --internal (no route out), IPv6 disabled, and no host-side bridge address,
// shared only with the proxy; so sandboxes cannot reach each other or the
// host. The proxy joins every such network under ProxyURL's host name as an
// alias, plus OutboundNetwork for upstream access, and permits only
// AllowedHosts. Without Network and ProxyURL, allowlist requests fail closed.
type Egress struct {
	// Network is the name prefix of the per-sandbox egress networks the
	// manager creates and removes ("<Network>-<sandbox suffix>").
	Network string
	// ProxyURL is exported as HTTP(S)_PROXY. It must be http://<name>:<port>
	// without credentials; <name> becomes the proxy's alias on Network.
	ProxyURL string
	// AllowedHosts is the proxy's allowlist: host names, optionally "*."
	// wildcards or ":port" (default port 443). Empty denies all egress.
	// A sandbox may request only hosts from this list.
	AllowedHosts []string
	// DenyCIDRs are extra IPv4 or IPv6 prefixes the proxy refuses, for
	// internal networks that use globally routable addresses.
	DenyCIDRs []string
	// ProxyImage is the locally present proxy image, built from
	// deploy/egress-proxy. It is never pulled. Default DefaultProxyImage.
	ProxyImage string
	// OutboundNetwork gives the proxy its route out. Default "bridge".
	OutboundNetwork string
	// AllowPrivateDestinations lets the proxy reach allowlisted names that
	// resolve to private or other non-public addresses. Tests only.
	AllowPrivateDestinations bool
}

// DefaultProxyImage is the image built by
// "docker build -f deploy/egress-proxy/Dockerfile -t munibot-egress-proxy:local .".
const DefaultProxyImage = "munibot-egress-proxy:local"

// Options configures a Manager. Zero values select hardened defaults.
type Options struct {
	// WorktreeRoot is the worktree manager's root (holding mirrors/ and
	// worktrees/). Sandbox worktrees and their Git metadata must resolve
	// inside it. Required.
	WorktreeRoot string
	// Instance scopes labels so several daemons sharing one Docker engine
	// reconcile only their own sandboxes. Default "default".
	Instance string
	// User is the numeric "uid:gid" processes run as. Root is rejected.
	// Default "1000:1000" (the worker image's "worker" user).
	User string
	// WorkspaceDir is where the worktree is mounted. Default "/workspace".
	WorkspaceDir string
	// HomeDir is the user's tmpfs-backed home. Default "/home/worker".
	HomeDir string
	// GitUserName and GitUserEmail are the Git identity sandbox processes
	// commit with, so an implementer's plain "git commit" works. Defaults
	// "MuniBot" and "munibot@munibot.invalid".
	GitUserName, GitUserEmail string
	// TmpfsSize bounds each of /tmp and HomeDir (Docker size syntax).
	// Tmpfs usage counts toward the memory limit. Default "1g".
	TmpfsSize string
	// Keepalive is the container's idle entrypoint; it runs under the
	// Docker init process. Default ["sleep", "infinity"].
	Keepalive []string
	// Credentials maps provider IDs to isolated credential homes. A
	// provider without an entry cannot run in a sandbox with credentials.
	// Each Root must exist.
	Credentials map[string]CredentialHome
	// AccountCredentials maps credential references (account IDs) to
	// per-account homes. An entry for a sandbox's CredentialRef takes
	// precedence over Credentials; its Provider must match the sandbox's.
	AccountCredentials map[string]AccountCredential
	// Egress enables NetworkAllowlist; see Egress.
	Egress Egress
	// DefaultLimits replaces zero fields of SandboxSpec.Limits. Default
	// 2 CPUs, 4096 MiB, 1024 PIDs.
	DefaultLimits ports.SandboxLimits
	// DockerSocket is the host engine socket path that must never be
	// mounted. Default: DOCKER_HOST's unix path, else /var/run/docker.sock.
	DockerSocket string
	Logger       *slog.Logger
}

const (
	defaultInstance  = "default"
	defaultUser      = "1000:1000"
	defaultWorkspace = "/workspace"
	defaultHome      = "/home/worker"
	defaultGitName   = "MuniBot"
	defaultGitEmail  = "munibot@munibot.invalid"
	defaultTmpfsSize = "1g"
	maxAllowedHosts  = 64

	minCPUs, maxCPUs     = 0.01, 512
	minMemMiB, maxMemMiB = 16, 1 << 22
	minPIDs, maxPIDs     = 16, 1 << 22
)

var (
	safeSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	hostPattern = regexp.MustCompile(`^(\*\.)?[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	// proxyAlias is a DNS label sequence usable as a Docker network alias;
	proxyAlias  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
	envName     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	sizePattern = regexp.MustCompile(`^[0-9]+[kmgKMG]?$`)
	// digestRef requires an image reference pinned by content digest.
	digestRef = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]*@sha256:[a-f0-9]{64}$`)
	// unsafeNetworks are engine network modes that bypass the egress proxy
	// or share another namespace.
	unsafeNetworks = []string{"host", "bridge", "default", "none", "nat"}
)

type uidGID struct{ uid, gid int }

// resolved holds symlink-resolved roots computed once at construction.
type resolved struct {
	ids          uidGID
	worktreeRoot string
	credRoots    map[string]string
}

func (o Options) withDefaults() (Options, resolved, error) {
	var r resolved
	invalid := func(format string, args ...any) (Options, resolved, error) {
		return o, r, fmt.Errorf(format+": %w", append(args, domain.ErrInvalid)...)
	}
	if o.Instance == "" {
		o.Instance = defaultInstance
	}
	if !safeSegment.MatchString(o.Instance) {
		return invalid("sandbox instance %q", o.Instance)
	}
	if o.User == "" {
		o.User = defaultUser
	}
	ids, err := parseUser(o.User)
	if err != nil {
		return o, r, err
	}
	r.ids = ids
	if o.WorkspaceDir == "" {
		o.WorkspaceDir = defaultWorkspace
	}
	if o.HomeDir == "" {
		o.HomeDir = defaultHome
	}
	if o.GitUserName == "" {
		o.GitUserName = defaultGitName
	}
	if o.GitUserEmail == "" {
		o.GitUserEmail = defaultGitEmail
	}
	if strings.ContainsAny(o.GitUserName+o.GitUserEmail, "\x00\n<>") {
		return invalid("sandbox git identity %q <%s>", o.GitUserName, o.GitUserEmail)
	}
	for _, dir := range []string{o.WorkspaceDir, o.HomeDir} {
		if !isCleanAbs(dir) || dir == "/" {
			return invalid("sandbox container path %q must be a clean absolute path", dir)
		}
	}
	if o.TmpfsSize == "" {
		o.TmpfsSize = defaultTmpfsSize
	}
	if !sizePattern.MatchString(o.TmpfsSize) {
		return invalid("sandbox tmpfs size %q", o.TmpfsSize)
	}
	if len(o.Keepalive) == 0 {
		o.Keepalive = []string{"sleep", "infinity"}
	}
	o.DefaultLimits = fillLimits(o.DefaultLimits, ports.SandboxLimits{CPUs: 2, MemoryMiB: 4096, PIDs: 1024})
	if err := validateLimits(o.DefaultLimits); err != nil {
		return o, r, err
	}
	if o.DockerSocket == "" {
		o.DockerSocket = dockerSocketFromEnv()
	}
	if r.worktreeRoot, err = realRoot(o.WorktreeRoot); err != nil {
		return o, r, fmt.Errorf("sandbox worktree root: %w", err)
	}
	r.credRoots = make(map[string]string, len(o.Credentials))
	for provider, home := range o.Credentials {
		if !safeSegment.MatchString(provider) || !isCleanAbs(home.Target) || home.Target == "/" {
			return invalid("credential home for provider %q needs a clean absolute target", provider)
		}
		root, err := realRoot(home.Root)
		if err != nil {
			return o, r, fmt.Errorf("credential root for provider %q: %w", provider, err)
		}
		if overlaps(root, r.worktreeRoot) {
			return o, r, fmt.Errorf("credential root for provider %q overlaps the worktree root: %w", provider, domain.ErrPermissionDenied)
		}
		r.credRoots[provider] = root
	}
	for ref, a := range o.AccountCredentials {
		if !safeSegment.MatchString(ref) || !safeSegment.MatchString(a.Provider) || !isCleanAbs(a.Home) || a.Home == "/" ||
			(a.Target != "" && (!isCleanAbs(a.Target) || a.Target == "/")) {
			return invalid("credential home for account %q needs a provider, a clean absolute home and target", ref)
		}
		for other, b := range o.AccountCredentials {
			if other != ref && overlaps(a.Home, b.Home) {
				return invalid("credential homes for accounts %q and %q must not overlap", ref, other)
			}
		}
		for provider, home := range o.Credentials {
			if overlaps(a.Home, home.Root) {
				return invalid("credential home for account %q overlaps the credential root for provider %q", ref, provider)
			}
		}
	}
	if o.Egress.Network != "" || o.Egress.ProxyURL != "" {
		n := o.Egress.Network
		if !safeSegment.MatchString(n) || len(n) > 64 || slices.Contains(unsafeNetworks, strings.ToLower(n)) {
			return invalid("egress network prefix %q must be a short Docker network name", n)
		}
		u, err := url.Parse(o.Egress.ProxyURL)
		if err != nil || u.User != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return invalid("egress proxy URL must be an http(s) URL without credentials")
		}
		if u.Scheme != "http" || !proxyAlias.MatchString(u.Hostname()) || net.ParseIP(u.Hostname()) != nil || u.Port() == "" || (u.Path != "" && u.Path != "/") {
			return invalid("egress proxy URL must be http://<name>:<port>; the managed proxy serves plain HTTP under that network alias")
		}
		if _, err := egress.ParseAllowlist(o.Egress.AllowedHosts); err != nil {
			return invalid("egress allowed hosts: %v", err)
		}
		for _, c := range o.Egress.DenyCIDRs {
			p, err := netip.ParsePrefix(c)
			if err != nil {
				return invalid("egress deny CIDR %q: %v", c, err)
			}
			if p.Addr().Is4In6() {
				return invalid("egress deny CIDR %q is an IPv4-mapped IPv6 prefix; write the IPv4 CIDR instead", c)
			}
		}
		if o.Egress.ProxyImage == "" {
			o.Egress.ProxyImage = DefaultProxyImage
		}
		if o.Egress.OutboundNetwork == "" {
			o.Egress.OutboundNetwork = "bridge"
		}
		on := strings.ToLower(o.Egress.OutboundNetwork)
		if on == strings.ToLower(n) || on == "host" || on == "none" || strings.Contains(on, ":") {
			return invalid("egress outbound network %q must be a separate network with a route out", o.Egress.OutboundNetwork)
		}
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o, r, nil
}

func parseUser(user string) (uidGID, error) {
	u, g, ok := strings.Cut(user, ":")
	uid, err1 := strconv.Atoi(u)
	gid, err2 := strconv.Atoi(g)
	if !ok || err1 != nil || err2 != nil || uid < 0 || gid < 0 {
		return uidGID{}, fmt.Errorf("sandbox user must be numeric uid:gid: %w", domain.ErrInvalid)
	}
	if uid == 0 || gid == 0 {
		return uidGID{}, fmt.Errorf("sandbox user must not be root: %w", domain.ErrInvalid)
	}
	return uidGID{uid, gid}, nil
}

func dockerSocketFromEnv() string {
	if host := os.Getenv("DOCKER_HOST"); strings.HasPrefix(host, "unix://") {
		return strings.TrimPrefix(host, "unix://")
	}
	return "/var/run/docker.sock"
}

func isCleanAbs(p string) bool { return path.IsAbs(p) && path.Clean(p) == p }

// realRoot resolves an operator-configured root directory once.
func realRoot(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("root must be an absolute path: %w", domain.ErrInvalid)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("resolve root: %w", domain.ErrInvalid)
	}
	if info, err := os.Stat(real); err != nil || !info.IsDir() || real == string(filepath.Separator) {
		return "", fmt.Errorf("root must be a directory other than /: %w", domain.ErrInvalid)
	}
	return real, nil
}

func fillLimits(l, defaults ports.SandboxLimits) ports.SandboxLimits {
	if l.CPUs == 0 {
		l.CPUs = defaults.CPUs
	}
	if l.MemoryMiB == 0 {
		l.MemoryMiB = defaults.MemoryMiB
	}
	if l.PIDs == 0 {
		l.PIDs = defaults.PIDs
	}
	return l
}

// validateLimits checks effective limits, so the engine conversions (nano
// CPUs, bytes) are positive and cannot overflow.
func validateLimits(l ports.SandboxLimits) error {
	if math.IsNaN(l.CPUs) || l.CPUs < minCPUs || l.CPUs > maxCPUs ||
		l.MemoryMiB < minMemMiB || l.MemoryMiB > maxMemMiB || l.PIDs < minPIDs || l.PIDs > maxPIDs {
		return fmt.Errorf("sandbox limits out of range (cpus %v-%v, memory %d-%d MiB, pids %d-%d): %w",
			minCPUs, maxCPUs, minMemMiB, maxMemMiB, minPIDs, maxPIDs, domain.ErrInvalid)
	}
	return nil
}

// buildCreate validates spec and translates it into a hardened container
// definition. It performs host filesystem checks but no Docker calls.
func (m *Manager) buildCreate(spec ports.SandboxSpec) (client.ContainerCreateOptions, error) {
	var zero client.ContainerCreateOptions
	o := m.opts
	if !digestRef.MatchString(spec.Image) {
		return zero, fmt.Errorf("sandbox image must be pinned by digest (name@sha256:...): %w", domain.ErrInvalid)
	}
	// A jobless owner is a chat turn's sandbox: it is
	// attributed to its chat run and mounts no repository.
	chat := spec.Owner.JobID.IsZero()
	switch {
	case spec.Owner.WorkspaceID.IsZero():
		return zero, fmt.Errorf("sandbox owner needs a workspace ID: %w", domain.ErrInvalid)
	case chat && (spec.Owner.RunID.IsZero() || !spec.Owner.SubtaskID.IsZero()):
		return zero, fmt.Errorf("sandbox owner needs a job ID, or only a run ID for a chat sandbox: %w", domain.ErrInvalid)
	case chat && spec.WorktreePath != "":
		return zero, fmt.Errorf("chat sandboxes mount no repository: %w", domain.ErrInvalid)
	}
	if spec.Limits.CPUs < 0 || spec.Limits.MemoryMiB < 0 || spec.Limits.PIDs < 0 {
		return zero, fmt.Errorf("sandbox limits must not be negative: %w", domain.ErrInvalid)
	}
	limits := fillLimits(spec.Limits, o.DefaultLimits)
	if err := validateLimits(limits); err != nil {
		return zero, err
	}
	var mounts []mount.Mount
	var linked *linkedGit
	if !chat {
		worktree, err := m.hostDir(spec.WorktreePath, m.res.worktreeRoot)
		if err != nil {
			return zero, fmt.Errorf("sandbox worktree: %w", err)
		}
		mounts = append(mounts, bind(worktree, o.WorkspaceDir, spec.ReadOnly))
		gitMounts, l, err := m.gitMounts(worktree)
		if err != nil {
			return zero, fmt.Errorf("sandbox worktree git metadata: %w", err)
		}
		mounts, linked = append(mounts, gitMounts...), l
	}
	name := "munibot-" + newSuffix()

	labels := map[string]string{
		LabelManaged:   "true",
		LabelInstance:  o.Instance,
		LabelWorkspace: spec.Owner.WorkspaceID.String(),
		LabelNetwork:   string(ports.NetworkNone),
	}
	if chat {
		labels[LabelOwnerKind] = OwnerKindChat
	} else {
		labels[LabelJob] = spec.Owner.JobID.String()
	}
	if !spec.Owner.SubtaskID.IsZero() {
		labels[LabelSubtask] = spec.Owner.SubtaskID.String()
	}
	if !spec.Owner.RunID.IsZero() {
		labels[LabelRun] = spec.Owner.RunID.String()
	}

	if acct, ok := o.AccountCredentials[spec.CredentialRef]; ok && spec.CredentialRef != "" {
		if spec.Provider != acct.Provider {
			return zero, fmt.Errorf("credential reference belongs to another provider: %w", domain.ErrPermissionDenied)
		}
		if acct.Target != "" {
			src, err := m.accountHome(acct.Home)
			if err != nil {
				return zero, fmt.Errorf("credential home for provider %q: %w", spec.Provider, err)
			}
			mounts = append(mounts, bind(src, acct.Target, !acct.Writable))
		}
		labels[LabelProvider] = spec.Provider
	} else if spec.Provider != "" {
		root, ok := m.res.credRoots[spec.Provider]
		if !ok {
			return zero, fmt.Errorf("provider %q has no isolated credential home for sandbox execution: %w", spec.Provider, domain.ErrFailedPrecondition)
		}
		if !safeSegment.MatchString(spec.CredentialRef) {
			return zero, fmt.Errorf("credential reference must be a single safe path segment: %w", domain.ErrInvalid)
		}
		src, err := m.hostDir(filepath.Join(root, spec.CredentialRef), root)
		if err != nil {
			return zero, fmt.Errorf("credential home for provider %q: %w", spec.Provider, err)
		}
		mounts = append(mounts, bind(src, o.Credentials[spec.Provider].Target, true))
		labels[LabelProvider] = spec.Provider
	} else if spec.CredentialRef != "" {
		return zero, fmt.Errorf("credential reference without provider: %w", domain.ErrInvalid)
	}

	// The worktree is owned by the host user; git's ownership check would
	// otherwise refuse it. The sandbox already treats the repo as untrusted.
	// The bot identity lets implementers commit; as command-line-level
	// config, an explicit "git -c user.name=..." still overrides it.
	env := []string{"HOME=" + o.HomeDir, "GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*",
		"GIT_CONFIG_KEY_1=user.name", "GIT_CONFIG_VALUE_1=" + o.GitUserName,
		"GIT_CONFIG_KEY_2=user.email", "GIT_CONFIG_VALUE_2=" + o.GitUserEmail}
	networkMode := container.NetworkMode("none")
	switch spec.Network {
	case "", ports.NetworkNone:
		if len(spec.AllowedHosts) > 0 {
			return zero, fmt.Errorf("allowed hosts require the allowlist network policy: %w", domain.ErrInvalid)
		}
	case ports.NetworkAllowlist:
		if o.Egress.Network == "" {
			return zero, fmt.Errorf("allowlist egress needs a configured internal egress network and proxy: %w", domain.ErrFailedPrecondition)
		}
		if len(spec.AllowedHosts) > maxAllowedHosts {
			return zero, fmt.Errorf("too many allowed hosts: %w", domain.ErrInvalid)
		}
		for _, h := range spec.AllowedHosts {
			if !hostPattern.MatchString(h) {
				return zero, fmt.Errorf("allowed host %q: %w", h, domain.ErrInvalid)
			}
			if !slices.ContainsFunc(o.Egress.AllowedHosts, func(a string) bool { return strings.EqualFold(a, h) }) {
				return zero, fmt.Errorf("allowed host %q is not on the egress proxy allowlist: %w", h, domain.ErrFailedPrecondition)
			}
		}
		netName := o.Egress.Network + "-" + strings.TrimPrefix(name, "munibot-")
		networkMode = container.NetworkMode(netName)
		labels[LabelEgressNetwork] = netName
		labels[LabelNetwork] = string(ports.NetworkAllowlist)
		labels[LabelAllowedHosts] = strings.Join(spec.AllowedHosts, ",")
		p := o.Egress.ProxyURL
		env = append(env, "HTTP_PROXY="+p, "HTTPS_PROXY="+p, "http_proxy="+p, "https_proxy="+p,
			"NO_PROXY=localhost,127.0.0.1,::1", "no_proxy=localhost,127.0.0.1,::1")
	default:
		return zero, fmt.Errorf("unknown network policy %q: %w", spec.Network, domain.ErrInvalid)
	}

	// Created last, after every other check, so a refused spec leaves none.
	if linked != nil && !spec.ReadOnly {
		shadow, err := m.shadowGit(name, *linked)
		if err != nil {
			return zero, fmt.Errorf("sandbox git metadata: %w", err)
		}
		mounts = append(mounts, bind(shadow, shadowTarget, false))
		labels[LabelGit] = name
		env = append(env, "GIT_DIR="+shadowTarget, "GIT_WORK_TREE="+o.WorkspaceDir)
	}

	var dns []netip.Addr
	var dnsSearch []string
	var sysctls map[string]string
	if spec.Network == ports.NetworkAllowlist {
		// Docker's embedded resolver still answers for the proxy alias;
		// pointing its upstream at the sandbox's own loopback refuses every
		// other name, so DNS cannot be used to tunnel out.
		dns = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
		// "." drops the host's search domains, so bare names like the proxy
		// alias are looked up as given.
		dnsSearch = []string{"."}
		// No IPv6, so not even link-local addresses reach the host bridge.
		sysctls = map[string]string{"net.ipv6.conf.all.disable_ipv6": "1", "net.ipv6.conf.default.disable_ipv6": "1"}
	}
	memory := limits.MemoryMiB << 20
	pids := limits.PIDs
	init := true
	stopTimeout := 10
	tmpfsOpts := "rw,nosuid,nodev,size=" + o.TmpfsSize
	ug := m.res.ids
	tmpfs := map[string]string{
		"/tmp":    tmpfsOpts + ",mode=1777",
		o.HomeDir: fmt.Sprintf("%s,mode=0700,uid=%d,gid=%d", tmpfsOpts, ug.uid, ug.gid),
	}
	if chat {
		// A chat sandbox's working directory is private scratch.
		tmpfs[o.WorkspaceDir] = fmt.Sprintf("%s,mode=0700,uid=%d,gid=%d", tmpfsOpts, ug.uid, ug.gid)
	}

	return client.ContainerCreateOptions{
		Name: name,
		Config: &container.Config{
			Image:           spec.Image,
			Entrypoint:      slices.Clone(o.Keepalive),
			User:            o.User,
			WorkingDir:      o.WorkspaceDir,
			Env:             env,
			Labels:          labels,
			NetworkDisabled: networkMode == "none",
			StopTimeout:     &stopTimeout,
		},
		HostConfig: &container.HostConfig{
			NetworkMode:    networkMode,
			Mounts:         mounts,
			Privileged:     false,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			ReadonlyRootfs: true,
			IpcMode:        container.IPCModePrivate,
			Init:           &init,
			Tmpfs:          tmpfs,
			DNS:            dns,
			DNSSearch:      dnsSearch,
			Sysctls:        sysctls,
			Resources: container.Resources{
				NanoCPUs:   int64(math.Round(limits.CPUs * 1e9)),
				Memory:     memory,
				MemorySwap: memory,
				PidsLimit:  &pids,
			},
		},
	}, nil
}

func bind(src, target string, readOnly bool) mount.Mount {
	return mount.Mount{
		Type:        mount.TypeBind,
		Source:      src,
		Target:      target,
		ReadOnly:    readOnly,
		BindOptions: &mount.BindOptions{Propagation: mount.PropagationRPrivate},
	}
}

// hostDir resolves p once and requires the result to be an existing
// directory strictly inside root (already resolved). Callers bind the
// returned resolved path, never p, so a symlink cannot redirect the mount
// outside root after validation.
func (m *Manager) hostDir(p, root string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("path must be absolute: %w", domain.ErrInvalid)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", domain.ErrNotFound)
	}
	if real == root || !within(real, root) {
		return "", fmt.Errorf("path resolves outside its authorized root: %w", domain.ErrPermissionDenied)
	}
	info, err := os.Lstat(real)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("path is not a directory: %w", domain.ErrInvalid)
	}
	for _, sock := range m.socketPaths() {
		if within(sock, real) {
			return "", fmt.Errorf("refusing to mount a directory containing the Docker socket: %w", domain.ErrPermissionDenied)
		}
	}
	return real, nil
}

// accountHome resolves a per-account credential home at sandbox creation. It
// must be a real directory outside the worktree root that does not contain
// the Docker socket.
func (m *Manager) accountHome(home string) (string, error) {
	real, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", domain.ErrNotFound)
	}
	if info, err := os.Stat(real); err != nil || !info.IsDir() || real == string(filepath.Separator) {
		return "", fmt.Errorf("path is not a directory: %w", domain.ErrInvalid)
	}
	if overlaps(real, m.res.worktreeRoot) {
		return "", fmt.Errorf("credential home overlaps the worktree root: %w", domain.ErrPermissionDenied)
	}
	// Homes are checked again after resolving symlinks, so an alias cannot
	// expose another account's credentials.
	for _, a := range m.opts.AccountCredentials {
		if a.Home == home {
			continue
		}
		other, err := filepath.EvalSymlinks(a.Home)
		if err != nil {
			other = a.Home
		}
		if overlaps(real, other) {
			return "", fmt.Errorf("credential home overlaps another account's home: %w", domain.ErrPermissionDenied)
		}
	}
	for _, root := range m.res.credRoots {
		if overlaps(real, root) {
			return "", fmt.Errorf("credential home overlaps a provider credential root: %w", domain.ErrPermissionDenied)
		}
	}
	for _, sock := range m.socketPaths() {
		if within(sock, real) {
			return "", fmt.Errorf("refusing to mount a directory containing the Docker socket: %w", domain.ErrPermissionDenied)
		}
	}
	return real, nil
}

// linkedGit is a verified linked worktree layout.
type linkedGit struct {
	// worktree, gitdir and common are symlink-resolved host paths; commonLit
	// is the literal common dir path Git computes (and the mount target).
	worktree, gitdir, common, commonLit string
}

// gitMounts makes a linked worktree's Git metadata usable in the sandbox.
// A linked worktree's .git file points at <mirror>/worktrees/<name>, whose
// commondir names the mirror. The mirror (which contains that admin dir) is
// mounted read-only at the literal path Git will compute, so read-only Git
// commands work and the mirror itself is never written. Writable sandboxes
// additionally get per-sandbox Git metadata (see shadowGit). A worktree with
// a .git directory or no .git needs no extra mount and returns a nil layout;
// any other layout is refused.
func (m *Manager) gitMounts(worktree string) ([]mount.Mount, *linkedGit, error) {
	dotGit := filepath.Join(worktree, ".git")
	info, err := os.Lstat(dotGit)
	switch {
	case os.IsNotExist(err):
		return nil, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("inspect .git: %w", err)
	case info.IsDir():
		return nil, nil, nil
	case !info.Mode().IsRegular():
		return nil, nil, fmt.Errorf(".git must be a file or directory: %w", domain.ErrPermissionDenied)
	}
	content, err := readSmall(dotGit)
	if err != nil {
		return nil, nil, err
	}
	gitdirLit, ok := strings.CutPrefix(content, "gitdir: ")
	if !ok {
		return nil, nil, fmt.Errorf("malformed .git file: %w", domain.ErrInvalid)
	}
	if !filepath.IsAbs(gitdirLit) {
		gitdirLit = filepath.Join(worktree, gitdirLit)
	}
	gitdirLit = filepath.Clean(gitdirLit)
	gitdir, err := filepath.EvalSymlinks(gitdirLit)
	if err != nil || !within(gitdir, m.res.worktreeRoot) {
		return nil, nil, fmt.Errorf("worktree gitdir resolves outside the worktree root: %w", domain.ErrPermissionDenied)
	}
	commonRel, err := readSmall(filepath.Join(gitdir, "commondir"))
	if err != nil {
		return nil, nil, err
	}
	commonLit := commonRel
	if !filepath.IsAbs(commonLit) {
		commonLit = filepath.Join(gitdirLit, commonLit)
	}
	commonLit = filepath.Clean(commonLit)
	common, err := m.hostDir(commonLit, m.res.worktreeRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("worktree common dir: %w", err)
	}
	if filepath.Dir(gitdir) != filepath.Join(common, "worktrees") || overlaps(common, worktree) {
		return nil, nil, fmt.Errorf("unexpected linked worktree layout: %w", domain.ErrPermissionDenied)
	}
	// The admin dir must point back at this worktree, so a crafted .git
	// file cannot borrow another task's metadata.
	back, err := readSmall(filepath.Join(gitdir, "gitdir"))
	if err != nil {
		return nil, nil, err
	}
	if backReal, err := filepath.EvalSymlinks(back); err != nil || backReal != dotGit {
		return nil, nil, fmt.Errorf("worktree gitdir belongs to another checkout: %w", domain.ErrPermissionDenied)
	}
	// Git in the container follows the literal paths, so mount there. They
	// must stay under the configured root, away from system directories.
	if !within(commonLit, m.opts.WorktreeRoot) && !within(commonLit, m.res.worktreeRoot) {
		return nil, nil, fmt.Errorf("worktree common dir path is outside the worktree root: %w", domain.ErrPermissionDenied)
	}
	if filepath.Dir(gitdirLit) != filepath.Join(commonLit, "worktrees") {
		return nil, nil, fmt.Errorf("unexpected linked worktree layout: %w", domain.ErrPermissionDenied)
	}
	target := filepath.ToSlash(commonLit)
	reserved := []string{m.opts.WorkspaceDir, m.opts.HomeDir, "/proc", "/sys", "/dev", "/etc", "/usr", "/bin", "/sbin", "/lib", "/lib64", "/run", "/var/run"}
	for _, home := range m.opts.Credentials {
		reserved = append(reserved, home.Target)
	}
	for _, a := range m.opts.AccountCredentials {
		if a.Target != "" {
			reserved = append(reserved, a.Target)
		}
	}
	reserved = append(reserved, shadowTarget)
	for _, r := range reserved {
		if overlaps(target, r) {
			return nil, nil, fmt.Errorf("worktree common dir %q collides with sandbox path %q: %w", target, r, domain.ErrPermissionDenied)
		}
	}
	return []mount.Mount{bind(common, target, true)}, &linkedGit{worktree: worktree, gitdir: gitdir, common: common, commonLit: target}, nil
}

// readSmall reads a short Git pointer file without following a final
// symlink and returns its first line.
func readSmall(p string) (string, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return "", fmt.Errorf("read git pointer file: %w", domain.ErrInvalid)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return "", fmt.Errorf("read git pointer file: %w", err)
	}
	line, _, _ := strings.Cut(string(b), "\n")
	return strings.TrimSpace(line), nil
}

func (m *Manager) socketPaths() []string {
	paths := []string{filepath.Clean(m.opts.DockerSocket)}
	if real, err := filepath.EvalSymlinks(m.opts.DockerSocket); err == nil && real != paths[0] {
		paths = append(paths, real)
	}
	return paths
}

// within reports whether p is dir or inside it.
func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func overlaps(a, b string) bool { return within(a, b) || within(b, a) }

// ownerFromLabels parses the attribution labels, reporting false when they
// are missing or malformed. A chat sandbox's owner has no job ID.
func ownerFromLabels(labels map[string]string) (ports.ResourceOwner, bool) {
	var owner ports.ResourceOwner
	var err error
	if owner.WorkspaceID, err = domain.ParseID[domain.WorkspaceID](labels[LabelWorkspace]); err != nil {
		return owner, false
	}
	switch labels[LabelOwnerKind] {
	case "":
		if owner.JobID, err = domain.ParseID[domain.JobID](labels[LabelJob]); err != nil {
			return owner, false
		}
	case OwnerKindChat:
		if labels[LabelJob] != "" || labels[LabelSubtask] != "" || labels[LabelRun] == "" {
			return owner, false
		}
	default:
		return owner, false
	}
	if v := labels[LabelSubtask]; v != "" {
		if owner.SubtaskID, err = domain.ParseID[domain.SubtaskID](v); err != nil {
			return owner, false
		}
	}
	if v := labels[LabelRun]; v != "" {
		if owner.RunID, err = domain.ParseID[domain.RunID](v); err != nil {
			return owner, false
		}
	}
	return owner, true
}
