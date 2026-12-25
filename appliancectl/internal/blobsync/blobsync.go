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

// Written on the control volume, so that they outlast a reboot.
//
// pulledStamp is rewritten by every pull that succeeds. seedingMarker exists
// from this machine's first pull until its first one that succeeds: its copy is
// partial until then.
func pulledStamp(h *node.Host) string   { return filepath.Join(h.ControlDir, "blob-sync-pulled") }
func seedingMarker(h *node.Host) string { return filepath.Join(h.ControlDir, "blob-sync-seeding") }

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

func claimedSincePull(h *node.Host) (bool, error) {
	claimed, err := os.Stat(h.ClaimRecord())
	if os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	pulled, err := os.Stat(pulledStamp(h))
	if os.IsNotExist(err) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return claimed.ModTime().After(pulled.ModTime()), nil
}
