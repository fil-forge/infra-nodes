// Package deployapps is the port of deploy-apps.sh: bring the Piris and Ingot
// to what the checkout says they should be, then hand Bucket Intelligence to
// deploy-rag and the import service to deploy-import on a node that runs
// them.
//
// Runs on the node, as root, from the reconcile timer or by hand. Nothing here
// restarts a Piri without first waiting for its proving window, because a
// restart in the wrong minute is a missed proof. The Piris restart one at a
// time, each behind its own gate, so the others keep serving meanwhile. A Piri
// removed from compose.yml is stopped behind its gate too. A platform deploy
// that has something to apply waits on the same gate and stops Ingot and every
// Piri while it works.
//
// A Piri that does not come up healthy keeps only itself down: the other
// Piris and Ingot are still started, and the deploy fails at the end without
// recording that Piri, so the next pass tries it again.
//
// Idempotent. A run that changes nothing renders identical files, finds the
// running images already correct, restarts nothing and never touches the
// gate.
package deployapps

import (
	"encoding/json"
	"errors"
	"strings"
	"syscall"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "deploy-apps"

const placeholderAddress = "0x0000000000000000000000000000000000000000"

// Main deploys the apps project.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	n.Init()

	// Reconcile resets the checkout under whatever is running, so a
	// hand-started deploy waits for it rather than reading half of one
	// revision and half of the next. A deploy reconcile started itself
	// already holds this.
	n.TakeDeployLock()

	n.Say("=== deploy apps (%s) ===", n.Name)

	if !n.BaoIsUnsealed() {
		n.Die("OpenBao is sealed; run deploy-platform.sh first")
	}

	// PAYER_ADDRESS comes from the node's node.env, which Init reads.
	if mustGet(n, "PAYER_ADDRESS") == placeholderAddress {
		n.Die("PAYER_ADDRESS in nodes/%s/node.env is still the placeholder.\n       Read the real address from central's %s stage (docs/RUNBOOK.md says how) and commit it.",
			n.Name, mustGet(n, "STAGE"))
	}

	n.RequireAppsInputs()

	// Values a new node's node.env may still hold at a placeholder. Each
	// reaches Piri's config or its on-chain registration, where a wrong one
	// fails far from here. Every committed node carries real values, which
	// pass.
	n.RequireConfigured("PDP_VERIFIER_ADDRESS", "0x0000000000000000000000000000000000000000")
	n.RequireConfigured("FWSS_VIEW_ADDRESS", "0x0000000000000000000000000000000000000000")
	n.RequireConfigured("LOTUS_RPC_URL", "PLACEHOLDER")
	n.RequireConfigured("OPERATOR_EMAIL", "PLACEHOLDER")

	n.RequireAppsSecrets()

	piriServices := n.PiriServices()
	// A Piri whose volume is not mounted is left out of this deploy, and the
	// rest go ahead. Docker would refuse to start it anyway; the run fails at
	// the end, so the next reconcile pass tries again.
	var piris, unmounted []string
	for _, service := range piriServices {
		// `is_mounted "$(piri_data_dir ...)"`: a death inside the
		// substitution only ends the subshell, and the empty answer is not
		// mounted.
		dir := ""
		sys.Catch(func() { dir = n.PiriDataDir(service) })
		if n.IsMounted(dir) {
			piris = append(piris, service)
		} else {
			n.Warn("WARNING: %s's volume is not mounted; leaving it stopped", service)
			unmounted = append(unmounted, service)
		}
	}
	piriChanged := map[string]bool{}
	// A change every Piri sees: the base config and the env file they share.
	pirisChanged := false
	ingotChanged := false

	// Every service but Bucket Intelligence's two and the import service,
	// which deploy-rag and deploy-import deploy once these are deployed and
	// recorded, so nothing about them can fail this deploy.
	coreServices := n.AppsCoreServices()
	for _, service := range unmounted {
		coreServices = without(coreServices, service)
	}

	// rag-embed's too, though deploy-rag starts it: it runs after this.
	n.CreateVolumeDirs(n.NodeDir + "/apps")

	// --- 1. Render ---------------------------------------------------------------

	n.Say("[1/5] Rendering configuration and keys")

	// Every read is complete before the value is used: BaoGet dies on a
	// missing or empty secret, before anything is written.
	//
	// The trailing newline on the PEM is deliberate: OpenBao returns the
	// value without one and a PEM whose END line runs into EOF is not
	// reliably decodable.
	for _, service := range piris {
		changed := false
		identityPEM := n.BaoGet(service, "identity_pem")
		n.Mark(&changed, n.WriteSecretFile(node.SecretsDir+"/"+service+".pem", identityPEM+"\n"))

		ownerWalletKey := n.BaoGet(service, "owner_wallet_key")
		ownerWalletHex := n.PiriWalletHex(ownerWalletKey)
		n.Mark(&changed, n.WriteSecretFile(node.SecretsDir+"/"+service+"-owner-wallet.hex", ownerWalletHex))
		piriChanged[service] = changed
	}

	// Piri's base config carries addresses and URLs from node.env, and on a
	// node whose Piris use object storage its credentials too. Every Piri on
	// the node reads the same one.
	if n.PiriUsesS3() {
		keyID := n.BaoGet("external", "piri_s3_access_key_id")
		secret := n.BaoGet("external", "piri_s3_secret_access_key")
		n.Env.Set("PIRI_S3_ACCESS_KEY_ID", keyID)
		n.Env.Set("PIRI_S3_SECRET_ACCESS_KEY", secret)
	}
	n.Mark(&pirisChanged, n.RenderTemplate(n.NodeDir+"/apps/config/piri/piri-base-config.toml.tpl",
		node.SecretsDir+"/piri-base-config.toml"))

	n.Env.Set("PIRI_POSTGRES_PASSWORD", n.BaoGet("postgres", "piri_password"))
	n.Env.Set("CHAIN_RPC_TOKEN", n.BaoGet("external", "chain_rpc_token"))
	n.Mark(&pirisChanged, n.RenderTemplate(n.NodeDir+"/apps/templates/apps.env.tpl", node.SecretsDir+"/apps.env"))

	// Ingot's identity, its config (which embeds the DSN and the region-key
	// token) and hilt's delegation to it.
	ingotIdentityPEM := n.BaoGet("ingot", "identity_pem")
	n.Mark(&ingotChanged, n.WriteSecretFile(node.SecretsDir+"/ingot.pem", ingotIdentityPEM+"\n"))

	ingotPassword := n.BaoGet("postgres", "ingot_password")
	// The token Ingot wraps object keys with, minted by provision-regionkey.
	// BaoGet dies when it is absent, which is the right answer: Ingot
	// rendered without it starts, answers /health and fails on the first
	// object write.
	regionkeyToken := n.BaoGet("ingot", "regionkey_token")
	n.Env.Set("INGOT_POSTGRES_PASSWORD", ingotPassword)
	n.Env.Set("INGOT_REGIONKEY_TOKEN", regionkeyToken)
	n.Env.Set("FILONE_REGIONKEY_NAME", n.RegionKeyName)
	n.Mark(&ingotChanged, n.RenderTemplate(n.NodeDir+"/apps/config/ingot/config.yaml.tpl",
		node.SecretsDir+"/ingot-config.yaml"))

	// Issued by hilt during onboarding, because it names an Ingot DID that
	// does not exist until this node is provisioned.
	if !n.BaoHas("ingot", "hilt_proof") {
		n.Die(`OpenBao has no hilt-to-ingot delegation. Run store-hilt-proof.sh with the
       delegation central returned; without it every S3 request Ingot makes to
       hilt is refused.`)
	}
	hiltProof := n.BaoGet("ingot", "hilt_proof")
	n.Mark(&ingotChanged, n.WriteSecretFile(node.SecretsDir+"/hilt-ingot-proof.txt", hiltProof+"\n"))

	// --- 2. Pull -----------------------------------------------------------------

	n.Say("[2/5] Pulling images")
	// Only the images the host does not have yet. Each one is pinned by
	// digest, so an image present under that reference is exactly the one
	// wanted, and a pull could only confirm it. The Piris and Ingot then come
	// back after a reboot without the registry. A pin bump changes the
	// digest, and the new image is pulled as before.
	//
	// A moving tag would break that: present would no longer mean current.
	// Refuse one rather than run a stale image.
	if unpinned := unpinnedImages(n, coreServices); unpinned != "" {
		n.Die("these images are not pinned by digest:\n%s\n       Pin each one as name:tag@sha256:<digest> in nodes/%s/apps/versions.env.",
			unpinned, n.Name)
	}

	// Before the gate, not after. Pulling can take minutes, and doing it
	// inside the safe window would spend the window on a download. --policy
	// needs Compose 2.40 or later, the oldest version verified to have it.
	n.StreamOK(n.ComposeApps(append([]string{"pull", "--quiet", "--policy", "missing"}, coreServices...)...)...)

	n.Mark(&ingotChanged, n.ImageDiffers(n.ComposeApps, "ingot"))

	// And the definition itself: an edit to node.env changes a service's
	// environment or its command without changing any rendered file, and
	// compose would recreate the container for it. That has to go through the
	// gate like everything else, so it is detected here rather than
	// discovered by `up -d`.
	piriConfigHash := map[string]string{}
	for _, service := range piris {
		changed := piriChanged[service]
		if pirisChanged {
			changed = true
		}
		n.Mark(&changed, n.ImageDiffers(n.ComposeApps, service))
		piriConfigHash[service] = n.ComposeConfigHash(n.ComposeApps, service, "")
		n.Mark(&changed, n.ConfigChanged("apps-"+service, piriConfigHash[service]))
		piriChanged[service] = changed
	}
	ingotConfigHash := n.ComposeConfigHash(n.ComposeApps, "ingot", "")
	n.Mark(&ingotChanged, n.ConfigChanged("apps-ingot", ingotConfigHash))

	// --- 3. Piri -----------------------------------------------------------------

	n.Say("[3/5] Piri")
	// Every app's database, before any app starts. A new Piri gets its own
	// here. EnsureAppDatabase reads the password from the environment.
	n.Env.Set("POSTGRES_ADMIN_PASSWORD", n.BaoGet("postgres", "admin_password"))
	for _, service := range append(append([]string(nil), piris...), "ingot") {
		n.EnsureAppDatabase(service)
	}
	n.Env.Unset("POSTGRES_ADMIN_PASSWORD")

	// A Piri gone from compose.yml first, behind its own gate. The
	// --remove-orphans below would otherwise remove it in whatever minute it
	// reaches it. Stopped here rather than left to that call, so the gate's
	// answer is still true when the container goes down, and before any new
	// Piri starts: a node that renames `piri` to `piri-0` hands the new
	// service the old one's identity, and the two must not run at once.
	for _, container := range n.PiriContainers() {
		service := strings.TrimPrefix(container, "filone-")
		if contains(piriServices, service) || !n.ContainerRunning(container) {
			continue
		}
		n.Say("  %s: gone from compose.yml; waiting for a safe window to stop it", service)
		n.StreamOK(n.Self, "pdp-gate", service)
		if !n.Exec(sys.Cmd{Argv: []string{"docker", "stop", container}, Stderr: n.Stderr}).OK() {
			n.Die("could not stop %s", container)
		}
	}

	// A Piri that does not come up keeps only itself down. One can be broken
	// until someone steps in, by a bad config or a wallet out of funds, and
	// the other Piris and Ingot are still started. It is reported at the end,
	// where the deploy fails without recording it, so the next pass tries it
	// again.
	var failed []string
	// The first Piri recreated for a change that then failed its health
	// check, or whose proving gate never opened. The rest of the rollout
	// leaves every running Piri as it is, so a bad image takes out one Piri
	// instead of all of them, and a second gate that never opens cannot add
	// its 45 minutes to the first and push the reconcile pass past its systemd
	// timeout. A Piri that is not running is still started: there is nothing
	// serving there to lose, and no gate to wait on.
	haltedBy := ""
	healthy := func(service string) bool {
		// WaitHealthy dies on a failure, which the subshell kept to itself.
		return sys.Catch(func() { n.WaitHealthy(n.ComposeApps, 420, service) }) == 0
	}
	for _, service := range piris {
		if !piriChanged[service] {
			n.Say("  %s: nothing changed", service)
			// An existing Piri with nothing to apply. --no-recreate leaves it
			// running, or starts it again if it was stopped. --no-deps so a
			// Piri before it whose volume is missing, or that is broken, is
			// not started as its dependency, and the health wait keeps the
			// one-at-a-time order compose.yml's depends_on would have.
			if n.Stream(n.ComposeApps("up", "-d", "--no-recreate", "--no-deps", service)...) != 0 || !healthy(service) {
				n.Warn("WARNING: %s did not come up healthy", service)
				failed = append(failed, service)
			}
			continue
		}
		if haltedBy != "" && n.ContainerRunning("filone-"+service) {
			n.Warn("WARNING: %s: something changed; left running as it is because the rollout halted at %s", service, haltedBy)
			failed = append(failed, service)
			continue
		}
		n.Say("  %s: something changed; waiting for a safe restart window", service)
		if n.Stream(n.Self, "pdp-gate", service) != 0 {
			n.Warn("WARNING: %s: no safe restart window; left running as it is", service)
			failed = append(failed, service)
			haltedBy = service
			continue
		}
		// --force-recreate because most of what changes here is the *content*
		// of a bind-mounted file — a re-rendered config, a rotated password, a
		// new proof. Compose decides recreation from the service definition,
		// which those leave untouched, so a plain `up -d` would report
		// success and leave the old process running with the old secret.
		//
		// --no-deps because --force-recreate reaches the services this one
		// depends on, and each Piri depends on the one before it: recreating
		// piri-2 would recreate piri-0 and piri-1 too, past their own gates.
		// It also drops the wait compose.yml asks for, a Piri starting only
		// once the one before it is healthy, so the loop keeps the order
		// instead. A Piri with no container yet counts as changed and starts
		// here, after every Piri before it has been started and every
		// recreated one has passed its health check.
		//
		// Healthy before the next one goes down, so a bad image stops the
		// rollout at the first Piri instead of taking all of them out.
		if n.Stream(n.ComposeApps("up", "-d", "--force-recreate", "--no-deps", service)...) != 0 || !healthy(service) {
			n.Warn("WARNING: %s did not come up healthy; recreating no other running Piri", service)
			failed = append(failed, service)
			haltedBy = service
		}
	}
	// Out of the steps below, which would otherwise try them again or fail on
	// them.
	for _, service := range failed {
		coreServices = without(coreServices, service)
	}

	// --- 4. Ingot ----------------------------------------------------------------

	// After the Piris: Ingot writes through to them, and starting against a
	// Piri that is still coming up produces a burst of failures for no
	// reason.
	n.Say("[4/5] Ingot")
	if ingotChanged {
		n.StreamOK(n.ComposeApps("up", "-d", "--force-recreate", "ingot")...)
	} else {
		n.Say("  nothing changed")
		n.StreamOK(n.ComposeApps("up", "-d", "--no-recreate", "ingot")...)
	}

	// Catch a service added to compose.yml and remove one deleted from it,
	// without recreating any of the services above: whether they restart was
	// decided, and gated, further up. Bucket Intelligence's two and the
	// import service are left out, since their own commands deploy them
	// below; a container whose service is gone from compose.yml is still
	// removed. --no-deps keeps a Piri left out above from being started as a
	// dependency.
	n.StreamOK(n.ComposeApps(append([]string{"up", "-d", "--no-recreate", "--no-deps", "--remove-orphans"}, coreServices...)...)...)

	// --- 5. Health ---------------------------------------------------------------

	n.Say("[5/5] Health")
	n.WaitHealthy(n.ComposeApps, 420, coreServices...)

	// Only now, after the deploy is known good. Recording the hashes earlier
	// would make a failed deploy look like an up-to-date one on the next
	// pass. Not for a Piri that failed: the next pass has to see its change
	// as still to apply.
	for _, service := range piris {
		if contains(failed, service) {
			continue
		}
		n.ConfigHashRecord("apps-"+service, piriConfigHash[service])
	}
	n.ConfigHashRecord("apps-ingot", ingotConfigHash)

	// Neither the stamp nor the marker while a Piri is left out or failed, so
	// the next reconcile pass deploys again and the reconcile deadman fires
	// until it is back.
	if len(unmounted) == 0 && len(failed) == 0 {
		n.StampDeploySuccess("apps")
		if err := n.Files.Touch(node.AppsDeployedMarker); err != nil {
			n.Warn("touch: cannot touch '%s': %s", node.AppsDeployedMarker, strerror(err))
			n.Exit(1)
		}
	}
	n.RequestOpenbaoSnapshot()

	// Last, and outside this deploy's success: deploy-rag and deploy-import
	// each log their own warning and leave a marker that makes the next
	// reconcile pass retry them alone. Each exits at once on a node without
	// its service, and deploy-import also while the import service's
	// settings are placeholders.
	n.Stream(n.Self, "deploy-rag")
	n.Stream(n.Self, "deploy-import")

	if len(unmounted) > 0 {
		n.Die("deployed every app but %s, whose volume is not mounted.\n       Mount it and the next reconcile pass starts it.",
			strings.Join(unmounted, " "))
	}
	if len(failed) > 0 {
		n.Die("deployed every app but %s, which did not come up healthy.\n       Its logs say why ('docker logs filone-<service>'); the next reconcile pass\n       tries it again.",
			strings.Join(failed, " "))
	}
	n.Say("=== apps deploy complete ===")
}

