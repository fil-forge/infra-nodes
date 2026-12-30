// Package standby checks whether the machine of a node without the active role
// could take it, and reports that for Alloy's textfile collector.
package standby

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/blobsync"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// Commands are the subcommands by name.
var Commands = map[string]func(*node.Host) error{"check": Check}

// check is one thing a standby needs. run says what it found, or fails with why
// the machine is not ready.
type check struct {
	name string
	run  question
}

// listChecks lists the checks in the order they are reported.
func listChecks(p peerAnswers) []check {
	return []check{
		{"postgres_streaming", checkPostgresStreaming},
		{"openbao_unsealed", checkOpenBaoUnsealed},
		{"tokens", checkTokens},
		{"images", checkImages},
		{"certificates", checkCertificates},
		{"storage", checkStorage},
		{"blob_copy", p.checkBlobCopy},
		{"postgres_synchronous", p.checkPostgresSynchronous},
		{"commit", p.checkCommit},
		{"chain_rpc", checkChainRPC},
		{"registrar", checkRegistrar},
	}
}

// errDoesNotApply is what a check returns on a node it says nothing about.
var errDoesNotApply = errors.New("does not apply to this node")

// limit is how long one check, or one question to the other machine, may take.
var limit = 10 * time.Second

type result struct {
	name   string
	ok     bool
	reason string
}

// Check runs the checks on a standby and writes its report. The timer runs it on
// both machines, and on one that is no standby it removes the report. A standby
// that is not ready is not an error. A machine that cannot tell whether it is
// one is, and keeps its report.
func Check(h *node.Host) error {
	if err := h.Init(); err != nil {
		return err
	}
	standby, err := isStandby(h)
	if err != nil {
		return err
	}
	var answers peerAnswers
	var results []result
	if standby {
		h.BaoToken = "" // the checks are about the host token
		if answers, err = askPeer(h); err != nil {
			return err
		}
		results = runChecks(h, answers)
		// A claim of the role can have completed meanwhile.
		if standby, err = isStandby(h); err != nil {
			return err
		}
	}
	if !standby {
		if err := os.Remove(reportFile(h)); !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	for _, r := range results {
		if !r.ok {
			h.Printf("%s: %s", r.name, r.reason)
		}
	}
	return errors.Join(writeAnswers(h, answers.kept), writeReport(h, results, answers.kept.NamedThisMachineAt))
}

// errNoAnswer leaves the report as it was: without systemd's word on the claim,
// this machine may be a standby or may be taking the role.
var errNoAnswer = errors.New("systemd gave no answer about filone-claim.service, so this machine may be taking the active role or giving it up, and nothing was checked. 'systemctl status filone-claim.service' says whether it answers now")

// isStandby reports whether this machine is the one of two that does not hold
// the active role, and is not taking it or giving it up either.
func isStandby(h *node.Host) (bool, error) {
	enforced, err := h.EnforcesActiveRole()
	if err != nil || !enforced {
		return false, err
	}
	peers, err := h.Peers()
	if err != nil || len(peers) != 1 {
		return false, err
	}
	runs, known, err := blobsync.RunsApps(h)
	if err == nil && !known {
		err = errNoAnswer
	}
	return !runs, err
}

type question func(*node.Host) (string, error)

// answer is what a question came to: some text, or why there is none.
type answer struct {
	text string
	err  error
}

// askAll asks questions side by side and returns their answers in the same
// order. One that takes longer than the limit fails, and is left behind until
// this process ends.
func askAll(h *node.Host, questions ...question) []answer {
	late, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	var pending []chan answer
	for _, ask := range questions {
		answered := make(chan answer, 1)
		pending = append(pending, answered)
		go func() {
			text, err := ask(h)
			answered <- answer{text, err}
		}()
	}
	answers := make([]answer, len(pending))
	for i, answered := range pending {
		select {
		case answers[i] = <-answered:
		case <-late.Done():
			// It may have answered while an earlier one was waited for.
			select {
			case answers[i] = <-answered:
			default:
				answers[i].err = fmt.Errorf("gave no answer within %s", limit)
			}
		}
	}
	return answers
}

// runChecks runs every check that applies.
func runChecks(h *node.Host, p peerAnswers) []result {
	checks := listChecks(p)
	var questions []question
	for _, c := range checks {
		questions = append(questions, c.run)
	}
	var results []result
	for i, a := range askAll(h, questions...) {
		if a.err == errDoesNotApply {
			continue
		}
		if a.err != nil {
			// On one line: some clients' errors have several.
			a.text = strings.Join(strings.Fields(a.err.Error()), " ")
		}
		results = append(results, result{checks[i].name, a.err == nil, a.text})
	}
	return results
}
