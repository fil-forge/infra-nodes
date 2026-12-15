package verifyopenbaosnapshot

import (
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/restoreopenbao/baofake"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const snap = "/var/backups/raft.snap"

// setup is a node holding three identities, and a snapshot of its store.
func setup(t *testing.T) *baofake.Node {
	t.Helper()
	f := baofake.New(t)
	f.Write(snap, "snapshot\n")
	f.SnapshotKV = map[string]map[string]string{}
	for _, name := range []string{"piri-0", "piri-1", "ingot"} {
		f.KV[name] = map[string]string{"did": "did:key:" + name}
		f.SnapshotKV[name] = map[string]string{"did": "did:key:" + name}
	}
	return f
}

// cleanedUp checks the throwaway container, its scratch directory and the
// seal token's copy are gone, and the node's own OpenBao untouched.
func cleanedUp(f *baofake.Node) {
	f.T.Helper()
	f.Check(f.Containers[VerifyContainer] == nil, "removes the throwaway container")
	names, _ := f.Files.ReadDir("/run/fil-one")
	for _, n := range names {
		f.Check(!strings.HasPrefix(n, "openbao-verify."), "removes its scratch directory")
	}
	f.Check(f.Bao().Running && f.Bao().Tokens[baofake.HostToken], "leaves the node's OpenBao alone")
	f.Check(!f.Ran("docker stop") && !f.Ran("systemctl"), "stops nothing")
	f.Check(f.Read(snap) == "snapshot\n", "leaves the snapshot file")
	f.Check(!f.ArgvHolds(baofake.SealToken) && !f.ArgvHolds(baofake.RootToken), "puts no token in an argv")
}

func TestVerify(t *testing.T) {
	t.Parallel()
	f := setup(t)
	var envFile, logs string
	f.Env.Run.Handle(func(c sys.Cmd) (sys.Result, bool) {
		if systest.HasPrefix(c.Argv, "docker", "run") {
			envFile = c.Argv[8]
			envData, _ := f.Files.Read(envFile)
			fi, _ := f.Files.Stat(envFile)
			f.Check(string(envData) == "VAULT_TRANSIT_SEAL_TOKEN="+baofake.SealToken+"\n" && fi.Mode().Perm() == 0o400, "hands the seal token over in an env file, 0400")
			logs = strings.TrimSuffix(c.Argv[14], ":/openbao/logs")
			f.Check(f.Read(logs+"/verify.snap") == "snapshot\n", "copies the snapshot into the scratch logs directory")
		}
		return sys.Result{}, false
	})
	f.Run(Main, baofake.RootToken+"\n", snap)
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	want := `=== verify OpenBao snapshot (test/node) ===
[1/3] Starting filone-openbao-verify from openbao/openbao:2.6.0
[2/3] Restoring /var/backups/raft.snap
  restored and unsealed
[3/3] Comparing identities with the node's OpenBao
  paste the root token from 1Password (not echoed):

  piri-0: did:key:piri-0
  piri-1: did:key:piri-1
  ingot: did:key:ingot
=== the snapshot restores, unseals and holds the node's identities ===
`
	f.Check(f.Output.String() == want, "compares every identity\n got %q\nwant %q", f.Output.String(), want)
	f.Check(strings.HasPrefix(envFile, f.Files.Path("/run/fil-one/openbao-verify.")) && strings.HasSuffix(envFile, "/seal.env"), "scratch is on /run: %q", envFile)
	run := ""
	for _, l := range f.Env.Run.Lines() {
		if strings.HasPrefix(l, "docker run") {
			run = l
		}
	}
	scratch := strings.TrimSuffix(envFile, "/seal.env")
	wantRun := "docker run -d --name filone-openbao-verify --user 0:0 --env-file " + envFile +
		" --volume " + f.Files.Path(baofake.NodeDir+"/platform/config/openbao/bao.hcl") + ":/etc/openbao/bao.hcl:ro" +
		" --volume " + scratch + "/file:/openbao/file --volume " + scratch + "/logs:/openbao/logs --memory 512m --cpus 1 openbao/openbao:2.6.0 server -config=/etc/openbao/bao.hcl"
	f.Check(run == wantRun, "starts the throwaway container\n got %q\nwant %q", run, wantRun)
	f.Check(f.RanBao(VerifyContainer, "operator raft snapshot restore -force /openbao/logs/verify.snap"), "restores into the throwaway container")
	f.Check(!f.RanBao(node.BaoContainer, "operator"), "restores nothing into the node's OpenBao")
	cleanedUp(f)
}

func TestArguments(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "")
	f.Check(f.Died("usage: verify-openbao-snapshot.sh <snapshot file>"), "needs a snapshot")
	f.Run(Main, "", "--help")
	f.Check(f.Status == 0 && f.Out.String() == usage, "--help prints the header")
	f.Check(strings.HasPrefix(usage, "Check that an OpenBao snapshot restores, unseals and holds this node's\n"), "the header is the script's")
}

