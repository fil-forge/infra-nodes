package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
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
	// ServiceContainer is the short id of the newest running container of a
	// compose service, or with stopped set of the newest one, running or not. It is
	// "" when there is none.
	ServiceContainer(project, service string, stopped bool) (string, error)
	// Image is the id of the image a container was created from.
	Image(container string) (string, error)
	Start(container string) error
	// StopWithin gives a container some seconds to stop before the engine kills
	// it.
	StopWithin(container string, seconds int) error
	// RunOneOff runs a container to its end, removes it and returns what it
	// wrote to its standard output. When it fails, the error is what it wrote to
	// its standard error.
	RunOneOff(OneOff) (string, error)
	// HasImage reports whether an image is on this machine.
	HasImage(image string) (bool, error)
}

// OneOff is a container that runs one program, of an image that is on this
// machine.
type OneOff struct {
	Image, User, Program string
	Args, Env            []string
	Binds                []string // <host path>:<container path>[:ro]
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

func (d dockerEngine) ServiceContainer(project, service string, stopped bool) (string, error) {
	engine, err := d.client()
	if err != nil {
		return "", err
	}
	// The engine lists the newest first.
	result, err := engine.ContainerList(context.Background(), client.ContainerListOptions{
		All: stopped,
		Filters: client.Filters{}.Add("label",
			"com.docker.compose.project="+project, "com.docker.compose.service="+service),
	})
	if err != nil || len(result.Items) == 0 {
		return "", err
	}
	id := result.Items[0].ID
	return id[:min(len(id), 12)], nil
}

func (d dockerEngine) Image(container string) (string, error) {
	result, err := d.inspect(container)
	return result.Container.Image, err
}

func (d dockerEngine) Start(container string) error {
	engine, err := d.client()
	if err != nil {
		return err
	}
	_, err = engine.ContainerStart(context.Background(), container, client.ContainerStartOptions{})
	return err
}

func (d dockerEngine) StopWithin(container string, seconds int) error {
	engine, err := d.client()
	if err != nil {
		return err
	}
	_, err = engine.ContainerStop(context.Background(), container, client.ContainerStopOptions{Timeout: &seconds})
	return err
}

func (d dockerEngine) RunOneOff(run OneOff) (string, error) {
	engine, err := d.client()
	if err != nil {
		return "", err
	}
	// Ends the wait for a container that does not start.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	created, err := engine.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image: run.Image, User: run.User, Entrypoint: []string{run.Program}, Cmd: run.Args, Env: run.Env,
			AttachStdout: true, AttachStderr: true,
		},
		HostConfig: &container.HostConfig{Binds: run.Binds, AutoRemove: true},
	})
	if err != nil {
		return "", err
	}
	started := false
	defer func() {
		if !started {
			_, _ = engine.ContainerRemove(context.Background(), created.ID, client.ContainerRemoveOptions{Force: true})
		}
	}()
	// Both before the start, or the output and the end of a quick one are missed.
	stream, err := engine.ContainerAttach(ctx, created.ID, client.ContainerAttachOptions{Stream: true, Stdout: true, Stderr: true})
	if err != nil {
		return "", err
	}
	defer stream.Close()
	ended := engine.ContainerWait(ctx, created.ID, client.ContainerWaitOptions{Condition: container.WaitConditionRemoved})
	if _, err := engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return "", err
	}
	started = true
	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, stream.Reader); err != nil {
		return "", fmt.Errorf("could not read the container's output: %w", err)
	}
	select {
	case err := <-ended.Error:
		return "", err
	case end := <-ended.Result:
		if end.Error != nil {
			return "", errors.New(end.Error.Message)
		}
		if end.StatusCode == 0 {
			return stdout.String(), nil
		}
		if said := strings.TrimSpace(stderr.String()); said != "" {
			return "", errors.New(said)
		}
		return "", fmt.Errorf("exit status %d", end.StatusCode)
	}
}
