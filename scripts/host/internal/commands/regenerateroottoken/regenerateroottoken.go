// Package regenerateroottoken is the port of regenerate-root-token.sh:
// generate a new root token for this node's OpenBao from its recovery key,
// when no valid root token exists.
package regenerateroottoken

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"
	"unsafe"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "regenerate-root-token"

// Main runs regenerate-root-token.
//
// OpenBao 2.6 serves root generation only to an authenticated caller, so this
// runs as the host token, whose filone-host policy allows the attempt. Only
// the recovery key completes it. It refuses to run while an attempt it did not
// start is in progress: whoever started that attempt chose its one-time
// password, and a recovery key given to it would hand them the new root
// token. It prints the new root token once.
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

	if !n.BaoIsUnsealed() {
		n.Die("OpenBao is sealed; root generation needs it unsealed")
	}
	if !h.Files.Exists(node.BaoTokenFile) {
		n.Die("no host token at %s", node.BaoTokenFile)
	}

	token, err := h.Files.ReadString(node.BaoTokenFile)
	if err != nil {
		h.Warn("cat: %s: %v", node.BaoTokenFile, err)
		h.Exit(1)
	}
	h.Env.Set("BAO_TOKEN", token)

	// gen is `bao_in <container> operator generate-root args...`, its stderr
	// passed through.
	gen := func(stdin []byte, stdout io.Writer, args ...string) sys.Result {
		argv := append([]string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN",
			node.BaoContainer, "bao", "operator", "generate-root"}, args...)
		return h.Exec(sys.Cmd{Argv: argv, Stdin: stdin, Stdout: stdout, Stderr: h.Stderr})
	}

	n.Say("=== regenerate root token (%s) ===", n.Name)
	n.Say("")

	r := gen(nil, nil, "-status", "-format=json")
	if !r.OK() {
		n.Die(`could not read the root generation status. A host
     token minted before its policy allowed root generation is refused; only
     provision-host-token.sh, which takes a root token, grants it.`)
	}
	status, _ := baoAnswer(h, r.Stdout)
	if status["started"] != false {
		n.Die(`a root generation attempt is already in
     progress, and this script did not start it. Do not give it the recovery key.
     Find out who started it before cancelling it with
     'bao operator generate-root -cancel'.`)
	}

	r = gen(nil, nil, "-generate-otp")
	if !r.OK() {
		h.Exit(r.Code)
	}
	otp := r.Out()

	// Cancel this run's own attempt unless it completes, so a wrong key or an
	// interrupted run leaves nothing in progress. Set before -init, which may
	// start the attempt even when its output never arrives.
	completed := false
	cancel := func() {
		if !completed {
			h.Exec(sys.Cmd{Argv: []string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN",
				node.BaoContainer, "bao", "operator", "generate-root", "-cancel"}})
		}
	}
	defer cancel()
	stop := onSignal(h, cancel)
	defer stop()

	r = gen(nil, nil, "-init", "-otp="+otp, "-format=json")
	attempt, code := baoAnswer(h, r.Stdout)
	if code := pipeStatus(r.Code, code); code != 0 {
		h.Exit(code)
	}
	nonce, _ := attempt["nonce"].(string)
	if nonce == "" {
		n.Die("OpenBao started no attempt")
	}

	n.Say("  Paste this node's recovery key. It is not echoed here.")
	recoveryKey, ok := n.ReadSecret("recovery key: ")
	if !ok {
		h.Exit(1)
	}
	n.Say("")
	if recoveryKey == "" {
		n.Die("no recovery key given")
	}

	// The key reaches OpenBao on stdin and is never an argument of any
	// process.
	r = gen([]byte(recoveryKey), nil, "-nonce="+nonce, "-format=json", "-")
	recoveryKey = ""
	progress, code := baoAnswer(h, r.Stdout)
	if code := pipeStatus(r.Code, code); code != 0 {
		h.Exit(code)
	}
	encoded, _ := progress["encoded_token"].(string)
	if encoded == "" {
		n.Die("OpenBao returned no token; check that the key is this node's recovery key")
	}
	completed = true
	n.MarkOpenbaoWritten()

	n.Say("")
	n.Say("  New root token, shown once:")
	n.Say("")
	if r := gen([]byte(encoded), h.Stdout, "-decode=-", "-otp="+otp); !r.OK() {
		h.Exit(r.Code)
	}
	n.Say("")
	n.Say("")
	n.Say("  Store it in 1Password, replacing the lost one, and at central with the")
	n.Say("  unchanged recovery key: 'make store-appliance-root-credentials' in")
	n.Say("  infra-central. Then clear this terminal's scrollback.")
	n.Say("")
	n.RequestOpenbaoSnapshot()
}

// pipeStatus is the status of a bao call and the read of its answer: the
// read's when it failed, else the call's.
func pipeStatus(first, last int) int {
	if last != 0 {
		return last
	}
	return first
}

// baoAnswer decodes the JSON object bao printed. Empty output is an object
// with no fields. On anything else it says why on stderr and returns the
// status the run exits with: 2 for output that is not JSON, 5 for JSON that
// is not an object.
func baoAnswer(h *sys.Host, out []byte) (map[string]any, int) {
	var answer map[string]any
	if len(bytes.TrimSpace(out)) == 0 {
		return answer, 0
	}
	if err := json.Unmarshal(out, &answer); err != nil {
		var notObject *json.UnmarshalTypeError
		if errors.As(err, &notObject) {
			h.Warn("OpenBao's answer is not a JSON object")
			return nil, 5
		}
		h.Warn("OpenBao's answer is not JSON: %v", err)
		return nil, 2
	}
	return answer, 0
}

// onSignal is `trap 'exit 130' INT TERM HUP` with the EXIT trap's cleanup:
// on any of them it gives a terminal its echo back, as read -s does when it is
// interrupted, runs cleanup and exits 130. The returned function stops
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
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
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
