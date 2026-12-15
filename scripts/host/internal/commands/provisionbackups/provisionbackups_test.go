package provisionbackups

import (
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/restoreopenbao/baofake"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const (
	unitSrc = baofake.Checkout + "/systemd/" + node.SnapshotTimer
	self    = "/usr/local/bin/filone-host"
)

func body(data string) string { return `{"request_id":"r","data":{` + data + `}}` }

const fields = `"access_key_id":"AKIDNEW","secret_access_key":"NEW/SECRET+KEY=","bucket":"backups-bucket","key_prefix":"us-east-2/","aws_region":"us-east-2"`

func setup(t *testing.T) *baofake.Node {
	t.Helper()
	f := baofake.New(t)
	f.Write(unitSrc, "[Timer]\n")
	f.Unwrap = baofake.Response{Status: "200", Body: body(fields)}
	return f
}

// started checks the key was checked, the first snapshot taken and the timer
// enabled, in that order.
func started(f *baofake.Node) {
	f.T.Helper()
	check, snap := f.Index(self+" check-backup-target"), f.Index(self+" snapshot-openbao")
	f.Check(check >= 0 && snap > check, "checks the key, then takes the first snapshot")
	f.Check(f.Index("systemctl enable --now "+node.SnapshotTimer) > snap, "then enables the timer")
	f.Check(f.Timers[node.SnapshotTimer], "the timer is enabled")
	f.Check(f.Read(node.SystemdDir+"/"+node.SnapshotTimer) == "[Timer]\n", "installs the timer's unit first")
	f.Check(strings.HasSuffix(f.Out.String(), "  "+node.SnapshotTimer+" enabled\n"), "says so")
}

// notStored checks a refused key left OpenBao and the timer alone.
func notStored(f *baofake.Node) {
	f.T.Helper()
	f.Check(f.KV[node.BackupPath] == nil, "stores nothing")
	f.Check(!f.Ran(self), "runs no check and no snapshot")
	f.Check(!f.Timers[node.SnapshotTimer], "enables no timer")
}

func TestNewKey(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "wrapping-token\n")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	want := `  Central runs 'make mint-appliance-credentials' in infra-central and hands back a
  wrapping token for the backup key. Paste it here; it is not echoed.
  Exchanging it spends it, and what comes back is stored in this node's OpenBao.

  backup-target#access_key_id,secret_access_key,bucket,key_prefix,aws_region written
  stored access key AKIDNEW for s3://backups-bucket/us-east-2/ in us-east-2
  installed filone-openbao-snapshot.timer
  filone-openbao-snapshot.timer enabled
`
	f.Check(f.Output.String() == want, "prints each step\n got %q\nwant %q", f.Output.String(), want)
	f.Check(f.KV[node.BackupPath]["secret_access_key"] == "NEW/SECRET+KEY=" && len(f.KV[node.BackupPath]) == 5, "stores all five fields")
	started(f)
	f.Check(!f.ArgvHolds("wrapping-token") && !f.ArgvHolds("NEW/SECRET"), "puts no secret in an argv")
	f.Check(f.Exists(baofake.State+"/openbao-snapshot-pending"), "marks OpenBao written")
}

func TestKeyAlreadyStored(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.BackupTarget()
	f.Run(Main, "")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	f.Check(strings.HasPrefix(f.Output.String(), "  backup key already stored: access key AKIDEXAMPLE\n  run with --replace after central reissues it\n"), "says which key it holds")
	f.Check(!f.Ran("curl"), "asks central for nothing")
	f.Check(f.KV[node.BackupPath]["access_key_id"] == "AKIDEXAMPLE", "keeps the key")
	started(f)
}

func TestReplace(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.BackupTarget()
	f.Run(Main, "wrapping-token\n", "--replace")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	f.Check(f.KV[node.BackupPath]["access_key_id"] == "AKIDNEW", "replaces the key")
	f.Check(f.Said("  stored access key AKIDNEW for s3://backups-bucket/us-east-2/ in us-east-2\n"), "says so")
	f.Check(f.RanBao(node.BaoContainer, "kv patch -mount=filone backup-target -"), "patches the existing path")
	started(f)
}

func TestNoBackups(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.NodeEnv("FILONE_TAKES_BACKUPS=false\n")
	f.Run(Main, "wrapping-token\n")
	f.Check(f.Status == 0, "exits 0")
	f.Check(f.Output.String() == "  "+baofake.NodeDir+"/node.env sets FILONE_TAKES_BACKUPS=false,\n  so this node takes no backups and needs no backup key\n", "says so")
	notStored(f)
}

