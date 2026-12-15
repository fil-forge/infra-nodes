// Package simulateopenbaoloss is the port of simulate-openbao-loss.sh: put a
// staging node into the state a lost OpenBao store leaves it in, for a
// restore drill.
package simulateopenbaoloss

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "simulate-openbao-loss"

// rollbackScript is the script a drill leaves for the operator, which puts
// back what the drill moved aside. Every path is fixed when it is written, so
// it runs from any directory and in any later shell. It stays a shell script,
// byte for byte the one simulate-openbao-loss.sh wrote: the operator runs it
// by hand, from the drill directory, possibly long after this program has
// changed. The $names are replaced when it is written.
const rollbackScript = `#!/usr/bin/env bash
# Roll $FILONE_NODE back to the OpenBao store simulate-openbao-loss.sh moved
# aside into $drill_dir.
#
# The seal token goes back only when there is none on disk: once central has
# reissued it, the one moved aside is revoked, and the reissued one unseals
# this store as well.
set -euo pipefail

if [ ! -d $drill_dir/openbao ] || [ -e $drill_dir/openbao.restored ]; then
  echo "ERROR: $drill_dir no longer holds the original store; was it rolled back already?" >&2
  exit 1
fi

# For move_dir_back, which renames, or copies where the raft directory is a
# mount point of its own.
. $script_dir/lib.sh

docker stop $FILONE_BAO_CONTAINER >/dev/null
move_dir_back $raft_dir $drill_dir/openbao $drill_dir/openbao.restored
[ ! -e $drill_dir/bao-token ] || mv -f $drill_dir/bao-token $FILONE_BAO_TOKEN_FILE
[ -e $FILONE_SEAL_TOKEN_FILE ] || mv $drill_dir/seal-token $FILONE_SEAL_TOKEN_FILE
$script_dir/deploy-platform.sh
$script_dir/deploy-apps.sh
systemctl enable --now filone-reconcile.timer $FILONE_SNAPSHOT_TIMER filone-seal-token-renew.timer
echo "$FILONE_NODE runs on its original OpenBao store again."
`

// RollbackScript is the rollback script for a drill of node, whose checkout's
// scripts/host is scriptDir, that moved raftDir's store into drillDir.
func RollbackScript(nodeName, drillDir, scriptDir, raftDir string) string {
	return strings.NewReplacer(
		"$FILONE_BAO_TOKEN_FILE", node.BaoTokenFile,
		"$FILONE_SEAL_TOKEN_FILE", node.SealTokenFile,
		"$FILONE_SNAPSHOT_TIMER", node.SnapshotTimer,
		"$FILONE_BAO_CONTAINER", node.BaoContainer,
		"$FILONE_NODE", nodeName,
		"$drill_dir", drillDir,
		"$script_dir", scriptDir,
		"$raft_dir", raftDir,
	).Replace(rollbackScript)
}

