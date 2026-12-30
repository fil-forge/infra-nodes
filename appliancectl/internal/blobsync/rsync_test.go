package blobsync

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// With BLOBSYNC_SERVE_ROOT set, this test binary is appliancectl blob-sync
// serve on the machine whose files are under that directory:
// TestPassWithRsync's stand-in for ssh runs it as sshd would.
func TestMain(m *testing.M) {
	root := os.Getenv("BLOBSYNC_SERVE_ROOT")
	if root == "" {
		os.Exit(m.Run())
	}
	h := node.New()
	h.Root = root
	h.Euid = func() int { return 0 }
	h.Chown = func(string, int, int) error { return nil }
	h.Device = func(path string) (uint64, error) {
		if path == "/" {
			return 1, nil
		}
		return 2, nil
	}
	h.Systemd = servingSystemd{}
	// As main does: serve ends with rrsync's status.
	err := Serve(h)
	var status RsyncStatus
	if errors.As(err, &status) {
		os.Exit(int(status))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		os.Exit(1)
	}
}

// servingSystemd is machine a's: BLOBSYNC_SERVE_ACTIVE says whether it holds the
// active role.
type servingSystemd struct{ node.Systemd }

func (servingSystemd) IsActive(string) bool      { return os.Getenv("BLOBSYNC_SERVE_ACTIVE") == "true" }
func (servingSystemd) ActiveState(string) string { return "inactive" }

// ssh runs serve on this machine, as machine a's sshd would for machine b's
// key: whatever was asked for arrives in SSH_ORIGINAL_COMMAND.
const sshStandIn = `#!/bin/sh
while [ "$#" -gt 0 ]; do
  case "$1" in
    -F | -i | -o | -l) shift 2 ;;
    *) break ;;
  esac
done
shift
SSH_ORIGINAL_COMMAND="$*" exec "$BLOBSYNC_TEST_BINARY"
`

