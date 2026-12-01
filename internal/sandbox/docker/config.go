package docker

import (
	"fmt"
	"log/slog"
	"math"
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
	// LabelAllowedHosts lists the requested egress hosts, comma separated,
	// for the operator's egress proxy. Docker itself does not enforce it.
	LabelAllowedHosts = "io.munibot.allowed-hosts"
)

// CredentialHome locates one provider's isolated per-account credential
// homes. The account home for CredentialRef r is Root/r on the host and is
// mounted read-only at Target in the container.
type CredentialHome struct {
	Root   string
	Target string
}

// Egress configures NetworkAllowlist sandboxes. Docker cannot filter by
// host name, so the allowlist is enforced by the operator's egress
// infrastructure: Network must be a pre-created Docker network whose only
// route out is an allowlisting proxy (for example an "internal" network
// with a proxy attached). Without Network, allowlist requests fail closed.
type Egress struct {
	Network string
	// ProxyURL, if set, is exported as HTTP(S)_PROXY. It must not contain
	// credentials.
	ProxyURL string
}

// Options configures a Manager. Zero values select hardened defaults.
type Options struct {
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
	// TmpfsSize bounds each of /tmp and HomeDir (Docker size syntax).
	// Tmpfs usage counts toward the memory limit. Default "1g".
	TmpfsSize string
	// Keepalive is the container's idle main process; it runs under the
	// Docker init process. Default ["sleep", "infinity"].
	Keepalive []string
	// Credentials maps provider IDs to isolated credential homes. A
	// provider without an entry cannot run in a sandbox with credentials.
	Credentials map[string]CredentialHome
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
	defaultTmpfsSize = "1g"
	maxAllowedHosts  = 64
)

