package node

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// --- Backups -------------------------------------------------------------------

// The OpenBao path holding the backup target, and the snapshot's units.
const (
	BackupPath      = "backup-target"
	SnapshotService = "filone-openbao-snapshot.service"
	SnapshotTimer   = "filone-openbao-snapshot.timer"
)

// BackupTarget is what LoadBackupTarget reads from filone/backup-target:
// lib.sh's backup_bucket, backup_key_prefix, backup_aws_region,
// backup_access_key_id and backup_secret_access_key.
type BackupTarget struct {
	Bucket, KeyPrefix, AWSRegion, AccessKeyID, SecretAccessKey string
}

var (
	libAccessKeyID     = regexp.MustCompile(`^[A-Z0-9]+$`)
	libSecretAccessKey = regexp.MustCompile(`^[A-Za-z0-9/+=]+$`)
)

// LoadBackupTarget is load_backup_target: read the backup target and the key
// that writes to it from filone/backup-target, where provision-backups.sh
// stored all five. It returns them and keeps them in n.Backup, where
// S3PutFile reads them, as lib.sh kept them in its backup_* variables.
// Callers clear the secret once the upload is done.
func (n *Node) LoadBackupTarget() BackupTarget {
	if !n.BaoHas(BackupPath, "access_key_id") {
		n.Die("OpenBao has no backup key at %s/%s; run\n       scripts/host/provision-backups.sh", BaoMount, BackupPath)
	}
	if !n.BaoHas(BackupPath, "bucket") {
		n.Die("%s/%s holds the key pair but not the target it\n       writes to, so it was stored before provision-backups.sh kept the target\n       with it. Ask central to re-mint with MINT_ARGS=--reissue-backup-key, then\n       run scripts/host/provision-backups.sh --replace.", BaoMount, BackupPath)
	}

	t := BackupTarget{
		Bucket:          n.BaoGet(BackupPath, "bucket"),
		KeyPrefix:       n.BaoGet(BackupPath, "key_prefix"),
		AWSRegion:       n.BaoGet(BackupPath, "aws_region"),
		AccessKeyID:     n.BaoGet(BackupPath, "access_key_id"),
		SecretAccessKey: n.BaoGet(BackupPath, "secret_access_key"),
	}
	n.Backup = t

	region := n.Getenv("REGION_LABEL")
	if t.KeyPrefix != region+"/" {
		n.Die("the stored backup key writes under %s, but this node is %s\n       and central's writer for it can write only under %s/", t.KeyPrefix, region, region)
	}
	// The key pair goes into a curl config line between double quotes, where
	// a quote or a backslash would change what curl reads. AWS keys contain
	// neither.
	if !libAccessKeyID.MatchString(t.AccessKeyID) {
		n.Die("the stored access key ID is not in the form AWS issues")
	}
	if !libSecretAccessKey.MatchString(t.SecretAccessKey) {
		n.Die("the stored secret access key is not in the form AWS issues")
	}
	return t
}

var libS3Error = regexp.MustCompile(`^.*<Code>(.*)</Code>.*<Message>(.*)</Message>.*$`)

// S3PutFile is s3_put_file: PUT one local file to s3://<bucket>/<objectKey>
// with the key LoadBackupTarget read. True on a 200. On any other answer it
// returns false with the HTTP status in n.S3PutStatus and S3's error code
// and message in n.S3PutError, so each caller can say what the failure means
// for it. A request that never got an answer dies here: the backup jobs and
// the check share the route, and the fix is the same for all of them.
func (n *Node) S3PutFile(file, objectKey, contentType string) bool {
	t := n.Backup
	url := "https://" + t.Bucket + ".s3." + t.AWSRegion + ".amazonaws.com/" + objectKey

	// S3 signs over the payload's SHA-256, and Object Lock refuses a put that
	// carries no Content-MD5 or other checksum. Hashed in chunks, so a large
	// snapshot is never held in memory.
	sha, md, ok := n.libHashFile(file)
	if !ok {
		n.Die("could not hash %s", file)
	}

	// The key pair goes in on stdin as a curl config line. As a --user
	// argument it would sit in curl's argv, where anything on the host that
	// can read /proc can take it.
	config := fmt.Sprintf("user = \"%s:%s\"\n", t.AccessKeyID, t.SecretAccessKey)
	r := n.Exec(sys.Cmd{Argv: []string{"curl", "-sS", "--max-time", "300", "--config", "-",
		"--aws-sigv4", "aws:amz:" + t.AWSRegion + ":s3",
		"--upload-file", n.Files.Path(file),
		"--header", "Content-Type: " + contentType,
		"--header", "Content-MD5: " + md,
		"--header", "x-amz-content-sha256: " + sha,
		"--write-out", `\n%{http_code}`,
		url}, Stdin: []byte(config), Stderr: n.Stderr})
	if !r.OK() {
		n.Die("could not reach %s (curl %d). The backup jobs upload over the\n       same route, so fix this node's HTTPS egress to S3 in %s.", url, r.Code, t.AWSRegion)
	}

	response := r.Out()
	lines := strings.Split(response, "\n")
	n.S3PutStatus = lines[len(lines)-1]
	// Joined onto one line first: S3 puts Code and Message on one line, but
	// an S3-compatible target or a proxy may indent its XML across several.
	body := strings.Join(lines[:len(lines)-1], "")
	n.S3PutError = ""
	if m := libS3Error.FindStringSubmatch(body); m != nil {
		n.S3PutError = m[1] + ": " + m[2]
	}
	return n.S3PutStatus == "200"
}

// libHashFile is the SHA-256 in hex and the MD5 in base64 of a file, read a
// megabyte at a time.
func (n *Node) libHashFile(file string) (string, string, bool) {
	f, err := os.Open(n.Files.Path(file))
	if err != nil {
		n.Warn("%v", err)
		return "", "", false
	}
	defer f.Close()
	sha, md := sha256.New(), md5.New()
	if _, err := io.CopyBuffer(io.MultiWriter(sha, md), f, make([]byte, 1<<20)); err != nil {
		n.Warn("%v", err)
		return "", "", false
	}
	return hex.EncodeToString(sha.Sum(nil)), base64.StdEncoding.EncodeToString(md.Sum(nil)), true
}
