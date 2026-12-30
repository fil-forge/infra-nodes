package node

import (
	"encoding/json"
	"fmt"
	"path/filepath"
)

// PostgresContainer is the platform's Postgres container on this machine: the
// running one, or with stopped set the one that exists, running or not. It is ""
// when there is none.
func (h *Host) PostgresContainer(stopped bool) (string, error) {
	container, err := h.Docker.ServiceContainer("filone-platform", "postgres", stopped)
	if err != nil {
		return "", fmt.Errorf("could not ask Docker for the Postgres container: %w", err)
	}
	return container, nil
}

// RecreatePostgres replaces the platform's Postgres container with one of the
// checkout's definition and does not start it. Its cluster is on the host and
// stays as it is.
func (h *Host) RecreatePostgres() error {
	if err := h.writeOpenBaoEnv(); err != nil {
		return err
	}
	if err := h.platformCompose("up", "--no-start", "--no-deps", "--force-recreate", "postgres"); err != nil {
		return fmt.Errorf("could not make the Postgres container anew: %w", err)
	}
	return nil
}

// PostgresDataDir is the host directory the platform binds at
// /var/lib/postgresql, where the image keeps its cluster under <major>/docker.
// Unlike PostgresClusterDir, it reads compose.yml alone, whatever this
// machine's profiles leave out: a machine that gave up the active role still
// has a cluster to stop or to move.
func (h *Host) PostgresDataDir() (string, error) {
	platform := filepath.Join(h.NodeDir, "platform")
	r := h.exec("docker", "compose", "--project-directory", platform, "-p", "filone-platform",
		"-f", filepath.Join(platform, "compose.yml"), "config", "--no-interpolate", "--format", "json")
	if !r.OK() {
		return "", fmt.Errorf("could not read nodes/%s/platform/compose.yml%s", h.Node, detail(r))
	}
	var project struct {
		Services map[string]struct {
			Volumes []struct{ Source, Target string }
		}
	}
	if err := json.Unmarshal([]byte(r.Stdout), &project); err != nil {
		return "", fmt.Errorf("could not read nodes/%s/platform/compose.yml: %w", h.Node, err)
	}
	for _, volume := range project.Services["postgres"].Volumes {
		if volume.Target == "/var/lib/postgresql" {
			return volume.Source, nil
		}
	}
	return "", fmt.Errorf("Postgres binds no host directory at /var/lib/postgresql")
}
