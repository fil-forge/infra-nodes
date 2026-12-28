// Package openbaorole moves the Raft leadership of a node's OpenBao between its
// two machines. Help says what each command does.
package openbaorole

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/openbao/openbao/api/v2"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// How long a write may wait for a leader before this machine counts as having
// none. A leader that is frozen with its connections open holds a forwarded
// write for 20 to 30 seconds.
var leaderProbeTimeout = 40 * time.Second

const (
	// Each wait below looks this many times, two seconds apart: for a restarted
	// OpenBao to lead, for autopilot to change who votes, which it does within ten
	// seconds, and for another machine to become active, which takes one or two.
	tries        = 30
	retrySeconds = 2
)

func offPeerLink() error {
	return fmt.Errorf("this machine is not on the OpenBao peer link: its machine.env sets no OPENBAO_ADDRESS")
}

// Promote makes this machine's OpenBao the leader and only voter, after the
// machine that led it is lost.
func Promote(h *node.Host) error {
	if err := h.Init(); err != nil {
		return err
	}
	// Every call here is the host token's.
	h.BaoToken = ""
	if !h.OnPeerLink() {
		return offPeerLink()
	}
	if err := finishInterrupted(h); err != nil {
		return err
	}
	if !h.BaoIsUnsealed() {
		return fmt.Errorf(`OpenBao is not running unsealed on this machine. A promotion rewrites the Raft
       configuration of a store OpenBao can open: 'docker logs %s' says
       why it is sealed or stopped.`, node.BaoContainer)
	}

	id := h.OpenBaoNodeID()
	address := h.Var("OPENBAO_ADDRESS") + ":" + node.OpenBaoClusterPort
	h.Printf("=== promote OpenBao (%s, machine %s) ===", h.Node, h.Machine)

	h.Printf("[1/5] Reading this machine's entry in the Raft configuration")
	configuration, err := h.RaftConfiguration()
	if err != nil {
		return fmt.Errorf(`could not read the Raft configuration with the host token. A token that lapsed
       cannot be renewed without a leader; the promotion then needs a new host token,
       which needs a leader. (%w)`, err)
	}
	// OpenBao accepts a peers.json that quotes the id or address wrongly, and then
	// never leads.
	entry, listed := configuration.Server(id)
	if !listed {
		return fmt.Errorf(`the Raft configuration does not list %s, so this machine never joined
       under that id and cannot be promoted under it`, id)
	}
	if entry.Address != address {
		return fmt.Errorf(`the Raft configuration lists %s at %s, and
       machines/%s/machine.env puts it at %s`, id, entry.Address, h.Machine, address)
	}
	h.Printf("  %s at %s", id, address)

	if configuration.Voters() == id && h.BaoIsActive() {
		h.Printf("[2/5] to [4/5] Skipped: this machine already leads as the only voter")
	} else if err := rewriteConfiguration(h, id, address); err != nil {
		return err
	}

	h.Printf("[5/5] Making this machine a voter in autopilot's record")
	if err := correctAutopilot(h, id); err != nil {
		return err
	}
	// A run that skipped to step 5 leaves an earlier run's work to check.
	if err := h.SyncPermit(); err != nil {
		return err
	}
	h.Printf(`
=== machine %s leads the node's OpenBao as its only voter ===`, h.Machine)
	peers, err := h.Peers()
	if err != nil {
		return err
	}
	for _, peer := range peers {
		h.Printf(`Machine %[1]s must not start OpenBao on its old store. If it led before, it would take
leadership back and serve what it held when it stopped. 'appliancectl openbao rejoin %[2]s'
on machine %[1]s brings it back as a non-voter.`, peer.Letter, h.Machine)
	}
	return nil
}

// finishInterrupted starts an OpenBao that may not run here. A machine that went
// down part-way through a promotion has neither the permit nor the active role,
// so its OpenBao stayed stopped, and this run finishes the job. It refuses when
// another machine was promoted: this one's old store would take the leadership
// back.
func finishInterrupted(h *node.Host) error {
	mayRun, err := h.OpenBaoMayRun()
	if err != nil || mayRun {
		return err
	}
	peers, err := h.Peers()
	if err != nil {
		return err
	}
	for _, peer := range peers {
		if h.PeerState(peer) == node.PeerPromoted {
			return fmt.Errorf(`machine %[1]s's OpenBao leads the node, so this machine was replaced. Bring it back with
       appliancectl openbao rejoin %[1]s.`, peer.Letter)
		}
	}
	h.Printf("OpenBao is stopped, and this machine has neither the permit nor the active role: starting it")
	if err := h.OpenGate(h.OpenBaoGate()); err != nil {
		return err
	}
	return h.StartOpenBao()
}

