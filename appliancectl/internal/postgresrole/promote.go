package postgresrole

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// Promote makes this machine's Postgres the primary, after the primary is
// lost. It runs on the standby. With "--after <position>", in a planned move,
// it first refuses until the standby has received the WAL past the position:
// the shutdown checkpoint StepDown printed on the old primary.
//
// The probe of the other machine cannot tell one that is powered off from one
// that is cut off and still running. Before a promotion, the old primary has to
// be off or its Postgres stopped.
func Promote(h *node.Host, args []string) error {
	after := ""
	switch {
	case len(args) == 2 && args[0] == "--after":
		after = args[1]
		if !positionPattern.MatchString(after) {
			return fmt.Errorf("'%s' is not a WAL position, such as 0/5000028: pass the one step-down printed", after)
		}
	case len(args) != 0:
		return errors.New("promote takes only --after <position>")
	}
	peers, err := start(h, "Without it a machine whose Postgres\n       is a primary starts the apps by itself, before anyone has decided that it should.")
	if err != nil {
		return err
	}
	container, err := h.PostgresContainer(false)
	if err != nil {
		return err
	}
	if container == "" {
		return errors.New("Postgres is not running on this machine")
	}
	st, err := readState(h)
	if err != nil {
		return err
	}

	if st.inRecovery {
		// A machine that comes back asks the leading OpenBao whether it was
		// replaced, so OpenBao moves first.
		if !h.BaoIsActive() {
			return errors.New(`this machine's OpenBao does not lead the node. Move OpenBao first: 'appliancectl openbao promote'
       here after a loss, or 'appliancectl openbao switchover' on the leader. A machine that comes
       back asks the leading OpenBao whether it was replaced.`)
		}
		for _, peer := range peers {
			if h.Answers(peer.Address, node.PostgresPort) {
				return fmt.Errorf(`machine %s's Postgres still answers on %s:%s, so a promotion would
       leave the node with two primaries. Stop it or power the machine off first.`,
					peer.Letter, peer.Address, node.PostgresPort)
			}
		}
		if after != "" {
			if err := waitForPosition(h, after, st.received); err != nil {
				return err
			}
		}
	}

	h.Printf("=== promote Postgres (%s, machine %s) ===", h.Node, h.Machine)
	if !st.inRecovery {
		h.Printf("[1/3] and [2/3] Skipped: this machine's Postgres is the primary already")
	} else {
		h.Printf("[1/3] Recording where the standby stood")
		if err := recordPromotion(h, st); err != nil {
			return err
		}
		h.Printf("  received %s, replayed %s, on timeline %s", orNothing(st.received), orNothing(st.replayed), st.timeline)
		h.Printf("  If the alert \"Postgres primary commits without its standby\" was firing when the primary")
		h.Printf("  was lost, what it committed since then is not here.")

		h.Printf("[2/3] Promoting")
		// A reconcile pass may recreate the container; it waits on this lock.
		if err := h.TakeDeployLock(); err != nil {
			return err
		}
		finished, err := ask(h, "SELECT pg_promote(true, "+promotionWait+")", promotionLimit)
		var refused *pgconn.PgError
		var unreached *pgconn.ConnectError
		if err != nil && !errors.As(err, &refused) && !errors.As(err, &unreached) {
			return fmt.Errorf(`Postgres was asked to promote and gave no answer, so it is not known whether it did: %w.
       Run this again: it says whether this machine's Postgres is the primary, and goes on from there.`, err)
		}
		if err != nil {
			return fmt.Errorf("Postgres refused the promotion: %w.\n       'docker logs %s' says why.", err, container)
		}
		if finished != "t" {
			return fmt.Errorf(`Postgres did not finish the promotion within %s seconds. Run this again:
       it goes on from where Postgres is.`, promotionWait)
		}
	}

	// The cluster is a copy of the old primary's and inherits its setting,
	// which names this machine, so commits would wait for a standby that no
	// machine is.
	h.Printf("[3/3] Clearing the synchronous_standby_names this cluster inherited")
	const waits = "commits on this machine may wait for a standby that does not exist"
	if _, err := ask(h, "ALTER SYSTEM RESET synchronous_standby_names", node.StatementLimit); err != nil {
		return fmt.Errorf("could not clear synchronous_standby_names, so %s: %w", waits, err)
	}
	// Asked of Postgres, not sent as a signal through Docker: a container Docker
	// has signalled counts as stopped by hand, and Docker starts it no more.
	if _, err := ask(h, "SELECT pg_reload_conf()", node.StatementLimit); err != nil {
		return fmt.Errorf("Postgres did not reload after synchronous_standby_names was cleared, so %s: %w", waits, err)
	}

	h.Printf("=== machine %s's Postgres is the node's primary ===", h.Machine)
	h.Printf("Next: 'appliancectl active-role resume', which starts the apps here.")
	h.Printf("The other machine's old cluster must not run as a primary again: once that machine is")
	h.Printf("back, 'appliancectl postgres rejoin %s' there makes it this one's standby.", h.Machine)
	return nil
}

// waitForPosition returns once the standby has received the WAL past a
// position. The primary's clean stop has sent it already; a few seconds cover a
// receiver that is still writing it down.
func waitForPosition(h *node.Host, after, received string) error {
	for range 20 {
		past, err := ask(h, "SELECT pg_last_wal_receive_lsn() > '"+after+"'", node.StatementLimit)
		if err != nil {
			return fmt.Errorf("could not ask Postgres how much WAL it has received: %w", err)
		}
		if past == "t" {
			return nil
		}
		h.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf(`this standby has not received the WAL up to %s, the old primary's shutdown
       checkpoint, so a promotion would lose writes. It stands at %s. Start the old
       primary's Postgres again and let the standby catch up, then step down once more.`, after, orNothing(received))
}

// recordPromotion appends where the standby stood to postgres-promotions.log on
// the control volume and sends it to the journal, which leaves the machine. The
// positions say what a primary that had fallen back to asynchronous replication
// may have committed alone.
func recordPromotion(h *node.Host, st state) error {
	path := filepath.Join(h.ControlDir, "postgres-promotions.log")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	record := fmt.Sprintf("machine %s promoted: received %s, replayed %s, timeline %s",
		h.Machine, orNothing(st.received), orNothing(st.replayed), st.timeline)
	_, err = fmt.Fprintf(file, "%s %s\n", h.Now().UTC().Format("2006-01-02T15:04:05Z"), record)
	if err == nil {
		err = file.Sync()
	}
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	// The file is the record. A journal that is down does not stop a failover.
	if err := h.Journal("postgres promote: " + record); err != nil {
		fmt.Fprintf(h.Err, "  warning: the record did not reach the journal (%v); it is in %s\n", err, path)
	}
	return nil
}
