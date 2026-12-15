// Package snapshotopenbao is the port of snapshot-openbao.sh: take a raft
// snapshot of this node's OpenBao and push it to the backup target.
package snapshotopenbao

import (
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "snapshot-openbao"

// Lock is the lock one run holds at a time, since every run claims the same
// marker. A run that finished cleanly while another held a newer claim would
// delete that claim, and the write behind it would never be retried.
const Lock = "/run/fil-one/openbao-snapshot.lock"

// LockWait is under the unit's TimeoutStartSec, so a run that times out
// waiting dies here and sets the marker for a retry, rather than being killed
// by systemd.
const LockWait = 300 * time.Second

// Main runs snapshot-openbao.
//
// The snapshot goes up as OpenBao writes it, to <key_prefix>openbao/<UTC
// timestamp>.snap under its own key. The node's backup key can put but not
// read or delete, and the bucket keeps every version under Object Lock. It
// takes no deploy lock: deploys that hold the lock start it, and it reads
// OpenBao without changing the checkout or the node.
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
		n.Say("  %s/node.env sets FILONE_TAKES_BACKUPS=false; no snapshot taken", n.NodeDir)
		h.Exit(0)
	}

	// The pending marker is claimed before the snapshot is read: renamed, so a
	// write that lands while this run uploads leaves a new marker this run
	// never touches. A claim left by a run that was killed is taken over,
	// since this snapshot covers that write too. Any run that fails, the daily
	// ones included, puts the marker back, so the next reconcile pass retries
	// within five minutes.
	pending := n.StateDir + "/openbao-snapshot-pending"
	claimed := n.StateDir + "/openbao-snapshot-claimed"
	hostFile := ""
	// The lock is held until the claim is settled, as bash held it until
	// the process exited after its EXIT trap.
	var unlock func()
	code := sys.Catch(func() { snapshot(n, pending, claimed, &hostFile, &unlock) })
	if hostFile != "" {
		h.Files.Remove(hostFile)
	}
	if code == 0 {
		h.Files.Remove(claimed)
	} else {
		n.MarkOpenbaoWritten()
	}
	if unlock != nil {
		unlock()
	}
	if code != 0 {
		h.Exit(code)
	}
}

func snapshot(n *node.Node, pending, claimed string, hostFile *string, release *func()) {
	h := n.Host
	if err := h.Files.InstallDir("/run/fil-one", 0o700); err != nil {
		h.Warn("install: cannot create directory '/run/fil-one': %v", err)
		h.Exit(1)
	}
	// The file exists, as `exec 8>` left it, whether or not the lock is taken.
	if err := h.Files.Touch(Lock); err != nil {
		n.Die("could not open %s: %v", Lock, err)
	}
	var err error
	*release, err = h.Locks.Lock(h.Files.Path(Lock), LockWait)
	if err != nil {
		if errors.Is(err, sys.ErrLocked) {
			n.Die("another OpenBao snapshot has run for over %ss.\n       'fuser -v %s' names the process holding it.",
				strconv.Itoa(int(LockWait/time.Second)), Lock)
		}
		n.Die("could not open %s: %v", Lock, err)
	}

	if !n.BaoIsUnsealed() {
		n.Die("OpenBao is sealed, so there is nothing to snapshot.\n       'docker logs %s' says why.", node.BaoContainer)
	}

	if h.Files.Exists(pending) {
		if err := h.Files.Rename(pending, claimed); err != nil {
			h.Warn("mv: cannot move '%s' to '%s': %v", pending, claimed, err)
			h.Exit(1)
		}
	}

	t := n.LoadBackupTarget()

	timestamp := h.Now().UTC().Format("20060102T150405Z")
	snapshotName := "raft-" + timestamp + ".snap"
	// The socket directory is the one host path the container writes to that
	// is a tmpfs, so the snapshot never touches a disk on this host.
	*hostFile = node.BaoSocketDir + "/" + snapshotName

	n.Say("=== OpenBao snapshot (%s) ===", n.Name)
	r := h.Exec(sys.Cmd{
		Argv:   []string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN", node.BaoContainer, "bao", "operator", "raft", "snapshot", "save", "/openbao/logs/" + snapshotName},
		Env:    h.Env.With("BAO_TOKEN=" + n.BaoToken()),
		Stderr: h.Stderr,
	})
	if !r.OK() {
		n.Die(`OpenBao refused the snapshot. A host token minted before snapshots existed
       holds the filone-deploy policy, which does not allow it: run
       scripts/host/provision-host-token.sh with the root token from 1Password.`)
	}
	fi, err := h.Files.Stat(*hostFile)
	if err != nil || fi.Size() == 0 {
		n.Die("OpenBao reported a snapshot, but %s is empty or missing", *hostFile)
	}

	objectKey := t.KeyPrefix + "openbao/" + timestamp + ".snap"
	n.Say("  uploading %d bytes to s3://%s/%s", fi.Size(), t.Bucket, objectKey)

	// curl reads the file, so it gets the path on this machine, which
	// differs from the node's under a test root.
	putOK := n.S3PutFile(h.Files.Path(*hostFile), objectKey, "application/octet-stream")
	n.Backup.SecretAccessKey = ""

	if !putOK {
		if strings.HasPrefix(n.S3PutError, "InvalidAccessKeyId") {
			n.Die(`S3 does not know access key %s: %s
       Central deleted it, most likely by reissuing the backup key: claim the new
       one with scripts/host/provision-backups.sh --replace.`, t.AccessKeyID, n.S3PutError)
		}
		s3Error := n.S3PutError
		if s3Error == "" {
			s3Error = "no error code"
		}
		n.Die(`S3 answered HTTP %s (%s) to the put to
       s3://%s/%s. scripts/host/check-backup-target.sh tests
       the key and the target on their own.`, n.S3PutStatus, s3Error, t.Bucket, objectKey)
	}

	n.StampOpenbaoSnapshotSuccess()
	n.Say("=== snapshot uploaded ===")
}
