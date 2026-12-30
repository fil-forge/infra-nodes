package openbaorole

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

const maxStepDowns = 3

var letterPattern = regexp.MustCompile(`^[a-z]$`)

// Switchover hands the leadership from this machine's OpenBao to another
// machine's, which becomes the only voter. readToken asks the operator for the
// node's root token.
func Switchover(h *node.Host, args []string, readToken func() (string, error)) error {
	if len(args) != 1 {
		return errors.New("pass the letter of the machine to hand over to, such as b")
	}
	target := args[0]
	if !letterPattern.MatchString(target) {
		return fmt.Errorf("the machine to hand over to is '%s'; pass its letter, such as b", target)
	}
	if err := h.Init(); err != nil {
		return err
	}
	if !h.OnPeerLink() {
		return offPeerLink()
	}
	if target == h.Machine {
		return fmt.Errorf("this is machine %s; name the machine to hand over to", target)
	}
	s := switchover{Host: h, target: target, targetID: h.MachineSetting(target, "OPENBAO_NODE_ID")}
	address := h.MachineSetting(target, "OPENBAO_ADDRESS")
	if s.targetID == "" || address == "" {
		return fmt.Errorf(`nodes/%s/machines/%[2]s/machine.env sets no OPENBAO_NODE_ID and
       OPENBAO_ADDRESS, so machine %[2]s is not on the peer link`, h.Node, target)
	}
	peer := node.Peer{Letter: target, Address: address}
	s.targetURL = peer.URL()

	h.Printf("=== switch over OpenBao (%s, machine %s to machine %s) ===", h.Node, h.Machine, target)
	h.Printf("[1/4] The root token")
	h.Printf("  paste the node's root token from 1Password (not echoed):")
	token, err := readToken()
	if err != nil {
		return fmt.Errorf("could not read the root token: %w", err)
	}
	if token == "" {
		return errors.New("no root token given")
	}
	h.BaoToken = token

	configuration, err := h.RaftConfiguration()
	if err != nil {
		return fmt.Errorf("could not read the Raft configuration with that token: %w", err)
	}
	server, listed := configuration.Server(s.targetID)
	if !listed {
		return fmt.Errorf(`the Raft configuration does not list %s. join-openbao.sh on machine %s
       joins it.`, s.targetID, target)
	}
	if err := s.checkAddresses(configuration); err != nil {
		return err
	}

	// A reconcile pass may recreate the container; it waits on this lock.
	if err := h.TakeDeployLock(); err != nil {
		return err
	}
	switch {
	case s.targetLeads():
		h.Printf("[2/4] and [3/4] Skipped: machine %s is active already", target)
	case !h.BaoIsActive() && server.Voter && h.PeerState(peer) == node.PeerUnknown:
		return fmt.Errorf(`neither this machine nor machine %[1]s is the active OpenBao, and machine %[1]s, which
       votes, gives no answer this machine can use. While its OpenBao is down there is no
       quorum, and no restart here brings a leader back. Once you know that machine %[1]s's
       OpenBao is stopped and stays stopped, run 'appliancectl openbao promote' on this
       machine, which makes it the leader and only voter. Machine %[1]s then needs a rejoin.`, target)
	case !h.BaoIsActive():
		return fmt.Errorf(`neither this machine nor machine %s is the active OpenBao, so nothing can be
       changed. 'docker logs %[2]s' on each machine says which one is the
       Raft leader: restart OpenBao on that one with 'docker restart %[2]s',
       and run this again here.`, target, node.BaoContainer)
	default:
		if err := s.makeTargetVote(); err != nil {
			return err
		}
		if err := s.stepDown(); err != nil {
			return err
		}
		h.Printf("  machine %s is active", target)
	}
	return s.finish()
}

type switchover struct {
	*node.Host
	target, targetID, targetURL string
}

// checkAddresses refuses when a member is not recorded at its machine's address.
// Once the other machine votes, it sends this one's votes and log entries to the
// recorded address, and when they do not arrive the node has two voters and no
// leader.
func (s switchover) checkAddresses(configuration node.RaftConfiguration) error {
	wrong, err := s.FindMisrecorded(configuration)
	if err != nil || len(wrong) == 0 {
		return err
	}
	const stop = "stop filone-reconcile.timer, then\n       OpenBao with 'docker stop " + node.BaoContainer + "'"
	first := wrong[0]
	var fix string
	switch first.Machine.Letter {
	case "":
		fix = fmt.Sprintf(`If a machine still runs under that id, it has to rejoin under its
       own. Otherwise 'bao operator raft remove-peer %s' under the root token removes it.`, first.NodeID)
	case s.Machine:
		fix = fmt.Sprintf(`Only a rejoin on an empty store corrects that, and it needs machine %[1]s to
       lead. Here, %[2]s.
       Then promote machine %[1]s with 'appliancectl openbao promote' unless it leads
       already, and run
       'appliancectl openbao rejoin %[1]s' here.`, s.target, stop)
	default:
		fix = fmt.Sprintf(`Only a rejoin on an empty store corrects that.
       On machine %s, %s, and run
       'appliancectl openbao rejoin %s' there.`, first.Machine.Letter, stop, s.Machine)
	}
	return fmt.Errorf(`%s, so a switchover could leave
       the node with two voters and no leader. Nothing was changed.
       %s`, first, fix)
}

func (s switchover) targetLeads() bool { return s.BaoLeaderAddress() == s.targetURL }

