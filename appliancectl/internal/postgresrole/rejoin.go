package postgresrole

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// Rejoin makes this machine's Postgres the standby of the machine named, once
// that machine has been promoted. It runs on the machine that was the primary.
//
// A cluster that stopped cleanly follows in place: Postgres itself decides
// whether it can, and a cluster that holds writes the new primary never
// received does not start streaming. Such a cluster, and one that crashed, is
// moved aside and the seed script copies the new primary's. Nothing is deleted.
func Rejoin(h *node.Host, args []string) error {
	if len(args) != 1 || !letterPattern.MatchString(args[0]) {
		return errors.New("pass the letter of the machine to follow, such as b")
	}
	letter := args[0]
	peers, err := start(h, "Without it a machine that runs\n       Postgres runs the apps too, and a standby must not.")
	if err != nil {
		return err
	}
	if letter == h.Machine {
		return fmt.Errorf("this is machine %s; name the machine to follow", letter)
	}
	address := ""
	for _, peer := range peers {
		if peer.Letter == letter {
			address = peer.Address
		}
	}
	if address == "" {
		return fmt.Errorf("machine %s publishes no Postgres: its machine.env sets no POSTGRES_ADDRESS", letter)
	}
	active, err := h.IsActive()
	if err != nil {
		return err
	}
	if active {
		return errors.New("this machine holds the active role, so its Postgres is the node's primary")
	}
	if !h.HasPermit() {
		return fmt.Errorf(`this machine's OpenBao is not a non-voter of the node's store. Rejoin OpenBao first, with
       'appliancectl openbao rejoin %s': the replication password is read from it.`, letter)
	}
	if !h.Answers(address, node.PostgresPort) {
		return fmt.Errorf("machine %s's Postgres does not answer on %s:%s, so there is no primary to follow",
			letter, address, node.PostgresPort)
	}

	container, err := h.PostgresContainer(false)
	if err != nil {
		return err
	}
	streamsAlready := false
	if container != "" {
		st, err := readState(h, container)
		if err != nil {
			return err
		}
		if st.inRecovery {
			status, err := psql(h, container, "SELECT status FROM pg_stat_wal_receiver")
			if err != nil {
				return fmt.Errorf("could not ask Postgres whether it streams: %w", err)
			}
			streamsAlready = status == "streaming"
		} else {
			streaming, err := psql(h, container, "SELECT count(*) FROM pg_stat_replication WHERE application_name IN ("+
				peerNames(peers)+") AND state = 'streaming'")
			if err != nil {
				return fmt.Errorf("could not ask Postgres for its standby: %w", err)
			}
			if streaming != "0" {
				return errors.New(`a standby still streams from this machine's Postgres, so the primary is here and there
       is nothing to rejoin. To move it, step down here and promote the other machine.`)
			}
		}
	}

	h.Printf("=== rejoin Postgres on machine %s as a standby of machine %s (%s) ===", h.Machine, letter, h.Node)
	if streamsAlready {
		h.Printf("[1/3] and [2/3] Skipped: this machine's Postgres streams from machine %s already", letter)
	} else if err := follow(h, container, letter, address); err != nil {
		return err
	}

	// So that it holds no WAL back here.
	h.Printf("[3/3] Dropping the slot left from when this machine was the primary")
	container, err = h.PostgresContainer(false)
	if err == nil && container != "" {
		_, err = psql(h, container, "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots "+
			"WHERE slot_name IN ("+peerNames(peers)+") AND NOT active")
	}
	if err != nil || container == "" {
		h.Printf("  WARNING: could not drop it; it holds WAL back on this machine until it is dropped")
	}
	h.Printf("=== machine %s's Postgres is a standby of machine %s's ===", h.Machine, letter)
	return nil
}

