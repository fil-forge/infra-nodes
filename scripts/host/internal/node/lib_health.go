package node

import (
	"strconv"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// --- Health --------------------------------------------------------------------

// WaitHealthy is wait_healthy: wait until every container in a compose
// project is ready, or fail. Given service names, wait for those alone: a
// rolling restart waits for the service it just recreated, so one already
// unhealthy further down the line does not stop the rollout before it
// reaches it. lib.sh's default timeout was 300 seconds; every caller names
// its own.
//
// Ported from smelt's staging deploy, including the two races it encodes. A
// crash-looping container oscillates faster than this polls, so a single
// `compose ps` snapshot can catch it mid-restart and read it as running:
// RestartCount from `docker inspect` is the non-racy signal, read together
// with StartedAt so an old restart is not mistaken for a crash loop now. And
// a service that comes up clean and dies two seconds later would pass a
// single poll, so the whole project has to read ready twice in a row, at
// least one sleep apart.
func (n *Node) WaitHealthy(compose ComposeFunc, timeoutSeconds int, services ...string) {
	deadline := n.Now().Unix() + int64(timeoutSeconds)
	readyStreak := 0

	n.Say("==> waiting for health (timeout %ds)", timeoutSeconds)
	for {
		bad, pending := 0, 0

		// Both commands are read whole before the rows are, so a docker
		// daemon that went down after `up` fails here rather than yielding
		// no rows, which would read as every service healthy.
		ps := n.Exec(sys.Cmd{Argv: compose(append([]string{"ps", "-aq"}, services...)...), Stderr: n.Stderr})
		if !ps.OK() {
			n.Die("could not list the project's containers")
		}
		ids := ps.Out()
		if ids == "" {
			suffix := ""
			if len(services) > 0 {
				suffix = " for " + strings.Join(services, " ")
			}
			n.Die("the project has no containers%s", suffix)
		}
		inspect := n.Exec(sys.Cmd{Argv: append([]string{"docker", "inspect", "-f",
			"{{.Name}}|{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}|{{.RestartCount}}|{{.State.ExitCode}}|{{.State.StartedAt}}"},
			sys.Fields(ids)...), Stderr: n.Stderr})
		if !inspect.OK() {
			n.Die("could not inspect the project's containers")
		}

		for _, line := range strings.Split(inspect.Out(), "\n") {
			f := libReadFields(line, '|', 6)
			name, status, health, restarts, exitcode, startedAt := strings.TrimPrefix(f[0], "/"), f[1], f[2], f[3], f[4], f[5]
			switch status {
			case "running":
				// RestartCount is cumulative over a container's whole life,
				// so one old restart would otherwise fail every deploy from
				// here on. Only a restart since this run began says anything
				// about what this run did.
				if r, _ := strconv.Atoi(restarts); r > 0 && libStartedEpoch(startedAt) >= n.DeployStart.Unix() {
					n.Say("  crash-looping (restarts=%s): %s", restarts, name)
					bad++
				} else {
					switch health {
					case "starting":
						pending++
					case "unhealthy":
						n.Say("  unhealthy: %s", name)
						bad++
					}
				}
			case "restarting":
				n.Say("  restarting (restarts=%s): %s", restarts, name)
				bad++
			case "exited":
				// One-shot containers are fine once they exit 0.
				if exitcode != "0" {
					n.Say("  exited (%s): %s", exitcode, name)
					bad++
				}
			case "dead":
				n.Say("  dead: %s", name)
				bad++
			default:
				pending++
			}
		}

		if bad > 0 {
			n.Stream(compose(append([]string{"ps", "-a"}, services...)...)...)
			n.Die("%d service(s) crash-looping, dead or unhealthy", bad)
		}
		if pending == 0 {
			readyStreak++
			if readyStreak >= 2 {
				n.Say("  all services healthy")
				return
			}
		} else {
			readyStreak = 0
		}
		if n.Now().Unix() >= deadline {
			n.Stream(compose(append([]string{"ps", "-a"}, services...)...)...)
			n.Die("timed out waiting for health")
		}
		n.Sleep(5 * time.Second)
	}
}

// libReadFields is `IFS=<sep> read -r a b c ...` into count variables: one
// field per separator, the last taking the rest of the line, missing ones
// empty.
func libReadFields(line string, sep byte, count int) []string {
	out := make([]string, count)
	for i := 0; i < count-1; i++ {
		j := strings.IndexByte(line, sep)
		if j < 0 {
			out[i] = line
			line = ""
			for k := i + 1; k < count; k++ {
				out[k] = ""
			}
			return out
		}
		out[i] = line[:j]
		line = line[j+1:]
	}
	out[count-1] = line
	return out
}

// libStartedEpoch is `date -d <StartedAt> +%s`, or 0 when it cannot be read.
func libStartedEpoch(startedAt string) int64 {
	t, err := time.Parse(time.RFC3339Nano, startedAt)
	if err != nil {
		return 0
	}
	return t.Unix()
}