// rewriteConfiguration is steps 2 to 4: OpenBao's peers.json recovery.
func rewriteConfiguration(h *node.Host, id, address string) error {
	h.Printf("[2/5] Checking that no leader answers a write")
	client, err := h.Bao()
	if err != nil {
		return err
	}
	client.SetClientTimeout(leaderProbeTimeout)
	if _, err := client.Auth().Token().RenewSelf(0); err == nil {
		return fmt.Errorf(`OpenBao accepted a write, so a leader is working and there is nothing to promote.
       To move leadership away from a working leader, run 'appliancectl openbao switchover' there.`)
	}
	h.Printf("  none within %s", leaderProbeTimeout)

	raftDir := filepath.Join(h.OpenBaoDir(), "raft")
	peersFile := filepath.Join(raftDir, "peers.json")
	h.Printf("[3/5] Writing %s and restarting OpenBao", peersFile)
	var stat syscall.Stat_t
	if err := syscall.Stat(raftDir, &stat); err != nil || stat.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return fmt.Errorf("%s is not a directory", raftDir)
	}
	// A reconcile pass may recreate the container; it waits on this lock.
	if err := h.TakeDeployLock(); err != nil {
		return err
	}
	// Before the store makes this machine a voter: a crash from here on must not
	// bring up an OpenBao that leads on a machine without the active role.
	if err := h.RemovePermit(); err != nil {
		return err
	}
	type voter struct {
		ID       string `json:"id"`
		Address  string `json:"address"`
		NonVoter bool   `json:"non_voter"`
	}
	content, err := json.Marshal([]voter{{ID: id, Address: address}})
	if err != nil {
		return err
	}
	// Owned as the Raft directory is: OpenBao stays sealed on a file it cannot
	// read.
	own := func(path string) error { return h.Chown(path, int(stat.Uid), int(stat.Gid)) }
	if err := node.WriteDurably(peersFile, string(content)+"\n", 0o600, own); err != nil {
		return fmt.Errorf("could not write %s: %w", peersFile, err)
	}
	if err := h.RestartOpenBao(); err != nil {
		return fmt.Errorf("could not restart %s; %s is in place for its next start: %w",
			node.BaoContainer, peersFile, err)
	}

	h.Printf("[4/5] Waiting for this machine to lead as the only voter")
	leads := waitFor(h, func() bool {
		if !h.BaoIsActive() {
			return false
		}
		configuration, err := h.RaftConfiguration()
		return err == nil && configuration.Voters() == id
	})
	if leads {
		h.Printf("  it does")
		return nil
	}
	// OpenBao deletes the file once it has rewritten the configuration from it.
	if _, err := os.Stat(peersFile); err == nil {
		return fmt.Errorf(`OpenBao has not taken %s: it is sealed or did not start.
       'docker logs %s' says which; a file it cannot read keeps it
       sealed until the file's owner or mode is fixed.`, peersFile, node.BaoContainer)
	}
	return fmt.Errorf(`OpenBao took %s and this machine does not lead as the only voter.
       'docker logs %s' says why; 'not part of stable configuration'
       means the file named another id than the one OpenBao runs under.`, peersFile, node.BaoContainer)
}

// requestVote asks autopilot to make a member a voter or a non-voter, as
// `bao operator raft promote` and demote do.
func requestVote(client *api.Client, id string, vote bool) error {
	path := "sys/storage/raft/demote"
	if vote {
		path = "sys/storage/raft/promote"
	}
	_, err := client.Logical().Write(path, map[string]any{"server_id": id})
	return err
}

// correctAutopilot makes this machine a voter in autopilot's record, which the
// recovery leaves saying non-voter.
func correctAutopilot(h *node.Host, id string) error {
	client, err := h.Bao()
	if err != nil {
		return err
	}
	err = requestVote(client, id, true)
	var refused *api.ResponseError
	switch {
	case err == nil:
		h.Printf("  done")
	case strings.Contains(err.Error(), "is not a non-voter"):
		h.Printf("  it is one already")
	case errors.As(err, &refused) && refused.StatusCode == http.StatusForbidden:
		return fmt.Errorf(`this machine leads, and the host token may not correct autopilot's record: the
       filone-host policy in this store predates promotions. Run
       provision-host-token.sh, which writes the policy, and run this again.`)
	default:
		return fmt.Errorf("this machine leads, and autopilot's record could not be corrected: %w", err)
	}
	return nil
}

// waitFor looks until done says so, and reports whether it did.
func waitFor(h *node.Host, done func() bool) bool {
	for range tries {
		if done() {
			return true
		}
		h.Pause(retrySeconds)
	}
	return false
}
