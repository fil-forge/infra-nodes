// Package openbaorestorecleanup is the port of openbao-restore-cleanup.sh:
// delete what an OpenBao restore or a restore drill left on this node, once
// it runs on a restored store again.
package openbaorestorecleanup

import (
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"syscall"
	"unsafe"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "openbao-restore-cleanup"

// Main runs openbao-restore-cleanup. It deletes the openbao.damaged-*
// directories a damaged store was moved to before a restore, the
// openbao-drill-* directories simulate-openbao-loss created, and the
// seal-token.expired-* and bao-token.rejected-* files moved aside during a
// restore.
//
// A damaged or drill directory may hold the only copy of a store, and a drill
// directory also holds the rollback.sh that puts that store back. So it
// refuses unless OpenBao runs unsealed on a raft directory that is not empty,
// lists what it will delete, and asks the operator to type the node's name
// first.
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

	raftDir := n.ControlDir + "/openbao"
	if names, _ := h.Files.ReadDir(raftDir); !h.Files.IsDir(raftDir) || len(names) == 0 {
		n.Die("%s is empty or missing, so a directory this script deletes may hold the only copy of the store. Finish the restore, or run the drill's rollback.sh, first.", raftDir)
	}
	if !n.BaoIsUnsealed() {
		n.Die("%s is not running unsealed, so a directory this script deletes may hold the only working store. Finish the restore, or run the drill's rollback.sh, first.", node.BaoContainer)
	}

	var leftovers []string
	leftovers = append(leftovers, find(h, n.ControlDir, true, "openbao.damaged-", "openbao-drill-")...)
	leftovers = append(leftovers, find(h, path.Dir(node.SealTokenFile), false, path.Base(node.SealTokenFile)+".expired-")...)
	leftovers = append(leftovers, find(h, path.Dir(node.BaoTokenFile), false, path.Base(node.BaoTokenFile)+".rejected-")...)

	if len(leftovers) == 0 {
		n.Say("No restore leftovers on %s.", n.Name)
		h.Exit(0)
	}

	n.Say("This deletes, on %s:", n.Name)
	for _, p := range leftovers {
		n.Say("  %s", p)
	}
	answer, ok := readLine(h, "Type the node name to continue: ")
	if !ok {
		h.Exit(1)
	}
	if answer != n.Name {
		n.Die("'%s' is not %s; nothing was deleted", answer, n.Name)
	}

	for _, p := range leftovers {
		if err := h.Files.RemoveAll(p); err != nil {
			h.Warn("rm: cannot remove '%s': %v", p, err)
			h.Exit(1)
		}
		n.Say("  deleted %s", p)
	}
}

// find is `find dir -mindepth 1 -maxdepth 1 [-type d] -name '<prefix>*' ...`
// for any of the prefixes, in the directory's order.
func find(h *sys.Host, dir string, dirsOnly bool, prefixes ...string) []string {
	names := readdir(h, dir)
	var out []string
	for _, name := range names {
		matched := false
		for _, p := range prefixes {
			if strings.HasPrefix(name, p) {
				matched = true
			}
		}
		if !matched {
			continue
		}
		p := dir + "/" + name
		if dirsOnly {
			fi, err := h.Files.Lstat(p)
			if err != nil || !fi.IsDir() {
				continue
			}
		}
		out = append(out, p)
	}
	return out
}

// readdir lists a directory's names in the order the filesystem gives them,
// as find does. Files.ReadDir sorts them, and the listing is what the
// operator confirms, so it keeps find's order.
func readdir(h *sys.Host, dir string) []string {
	d, err := os.Open(h.Files.Path(dir))
	if err != nil {
		return nil
	}
	defer d.Close()
	names, _ := d.Readdirnames(-1)
	return names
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