// Main runs simulate-openbao-loss.
//
// Without options it simulates a failed control storage on a node that comes
// back within hours: the raft directory is moved aside and an empty one takes
// its place, while the seal token and the host token on the root disk stay
// where they are. With --lose-root-disk-tokens it simulates an outage of 72
// hours or more, or a rebuilt host: both tokens are moved aside too.
//
// Everything moved goes into <control>/openbao-drill-<UTC timestamp>/,
// together with rollback.sh, which puts the original store back. A copy of
// the host token goes there in either mode, because the restore can replace
// it and a rollback to the original store needs the one that store issued.
// It moves things aside and deletes nothing, and asks the operator to type
// the node's name before it changes anything.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	loseTokens := false
	for ; len(args) > 0; args = args[1:] {
		switch args[0] {
		case "--lose-root-disk-tokens":
			loseTokens = true
		case "-h", "--help":
			io.WriteString(h.Stdout, usage)
			h.Exit(0)
		default:
			n.Die("unknown option: %s", args[0])
		}
	}

	n.Init()

	stage, set := h.Env.Lookup("STAGE")
	if !set {
		// set -u's refusal of an unset variable.
		h.Warn("%s: STAGE: unbound variable", Name)
		h.Exit(1)
	}
	if stage != "staging" {
		n.Die("this node's stage is %s. Restore drills run on staging only.", stage)
	}

	raftDir := n.ControlDir + "/openbao"
	if !h.Files.IsDir(raftDir) || !notEmpty(h, raftDir) {
		n.Die("%s is empty or missing, so there is no store to lose", raftDir)
	}

	scenario := "a failed control storage: the raft directory alone"
	if loseTokens {
		scenario = "an outage of 72 hours or more: the raft directory, the seal token and the host token"
	}
	n.Say("This takes %s out of service and simulates %s.", n.Name, scenario)
	answer, ok := readLine(h, "Type the node name to continue: ")
	if !ok {
		h.Exit(1)
	}
	if answer != n.Name {
		n.Die("'%s' is not %s; nothing was changed", answer, n.Name)
	}

	drillDir := n.ControlDir + "/openbao-drill-" + h.Now().UTC().Format("20060102T150405Z")

	n.Say("=== simulate OpenBao loss (%s) ===", n.Name)

	n.Say("[1/3] Pausing the timers")
	if n.PauseNodeTimers() == "" {
		n.Say("  none was enabled")
	}

	n.Say("[2/3] Stopping the apps and OpenBao")
	if !n.StopApps() {
		n.Say("  no app container was running")
	}
	if n.ContainerRunning(node.BaoContainer) {
		n.Say("  stopping %s", node.BaoContainer)
		if !h.Exec(sys.Cmd{Argv: []string{"docker", "stop", node.BaoContainer}, Stderr: h.Stderr}).OK() {
			n.Die("could not stop %s", node.BaoContainer)
		}
	}

	n.Say("[3/3] Moving the store aside to %s", drillDir)
	if err := h.Files.InstallDir(drillDir, 0o700); err != nil {
		h.Warn("install: cannot create directory '%s': %v", drillDir, err)
		h.Exit(1)
	}
	n.MoveBaoStoreAside(drillDir + "/openbao")
	n.Say("  %s is now empty", raftDir)

	if loseTokens {
		move(h, node.SealTokenFile, drillDir+"/seal-token")
		n.Say("  moved %s aside", node.SealTokenFile)
		if h.Files.Exists(node.BaoTokenFile) {
			move(h, node.BaoTokenFile, drillDir+"/bao-token")
			n.Say("  moved %s aside", node.BaoTokenFile)
		}
	} else if h.Files.Exists(node.BaoTokenFile) {
		copySecret(h, node.BaoTokenFile, drillDir+"/bao-token")
	}

	rollback := drillDir + "/rollback.sh"
	script := RollbackScript(n.Name, drillDir, n.Checkout+"/scripts/host", raftDir)
	if err := h.Files.WriteAtomic(rollback, []byte(script), 0o700); err != nil {
		h.Warn("%s: %v", rollback, err)
		h.Exit(1)
	}

	fmt.Fprintf(h.Stdout, `
=== %s has lost its OpenBao store ===
Next: the restore, as docs/runbook/restore-openbao-from-snapshot.md describes.

To roll back to the original store instead, at any point, run:

  %s
`, n.Name, rollback)
}

// notEmpty is `find dir -mindepth 1 -print -quit` printing anything.
func notEmpty(h *sys.Host, dir string) bool {
	names, _ := h.Files.ReadDir(dir)
	return len(names) > 0
}

// move is mv of a token under errexit. /etc and the control volume are
// different filesystems, where mv copies and then removes the original: the
// copy is copySecret's.
func move(h *sys.Host, from, to string) {
	err := h.Files.Rename(from, to)
	if errors.Is(err, syscall.EXDEV) {
		copySecret(h, from, to)
		err = h.Files.Remove(from)
	}
	if err != nil {
		h.Warn("mv: cannot move '%s' to '%s': %v", from, to, err)
		h.Exit(1)
	}
}

// copySecret is `cp -p` of a token: the copy gets the original's mode and
// owner, and is written whole in its destination directory, so it is never
// readable by anyone the original is not.
func copySecret(h *sys.Host, from, to string) {
	fi, err := h.Files.Stat(from)
	var data []byte
	if err == nil {
		data, err = h.Files.Read(from)
	}
	if err == nil {
		err = h.Files.WriteAtomic(to, data, fi.Mode().Perm())
	}
	if err == nil {
		st := fi.Sys().(*syscall.Stat_t)
		err = h.Files.Chown(to, int(st.Uid), int(st.Gid))
	}
	if err != nil {
		h.Warn("cp: cannot create regular file '%s': %v", to, err)
		h.Exit(1)
	}
}

// readLine is `read -rp <prompt> var`: a line from stdin with leading and
// trailing blanks trimmed, the prompt on stderr only when stdin is a
// terminal. ok is false at the end of input before a newline, where read
// fails and errexit ends the script.
func readLine(h *sys.Host, prompt string) (string, bool) {
	if f, isFile := h.Stdin.(*os.File); isFile {
		var t syscall.Termios
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t))); errno == 0 {
			fmt.Fprint(h.Stderr, prompt)
		}
	}
	var line []byte
	buf := make([]byte, 1)
	for {
		k, err := h.Stdin.Read(buf)
		if k == 1 {
			if buf[0] == '\n' {
				return strings.Trim(string(line), " \t\n"), true
			}
			if buf[0] != 0 {
				line = append(line, buf[0])
			}
			continue
		}
		if err != nil {
			return strings.Trim(string(line), " \t\n"), false
		}
	}
}
