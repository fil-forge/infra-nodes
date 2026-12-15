package restoreopenbao

import (
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/restoreopenbao/baofake"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const (
	stamp0   = "20270115T080000Z"
	snapName = "raft-20270101T000000Z.snap"
	snapPath = node.BaoSocketDir + "/" + snapName
)

// setup is a node whose store is lost: an empty raft directory, OpenBao
// stopped, and a snapshot streamed into the socket directory.
func setup(t *testing.T) *baofake.Node {
	t.Helper()
	f := baofake.New(t)
	f.Files.RemoveAll(baofake.RaftDir)
	f.Mkdir(baofake.RaftDir)
	f.Bao().Running = false
	f.Bao().Initialised = false
	f.WriteMode(snapPath, "snapshot\n", 0o600)
	return f
}

func TestArguments(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args []string
		dies string
	}{
		{"no snapshot", nil, "usage: restore-openbao.sh [--move-aside-damaged-store] /run/fil-one/bao/<snapshot file>"},
		{"two snapshots", []string{snapPath, snapPath}, "usage: restore-openbao.sh"},
		{"unknown option", []string{"--force", snapPath}, "unknown option: --force"},
		{"missing snapshot", []string{"/run/fil-one/bao/none.snap"}, "/run/fil-one/bao/none.snap does not exist"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			f.Run(Main, "", c.args...)
			f.Check(f.Died(c.dies), "dies with %q", c.dies)
			f.Check(!f.Ran("systemctl"), "pauses no timer")
		})
	}
}

func TestHelp(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "", "--help")
	f.Check(f.Status == 0, "exits 0")
	f.Check(f.Out.String() == usage, "prints the header")
	f.Check(strings.HasPrefix(usage, "Restore this node's OpenBao from a raft snapshot, into an empty raft\n"), "the header is the script's")
	f.Check(len(f.Env.Run.Calls()) == 0, "runs nothing")
}

func TestSnapshotOutsideTheSocketDir(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Write("/var/tmp/s.snap", "snapshot\n")
	f.Run(Main, "", "/var/tmp/s.snap")
	f.Check(f.Died("/var/tmp/s.snap is not in /run/fil-one/bao. Stream the snapshot there"), "refuses a snapshot on a disk")
}

func TestSnapshotThroughASymlink(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Write("/var/tmp/s.snap", "snapshot\n")
	f.Files.Symlink(f.Files.Path("/var/tmp/s.snap"), node.BaoSocketDir+"/link.snap")
	f.Run(Main, "", node.BaoSocketDir+"/link.snap")
	f.Check(f.Died("/var/tmp/s.snap is not in /run/fil-one/bao."), "resolves the link before it checks the directory")
}

func TestEmptySnapshot(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.WriteMode(snapPath, "", 0o600)
	f.Run(Main, "", snapPath)
	f.Check(f.Died(snapPath+" is empty"), "refuses an empty snapshot")
}

func TestStoreInTheWay(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Write(baofake.RaftDir+"/vault.db", "damaged\n")
	f.Timers["filone-reconcile.timer"] = true
	f.Run(Main, "", snapPath)
	f.Check(f.Died(baofake.RaftDir+" holds a store already. If it is the damaged one this restore\n       replaces, run again with --move-aside-damaged-store."), "refuses a raft directory that holds a store")
	f.Check(f.Ran("ls -la "+f.Files.Path(baofake.RaftDir)), "lists it")
	f.Check(f.Timers["filone-reconcile.timer"], "leaves the timers enabled")
	f.Check(f.Read(baofake.RaftDir+"/vault.db") == "damaged\n", "leaves the store")
}

func TestRestore(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Write(baofake.RaftDir+"/vault.db", "damaged\n")
	f.Bao().Running = true
	f.Containers["filone-ingot"] = &baofake.Container{Exists: true, Running: true}
	f.Timers["filone-reconcile.timer"] = true
	f.Timers[node.SnapshotTimer] = true
	f.Run(Main, "", "--move-aside-damaged-store", snapPath)
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	want := `=== restore OpenBao (test/node) ===
[1/5] Pausing the timers
  disabled filone-reconcile.timer
  disabled filone-openbao-snapshot.timer
[2/5] Stopping the apps and OpenBao
  stopping filone-ingot
  stopping filone-openbao
  moved the damaged store to /mnt/fil-one/control/openbao.damaged-` + stamp0 + `
[3/5] Seal token already present
[4/5] Restoring ` + snapName + `
  restored and unsealed; ` + snapName + ` deleted
[5/5] Checking the host token
  the restored store accepts the host token on disk

=== OpenBao restored ===
Next: provision-platform.sh. It asks for the root token from 1Password, and
enables the snapshot timer. filone-reconcile.timer and
filone-seal-token-renew.timer stay disabled until the node checks out.
`
	f.Check(f.Output.String() == want, "prints each step\n got: %q\nwant: %q", f.Output.String(), want)
	f.Check(!f.Timers["filone-reconcile.timer"] && !f.Timers[node.SnapshotTimer], "leaves the timers disabled")
	f.Check(f.Read(baofake.RaftDir+".damaged-"+stamp0+"/vault.db") == "damaged\n", "moves the damaged store aside")
	f.Check(!f.Exists(snapPath), "deletes the snapshot")
	f.Check(f.Exists(node.BaoTokenFile), "keeps the host token")
	f.Check(f.RanBao(node.BaoContainer, "operator raft snapshot restore -force /openbao/logs/"+snapName), "restores the snapshot")
	f.Check(f.Index("docker stop filone-ingot") < f.Index("docker stop filone-openbao"), "stops the apps before OpenBao")
	f.Check(f.Index("docker stop filone-openbao") < f.Index("docker compose"), "stops OpenBao before it starts it on the empty directory")
	f.Check(!f.ArgvHolds(baofake.Throwaway) && !f.ArgvHolds(baofake.HostToken), "puts no token in an argv")
	f.Check(!f.Said(baofake.Throwaway), "prints no throwaway credential")
}

