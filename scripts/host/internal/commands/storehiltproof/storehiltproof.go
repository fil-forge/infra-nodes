// Package storehiltproof is the port of store-hilt-proof.sh: store hilt's
// delegation to this node's Ingot, the one piece of onboarding only Forge
// Central can produce.
//
// Central signs it during `make onboard-appliance` and hands it back to the
// node operator. Without it deploy-apps refuses to start Ingot, because an
// Ingot with no proof gets a 401 on every /s3/* invocation it makes and says
// nothing useful about why.
//
// Usage:
//
//	store-hilt-proof <file>   (- for stdin)
package storehiltproof

import (
	"io"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "store-hilt-proof"

// Main runs store-hilt-proof.
func Main(h *sys.Host, args []string) {
	source := ""
	if len(args) > 0 {
		source = args[0]
	}
	if source == "" {
		// bash's ${1:?...}, which names the script and the line.
		h.Warn("store-hilt-proof.sh: line 17: 1: usage: store-hilt-proof.sh <file>   (- for stdin)")
		h.Exit(1)
	}

	n := node.New(h)
	n.Init()

	if !n.BaoIsUnsealed() {
		n.Die("OpenBao is sealed; run provision-platform.sh first")
	}

	var data []byte
	if source == "-" {
		// Reading a pasted blob looks like a hang otherwise: no prompt, and
		// nothing happens until the stream closes.
		if isTerminal(h.Stdin) {
			h.Warn("Paste the delegation, press Enter, then Ctrl-D to close the input.")
		}
		var err error
		if data, err = io.ReadAll(h.Stdin); err != nil {
			h.Warn("cat: -: %v", err)
			h.Exit(1)
		}
	} else {
		if !h.Files.Exists(source) {
			n.Die("cannot read %s", source)
		}
		var err error
		if data, err = h.Files.Read(source); err != nil {
			h.Warn("cat: %s: %s", source, errText(err))
			h.Exit(1)
		}
	}

	// A delegation is a single base64 token. Anything with whitespace in it
	// is a transcription accident, and OpenBao would store it without
	// complaint.
	proof := stripSpace(string(data))
	if proof == "" {
		n.Die("%s holds no delegation", source)
	}

	h.Say("=== store hilt proof (%s) ===", n.Name)
	// The delegation is addressed to the did:web, so print that one first.
	// Nothing here checks it against the pasted proof yet, so a delegation
	// issued to the wrong audience is caught only when Ingot's first /s3/*
	// call is refused. `ucantool view -i <n> -j` does decode one entry of the
	// container into fields, so the check is possible; it needs an index per
	// entry and a jq path through the spec version, which is the ergonomics
	// ucantool is being asked to fix.
	//
	// The key is a command substitution inside echo's arguments: a bao_get
	// that dies there says so and leaves the key blank, and the run goes on.
	key := ""
	sys.Catch(func() { key = n.BaoGet("ingot", "did") })
	h.Say("  Ingot: %s (key: %s)", n.Getenv("INGOT_DID"), key)

	// patch, so the Ingot's own key and DID at this path survive. The value
	// goes in over stdin: on the command line it would be in the container's
	// argv.
	argv := []string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN",
		node.BaoContainer, "bao", "kv", "patch", "-mount=" + node.BaoMount, "ingot", "hilt_proof=-"}
	token := n.BaoToken()
	r := h.Exec(sys.Cmd{Argv: argv, Env: h.Env.With("BAO_TOKEN=" + token), Stdin: []byte(proof + "\n"), Stderr: h.Stderr})
	if !r.OK() {
		n.Die("could not write %s/ingot#hilt_proof", node.BaoMount)
	}
	n.MarkOpenbaoWritten()
	n.RequestOpenbaoSnapshot()

	h.Say("  stored. Next: scripts/host/provision-apps.sh")
}

// stripSpace is tr -d '[:space:]' on the bytes $(cat) kept: space, tab,
// newline, vertical tab, form feed and carriage return removed, and the NUL
// bytes a command substitution drops.
func stripSpace(s string) string {
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\n', '\v', '\f', '\r', 0:
			continue
		}
		b = append(b, s[i])
	}
	return string(b)
}

// isTerminal is [ -t 0 ].
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// errText is the strerror text cat prints for err.
func errText(err error) string {
	var pe *os.PathError
	if e, ok := err.(*os.PathError); ok {
		pe = e
	}
	if pe != nil {
		if errno, ok := pe.Err.(syscall.Errno); ok {
			s := errno.Error()
			return strings.ToUpper(s[:1]) + s[1:]
		}
	}
	return err.Error()
}
