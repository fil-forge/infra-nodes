// Package restoreopenbao is the port of restore-openbao.sh: restore this
// node's OpenBao from a raft snapshot, into an empty raft directory.
package restoreopenbao

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "restore-openbao"

// Main runs restore-openbao.
//
// For a node whose OpenBao store is lost. Restores the store and nothing else:
// provision-platform.sh, run next, brings back what lives outside it. The
// snapshot file has to be in /run/fil-one/bao, the tmpfs mounted into the
// OpenBao container as /openbao/logs, so it never lands on a disk on this
// host. Nothing here deletes a store: a damaged one is moved aside, and only
// when --move-aside-damaged-store asks for it.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	moveAside := false
	for len(args) > 0 {
		a := args[0]
		if a == "--move-aside-damaged-store" {
			moveAside = true
			args = args[1:]
			continue
		}
		if a == "-h" || a == "--help" {
			io.WriteString(h.Stdout, usage)
			h.Exit(0)
		}
		if strings.HasPrefix(a, "-") {
			n.Die("unknown option: %s", a)
		}
		break
	}
	if len(args) != 1 {
		n.Die("usage: restore-openbao.sh [--move-aside-damaged-store] /run/fil-one/bao/<snapshot file>")
	}

	n.Init()
	// Bao prefers BAO_TOKEN over the host token file, and step 5 asks whether
	// the file's token works.
	h.Env.Unset("BAO_TOKEN")

	snapshot, ok := realpath(h, args[0])
	if !ok {
		n.Die("%s does not exist", args[0])
	}
	if parent(snapshot) != node.BaoSocketDir {
		n.Die(`%s is not in %s. Stream the snapshot there: it is
       the tmpfs mounted into the OpenBao container, so the file stays off this
       host's disks and OpenBao can read it.`, snapshot, node.BaoSocketDir)
	}
	if !h.Files.NonEmpty(snapshot) {
		n.Die("%s is empty", snapshot)
	}
	snapshotName := filepath.Base(snapshot)

	raftDir := n.ControlDir + "/openbao"
	damagedStore := false
	if h.Files.IsDir(raftDir) && notEmpty(h, raftDir) {
		damagedStore = true
		if !moveAside {
			h.Exec(sys.Cmd{Argv: []string{"ls", "-la", h.Files.Path(raftDir)}, Stdout: h.Stderr, Stderr: h.Stderr})
			n.Die(`%s holds a store already. If it is the damaged one this restore
       replaces, run again with --move-aside-damaged-store.`, raftDir)
		}
	}

	n.Say("=== restore OpenBao (%s) ===", n.Name)

	n.Say("[1/5] Pausing the timers")
	if n.PauseNodeTimers() == "" {
		n.Say("  none was enabled")
	}

	n.Say("[2/5] Stopping the apps and OpenBao")
	if !n.StopApps() {
		n.Say("  no app container was running")
	}
	if n.ContainerRunning(node.BaoContainer) {
		n.Say("  stopping %s", node.BaoContainer)
		if !h.Exec(sys.Cmd{Argv: []string{"docker", "stop", node.BaoContainer}, Stderr: h.Stderr}).OK() {
			n.Die("could not stop %s", node.BaoContainer)
		}
	}
	if damagedStore {
		damagedDir := raftDir + ".damaged-" + stamp(h)
		n.MoveBaoStoreAside(damagedDir)
		n.Say("  moved the damaged store to %s", damagedDir)
	}
	if !h.Files.IsDir(raftDir) {
		if err := h.Files.InstallDir(raftDir, 0o700); err != nil {
			h.Warn("install: cannot create directory '%s': %v", raftDir, err)
			h.Exit(1)
		}
	}

	if !h.Files.Exists(node.SealTokenFile) {
		// A missing address is reported and the line printed without it, as
		// a failed $(...) inside echo's arguments left it.
		var central string
		sys.Catch(func() { central = n.CentralSealAddr() })
		n.Say("[3/5] Claiming a seal token from %s", central)
		n.Say("")
		n.Say("  Central runs 'make mint-appliance-credentials' in infra-central with")
		n.Say("  MINT_ARGS=--reissue-unseal-token and hands back a wrapping token. Paste it")
		n.Say("  here; it is not echoed. Exchanging it spends it, and what comes back is")
		n.Say("  stored 0400 root.")
		n.ClaimSealToken()
	} else {
		n.Say("[3/5] Seal token already present")
	}

	n.Say("[4/5] Restoring %s", snapshotName)
	n.StartOpenbao()
	if n.BaoIsInitialised("") {
		n.Die("%s reports an initialised store on the empty %s", node.BaoContainer, raftDir)
	}

	// From the init inside RestoreBaoSnapshot until the snapshot's store
	// answers, the raft directory holds either a throwaway store whose root
	// token nobody has or a restored store that has not unsealed. Neither is
	// worth keeping, and a re-run refuses a directory that is not empty, so a
	// failure in between empties it again. It was empty when this run
	// started.
	if code := sys.Catch(func() { n.RestoreBaoSnapshot(node.BaoContainer, snapshotName) }); code != 0 {
		h.Cmd("docker", "stop", node.BaoContainer)
		emptyDir(h, raftDir)
		h.Warn("  emptied %s again, so a re-run starts from the same state", raftDir)
		h.Exit(code)
	}
	h.Files.Remove(snapshot)
	n.Say("  restored and unsealed; %s deleted", snapshotName)

	n.Say("[5/5] Checking the host token")
	if !h.Files.Exists(node.BaoTokenFile) {
		n.Say("  no host token on disk; provision-platform.sh mints one")
	} else {
		token, _ := h.Files.ReadString(node.BaoTokenFile)
		switch n.BaoRejectsToken(node.BaoContainer, token) {
		case 0:
			// Rejected because it lapsed during the outage, or because a
			// store newer than the snapshot minted it.
			rejected := node.BaoTokenFile + ".rejected-" + stamp(h)
			if err := h.Files.Rename(node.BaoTokenFile, rejected); err != nil {
				h.Warn("mv: cannot move '%s' to '%s': %v", node.BaoTokenFile, rejected, err)
				h.Exit(1)
			}
			n.Say("  the restored store rejects the host token on disk; moved it to %s,", rejected)
			n.Say("  and provision-platform.sh mints a new one")
		case 1:
			n.Say("  the restored store accepts the host token on disk")
		default:
			n.Die(`could not ask the restored store about the host token on disk. The store
       is restored and unsealed; check 'docker logs %s', then
       run provision-platform.sh. If the token turns out to be rejected, move
       %s aside first so it mints a new one.`, node.BaoContainer, node.BaoTokenFile)
		}
	}

	n.Say("")
	n.Say("=== OpenBao restored ===")
	n.Say("Next: provision-platform.sh. It asks for the root token from 1Password, and")
	n.Say("enables the snapshot timer. filone-reconcile.timer and")
	n.Say("filone-seal-token-renew.timer stay disabled until the node checks out.")
}

