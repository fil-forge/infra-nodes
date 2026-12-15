// Package provisionplatform is the port of provision-platform.sh: bring a new
// node's platform up for the first time.
package provisionplatform

import (
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/provisionbackups"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "provision-platform"

// Main runs provision-platform, interactively and once, by an operator in an
// SSM session. It, provision-backups, which it runs, and provision-apps are
// the only commands that create secrets, and the only points at which
// anything is typed into this node by a human. This one asks for what the
// platform needs, and provision-apps for what only the apps read.
//
// Safe to re-run: OpenBao is initialised only if it is not already, and every
// secret is written only if absent, so a run that fails halfway can be
// repeated. The one exception is Ingot's region-key token in step 5, which is
// minted on every run because that step is also the rotation path. A re-run
// therefore ends with a token the running Ingot does not hold yet; the next
// apps deploy renders it, and the old one stays valid until its period lapses.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	n.Init()

	n.Say("=== provision platform (%s) ===", n.Name)

	// --- 1. The seal token ---------------------------------------------------

	// Minting waits on the apply that allocated this node's Elastic IP,
	// because the token central mints is bound to that address.
	if !h.Files.Exists(node.SealTokenFile) {
		central := n.CentralSealAddr()
		n.Say("[1/9] Claiming the seal token from %s", central)
		n.Say("")
		n.Say("  Central runs 'make mint-appliance-credentials' in infra-central and hands back an")
		n.Say("  unseal-token wrapping token and, on a node that takes backups, a backup-key")
		n.Say("  wrapping token, which step 4 asks for. Paste the unseal-token wrapping token")
		n.Say("  here; it is not echoed. Exchanging it spends it, and what comes back is stored")
		n.Say("  0400 root.")
		n.ClaimSealToken()
	} else {
		n.Say("[1/9] Seal token already present")
	}

	// --- 2. OpenBao ----------------------------------------------------------

	n.Say("[2/9] Starting OpenBao")
	n.StartOpenbao()

	initialisedNow := false
	if n.BaoIsInitialised("") {
		n.Say("  already initialised")
	} else {
		initialisedNow = true
		n.Say("")
		n.Say("  Initialising OpenBao. The recovery key and the root token below are printed")
		n.Say("  once and are not stored on this node. Put both in 1Password before continuing:")
		n.Say("  losing the recovery key means the only way back into this OpenBao is to rebuild")
		n.Say("  the node and re-onboard it.")
		n.Say("")
		// One recovery share. A transit-sealed OpenBao unseals without them,
		// so these exist only to regenerate a root token, and splitting that
		// across several operators buys nothing.
		n.StreamOK("docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", node.BaoContainer,
			"bao", "operator", "init", "-recovery-shares=1", "-recovery-threshold=1")
		n.Say("")
		n.Say("  Store a second copy of both at central as well: run")
		n.Say("  'make store-appliance-root-credentials' in infra-central, which asks for them")
		n.Say("  without echoing either.")
		n.Say("")
	}

	if !n.BaoIsUnsealed() {
		n.Die(`OpenBao is sealed. The transit key named in platform/config/openbao/bao.hcl
       has to exist on the central OpenBao, and this node's token has to be allowed to
       encrypt and decrypt with it. 'docker logs %s' says which of the two failed.`, node.BaoContainer)
	}

	// --- 3. The host token ---------------------------------------------------

	// Everything after this point, and every later deploy, reconcile pass and
	// snapshot, runs as this token rather than as root. It reads and writes
	// the node's own secrets and reads raft snapshots, and can do nothing
	// else, so a copy of it lifted off the box is worth exactly this node's
	// secrets, which are already on the box. ProvisionHostToken writes the
	// policy.
	if !h.Files.Exists(node.BaoTokenFile) {
		n.Say("[3/9] Creating the host token")
		// A store restored from a snapshot, or one whose host token was lost,
		// was initialised on an earlier run, so its root token is in
		// 1Password.
		if initialisedNow {
			n.Say("  paste the root token printed above (not echoed):")
		} else {
			n.Say("  paste the root token from 1Password (not echoed):")
		}
		asRoot(n, n.ProvisionHostToken)
		if initialisedNow {
			n.Say("")
			n.Say("  Store the root token in 1Password and at central, and clear it from your")
			n.Say("  shell history. Nothing on this node holds it.")
		}
	} else {
		n.Say("[3/9] Host token already present")
	}

	// --- 4. The backup key ---------------------------------------------------

	// The access key this node writes its Postgres and OpenBao backups with,
	// stored in OpenBao with the target it writes to, then checked by writing
	// there. It runs as the host token step 3 just created, enables the daily
	// OpenBao snapshot once the key has written to the target, and does
	// nothing on a node whose node.env sets FILONE_TAKES_BACKUPS=false. The
	// secrets the steps below write are snapshotted after step 9, when
	// deploy-platform finishes.
	n.Say("[4/9] Storing the backup key")
	runProvisionBackups(h)

	// --- 5. The region key ---------------------------------------------------

	// Ingot wraps every object's content-encryption key under this one, in
	// this node's own transit engine, and refuses to start without it. Next
	// to the host token because it needs the same root token: enabling a
	// secrets engine and writing a policy are both outside what the host
	// token is granted.
	n.Say("[5/9] Creating the region key")
	n.Say("  paste the root token again (not echoed):")
	asRoot(n, n.ProvisionRegionkey)

	// --- 6. Identity tooling -------------------------------------------------

	// ucantool and cast, pinned in the node's node.env. keygen below is the
	// only consumer; installing here rather than at first boot means a
	// version bump is a commit and a re-run of install-tools, not a replaced
	// instance.
	n.Say("[6/9] Installing identity tooling")
	n.StreamOK(n.Self, "install-tools")

	// --- 7. Keys and passwords -----------------------------------------------

	n.Say("[7/9] Generating keys and passwords")
	// keygen creates any identity OpenBao lacks: a Piri added to the node, or
	// one added after the snapshot a restore came from. Central has to allow
	// each new DID through onboarding, even on a node that holds hilt's
	// delegation already.
	createsIdentity := false
	// A failed piri_services in the for list left the loop with ingot alone.
	var piris []string
	sys.Catch(func() { piris = n.PiriServices() })
	for _, name := range append(piris, "ingot") {
		if !n.BaoHas(name, "did") {
			createsIdentity = true
		}
	}
	n.StreamOK(n.Self, "keygen")

	// --- 8. Operator-supplied secrets ----------------------------------------

	n.Say("[8/9] Operator-supplied secrets")
	if n.NodeShipsTelemetry() {
		n.PromptSecret("external", "grafana_push_token", "Grafana Cloud push token")
	} else {
		n.Say("  node.env names no Grafana endpoints, so no push token is needed")
	}

	// --- 9. The rest of the platform -----------------------------------------

	// Which of them this node runs. The staging appliance has the host's
	// Caddy and the host's Alloy, so there it is Postgres alone.
	starting := "Postgres"
	if h.Env.Default("FILONE_HOST_CADDY", "false") != "true" {
		starting += ", Caddy"
	}
	if n.NodeShipsTelemetry() {
		starting += " and Alloy"
	}
	n.Say("[9/9] Starting %s", starting)
	n.StreamOK(n.Self, "deploy-platform")

	n.Say("")
	n.Say("=== platform provisioned ===")
	// A node restored from a snapshot, or re-provisioned after an expired
	// seal token, is onboarded already, unless step 7 created an identity.
	if n.BaoHas("ingot", "hilt_proof") && !createsIdentity {
		n.Say("Next: deploy-apps.sh. This node holds hilt's delegation already, so it needs")
		n.Say("no onboarding.")
	} else {
		n.Say("Next: onboarding-request.sh, send what it prints to Forge Central, and")
		n.Say("store-hilt-proof.sh with the delegation they return. Then provision-apps.sh.")
	}
}

// asRoot asks for the root token and runs step under it, through BAO_TOKEN,
// which is unset again afterwards.
func asRoot(n *node.Node, step func()) {
	rootToken, ok := n.ReadSecret("root token: ")
	if !ok {
		n.Exit(1)
	}
	n.Say("")
	if rootToken == "" {
		n.Die("no root token given")
	}
	n.Env.Set("BAO_TOKEN", rootToken)
	rootToken = ""
	step()
	n.Env.Unset("BAO_TOKEN")
}

// runProvisionBackups runs provision-backups as the script ran it, a child
// with an environment of its own, but in this process: it asks the operator
// for the backup key's wrapping token, and a child process gets no terminal
// to read it from. Its exit ends this command with the same status, as
// errexit did.
func runProvisionBackups(h *sys.Host) {
	child := *h
	child.Env = h.Env.Clone()
	if code := sys.Catch(func() { provisionbackups.Main(&child, nil) }); code != 0 {
		h.Exit(code)
	}
}
