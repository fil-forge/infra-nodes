// Package standby checks whether the machine of a node without the active role
// could take it, and reports that for Alloy's textfile collector.
package standby

import (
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
	run  func(*node.Host) (string, error)
}

// The checks in the order they run.
var checks = []check{
	{"postgres_streaming", checkPostgresStreaming},
	{"openbao_unsealed", checkOpenBaoUnsealed},
	{"tokens", checkTokens},
	{"images", checkImages},
	{"certificates", checkCertificates},
	{"storage", checkStorage},
	{"blob_copy", checkBlobCopy},
}

// errDoesNotApply is what a check returns on a node it says nothing about.
var errDoesNotApply = errors.New("does not apply to this node")

// limit is how long one check may take.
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
	var results []result
	if standby {
		results = runChecks(h)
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
	return writeReport(h, results)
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

// runChecks runs every check that applies. One that does not answer in time
// fails, and is left behind until this process ends.
func runChecks(h *node.Host) []result {
	h.BaoToken = "" // the checks are about the host token
	var results []result
	for _, c := range checks {
		type answer struct {
			reason string
			err    error
		}
		answered := make(chan answer, 1)
		go func() {
			reason, err := c.run(h)
			answered <- answer{reason, err}
		}()
		var a answer
		select {
		case a = <-answered:
		case <-time.After(limit):
			a.err = fmt.Errorf("gave no answer within %s", limit)
		}
		if a.err == errDoesNotApply {
			continue
		}
		if a.err != nil {
			// On one line: some clients' errors have several.
			a.reason = strings.Join(strings.Fields(a.err.Error()), " ")
		}
		results = append(results, result{c.name, a.err == nil, a.reason})
	}
	return results
}
