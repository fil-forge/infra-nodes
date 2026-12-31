package openbaorole

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// Rejoin brings this machine's OpenBao back as a non-voter on an empty store,
// after another machine was promoted in its place.
func Rejoin(h *node.Host, args []string) error {
	if len(args) != 1 {
		return errors.New("pass the letter of the machine to join, such as b")
	}
	letter := args[0]
	if !letterPattern.MatchString(letter) {
		return fmt.Errorf("the machine to join is '%s'; pass its letter, such as b", letter)
	}
	if err := h.Init(); err != nil {
		return err
	}
	leader, err := checkRejoin(h, letter)
	if err != nil {
		return err
	}
	h.Printf("=== rejoin OpenBao (%s, machine %s to machine %s) ===", h.Node, h.Machine, letter)

	aside := ""
	if h.BaoLeaderAddress() == leader.URL() {
		h.Printf("[1/3] and [2/3] Skipped: this machine's OpenBao follows machine %s already", letter)
	} else {
		h.Printf("[1/3] Pausing the timers")
		paused, err := h.PauseTimers()
		if err != nil {
			return err
		}
		if len(paused) == 0 {
			h.Printf("  none was enabled")
		}
		if aside, err = emptyStore(h); err != nil {
			return err
		}
	}

	h.Printf("[3/3] Joining machine %s", letter)
	if !h.JoinOpenBao(letter) {
		where := ""
		if aside != "" {
			where = " The old store is in " + aside + "."
		}
		return fmt.Errorf("the join failed.%s Running this again\n       is safe.", where)
	}
	h.Printf(`
That Next line is for a new machine. A rejoined one has its platform already, and needs
provision-host-token.sh only if its host token lapsed: one lasts 72 hours without renewal.`)
	if disabled := h.ListDisabledTimers(); len(disabled) > 0 {
		h.Printf(`
Not enabled on this machine: %s.
A rejoin disables the reconcile, snapshot and seal-token-renew timers and never enables
them, and one may have been off before it. Once this machine's role allows it:`, strings.Join(disabled, " "))
		for _, timer := range disabled {
			h.Printf("  systemctl enable --now %s", timer)
		}
		h.Printf("Reconcile enables %s on the machine that leads; leave it off here.", node.SnapshotTimer)
	}
	if aside != "" {
		h.Printf("The old store is in %s; openbao-restore-cleanup.sh deletes it once the\nmachine checks out.", aside)
	}
	return nil
}

// checkRejoin refuses, changing nothing, unless this machine may rejoin and the
// machine to join leads, so that the store is emptied only with a leader to copy
// it back from.
func checkRejoin(h *node.Host, letter string) (node.Peer, error) {
	var none node.Peer
	if !h.OnPeerLink() {
		return none, offPeerLink()
	}
	if letter == h.Machine {
		return none, fmt.Errorf("this is machine %s; name the machine to join", letter)
	}
	if !strings.HasSuffix(h.OpenBaoNodeID(), "-"+h.Machine) {
		return none, fmt.Errorf(`this machine's OpenBao node id is %s, which does not end in -%[2]s.
       A rejoin is the one moment the id can change: commit the lettered id as OPENBAO_NODE_ID
       in machines/%[2]s/machine.env, bring this machine's checkout to that commit by
       hand, and run this again. A reconcile pass would start OpenBao on the old store.`, h.OpenBaoNodeID(), h.Machine)
	}
	if h.BaoIsActive() {
		return none, fmt.Errorf(`this machine's OpenBao is active. If machine %[1]s was promoted, this one has started
       on its old store and taken the leadership back: stop filone-reconcile.timer, then
       OpenBao with 'docker stop %[2]s', and run this again once machine
       %[1]s leads. Otherwise this machine leads, and is not the one to rejoin.`, letter, node.BaoContainer)
	}
	leader := node.Peer{Letter: letter, Address: h.MachineSetting(letter, "OPENBAO_ADDRESS")}
	if leader.Address == "" {
		return none, fmt.Errorf("nodes/%s/machines/%[2]s/machine.env sets no OPENBAO_ADDRESS, so machine %[2]s is not on the peer link", h.Node, letter)
	}
	pin := h.PeerPin(letter)
	file, err := os.Open(pin)
	if err != nil {
		return none, fmt.Errorf("machine %s has no committed certificate at %s", letter, pin)
	}
	file.Close()
	if !h.PeerLeads(leader) {
		return none, fmt.Errorf(`machine %s's OpenBao at %s does not answer as the leader. A rejoin empties
       this machine's store and copies the leader's, so it needs a leader: promote one first.`, letter, leader.URL())
	}
	return leader, nil
}

// emptyStore is step 2. It returns where the old store went, or "" when there
// was none.
func emptyStore(h *node.Host) (string, error) {
	h.Printf("[2/3] Stopping OpenBao and moving its store aside")
	if h.ContainerRunning(node.BaoContainer) {
		h.Printf("  stopping %s", node.BaoContainer)
		if err := h.StopContainer(node.BaoContainer); err != nil {
			return "", err
		}
	}
	// Before the store changes: from here until the join has been read back,
	// nothing says that what is on this disk is a non-voter's.
	if err := h.RemovePermit(); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(h.OpenBaoDir())
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if len(entries) == 0 {
		h.Printf("  the store is empty")
		return "", nil
	}
	aside := filepath.Join(h.ControlDir, "openbao-before-rejoin-"+h.Now().UTC().Format("20060102T150405Z"))
	if err := h.MoveStoreAside(aside); err != nil {
		return "", err
	}
	h.Printf("  moved the old store to %s", aside)
	return aside, nil
}