// mustGet is $NAME under set -u: an unset variable stops the run.
func mustGet(n *node.Node, name string) string {
	v, ok := n.Env.Lookup(name)
	if !ok {
		n.Warn("%s: unbound variable", name)
		n.Exit(1)
	}
	return v
}

// unpinnedImages is deploy-apps.sh's Python program over
// `compose_apps config --format json`: one line, indented seven spaces, per
// core service whose image is not pinned by digest. A definition it cannot
// read stops the run, as the failed pipeline did under set -e.
func unpinnedImages(n *node.Node, services []string) string {
	r := n.Exec(sys.Cmd{Argv: n.ComposeApps("config", "--format", "json"), Stderr: n.Stderr})
	var doc struct {
		Services map[string]json.RawMessage `json:"services"`
	}
	if err := json.Unmarshal(r.Stdout, &doc); err != nil {
		n.Warn("json.decoder.JSONDecodeError: %v", err)
		n.Exit(1)
	}
	if doc.Services == nil {
		n.Warn("KeyError: 'services'")
		n.Exit(1)
	}
	var lines []string
	for _, name := range services {
		raw, ok := doc.Services[name]
		if !ok {
			n.Warn("KeyError: '%s'", name)
			n.Exit(1)
		}
		var svc struct {
			Image string `json:"image"`
		}
		_ = json.Unmarshal(raw, &svc)
		if !strings.Contains(svc.Image, "@sha256:") {
			image := svc.Image
			if image == "" {
				image = "(no image)"
			}
			lines = append(lines, "       "+name+": "+image)
		}
	}
	if !r.OK() {
		// pipefail: docker's status, once Python has done.
		n.Exit(r.Code)
	}
	return strings.Join(lines, "\n")
}

// without is `grep -vxF <name>` over a list.
func without(list []string, name string) []string {
	var out []string
	for _, s := range list {
		if s != name {
			out = append(out, s)
		}
	}
	return out
}

func contains(list []string, name string) bool {
	for _, s := range list {
		if s == name {
			return true
		}
	}
	return false
}

// strerror is the C library's text for an error, as coreutils prints it.
func strerror(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if s := errno.Error(); s != "" {
			return strings.ToUpper(s[:1]) + s[1:]
		}
	}
	return err.Error()
}
