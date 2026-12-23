// Package postgresrole moves the Postgres primary between the machines of a
// node.
//
// One machine's Postgres is the primary and takes the writes; the other's is a
// standby that streams from it (docs/runbook/seed-postgres-standby.md). Each
// command is one step of moving the primary, run on the machine it names. Each
// refuses, changing nothing, when the machine is not in the state the step
// starts from, and each is safe to run again. None starts or stops the apps:
// the active role does that, and OpenBao moves first.
package postgresrole

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

const (
	// promotionWait is how long pg_promote waits for Postgres to finish, in
	// seconds.
	promotionWait = "60"
	// stopWait is how long Docker gives Postgres to stop, in seconds: a fast
	// shutdown writes a checkpoint of up to shared_buffers.
	stopWait = "120"
	// replicationRole is the role a standby replicates as, which the
	// platform's postgres-init creates.
	replicationRole = "replicator"
	// postgresUser is the user and group Postgres runs as in its image.
	postgresUser = "999:999"
)

// streamTries is how many times, two seconds apart, Rejoin asks a started
// standby whether it streams before it gives the cluster up. A test shortens
// it.
var streamTries = 30

var (
	positionPattern = regexp.MustCompile(`^[0-9A-Fa-f]+/[0-9A-Fa-f]+$`)
	letterPattern   = regexp.MustCompile(`^[a-z]$`)
	numberPattern   = regexp.MustCompile(`^[0-9]+$`)
)

// failure is what a command said when it failed.
func failure(r node.Result) error {
	if said := strings.TrimSpace(r.Stderr); said != "" {
		return errors.New(said)
	}
	return fmt.Errorf("exit status %d", r.Code)
}

func docker(h *node.Host, args ...string) (string, error) {
	r := h.Exec(node.Command{Name: "docker", Args: args})
	if !r.OK() {
		return "", failure(r)
	}
	return strings.TrimRight(r.Stdout, "\n"), nil
}

// start loads this machine's configuration and refuses a machine the steps are
// not for. withoutRole says what goes wrong on a machine whose role is not
// decided at run time.
func start(h *node.Host, withoutRole string) ([]node.Peer, error) {
	if err := h.Init(); err != nil {
		return nil, err
	}
	enforced, err := h.EnforcesActiveRole()
	if err != nil {
		return nil, err
	}
	if !enforced {
		return nil, fmt.Errorf("FILONE_ACTIVE_ROLE is not true in /etc/fil-one/node.conf. %s", withoutRole)
	}
	if !h.OnPostgresPeerLink() {
		return nil, errors.New("this machine is not on the Postgres peer link: its machine.env sets no POSTGRES_ADDRESS")
	}
	return h.PostgresPeers()
}

// stoppedContainer is this machine's Postgres container, running or stopped,
// and the image it runs.
func stoppedContainer(h *node.Host) (container, image string, err error) {
	container, err = h.PostgresContainer(true)
	if err != nil {
		return "", "", err
	}
	if container == "" {
		return "", "", errors.New("this machine has no Postgres container, running or stopped")
	}
	image, err = docker(h, "inspect", "-f", "{{.Image}}", container)
	if err != nil {
		return "", "", fmt.Errorf("could not read the Postgres container's image: %w", err)
	}
	return container, image, nil
}

// psql runs a statement in this machine's Postgres as admin, over the
// container's own socket: one row, fields separated by |.
func psql(h *node.Host, container, statement string) (string, error) {
	return docker(h, "exec", container, "psql", "-X", "-U", "admin", "-d", "admin",
		"-v", "ON_ERROR_STOP=1", "-At", "-F", "|", "-c", statement)
}

// state is what a running Postgres says about itself.
type state struct {
	inRecovery                   bool
	received, replayed, timeline string
}

func readState(h *node.Host, container string) (state, error) {
	row, err := psql(h, container, "SELECT pg_is_in_recovery(), pg_last_wal_receive_lsn(), "+
		"pg_last_wal_replay_lsn(), (SELECT timeline_id FROM pg_control_checkpoint())")
	if err != nil {
		return state{}, fmt.Errorf("Postgres did not say whether it is a standby: %w", err)
	}
	fields := strings.Split(row, "|")
	if len(fields) != 4 || (fields[0] != "t" && fields[0] != "f") {
		return state{}, fmt.Errorf("Postgres gave an answer that is not four fields: %s", row)
	}
	return state{fields[0] == "t", fields[1], fields[2], fields[3]}, nil
}

// clusterDir is the directory of this machine's cluster: <major>/docker under
// the directory the platform gives Postgres.
func clusterDir(h *node.Host) (string, error) {
	data, err := h.PostgresDataDir()
	if err != nil {
		return "", err
	}
	versions, err := filepath.Glob(filepath.Join(data, "*", "docker", "PG_VERSION"))
	if err != nil {
		return "", err
	}
	if len(versions) != 1 {
		return "", fmt.Errorf("expected one Postgres cluster under %s, found %d", data, len(versions))
	}
	return filepath.Dir(versions[0]), nil
}

// control is pg_controldata's report on a stopped cluster.
type control struct {
	state, system, checkpoint, timeline string
}

// stoppedCluster reads a cluster while Postgres is stopped, in a container of
// the image the stopped one ran.
func stoppedCluster(h *node.Host, cluster, image string) (control, error) {
	out, err := docker(h, "run", "--rm", "--user", postgresUser, "-e", "LC_ALL=C",
		"-v", cluster+":/cluster:ro", "--entrypoint", "pg_controldata", image, "-D", "/cluster")
	if err != nil {
		return control{}, fmt.Errorf("could not read the stopped cluster's control file: %w", err)
	}
	var c control
	for _, line := range strings.Split(out, "\n") {
		key, value, _ := strings.Cut(line, ":")
		value = strings.TrimSpace(value)
		switch key {
		case "Database cluster state":
			c.state = value
		case "Database system identifier":
			c.system = value
		case "Latest checkpoint location":
			c.checkpoint = value
		case "Latest checkpoint's TimeLineID":
			c.timeline = value
		}
	}
	return c, nil
}

// reload has the running Postgres read its configuration files again.
func reload(h *node.Host, container string) error {
	_, err := docker(h, "kill", "-s", "HUP", container)
	return err
}

// peerNames are the names the node's other machines replicate under, as SQL
// string literals: 'machine_a', 'machine_c'. With no peer it is the empty
// literal, which matches nothing.
func peerNames(peers []node.Peer) string {
	if len(peers) == 0 {
		return "''"
	}
	names := make([]string, len(peers))
	for i, peer := range peers {
		names[i] = "'machine_" + peer.Letter + "'"
	}
	return strings.Join(names, ", ")
}

func orNothing(value string) string {
	if value == "" {
		return "nothing"
	}
	return value
}
