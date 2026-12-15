// Package regenerateroottoken is the port of regenerate-root-token.sh:
// generate a new root token for this node's OpenBao from its recovery key,
// when no valid root token exists.
package regenerateroottoken

import (
	"bytes"
	"encoding/json"
	"fmt"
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
	started, _ := jqRaw(h, sys.TrimNewlines(string(r.Stdout)), "started", false)
	if started != "false" {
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
	nonce, jqCode := jqRaw(h, string(r.Stdout), "nonce", false)
	if code := pipeStatus(r.Code, jqCode); code != 0 {
		h.Exit(code)
	}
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
	encoded, jqCode := jqRaw(h, string(r.Stdout), "encoded_token", true)
	if code := pipeStatus(r.Code, jqCode); code != 0 {
		h.Exit(code)
	}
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

// pipeStatus is a two-command pipeline's status under pipefail: the last
// command's that failed.
func pipeStatus(first, last int) int {
	if last != 0 {
		return last
	}
	return first
}

// jqRaw is `jq -r .<field>`, or with orEmpty `jq -r '.<field> // empty'`, on
// input: each JSON value's field on a line of its own, and jq's status: 0, 2
// when the input is not JSON, 5 when a value cannot be indexed. Errors go to
// stderr as jq writes them.
func jqRaw(h *sys.Host, input, field string, orEmpty bool) (string, int) {
	dec := json.NewDecoder(strings.NewReader(input))
	dec.UseNumber()
	var out []string
	for {
		var v any
		err := dec.Decode(&v)
		if err == io.EOF {
			break
		}
		if err != nil {
			fmt.Fprintf(h.Stderr, "jq: error (at <stdin>:%d): Cannot parse the input as JSON: %v\n", strings.Count(input, "\n"), err)
			return sys.TrimNewlines(strings.Join(out, "\n")), 2
		}
		var x any
		switch obj := v.(type) {
		case map[string]any:
			x = obj[field]
		case nil:
		default:
			fmt.Fprintf(h.Stderr, "jq: error (at <stdin>:%d): Cannot index %s with \"%s\"\n", strings.Count(input, "\n"), jqType(v), field)
			return sys.TrimNewlines(strings.Join(out, "\n")), 5
		}
		if orEmpty && (x == nil || x == false) {
			continue
		}
		out = append(out, jqString(x))
	}
	return sys.TrimNewlines(strings.Join(out, "\n")), 0
}

func jqType(v any) string {
	switch v.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case json.Number:
		return "number"
	case []any:
		return "array"
	}
	return "object"
}

// jqString is a value as jq -r prints it: a string raw, anything else as
// compact JSON.
func jqString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case json.Number:
		return x.String()
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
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
