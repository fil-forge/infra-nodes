// Package verifyopenbaosnapshot is the port of verify-openbao-snapshot.sh:
// check that an OpenBao snapshot restores, unseals and holds this node's
// identities, without touching the node's own OpenBao.
package verifyopenbaosnapshot

import (
	"crypto/rand"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"unsafe"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "verify-openbao-snapshot"

// VerifyContainer is the throwaway OpenBao the snapshot is restored into.
const VerifyContainer = "filone-openbao-verify"

// Main runs verify-openbao-snapshot.
//
// It restores the snapshot into a throwaway OpenBao container started from the
// node's pinned image with the node's own bao.hcl and seal token, whose
// storage is a scratch directory on the /run tmpfs and which publishes no
// ports. It unseals through central exactly as the node's OpenBao would after
// a restore, so a snapshot that passes here restores on the node. Then it
// compares each Piri's and Ingot's DID in the snapshot with the one the node's
// OpenBao holds, under the root token that was valid when the snapshot was
// taken.
//
// It runs while the node keeps serving: it never stops a container, touches
// the live store or the timers, or uploads anything. The throwaway container,
// its scratch directory and the copy of the seal token are removed on exit,
// whether the check passed, failed or was interrupted.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	arg := ""
	if len(args) > 0 {
		arg = args[0]
	}
	switch arg {
	case "":
		n.Die("usage: verify-openbao-snapshot.sh <snapshot file>")
	case "-h", "--help":
		io.WriteString(h.Stdout, usage)
		h.Exit(0)
	}
	snapshot := arg

	n.Init()
	h.Env.Unset("BAO_TOKEN")

	if !h.Files.NonEmpty(snapshot) {
		n.Die("%s is missing or empty", snapshot)
	}
	if !h.Files.Exists(node.SealTokenFile) {
		n.Die("no seal token at %s", node.SealTokenFile)
	}
	if !n.BaoIsUnsealed() {
		n.Die("the node's OpenBao is sealed, and this check compares the snapshot against it")
	}

	versions := n.NodeDir + "/platform/versions.env"
	data, err := h.Files.Read(versions)
	if err != nil {
		h.Warn("sed: can't read %s: No such file or directory", versions)
		h.Exit(2)
	}
	var images []string
	for _, line := range sys.Lines(string(data)) {
		if image, ok := strings.CutPrefix(line, "OPENBAO_IMAGE="); ok {
			images = append(images, image)
		}
	}
	image := sys.TrimNewlines(strings.Join(images, "\n"))
	if image == "" {
		n.Die("no OPENBAO_IMAGE in %s", versions)
	}

	if n.ContainerExists(VerifyContainer) == 0 {
		n.Die(`%s already exists. Another check is running, or one was killed
       before it could clean up; 'docker rm -f %s' removes it.`, VerifyContainer, VerifyContainer)
	}

	// Not under the socket directory: the throwaway server puts its unix
	// listener at /openbao/logs/api.sock, and that directory holds the node's
	// own.
	scratch := mkdtemp(h, "/run/fil-one/openbao-verify.")
	cleanup := func() {
		h.Cmd("docker", "rm", "-f", VerifyContainer)
		h.Files.RemoveAll(scratch)
	}
	defer cleanup()
	stop := onSignal(h, cleanup)
	defer stop()

	for _, d := range []string{scratch + "/file", scratch + "/logs"} {
		if err := h.Files.MkdirAll(d, 0o755); err != nil {
			h.Warn("mkdir: cannot create directory '%s': %v", d, err)
			h.Exit(1)
		}
	}
	copyFile(h, snapshot, scratch+"/logs/verify.snap")

	// Through an env file rather than `-e`, which would put the seal token in
	// docker's argv.
	seal, _ := h.Files.ReadString(node.SealTokenFile)
	if err := h.Files.WriteAtomic(scratch+"/seal.env", []byte("VAULT_TRANSIT_SEAL_TOKEN="+seal+"\n"), 0o400); err != nil {
		h.Warn("install: cannot create regular file '%s': %v", scratch+"/seal.env", err)
		h.Exit(1)
	}

	n.Say("=== verify OpenBao snapshot (%s) ===", n.Name)
	n.Say("[1/3] Starting %s from %s", VerifyContainer, image)
	// The same bao.hcl as the node's OpenBao. Its raft node_id has to match
	// the one recorded in the snapshot, and its seal stanza names the transit
	// key that unwraps the snapshot's root key. Run as root, as compose.yml
	// runs the node's.
	run := h.Exec(sys.Cmd{Argv: []string{"docker", "run", "-d", "--name", VerifyContainer,
		"--user", "0:0",
		"--env-file", h.Files.Path(scratch + "/seal.env"),
		"--volume", h.Files.Path(n.NodeDir+"/platform/config/openbao/bao.hcl") + ":/etc/openbao/bao.hcl:ro",
		"--volume", h.Files.Path(scratch+"/file") + ":/openbao/file",
		"--volume", h.Files.Path(scratch+"/logs") + ":/openbao/logs",
		"--memory", "512m", "--cpus", "1",
		image, "server", "-config=/etc/openbao/bao.hcl"}, Stderr: h.Stderr})
	if !run.OK() {
		n.Die("could not start %s", VerifyContainer)
	}
	n.WaitForBao(VerifyContainer)
	if n.BaoIsInitialised(VerifyContainer) {
		n.Die("%s came up initialised on an empty scratch directory", VerifyContainer)
	}

	n.Say("[2/3] Restoring %s", snapshot)
	n.RestoreBaoSnapshot(VerifyContainer, "verify.snap")
	n.Say("  restored and unsealed")

	n.Say("[3/3] Comparing identities with the node's OpenBao")
	n.Say("  paste the root token from 1Password (not echoed):")
	rootToken, ok := n.ReadSecret("root token: ")
	if !ok {
		h.Exit(1)
	}
	n.Say("")
	if rootToken == "" {
		n.Die("no root token given")
	}
	switch n.BaoRejectsToken(VerifyContainer, rootToken) {
	case 1:
	case 0:
		n.Die(`the restored store rejects that root token. It takes the root token that
       was valid when the snapshot was taken. A snapshot older than a rotation of
       the root token takes the earlier one, which 1Password keeps in an item of
       its own; docs/runbook/replace-openbao-root-token.md says which.`)
	default:
		n.Die(`could not ask the restored store about the root token; 'docker logs %s'
       may say why, until this script exits and removes it.`, VerifyContainer)
	}

	mismatches, missing := 0, 0
	// A failed piri_services in the for list left the loop with ingot alone.
	var piris []string
	sys.Catch(func() { piris = n.PiriServices() })
	for _, name := range append(piris, "ingot") {
		if !n.BaoHas(name, "did") {
			n.Say("  %s: the node's OpenBao holds no DID for it; skipped", name)
			continue
		}
		liveDID := n.BaoGet(name, "did")

		r := n.BaoIn(VerifyContainer, rootToken, nil, "kv", "get", "-mount="+node.BaoMount, "-field=did", name)
		if !r.OK() {
			n.Say("  %s: MISSING from the snapshot. A restore would lose this identity.", name)
			missing++
			continue
		}
		snapshotDID := r.Out()

		if snapshotDID == liveDID {
			n.Say("  %s: %s", name, liveDID)
		} else {
			n.Say("  %s: MISMATCH. The node holds %s, the snapshot %s", name, liveDID, snapshotDID)
			mismatches++
		}
	}
	rootToken = ""

	if mismatches != 0 {
		n.Die("%d identities in the snapshot differ from the node's", mismatches)
	}
	if missing != 0 {
		n.Die("the snapshot restores and unseals, but lacks %d of the node's identities", missing)
	}
	n.Say("=== the snapshot restores, unseals and holds the node's identities ===")
}

