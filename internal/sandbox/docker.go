package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/moby/moby/client"

	"github.com/HaroldHF/Graft/internal/config"
)

// DockerAPI is the narrow subset of the Moby Engine Go SDK used by Manager.
// Wrapping the SDK behind this interface enables deterministic unit tests
// without a live Docker daemon.
type DockerAPI interface {
	ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerStart(ctx context.Context, containerID string, options client.ContainerStartOptions) (client.ContainerStartResult, error)
	ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	CopyToContainer(ctx context.Context, containerID string, options client.CopyToContainerOptions) (client.CopyToContainerResult, error)
	ExecCreate(ctx context.Context, containerID string, options client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecAttach(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error)
	ExecInspect(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error)
	Close() error
}

var _ DockerAPI = (*client.Client)(nil)

func newDockerClient(cfg config.SandboxConfig) (DockerAPI, error) {
	opts := []client.Opt{client.FromEnv}
	if cfg.DockerHost != "" {
		opts = append(opts, client.WithHost(cfg.DockerHost))
	}
	cli, err := client.New(opts...)
	if err != nil {
		return nil, sanitizeDockerClientErr(err)
	}
	return cli, nil
}

// sanitizeDockerClientErr fails closed on *url.Error so raw DOCKER_HOST values
// or embedded credentials never leak in error strings (T-03).
func sanitizeDockerClientErr(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("create docker client: invalid docker host URL")
	}
	return fmt.Errorf("create docker client: initialization failed")
}
