// Package deployrag is the port of deploy-rag.sh: bring Bucket Intelligence
// (rag-embed, the embedding model, and rag-engine, which calls it) to what the
// checkout says, on a node whose apps compose.yml defines it. It touches those
// two containers and nothing else: it never starts, stops or recreates a Piri
// or Ingot, so a Piri stopped by hand stays stopped.
//
// deploy-apps runs it last, after the Piris and Ingot are deployed and their
// hashes recorded. reconcile runs it on its own while the retry marker is
// present and no commit has touched the apps project. Neither caller fails
// when this does: it logs a warning, exits non-zero and leaves the marker, and
// the next reconcile pass runs it again.
//
// Neither service is on the storage path, so nothing here waits for a proving
// window.
package deployrag

import (
	"errors"
	"strings"
	"syscall"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "deploy-rag"

// Main deploys Bucket Intelligence.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	n.Init()
	n.TakeDeployLock()

	// reconcile reads this as a reason to run this command on its next pass.
	ragRetry := n.StateDir + "/rag-retry"

	// Read without interpolation, as PiriServices does, so a node without
	// the engine never asks OpenBao for its secrets.
	r := n.Exec(sys.Cmd{Argv: []string{"docker", "compose", "--project-directory", n.NodeDir + "/apps", "-p", "filone-apps",
		"config", "--no-interpolate", "--services"}, Stderr: n.Stderr})
	if !r.OK() {
		n.Die("could not read the services in nodes/%s/apps/compose.yml", n.Name)
	}
	if !hasLine(r.Out(), "rag-engine") {
		rmF(n, ragRetry)
		return
	}

	n.Say("=== deploy Bucket Intelligence (%s) ===", n.Name)

	// Written first and removed only once both services pass their health
	// waits, so any failure on the way, a die included, leaves it for the
	// next pass.
	if err := n.Files.Touch(ragRetry); err != nil {
		n.Warn("touch: cannot touch '%s': %s", ragRetry, strerror(err))
		n.Exit(1)
	}
	if code := sys.Catch(func() { deploy(n, ragRetry) }); code != 0 {
		n.Warn("WARNING: Bucket Intelligence (rag-embed, rag-engine) is not deployed and healthy.")
		n.Warn("         Piri and Ingot are not affected; the next reconcile pass retries it.")
		n.Exit(code)
	}
}

func deploy(n *node.Node, ragRetry string) {
	if !n.BaoIsUnsealed() {
		n.Die("OpenBao is sealed; run deploy-platform.sh first")
	}

	// ComposeApps reads apps.env, which deploy-apps renders into the tmpfs. A
	// reboot empties it, and the first reconcile pass after boot runs the
	// apps deploy that renders it again.
	if !n.Files.IsFile(node.SecretsDir + "/apps.env") {
		n.Die("%s/apps.env is missing; run deploy-apps.sh", node.SecretsDir)
	}

	// --- 1. Render ---------------------------------------------------------------

	n.Say("[1/3] Rendering the engine's secrets")
	// The engine's bearer token and answer-model key, in an env file of their
	// own rather than apps.env, so a change to them restarts the engine and
	// nothing else. Each read completes before anything is rendered, so a
	// missing secret ends the run instead of rendering an empty one.
	token := n.BaoGet("rag-engine", "engine_token")
	apiKey := n.BaoGet("rag-engine", "anthropic_api_key")
	n.Env.Set("RAG_ENGINE_TOKEN", token)
	n.Env.Set("RAG_ANTHROPIC_API_KEY", apiKey)
	rendered := false
	n.Mark(&rendered, n.RenderTemplate(n.NodeDir+"/apps/templates/rag-engine.env.tpl", node.SecretsDir+"/rag-engine.env"))
	n.Env.Unset("RAG_ENGINE_TOKEN")
	n.Env.Unset("RAG_ANTHROPIC_API_KEY")
	// Rendering compares by content, so a run that dies after this would see
	// no change on the next pass. Forgetting the recorded hash keeps the
	// engine marked changed until a run records it healthy.
	if rendered {
		rmF(n, n.StateDir+"/apps-rag-engine.sha256")
	}

	// --- 2. Pull -----------------------------------------------------------------

	n.Say("[2/3] Pulling images")
	n.StreamOK(n.ComposeApps("pull", "--quiet", "rag-embed", "rag-engine")...)

	// --- 3. Deploy ---------------------------------------------------------------

	// Same change detection as Ingot: --no-recreate alone would never apply a
	// new digest or a re-rendered env file to a running container. Each
	// service's hash is recorded once it is healthy, so a broken engine does
	// not recreate a healthy rag-embed on every retry.
	n.Say("[3/3] rag-embed, then rag-engine")

	embedHash := deployService(n, "rag-embed")
	// An engine started before the embedding model is loaded fails its first
	// sync, so the engine is neither started nor recreated until rag-embed is
	// healthy.
	n.WaitHealthy(n.ComposeApps, 300, "rag-embed")
	n.ConfigHashRecord("apps-rag-embed", embedHash)

	engineHash := deployService(n, "rag-engine")
	n.WaitHealthy(n.ComposeApps, 180, "rag-engine")
	n.ConfigHashRecord("apps-rag-engine", engineHash)

	rmF(n, ragRetry)
	n.Say("=== Bucket Intelligence deploy complete ===")
}

