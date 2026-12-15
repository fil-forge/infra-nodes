package simulateopenbaoloss

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/restoreopenbao/baofake"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
)

const (
	drill    = baofake.Control + "/openbao-drill-20270115T080000Z"
	rollback = drill + "/rollback.sh"
)

func setup(t *testing.T) *baofake.Node {
	t.Helper()
	f := baofake.New(t)
	f.Containers["filone-piri-0"] = &baofake.Container{Exists: true, Running: true}
	f.Timers["filone-seal-token-renew.timer"] = true
	return f
}

// unchanged checks a refused run changed nothing.
func unchanged(f *baofake.Node) {
	f.T.Helper()
	f.Check(f.Read(baofake.RaftDir+"/vault.db") == "store\n", "leaves the store")
	f.Check(f.Bao().Running, "leaves OpenBao running")
	f.Check(f.Timers["filone-seal-token-renew.timer"], "leaves the timers enabled")
	names, _ := f.Files.ReadDir(baofake.Control)
	for _, n := range names {
		f.Check(!strings.HasPrefix(n, "openbao-drill-"), "creates no drill directory")
	}
}

// The rollback script simulate-openbao-loss writes calls move_dir_back's port
// (lib.test.sh's check of the script's text).
func TestRollbackScriptUsesMoveDirBack(t *testing.T) {
	t.Parallel()
	if !strings.Contains(rollbackScript, "\n$filone_host lib-helper move-dir-back $raft_dir $drill_dir/openbao $drill_dir/openbao.restored\n") {
		t.Errorf("simulate-openbao-loss.sh: its rollback script puts the store back with move_dir_back")
	}
}

func TestDrill(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "test/node\n")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	want := `This takes test/node out of service and simulates a failed control storage: the raft directory alone.
=== simulate OpenBao loss (test/node) ===
[1/3] Pausing the timers
  disabled filone-seal-token-renew.timer
[2/3] Stopping the apps and OpenBao
  stopping filone-piri-0
  stopping filone-openbao
[3/3] Moving the store aside to ` + drill + `
  ` + baofake.RaftDir + ` is now empty

=== test/node has lost its OpenBao store ===
Next: the restore, as docs/runbook/restore-openbao-from-snapshot.md describes.

To roll back to the original store instead, at any point, run:

  ` + rollback + `
`
	f.Check(f.Output.String() == want, "prints the drill\n got %q\nwant %q", f.Output.String(), want)
	f.Check(f.Read(drill+"/openbao/vault.db") == "store\n" && f.Read(drill+"/openbao/raft/raft.db") == "log\n", "moves the store into the drill directory")
	names, _ := f.Files.ReadDir(baofake.RaftDir)
	f.Check(len(names) == 0 && f.Mode(baofake.RaftDir) == 0o700, "leaves an empty raft directory with the same mode")
	f.Check(f.Mode(drill) == 0o700, "the drill directory is 0700")
	f.Check(f.Read(drill+"/bao-token") == baofake.HostToken+"\n" && f.Mode(drill+"/bao-token") == 0o400, "copies the host token, 0400")
	f.Check(f.Read(node.BaoTokenFile) == baofake.HostToken+"\n", "keeps the host token")
	f.Check(f.Exists(node.SealTokenFile) && !f.Exists(drill+"/seal-token"), "keeps the seal token")
	f.Check(!f.Timers["filone-seal-token-renew.timer"], "disables the timers")
	f.Check(f.Mode(rollback) == 0o700, "rollback.sh is 0700")
	wantScript := `#!/usr/bin/env bash
# Roll test/node back to the OpenBao store simulate-openbao-loss.sh moved
# aside into ` + drill + `.
#
# The seal token goes back only when there is none on disk: once central has
# reissued it, the one moved aside is revoked, and the reissued one unseals
# this store as well.
set -euo pipefail

if [ ! -d ` + drill + `/openbao ] || [ -e ` + drill + `/openbao.restored ]; then
  echo "ERROR: ` + drill + ` no longer holds the original store; was it rolled back already?" >&2
  exit 1
fi

docker stop filone-openbao >/dev/null
# move-dir-back renames, or copies where the raft directory is a mount point
# of its own.
/opt/checkout/bin/filone-host lib-helper move-dir-back ` + baofake.RaftDir + ` ` + drill + `/openbao ` + drill + `/openbao.restored
[ ! -e ` + drill + `/bao-token ] || mv -f ` + drill + `/bao-token /etc/fil-one/bao-token
[ -e /etc/fil-one/seal-token ] || mv ` + drill + `/seal-token /etc/fil-one/seal-token
/opt/checkout/bin/filone-host deploy-platform
/opt/checkout/bin/filone-host deploy-apps
systemctl enable --now filone-reconcile.timer filone-openbao-snapshot.timer filone-seal-token-renew.timer
echo "test/node runs on its original OpenBao store again."
`
	got := f.Read(rollback)
	f.Check(got == wantScript, "writes the rollback script\n got %q\nwant %q", got, wantScript)
}

