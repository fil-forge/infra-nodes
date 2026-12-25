// Package blobsync keeps a standby's copy of the Piri blobs close behind the
// active machine's: the machine without the active role pulls them from its
// peer with rsync over SSH. docs/runbook/sync-piri-blobs.md says how it is
// operated.
package blobsync

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// Commands are the subcommands by name.
var Commands = map[string]func(*node.Host) error{
	"keygen":  Keygen,
	"install": Install,
	"serve":   Serve,
	"pull":    Pull,
}

const runbook = "docs/runbook/sync-piri-blobs.md"

// seedingMarker exists from the first pull of a machine that never ran the apps
// until its first one that succeeds: its copy is partial until then. It is on
// the control volume, so that it outlasts a reboot.
func seedingMarker(h *node.Host) string { return filepath.Join(h.ControlDir, "blob-sync-seeding") }

// holdMarker is an operator's: while it exists this machine neither pulls nor
// serves blobs. It is on the control volume too, and nothing here removes it.
func holdMarker(h *node.Host) string { return filepath.Join(h.ControlDir, "blob-sync-hold") }

// DescribeHold says that the sync is held on this machine and how to resume it,
// or "" when it is not. A marker that cannot be read counts: a pass deletes.
func DescribeHold(h *node.Host) string {
	if _, err := os.Lstat(holdMarker(h)); os.IsNotExist(err) {
		return ""
	}
	return fmt.Sprintf("the blob sync is held on machine %s; 'rm %s' on that machine resumes it", h.Machine, holdMarker(h))
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// partner is the machine this one syncs blobs with, or why it syncs none.
func partner(h *node.Host) (peer node.Peer, reason string, err error) {
	peers, err := h.Peers()
	if err != nil {
		return peer, "", err
	}
	enforced, err := h.EnforcesActiveRole()
	if err != nil {
		return peer, "", err
	}
	switch {
	case len(peers) == 0:
		return peer, "this node has no other machine", nil
	case len(peers) > 1:
		return peer, fmt.Sprintf("this node has %d other machines, and blobs are synced between two", len(peers)), nil
	case h.IsSet("PIRI_S3_ENDPOINT"):
		return peer, "this node's Piris keep their blobs in object storage", nil
	case !enforced:
		return peer, "FILONE_ACTIVE_ROLE is not true in /etc/fil-one/node.conf", nil
	}
	return peers[0], "", nil
}

// RanAppsLast reports whether this machine's blobs are the node's: it holds the
// active role, or it claimed the role since it last pulled from its peer.
func RanAppsLast(h *node.Host) (bool, error) {
	active, err := h.IsActive()
	if err != nil || active {
		return active, err
	}
	return claimedSincePull(h)
}

// claimedSincePull reads no clock: a claim writes its record, and a pull that
// succeeds removes it.
func claimedSincePull(h *node.Host) (bool, error) {
	_, err := os.Stat(h.ClaimRecord())
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}
