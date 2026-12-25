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
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

const (
	// promotionWait is how long pg_promote waits for Postgres to finish, in
	// seconds, and promotionLimit how long this waits for pg_promote.
	promotionWait  = "60"
	promotionLimit = 90 * time.Second
	// stopWait is how long Docker gives Postgres to stop, in seconds: a fast
	// shutdown writes a checkpoint of up to shared_buffers.
	stopWait = 120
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
	image, err = h.Docker.Image(container)
	if err != nil {
		return "", "", fmt.Errorf("could not read the Postgres container's image: %w", err)
	}
	return container, image, nil
}

// ask runs a statement in this machine's Postgres and returns the first field of
// its first row, "" for a NULL or no row.
func ask(h *node.Host, statement string, limit time.Duration) (string, error) {
	row, err := h.Postgres.Query(statement, limit)
	if err != nil || len(row) == 0 {
		return "", err
	}
	return row[0], nil
}

// state is what a running Postgres says about itself.
type state struct {
	inRecovery                   bool
	received, replayed, timeline string
}

func readState(h *node.Host) (state, error) {
	fields, err := h.Postgres.Query("SELECT pg_is_in_recovery(), pg_last_wal_receive_lsn(), "+
		"pg_last_wal_replay_lsn(), (SELECT timeline_id FROM pg_control_checkpoint())", node.StatementLimit)
	if err != nil {
		return state{}, fmt.Errorf("Postgres did not say whether it is a standby: %w", err)
	}
	if len(fields) != 4 || (fields[0] != "t" && fields[0] != "f") {
		return state{}, fmt.Errorf("Postgres gave an answer that is not four fields: %s", strings.Join(fields, "|"))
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
	out, err := h.Docker.RunOneOff(node.OneOff{
		Image: image, User: postgresUser, Program: "pg_controldata", Args: []string{"-D", "/cluster"},
		Env: []string{"LC_ALL=C"}, Binds: []string{cluster + ":/cluster:ro"},
	})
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
