package node

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
)

// PostgresPort is the port a machine publishes Postgres on, for the node's
// standby to replicate from.
const PostgresPort = "5432"

// OnPostgresPeerLink reports whether this machine publishes Postgres to the
// node's other machines.
func (h *Host) OnPostgresPeerLink() bool {
	return h.MachineDir != "" && h.Var("POSTGRES_ADDRESS") != ""
}

// PostgresPeers are the node's other machines that publish Postgres, each with
// the address its machine.env gives as POSTGRES_ADDRESS. A peer's URL is
// OpenBao's and means nothing here.
func (h *Host) PostgresPeers() ([]Peer, error) {
	files, err := filepath.Glob(filepath.Join(h.NodeDir, "machines", "*", "machine.env"))
	if err != nil {
		return nil, err
	}
	var peers []Peer
	for _, file := range files {
		letter := filepath.Base(filepath.Dir(file))
		if address := h.MachineSetting(letter, "POSTGRES_ADDRESS"); letter != h.Machine && address != "" {
			peers = append(peers, Peer{letter, address})
		}
	}
	return peers, nil
}

// PostgresContainer is the platform's Postgres container on this machine, found
// by its Compose labels: the running one, or with stopped set the one that
// exists, running or not. It is "" when there is none.
func (h *Host) PostgresContainer(stopped bool) (string, error) {
	args := []string{"ps", "-q"}
	if stopped {
		args = []string{"ps", "-aq"}
	}
	r := h.exec("docker", append(args,
		"--filter", "label=com.docker.compose.project=filone-platform",
		"--filter", "label=com.docker.compose.service=postgres")...)
	if !r.OK() {
		return "", fmt.Errorf("could not ask Docker for the Postgres container%s", detail(r))
	}
	container, _, _ := strings.Cut(strings.TrimSpace(r.Stdout), "\n")
	return container, nil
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
