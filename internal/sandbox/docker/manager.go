package docker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/sandbox/launchguard"
)

// Manager implements ports.SandboxManager on a Docker Engine.
type Manager struct {
	engine Engine
	opts   Options
	res    resolved
	// proxyMu (capacity 1) serializes egress network and proxy changes;
	// waiting for it honors the caller's context.
	proxyMu chan struct{}
	// hostAddrs lists the host's interface addresses for the egress proxy
	// to refuse; tests replace it.
	hostAddrs func() ([]netip.Addr, error)
}

var _ ports.SandboxManager = (*Manager)(nil)

// NewManager validates opts and returns a manager using engine.
func NewManager(engine Engine, opts Options) (*Manager, error) {
	if engine == nil {
		return nil, fmt.Errorf("docker engine is required: %w", domain.ErrInvalid)
	}
	o, res, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	if o.Egress.Network != "" {
		if err := checkLocalEngine(engine); err != nil {
			return nil, err
		}
	}
	return &Manager{engine: engine, opts: o, res: res, hostAddrs: interfaceAddrs, proxyMu: make(chan struct{}, 1)}, nil
}

func newSuffix() string { return uuid.NewString() }

// CreateSandbox creates and starts a hardened container for spec. The image
// must already be present; it is never pulled implicitly.
func (m *Manager) CreateSandbox(ctx context.Context, spec ports.SandboxSpec) (ports.Sandbox, error) {
	create, err := m.buildCreate(spec)
	if err != nil {
		return ports.Sandbox{}, err
	}
	created := false
	if git := create.Config.Labels[LabelGit]; git != "" {
		defer func() {
			if !created {
				_ = m.removeShadow(git)
			}
		}()
	}
	if netName := create.Config.Labels[LabelEgressNetwork]; netName != "" {
		if err := m.prepareEgressNetwork(ctx, netName); err != nil {
			return ports.Sandbox{}, err
		}
		defer func() {
			if !created {
				cctx, cancel := cleanupContext(ctx)
				defer cancel()
				m.releaseEgressNetwork(cctx, netName)
			}
		}()
	}
	if err := launchguard.Check(ctx); err != nil {
		return ports.Sandbox{}, err
	}
	res, err := m.engine.ContainerCreate(ctx, create)
	if err != nil {
		return ports.Sandbox{}, engineErr("create sandbox container", err)
	}
	log := m.opts.Logger.With("sandbox", res.ID, "workspace", spec.Owner.WorkspaceID.String(),
		"job", spec.Owner.JobID.String(), "run", spec.Owner.RunID.String())
	if err = launchguard.Check(ctx); err == nil {
		if _, startErr := m.engine.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); startErr != nil {
			err = engineErr("start sandbox container", startErr)
		}
	}
	if err != nil {
		cctx, cancel := cleanupContext(ctx)
		defer cancel()
		if _, rmErr := m.engine.ContainerRemove(cctx, res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); rmErr != nil && !cerrdefs.IsNotFound(rmErr) {
			// The attributed container may still exist; the caller's
			// release or recovery retries its removal.
			log.Warn("remove sandbox after failed start", "error", rmErr)
			return ports.Sandbox{}, errors.Join(err, engineErr("remove sandbox after failed start", rmErr), ErrCleanupUncertain)
		}
		return ports.Sandbox{}, err
	}
	created = true
	log.Info("sandbox started", "image", spec.Image, "network", create.HostConfig.NetworkMode, "provider", spec.Provider)
	return ports.Sandbox{ID: res.ID, Owner: spec.Owner}, nil
}

// cleanupTimeout bounds cleanup after a failed create, which outlives the
// caller's cancellation; a variable for tests.
var cleanupTimeout = 30 * time.Second

// cleanupContext detaches cleanup from ctx's cancellation but bounds it, so
// a stalled engine cannot block the caller (and the slot it holds) forever.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// lockProxy takes proxyMu, giving up when ctx ends so a stalled engine call
// under the lock cannot block other callers beyond their own deadline.
func (m *Manager) lockProxy(ctx context.Context) error {
	select {
	case m.proxyMu <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for egress proxy lock: %w", errors.Join(ctx.Err(), domain.ErrUnavailable))
	}
}

func (m *Manager) tryLockProxy() bool {
	select {
	case m.proxyMu <- struct{}{}:
		return true
	default:
		return false
	}
}

func (m *Manager) unlockProxy() { <-m.proxyMu }

