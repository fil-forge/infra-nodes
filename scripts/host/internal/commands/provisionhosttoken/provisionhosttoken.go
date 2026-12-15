// Package provisionhosttoken is the port of provision-host-token.sh: give
// this node a new host token, the OpenBao token every deploy, reconcile pass
// and snapshot runs as, under the filone-host policy.
package provisionhosttoken

import (
	"io"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "provision-host-token"

// Main runs provision-host-token, by hand, on a node that holds a token from
// before the policy covered snapshots, to rotate the token, or after a restore
// from a snapshot older than the token's 72-hour period. It needs the root
// token, because writing a policy and minting an orphan token are both outside
// what the host token is granted. Safe to re-run: the new token replaces the
// old one in /etc/fil-one/bao-token before the old one is revoked.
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
		n.Die("OpenBao is sealed; run provision-platform.sh first")
	}

	n.Say("=== provision host token (%s) ===", n.Name)
	n.Say("")
	n.Say("  Paste this node's root token from 1Password. It is not echoed here.")
	rootToken, ok := n.ReadSecret("root token: ")
	if !ok {
		h.Exit(1)
	}
	n.Say("")
	if rootToken == "" {
		n.Die("no root token given")
	}

	h.Env.Set("BAO_TOKEN", rootToken)
	rootToken = ""

	n.TakeDeployLock()
	n.ProvisionHostToken()
	h.Env.Unset("BAO_TOKEN")

	// Back under the new host token, which is what renews and what the
	// snapshot job reads with. The renewal proves the file holds a token
	// OpenBao accepts.
	n.RenewBaoToken()
	n.RequestOpenbaoSnapshot()

	n.Say("")
	n.Say("=== host token provisioned ===")
}
