// Package pdpgate is the port of pdp-gate.sh: wait until restarting the named
// Piris will not cost a proof.
//
// Usage: pdp-gate <piri service>...
//
// An apps deploy gates one Piri at a time, because it recreates them one at a
// time. A platform deploy restarts Postgres under every Piri at once, so it
// names them all and the gate waits until every one of them reports safe in
// the same poll. Gating them one after another would let the first drift back
// into a challenge window while the gate waits on the last.
//
// `piri status upgrade-check` answers the question directly, by exit code:
//
//	0  safe
//	1  not safe: proving, in a challenge window it has not proven yet, or in a
//	   fault state. The output says which.
//	2  cannot tell
//
// It fails closed. A Piri that owes proofs and will not say whether one is in
// flight blocks the deploy until it answers or the timeout runs out; only a
// Piri with no proof set at all skips the wait.
//
// The gate runs in staging as well as production, because a gate that only
// runs in production is a gate nobody has tested.
//
// Env:
//
//	PDP_GATE_TIMEOUT   seconds to wait (default 2700, comfortably past one
//	                   calibration proving period)
//	PDP_GATE_INTERVAL  seconds between polls (default 30)
package pdpgate

import (
	"bytes"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "pdp-gate"

// Paths inside the container, the same for every Piri: each one mounts its
// own data directory at /data/piri.
const (
	piriConfig = "/data/piri/piri-config.toml"
	// Written by the entrypoint once `piri init` has returned. See the config
	// probe in owesProofs. The stamp replaced the snapshot; a Piri that has
	// not re-run init since still has only the snapshot, and the entrypoint
	// never deletes it, so a Piri where init has ever completed has at least
	// one of them.
	piriInitStamp    = "/data/piri/piri-init.stamp"
	piriBaseSnapshot = "/data/piri/piri-base-config.applied.toml"
)

// Main runs pdp-gate.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	timeoutText := h.Env.Default("PDP_GATE_TIMEOUT", "2700")
	intervalText := h.Env.Default("PDP_GATE_INTERVAL", "30")

	if len(args) == 0 {
		n.Die("usage: pdp-gate.sh <piri service>...")
	}

	var waiting []string
	for _, service := range args {
		if owesProofs(n, service) {
			waiting = append(waiting, service)
		}
	}
	if len(waiting) == 0 {
		h.Exit(0)
	}

	timeout, ok := shellInteger(timeoutText)
	if !ok {
		// bash's arithmetic refuses it, and errexit ends the script.
		h.Warn("pdp-gate.sh: line 58: %s: syntax error: invalid arithmetic operator", timeoutText)
		h.Exit(1)
	}
	deadline := h.Now().Unix() + timeout
	names := strings.Join(waiting, " ")

	h.Say("  waiting for a safe window for %s (timeout %ss)", names, timeoutText)
	for {
		allSafe := true
		lastAnswers := ""
		for _, service := range waiting {
			var buf bytes.Buffer
			r := h.Exec(sys.Cmd{Argv: []string{"docker", "exec", "-i", "filone-" + service,
				"piri", "status", "upgrade-check", "--config", piriConfig}, Stdout: &buf, Stderr: &buf})
			output := sys.TrimNewlines(buf.String())

			switch r.Code {
			case 0:
				h.Say("  %s: safe to restart", service)
			case 1:
				// A definite no. Piri's output already says "not safe" and
				// why, so it is printed as it is.
				h.Say("  %s: %s", service, output)
				allSafe = false
			default:
				// Piri is up and owes proofs but will not say whether one is
				// in flight, most often because the chain RPC is unreachable.
				// Treated as unsafe: the one benign cause was ruled out
				// before the loop.
				h.Say("  %s: cannot determine: %s", service, output)
				allSafe = false
			}
			lastAnswers += "\n         " + service + ": " + output
		}

		if allSafe {
			h.Exit(0)
		}

		if h.Now().Unix() >= deadline {
			n.Die(`no safe restart window for %s within %ss.
       Deploy aborted rather than risking a missed proof. The last answers were:%s
       Re-run once the challenge window has passed, or raise PDP_GATE_TIMEOUT if the
       proving period is longer than this. If a Piri is wedged and cannot answer at all,
       'docker stop filone-<service>' and re-run: a Piri that is already down has no
       proof in flight, and the deploy will proceed.`, names, timeoutText, lastAnswers)
		}

		interval, ok := sleepDuration(intervalText)
		if !ok {
			h.Warn("sleep: invalid time interval '%s'", intervalText)
			h.Warn("Try 'sleep --help' for more information.")
			h.Exit(1)
		}
		h.Sleep(interval)
	}
}

