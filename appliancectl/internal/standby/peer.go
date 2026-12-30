package standby

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// answerAge is how long an answer of the other machine counts.
const answerAge = 10 * time.Minute

// kept is an answer of the other machine and when it gave it.
type kept struct {
	Answer string    `json:"answer"`
	At     time.Time `json:"at"`
}

// keptAnswers outlast the other machine: its last answers are on the control
// volume, for the operator who reads them once it is gone.
type keptAnswers struct {
	SynchronousStandbyNames kept `json:"synchronous_standby_names,omitzero"`
	// The last answer above that named this machine, whatever later ones say.
	NamedThisMachineAt time.Time `json:"named_this_machine_at,omitzero"`
	Commit             kept      `json:"commit,omitzero"`
}

func answersFile(h *node.Host) string {
	return filepath.Join(h.ControlDir, "standby-peer-answers.json")
}

// readAnswers reads the kept answers. A file that is missing or cannot be read
// holds none.
func readAnswers(h *node.Host) keptAnswers {
	var answers keptAnswers
	content, err := os.ReadFile(answersFile(h))
	if err != nil || json.Unmarshal(content, &answers) != nil {
		return keptAnswers{}
	}
	return answers
}

// writeAnswers keeps the answers, unless the file holds them already.
func writeAnswers(h *node.Host, answers keptAnswers) error {
	if answers == readAnswers(h) {
		return nil
	}
	content, err := json.MarshalIndent(answers, "", "  ")
	if err != nil {
		return err
	}
	return node.WriteDurably(answersFile(h), string(content)+"\n", 0o644, nil)
}

// peerAnswers is what the other machine said last, in this run or before.
type peerAnswers struct {
	peer node.Peer
	kept keptAnswers
	// Why it gave no answer in this run.
	namesErr, commitErr error
}

// askPeer asks the node's other machine which standby its Postgres waits for and
// which commit it runs, and puts its answers in place of the kept ones.
func askPeer(h *node.Host, peer node.Peer) peerAnswers {
	h.BaoToken = "" // the checks, and what they ask, are about the host token
	p := peerAnswers{peer: peer, kept: readAnswers(h)}
	answers := askAll(h, askSynchronousStandbyNames, func(h *node.Host) (string, error) { return askCommit(h, p.peer) })
	now := h.Now().UTC().Truncate(time.Second)
	if p.namesErr = answers[0].err; p.namesErr == nil {
		p.kept.SynchronousStandbyNames = kept{answers[0].text, now}
		if waitsForStandby(answers[0].text, standbyName(h)) {
			p.kept.NamedThisMachineAt = now
		}
	}
	if p.commitErr = answers[1].err; p.commitErr == nil {
		p.kept.Commit = kept{answers[1].text, now}
	}
	return p
}

// standbyName is what this machine's Postgres calls itself to the primary.
func standbyName(h *node.Host) string { return "machine_" + h.Machine }

var (
	standbyListPattern = regexp.MustCompile(`(?is)^\s*(?:(FIRST|ANY)\s+)?(\d+)\s*\((.*)\)\s*$`)
	standbyNamePattern = regexp.MustCompile(`"((?:[^"]|"")*)"|([^\s,"]+)`)
)

// waitsForStandby reports whether synchronous_standby_names makes every commit
// wait for a standby. The value is a list of names, which waits for the first;
// n (list) or FIRST n (list), which waits for the first n; or ANY n (list),
// which waits for all only when n is their number. Postgres ignores case and
// takes * for every standby, which on a node of two machines is this one.
func waitsForStandby(setting, standby string) bool {
	waited, any := 1, false
	if list := standbyListPattern.FindStringSubmatch(setting); list != nil {
		any = strings.EqualFold(list[1], "ANY")
		waited, _ = strconv.Atoi(list[2])
		setting = list[3]
	}
	names := standbyNamePattern.FindAllStringSubmatch(setting, -1)
	if any && waited < len(names) {
		return false
	}
	for _, match := range names[:min(waited, len(names))] {
		name := strings.ReplaceAll(match[1], `""`, `"`) + match[2]
		if name == "*" || strings.EqualFold(name, standby) {
			return true
		}
	}
	return false
}