var (
	safeSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	hostPattern = regexp.MustCompile(`^(\*\.)?[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	envName     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	sizePattern = regexp.MustCompile(`^[0-9]+[kmgKMG]?$`)
)

type uidGID struct{ uid, gid int }

func (o Options) withDefaults() (Options, uidGID, error) {
	if o.Instance == "" {
		o.Instance = defaultInstance
	}
	if !safeSegment.MatchString(o.Instance) {
		return o, uidGID{}, fmt.Errorf("sandbox instance %q: %w", o.Instance, domain.ErrInvalid)
	}
	if o.User == "" {
		o.User = defaultUser
	}
	ids, err := parseUser(o.User)
	if err != nil {
		return o, uidGID{}, err
	}
	if o.WorkspaceDir == "" {
		o.WorkspaceDir = defaultWorkspace
	}
	if o.HomeDir == "" {
		o.HomeDir = defaultHome
	}
	for _, dir := range []string{o.WorkspaceDir, o.HomeDir} {
		if !isCleanAbs(dir) || dir == "/" {
			return o, uidGID{}, fmt.Errorf("sandbox container path %q must be a clean absolute path: %w", dir, domain.ErrInvalid)
		}
	}
	if o.TmpfsSize == "" {
		o.TmpfsSize = defaultTmpfsSize
	}
	if !sizePattern.MatchString(o.TmpfsSize) {
		return o, uidGID{}, fmt.Errorf("sandbox tmpfs size %q: %w", o.TmpfsSize, domain.ErrInvalid)
	}
	if len(o.Keepalive) == 0 {
		o.Keepalive = []string{"sleep", "infinity"}
	}
	if o.DefaultLimits.CPUs == 0 {
		o.DefaultLimits.CPUs = 2
	}
	if o.DefaultLimits.MemoryMiB == 0 {
		o.DefaultLimits.MemoryMiB = 4096
	}
	if o.DefaultLimits.PIDs == 0 {
		o.DefaultLimits.PIDs = 1024
	}
	if err := validateLimits(o.DefaultLimits); err != nil {
		return o, uidGID{}, err
	}
	if o.DockerSocket == "" {
		o.DockerSocket = dockerSocketFromEnv()
	}
	for provider, home := range o.Credentials {
		if !safeSegment.MatchString(provider) || !filepath.IsAbs(home.Root) || !isCleanAbs(home.Target) || home.Target == "/" {
			return o, uidGID{}, fmt.Errorf("credential home for provider %q needs an absolute root and clean absolute target: %w", provider, domain.ErrInvalid)
		}
	}
	if o.Egress.ProxyURL != "" {
		u, err := url.Parse(o.Egress.ProxyURL)
		if err != nil || u.User != nil || u.Host == "" {
			return o, uidGID{}, fmt.Errorf("egress proxy URL must be a host URL without credentials: %w", domain.ErrInvalid)
		}
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o, ids, nil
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

func validateLimits(l ports.SandboxLimits) error {
	if l.CPUs < 0 || math.IsNaN(l.CPUs) || math.IsInf(l.CPUs, 0) || l.MemoryMiB < 0 || l.PIDs < 0 {
		return fmt.Errorf("sandbox limits must be non-negative: %w", domain.ErrInvalid)
	}
	return nil
}

// buildCreate validates spec and translates it into a hardened container
// definition. It performs host filesystem checks but no Docker calls.
func (m *Manager) buildCreate(spec ports.SandboxSpec) (client.ContainerCreateOptions, error) {
	var zero client.ContainerCreateOptions
	o := m.opts
	if spec.Image == "" {
		return zero, fmt.Errorf("sandbox image is required: %w", domain.ErrInvalid)
	}
	if spec.Owner.WorkspaceID.IsZero() || spec.Owner.JobID.IsZero() {
		return zero, fmt.Errorf("sandbox owner needs workspace and job IDs: %w", domain.ErrInvalid)
	}
	worktree, err := m.hostDir(spec.WorktreePath)
	if err != nil {
		return zero, fmt.Errorf("sandbox worktree: %w", err)
	}
	for _, home := range o.Credentials {
		if root, err := filepath.EvalSymlinks(home.Root); err == nil && overlaps(root, worktree) {
			return zero, fmt.Errorf("sandbox worktree overlaps a credential root: %w", domain.ErrPermissionDenied)
		}
	}
	mounts := []mount.Mount{{
		Type:        mount.TypeBind,
		Source:      worktree,
		Target:      o.WorkspaceDir,
		ReadOnly:    spec.ReadOnly,
		BindOptions: &mount.BindOptions{Propagation: mount.PropagationRPrivate},
	}}

	labels := map[string]string{
		LabelManaged:   "true",
		LabelInstance:  o.Instance,
		LabelWorkspace: spec.Owner.WorkspaceID.String(),
		LabelJob:       spec.Owner.JobID.String(),
		LabelNetwork:   string(ports.NetworkNone),
	}
	if !spec.Owner.SubtaskID.IsZero() {
		labels[LabelSubtask] = spec.Owner.SubtaskID.String()
	}
	if !spec.Owner.RunID.IsZero() {
		labels[LabelRun] = spec.Owner.RunID.String()
	}

	if spec.Provider != "" {
		home, ok := o.Credentials[spec.Provider]
		if !ok {
			return zero, fmt.Errorf("provider %q has no isolated credential home for sandbox execution: %w", spec.Provider, domain.ErrFailedPrecondition)
		}
		if !safeSegment.MatchString(spec.CredentialRef) {
			return zero, fmt.Errorf("credential reference must be a single safe path segment: %w", domain.ErrInvalid)
		}
		src, err := m.hostDir(filepath.Join(home.Root, spec.CredentialRef))
		if err != nil {
			return zero, fmt.Errorf("credential home for provider %q: %w", spec.Provider, err)
		}
		if overlaps(src, worktree) {
			return zero, fmt.Errorf("credential home overlaps the worktree: %w", domain.ErrPermissionDenied)
		}
		mounts = append(mounts, mount.Mount{
			Type:        mount.TypeBind,
			Source:      src,
			Target:      home.Target,
			ReadOnly:    true,
			BindOptions: &mount.BindOptions{Propagation: mount.PropagationRPrivate},
		})
		labels[LabelProvider] = spec.Provider
	} else if spec.CredentialRef != "" {
		return zero, fmt.Errorf("credential reference without provider: %w", domain.ErrInvalid)
	}

	var env []string
	networkMode := container.NetworkMode("none")
	switch spec.Network {
	case "", ports.NetworkNone:
		if len(spec.AllowedHosts) > 0 {
			return zero, fmt.Errorf("allowed hosts require the allowlist network policy: %w", domain.ErrInvalid)
		}
	case ports.NetworkAllowlist:
		if o.Egress.Network == "" {
			return zero, fmt.Errorf("allowlist egress needs a configured egress network: %w", domain.ErrFailedPrecondition)
		}
		if len(spec.AllowedHosts) > maxAllowedHosts {
			return zero, fmt.Errorf("too many allowed hosts: %w", domain.ErrInvalid)
		}
		for _, h := range spec.AllowedHosts {
			if !hostPattern.MatchString(h) {
				return zero, fmt.Errorf("allowed host %q: %w", h, domain.ErrInvalid)
			}
		}
		networkMode = container.NetworkMode(o.Egress.Network)
		labels[LabelNetwork] = string(ports.NetworkAllowlist)
		labels[LabelAllowedHosts] = strings.Join(spec.AllowedHosts, ",")
		if p := o.Egress.ProxyURL; p != "" {
			env = append(env, "HTTP_PROXY="+p, "HTTPS_PROXY="+p, "http_proxy="+p, "https_proxy="+p,
				"NO_PROXY=localhost,127.0.0.1,::1", "no_proxy=localhost,127.0.0.1,::1")
		}
	default:
		return zero, fmt.Errorf("unknown network policy %q: %w", spec.Network, domain.ErrInvalid)
	}

	limits := spec.Limits
	if err := validateLimits(limits); err != nil {
		return zero, err
	}
	if limits.CPUs == 0 {
		limits.CPUs = o.DefaultLimits.CPUs
	}
	if limits.MemoryMiB == 0 {
		limits.MemoryMiB = o.DefaultLimits.MemoryMiB
	}
	if limits.PIDs == 0 {
		limits.PIDs = o.DefaultLimits.PIDs
	}
	memory := limits.MemoryMiB << 20
	pids := limits.PIDs
	init := true
	stopTimeout := 10
	tmpfsOpts := "rw,nosuid,nodev,size=" + o.TmpfsSize
	ug := m.ids

	return client.ContainerCreateOptions{
		Name: "munibot-" + newSuffix(),
		Config: &container.Config{
			Image:           spec.Image,
			Cmd:             slices.Clone(o.Keepalive),
			User:            o.User,
			WorkingDir:      o.WorkspaceDir,
			Env:             append(env, "HOME="+o.HomeDir),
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
			Tmpfs: map[string]string{
				"/tmp":    tmpfsOpts + ",mode=1777",
				o.HomeDir: fmt.Sprintf("%s,mode=0700,uid=%d,gid=%d", tmpfsOpts, ug.uid, ug.gid),
			},
			Resources: container.Resources{
				NanoCPUs:   int64(limits.CPUs * 1e9),
				Memory:     memory,
				MemorySwap: memory,
				PidsLimit:  &pids,
			},
		},
	}, nil
}

// hostDir resolves p to an existing real directory that is safe to mount.
func (m *Manager) hostDir(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("path must be absolute: %w", domain.ErrInvalid)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", domain.ErrNotFound)
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("path is not a directory: %w", domain.ErrInvalid)
	}
	if real == string(filepath.Separator) {
		return "", fmt.Errorf("refusing to mount the host root: %w", domain.ErrPermissionDenied)
	}
	for _, sock := range m.socketPaths() {
		if within(sock, real) {
			return "", fmt.Errorf("refusing to mount a directory containing the Docker socket: %w", domain.ErrPermissionDenied)
		}
	}
	return real, nil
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
// are missing or malformed.
func ownerFromLabels(labels map[string]string) (ports.ResourceOwner, bool) {
	var owner ports.ResourceOwner
	var err error
	if owner.WorkspaceID, err = domain.ParseID[domain.WorkspaceID](labels[LabelWorkspace]); err != nil {
		return owner, false
	}
	if owner.JobID, err = domain.ParseID[domain.JobID](labels[LabelJob]); err != nil {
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