// owesProofs reports whether a restart of this Piri could cost a proof: false
// when there is nothing to wait for, and a death when the answer is unknown.
func owesProofs(n *node.Node, service string) bool {
	container := "filone-" + service

	// Nothing to interrupt. A Piri that has not started yet, or is already
	// down, has no proof in flight.
	if !n.ContainerRunning(container) {
		n.Say("  %s is not running; nothing to wait for", service)
		return false
	}

	// A Piri with no proof set has no proof to miss. That is the state a
	// first deploy is in, and it is also the one state where `upgrade-check`
	// cannot answer for a benign reason, so it is established here rather
	// than inferred from the check failing to answer. Everything past this
	// point owes proofs, and a check that will not answer is a reason to stop.
	//
	// The config is looked for before it is read. `piri init` writes it on
	// the first boot, and until init returns there is no file. Folding that
	// case into the read below would report it as a broken `docker exec`:
	// grep exits 2 for a file it cannot open, and the gate would stop a first
	// deploy every time.
	//
	// A missing config is not on its own proof that init never ran. Deleting
	// the file does not release an on-chain proof set, and a Piri already
	// serving from a config it loaded at startup keeps proving without it. So
	// a missing config sends the gate to a second question, below, and only a
	// Piri that answers "init has never completed" skips the wait.
	configProbe := n.Cmd("docker", "exec", "-i", container, "sh", "-c", `test -f "$1"`, "sh", piriConfig).Code
	switch configProbe {
	case 0:
	case 1:
		// The entrypoint writes piriInitStamp (piriBaseSnapshot, before it)
		// as its last step after `piri init` returns, so one exists only
		// where init has once completed. Neither, and no config, is the state
		// a first deploy is in: nothing on chain, nothing to miss, and
		// interrupting init costs nothing because init is safe to re-run.
		initProbe := n.Cmd("docker", "exec", "-i", container, "sh", "-c", `test -f "$1" || test -f "$2"`, "sh",
			piriInitStamp, piriBaseSnapshot).Code
		switch initProbe {
		case 1:
			n.Say("  %s has not run init yet; nothing to wait for", service)
			return false
		case 0:
			n.Die(`%s is gone from %s but init's stamp (or the older
       snapshot) is still there, so init has completed before and this Piri may hold a
       proof set and owe a proof. The deploy stops rather than restarting it. Restore
       the config, or if this Piri is being decommissioned, 'docker stop %s' and
       re-run: a Piri that is already down has no proof in flight.`, piriConfig, container, container)
		default:
			n.Die(`could not look for init's stamp or snapshot in %s (docker exec exited %d).
       Whether this Piri owes a proof is unknown, so the deploy stops rather than restarting it.`, container, initProbe)
		}
	default:
		n.Die(`could not look for %s in %s (docker exec exited %d).
       Whether this Piri owes a proof is unknown, so the deploy stops rather than restarting it.`, piriConfig, container, configProbe)
	}

	// Only grep's own exit 1 counts as "no proof set". The file is known to
	// exist by now, so a grep that exits 2 found it unreadable, and a docker
	// exec that could not run at all exits 125 or higher. Reading either as
	// an absent proof set would skip the gate on a daemon hiccup, the failure
	// this check exists to close.
	proofSetProbe := n.Cmd("docker", "exec", "-i", container, "grep", "-q", "proof_set", piriConfig).Code
	switch proofSetProbe {
	case 0:
		return true
	case 1:
		n.Say("  %s has no proof set yet; nothing to wait for", service)
		return false
	}
	n.Die(`could not read %s in %s (exit %d).
       Whether this Piri owes a proof is unknown, so the deploy stops rather than restarting it.`, piriConfig, container, proofSetProbe)
	return false
}

var decimalInteger = regexp.MustCompile(`^[ \t\n]*[-+]?[0-9]+[ \t\n]*$`)

// shellInteger is the value bash's arithmetic gives a timeout written as a
// decimal integer, the only form the gate documents.
func shellInteger(s string) (int64, bool) {
	if !decimalInteger.MatchString(s) {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return v, err == nil
}

var sleepArgument = regexp.MustCompile(`^([0-9]*\.?[0-9]*(?:[eE][-+]?[0-9]+)?)([smhd]?)$`)

// sleepDuration is the wait GNU sleep takes from one argument: a
// non-negative number of seconds, fractions allowed, with an optional s, m,
// h or d suffix.
func sleepDuration(s string) (time.Duration, bool) {
	m := sleepArgument.FindStringSubmatch(s)
	if m == nil || m[1] == "" || m[1] == "." {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil || v < 0 || math.IsInf(v, 0) {
		return 0, false
	}
	switch m[2] {
	case "m":
		v *= 60
	case "h":
		v *= 3600
	case "d":
		v *= 86400
	}
	return time.Duration(v * float64(time.Second)), true
}
