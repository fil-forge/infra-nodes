// Package renewsealtoken is the port of renew-seal-token.sh: renew the token
// this node's OpenBao unseals with.
package renewsealtoken

import (
	"encoding/json"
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

// leaseDuration is the renewal response's auth.lease_duration, or "unknown"
// when the body is not JSON or holds no number there.
func leaseDuration(body string) string {
	var renewal struct {
		Auth *struct {
			LeaseDuration *json.Number `json:"lease_duration"`
		} `json:"auth"`
	}
	if json.Unmarshal([]byte(body), &renewal) != nil || renewal.Auth == nil || renewal.Auth.LeaseDuration == nil {
		return "unknown"
	}
	return renewal.Auth.LeaseDuration.String()
}