// deployService recreates a service whose image or definition changed, and
// starts one that did not. It returns the definition's hash, for the caller
// to record once the service is healthy.
func deployService(n *node.Node, service string) string {
	changed := false
	n.Mark(&changed, n.ImageDiffers(n.ComposeApps, service))
	hash := n.ComposeConfigHash(n.ComposeApps, service, "")
	n.Mark(&changed, n.ConfigChanged("apps-"+service, hash))
	if changed {
		n.StreamOK(n.ComposeApps("up", "-d", "--force-recreate", "--no-deps", service)...)
	} else {
		startUnchanged(n, service)
	}
	return hash
}

// startUnchanged starts a service whose image and definition match what was
// recorded. One that went unhealthy after it was recorded is recreated:
// --no-recreate would leave it as it is, the restart policy acts only when a
// container exits, and every retry would wait on the same broken container.
func startUnchanged(n *node.Node, service string) {
	r := n.Exec(sys.Cmd{Argv: n.ComposeApps("ps", "-aq", service), Stderr: n.Stderr})
	if !r.OK() {
		n.Die("could not list %s's container", service)
	}
	id := r.Out()
	state := ""
	if id != "" {
		s := n.Exec(sys.Cmd{Argv: []string{"docker", "inspect", "--type", "container",
			"-f", "{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}", id}, Stderr: n.Stderr})
		if !s.OK() {
			n.Die("could not inspect %s's container", service)
		}
		state = s.Out()
	}
	if strings.HasSuffix(state, " unhealthy") {
		n.Say("  %s: nothing changed, but it is %s and unhealthy; recreating it", service, strings.TrimSuffix(state, " unhealthy"))
		n.StreamOK(n.ComposeApps("up", "-d", "--force-recreate", "--no-deps", service)...)
	} else {
		n.Say("  %s: nothing changed", service)
		n.StreamOK(n.ComposeApps("up", "-d", "--no-recreate", "--no-deps", service)...)
	}
}

// rmF is rm -f under set -e: a file that cannot be removed stops the run.
func rmF(n *node.Node, p string) {
	if err := n.Files.Remove(p); err != nil {
		n.Warn("rm: cannot remove '%s': %s", p, strerror(err))
		n.Exit(1)
	}
}

// hasLine is grep -qx: whether a line of out is exactly want.
func hasLine(out, want string) bool {
	for _, l := range strings.Split(out, "\n") {
		if l == want {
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
