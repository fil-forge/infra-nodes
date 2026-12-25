// Package activerole takes, gives up and shows the active role on a machine
// whose node.conf sets FILONE_ACTIVE_ROLE=true.
// docs/decisions/2026-12-active-role.md says what the role is.
package activerole

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/blobsync"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

var errNotEnforced = errors.New("FILONE_ACTIVE_ROLE is not true in /etc/fil-one/node.conf")

// Commands are the subcommands by name.
var Commands = map[string]func(*node.Host) error{
	"status":     Status,
	"stand-down": StandDown,
	"resume":     Resume,
	"boot":       Boot,
	"reclaim":    Reclaim,
	"claim":      Claim,
	"release":    Release,
}

// The record is written by stand-down and removed by resume. While it exists the
// machine does not take the role, whatever its peer says.
func standDownRecord(h *node.Host) string {
	return filepath.Join(h.ControlDir, "active-role-stood-down")
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// refusal is why this machine may not take the active role, or "" when it may.
// silent are the peers that did not say whether they were promoted: that is no
// refusal, since such a machine may be the one that was lost, and the caller
// decides what it means. An error is a check that could not be made, and never
// means that the machine may take the role.
//
// The disk has to show a primary's cluster: one that holds no standby.signal,
// which a replica has until it is promoted. A machine that comes back after a
// failover still has such a cluster, so the node's other machine is asked as
// well: a promotion makes its OpenBao the leader before anything else.
func refusal(h *node.Host) (reason string, silent []string, err error) {
	enforced, err := h.EnforcesActiveRole()
	if err != nil {
		return "", nil, err
	}
	if !enforced {
		return errNotEnforced.Error(), nil, nil
	}
	postgres, err := h.RunsPostgres()
	if err != nil {
		return "", nil, err
	}
	switch {
	case !postgres:
		return "this machine runs without Postgres (FILONE_POSTGRES=false)", nil, nil
	case exists(standDownRecord(h)):
		return "an operator stood this machine down; 'appliancectl active-role resume' takes the role again", nil, nil
	case h.HasPermit():
		return "this machine's OpenBao is a non-voter, so this machine is a standby; 'appliancectl openbao promote' is the first step of making it active", nil, nil
	}
	cluster, err := h.PostgresClusterDir()
	if err != nil {
		return err.Error(), nil, nil
	}
	if exists(filepath.Join(cluster, "standby.signal")) {
		return fmt.Sprintf("the Postgres cluster in %s holds standby.signal, so it is a replica", cluster), nil, nil
	}
	peers, err := h.Peers()
	if err != nil {
		return "", nil, err
	}
	for _, peer := range peers {
		switch h.PeerState(peer) {
		case node.PeerPromoted:
			return fmt.Sprintf("machine %[1]s's OpenBao leads the node, so machine %[1]s was promoted", peer.Letter), nil, nil
		case node.PeerUnknown:
			silent = append(silent, peer.Letter)
		}
	}
	return "", silent, nil
}

func checkFailed(err error) error {
	return fmt.Errorf("could not check whether this machine may take the active role: %w", err)
}

func noteSilent(h *node.Host, silent []string) {
	for _, letter := range silent {
		fmt.Fprintf(h.Err, "NOTE: machine %[1]s's OpenBao does not say whether it leads. Make sure machine %[1]s is not running the apps.\n", letter)
	}
}

// requireClaimable fails unless this machine may take the active role.
func requireClaimable(h *node.Host) error {
	reason, silent, err := refusal(h)
	if err != nil {
		return checkFailed(err)
	}
	noteSilent(h, silent)
	if reason != "" {
		return errors.New("refusing the active role: " + reason)
	}
	return nil
}

// initEnforced loads the configuration and fails unless the machine takes the
// role at run time.
func initEnforced(h *node.Host) error {
	if err := h.Init(); err != nil {
		return err
	}
	enforced, err := h.EnforcesActiveRole()
	if err == nil && !enforced {
		err = errNotEnforced
	}
	return err
}

func warnUnstamped(h *node.Host, err error) {
	fmt.Fprintf(h.Err, "WARNING: could not write the role gauge: %v\n", err)
}

// Claim is filone-claim.service's ExecStart.
func Claim(h *node.Host) error {
	if err := h.Init(); err != nil {
		return err
	}
	// A switchover makes this machine's OpenBao the leader from the other one, so
	// its permit may be out of date.
	if err := h.SyncPermit(); err != nil {
		return err
	}
	if err := requireClaimable(h); err != nil {
		return err
	}
	if err := startGatedOpenBao(h); err != nil {
		return err
	}
	if err := blobsync.Fence(h); err != nil {
		return err
	}
	if err := h.RecordClaim(); err != nil {
		return err
	}
	if err := h.OpenGate(h.AppsGate()); err != nil {
		return err
	}
	h.Printf("opened the apps gate; reconcile starts the apps")
	// The value is named: the target is still activating.
	if err := h.StampActiveRole(true); err != nil {
		warnUnstamped(h, err)
	}
	// Without waiting: reconcile asks whether this machine is active, which is true
	// only once this unit has finished starting.
	return h.Systemd.StartWithoutWaiting("filone-reconcile.service")
}

// startGatedOpenBao leaves a running OpenBao alone, unless its container has no
// gate: that one would start at every boot, so it is recreated with the gate.
func startGatedOpenBao(h *node.Host) error {
	if err := h.OpenGate(h.OpenBaoGate()); err != nil {
		return err
	}
	keep := h.ContainerRunning(node.BaoContainer)
	if keep {
		var err error
		if keep, err = h.BindsGate(node.BaoContainer, h.OpenBaoGate()); err != nil {
			return err
		}
	}
	if !keep {
		if err := h.StartOpenBao(); err != nil {
			return err
		}
	}
	if !h.WaitForBaoLeader() {
		return fmt.Errorf(`this machine's OpenBao has no leader, so the apps could not be deployed.
       'docker logs %s' says why.`, node.BaoContainer)
	}
	return nil
}

// Release is filone-claim.service's ExecStop. It runs at every clean shutdown
// too, when the control volume may be gone: the apps need none of it, and
// OpenBao stops unless the permit can be read.
func Release(h *node.Host) error {
	h.Printf("closing the apps gate")
	if err := h.ReleaseApps(); err != nil {
		return err
	}
	// The value is named: the target is still deactivating. A shutdown may leave no
	// configuration to read, which must not fail the release.
	initErr := h.Init()
	stampErr := initErr
	if initErr == nil {
		stampErr = h.StampActiveRole(false)
	}
	if stampErr != nil {
		warnUnstamped(h, stampErr)
	}
	if initErr == nil && h.HasPermit() {
		h.Printf("OpenBao is a non-voter and goes on running")
		return nil
	}
	h.Printf("closing OpenBao's gate")
	if err := node.CloseGate(h.OpenBaoGate()); err != nil {
		return err
	}
	if h.ContainerRunning(node.BaoContainer) {
		h.Printf("  stopping %s", node.BaoContainer)
		return h.StopContainer(node.BaoContainer)
	}
	return nil
}

// Boot is what filone-gates.service runs after it has emptied the gate
// directory. A non-voter's OpenBao may start with Docker; every other gate stays
// closed.
func Boot(h *node.Host) error {
	if err := h.Init(); err != nil {
		return err
	}
	enforced, err := h.EnforcesActiveRole()
	if err != nil {
		return err
	}
	if !enforced || !h.HasPermit() {
		h.Printf("every gate stays closed")
		return nil
	}
	if err := h.OpenGate(h.OpenBaoGate()); err != nil {
		return err
	}
	h.Printf("opened OpenBao's gate: this machine's member is a non-voter")
	return nil
}

// Resume takes the role, also after stand-down.
func Resume(h *node.Host) error {
	if err := initEnforced(h); err != nil {
		return err
	}
	active, err := h.IsActive()
	if err != nil {
		return err
	}
	if active {
		h.Printf("this machine already holds the active role")
		return nil
	}
	if err := os.Remove(standDownRecord(h)); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := h.SyncPermit(); err != nil {
		return err
	}
	if err := requireClaimable(h); err != nil {
		return err
	}
	if err := h.Systemd.Start(node.ActiveTarget); err != nil {
		return err
	}
	h.Printf("this machine holds the active role")
	return nil
}

// StandDown gives the role up and keeps it given up. The record first, so that a
// crash in between leaves a machine that does not take the role back.
func StandDown(h *node.Host) error {
	if err := initEnforced(h); err != nil {
		return err
	}
	now := h.Now().UTC().Format(time.RFC3339) + "\n"
	if err := node.WriteDurably(standDownRecord(h), now, 0o644, nil); err != nil {
		return err
	}
	// The claim is named too: stopping the target alone returns while the claim's
	// release is still stopping the apps and OpenBao.
	if err := h.Systemd.Stop(node.ActiveTarget, "filone-claim.service"); err != nil {
		return err
	}
	h.Printf("this machine stood down; 'appliancectl active-role resume' takes the role again")
	return nil
}

// Reclaim is what reconcile does on every pass of a machine without the role:
// take it back when this machine was active last and every other machine says it
// does not lead. A machine that gives no answer may be the one that leads, so
// silence is a reason to wait, not to go on as Resume does.
func Reclaim(h *node.Host) error {
	if err := h.Init(); err != nil {
		return err
	}
	enforced, err := h.EnforcesActiveRole()
	if err != nil || !enforced {
		return err
	}
	if active, err := h.IsActive(); err != nil || active {
		return err
	}
	reason, silent, err := refusal(h)
	if err != nil {
		return checkFailed(err)
	}
	if reason != "" {
		h.Printf("  not taking the active role: %s", reason)
		return nil
	}
	if len(silent) > 0 {
		h.Printf("  not taking the active role back: machine %s's OpenBao does not say whether it was promoted", silent[0])
		return nil
	}
	h.Printf("  no other machine leads, so this machine takes the active role back")
	if h.Systemd.Start(node.ActiveTarget) != nil {
		return errors.New("could not take the active role back; 'journalctl -u filone-claim.service' says why")
	}
	return nil
}

// Status says whether this machine holds the role, and why not.
func Status(h *node.Host) error {
	if err := h.Init(); err != nil {
		return err
	}
	enforced, err := h.EnforcesActiveRole()
	if err != nil {
		return err
	}
	if !enforced {
		h.Printf("the active role is off on this machine: %s", errNotEnforced)
		return nil
	}
	active, err := h.IsActive()
	if err != nil {
		return err
	}
	if active {
		h.Printf("this machine holds the active role")
	} else {
		h.Printf("this machine does not hold the active role")
		reason, silent, err := refusal(h)
		if err != nil {
			reason = "the check failed: " + err.Error()
		}
		noteSilent(h, silent)
		if reason != "" {
			h.Printf("and may not take it: %s", reason)
		} else {
			h.Printf("and may take it with 'appliancectl active-role resume'")
		}
	}
	for _, gate := range []struct{ name, path string }{{"apps", h.AppsGate()}, {"OpenBao", h.OpenBaoGate()}} {
		state := "closed"
		if node.IsOpen(gate.path) {
			state = "open"
		}
		h.Printf("%s gate: %s", gate.name, state)
	}
	return nil
}
