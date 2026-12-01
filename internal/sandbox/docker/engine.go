package docker

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/muniperez/munibot/internal/domain"

	"github.com/moby/moby/client"
)

// Engine is the subset of the Docker Engine API client used by the manager.
// *client.Client satisfies it; tests substitute a fake.
type Engine interface {
	ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerStart(ctx context.Context, containerID string, options client.ContainerStartOptions) (client.ContainerStartResult, error)
	ContainerStop(ctx context.Context, containerID string, options client.ContainerStopOptions) (client.ContainerStopResult, error)
	ContainerKill(ctx context.Context, containerID string, options client.ContainerKillOptions) (client.ContainerKillResult, error)
	ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	ContainerList(ctx context.Context, options client.ContainerListOptions) (client.ContainerListResult, error)
	ContainerInspect(ctx context.Context, containerID string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error)
	ExecCreate(ctx context.Context, containerID string, options client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecAttach(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error)
	ExecInspect(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error)
	ImageInspect(ctx context.Context, imageID string, options ...client.ImageInspectOption) (client.ImageInspectResult, error)
	NetworkConnect(ctx context.Context, networkID string, options client.NetworkConnectOptions) (client.NetworkConnectResult, error)
	NetworkDisconnect(ctx context.Context, networkID string, options client.NetworkDisconnectOptions) (client.NetworkDisconnectResult, error)
	NetworkCreate(ctx context.Context, name string, options client.NetworkCreateOptions) (client.NetworkCreateResult, error)
	NetworkRemove(ctx context.Context, networkID string, options client.NetworkRemoveOptions) (client.NetworkRemoveResult, error)
	NetworkList(ctx context.Context, options client.NetworkListOptions) (client.NetworkListResult, error)
	NetworkInspect(ctx context.Context, networkID string, options client.NetworkInspectOptions) (client.NetworkInspectResult, error)
}

var _ Engine = (*client.Client)(nil)

// NewEngine connects to the Docker Engine configured by the standard
// DOCKER_HOST/DOCKER_* environment, negotiating the API version.
func NewEngine() (*client.Client, error) {
	return client.New(client.FromEnv, client.WithAPIVersionNegotiation())
}

// checkLocalEngine refuses a remote Docker Engine. The egress proxy denies
// the host's own addresses by reading this process's interfaces, which are
// the Engine host's only if the Engine is local: a unix socket or a local
// named pipe. Engines that don't report their host are assumed local.
func checkLocalEngine(engine Engine) error {
	d, ok := engine.(interface{ DaemonHost() string })
	if !ok {
		return nil
	}
	host := d.DaemonHost()
	u, err := url.Parse(host)
	if err == nil {
		switch u.Scheme {
		case "unix":
			return nil
		case "npipe":
			// npipe:////./pipe/name is local; npipe:////server/pipe/name is not.
			if strings.HasPrefix(strings.TrimLeft(u.Path, "/"), "./") {
				return nil
			}
		}
	}
	return fmt.Errorf("sandbox egress requires a local Docker Engine (unix socket or local named pipe), not %q: the egress proxy can only deny the Engine host's addresses when MuniBot runs on that host: %w", host, domain.ErrFailedPrecondition)
}
