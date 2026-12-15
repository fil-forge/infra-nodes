package resetapps

import (
	"io"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/appstest"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// terminal is stdin that is a terminal, with what the operator types.
type terminal struct{ io.Reader }

func (terminal) IsTerminal() bool { return true }

type reset struct {
	*appstest.Node
	// mounts are each container's mounts, by destination.
	mounts       map[string]map[string]string
	databases    string
	timerEnabled bool
	timerActive  bool
}

// setup is a staging node with two Piris and Ingot running, each with data
// in its directory, and their three databases.
func setup(t *testing.T, stage string) *reset {
	t.Helper()
	r := &reset{
		Node: appstest.New(t, strings.Replace(appstest.DefaultEnv, "STAGE=staging", "STAGE="+stage, 1)),
		mounts: map[string]map[string]string{
			"filone-piri-0": {"/data/piri": "/mnt/fil-one/piri-0"},
			"filone-piri-1": {"/data/piri": "/mnt/fil-one/piri-1"},
			"filone-ingot":  {"/data": "/mnt/fil-one/ingot"},
		},
		databases:    "ingot\npiri_0\npiri_1\n",
		timerEnabled: true,
		timerActive:  true,
	}
	r.Containers["filone-platform-postgres-1"] = true
	r.Containers["filone-openbao"] = true
	for _, c := range []string{"filone-piri-0", "filone-piri-1", "filone-ingot"} {
		r.Containers[c] = true
	}
	for _, d := range []string{"/mnt/fil-one/piri-0", "/mnt/fil-one/piri-1", "/mnt/fil-one/ingot"} {
		r.Write(d+"/piri-config.toml", "[pdp]\nproof_set = 1\n")
		r.Write(d+"/blobs/a/b", "blob")
		r.Mkdir(d + "/lost+found")
	}
	r.Run.Handle(r.answer)
	return r
}

func (r *reset) answer(c sys.Cmd) (sys.Result, bool) {
	argv := c.Argv
	switch {
	case systest.HasPrefix(argv, "docker", "inspect", "-f") && strings.HasPrefix(argv[3], "{{range .Mounts}}"):
		m, ok := r.mounts[argv[4]]
		if !ok {
			return systest.Fail(1, "Error: No such object: "+argv[4]+"\n"), true
		}
		destination := strings.TrimSuffix(strings.TrimPrefix(argv[3], `{{range .Mounts}}{{if eq .Destination "`), `"}}{{.Source}}{{end}}{{end}}`)
		return systest.OK(m[destination] + "\n"), true
	case systest.HasPrefix(argv, "docker", "exec", "filone-platform-postgres-1", "psql") && systest.Contains(argv, "-At"):
		return systest.OK(r.databases), true
	case systest.HasPrefix(argv, "docker", "exec", "filone-platform-postgres-1", "psql"):
		return systest.OK(""), true
	case systest.HasPrefix(argv, "systemctl", "is-enabled"):
		return sys.Result{Code: map[bool]int{true: 0, false: 1}[r.timerEnabled]}, true
	case systest.HasPrefix(argv, "systemctl", "is-active"):
		return sys.Result{Code: map[bool]int{true: 0, false: 3}[r.timerActive]}, true
	}
	return sys.Result{}, false
}

func (r *reset) reset(args ...string) int { return r.Status(func() { Main(r.Host, args) }) }

// index is the position of the first command whose line starts with prefix,
// or -1.
func (r *reset) index(prefix string) int {
	for i, l := range r.Run.Lines() {
		if strings.HasPrefix(l, prefix) {
			return i
		}
	}
	return -1
}

// stoppedNothing reports that no app was stopped and nothing deleted.
func (r *reset) changedNothing() bool {
	return !r.Run.RanPrefix("docker stop") && !r.Run.RanPrefix("systemctl disable") &&
		!r.Run.RanPrefix("systemctl stop") && !r.Run.RanPrefix("docker exec filone-platform-postgres-1 psql -U admin -d admin -v ON_ERROR_STOP=1 --quiet") &&
		r.Exists("/mnt/fil-one/piri-0/blobs/a/b") && r.Exists("/mnt/fil-one/ingot/piri-config.toml")
}

// TestLibChecks ports lib.test.sh's checks of reset-apps.sh.
func TestLibChecks(t *testing.T) {
	t.Parallel()
	t.Run("reset-apps.sh", func(t *testing.T) {
		t.Parallel()

		r := setup(t, "staging")
		r.reset("--yes")
		r.Check(r.index("systemctl disable --now filone-reconcile.timer") >= 0 &&
			r.index("systemctl disable --now filone-reconcile.timer") < r.index("docker stop"),
			"disables the reconcile timer before it stops the apps")
		r.Check(r.index(`docker inspect -f {{range .Mounts}}{{if eq .Destination "/data/segments"}}`) >= 0 &&
			r.index(`docker inspect -f {{range .Mounts}}{{if eq .Destination "/data/segments"}}`) < r.index("docker stop"),
			"looks at Ingot's own catalog log filesystem before it stops the apps")

		r = setup(t, "staging")
		r.timerEnabled = false
		r.reset("--yes")
		r.Check(!r.Run.RanPrefix("systemctl disable") && r.index("systemctl stop filone-reconcile.timer") >= 0 &&
			r.index("systemctl stop filone-reconcile.timer") < r.index("docker stop"),
			"stops a reconcile timer that is active but not enabled, before it stops the apps")

		r = setup(t, "prod")
		status := r.reset()
		r.Check(status == 1 && r.Err.String() == "ERROR: refusing to reset the apps on stage 'prod' without --production\n" && r.changedNothing(),
			"refuses the prod stage without --production")

		r = setup(t, "prod")
		status = r.reset("--production", "--yes")
		r.Check(status == 1 && r.Err.String() == "ERROR: --yes is refused with --production; the confirmation is always asked for on prod\n" && r.changedNothing(),
			"always asks for the confirmation on prod")
	})
}

func TestResetApps(t *testing.T) {
	t.Parallel()

	t.Run("resets the apps on staging", func(t *testing.T) {
		t.Parallel()
		r := setup(t, "staging")
		status := r.reset("--yes")
		r.Check(status == 0, "succeeds, status %d", status)
		r.Check(r.Output.String() == `=== reset apps (test/node, staging) ===
  containers to stop, and the data directories to empty:
    filone-piri-0  /mnt/fil-one/piri-0
    filone-piri-1  /mnt/fil-one/piri-1
    filone-ingot  /mnt/fil-one/ingot
  databases to drop; provision-apps.sh recreates them empty:
    ingot
    piri_0
    piri_1
  kept: OpenBao, the seal token, every key and wallet, the hilt proof
[1/3] Stopping the apps
  disabled filone-reconcile.timer
  stopped filone-reconcile.timer
  stopping filone-ingot
  stopping filone-piri-0
  stopping filone-piri-1
[2/3] Dropping the databases
  dropped ingot
  dropped piri_0
  dropped piri_1
[3/3] Emptying the data directories
  emptied /mnt/fil-one/piri-0
  emptied /mnt/fil-one/piri-1
  emptied /mnt/fil-one/ingot

=== apps reset; they stay stopped ===
filone-reconcile.timer is disabled, so nothing starts them early.
Next: reset central (make reset-apps in infra-central), then:
  1. scripts/host/keygen.sh
  2. scripts/host/onboarding-request.sh, and run the make onboard-appliance
     commands it prints in infra-central
  3. scripts/host/provision-apps.sh
     (not deploy-apps.sh: only provision-apps.sh lets a Piri create a proof set)
  4. systemctl enable --now filone-reconcile.timer
`, "prints each step: got\n%s", r.Output.String())
		for _, d := range []string{"/mnt/fil-one/piri-0", "/mnt/fil-one/piri-1", "/mnt/fil-one/ingot"} {
			names, _ := r.Files.ReadDir(d)
			r.Check(len(names) == 1 && names[0] == "lost+found", "empties %s but for lost+found: %v", d, names)
		}
		r.Check(r.Run.Ran(`docker exec filone-platform-postgres-1 psql -U admin -d admin -v ON_ERROR_STOP=1 --quiet -c DROP DATABASE IF EXISTS "piri_1" WITH (FORCE)`),
			"drops each database")
		r.Check(r.Run.Ran(`docker exec filone-platform-postgres-1 psql -U admin -d admin -v ON_ERROR_STOP=1 -At -c SELECT datname FROM pg_database WHERE datname ~ '^(ingot|piri|piri_[0-9]+)$' ORDER BY datname`),
			"lists the app databases")
		r.Check(r.Run.Ran("systemctl stop filone-reconcile.service"), "stops the reconcile service")
		r.Check(len(r.Locks.Waits) == 1 && r.Locks.Waits[0].Path == r.Files.Path(node.DefaultLockFile), "takes the deploy lock")
		r.Check(r.Exists("/etc/fil-one/bao-token"), "keeps the node's files")
	})

	t.Run("asks for the confirmation and resets prod", func(t *testing.T) {
		t.Parallel()
		r := setup(t, "prod")
		r.Stdin = terminal{strings.NewReader("  reset-prod \n")}
		status := r.reset("--production")
		r.Check(status == 0, "succeeds, status %d", status)
		r.Check(r.Said("  kept: OpenBao, the seal token, every key and wallet, the hilt proof\n\nType reset-prod to continue: [1/3] Stopping the apps\n"),
			"asks after the summary")
		r.Check(!r.Exists("/mnt/fil-one/piri-0/blobs"), "empties the directories")
	})

	t.Run("names a node with no databases left and stopped apps", func(t *testing.T) {
		t.Parallel()
		r := setup(t, "staging")
		r.databases = ""
		r.timerEnabled, r.timerActive = false, false
		for c := range r.mounts {
			r.Containers[c] = false
		}
		status := r.reset("--yes")
		r.Check(status == 0, "succeeds")
		r.Check(r.Said("  databases to drop; provision-apps.sh recreates them empty:\n    none left\n"), "says no database is left")
		r.Check(r.Said("[1/3] Stopping the apps\n  the apps were already stopped\n[2/3] Dropping the databases\n[3/3]"), "says the apps were stopped")
		r.Check(!r.Run.RanPrefix("docker stop"), "stops nothing")
	})

	t.Run("finds a single Piri and Ingot on a bare-metal layout", func(t *testing.T) {
		t.Parallel()
		r := setup(t, "staging")
		delete(r.Containers, "filone-piri-0")
		delete(r.Containers, "filone-piri-1")
		r.Containers["filone-piri"] = true
		r.Containers["filone-piri-10"] = true
		r.Containers["filone-piri-2"] = true
		r.mounts["filone-piri"] = map[string]string{"/data/piri": "/mnt/data/fil-one/piri/piri"}
		r.mounts["filone-piri-2"] = map[string]string{"/data/piri": "/mnt/data/fil-one/piri/piri-2"}
		r.mounts["filone-piri-10"] = map[string]string{"/data/piri": "/mnt/data/fil-one/piri/piri-10"}
		r.mounts["filone-ingot"] = map[string]string{"/data": "/var/lib/fil-one/ingot-link", "/data/segments": "/mnt/segments"}
		for _, d := range []string{"/mnt/data/fil-one/piri/piri", "/mnt/data/fil-one/piri/piri-2", "/mnt/data/fil-one/piri/piri-10", "/var/lib/fil-one/ingot"} {
			r.Write(d+"/x", "x")
		}
		r.Files.Symlink("ingot", "/var/lib/fil-one/ingot-link")
		r.Mkdir("/mnt/segments/lost+found")
		status := r.reset("--yes")
		r.Check(status == 0, "succeeds, status %d", status)
		r.Check(r.Said("    filone-piri  /mnt/data/fil-one/piri/piri\n    filone-piri-2  /mnt/data/fil-one/piri/piri-2\n"+
			"    filone-piri-10  /mnt/data/fil-one/piri/piri-10\n    filone-ingot  /var/lib/fil-one/ingot\n"),
			"lists the Piris in index order and Ingot's resolved directory")
		r.Check(!r.Exists("/var/lib/fil-one/ingot/x"), "empties the directory the link names")
	})

	t.Run("prints its usage", func(t *testing.T) {
		t.Parallel()
		r := setup(t, "staging")
		status := r.reset("-h")
		r.Check(status == 0, "exits 0")
		r.Check(strings.HasPrefix(r.Out.String(), "Wipe Piri's and Ingot's state on a node, and keep everything that identifies\n"), "starts with the header comment")
		r.Check(strings.HasSuffix(r.Out.String(), "--production allows the reset on the prod stage. The confirmation is always\nasked for there: --yes is refused with it.\n"),
			"ends where the comment does")
		r.Check(len(r.Run.Calls()) == 0, "runs nothing")
	})

	notDir := func(r *reset) {
		r.Write("/mnt/fil-one/piri-file", "x")
		r.mounts["filone-piri-1"]["/data/piri"] = "/mnt/fil-one/piri-file"
	}
	for _, tc := range []struct {
		name   string
		stage  string
		args   []string
		stdin  io.Reader
		prep   func(r *reset)
		stderr string
	}{
		{name: "refuses an unknown argument", args: []string{"--force"},
			stderr: "ERROR: unknown argument: --force (usage: reset-apps.sh [--yes] | --production)\n"},
		{name: "refuses --production on staging", args: []string{"--production"},
			stderr: "ERROR: --production is for the prod stage; this node's stage is 'staging'\n"},
		{name: "refuses another stage", stage: "dev", args: []string{"--yes"},
			stderr: "ERROR: refusing to reset the apps on stage 'dev'; only staging and prod can be reset\n"},
		{name: "refuses a node whose Postgres is down", args: []string{"--yes"},
			prep:   func(r *reset) { r.Containers["filone-platform-postgres-1"] = false },
			stderr: "ERROR: filone-platform-postgres-1 is not running; run deploy-platform.sh first\n"},
		{name: "refuses while another deploy holds the lock", args: []string{"--yes"},
			prep:   func(r *reset) { r.Locks.Held = map[string]bool{r.Files.Path(node.DefaultLockFile): true} },
			stderr: "ERROR: another deploy has held /run/fil-one/deploy.lock for 3600s.\n       'fuser -v /run/fil-one/deploy.lock' names the process holding it.\n"},
		{name: "fails when Docker cannot list the containers", args: []string{"--yes"},
			prep:   func(r *reset) { r.Run.On(systest.Fail(1, "daemon down\n"), "docker", "ps") },
			stderr: "daemon down\nERROR: could not list containers\n"},
		{name: "refuses a box with no app container", args: []string{"--yes"},
			prep: func(r *reset) {
				for c := range r.mounts {
					delete(r.Containers, c)
				}
			},
			stderr: "ERROR: no filone-piri* or filone-ingot container on this box; nothing to reset\n"},
		{name: "fails when a container cannot be inspected", args: []string{"--yes"},
			prep:   func(r *reset) { delete(r.mounts, "filone-piri-1") },
			stderr: "Error: No such object: filone-piri-1\nERROR: could not inspect filone-piri-1\n"},
		{name: "refuses a container with nothing mounted", args: []string{"--yes"},
			prep:   func(r *reset) { r.mounts["filone-ingot"] = map[string]string{} },
			stderr: "ERROR: filone-ingot has nothing mounted at /data\n"},
		{name: "refuses a directory that does not resolve", args: []string{"--yes"},
			prep:   func(r *reset) { r.mounts["filone-piri-0"]["/data/piri"] = "/mnt/gone/piri-0" },
			stderr: "ERROR: filone-piri-0 mounts /mnt/gone/piri-0, which does not resolve\n"},
		{name: "refuses a directory that resolves to /", args: []string{"--yes"},
			prep:   func(r *reset) { r.mounts["filone-piri-0"]["/data/piri"] = "/mnt/.." },
			stderr: "ERROR: filone-piri-0 mounts /mnt/.., which resolves to '/'\n"},
		{name: "refuses a mount that is not a directory", args: []string{"--yes"}, prep: notDir,
			stderr: "ERROR: filone-piri-1 mounts /mnt/fil-one/piri-file, which is not a directory\n"},
		{name: "refuses the control volume", args: []string{"--yes"},
			prep: func(r *reset) {
				r.Mkdir("/mnt/fil-one/control/piri")
				r.mounts["filone-piri-0"]["/data/piri"] = "/mnt/fil-one/control/piri"
			},
			stderr: "ERROR: filone-piri-0 mounts /mnt/fil-one/control/piri, on the control volume; refusing to empty it\n"},
		{name: "refuses a directory outside the data roots", args: []string{"--yes"},
			prep: func(r *reset) {
				r.Mkdir("/srv/piri-0")
				r.mounts["filone-piri-0"]["/data/piri"] = "/srv/piri-0"
			},
			stderr: "ERROR: filone-piri-0 mounts /srv/piri-0, outside /mnt/fil-one, /mnt/data/fil-one and /var/lib/fil-one; refusing to empty it\n"},
		{name: "refuses a directory not named for an app", args: []string{"--yes"},
			prep: func(r *reset) {
				r.Mkdir("/mnt/fil-one/blobs")
				r.mounts["filone-piri-0"]["/data/piri"] = "/mnt/fil-one/blobs"
			},
			stderr: "ERROR: filone-piri-0 mounts /mnt/fil-one/blobs, which is not named for an app; refusing to empty it\n"},
		{name: "refuses an Ingot catalog log that holds data", args: []string{"--yes"},
			prep: func(r *reset) {
				r.mounts["filone-ingot"]["/data/segments"] = "/mnt/segments"
				r.Write("/mnt/segments/lost+found/seg-1", "x")
			},
			stderr: "ERROR: filone-ingot keeps its catalog log in /mnt/segments, a mount of its own that this\n       reset does not empty, and it holds data (/mnt/segments/lost+found/seg-1). Nothing was changed.\n"},
		{name: "fails when the catalog log cannot be looked in", args: []string{"--yes"},
			prep:   func(r *reset) { r.mounts["filone-ingot"]["/data/segments"] = "/mnt/segments" },
			stderr: "find: '/mnt/segments': No such file or directory\nERROR: could not look in /mnt/segments\n"},
		{name: "fails when the databases cannot be listed", args: []string{"--yes"},
			prep: func(r *reset) {
				r.Run.On(systest.Fail(2, "psql: connection refused\n"), "docker", "exec", "filone-platform-postgres-1", "psql", "-U", "admin", "-d", "admin", "-v", "ON_ERROR_STOP=1", "-At")
			},
			stderr: "psql: connection refused\nERROR: could not list the databases in filone-platform-postgres-1\n"},
		{name: "refuses to ask without a terminal", stage: "prod", args: []string{"--production"},
			stderr: "ERROR: no terminal to confirm on; pass --yes to reset without asking\n"},
		{name: "stops on another answer", args: nil, stdin: terminal{strings.NewReader("yes\n")},
			stderr: "Type reset-staging to continue: ERROR: not confirmed; nothing was changed\n"},
		{name: "stops at the end of input", args: nil, stdin: terminal{strings.NewReader("reset-staging")},
			stderr: "Type reset-staging to continue: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stage := tc.stage
			if stage == "" {
				stage = "staging"
			}
			r := setup(t, stage)
			if tc.prep != nil {
				tc.prep(r)
			}
			if tc.stdin != nil {
				r.Stdin = tc.stdin
			}
			status := r.reset(tc.args...)
			r.Check(status == 1, "exits 1, got %d", status)
			r.Check(r.Err.String() == tc.stderr, "says why: got %q", r.Err.String())
			r.Check(r.changedNothing(), "changes nothing")
		})
	}

	for _, tc := range []struct {
		name   string
		prep   func(r *reset)
		stderr string
		after  string
	}{
		{"fails when the timer cannot be disabled",
			func(r *reset) { r.Run.On(systest.Fail(1, "denied\n"), "systemctl", "disable") },
			"ERROR: could not disable filone-reconcile.timer\n", "[1/3] Stopping the apps\n"},
		{"fails when the timer cannot be stopped",
			func(r *reset) { r.Run.On(systest.Fail(1, "denied\n"), "systemctl", "stop", "filone-reconcile.timer") },
			"denied\nERROR: could not stop filone-reconcile.timer\n", "  disabled filone-reconcile.timer\n"},
		{"fails when an app cannot be stopped",
			func(r *reset) { r.Run.On(systest.Fail(1, "stuck\n"), "docker", "stop", "filone-piri-0") },
			"stuck\nERROR: could not stop filone-piri-0\n", "  stopping filone-piri-0\n"},
		{"fails when a database cannot be dropped",
			func(r *reset) {
				r.Run.On(systest.Fail(3, "ERROR:  database is in use\n"), "docker", "exec", "filone-platform-postgres-1", "psql", "-U", "admin", "-d", "admin", "-v", "ON_ERROR_STOP=1", "--quiet", "-c", `DROP DATABASE IF EXISTS "piri_0" WITH (FORCE)`)
			},
			"ERROR:  database is in use\nERROR: could not drop database piri_0\n", "  dropped ingot\n"},
		{"fails on a directory mounted further down",
			func(r *reset) {
				dev := r.Files.DeviceOf
				segments := r.Files.Path("/mnt/fil-one/ingot/segments")
				r.Mkdir("/mnt/fil-one/ingot/segments")
				r.Files.DeviceOf = func(p string) (uint64, error) {
					if r.Files.Path(p) == segments {
						return 3, nil
					}
					return dev(p)
				}
			},
			"rm: skipping '/mnt/fil-one/ingot/segments', since it's on a different device\nERROR: could not empty /mnt/fil-one/ingot\n",
			"  emptied /mnt/fil-one/piri-1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := setup(t, "staging")
			tc.prep(r)
			status := r.reset("--yes")
			r.Check(status == 1, "exits 1, got %d", status)
			r.Check(r.Err.String() == tc.stderr, "says why: got %q", r.Err.String())
			r.Check(strings.HasSuffix(r.Out.String(), tc.after), "after %q", tc.after)
		})
	}
}
