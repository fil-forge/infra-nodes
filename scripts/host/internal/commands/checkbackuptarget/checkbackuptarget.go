// Package checkbackuptarget is the port of check-backup-target.sh: check that
// this node's backup key can write to its backup target.
package checkbackuptarget

import (
	"crypto/rand"
	"io"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "check-backup-target"

// Main runs check-backup-target.
//
// It reads the key pair and the target from filone/backup-target and puts a
// small object at <key_prefix>provisioning-check/<UTC timestamp> with that
// key, over the HTTPS endpoint the backup jobs use. A 200 means the key is
// live, the bucket and AWS region are right, the writer's policy allows the
// key prefix, and the put meets the bucket's TLS-only policy and Object Lock's
// demand for a checksum. The writer can neither read nor delete, so the
// object stays.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	if len(args) > 0 {
		switch args[0] {
		case "":
		case "-h", "--help":
			io.WriteString(h.Stdout, usage)
			h.Exit(0)
		default:
			n.Die("unknown option: %s", args[0])
		}
	}

	n.Init()

	if !n.NodeTakesBackups() {
		n.Die("%s/node.env sets FILONE_TAKES_BACKUPS=false, so this node has\n       no backup target to check", n.NodeDir)
	}
	if !n.BaoIsUnsealed() {
		n.Die("OpenBao is sealed; run provision-platform.sh first")
	}

	t := n.LoadBackupTarget()

	timestamp := h.Now().UTC().Format("20060102T150405Z")
	objectKey := t.KeyPrefix + "provisioning-check/" + timestamp

	bodyFile := mktemp(h)
	defer h.Files.Remove(bodyFile)
	if err := h.Files.WriteAtomic(bodyFile, []byte("provisioning check from "+n.Name+" at "+timestamp), 0o600); err != nil {
		h.Warn("%s: %v", bodyFile, err)
		h.Exit(1)
	}

	n.Say("  putting s3://%s/%s in %s with access key %s", t.Bucket, objectKey, t.AWSRegion, t.AccessKeyID)

	// curl reads the file, so it gets the path on this machine, which
	// differs from the node's under a test root.
	putOK := n.S3PutFile(h.Files.Path(bodyFile), objectKey, "text/plain")
	n.Backup.SecretAccessKey = ""

	if putOK {
		n.Say("  the backup key can write to its target")
		h.Exit(0)
	}

	s3Error := n.S3PutError
	if s3Error == "" {
		s3Error = "no error code"
	}
	switch n.S3PutStatus {
	case "403":
		if strings.HasPrefix(n.S3PutError, "InvalidAccessKeyId") {
			n.Die(`S3 does not know access key %s: %s
       Central deleted it, most likely by reissuing the backup key: claim the new
       one with scripts/host/provision-backups.sh --replace.`, t.AccessKeyID, n.S3PutError)
		}
		n.Die(`S3 refused the put (HTTP 403, %s).
       Central's writer for %s cannot write s3://%s/%s.
       Check the writer's policy with scripts/check-appliance-backup-access.sh in
       infra-central.`, s3Error, n.Getenv("REGION_LABEL"), t.Bucket, objectKey)
	default:
		n.Die(`S3 answered HTTP %s (%s) to the put to
       s3://%s/%s`, n.S3PutStatus, s3Error, t.Bucket, objectKey)
	}
}

// mktemp is the name mktemp(1) picks with its default template: tmp. and ten
// random letters and digits in $TMPDIR, or /tmp.
func mktemp(h *sys.Host) string {
	const letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 10)
	rand.Read(b)
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	return strings.TrimRight(h.Env.Default("TMPDIR", "/tmp"), "/") + "/tmp." + string(b)
}
