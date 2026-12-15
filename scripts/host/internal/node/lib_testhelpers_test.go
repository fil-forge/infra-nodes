package node

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// laNew is a Node as Init would leave it, on a fresh test root: node
// test/node, checked out at /srv/infra-nodes, its state directory and the
// secrets tmpfs created.
func laNew(t *testing.T) (*Node, *systest.Env) {
	t.Helper()
	e := systest.New(t)
	n := New(e.Host)
	n.Name = "test/node"
	n.Checkout = "/srv/infra-nodes"
	n.NodeDir = n.Checkout + "/nodes/" + n.Name
	n.StateDir = n.ControlDir + "/state"
	n.MetricsDir = n.StateDir + "/metrics"
	n.RevisionsDir = n.StateDir + "/revisions"
	e.Mkdir(n.StateDir)
	e.Mkdir(SecretsDir)
	e.Mkdir(n.NodeDir)
	return n, e
}

// laRun runs fn as the bash tests ran a helper in a subshell: its exit
// status, with Die and Exit caught.
func laRun(fn func()) int { return sys.Catch(fn) }

// laCalled reports whether a command line matching the regular expression
// ran, as the bash tests' `called` grepped their call log.
func laCalled(e *systest.Env, pattern string) bool {
	re := regexp.MustCompile(pattern)
	for _, l := range e.Run.Lines() {
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

// laMounts puts each directory on a filesystem of its own, as the bash
// tests' stub stat did for a path in $STUB_STATE/mounts.
func laMounts(e *systest.Env, dirs ...string) {
	base := e.Files.DeviceOf
	e.Files.DeviceOf = func(p string) (uint64, error) {
		for i, d := range dirs {
			if p == d {
				if _, err := os.Stat(e.Files.Path(p)); err != nil {
					return 0, err
				}
				return uint64(10 + i), nil
			}
		}
		return base(p)
	}
}

// laRepo is the repository's root, for the tests that read committed files.
func laRepo(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "..")
}

// laReadRepo is a committed file's content.
func laReadRepo(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(laRepo(t), rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// laNodeEnv is a committed node.env's assignments, as `set -a; . node.env`
// sets them.
func laNodeEnv(t *testing.T, node string) [][2]string {
	t.Helper()
	kv, err := sys.ParseEnvFile(laReadRepo(t, "nodes/"+node+"/node.env"))
	if err != nil {
		t.Fatalf("nodes/%s/node.env: %v", node, err)
	}
	return kv
}

// laLoadNodeEnv sets a committed node.env into the Env.
func laLoadNodeEnv(t *testing.T, n *Node, node string) {
	t.Helper()
	for _, p := range laNodeEnv(t, node) {
		n.Env.Set(p[0], p[1])
	}
}

// laComposeSub is the compose subcommand of a docker compose command line,
// past the global options lib.sh gives it.
func laComposeSub(argv []string) []string {
	for i := 2; i < len(argv); i++ {
		switch argv[i] {
		case "--project-directory", "-p", "--env-file", "-f":
			i++
			continue
		}
		return argv[i:]
	}
	return nil
}

// laHasLine reports whether text has line as one of its lines.
func laHasLine(text, line string) bool {
	for _, l := range strings.Split(text, "\n") {
		if l == line {
			return true
		}
	}
	return false
}

// laOK and laFail are results for a handler.
func laOK(stdout string) sys.Result { return systest.OK(stdout) }
func laFail(code int, stderr string) sys.Result {
	return systest.Fail(code, stderr)
}