// follow makes a Postgres that does not stream yet the standby of another
// machine's: in place where the cluster allows it, by a copy otherwise.
func follow(h *node.Host, container, letter, address string) error {
	// Held to the end, so no reconcile pass starts or recreates Postgres halfway.
	if err := h.TakeDeployLock(); err != nil {
		return err
	}
	if container != "" {
		h.Printf("  stopping the Postgres that runs here")
		if _, err := docker(h, "stop", "-t", stopWait, container); err != nil {
			return fmt.Errorf("could not stop Postgres: %w", err)
		}
	}
	stopped, image, err := stoppedContainer(h)
	if err != nil {
		return err
	}
	cluster, err := clusterDir(h)
	if err != nil {
		return err
	}
	mine, err := stoppedCluster(h, cluster, image)
	if err != nil {
		return err
	}
	password, err := replicationPassword(h)
	if err != nil {
		return err
	}
	identity, err := onPeer(h, image, address, password, "IDENTIFY_SYSTEM")
	if err != nil {
		return fmt.Errorf(`machine %s's Postgres did not say which cluster it is: %w.
       Its pg_hba.conf admits this machine once its platform has deployed as the active machine.`, letter, err)
	}
	fields := strings.Split(identity, "|")
	if len(fields) < 2 || !numberPattern.MatchString(fields[1]) || !numberPattern.MatchString(mine.timeline) {
		return fmt.Errorf("could not read the timelines of this cluster ('%s') and machine %s's ('%s')",
			mine.timeline, letter, identity)
	}
	theirSystem := fields[0]
	theirTimeline, _ := strconv.Atoi(fields[1])
	myTimeline, _ := strconv.Atoi(mine.timeline)
	// A cluster that was a primary last is behind a promoted one by a timeline.
	if mine.state != "shut down in recovery" && theirSystem == mine.system && theirTimeline <= myTimeline {
		return fmt.Errorf(`machine %s's Postgres is on timeline %d, as this cluster is, so it has not been promoted.
       Promote it first; nothing was changed here but a stopped Postgres, which 'docker start' brings back.`,
			letter, theirTimeline)
	}

	inPlace := false
	if theirSystem == mine.system && (mine.state == "shut down" || mine.state == "shut down in recovery") {
		h.Printf("[1/3] Following machine %s's Postgres in place", letter)
		if inPlace, err = followInPlace(h, stopped, image, cluster, letter, address, password); err != nil {
			return err
		}
	} else {
		h.Printf("[1/3] Skipped: this cluster did not stop cleanly, or is not a copy of machine %s's", letter)
	}
	if inPlace {
		h.Printf("[2/3] Skipped: this machine's Postgres follows machine %s's in place", letter)
		return nil
	}

	h.Printf("[2/3] Copying machine %s's cluster", letter)
	// The version's directory, through a link when the cluster is on another
	// volume, to a name beside the directory Postgres is given. mv and not a
	// rename: the two can be on different filesystems.
	version, err := filepath.EvalSymlinks(filepath.Dir(cluster))
	if err != nil {
		return fmt.Errorf("could not find the cluster's directory: %w", err)
	}
	aside := filepath.Join(filepath.Dir(filepath.Dir(version)),
		"postgresql-"+filepath.Base(version)+"-before-rejoin-"+h.Now().UTC().Format("20060102T150405Z"))
	if r := h.Exec(node.Command{Name: "mv", Args: []string{version, aside}}); !r.OK() {
		return fmt.Errorf("could not move %s aside: %w", version, failure(r))
	}
	h.Printf("  the old cluster is in %s; delete it once the new one has stood for a while", aside)
	seed := filepath.Join(h.Checkout, "scripts", "host", "seed-postgres-standby.sh")
	if r := h.Exec(node.Command{Name: seed, Args: []string{letter}, Stream: true}); !r.OK() {
		return fmt.Errorf(`the copy failed. The old cluster is in %s, and nothing was deleted.
       Run scripts/host/seed-postgres-standby.sh %s once what it reported is fixed.`, aside, letter)
	}
	return nil
}

