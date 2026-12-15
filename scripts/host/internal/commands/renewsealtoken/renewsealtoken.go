// Package renewsealtoken is the port of renew-seal-token.sh: renew the token
// this node's OpenBao unseals with.
package renewsealtoken

import (
	"encoding/json"
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "renew-seal-token"

// Main runs renew-seal-token, daily from filone-seal-token-renew.timer.
//
// OpenBao renews this token itself while it is running, through the lifetime
// watcher on its transit seal, so this covers the window where the box is up
// and that watcher is not: a container stopped for debugging, or one
// crash-looping after a bad deploy, for longer than the token's period. Let
// the period lapse and the node cannot unseal, which needs an operator and a
// new token from central.
//
// Renewing needs no local OpenBao: the token is central's, so this is one
// HTTPS call from the host to central. The daily run also finds a revoked
// token on the day it is revoked, rather than at the next restart, when the
// node would already be unable to unseal.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	n.Init()

	if !h.Files.Exists(node.SealTokenFile) {
		n.Die("no seal token at %s", node.SealTokenFile)
	}

	centralAddr := n.CentralSealAddr()

	// curl puts --header values in its own argv, where anything on the host
	// that can read /proc can take the token while the request is in flight,
	// so the header goes in on stdin.
	seal, err := h.Files.ReadString(node.SealTokenFile)
	if err != nil {
		h.Warn("cat: %s: %v", node.SealTokenFile, err)
	}
	r := h.Exec(sys.Cmd{
		Argv: []string{"curl", "-sS", "--max-time", "30", "-w", `\n%{http_code}`, "--header", "@-",
			"--request", "POST", centralAddr + "/v1/auth/token/renew-self"},
		Stdin:  []byte("X-Vault-Token: " + seal + "\n"),
		Stderr: h.Stderr,
	})
	if !r.OK() {
		h.Exit(r.Code)
	}
	response := r.Out()

	status, body := "", ""
	if response != "" {
		lines := strings.Split(response, "\n")
		status = lines[len(lines)-1]
		body = strings.Join(lines[:len(lines)-1], "\n")
	}

	switch status {
	case "200":
		n.Say("seal token renewed at %s, %ss remaining", centralAddr, leaseDuration(body))
	case "403":
		// The kill lever, seen from this end. A revoked token is a deliberate
		// act at central, and the node keeps running until something
		// restarts OpenBao.
		n.Die(`central refused to renew the seal token (403). It has been revoked or has expired.
       This node cannot unseal after its next restart until an operator mints a new token.`)
	default:
		n.Die("renewing the seal token failed with HTTP %s: %s", status, body)
	}
}

// leaseDuration is what
//
//	python3 -c 'import json,sys; print(json.load(sys.stdin)["auth"]["lease_duration"])' 2>/dev/null || echo unknown
//
// printed: the value as Python's str gives it, or "unknown" when the body is
// not JSON or holds no auth.lease_duration.
func leaseDuration(body string) string {
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return "unknown"
	}
	// json.load refuses anything but whitespace after the document.
	if rest := strings.TrimLeft(body[dec.InputOffset():], " \t\n\r"); rest != "" {
		return "unknown"
	}
	top, ok := doc.(map[string]any)
	if !ok {
		return "unknown"
	}
	auth, ok := top["auth"].(map[string]any)
	if !ok {
		return "unknown"
	}
	v, ok := auth["lease_duration"]
	if !ok {
		return "unknown"
	}
	s, ok := pyStr(v)
	if !ok {
		return "unknown"
	}
	return sys.TrimNewlines(s)
}

// pyStr is Python's str() of a decoded JSON scalar. ok is false for an object
// or array, whose repr this does not reproduce.
func pyStr(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "None", true
	case bool:
		if x {
			return "True", true
		}
		return "False", true
	case string:
		return x, true
	case json.Number:
		lit := x.String()
		if !strings.ContainsAny(lit, ".eE") {
			i, ok := new(big.Int).SetString(lit, 10)
			if !ok {
				return "", false
			}
			return i.String(), true
		}
		f, err := strconv.ParseFloat(lit, 64)
		if err != nil && !math.IsInf(f, 0) {
			return "", false
		}
		return pyFloatRepr(f), true
	}
	return "", false
}

// pyFloatRepr is Python's repr of a float: the shortest round-tripping
// digits, in exponent form below 1e-4 and from 1e16 up.
func pyFloatRepr(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "nan"
	}
	abs := math.Abs(f)
	if abs != 0 && (abs < 1e-4 || abs >= 1e16) {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		mant, exp, _ := strings.Cut(s, "e")
		sign := exp[0]
		digits := strings.TrimLeft(exp[1:], "0")
		if len(digits) < 2 {
			digits = strings.Repeat("0", 2-len(digits)) + digits
		}
		return mant + "e" + string(sign) + digits
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}
