// Package deployplatform is the port of deploy-platform.sh: bring the
// platform project to what the checkout says it should be.
//
// Runs on the node, as root, from the reconcile timer or by hand. Idempotent:
// a run that changes nothing pulls, finds every rendered file identical and
// every container already correct, stamps success and leaves Piri and Ingot
// alone.
//
// A run that does have something to apply goes through Piri's proving gate
// first and stops both apps while it works. Postgres and Caddy are underneath
// them, so recreating either one under a running Piri is the same missed
// proof an apps deploy is careful to avoid.
//
// It does not initialise OpenBao and does not create any secret. Everything it
// renders has to be in OpenBao already, which is provision-platform's job.
package deployplatform

import (
	"errors"
	"strings"
	"syscall"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "deploy-platform"

// Main deploys the platform project.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	n.Init()

	// Reconcile resets the checkout under whatever is running, so a
	// hand-started deploy waits for it rather than reading half of one
	// revision and half of the next. A deploy reconcile started itself
	// already holds this.
	n.TakeDeployLock()

	n.Say("=== deploy platform (%s) ===", n.Name)

	// Before anything is started or stopped. On staging until its move to
	// PostgreSQL 18 is done, and nowhere else; the node package says why.
	n.RequireResetForPostgres18()

	if n.NodeShipsTelemetry() {
		n.RequireConfigured("GRAFANA_LOGS_URL", "PLACEHOLDER")
		n.RequireConfigured("GRAFANA_METRICS_URL", "PLACEHOLDER")
		n.RequireConfigured("GRAFANA_TRACES_URL", "PLACEHOLDER")
		n.RequireConfigured("GRAFANA_LOGS_USER", "000000")
		n.RequireConfigured("GRAFANA_METRICS_USER", "000000")
		n.RequireConfigured("GRAFANA_TRACES_USER", "000000")
	}

	n.CreateVolumeDirs(n.NodeDir + "/platform")

	n.Say("[1/7] Reading secrets")
	n.WriteOpenbaoEnv()

	// Start OpenBao first and on its own. Everything below reads from it, and
	// a naive `up -d` would start Postgres with an unrendered password.
	//
	// --no-recreate: this only has to make sure OpenBao is running. A new
	// image, a rotated seal token or an edited bao.hcl is applied further
	// down, inside the gate, like every other platform change. Without the
	// flag a new image would recreate the root of trust here, under a running
	// Ingot, and then once more in the gated pass because the recorded hash
	// still differs.
	n.StreamOK(n.ComposePlatform("up", "-d", "--no-recreate", "openbao")...)

	if !n.BaoIsUnsealed() {
		// Give the transit handshake a moment on a cold start before calling
		// it.
		n.Sleep(10 * time.Second)
	}
	if !n.BaoIsUnsealed() {
		n.Die(`OpenBao is sealed. Either the seal token is revoked or expired, or the transit key
       named in platform/config/openbao/bao.hcl does not exist on the central
       OpenBao yet. 'docker logs filone-openbao' says which.`)
	}

	// Also renewed on every reconcile pass, so this one is for the operator
	// running this by hand on a node that has been quiet.
	n.RenewBaoToken()
	n.RenewIngotRegionkeyToken()

	adminPassword := n.BaoGet("postgres", "admin_password")
	piriPassword := n.BaoGet("postgres", "piri_password")
	ingotPassword := n.BaoGet("postgres", "ingot_password")
	n.Env.Set("POSTGRES_ADMIN_PASSWORD", adminPassword)
	n.Env.Set("PIRI_POSTGRES_PASSWORD", piriPassword)
	n.Env.Set("INGOT_POSTGRES_PASSWORD", ingotPassword)

	// Only where Alloy runs in this project. A node whose host ships its
	// telemetry has no such secret and no template asking for one.
	if n.NodeShipsTelemetry() {
		n.Env.Set("GRAFANA_PUSH_TOKEN", n.BaoGet("external", "grafana_push_token"))
	}

	n.Say("[2/7] Rendering secrets")
	// Its changed/unchanged answer is not needed here. Everything in
	// platform.env reaches a container through that service's environment, so
	// a re-rendered value shows up in the per-service hashes below.
	n.RenderTemplate(n.NodeDir+"/platform/templates/platform.env.tpl", node.SecretsDir+"/platform.env")

	// The WAL archive's config and the WAL-G version archive_command runs,
	// rendered before anything below restarts Postgres, so that a Postgres
	// started with archiving on finds them. Only on a node that archives, and
	// never stops the deploy: without them Postgres runs and archiving fails,
	// which alerts.
	n.RefreshWalgConfig()

	n.Say("[3/7] Pulling images")
	// Before the gate, not after. Pulling can take minutes, and doing it
	// inside the safe window would spend the window on a download.
	n.StreamOK(n.ComposePlatform("pull", "--quiet")...)

	n.Say("[4/7] Deciding what changed")
	// Per service, as deploy-apps does, so that an edit to the Caddyfile
	// recreates Caddy and leaves OpenBao and Postgres running. One hash for
	// the whole project would have to recreate the whole project to be sure
	// the edit applied.
	var changed []string
	hashes := map[string]string{}
	var hashOrder []string

	// `for service in $(compose_platform config --services)`: the list's
	// status is not looked at.
	list := n.Exec(sys.Cmd{Argv: n.ComposePlatform("config", "--services"), Stderr: n.Stderr})
	for _, service := range sys.Fields(string(list.Stdout)) {
		serviceChanged := false
		n.Mark(&serviceChanged, n.ImageDiffers(n.ComposePlatform, service))
		if _, ok := hashes[service]; !ok {
			hashOrder = append(hashOrder, service)
		}
		hashes[service] = n.ComposeConfigHash(n.ComposePlatform, service, "")
		n.Mark(&serviceChanged, n.ConfigChanged("platform-"+service, hashes[service]))
		if serviceChanged {
			changed = append(changed, service)
		}
	}

	if len(changed) > 0 {
		n.Say("  changed: %s", strings.Join(changed, " "))
	} else {
		n.Say("  nothing changed")
	}

	// A change to the Caddyfile alone, such as the site block for a new Piri,
	// is reloaded into the running Caddy: no restart, so no gate and no
	// stopped apps. Any other Caddy change still recreates it below, behind
	// the gate.
	if listed(changed, "caddy") && n.CaddyOnlyCaddyfileChanged() {
		n.Say("  caddy: only the Caddyfile changed; reloading it in place")
		n.ReloadCaddy()
		changed = drop(changed, "caddy")
	}

	// The same for a change to Alloy's config file alone, such as a new
	// relabel rule. A config Alloy refuses fails this deploy rather than
	// falling back to the recreate: a recreate would stop the apps only to
	// start an Alloy that refuses the same file and restarts in a loop with no
	// telemetry at all, while the refused reload leaves the old config running
	// and shipping. The rest of the platform still deploys; the failure is
	// reported after it, with Alloy's hash left unrecorded so the next pass
	// tries the reload again.
	alloyReloadFailed := false
	if listed(changed, "alloy") && n.AlloyOnlyConfigChanged() {
		n.Say("  alloy: only its config file changed; reloading it in place")
		if !n.ReloadAlloy() {
			alloyReloadFailed = true
			delete(hashes, "alloy")
		}
		changed = drop(changed, "alloy")
	}

	// --- Applying ---------------------------------------------------------------

	// Anything below that exits non-zero leaves Piri and Ingot down, so bring
	// them back rather than waiting for the next reconcile pass to notice.
	// Cleared before the restart so a failure inside the handler cannot loop.
	appsStopped := false
	code := sys.Catch(func() {
		n.Say("[5/7] Applying")
		if len(changed) > 0 {
			n.Say("  waiting for a safe restart window")
			// Every Piri at once: StopApps takes all of them down together, so
			// all of them have to be clear of a challenge window in the same
			// moment.
			piris := strings.Join(n.PiriContainers(), "\n")
			if piris != "" {
				n.StreamOK(append([]string{n.Self, "pdp-gate"}, sys.Fields(strings.ReplaceAll(piris, "filone-", ""))...)...)
			}
			if n.StopApps() {
				appsStopped = true
			}
			// --force-recreate because most of what changes here is the
			// *content* of a bind-mounted file: the Caddyfile, the Alloy
			// config, bao.hcl. Compose decides recreation from the service
			// definition, which those leave untouched, so a plain `up -d`
			// would report success and leave the old process serving the old
			// file. Only the listed services are forced; a dependency such as
			// Postgres under postgres-init is recreated only if its own
			// definition differs. OpenBao is in the list like any other
			// service: the early start above never recreates it, so this is
			// where its changes land. Never run this without service names:
			// that recreates everything.
			n.StreamOK(n.ComposePlatform(append([]string{"up", "-d", "--force-recreate"}, changed...)...)...)
		}
		// Create a service added to compose.yml and remove one deleted from
		// it, without recreating anything else: whether a service restarts
		// was decided, and gated, further up. --no-recreate is the guarantee
		// that goes with skipping the gate: having decided nothing changed,
		// this must not recreate Postgres out from under a Piri that is
		// mid-proof on the strength of something the checks above missed.
		// Removing a deleted service is not gated. The only platform service
		// one would delete under running apps is Alloy, which they do not
		// depend on.
		n.StreamOK(n.ComposePlatform("up", "-d", "--no-recreate", "--remove-orphans")...)

		n.Say("[6/7] Health")
		n.WaitHealthy(n.ComposePlatform, 300)

		n.Say("[7/7] Piri and Ingot")
		if appsStopped {
			n.StartApps()
			appsStopped = false
			// What they should be running is deploy-apps's business. This
			// only has to know that the two it took down came back on the
			// platform it rebuilt. Bucket Intelligence is left out: an
			// unhealthy engine must not fail this deploy, which would leave
			// the platform unrecorded and take the gate again on every pass.
			// Only the ones it stopped and started again: a Piri that was
			// already down stays down, and must not fail this deploy.
			n.WaitHealthy(n.ComposeApps, 420, sys.Fields(strings.ReplaceAll(n.StoppedApps, "filone-", ""))...)
		} else {
			n.Say("  left running")
		}
	})
	if code != 0 {
		if appsStopped {
			appsStopped = false
			n.Warn("platform deploy failed; bringing Piri and Ingot back up")
			// `start_apps || true` inside the EXIT trap: a die in it still
			// exits, with its own status.
			if c := sys.Catch(n.StartApps); c != 0 {
				n.Exit(c)
			}
		}
		n.Exit(code)
	}

	// Only now, with the apps back up. Recording the hashes any earlier would
	// make a run that left them down look like an up-to-date one on the next
	// pass, and the next pass would then skip the gate, skip the restart and
	// print "left running" over two stopped containers.
	for _, service := range hashOrder {
		if h, ok := hashes[service]; ok {
			n.ConfigHashRecord("platform-"+service, h)
		}
	}
	// What CaddyOnlyCaddyfileChanged compares the next run's definition
	// against. The hash is an argument's $(...), so a failure records an
	// empty one rather than stopping the run.
	if hashes["caddy"] != "" {
		h, _ := n.ComposeConfigHashOK(n.ComposePlatform, "caddy", "definition")
		n.ConfigHashRecord("platform-caddy-definition", h)
	}
	// And what AlloyOnlyConfigChanged compares against.
	if hashes["alloy"] != "" {
		h, _ := n.ComposeConfigHashOK(n.ComposePlatform, "alloy", "definition")
		n.ConfigHashRecord("platform-alloy-definition", h)
	}
	// The project-wide record the per-service ones replaced.
	if err := n.Files.Remove(n.StateDir + "/platform.sha256"); err != nil {
		n.Warn("rm: cannot remove '%s/platform.sha256': %s", n.StateDir, strerror(err))
		n.Exit(1)
	}

	// After everything else has deployed and recorded, so a config Alloy
	// refuses holds back no other platform change. No success stamp: the
	// platform and reconcile stamps go stale, which is what pages for it.
	if alloyReloadFailed {
		n.Die("Alloy refused its new config and keeps running the old one; its answer is above")
	}

	n.StampDeploySuccess("platform")
	n.RequestOpenbaoSnapshot()
	// WAL-G's config again, now that Postgres is up: a cluster this deploy
	// initialised, as in a reset, has a system identifier the render before
	// the restart could not know, and archives nothing until it has a config
	// of its own. Here rather than before the apps start, to keep its OpenBao
	// reads out of the time they are stopped; a deploy that fails first leaves
	// it to the next reconcile pass.
	n.RefreshWalgConfig()
	n.SyncPostgresBackups()
	n.Say("=== platform deploy complete ===")
}

// listed is [[ " ${list[*]} " == *" name "* ]].
func listed(list []string, name string) bool {
	return strings.Contains(" "+strings.Join(list, " ")+" ", " "+name+" ")
}

// drop takes a service reloaded in place off the list of services to
// recreate.
func drop(list []string, name string) []string {
	out := list[:0:0]
	for _, s := range list {
		if s != name {
			out = append(out, s)
		}
	}
	return out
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
