package snapshotopenbao

import (
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/restoreopenbao/baofake"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const (
	ts       = "20270115T080000Z"
	pending  = baofake.State + "/openbao-snapshot-pending"
	claimed  = baofake.State + "/openbao-snapshot-claimed"
	hostFile = node.BaoSocketDir + "/raft-" + ts + ".snap"
	url      = "https://backups-bucket.s3.us-east-2.amazonaws.com/us-east-2/openbao/" + ts + ".snap"
	stampF   = baofake.State + "/metrics/openbao-snapshot.prom"
)

func setup(t *testing.T) *baofake.Node {
	t.Helper()
	f := baofake.New(t)
	f.BackupTarget()
	f.Write(pending, "")
	return f
}

// failed checks what every failed run leaves: the marker set for a retry,
// no claim, no snapshot on the tmpfs and no stamp.
func failed(f *baofake.Node) {
	f.T.Helper()
	f.Check(f.Status != 0, "fails")
	f.Check(f.Exists(pending), "sets the marker for a retry")
	f.Check(!f.Exists(hostFile), "leaves no snapshot on the tmpfs")
	f.Check(!f.Exists(stampF), "stamps nothing")
	f.Check(!f.Locks.Taken(f.Files.Path(Lock)), "releases the lock")
}

func TestSnapshot(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	want := "=== OpenBao snapshot (test/node) ===\n  uploading 20 bytes to s3://backups-bucket/us-east-2/openbao/" + ts + ".snap\n=== snapshot uploaded ===\n"
	f.Check(f.Output.String() == want, "prints the upload\n got %q\nwant %q", f.Output.String(), want)
	f.Check(len(f.Uploads) == 1 && f.Uploads[0] == url+" raft snapshot bytes\n", "uploads the snapshot: %q", f.Uploads)
	f.Check(f.RanBao(node.BaoContainer, "operator raft snapshot save /openbao/logs/raft-"+ts+".snap"), "saves into the tmpfs")
	f.Check(!f.Exists(hostFile), "deletes the snapshot from the tmpfs")
	f.Check(!f.Exists(pending) && !f.Exists(claimed), "clears the marker")
	f.Check(f.Read(stampF) == "# HELP openbao_snapshot_last_success_timestamp Unix time of the last OpenBao raft snapshot uploaded to the backup target.\n# TYPE openbao_snapshot_last_success_timestamp gauge\nopenbao_snapshot_last_success_timestamp 1800000000\n", "stamps the success")
	f.Check(len(f.Locks.Waits) == 1 && f.Locks.Waits[0].Wait == 300*time.Second && f.Locks.Waits[0].Path == f.Files.Path(Lock), "waits up to 300s for the lock: %v", f.Locks.Waits)
	f.Check(f.Exists(Lock), "creates the lock file")
	f.Check(!f.ArgvHolds("EXAMPLESECRET") && !f.ArgvHolds(baofake.HostToken), "puts no secret in an argv")
}

func TestWriteDuringTheUpload(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Env.Run.Handle(func(c sys.Cmd) (sys.Result, bool) {
		if systest.Contains(c.Argv, "--aws-sigv4") {
			f.Write(pending, "")
		}
		return sys.Result{}, false
	})
	f.Run(Main, "")
	f.Check(f.Status == 0, "succeeds")
	f.Check(f.Exists(pending), "keeps a marker a write left during the upload")
	f.Check(!f.Exists(claimed), "clears its own claim")
}

func TestClaimOfAKilledRun(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Files.Remove(pending)
	f.Write(claimed, "")
	f.Run(Main, "")
	f.Check(f.Status == 0, "succeeds")
	f.Check(!f.Exists(claimed) && !f.Exists(pending), "takes the claim over and clears it")
}

func TestNoBackups(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.NodeEnv("FILONE_TAKES_BACKUPS=false\n")
	f.Run(Main, "")
	f.Check(f.Status == 0, "exits 0")
	f.Check(f.Output.String() == "  "+baofake.NodeDir+"/node.env sets FILONE_TAKES_BACKUPS=false; no snapshot taken\n", "says so")
	f.Check(len(f.Locks.Waits) == 0, "takes no lock")
	f.Check(f.Exists(pending), "leaves the marker")
}

func TestArguments(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "", "--now")
	f.Check(f.Died("unknown option: --now"), "refuses an unknown option")
	f.Run(Main, "", "-h")
	f.Check(f.Status == 0 && f.Out.String() == usage, "-h prints the header")
	f.Check(strings.HasPrefix(usage, "Take a raft snapshot of this node's OpenBao and push it to the backup target.\n"), "the header is the script's")
}

func TestLockHeld(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Locks.Held = map[string]bool{f.Files.Path(Lock): true}
	f.Run(Main, "")
	f.Check(f.Died("another OpenBao snapshot has run for over 300s.\n       'fuser -v /run/fil-one/openbao-snapshot.lock' names the process holding it."), "dies")
	failed(f)
	f.Check(!f.Ran("docker"), "asks OpenBao nothing")
}

func TestSealed(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Bao().Sealed = true
	f.Run(Main, "")
	f.Check(f.Died("OpenBao is sealed, so there is nothing to snapshot.\n       'docker logs filone-openbao' says why."), "dies")
	failed(f)
}

func TestNoBackupKey(t *testing.T) {
	t.Parallel()
	f := setup(t)
	delete(f.KV, node.BackupPath)
	f.Run(Main, "")
	f.Check(f.Died("OpenBao has no backup key at filone/backup-target; run\n       scripts/host/provision-backups.sh"), "dies")
	failed(f)
	f.Check(f.Exists(claimed), "leaves its claim for the next run to take over")
}

func TestSnapshotRefused(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Env.Run.On(systest.Fail(2, "Error: permission denied\n"), "docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN", node.BaoContainer, "bao", "operator", "raft", "snapshot", "save")
	f.Run(Main, "")
	f.Check(f.Died("OpenBao refused the snapshot. A host token minted before snapshots existed\n       holds the filone-deploy policy"), "dies")
	f.Check(strings.Contains(f.Err.String(), "Error: permission denied\n"), "passes OpenBao's error through")
	failed(f)
}

func TestEmptySnapshot(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.SnapshotData = ""
	f.Run(Main, "")
	f.Check(f.Died("OpenBao reported a snapshot, but "+hostFile+" is empty or missing"), "dies")
	failed(f)
}

func TestUnknownAccessKey(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.S3 = baofake.Response{Status: "403", Body: "<Error><Code>InvalidAccessKeyId</Code><Message>The key does not exist.</Message></Error>"}
	f.Run(Main, "")
	f.Check(f.Died("S3 does not know access key AKIDEXAMPLE: InvalidAccessKeyId: The key does not exist.\n       Central deleted it, most likely by reissuing the backup key: claim the new\n       one with scripts/host/provision-backups.sh --replace."), "dies")
	failed(f)
}

func TestPutRefused(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, body, code string }{
		{"with an error code", "<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>", "AccessDenied: Access Denied"},
		{"without one", "", "no error code"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			f.S3 = baofake.Response{Status: "403", Body: c.body}
			f.Run(Main, "")
			f.Check(f.Died("S3 answered HTTP 403 ("+c.code+") to the put to\n       s3://backups-bucket/us-east-2/openbao/"+ts+".snap. scripts/host/check-backup-target.sh tests\n       the key and the target on their own."), "dies")
			failed(f)
		})
	}
}