func askSynchronousStandbyNames(h *node.Host) (string, error) {
	peers, err := h.PostgresPeers()
	if err != nil {
		return "", err
	}
	if len(peers) != 1 {
		return "", fmt.Errorf("%d other machines set POSTGRES_ADDRESS, not one", len(peers))
	}
	password, err := readSecret(h, "postgres", "replication_password")
	if err != nil {
		return "", err
	}
	row, err := h.Postgres.Replicate(peers[0].Address, password, "SHOW synchronous_standby_names")
	if err != nil {
		return "", err
	}
	if len(row) != 1 {
		return "", errors.New("Postgres returned no row")
	}
	return row[0], nil
}

func askCommit(h *node.Host, peer node.Peer) (string, error) {
	host, err := h.FindPiriHostname()
	if err != nil {
		return "", err
	}
	status, err := readNodeStatus(context.Background(), newPublicClient(h, peer.Address), host)
	if err != nil {
		return "", err
	}
	// A Caddy that routes clients to the other machine answers for it.
	if status.Machine != peer.Letter {
		return "", fmt.Errorf("machine %q answered at machine %s's address", status.Machine, peer.Letter)
	}
	commit := status.Projects.Reconcile.Revision
	if !commitPattern.MatchString(commit) {
		return "", errors.New("the status document gives no reconcile revision")
	}
	return commit, nil
}

// describeNames says what a value of synchronous_standby_names means here.
func describeNames(h *node.Host, setting string) string {
	switch {
	case waitsForStandby(setting, standbyName(h)):
		return "named this machine"
	case strings.TrimSpace(setting) == "":
		return "named no standby"
	}
	return fmt.Sprintf("gave %s, by which not every commit waits for this machine", setting)
}

func (p peerAnswers) checkPostgresSynchronous(h *node.Host) (string, error) {
	if !h.OnPostgresPeerLink() {
		return "", errors.New("this machine's machine.env sets no POSTGRES_ADDRESS, so its Postgres is no other machine's standby")
	}
	last := p.kept.SynchronousStandbyNames
	named := describeNames(h, last.Answer)
	switch {
	case last.At.IsZero():
		return "", fmt.Errorf("machine %s has never said which standby it waits for: %w", p.peer.Letter, p.namesErr)
	case isAhead(h.Now(), last.At):
		return "", fmt.Errorf("machine %s's last answer is recorded at %s, which is in the future", p.peer.Letter, formatTime(last.At))
	case !isFresh(h.Now(), last.At, answerAge):
		return "", fmt.Errorf("machine %s's last answer, at %s, is older than 10 minutes and %s; now: %w",
			p.peer.Letter, formatTime(last.At), named, p.namesErr)
	case !waitsForStandby(last.Answer, standbyName(h)):
		return "", fmt.Errorf("machine %s's last answer, at %s, %s", p.peer.Letter, formatTime(last.At), named)
	}
	return fmt.Sprintf("machine %s named this machine at %s", p.peer.Letter, formatTime(last.At)), nil
}

var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (p peerAnswers) checkCommit(h *node.Host) (string, error) {
	content, _ := os.ReadFile(filepath.Join(h.ControlDir, "state", "revisions", "reconcile"))
	own, last := strings.TrimSpace(string(content)), p.kept.Commit
	switch {
	case !commitPattern.MatchString(own):
		return "", errors.New("this machine has recorded no reconcile revision")
	case !commitPattern.MatchString(last.Answer):
		return "", fmt.Errorf("machine %s's commit has never been read: %w", p.peer.Letter, p.commitErr)
	case isAhead(h.Now(), last.At):
		return "", fmt.Errorf("machine %s's commit is recorded as read at %s, which is in the future", p.peer.Letter, formatTime(last.At))
	case !isFresh(h.Now(), last.At, answerAge):
		return "", fmt.Errorf("machine %s's commit was last read at %s, over 10 minutes ago; now: %w",
			p.peer.Letter, formatTime(last.At), p.commitErr)
	case own != last.Answer:
		return "", fmt.Errorf("machine %s is at commit %s and this machine at %s", p.peer.Letter, last.Answer[:8], own[:8])
	}
	return "both machines are at commit " + own[:8], nil
}
