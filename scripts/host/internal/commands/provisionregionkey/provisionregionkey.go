// Package provisionregionkey is the port of provision-regionkey.sh: give this
// node the region key Ingot wraps every object's content-encryption key under,
// and the token it reads that key with.
package provisionregionkey

import (
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "provision-regionkey"

// Main runs provision-regionkey, by an operator, before the apps deploy that
// first names the key: Ingot refuses to start without a region key provider,
// and with a wrong one it starts, answers /health and fails on the first
// object write. It needs the root token, because enabling a secrets engine
// and writing a policy are both outside what the host token is granted.
//
// Safe to re-run. The transit mount, the key and the policy are created only
// if absent; the token is minted every time, because this is also the
// rotation path and a re-run after a revocation has to replace the dead one.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	n.Init()

	if !n.BaoIsUnsealed() {
		n.Die("OpenBao is sealed; run provision-platform.sh first")
	}

	n.Say("=== provision region key (%s) ===", n.Name)
	n.Say("  key: %s in the transit engine of this node's OpenBao", n.RegionKeyName)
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

	n.ProvisionRegionkey()
	h.Env.Unset("BAO_TOKEN")

	// A new region key goes off the host straight away: Postgres backups hold
	// CEKs wrapped under it, and they cannot be read without it.
	n.RequestOpenbaoSnapshot()

	n.Say("")
	n.Say("=== region key provisioned ===")
	n.Say("Next: deploy-platform.sh, which starts OpenBao's unix listener, then")
	n.Say("deploy-apps.sh, which renders the token into Ingot's config.")
}
