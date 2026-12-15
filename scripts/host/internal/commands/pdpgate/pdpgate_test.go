package pdpgate

import (
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// piri is one Piri as its container answers the gate.
type piri struct {
	running     bool
	configProbe int // test -f piri-config.toml
	initProbe   int // test -f stamp || test -f snapshot
	grepProbe   int // grep -q proof_set
	// answers are upgrade-check's exit codes and output, poll by poll; the
	// last repeats.
	answers []answer
	polls   int
}

type answer struct {
	code   int
	output string
}

type gate struct {
	*systest.Env
	piris  map[string]*piri
	status int
}

func newGate(t *testing.T, piris map[string]*piri) *gate {
	g := &gate{Env: systest.New(t), piris: piris}
	g.Run.Default = g.answer
	return g
}

// owing is a running Piri with a proof set whose upgrade-check answers.
func owing(answers ...answer) *piri { return &piri{running: true, answers: answers} }

func (g *gate) answer(c sys.Cmd) sys.Result {
	argv := c.Argv
	if systest.HasPrefix(argv, "docker", "inspect", "-f", "{{.State.Running}}") {
		p, ok := g.piris[strings.TrimPrefix(argv[4], "filone-")]
		if !ok {
			return systest.Fail(1, "Error: No such object\n")
		}
		if p.running {
			return systest.OK("true\n")
		}
		return systest.OK("false\n")
	}
	if !systest.HasPrefix(argv, "docker", "exec", "-i") {
		return sys.Result{}
	}
	p := g.piris[strings.TrimPrefix(argv[3], "filone-")]
	line := strings.Join(argv[4:], " ")
	switch {
	case line == `sh -c test -f "$1" sh /data/piri/piri-config.toml`:
		return sys.Result{Code: p.configProbe}
	case line == `sh -c test -f "$1" || test -f "$2" sh /data/piri/piri-init.stamp /data/piri/piri-base-config.applied.toml`:
		return sys.Result{Code: p.initProbe}
	case line == "grep -q proof_set /data/piri/piri-config.toml":
		return sys.Result{Code: p.grepProbe}
	case line == "piri status upgrade-check --config /data/piri/piri-config.toml":
		a := p.answers[min(p.polls, len(p.answers)-1)]
		p.polls++
		return sys.Result{Code: a.code, Stdout: []byte(a.output + "\n")}
	}
	return systest.Fail(99, "unexpected: "+line+"\n")
}

func (g *gate) gate(args ...string) {
	g.status = sys.Main(func() { Main(g.Host, args) })
}

func (g *gate) slept() []time.Duration { return g.Clock.Slept }

func TestPDPGate(t *testing.T) {
	t.Parallel()

	t.Run("refuses no Piri", func(t *testing.T) {
		t.Parallel()
		g := newGate(t, nil)
		g.gate()
		g.Check(g.status == 1, "exits 1")
		g.Check(g.Err.String() == "ERROR: usage: pdp-gate.sh <piri service>...\n", "prints the usage")
	})

	for _, tc := range []struct {
		name string
		p    *piri
		says string
	}{
		{"passes a Piri that is not running", &piri{running: false}, "  piri-0 is not running; nothing to wait for\n"},
		{"passes a Piri that has not run init", &piri{running: true, configProbe: 1, initProbe: 1},
			"  piri-0 has not run init yet; nothing to wait for\n"},
		{"passes a Piri with no proof set", &piri{running: true, grepProbe: 1},
			"  piri-0 has no proof set yet; nothing to wait for\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t, map[string]*piri{"piri-0": tc.p})
			g.gate("piri-0")
			g.Check(g.status == 0, "exits 0, got %d", g.status)
			g.Check(g.Output.String() == tc.says, "says why it does not wait: got %q", g.Output.String())
			g.Check(!g.Run.RanPrefix("docker exec -i filone-piri-0 piri status"), "asks no upgrade-check")
		})
	}

	for _, tc := range []struct {
		name   string
		p      *piri
		stderr string
	}{
		{"stops on a config gone after init", &piri{running: true, configProbe: 1, initProbe: 0},
			"ERROR: /data/piri/piri-config.toml is gone from filone-piri-0 but init's stamp (or the older\n" +
				"       snapshot) is still there, so init has completed before and this Piri may hold a\n" +
				"       proof set and owe a proof. The deploy stops rather than restarting it. Restore\n" +
				"       the config, or if this Piri is being decommissioned, 'docker stop filone-piri-0' and\n" +
				"       re-run: a Piri that is already down has no proof in flight.\n"},
		{"stops when it cannot look for the stamp", &piri{running: true, configProbe: 1, initProbe: 125},
			"ERROR: could not look for init's stamp or snapshot in filone-piri-0 (docker exec exited 125).\n" +
				"       Whether this Piri owes a proof is unknown, so the deploy stops rather than restarting it.\n"},
		{"stops when it cannot look for the config", &piri{running: true, configProbe: 126},
			"ERROR: could not look for /data/piri/piri-config.toml in filone-piri-0 (docker exec exited 126).\n" +
				"       Whether this Piri owes a proof is unknown, so the deploy stops rather than restarting it.\n"},
		{"stops when it cannot read the config", &piri{running: true, grepProbe: 2},
			"ERROR: could not read /data/piri/piri-config.toml in filone-piri-0 (exit 2).\n" +
				"       Whether this Piri owes a proof is unknown, so the deploy stops rather than restarting it.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t, map[string]*piri{"piri-0": tc.p})
			g.gate("piri-0")
			g.Check(g.status == 1, "exits 1, got %d", g.status)
			g.Check(g.Err.String() == tc.stderr, "says why: got %q", g.Err.String())
		})
	}

	t.Run("passes a Piri that is safe at once", func(t *testing.T) {
		t.Parallel()
		g := newGate(t, map[string]*piri{"piri-0": owing(answer{0, "safe"})})
		g.gate("piri-0")
		g.Check(g.status == 0, "exits 0")
		g.Check(g.Output.String() == "  waiting for a safe window for piri-0 (timeout 2700s)\n  piri-0: safe to restart\n",
			"says it is safe: got %q", g.Output.String())
		g.Check(len(g.slept()) == 0, "without waiting")
	})

	t.Run("waits until every Piri is safe in the same poll", func(t *testing.T) {
		t.Parallel()
		g := newGate(t, map[string]*piri{
			"piri-0": owing(answer{0, "safe"}, answer{1, "not safe: proving"}, answer{0, "safe"}),
			"piri-1": owing(answer{1, "not safe: in a challenge window"}, answer{0, "safe"}),
			"piri-2": {running: false},
		})
		g.Env.Env.Set("PDP_GATE_INTERVAL", "0.5")
		g.gate("piri-0", "piri-1", "piri-2")
		g.Check(g.status == 0, "exits 0, got %d", g.status)
		g.Check(g.Output.String() == "  piri-2 is not running; nothing to wait for\n"+
			"  waiting for a safe window for piri-0 piri-1 (timeout 2700s)\n"+
			"  piri-0: safe to restart\n"+
			"  piri-1: not safe: in a challenge window\n"+
			"  piri-0: not safe: proving\n"+
			"  piri-1: safe to restart\n"+
			"  piri-0: safe to restart\n"+
			"  piri-1: safe to restart\n", "polls both until one poll finds both safe: got %q", g.Output.String())
		g.Check(len(g.slept()) == 2 && g.slept()[0] == 500*time.Millisecond, "sleeps the interval between polls: %v", g.slept())
	})

	t.Run("gives up at the timeout with the last answers", func(t *testing.T) {
		t.Parallel()
		g := newGate(t, map[string]*piri{
			"piri-0": owing(answer{1, "not safe: proving"}),
			"piri-1": owing(answer{2, "chain RPC unreachable"}),
		})
		g.Env.Env.Set("PDP_GATE_TIMEOUT", "60")
		g.gate("piri-0", "piri-1")
		g.Check(g.status == 1, "exits 1, got %d", g.status)
		g.Check(g.Said("  piri-1: cannot determine: chain RPC unreachable\n"), "counts a Piri that cannot tell as unsafe")
		g.Check(g.Err.String() == "ERROR: no safe restart window for piri-0 piri-1 within 60s.\n"+
			"       Deploy aborted rather than risking a missed proof. The last answers were:\n"+
			"         piri-0: not safe: proving\n"+
			"         piri-1: chain RPC unreachable\n"+
			"       Re-run once the challenge window has passed, or raise PDP_GATE_TIMEOUT if the\n"+
			"       proving period is longer than this. If a Piri is wedged and cannot answer at all,\n"+
			"       'docker stop filone-<service>' and re-run: a Piri that is already down has no\n"+
			"       proof in flight, and the deploy will proceed.\n", "says why: got %q", g.Err.String())
		g.Check(len(g.slept()) == 2 && g.slept()[0] == 30*time.Second, "polls every 30s until the deadline: %v", g.slept())
	})

	t.Run("refuses an interval sleep refuses", func(t *testing.T) {
		t.Parallel()
		g := newGate(t, map[string]*piri{"piri-0": owing(answer{1, "not safe"})})
		g.Env.Env.Set("PDP_GATE_INTERVAL", "soon")
		g.gate("piri-0")
		g.Check(g.status == 1, "exits 1")
		g.Check(g.Err.String() == "sleep: invalid time interval 'soon'\nTry 'sleep --help' for more information.\n", "says so as sleep does: %q", g.Err.String())
	})

	t.Run("refuses a timeout that is not a number of seconds", func(t *testing.T) {
		t.Parallel()
		g := newGate(t, map[string]*piri{"piri-0": owing(answer{0, "safe"})})
		g.Env.Env.Set("PDP_GATE_TIMEOUT", "1.5")
		g.gate("piri-0")
		g.Check(g.status == 1, "exits 1")
		g.Check(!g.Run.RanPrefix("docker exec -i filone-piri-0 piri status"), "asks no upgrade-check")
	})
}
