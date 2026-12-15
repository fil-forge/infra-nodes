// Package onboardingrequest is the port of onboarding-request.sh: print what
// Forge Central needs to register this node.
//
// Onboarding is a conversation between two sides with no shared credentials.
// The node operator has root here and nothing at central; central holds the
// delegator, sprue and hilt and cannot read this node's keys. This command
// collects the node's half of it. Central runs `make onboard-appliance` with
// what it prints and returns hilt's delegation to this node's Ingot, which
// store-hilt-proof installs.
//
// The Ingot identity is not sent, only shown. Central derives the same did:web
// from the stage's domain, so there is nothing to mistype, and the DID
// document this node serves publishes whichever key it currently holds. It is
// printed because it is the one string both sides have to agree on, and a
// mismatch is invisible until Ingot's first S3 call is refused.
// infra-central's docs/appliance-onboarding.md is where that is decided.
//
// Runs after keygen, which creates the identities printed here, and before
// provision-apps: each Piri's first `piri init` asks the delegator for
// approval and gets a 403 for a DID that is not on its allow list.
package onboardingrequest

import (
	"fmt"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "onboarding-request"

// Main runs onboarding-request.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	n.Init()

	if !n.BaoIsUnsealed() {
		n.Die("OpenBao is sealed; run provision-platform.sh first")
	}

	piris := n.PiriServices()

	// Checked here rather than left to the BaoGet calls below, which in the
	// shell version sat inside the command substitutions of a heredoc, where
	// a die killed only that subshell and the value came out blank.
	for _, service := range piris {
		if !n.BaoHas(service, "did") {
			n.Die("no %s DID in OpenBao; run keygen.sh", service)
		}
		if !n.BaoHas(service, "sprue_proof") {
			n.Die("no %s delegation in OpenBao; run keygen.sh", service)
		}
		if !n.BaoHas(service, "owner_wallet_address") {
			n.Die("no %s owner wallet address in OpenBao; run keygen.sh", service)
		}
		n.PiriDID(service)
	}

	out := func(format string, args ...any) { fmt.Fprintf(h.Stdout, format, args...) }

	out(`=== onboarding request (%s) ===

Send this to Forge Central. Whoever runs infra-central turns it into one
onboarding run per Piri:

`, n.Name)

	for _, service := range piris {
		out(`  make onboard-appliance STAGE=%s REGION=%s \
    PIRI_DID=%s \
    PIRI_URL=%s \
    PIRI_PROOF=%s-proof.txt \
    ONBOARD_ARGS="--proof-out ingot-proof.txt"

`, n.Getenv("STAGE"), n.Getenv("REGION_LABEL"), subst(func() string { return n.PiriDID(service) }),
			subst(func() string { return n.PiriPublicURL(service) }), service)
	}

	out(`Each <service>-proof.txt is that Piri's delegation below, one line, no trailing
newline. It is not a secret: a delegation names its audience, and using one
means holding that Piri's key.

Central derives this node's Ingot identity rather than taking it as an argument.
It should come out as the DID this node is configured with:

  %s

`, n.Getenv("INGOT_DID"))

	for _, service := range piris {
		out("%s-proof.txt:\n", service)
		out("%s", n.BaoGet(service, "sprue_proof"))
		out("\n\n")
	}

	out(`While central works on that, fund each Piri's owner wallet:

`)
	for _, service := range piris {
		out("  %s: %s\n", service, subst(func() string { return n.BaoGet(service, "owner_wallet_address") }))
	}

	out(`
Each Piri registers itself in the provider registry on its first start, and that
transaction sends 5 FIL from its wallet. Send at least 6 to each, so the 5 and
the gas both fit; an unfunded wallet makes its Piri crash-loop on "wallet
balance is too low". On Calibration these are tFIL from a faucet.

Keep each owner wallet funded after registration. Piri sends every PDP
transaction from it, from creating the proof set (a 0.1 FIL fee) to the proofs,
and pays their gas and proof fees from its balance. Nothing pages when a wallet
runs low. Storage itself is paid from the Filecoin Pay deposit of PAYER_ADDRESS,
the payer that central's signing service signs for.

Every run above writes the same ingot-proof.txt, and that is intended. The file
holds hilt's delegation to this region's Ingot, addressed to the DID above, and
the region has one Ingot whichever Piri is being onboarded. Central issues it
once and returns it byte for byte on every later run, so each run overwrites the
file with the same content. The node needs it stored once.

`)

	// Only presence is checked: the stored delegation cannot be compared
	// with one central has not returned yet.
	if n.BaoHas("ingot", "hilt_proof") {
		out(`OpenBao already holds a hilt delegation, which is the usual case after an app
reset or when adding a Piri. If the Ingot DID above has not changed since it was
stored and central's run says "returning the delegation issued earlier", there
is nothing to store; start the apps:

  scripts/host/provision-apps.sh

If the Ingot DID changed, that same message means central returned the old
DID's delegation and Ingot's S3 calls will get 403s. Ask central to run
make retire-region and onboard again, as "When the Ingot DID changes too" in
docs/RUNBOOK.md describes. If central issued a new delegation, store it as
below.

`)
	}

	out(`ingot-proof.txt lands on your own machine, so paste the delegation into
store-hilt-proof.sh over stdin, then start the apps:

  scripts/host/store-hilt-proof.sh -
  scripts/host/provision-apps.sh

infra-central's docs/appliance-onboarding.md covers central's side of this.
`)
}

// subst is a command substitution inside a heredoc or echo's arguments: a die
// in fn says so on stderr and leaves the value blank, and the command goes on.
func subst(fn func() string) string {
	s := ""
	sys.Catch(func() { s = fn() })
	return s
}