func TestArguments(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "", "--force")
	f.Check(f.Died("unknown option: --force"), "refuses an unknown option")
	f.Run(Main, "", "--replace", "--help")
	f.Check(f.Status == 0 && f.Out.String() == usage, "--help prints the header")
	f.Check(strings.HasPrefix(usage, "Store the access key this node writes its Postgres and OpenBao backups with,\n"), "the header is the script's")
}

func TestRefusedKeys(t *testing.T) {
	t.Parallel()
	nothing := "nothing was stored, for the reason above. The wrapping token is spent and\n       the key it carried is live in IAM, so ask central to re-mint the region it\n       was minted for with MINT_ARGS=--reissue-backup-key, which deletes it."
	cases := []struct {
		name, body, says string
	}{
		{"lacks fields", body(`"access_key_id":"AKID","bucket":"","key_prefix":"us-east-2/","aws_region":1`), "the unwrapped response lacks secret_access_key, bucket, aws_region\n"},
		{"no data", `{"data":null}`, "the unwrapped response lacks access_key_id, secret_access_key, bucket, key_prefix, aws_region\n"},
		{"another region", body(strings.Replace(fields, `"key_prefix":"us-east-2/"`, `"key_prefix":"eu-central-3/"`, 1)),
			"central minted the key for key prefix eu-central-3/, but this node is us-east-2 and writes only under us-east-2/\n"},
		{"bad bucket", body(strings.Replace(fields, `"bucket":"backups-bucket"`, `"bucket":"Backups"`, 1)), "central sent a bucket name S3 does not accept: Backups\n"},
		{"bad region", body(strings.Replace(fields, `"aws_region":"us-east-2"`, `"aws_region":"us-east"`, 1)), "central sent an AWS region that is not one: us-east\n"},
		{"NUL in a value", body(strings.Replace(fields, `"AKIDNEW"`, `"AKID\u0000NEW"`, 1)), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			f.Unwrap = baofake.Response{Status: "200", Body: c.body}
			f.Run(Main, "wrapping-token\n")
			f.Check(f.Died(nothing), "dies")
			f.Check(f.Err.String() == c.says+"ERROR: "+nothing+"\n", "gives the reason first: %q", f.Err.String())
			notStored(f)
		})
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, stdin string
		setup       func(f *baofake.Node)
		dies        string
	}{
		{"sealed", "wrapping-token\n", func(f *baofake.Node) { f.Bao().Sealed = true }, "OpenBao is sealed; run provision-platform.sh first"},
		{"no wrapping token", "\n", nil, "no wrapping token given"},
		{"spent wrapping token", "wrapping-token\n", func(f *baofake.Node) {
			f.Unwrap = baofake.Response{Status: "400", Body: `{"errors":["wrapping token is not valid or does not exist"]}`}
		}, "central refused the wrapping token (HTTP 400)"},
		{"central unreachable", "wrapping-token\n", func(f *baofake.Node) { f.Unwrap = baofake.Response{Code: 7} },
			"could not reach the central OpenBao at " + baofake.Central + " (curl 7)."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			if c.setup != nil {
				c.setup(f)
			}
			f.Run(Main, c.stdin)
			f.Check(f.Died(c.dies), "dies with %q", c.dies)
			notStored(f)
		})
	}
}

func TestCheckFails(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.BackupTarget()
	f.Children["check-backup-target"] = 1
	f.Run(Main, "")
	f.Check(f.Status == 1, "fails with the check")
	f.Check(!f.Ran(self+" snapshot-openbao"), "takes no snapshot")
	f.Check(!f.Timers[node.SnapshotTimer], "enables no timer")
}

func TestSnapshotFails(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.BackupTarget()
	f.Children["snapshot-openbao"] = 1
	f.Run(Main, "")
	f.Check(f.Status == 1, "fails with the snapshot")
	f.Check(!f.Timers[node.SnapshotTimer], "enables no timer")
}

func TestTimerRefused(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.BackupTarget()
	f.Env.Run.On(systest.Fail(1, "Failed to enable unit\n"), "systemctl", "enable")
	f.Run(Main, "")
	f.Check(f.Died("could not enable "+node.SnapshotTimer), "dies")
	f.Check(strings.Contains(f.Err.String(), "Failed to enable unit\n"), "passes systemctl's error through")
}

func TestStoredKeyUnreadable(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.KV[node.BackupPath] = map[string]string{"access_key_id": ""}
	f.Run(Main, "")
	f.Check(f.Status == 0, "carries on, as the echo did")
	f.Check(f.Said("ERROR: OpenBao returned an empty value for filone/backup-target#access_key_id\n  backup key already stored: access key \n"), "reports the read and prints the line without it")
}