func TestRestoreClaimsASealToken(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Files.Remove(node.SealTokenFile)
	f.Run(Main, "wrapping-token\n", snapPath)
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	f.Check(f.Said("[3/5] Claiming a seal token from "+baofake.Central+"\n\n  Central runs 'make mint-appliance-credentials' in infra-central with\n"), "asks for a wrapping token")
	f.Check(f.Read(node.SealTokenFile) == "claimed-seal-token\n", "stores the seal token")
	f.Check(f.Mode(node.SealTokenFile) == 0o400, "0400")
	f.Check(f.Read(node.SecretsDir+"/openbao.env") == "SEAL_TOKEN=claimed-seal-token\n", "starts OpenBao with it")
	f.Check(!f.ArgvHolds("wrapping-token"), "puts the wrapping token in no argv")
}

func TestRestoreWithoutAWrappingToken(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Files.Remove(node.SealTokenFile)
	f.Run(Main, "\n", snapPath)
	f.Check(f.Died("no wrapping token given"), "dies without a token")
	f.Check(!f.Ran("docker compose"), "starts nothing")
}

func TestInitialisedStoreOnTheEmptyDirectory(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Bao().Initialised = true
	f.Bao().Tokens = map[string]bool{}
	f.Run(Main, "", snapPath)
	f.Check(f.Died("filone-openbao reports an initialised store on the empty "+baofake.RaftDir), "refuses an initialised store")
	f.Check(f.Exists(snapPath), "keeps the snapshot")
}

func TestRefusedSnapshotEmptiesTheDirectory(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Env.Run.OnFunc(func(c sys.Cmd) sys.Result {
		f.Write(baofake.RaftDir+"/raft/raft.db", "throwaway\n")
		return systest.Fail(2, "Error installing the snapshot\n")
	}, "docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN", node.BaoContainer, "bao", "operator", "raft", "snapshot", "restore")
	f.Run(Main, "", snapPath)
	f.Check(f.Died("OpenBao in filone-openbao refused the snapshot "+snapName), "dies")
	f.Check(strings.HasSuffix(f.Err.String(), "  emptied "+baofake.RaftDir+" again, so a re-run starts from the same state\n"), "says it emptied the raft directory")
	names, _ := f.Files.ReadDir(baofake.RaftDir)
	f.Check(f.Files.IsDir(baofake.RaftDir) && len(names) == 0, "leaves it empty")
	f.Check(!f.Bao().Running, "stops OpenBao")
	f.Check(f.Exists(snapPath), "keeps the snapshot")
}

func TestRejectedHostToken(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.SnapshotTokens = map[string]bool{baofake.RootToken: true}
	f.Run(Main, "", snapPath)
	f.Check(f.Status == 0, "succeeds")
	rejected := node.BaoTokenFile + ".rejected-" + stamp0
	f.Check(f.Said("  the restored store rejects the host token on disk; moved it to "+rejected+",\n  and provision-platform.sh mints a new one\n"), "says so")
	f.Check(!f.Exists(node.BaoTokenFile) && f.Read(rejected) == baofake.HostToken+"\n", "moves it aside")
}

func TestHostTokenUnknown(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Env.Run.Handle(func(c sys.Cmd) (sys.Result, bool) {
		ok := systest.Contains(c.Argv, "lookup") && (systest.Call{Env: c.Env}).Getenv("BAO_TOKEN") == baofake.HostToken
		return systest.Fail(1, "Error: connection refused\n"), ok
	})
	f.Run(Main, "", snapPath)
	f.Check(f.Died("could not ask the restored store about the host token on disk. The store\n       is restored and unsealed"), "dies")
	f.Check(f.Exists(node.BaoTokenFile), "keeps the host token")
	f.Check(!f.Exists(snapPath), "the snapshot is restored and deleted")
}

func TestNoHostToken(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Files.Remove(node.BaoTokenFile)
	f.Run(Main, "", snapPath)
	f.Check(f.Status == 0, "succeeds")
	f.Check(f.Said("[5/5] Checking the host token\n  no host token on disk; provision-platform.sh mints one\n"), "says provision-platform mints one")
}

func TestNothingToStop(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "", snapPath)
	f.Check(f.Said("[1/5] Pausing the timers\n  none was enabled\n[2/5] Stopping the apps and OpenBao\n  no app container was running\n[3/5]"), "says nothing was enabled or running")
	f.Check(f.Files.IsDir(baofake.RaftDir), "keeps the empty raft directory")
	f.Check(f.Locks.Taken(f.Files.Path(node.DefaultLockFile)), "holds the deploy lock")
}

func TestMissingRaftDirectory(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Files.RemoveAll(baofake.RaftDir)
	f.Run(Main, "", snapPath)
	f.Check(f.Status == 0, "succeeds")
	f.Check(f.Mode(baofake.RaftDir) == 0o700, "creates the raft directory 0700")
}

func TestOpenBaoWillNotStop(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Bao().Running = true
	f.Env.Run.On(systest.Fail(1, "Error response from daemon\n"), "docker", "stop", node.BaoContainer)
	f.Run(Main, "", snapPath)
	f.Check(f.Died("could not stop filone-openbao"), "dies")
}
