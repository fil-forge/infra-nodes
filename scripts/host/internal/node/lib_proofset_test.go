package node

// The port of scripts/host/tests/proof-set-guard.test.sh: the rule that only
// provision-apps lets a Piri create a proof set. Both halves:
// WriteNewProofSetMarkers, and the Piri entrypoint, which passes
// --require-existing-proof-set to every init the marker does not allow.
//
// The entrypoint is a shell script that runs in a container and stays one,
// so its cases run a copy of the staging entrypoint with real sh, its
// absolute paths (/data/piri, /keys, /usr/bin/piri, /proc/mounts and the
// rest) moved under a temporary directory. A stub piri stands in for the
// binary: its init writes the arguments it got to $STUB_STATE/init-args and
// acts on a fake database, $STUB_STATE/db-proof-set. With a proof set there
// it writes a config naming it; with none it creates proof set 7, unless it
// got --require-existing-proof-set, and then refuses.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

func TestWriteNewProofSetMarkers(t *testing.T) {
	t.Parallel()
	t.Run("write_new_proof_set_markers", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		// lib.test.sh replaced piri_data_dir; here the definition it reads
		// names each Piri's volume.
		var services []string
		for i := 0; i < 4; i++ {
			services = append(services, fmt.Sprintf(`"piri-%d": {"volumes": [{"type": "bind", "source": "/work/volumes/piri-%d", "target": "/data/piri"}]}`, i, i))
		}
		e.Run.On(laOK(`{"services": {`+strings.Join(services, ", ")+"}}\n"), "docker", "compose")
		for _, d := range []string{"piri-0", "piri-1", "piri-2"} {
			e.Mkdir("/work/volumes/" + d)
		}
		e.Write("/work/volumes/piri-1/piri-config.toml", "[pdp]\nproof_set = 12\n")
		e.Write("/work/volumes/piri-2/piri-config.toml", "[pdp]\n")
		n.WriteNewProofSetMarkers("piri-0", "piri-1", "piri-2", "piri-3")

		marker := "/work/volumes/piri-0/allow-new-proof-set"
		e.Check(e.Files.IsFile(marker), "allows a Piri with no config")
		e.Check(e.Mode(marker) == 0o644, "writes the marker mode 0644")
		uid, _, _ := e.Files.Owner(marker)
		e.Check(uid == os.Getuid(), "writes it as the running user, root on a node")
		e.Check(!e.Exists("/work/volumes/piri-1/allow-new-proof-set"), "does not allow a Piri whose config names a proof set")
		e.Check(e.Files.IsFile("/work/volumes/piri-2/allow-new-proof-set"), "allows a Piri whose config names no proof set")
		e.Check(!e.Exists("/work/volumes/piri-3"), "skips a Piri whose data directory does not exist")
		e.Check(strings.Contains(e.Output.String(), "piri-0: allowed to create a proof set"), "says which Piris it allowed")
	})
}

const laPiriStub = `#!/usr/bin/env bash
case "$1" in
  version) cat "$STUB_STATE/version" 2>/dev/null; exit 0 ;;
  serve) echo serve >>"$STUB_STATE/calls"; exit 0 ;;
  init) ;;
  *) exit 2 ;;
esac
printf '%s\n' "$0" "$@" >"$STUB_STATE/init-args"
echo init >>"$STUB_STATE/calls"
guarded=""
for arg in "$@"; do [ "$arg" = --require-existing-proof-set ] && guarded=1; done
[ -f "$STUB_STATE/init-fails" ] && { echo "init: chain RPC unreachable" >&2; exit 1; }
if [ -f "$STUB_STATE/db-proof-set" ]; then
  proof_set="$(cat "$STUB_STATE/db-proof-set")"
elif [ -n "$guarded" ]; then
  echo "init: no proof set in the database and --require-existing-proof-set given" >&2
  exit 1
else
  proof_set=7
  echo "$proof_set" >"$STUB_STATE/db-proof-set"
  echo created >>"$STUB_STATE/calls"
fi
printf 'config_version = %s\n[pdp]\nproof_set = %s\nlotus_auth_token = "secret"\n' \
  "$(cat "$STUB_STATE/version" 2>/dev/null || echo 1)" "$proof_set" >piri-config.toml
`

