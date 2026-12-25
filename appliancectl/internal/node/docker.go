package node

import (
	"context"
	"strings"
	"sync"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// Docker is what the commands ask of the Docker engine. Containers go by name.
type Docker interface {
	IsRunning(container string) (bool, error)
	// MountSources are the host paths of a container's mounts.
	MountSources(container string) ([]string, error)
	// Stop gives a container the time to stop that it was created with, or the
	// engine's ten seconds.
	Stop(container string) error
	Restart(container string) error
	// Remove fails on a container that runs.
	Remove(container string) error
	// ListRunning names the containers that run.
	ListRunning() ([]string, error)
	// ListProject names the containers of a compose project, running or not.
	ListProject(project string) ([]string, error)
	// HasImage reports whether an image is on this machine.
	HasImage(image string) (bool, error)
}

// dockerEngine is the engine DOCKER_HOST names, or the one on this machine. It
// connects at the first call, and speaks the newest API version both know.
type dockerEngine struct {
	client func() (*client.Client, error)
}

func newDocker() Docker {
	return dockerEngine{sync.OnceValues(func() (*client.Client, error) { return client.New(client.FromEnv) })}
}

func (d dockerEngine) inspect(container string) (client.ContainerInspectResult, error) {
	engine, err := d.client()
	if err != nil {
		return client.ContainerInspectResult{}, err
	}
	return engine.ContainerInspect(context.Background(), container, client.ContainerInspectOptions{})
}

func (d dockerEngine) IsRunning(container string) (bool, error) {
	result, err := d.inspect(container)
	if err != nil {
		return false, err
	}
	return result.Container.State != nil && result.Container.State.Running, nil
}

func (d dockerEngine) MountSources(container string) ([]string, error) {
	result, err := d.inspect(container)
	if err != nil {
		return nil, err
	}
	var sources []string
	for _, mount := range result.Container.Mounts {
		sources = append(sources, mount.Source)
	}
	return sources, nil
}

func (d dockerEngine) Stop(container string) error {
	engine, err := d.client()
	if err != nil {
		return err
	}
	_, err = engine.ContainerStop(context.Background(), container, client.ContainerStopOptions{})
	return err
}

func (d dockerEngine) Restart(container string) error {
	engine, err := d.client()
	if err != nil {
		return err
	}
	_, err = engine.ContainerRestart(context.Background(), container, client.ContainerRestartOptions{})
	return err
}

func (d dockerEngine) Remove(container string) error {
	engine, err := d.client()
	if err != nil {
		return err
	}
	_, err = engine.ContainerRemove(context.Background(), container, client.ContainerRemoveOptions{})
	return err
}

func (d dockerEngine) ListRunning() ([]string, error) {
	return d.list(client.ContainerListOptions{})
}

func (d dockerEngine) ListProject(project string) ([]string, error) {
	return d.list(client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", "com.docker.compose.project="+project),
	})
}

func (d dockerEngine) HasImage(image string) (bool, error) {
	engine, err := d.client()
	if err != nil {
		return false, err
	}
	_, err = engine.ImageInspect(context.Background(), image)
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (d dockerEngine) list(options client.ContainerListOptions) ([]string, error) {
	engine, err := d.client()
	if err != nil {
		return nil, err
	}
	result, err := engine.ContainerList(context.Background(), options)
	if err != nil {
		return nil, err
	}
	var containers []string
	for _, item := range result.Items {
		for _, name := range item.Names {
			// A name with a second slash is another container's link to this one.
			if name = strings.TrimPrefix(name, "/"); !strings.Contains(name, "/") {
				containers = append(containers, name)
			}
		}
	}
	return containers, nil
}