// votes reports whether a member votes in the configuration as it is now. known
// is false when that cannot be read or the member is not in it.
func (s switchover) votes(id string) (votes, known bool) {
	configuration, err := s.RaftConfiguration()
	if err != nil {
		return false, false
	}
	server, listed := configuration.Server(id)
	return server.Voter, listed
}

// errNotApplied is a change OpenBao accepted and autopilot did not make.
var errNotApplied = errors.New("the Raft configuration did not change")

// setVote changes whether a member votes and waits until the configuration
// shows it. OpenBao answers at once and autopilot applies the change seconds
// later, so a second request in between is refused as done already; that
// refusal counts as accepted.
func (s switchover) setVote(id string, vote bool) error {
	verb := "demote"
	if vote {
		verb = "promote"
	}
	client, err := s.Bao()
	if err != nil {
		return err
	}
	err = requestVote(client, id, vote)
	if err != nil && !strings.Contains(err.Error(), "is not a non-voter") && !strings.Contains(err.Error(), "is already a non-voter") {
		return fmt.Errorf("OpenBao refused to %s %s: %w", verb, id, err)
	}
	applied := waitFor(s.Host, func() bool {
		votes, known := s.votes(id)
		return known && votes == vote
	})
	if !applied {
		return errNotApplied
	}
	return nil
}

// explain replaces errNotApplied with what it means at this point.
func explain(err error, format string, args ...any) error {
	if errors.Is(err, errNotApplied) {
		return fmt.Errorf(format, args...)
	}
	return err
}

// makeTargetVote is step 2. With one voter, a leader that steps down gets its
// leadership back.
func (s switchover) makeTargetVote() error {
	if votes, _ := s.votes(s.targetID); votes {
		s.Printf("[2/4] Machine %s votes already", s.target)
		return nil
	}
	s.Printf("[2/4] Making machine %s a voter", s.target)
	client, err := s.Bao()
	if err != nil {
		return err
	}
	state, err := client.Sys().RaftAutopilotState()
	if err == nil && state == nil {
		err = errors.New("OpenBao has none")
	}
	if err != nil {
		return fmt.Errorf("could not read autopilot's state: %w", err)
	}
	if server := state.Servers[s.targetID]; server == nil || !server.Healthy {
		return fmt.Errorf(`autopilot does not report %s as healthy, so machine %s may be behind
       or unreachable. 'bao operator raft autopilot state' on this machine says more.`, s.targetID, s.target)
	}
	return explain(s.setVote(s.targetID, true),
		`machine %s is still a non-voter. Nothing else was changed: this machine leads
       as the only voter. Run this again.`, s.target)
}

// stepDown is step 3.
func (s switchover) stepDown() error {
	s.Printf("[3/4] Stepping down")
	for attempt := 1; ; attempt++ {
		client, err := s.Bao()
		if err != nil {
			return err
		}
		if err := client.Sys().StepDown(); err != nil {
			return fmt.Errorf(`OpenBao refused the step-down, and machine %s votes already:
       the node has two voters. Run this again. (%w)`, s.target, err)
		}
		kept := false
		for range tries {
			// Before the first look as well: this machine gives up at once, and the
			// other needs a second or two.
			s.Pause(retrySeconds)
			if s.targetLeads() {
				return nil
			}
			if kept = s.BaoIsActive(); kept {
				break
			}
		}
		if !kept {
			return fmt.Errorf(`no machine became active after the step-down, and the node has two voters, so
       every write fails and nothing can be changed. 'docker logs %[1]s'
       on each machine says which one is the Raft leader: restart OpenBao on that one
       with 'docker restart %[1]s', and run this again here. It goes on
       from whichever machine is active by then.`, node.BaoContainer)
		}
		if attempt < maxStepDowns {
			s.Printf("  this machine took the leadership back; stepping down again")
			continue
		}
		if err := s.setVote(s.targetID, false); err != nil {
			return explain(err, `this machine kept the leadership after %d step-downs, and machine %s
       is still a voter: the node has two voters. Run
       'bao operator raft demote %s' on this machine under the root token.`, attempt, s.target, s.targetID)
		}
		return fmt.Errorf(`this machine kept the leadership after %d step-downs. Machine %s is a
       non-voter again, so the node is as it was.`, attempt, s.target)
	}
}

// finish is step 4, then the check that the other machine is the only voter.
func (s switchover) finish() error {
	if votes, _ := s.votes(s.OpenBaoNodeID()); votes {
		s.Printf("[4/4] Making this machine a non-voter")
		err := s.setVote(s.OpenBaoNodeID(), false)
		if err := explain(err, "this machine is still a voter, so the node has two voters. Run this again."); err != nil {
			return err
		}
	} else {
		s.Printf("[4/4] This machine is a non-voter already")
	}
	configuration, err := s.RaftConfiguration()
	if err != nil {
		return fmt.Errorf("could not read the Raft configuration: %w", err)
	}
	// This machine is a non-voter now. The other one drops its permit when it
	// takes the active role, or on its next reconcile pass.
	if err := s.SyncPermit(); err != nil {
		return err
	}
	if voters := configuration.Voters(); voters != s.targetID {
		return fmt.Errorf(`the Raft voters are '%s', and only %s should vote. 'bao operator raft
       list-peers' shows the configuration.`, voters, s.targetID)
	}
	s.Printf(`
=== machine %s leads the node's OpenBao as its only voter ===
This machine replicates the store as a non-voter. It needs no rejoin.`, s.target)
	return nil
}