// TestPassWithRsync runs passes with the real rsync and rrsync, between two
// machines' directories on this one. It shows what the stubbed tests cannot:
// which files a pass copies, deletes and leaves alone.
func TestPassWithRsync(t *testing.T) {
	version, _ := exec.Command("rsync", "--version").Output()
	_, rrsync := exec.LookPath("rrsync")
	if !strings.Contains(string(version), "rsync  version 3.") || rrsync != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("needs rsync 3 and rrsync, which Ubuntu's rsync package installs")
		}
		t.Skip("needs rsync 3 and rrsync, which Ubuntu's rsync package installs")
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// Machine a runs the apps and machine b pulls. Their data directories are at
	// different paths, as staging's are.
	a, b := trusted(t, "a"), trusted(t, "b")
	a.write("etc/fil-one/node.conf", fmt.Sprintf(
		"FILONE_NODE=staging/test\nFILONE_CHECKOUT=%s\nFILONE_MACHINE=a\nFILONE_ACTIVE_ROLE=true\n", a.path("checkout")))
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(sshStandIn), 0o755); err != nil {
		t.Fatal(err)
	}
	// What rsync and, through it, the stand-in and machine a's serve run with.
	active := "true"
	environment := func() []string {
		return []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "BLOBSYNC_TEST_BINARY=" + binary,
			"BLOBSYNC_SERVE_ROOT=" + a.root, "BLOBSYNC_SERVE_ACTIVE=" + active}
	}
	// Machine a's sshd runs the same serve for what machine b asks over SSH.
	b.peerServe = func(original string, _ io.Reader, stdout, stderr io.Writer) int {
		serve := exec.Command(binary)
		serve.Env = append(append(os.Environ(), environment()...), "SSH_ORIGINAL_COMMAND="+original)
		serve.Stdout, serve.Stderr = stdout, stderr
		if err := serve.Run(); err != nil {
			return 1
		}
		return 0
	}
	answer, run := b.host.Run, node.New().Run
	b.host.Run = func(command node.Command) node.Result {
		if command.Name == "rsync" {
			command.Env = append(command.Env, environment()...)
			return run(command)
		}
		return answer(command)
	}

	for name, content := range map[string]string{
		"piri-0/pdp/datastore/AB/blob-1.data": "first blob",
		"piri-0/pdp/datastore/CD/blob-2.data": "second blob",
		"piri-0/pdp/datastore/.temp/temp-1":   "half a blob",
		"piri-0/ipni/EF/advert.data":          "advert",
		"piri-1/pdp/datastore/GH/blob-3.data": "third blob",
		"piri-0/piri-config.toml":             "a's config",
		"piri-0/allow-new-proof-set":          "",
		"piri-0/wallet/key":                   "a's key",
		"piri-0/egress_tracker/journal/1":     "a's journal",
		"piri-0/pdp/stash/1":                  "a's stash",
	} {
		a.write("data/"+name, content)
	}
	os.RemoveAll(b.path("data"))
	for name, content := range map[string]string{
		"piri-0/pdp/datastore/ZZ/gone.data": "a blob machine a deleted",
		"piri-0/pdp/datastore/.temp/temp-9": "b's own temporary file",
		"piri-0/piri-config.toml":           "b's config",
		"piri-0/wallet/key":                 "b's key",
		"piri-0/pdp/stash/9":                "b's stash",
	} {
		b.write("data/"+name, content)
	}
	holds := func(want map[string]string) {
		t.Helper()
		got := map[string]string{}
		err := filepath.WalkDir(b.path("data"), func(path string, entry os.DirEntry, err error) error {
			if err == nil && !entry.IsDir() {
				content, _ := os.ReadFile(path)
				got[strings.TrimPrefix(path, b.path("data")+"/")] = string(content)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("machine b holds\n%v\nnot\n%v", got, want)
		}
	}
	const sharding = "/repo/flatfs/shard/v1/next-to-last/2\n"
	before := map[string]string{
		"piri-0/pdp/datastore/ZZ/gone.data": "a blob machine a deleted",
		"piri-0/pdp/datastore/.temp/temp-9": "b's own temporary file",
		"piri-0/piri-config.toml":           "b's config",
		"piri-0/wallet/key":                 "b's key",
		"piri-0/pdp/stash/9":                "b's stash",
	}
	// The stores, and nothing else of a Piri's directory in either direction.
	mirrored := map[string]string{
		"piri-0/pdp/datastore/SHARDING":       sharding,
		"piri-0/pdp/datastore/AB/blob-1.data": "first blob",
		"piri-0/pdp/datastore/CD/blob-2.data": "second blob",
		"piri-0/pdp/datastore/.temp/temp-9":   "b's own temporary file",
		"piri-0/ipni/SHARDING":                sharding,
		"piri-0/ipni/EF/advert.data":          "advert",
		"piri-1/pdp/datastore/SHARDING":       sharding,
		"piri-1/pdp/datastore/GH/blob-3.data": "third blob",
		"piri-1/ipni/SHARDING":                sharding,
		"piri-0/piri-config.toml":             "b's config",
		"piri-0/wallet/key":                   "b's key",
		"piri-0/pdp/stash/9":                  "b's stash",
	}

	t.Run("a machine that did not run the apps last serves nothing, and nothing is deleted", func(t *testing.T) {
		active = "false"
		b.refuses(b.run(Pull), "rsync ended with status")
		b.says("this machine did not run the apps last")
		holds(before)
		active = "true"
	})
	t.Run("a peer whose sync is held hands out nothing, and nothing is deleted", func(t *testing.T) {
		a.write("control/blob-sync-hold", "")
		b.refuses(b.run(Pull), "rsync ended with status 12")
		b.says("the blob sync is held on machine a")
		holds(before)
		os.Remove(a.path("control/blob-sync-hold"))
	})
	t.Run("a machine that gave up the role keeps its blobs while its peer is a copy", func(t *testing.T) {
		b.at("active-role-claimed", 5)
		active = "false"
		if err := b.run(Pull); err != nil {
			t.Fatalf("%v\n%s", err, b.errs.String())
		}
		holds(before)
		active = "true"
	})
	t.Run("a machine that gave up the role becomes a copy once its peer holds it", func(t *testing.T) {
		if err := b.run(Pull); err != nil {
			t.Fatalf("%v\n%s", err, b.errs.String())
		}
		holds(mirrored)
	})
	t.Run("a pass makes the stores what the peer's are and leaves the rest of a Piri's directory alone", func(t *testing.T) {
		if err := b.run(Pull); err != nil {
			t.Fatalf("%v\n%s", err, b.errs.String())
		}
		holds(mirrored)
	})
	t.Run("under the reserve a pass deletes what the peer deleted and copies nothing", func(t *testing.T) {
		os.Remove(a.path("data/piri-0/pdp/datastore/AB/blob-1.data"))
		a.write("data/piri-0/pdp/datastore/IJ/blob-4.data", "fourth blob")
		b.free = []uint64{49}
		b.refuses(b.run(Pull), "under the reserve")
		delete(mirrored, "piri-0/pdp/datastore/AB/blob-1.data")
		holds(mirrored)

		b.free = nil
		if err := b.run(Pull); err != nil {
			t.Fatalf("%v\n%s", err, b.errs.String())
		}
		mirrored["piri-0/pdp/datastore/IJ/blob-4.data"] = "fourth blob"
		holds(mirrored)
	})
	t.Run("a pass succeeds when a file the peer listed is gone before it is sent", func(t *testing.T) {
		// Piri writes a blob under a staged name and renames it once it is whole,
		// so a store that takes writes always lists files that are gone a moment
		// later. rsync sends in the order of its list: the staged file is removed
		// while the large file before it is still on its way.
		large, staged := "data/piri-0/pdp/datastore/KL/a-large.data", "data/piri-0/pdp/datastore/MN/staged-1.data"
		a.write(large, "")
		if err := os.Truncate(a.path(large), 256<<20); err != nil {
			t.Fatal(err)
		}
		a.write(staged, "half a blob")
		defer os.Remove(a.path(large))
		defer os.Remove(b.path(large))
		removed := make(chan bool)
		go func() {
			for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if arriving, _ := filepath.Glob(b.path("data/piri-0/pdp/datastore/KL/.a-large.data.*")); len(arriving) > 0 {
					removed <- os.Remove(a.path(staged)) == nil
					return
				}
			}
			removed <- false
		}()
		err := b.run(Pull)
		if !<-removed {
			t.Fatal("the staged file was not removed while the large file was on its way")
		}
		if err != nil {
			t.Fatalf("%v\n%s", err, b.errs.String())
		}
		// 24 is rsync's own word for it: without it this pass met no vanished file.
		if !strings.Contains(b.samples()+"\n", "piri_blob_sync_last_pass_exit_code 24\n") {
			t.Errorf("the pass did not end with rsync's status for vanished files:\n%s", b.samples())
		}
		if size, err := os.Stat(b.path(large)); err != nil || size.Size() != 256<<20 {
			t.Errorf("the large file did not arrive whole: %v", err)
		}
	})
	t.Run("the key reads nothing but the stores", func(t *testing.T) {
		pull := []string{"-rtR", "--whole-file", "--delete-before", "--timeout=120"}
		for _, test := range []struct {
			options []string
			path    string
			refusal string
		}{
			{pull, "piri-0/wallet/", "is not a blob store"},
			{pull, "piri-0/", "is not a blob store"},
			{pull, "piri-0/piri-config.toml", "is not a blob store"},
			{pull, "/etc/", "is not a blob store"},
			// rsync would read the names of the files to send from the keystore,
			// and say which of them it could not find.
			{append(pull, "--files-from=:piri-0/wallet/key"), "piri-0/ipni/", "only answers a blob-sync pull"},
			{[]string{"-rt"}, "piri-0/ipni/", "only answers a blob-sync pull"},
		} {
			args := append(append([]string{}, test.options...), "-e", "ssh", "root@192.0.2.10:"+test.path, t.TempDir()+"/")
			rsync := exec.Command("rsync", args...)
			rsync.Env = append(os.Environ(), environment()...)
			out, err := rsync.CombinedOutput()
			if err == nil || !strings.Contains(string(out), test.refusal) {
				t.Errorf("rsync %s: %v\n%s", strings.Join(args, " "), err, out)
			}
		}
	})
	t.Run("a store that lost its SHARDING file is not mirrored", func(t *testing.T) {
		os.RemoveAll(a.path("data/piri-1/pdp/datastore"))
		os.MkdirAll(a.path("data/piri-1/pdp/datastore"), 0o755)
		b.errs.Reset()
		b.refuses(b.run(Pull), "rsync ended with status")
		b.says("piri-1/pdp/datastore holds no SHARDING file")
		holds(mirrored)
	})
}