// laEntrypoint is one case's copy of the entrypoint and its directories:
// new_case's ROOT, DATA and STUB_STATE.
type laEntrypoint struct {
	t                *testing.T
	root, data, stub string
	status           int
	stdout, stderr   string
}

func laEntrypointCase(t *testing.T) *laEntrypoint {
	root := t.TempDir()
	c := &laEntrypoint{t: t, root: root, data: root + "/data/piri", stub: root + "/stub"}
	for _, d := range []string{"bin", "keys", "config", "run", "data/piri", "stub"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c.write("bin/piri", laPiriStub)
	if err := os.Chmod(root+"/bin/piri", 0o755); err != nil {
		t.Fatal(err)
	}
	c.write("keys/piri.pem", "key\n")
	c.write("keys/owner-wallet.hex", "wallet\n")
	c.write("config/piri-base-config.toml", "[server]\nport = 3000\n")
	c.write("mounts", fmt.Sprintf("tmpfs %s tmpfs rw 0 0\n", root+"/run"))

	// The sed of proof-set-guard.test.sh: each expression in turn on each
	// line, the ones without g on the first match only.
	subs := []struct {
		from, to string
		all      bool
	}{
		{"/usr/bin/piri", root + "/bin/piri", true},
		{"/keys/", root + "/keys/", true},
		{"/config/piri-base-config.toml", root + "/config/piri-base-config.toml", true},
		{"DATA_DIR=/data/piri", "DATA_DIR=" + c.data, false},
		{"TEMP_DIR=/tmp/piri", "TEMP_DIR=" + root + "/tmp", false},
		{"INIT_DIR=/run/piri-init", "INIT_DIR=" + root + "/run", false},
		{"/proc/mounts", root + "/mounts", true},
	}
	lines := strings.Split(laReadRepo(t, "nodes/staging/eu-central-3/apps/config/piri/entrypoint.sh"), "\n")
	for i, l := range lines {
		for _, s := range subs {
			n := 1
			if s.all {
				n = -1
			}
			l = strings.Replace(l, s.from, s.to, n)
		}
		lines[i] = l
	}
	c.write("entrypoint.sh", strings.Join(lines, "\n"))
	return c
}

func (c *laEntrypoint) write(rel, content string) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.root, rel), []byte(content), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

func (c *laEntrypoint) exists(p string) bool { _, err := os.Stat(p); return err == nil }

func (c *laEntrypoint) read(p string) string { b, _ := os.ReadFile(p); return string(b) }

// start runs the entrypoint copy with real sh.
func (c *laEntrypoint) start() {
	cmd := exec.Command("sh", c.root+"/entrypoint.sh")
	cmd.Dir = c.root
	cmd.Env = append(os.Environ(),
		"STUB_STATE="+c.stub,
		"PIRI_PDP_LOTUS_ENDPOINT=http://lotus.invalid/rpc/v1",
		"PIRI_PDP_LOTUS_AUTH_TOKEN=secret",
		"PUBLIC_URL=https://piri-0.example.invalid",
		"REGISTRAR_URL=https://registrar.example.invalid",
		"PLC_DIRECTORY_URL=https://plc.example.invalid",
		"OPERATOR_EMAIL=ops@example.invalid",
		"PIRI_DB_POSTGRES_URL=postgres://piri:x@postgres:5432/piri_0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	c.status = 0
	if err != nil {
		c.status = 1
		if ee, ok := err.(*exec.ExitError); ok {
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
				c.status = ws.ExitStatus()
			}
		}
	}
	c.stdout, c.stderr = stdout.String(), stderr.String()
}

func (c *laEntrypoint) check(ok bool, description string) {
	c.t.Helper()
	if !ok {
		c.t.Errorf("%s\nstdout:\n%s\nstderr:\n%s", description, c.stdout, c.stderr)
	}
}

