package checkbackuptarget

import (
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/restoreopenbao/baofake"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
)

const (
	ts  = "20270115T080000Z"
	key = "us-east-2/provisioning-check/" + ts
)

func setup(t *testing.T) *baofake.Node {
	t.Helper()
	f := baofake.New(t)
	f.BackupTarget()
	return f
}

// tmpEmpty reports whether the body file was removed.
func tmpEmpty(f *baofake.Node) bool {
	names, _ := f.Files.ReadDir("/tmp")
	return len(names) == 0
}

func TestKeyWrites(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	want := "  putting s3://backups-bucket/" + key + " in us-east-2 with access key AKIDEXAMPLE\n  the backup key can write to its target\n"
	f.Check(f.Output.String() == want, "prints the put\n got %q\nwant %q", f.Output.String(), want)
	f.Check(len(f.Uploads) == 1 && f.Uploads[0] == "https://backups-bucket.s3.us-east-2.amazonaws.com/"+key+" provisioning check from test/node at "+ts,
		"puts the check object: %q", f.Uploads)
	f.Check(tmpEmpty(f), "removes the body file")
	f.Check(!f.ArgvHolds("EXAMPLESECRET"), "puts the secret key in no argv")
	var upload string
	for _, c := range f.Env.Run.Calls() {
		if c.Argv[0] == "curl" {
			upload = f.Files.Unroot(c.Argv[9])
		}
	}
	f.Check(strings.HasPrefix(upload, "/tmp/tmp.") && len(upload) == len("/tmp/tmp.")+10, "the body file is mktemp's: %q", upload)
}

func TestArguments(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "", "--key")
	f.Check(f.Died("unknown option: --key"), "refuses an unknown option")
	f.Run(Main, "", "--help")
	f.Check(f.Status == 0 && f.Out.String() == usage, "--help prints the header")
	f.Check(strings.HasPrefix(usage, "Check that this node's backup key can write to its backup target.\n"), "the header is the script's")
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(f *baofake.Node)
		dies  string
	}{
		{"node takes no backups", func(f *baofake.Node) { f.NodeEnv("FILONE_TAKES_BACKUPS=false\n") },
			baofake.NodeDir + "/node.env sets FILONE_TAKES_BACKUPS=false, so this node has\n       no backup target to check"},
		{"sealed", func(f *baofake.Node) { f.Bao().Sealed = true }, "OpenBao is sealed; run provision-platform.sh first"},
		{"no key", func(f *baofake.Node) { delete(f.KV, node.BackupPath) }, "OpenBao has no backup key at filone/backup-target"},
		{"unknown key", func(f *baofake.Node) {
			f.S3 = baofake.Response{Status: "403", Body: "<Error><Code>InvalidAccessKeyId</Code><Message>The key does not exist.</Message></Error>"}
		}, "S3 does not know access key AKIDEXAMPLE: InvalidAccessKeyId: The key does not exist.\n       Central deleted it, most likely by reissuing the backup key: claim the new\n       one with scripts/host/provision-backups.sh --replace."},
		{"refused", func(f *baofake.Node) {
			f.S3 = baofake.Response{Status: "403", Body: "<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>"}
		}, "S3 refused the put (HTTP 403, AccessDenied: Access Denied).\n       Central's writer for us-east-2 cannot write s3://backups-bucket/" + key + ".\n       Check the writer's policy with scripts/check-appliance-backup-access.sh in\n       infra-central."},
		{"refused without a code", func(f *baofake.Node) { f.S3 = baofake.Response{Status: "403"} },
			"S3 refused the put (HTTP 403, no error code)."},
		{"other status", func(f *baofake.Node) {
			f.S3 = baofake.Response{Status: "500", Body: "<Error><Code>InternalError</Code><Message>oops</Message></Error>"}
		},
			"S3 answered HTTP 500 (InternalError: oops) to the put to\n       s3://backups-bucket/" + key + "\n"},
		{"unreachable", func(f *baofake.Node) { f.S3 = baofake.Response{Code: 7} },
			"could not reach https://backups-bucket.s3.us-east-2.amazonaws.com/" + key + " (curl 7)."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			c.setup(f)
			f.Run(Main, "")
			f.Check(f.Died(c.dies), "dies with %q", c.dies)
			f.Check(tmpEmpty(f), "leaves no body file")
		})
	}
}