// followInPlace gives a stopped cluster a slot on the new primary and a
// standby's settings, starts it, and says whether it streams. A cluster that
// does not is stopped again.
func followInPlace(h *node.Host, stopped, image, cluster, letter, address, password string) (bool, error) {
	slot := "machine_" + h.Machine
	slotState, err := onPeer(h, image, address, password, "READ_REPLICATION_SLOT "+slot)
	if err != nil {
		return false, fmt.Errorf("could not ask machine %s for the replication slot %s: %w", letter, slot, err)
	}
	// A slot whose standby stayed away past max_slot_wal_keep_size keeps its
	// type and loses its position: no standby can use it again.
	if strings.HasPrefix(slotState, "physical||") {
		h.Printf("  machine %s's slot %s fell behind its cap and is lost; dropping it", letter, slot)
		if _, err := onPeer(h, image, address, password, "DROP_REPLICATION_SLOT "+slot); err != nil {
			return false, fmt.Errorf("could not drop the lost replication slot %s on machine %s: %w", slot, letter, err)
		}
		slotState = ""
	}
	if !strings.HasPrefix(slotState, "physical|") {
		if _, err := onPeer(h, image, address, password, "CREATE_REPLICATION_SLOT "+slot+" PHYSICAL (RESERVE_WAL)"); err != nil {
			return false, fmt.Errorf("could not create the replication slot %s on machine %s: %w", slot, letter, err)
		}
	}

	// The settings hold the replication password, so they reach the container
	// in the environment and never as an argument. The file is Postgres's
	// user's alone, as pg_basebackup leaves it. The image's sh is dash, so the
	// script keeps to POSIX.
	settings := fmt.Sprintf("primary_conninfo = 'host=%s port=%s user=%s password=%s application_name=%s "+
		"sslmode=verify-ca sslrootcert=/etc/postgres-tls/peers.crt'\nprimary_slot_name = '%s'",
		address, node.PostgresPort, replicationRole, password, slot, slot)
	r := h.Exec(node.Command{
		Name: "docker",
		Args: []string{"run", "--rm", "--user", postgresUser, "-e", "STANDBY_SETTINGS",
			"-v", cluster + ":/cluster", "--entrypoint", "sh", image, "-c", `
set -eu
umask 077
{ grep -vE "^(primary_conninfo|primary_slot_name) *=" /cluster/postgresql.auto.conf 2>/dev/null || true
  printf "%s\n" "$STANDBY_SETTINGS"; } >/cluster/postgresql.auto.conf.new
mv /cluster/postgresql.auto.conf.new /cluster/postgresql.auto.conf
: >/cluster/standby.signal`},
		Env: []string{"STANDBY_SETTINGS=" + settings},
	})
	if !r.OK() {
		return false, fmt.Errorf("could not write the standby's settings into %s: %w", cluster, failure(r))
	}
	if _, err := docker(h, "start", stopped); err != nil {
		return false, fmt.Errorf("could not start Postgres: %w", err)
	}

	for range streamTries {
		container, err := h.PostgresContainer(false)
		if err == nil && container != "" {
			if status, err := psql(h, container, "SELECT status FROM pg_stat_wal_receiver"); err == nil && status == "streaming" {
				return true, nil
			}
		}
		h.Sleep(2 * time.Second)
	}
	h.Printf("  Postgres does not stream from machine %s: this cluster cannot follow it", letter)
	if container, err := h.PostgresContainer(false); err == nil && container != "" {
		if _, err := docker(h, "stop", "-t", stopWait, container); err != nil {
			return false, fmt.Errorf("could not stop the Postgres that does not stream: %w", err)
		}
	}
	return false, nil
}

// replicationPassword reads the replication role's password from OpenBao, where
// the active machine's platform deploy put it.
func replicationPassword(h *node.Host) (string, error) {
	const missing = "OpenBao has no filone/postgres#replication_password"
	client, err := h.Bao()
	if err != nil {
		return "", err
	}
	secret, err := client.KVv2("filone").Get(context.Background(), "postgres")
	if err != nil {
		return "", fmt.Errorf(missing+": %w", err)
	}
	password, _ := secret.Data["replication_password"].(string)
	if password = strings.TrimSpace(password); password == "" {
		return "", errors.New(missing)
	}
	return password, nil
}

// onPeer runs one replication-protocol command on another machine's Postgres,
// as the replication role over pinned TLS, from this machine's own address.
func onPeer(h *node.Host, image, address, password, command string) (string, error) {
	conninfo := fmt.Sprintf("host=%s port=%s user=%s sslmode=verify-ca sslrootcert=/etc/postgres-tls/peers.crt replication=1",
		address, node.PostgresPort, replicationRole)
	r := h.Exec(node.Command{
		Name: "docker",
		Args: []string{"run", "--rm", "--network", "host", "-e", "PGPASSWORD",
			"-v", filepath.Join(h.ControlDir, "postgres-tls") + ":/etc/postgres-tls:ro", "--user", postgresUser, image,
			"psql", "-X", "-qAt", conninfo, "-c", command},
		Env: []string{"PGPASSWORD=" + password},
	})
	if !r.OK() {
		return "", failure(r)
	}
	return strings.TrimRight(r.Stdout, "\n"), nil
}