// mkdtemp is `mktemp -d <prefix>XXXXXX`: a new directory, mode 0700, under a
// directory only root writes to.
func mkdtemp(h *sys.Host, prefix string) string {
	const letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	for {
		b := make([]byte, 6)
		rand.Read(b)
		for i := range b {
			b[i] = letters[int(b[i])%len(letters)]
		}
		dir := prefix + string(b)
		if h.Files.Exists(dir) {
			continue
		}
		if err := h.Files.InstallDir(dir, 0o700); err != nil {
			h.Warn("mktemp: failed to create directory via template '%sXXXXXX': %v", prefix, err)
			h.Exit(1)
		}
		return dir
	}
}

// copyFile is cp: dst gets src's content at src's mode under umask 022.
func copyFile(h *sys.Host, src, dst string) {
	fi, err := h.Files.Stat(src)
	var data []byte
	if err == nil {
		data, err = h.Files.Read(src)
	}
	if err == nil {
		err = h.Files.WriteAtomic(dst, data, fi.Mode().Perm()&^0o022)
	}
	if err != nil {
		h.Warn("cp: cannot copy '%s' to '%s': %v", src, dst, err)
		h.Exit(1)
	}
}

// onSignal is `trap 'exit 130' INT TERM` with the EXIT trap's cleanup: on
// either signal it runs cleanup, gives a terminal its echo back, as read -s
// does when it is interrupted, and exits 130. The returned function stops
// watching.
func onSignal(h *sys.Host, cleanup func()) func() {
	var restore func()
	if f, ok := h.Stdin.(*os.File); ok {
		var t syscall.Termios
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t))); errno == 0 {
			restore = func() {
				syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCSETS, uintptr(unsafe.Pointer(&t)))
			}
		}
	}
	ch := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case <-ch:
			if restore != nil {
				restore()
			}
			cleanup()
			os.Exit(130)
		case <-done:
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}