// stamp is `date -u +%Y%m%dT%H%M%SZ`.
func stamp(h *sys.Host) string { return h.Now().UTC().Format("20060102T150405Z") }

// realpath is `realpath -e`: the path with every symlink resolved, which
// must exist, as the node names it.
func realpath(h *sys.Host, p string) (string, bool) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	if h.Files.Root != "" && !strings.HasPrefix(abs, h.Files.Root+"/") {
		abs = h.Files.Path(abs)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	if _, err := os.Stat(real); err != nil {
		return "", false
	}
	if h.Files.Root != "" {
		root, err := filepath.EvalSymlinks(h.Files.Root)
		if err != nil {
			return "", false
		}
		if !strings.HasPrefix(real, root+"/") {
			return "", false
		}
		real = strings.TrimPrefix(real, root)
	}
	return real, true
}

// parent is dirname(1) of an absolute path.
func parent(p string) string {
	i := strings.LastIndex(p, "/")
	if i <= 0 {
		return "/"
	}
	return p[:i]
}

// notEmpty is `find dir -mindepth 1 -print -quit` printing anything.
func notEmpty(h *sys.Host, dir string) bool {
	names, _ := h.Files.ReadDir(dir)
	return len(names) > 0
}

// emptyDir is `find dir -mindepth 1 -delete`.
func emptyDir(h *sys.Host, dir string) {
	names, _ := h.Files.ReadDir(dir)
	for _, name := range names {
		if err := h.Files.RemoveAll(dir + "/" + name); err != nil {
			h.Warn("find: cannot delete '%s': %v", dir+"/"+name, err)
		}
	}
}
