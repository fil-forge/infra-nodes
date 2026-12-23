package postgresrole

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// StepDown stops this machine's Postgres cleanly, to move the primary on
// purpose while both machines are up. It runs on the primary, once the machine
// has given up the active role, and prints the promote command for the other
// machine with the position of the shutdown checkpoint. A second run reads the
// position again and stops nothing.
func StepDown(h *node.Host, args []string) error {
	if len(args) != 0 {
		return errors.New("step-down takes no argument")
	}
	peers, err := start(h, "So this machine has no active role\n       to give up before its Postgres stops.")
	if err != nil {
		return err
	}
	active, err := h.IsActive()
	if err != nil {
		return err
	}
	if active {
		return errors.New(`this machine still holds the active role, so its apps still write to Postgres.
       Run 'appliancectl active-role stand-down' first.`)
	}
	container, err := h.PostgresContainer(false)
	if err != nil {
		return err
	}
	if container != "" {
		st, err := readState(h, container)
		if err != nil {
			return err
		}
		if st.inRecovery {
			return errors.New("this machine's Postgres is a standby: the primary is the one that steps down")
		}
		streaming, err := psql(h, container, "SELECT count(*) FROM pg_stat_replication WHERE application_name IN ("+
			peerNames(peers)+") AND state = 'streaming' AND replay_lsn IS NOT NULL")
		if err != nil {
			return fmt.Errorf("could not ask Postgres for its standby: %w", err)
		}
		if count, err := strconv.Atoi(streaming); err != nil || count < 1 {
			return errors.New(`no standby is streaming from this machine, so none would receive its last writes.
       Bring the standby back first; docs/runbook/seed-postgres-standby.md says how.`)
		}
	}
	// Before anything is stopped: a machine without a container has no cluster
	// to read afterwards either.
	_, image, err := stoppedContainer(h)
	if err != nil {
		return err
	}
	cluster, err := clusterDir(h)
	if err != nil {
		return err
	}

	h.Printf("=== step down Postgres (%s, machine %s) ===", h.Node, h.Machine)
	if container == "" {
		h.Printf("[1/2] Skipped: Postgres is stopped already")
	} else {
		// A clean stop waits until the standby has received everything, the
		// shutdown checkpoint included.
		h.Printf("[1/2] Stopping Postgres")
		if err := h.TakeDeployLock(); err != nil {
			return err
		}
		if _, err := docker(h, "stop", "-t", stopWait, container); err != nil {
			return fmt.Errorf("could not stop Postgres: %w.\n       'docker ps' says whether it still runs.", err)
		}
	}

	h.Printf("[2/2] Reading the shutdown checkpoint")
	c, err := stoppedCluster(h, cluster, image)
	if err != nil {
		return err
	}
	if c.state != "shut down" || !positionPattern.MatchString(c.checkpoint) {
		return fmt.Errorf(`this machine's Postgres did not shut down cleanly as a primary (its cluster says
       '%s'), so the standby may lack its last writes. Start it again with
       'docker start', and step down once more.`, orNothing(c.state))
	}
	h.Printf("  %s", c.checkpoint)

	other := "<the standby>"
	if len(peers) > 0 {
		other = peers[0].Letter
	}
	h.Printf("=== machine %s's Postgres is stopped ===", h.Machine)
	h.Printf("On machine %s: appliancectl postgres promote --after %s", other, c.checkpoint)
	return nil
}