func (c *laEntrypoint) succeeded() bool { return c.status == 0 }
func (c *laEntrypoint) allowed()        { c.write("data/piri/allow-new-proof-set", "") }
func (c *laEntrypoint) hasMarker() bool { return c.exists(c.data + "/allow-new-proof-set") }
func (c *laEntrypoint) callsHas(l string) bool {
	return laHasLine(c.read(c.stub+"/calls"), l)
}
func (c *laEntrypoint) ranInit() bool { return c.callsHas("init") }
func (c *laEntrypoint) created() bool { return c.callsHas("created") }
func (c *laEntrypoint) served() bool  { return c.callsHas("serve") }
func (c *laEntrypoint) guarded() bool {
	return laHasLine(c.read(c.stub+"/init-args"), "--require-existing-proof-set")
}
func (c *laEntrypoint) configNames(n string) bool {
	return laHasLine(c.read(c.data+"/piri-config.toml"), "proof_set = "+n)
}
func (c *laEntrypoint) said(s string) bool { return strings.Contains(c.stdout+c.stderr, s) }
func (c *laEntrypoint) forgetCalls() {
	_ = os.Remove(c.stub + "/calls")
	_ = os.Remove(c.stub + "/init-args")
}
func (c *laEntrypoint) db(proofSet string) { c.write("stub/db-proof-set", proofSet+"\n") }