// StopSandbox stops the container, killing it after grace, and returns once
// the engine reports it is no longer running. A writable sandbox's task
// branch commits are then imported into the mirror (see importGit).
func (m *Manager) StopSandbox(ctx context.Context, id string, grace time.Duration) (err error) {
	running, git, err := m.managedState(ctx, id)
	if err != nil {
		return err
	}
	if git != "" {
		defer func() {
			if err == nil {
				err = m.importGit(ctx, git)
			}
			// A refused import is final: retrying cannot change the outcome,
			// and failing would keep the sandbox from being removed. The
			// task branch is left as it was, so the attempt shows no commits.
			if refusedImport(err) {
				m.opts.Logger.Warn("sandbox commits not imported", "sandbox", id, "error", err)
				err = nil
			}
		}()
	}
	if !running {
		return nil
	}
	secs := max(0, int(math.Ceil(grace.Seconds())))
	if _, err := m.engine.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &secs}); err != nil && !cerrdefs.IsNotFound(err) {
		return engineErr("stop sandbox container", err)
	}
	for {
		running, _, err := m.managedState(ctx, id)
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		if err != nil || !running {
			if err == nil {
				m.opts.Logger.Info("sandbox stopped", "sandbox", id)
			}
			return err
		}
		if err := m.kill(ctx, id); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("confirm sandbox stop: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// RemoveSandbox force-removes the container and its anonymous volumes.
// Removing a missing sandbox is a no-op.
func (m *Manager) RemoveSandbox(ctx context.Context, id string) error {
	_, labels, err := m.managedLabels(ctx, id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		return err
	}
	git := labels[LabelGit]
	if _, err := m.engine.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
		return engineErr("remove sandbox container", err)
	}
	if n := labels[LabelEgressNetwork]; n != "" {
		m.releaseEgressNetwork(ctx, n)
	}
	if err := m.removeShadow(git); err != nil {
		return fmt.Errorf("remove sandbox git metadata: %w", err)
	}
	m.opts.Logger.Info("sandbox removed", "sandbox", id)
	return nil
}

// ListSandboxes lists this instance's attributed containers, running or
// not. Containers with malformed attribution labels are skipped and logged.
func (m *Manager) ListSandboxes(ctx context.Context) ([]ports.Sandbox, error) {
	filters := make(client.Filters).
		Add("label", LabelManaged+"=true", LabelInstance+"="+m.opts.Instance)
	res, err := m.engine.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return nil, engineErr("list sandbox containers", err)
	}
	out := make([]ports.Sandbox, 0, len(res.Items))
	for _, c := range res.Items {
		if !m.ours(c.Labels) {
			continue
		}
		owner, ok := ownerFromLabels(c.Labels)
		if !ok {
			m.opts.Logger.Warn("skipping sandbox with malformed attribution labels", "sandbox", c.ID)
			continue
		}
		out = append(out, ports.Sandbox{ID: c.ID, Owner: owner})
	}
	return out, nil
}

func (m *Manager) ours(labels map[string]string) bool {
	return labels[LabelManaged] == "true" && labels[LabelInstance] == m.opts.Instance
}

// managedState inspects id, refusing containers this instance does not
// manage so callers cannot act on arbitrary containers by ID.
// It also returns the sandbox's Git metadata label, if any.
func (m *Manager) managedState(ctx context.Context, id string) (bool, string, error) {
	running, labels, err := m.managedLabels(ctx, id)
	return running, labels[LabelGit], err
}

// managedLabels is managedState returning all the sandbox's labels.
func (m *Manager) managedLabels(ctx context.Context, id string) (bool, map[string]string, error) {
	if id == "" {
		return false, nil, fmt.Errorf("sandbox ID is required: %w", domain.ErrInvalid)
	}
	res, err := m.engine.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return false, nil, engineErr("inspect sandbox container", err)
	}
	if res.Container.Config == nil || !m.ours(res.Container.Config.Labels) {
		return false, nil, fmt.Errorf("container is not a sandbox managed by this instance: %w", domain.ErrNotFound)
	}
	return res.Container.State != nil && res.Container.State.Running, res.Container.Config.Labels, nil
}

func (m *Manager) kill(ctx context.Context, id string) error {
	_, err := m.engine.ContainerKill(ctx, id, client.ContainerKillOptions{Signal: "KILL"})
	if err != nil && !cerrdefs.IsNotFound(err) && !cerrdefs.IsConflict(err) {
		return engineErr("kill sandbox container", err)
	}
	return nil
}

// engineErr maps Docker errors to domain error kinds, wrapping the cause.
func engineErr(op string, err error) error {
	switch {
	case cerrdefs.IsNotFound(err):
		return domain.Permanent(domain.KindNotFound, "sandbox_not_found", op, err)
	case cerrdefs.IsConflict(err):
		return domain.Permanent(domain.KindConflict, "sandbox_conflict", op, err)
	case cerrdefs.IsInvalidArgument(err):
		return domain.Permanent(domain.KindInvalid, "sandbox_invalid", op, err)
	case cerrdefs.IsPermissionDenied(err):
		return domain.Permanent(domain.KindPermissionDenied, "sandbox_denied", op, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s: %w", op, err)
	default:
		return domain.Transient(domain.KindUnavailable, "docker_unavailable", op, err)
	}
}

func (m *Manager) managedRunning(ctx context.Context, id string) (bool, error) {
	running, _, err := m.managedState(ctx, id)
	return running, err
}

func refusedImport(err error) bool {
	for _, k := range []error{domain.ErrPermissionDenied, domain.ErrConflict, domain.ErrInvalid, domain.ErrNotFound} {
		if errors.Is(err, k) {
			return true
		}
	}
	return false
}