func TestRefusedBeforeStarting(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		setup  func(f *baofake.Node)
		status int
		dies   string
	}{
		{"missing snapshot", func(f *baofake.Node) { f.Files.Remove(snap) }, 1, snap + " is missing or empty"},
		{"empty snapshot", func(f *baofake.Node) { f.Write(snap, "") }, 1, snap + " is missing or empty"},
		{"no seal token", func(f *baofake.Node) { f.Files.Remove(node.SealTokenFile) }, 1, "no seal token at /etc/fil-one/seal-token"},
		{"node sealed", func(f *baofake.Node) { f.Bao().Sealed = true }, 1, "the node's OpenBao is sealed, and this check compares the snapshot against it"},
		{"no image", func(f *baofake.Node) { f.Write(baofake.NodeDir+"/platform/versions.env", "POSTGRES_IMAGE=x\n") }, 1,
			"no OPENBAO_IMAGE in " + baofake.NodeDir + "/platform/versions.env"},
		{"no versions.env", func(f *baofake.Node) { f.Files.Remove(baofake.NodeDir + "/platform/versions.env") }, 2, ""},
		{"check in progress", func(f *baofake.Node) { f.Containers[VerifyContainer] = &baofake.Container{Exists: true} }, 1,
			"filone-openbao-verify already exists. Another check is running, or one was killed\n       before it could clean up; 'docker rm -f filone-openbao-verify' removes it."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			c.setup(f)
			f.Run(Main, baofake.RootToken+"\n", snap)
			f.Check(f.Status == c.status, "exits %d (got %d)", c.status, f.Status)
			if c.dies != "" {
				f.Check(f.Died(c.dies), "dies with %q", c.dies)
			}
			f.Check(!f.Ran("docker run") && !f.Ran("docker rm"), "starts and removes nothing")
		})
	}
}

func TestRefusedAfterStarting(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, stdin string
		setup       func(f *baofake.Node)
		status      int
		dies        string
	}{
		{"container will not start", baofake.RootToken + "\n", func(f *baofake.Node) {
			f.Env.Run.On(systest.Fail(125, "docker: Error\n"), "docker", "run")
		}, 1, "could not start filone-openbao-verify"},
		{"came up initialised", baofake.RootToken + "\n", func(f *baofake.Node) {
			f.Env.Run.OnFunc(func(c sys.Cmd) sys.Result {
				f.Containers[VerifyContainer] = &baofake.Container{Exists: true, Running: true, Initialised: true, Tokens: map[string]bool{}}
				return sys.Result{}
			}, "docker", "run")
		}, 1, "filone-openbao-verify came up initialised on an empty scratch directory"},
		{"no root token", "\n", nil, 1, "no root token given"},
		{"end of input", "", nil, 1, ""},
		{"rejected root token", "an-older-root-token\n", nil, 1,
			"the restored store rejects that root token. It takes the root token that\n       was valid when the snapshot was taken."},
		{"store does not answer", baofake.RootToken + "\n", func(f *baofake.Node) {
			f.Env.Run.Handle(func(c sys.Cmd) (sys.Result, bool) {
				ok := systest.Contains(c.Argv, "lookup") && (systest.Call{Env: c.Env}).Getenv("BAO_TOKEN") == baofake.RootToken
				return systest.Fail(1, "connection refused\n"), ok
			})
		}, 1, "could not ask the restored store about the root token; 'docker logs filone-openbao-verify'\n       may say why, until this script exits and removes it."},
		{"identity differs", baofake.RootToken + "\n", func(f *baofake.Node) { f.SnapshotKV["piri-1"]["did"] = "did:key:other" }, 1,
			"1 identities in the snapshot differ from the node's"},
		{"identity missing", baofake.RootToken + "\n", func(f *baofake.Node) { delete(f.SnapshotKV, "ingot") }, 1,
			"the snapshot restores and unseals, but lacks 1 of the node's identities"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			if c.setup != nil {
				c.setup(f)
			}
			f.Run(Main, c.stdin, snap)
			f.Check(f.Status == c.status, "exits %d (got %d)", c.status, f.Status)
			if c.dies != "" {
				f.Check(f.Died(c.dies), "dies with %q", c.dies)
			}
			cleanedUp(f)
		})
	}
}

func TestReportsEachIdentity(t *testing.T) {
	t.Parallel()
	f := setup(t)
	delete(f.KV, "piri-0")
	f.SnapshotKV["piri-1"]["did"] = "did:key:other"
	delete(f.SnapshotKV, "ingot")
	f.Run(Main, baofake.RootToken+"\n", snap)
	f.Check(f.Said("  piri-0: the node's OpenBao holds no DID for it; skipped\n  piri-1: MISMATCH. The node holds did:key:piri-1, the snapshot did:key:other\n  ingot: MISSING from the snapshot. A restore would lose this identity.\n"), "reports each identity")
	f.Check(f.Died("1 identities in the snapshot differ from the node's"), "fails on the mismatch first")
	cleanedUp(f)
}