// expectedInputs is the inputs hash the entrypoint before the guard
// computed: the base config and init's arguments, which the stub recorded,
// less the guard.
func (c *laEntrypoint) expectedInputs() string {
	var b strings.Builder
	b.WriteString(c.read(c.root + "/config/piri-base-config.toml"))
	for _, l := range sys.Lines(c.read(c.stub + "/init-args")) {
		if l != "--require-existing-proof-set" {
			b.WriteString(l + "\n")
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func (c *laEntrypoint) stamp() string {
	return strings.TrimRight(c.read(c.data+"/piri-init.stamp"), "\n")
}

func TestPiriEntrypoint(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash for the stub piri")
	}

	t.Run("first start, allowed by provision-apps.sh", func(t *testing.T) {
		t.Parallel()
		c := laEntrypointCase(t)
		c.allowed()
		c.start()
		c.check(c.succeeded(), "succeeds")
		c.check(!c.guarded(), "runs init without the guard")
		c.check(c.created(), "creates a proof set")
		c.check(c.configNames("7"), "installs a config naming it")
		c.check(!c.hasMarker(), "deletes the marker")
		c.check(c.served(), "serves")
		c.check(c.stamp() == c.expectedInputs(), "writes the stamp of the inputs without the guard")
		c.forgetCalls()
		c.start()
		c.check(!c.ranInit(), "the next start finds the config current and skips init")
		c.check(c.served(), "the next start serves")
	})

	t.Run("first start without the marker, empty database", func(t *testing.T) {
		t.Parallel()
		c := laEntrypointCase(t)
		c.start()
		c.check(!c.succeeded(), "fails")
		c.check(c.guarded(), "runs init with the guard")
		c.check(!c.created(), "creates no proof set")
		c.check(!c.exists(c.data+"/piri-config.toml"), "installs no config")
		c.check(!c.served(), "does not serve")
		c.check(c.said("A new Piri's first start is provision-apps.sh"), "points at provision-apps.sh")
	})

	// An empty data directory against the promoted database, which names the
	// proof set the active machine was proving.
	t.Run("first start on a standby after a failover", func(t *testing.T) {
		t.Parallel()
		c := laEntrypointCase(t)
		c.db("5")
		c.start()
		c.check(c.succeeded(), "succeeds")
		c.check(c.guarded(), "runs init with the guard")
		c.check(!c.created(), "creates no proof set")
		c.check(c.configNames("5"), "installs a config naming the existing one")
		c.check(c.stamp() == c.expectedInputs(), "writes the stamp of the inputs without the guard")
	})

	t.Run("first init allowed, and it fails", func(t *testing.T) {
		t.Parallel()
		c := laEntrypointCase(t)
		c.allowed()
		c.write("stub/init-fails", "")
		c.start()
		c.check(!c.succeeded(), "fails")
		c.check(c.hasMarker(), "keeps the marker, so rerunning provision-apps.sh retries")
		_ = os.Remove(c.stub + "/init-fails")
		c.forgetCalls()
		c.start()
		c.check(!c.guarded(), "the retry runs init without the guard")
		c.check(c.created(), "the retry creates the proof set")
		c.check(!c.hasMarker(), "the retry deletes the marker")
	})

	t.Run("marker next to a config that names a proof set", func(t *testing.T) {
		t.Parallel()
		c := laEntrypointCase(t)
		c.db("7")
		c.start() // standby-style first start writes the config and stamp
		c.forgetCalls()
		c.allowed()
		c.start()
		c.check(c.succeeded(), "succeeds")
		c.check(!c.hasMarker(), "deletes the marker")
		c.check(c.said("deleting "+c.data+"/allow-new-proof-set"), "warns about it")
		c.check(!c.ranInit(), "does not run init for it")
	})

	t.Run("re-run after init's inputs changed, with a stale marker", func(t *testing.T) {
		t.Parallel()
		c := laEntrypointCase(t)
		c.db("7")
		c.start()
		c.forgetCalls()
		c.write("config/piri-base-config.toml", "[server]\nport = 3001\n")
		c.allowed()
		c.start()
		c.check(c.succeeded(), "succeeds")
		c.check(c.guarded(), "runs init with the guard")
		c.check(!c.hasMarker(), "deletes the marker")
		c.check(c.configNames("7"), "keeps the proof set")
		c.check(c.stamp() == c.expectedInputs(), "writes the stamp of the inputs without the guard")
	})

	t.Run("re-run against a database that lost the proof set", func(t *testing.T) {
		t.Parallel()
		c := laEntrypointCase(t)
		c.db("7")
		c.start()
		c.forgetCalls()
		_ = os.Remove(c.stub + "/db-proof-set")
		c.write("config/piri-base-config.toml", "[server]\nport = 3001\n")
		c.start()
		c.check(c.guarded(), "runs init with the guard")
		c.check(!c.created(), "creates no proof set")
		c.check(c.configNames("7"), "leaves the config naming the old one")
	})

	t.Run("failed re-run records the attempt without the guard", func(t *testing.T) {
		t.Parallel()
		c := laEntrypointCase(t)
		c.db("7")
		c.start()
		c.forgetCalls()
		c.write("stub/version", "2\n") // the binary now writes config version 2
		c.write("stub/init-fails", "")
		c.start()
		c.check(c.served(), "serves the existing config")
		c.check(c.guarded(), "runs init with the guard")
		c.check(laHasLine(c.read(c.data+"/piri-init.failed"), "inputs="+c.expectedInputs()), "records the inputs without the guard in piri-init.failed")
	})

	// Comments differ, and prod passes --db-type=postgres to init.
	t.Run("the prod entrypoint", func(t *testing.T) {
		t.Parallel()
		comment := regexp.MustCompile(`^[[:space:]]*#`)
		dbType := regexp.MustCompile(`^[[:space:]]+--db-type=postgres [\\]$`)
		codeOf := func(rel string) string {
			var out []string
			for _, l := range strings.SplitAfter(laReadRepo(t, rel), "\n") {
				body := strings.TrimSuffix(l, "\n")
				if comment.MatchString(body) || dbType.MatchString(body) {
					continue
				}
				out = append(out, l)
			}
			return strings.Join(out, "")
		}
		if codeOf("nodes/staging/eu-central-3/apps/config/piri/entrypoint.sh") != codeOf("nodes/prod/us-east-2/apps/config/piri/entrypoint.sh") {
			t.Errorf("matches staging's code apart from --db-type")
		}
	})
}