func TestDrillLosingTheTokens(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "test/node\n", "--lose-root-disk-tokens")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	f.Check(f.Said("simulates an outage of 72 hours or more: the raft directory, the seal token and the host token.\n"), "names the scenario")
	f.Check(f.Said("  "+baofake.RaftDir+" is now empty\n  moved /etc/fil-one/seal-token aside\n  moved /etc/fil-one/bao-token aside\n\n"), "says what it moved")
	f.Check(!f.Exists(node.SealTokenFile) && f.Read(drill+"/seal-token") == baofake.SealToken+"\n", "moves the seal token aside")
	f.Check(!f.Exists(node.BaoTokenFile) && f.Read(drill+"/bao-token") == baofake.HostToken+"\n", "moves the host token aside")
	f.Check(f.Mode(drill+"/seal-token") == 0o400, "keeps the seal token's mode")
}

// On a node /etc and the control volume are different filesystems, where mv
// copies the token and removes the original. /etc/fil-one is moved to
// /dev/shm to cross one.
func TestDrillLosingTheTokensAcrossFilesystems(t *testing.T) {
	t.Parallel()
	f := setup(t)
	shm, err := os.MkdirTemp("/dev/shm", "simulate-openbao-loss-test.")
	if err != nil {
		t.Skipf("no /dev/shm: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(shm) })
	etc := f.Files.Path(filepath.Dir(node.SealTokenFile))
	var a, b syscall.Stat_t
	if syscall.Stat(shm, &a) != nil || syscall.Stat(etc, &b) != nil || a.Dev == b.Dev {
		t.Skip("/dev/shm is on the same filesystem as the test root")
	}
	entries, err := os.ReadDir(etc)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		fi, _ := e.Info()
		data, err := os.ReadFile(filepath.Join(etc, e.Name()))
		if err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("%s: %v (only files are expected)", e.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(shm, e.Name()), data, fi.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(etc); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shm, etc); err != nil {
		t.Fatal(err)
	}
	f.Run(Main, "test/node\n", "--lose-root-disk-tokens")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	f.Check(!f.Exists(node.SealTokenFile) && f.Read(drill+"/seal-token") == baofake.SealToken+"\n", "moves the seal token aside")
	f.Check(!f.Exists(node.BaoTokenFile) && f.Read(drill+"/bao-token") == baofake.HostToken+"\n", "moves the host token aside")
	f.Check(f.Mode(drill+"/seal-token") == 0o400 && f.Mode(drill+"/bao-token") == 0o400, "keeps the tokens' modes")
}

func TestDrillLosingTheTokensWithoutAHostToken(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Files.Remove(node.BaoTokenFile)
	f.Run(Main, "test/node\n", "--lose-root-disk-tokens")
	f.Check(f.Status == 0, "succeeds")
	f.Check(!f.Said("moved /etc/fil-one/bao-token aside"), "moves no host token")
	f.Check(!f.Exists(drill+"/bao-token"), "leaves none in the drill directory")
}

func TestDrillWithoutAHostToken(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Files.Remove(node.BaoTokenFile)
	f.Run(Main, "test/node\n")
	f.Check(f.Status == 0, "succeeds")
	f.Check(!f.Exists(drill+"/bao-token"), "copies no host token")
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, stdin string
		args        []string
		setup       func(f *baofake.Node)
		dies        string
	}{
		{"prod", "test/node\n", nil, func(f *baofake.Node) {
			f.Write(baofake.NodeDir+"/node.env", "FILONE_NODE=test/node\nSTAGE=prod\nREGION_LABEL=us-east-2\nFILONE_TAKES_BACKUPS=true\n")
		}, "this node's stage is prod. Restore drills run on staging only."},
		{"empty raft directory", "test/node\n", nil, func(f *baofake.Node) {
			f.Files.RemoveAll(baofake.RaftDir)
			f.Mkdir(baofake.RaftDir)
		}, baofake.RaftDir + " is empty or missing, so there is no store to lose"},
		{"missing raft directory", "test/node\n", nil, func(f *baofake.Node) { f.Files.RemoveAll(baofake.RaftDir) },
			baofake.RaftDir + " is empty or missing, so there is no store to lose"},
		{"wrong node name", "other/node\n", nil, nil, "'other/node' is not test/node; nothing was changed"},
		{"unknown option", "", []string{"--now"}, nil, "unknown option: --now"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			if c.setup != nil {
				c.setup(f)
			}
			f.Run(Main, c.stdin, c.args...)
			f.Check(f.Died(c.dies), "dies with %q", c.dies)
			if c.name != "empty raft directory" && c.name != "missing raft directory" {
				unchanged(f)
			}
		})
	}
}

func TestNoAnswer(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "test/node")
	f.Check(f.Status == 1 && f.Err.String() == "", "exits 1 at the end of input, as read does")
	unchanged(f)
}

func TestNoStage(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Write(baofake.NodeDir+"/node.env", "FILONE_NODE=test/node\nREGION_LABEL=us-east-2\nFILONE_TAKES_BACKUPS=true\n")
	f.Run(Main, "test/node\n")
	f.Check(f.Status == 1 && f.Err.String() == "simulate-openbao-loss: STAGE: unbound variable\n", "refuses an unset STAGE")
	unchanged(f)
}

func TestHelp(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "", "--help")
	f.Check(f.Status == 0 && f.Out.String() == usage, "prints the header")
	f.Check(strings.HasPrefix(usage, "Put a staging node into the state a lost OpenBao store leaves it in,\n"), "the header is the script's")
}
