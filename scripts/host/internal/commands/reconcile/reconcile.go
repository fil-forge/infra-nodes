// Package reconcile is the port of reconcile.sh: make the node match the ref
// it tracks. Deploy only what changed, and a project with a container that
// should be running and is not.
//
// Runs every five minutes from filone-reconcile.timer. This is how a change
// reaches a node: merge it, and within five minutes the node is running it.
//
// Deliberately narrow. It updates the checkout, works out which of the two
// compose projects the new commits touch, and calls the ordinary deploy
// commands. It creates nothing and prompts for nothing. The one secret it
// touches is the node's own host token, which it renews and never prints.
//
// It also deploys the apps when none has succeeded since boot. A reboot
// empties the tmpfs that holds their keys and rendered configs, and no Piri or
// Ingot can start without them.
//
// And it deploys a project with a container that should be running and is
// not, so a container stopped by hand, or removed, comes back within five
// minutes whether or not anything was merged. Stopping filone-reconcile.timer
// is how an operator keeps one down; docs/RUNBOOK.md says how.
//
// The ref it tracks is FILONE_GIT_REF in /etc/fil-one/node.conf, which is the
// only statement of it. Point a node at a feature branch by editing that file.
//
// reconcile.sh copied itself to /run and re-executed from the copy, because
// bash reads a script incrementally and the reset below replaces it. A Go
// binary is not read while it runs, so there is no copy. The deploys it starts
// are child processes of this binary (Host.Self), which inherit
// FILONE_DEPLOY_LOCK_HELD from TakeDeployLock and so run under this pass's
// lock.
package reconcile

import (
	"errors"
	"io"
	"regexp"
	"strings"
	"syscall"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "reconcile"

// CommitEnv names the variable scripts/host/reconcile.sh hands the pass the
// commit to check out in. Without it, as when the command is run by hand, the
// pass fetches and resolves FILONE_GIT_REF itself.
const CommitEnv = "FILONE_RECONCILE_COMMIT"

type pass struct {
	*node.Node
	after string
}

// Main runs a reconcile pass.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	n.Init()
	p := &pass{Node: n}

	ref := h.Env.Default("FILONE_GIT_REF", "main")

	n.Say("=== reconcile (%s) ===", n.Name)

	// Before the checkout is touched and until this command exits, so a
	// manual deploy started from a shell reads one revision from end to end.
	// The deploy commands below take the same lock when they are run on their
	// own.
	n.TakeDeployLock()

	// Report Postgres's WAL position first, so that a pass that fails later,
	// in the fetch, a token renewal or a deploy, still measures it. It only
	// reads, warns instead of failing, and bounds both psql and its Docker
	// calls.
	n.StampPostgresWAL()

	// And the WAL archiver's state, on a node that archives, for the same
	// reason: it only reads and warns.
	n.StampPostgresArchive()

	// --- 1. Update the checkout ---------------------------------------------

	// Refuse to clobber hand edits. The reset below would discard uncommitted
	// changes to tracked files without saying so, and a node someone is
	// debugging on is exactly where that hurts. Untracked files are left
	// alone on purpose.
	if n.Stream(p.git("diff", "--quiet")...) != 0 || n.Stream(p.git("diff", "--cached", "--quiet")...) != 0 {
		r := n.Exec(sys.Cmd{Argv: p.git("status", "--short", "--untracked-files=no"), Stdout: n.Stderr, Stderr: n.Stderr})
		if !r.OK() {
			n.Exit(r.Code)
		}
		n.Die("%s has uncommitted changes to tracked files; not reconciling", n.Checkout)
	}

	before := n.Out(p.git("rev-parse", "HEAD")...)
	if commit := h.Env.Get(CommitEnv); commit != "" {
		// Started by scripts/host/reconcile.sh, which fetched, resolved the
		// ref to this commit and verified that this binary was built from it.
		// Resolving the ref again here could land on a later commit, one this
		// binary was not built from.
		n.StreamOK(p.git("reset", "--quiet", "--hard", commit)...)
	} else {
		n.StreamOK(p.git("fetch", "--quiet", "--tags", "--force", "origin")...)
		// origin/<ref> for a branch. A tag or a commit sha has no origin/
		// prefix, and the fetch above brought both local, so fall back to the
		// bare ref.
		if !n.Exec(sys.Cmd{Argv: p.git("reset", "--quiet", "--hard", "origin/"+ref), Stdout: n.Stdout, Stderr: io.Discard}).OK() {
			n.StreamOK(p.git("reset", "--quiet", "--hard", ref)...)
		}
	}
	p.after = n.Out(p.git("rev-parse", "HEAD")...)

	if before == p.after {
		n.Say("  already at %s", short(p.after))
	} else {
		n.Say("  %s -> %s", short(before), short(p.after))
	}

	// --- 2. Reconcile the systemd units -------------------------------------

	n.SyncSystemdUnits()

	// The staging appliance uses the host's Caddy. Its snippet is imported
	// directly from this checkout, so a changed snippet takes effect only
	// after the combined host configuration validates and caddy-guppy
	// reloads.
	if n.Env.Default("FILONE_HOST_CADDY", "false") == "true" && before != p.after &&
		hasLine(p.changedFiles(before, p.after), "nodes/"+n.Name+"/platform/config/caddy/host-caddy.caddy") {
		n.StreamOK(n.Self, "reload-staging-host-caddy")
	}

	// --- 3. Work out what changed --------------------------------------------

	// The shared helpers and the node's own non-secret configuration feed
	// both projects, so a change to either deploys both.
	sharedPaths := `^scripts/host/|^nodes/` + n.Name + `/node\.env$`

	deployPlatform := p.projectIsStale("platform", sharedPaths+`|^nodes/`+n.Name+`/platform/`)
	deployApps := p.projectIsStale("apps", sharedPaths+`|^nodes/`+n.Name+`/apps/`)
	// A reboot empties the tmpfs that holds the rendered secrets, and Docker
	// cannot start a Piri or Ingot without them. No commit changed, so the
	// staleness check above sees nothing to do. The marker lives on the same
	// tmpfs and is written only by an apps deploy that finished healthy.
	if !deployApps && !n.Files.Exists(node.AppsDeployedMarker) {
		n.Say("  no apps deploy has succeeded since boot")
		deployApps = true
	}
	// A container that should be running and is not: stopped by hand, killed,
	// or removed. No commit changed, so nothing above notices, and Docker's
	// restart policy never starts a container someone stopped. The deploy
	// commands start it the way they start one on any pass; for a Piri or
	// Ingot that means rendering their keys and config first. Bucket
	// Intelligence's two are deploy-rag's.
	if !deployPlatform {
		if stopped := p.stoppedServices("platform"); stopped != "" {
			p.logStopped("platform", stopped)
			deployPlatform = true
		}
	}
	if !deployApps {
		coreServices := n.AppsCoreServices()
		if stopped := p.stoppedServices("apps", coreServices...); stopped != "" {
			p.logStopped("apps", stopped)
			deployApps = true
		}
	}
	// Left by a Bucket Intelligence deploy that did not finish healthy, so
	// the engine is retried without waiting for a commit. With no apps commit
	// to deploy, the retry is deploy-rag alone, which never starts, stops or
	// recreates a Piri or Ingot. A full apps deploy runs deploy-rag itself.
	retryRag := false
	if !deployApps && n.Files.Exists(n.StateDir+"/rag-retry") {
		n.Say("  Bucket Intelligence has a deploy to retry")
		retryRag = true
	}
	// The same for the import service, whose deploy-import never starts,
	// stops or recreates any other container either.
	retryImport := false
	if !deployApps && n.Files.Exists(n.StateDir+"/import-retry") {
		n.Say("  the import service has a deploy to retry")
		retryImport = true
	}

	// --- 4. Renew the local OpenBao token ------------------------------------

	// Every pass, including a pass that deploys nothing, because a node can go
	// days without a platform commit and the token's period is shorter than
	// that. While OpenBao's container is not running, both renewals are left
	// to the platform deploy this pass makes to start it, which renews once
	// OpenBao is up. A renewal here would fail the pass before that deploy
	// could run.
	if n.ContainerRunning(node.BaoContainer) {
		n.RenewBaoToken()

		// After the host token, so a node that has no region token yet still
		// keeps its host token alive. Every five minutes against a 72h period,
		// which leaves plenty of room: a reconcile stalled for three days is
		// already alarmed through deploy_last_success_timestamp.
		n.RenewIngotRegionkeyToken()

		// WAL-G's config lives on tmpfs, so after a reboot nothing else would
		// put it back until the next platform deploy, and archive_command
		// fails without it. Only on a node that archives. A failure only
		// warns, so it cannot hold up the deploys below.
		n.RefreshWalgConfig()
	}

	// --- 5. Deploy ------------------------------------------------------------

	// A child of this binary, which inherits the deploy lock through
	// FILONE_DEPLOY_LOCK_HELD.
	//
	// A failed platform deploy does not skip the apps. A platform service
	// that is broken until someone steps in, an Alloy with a bad config say,
	// must not keep every Piri and Ingot down with it. Where what failed is
	// something the apps need, OpenBao or Postgres, the apps deploy fails on
	// its own. The pass still fails at the end, so it is retried and stamps
	// no success.
	platformFailed := false
	if deployPlatform {
		n.Say("==> deploying platform")
		if n.Stream(n.Self, "deploy-platform") != 0 {
			n.Warn("WARNING: the platform deploy failed; deploying the apps anyway")
			platformFailed = true
		}
	}

	if deployApps {
		n.Say("==> deploying apps")
		n.StreamOK(n.Self, "deploy-apps")
	} else {
		// A failure is logged as a warning and leaves the marker for the next
		// pass. It does not fail this one: Piri and Ingot are not involved.
		if retryRag {
			n.Say("==> retrying Bucket Intelligence")
			n.Stream(n.Self, "deploy-rag")
		}
		if retryImport {
			n.Say("==> retrying the import service")
			n.Stream(n.Self, "deploy-import")
		}
	}

	if !deployPlatform && !deployApps && !retryRag && !retryImport {
		n.Say("  nothing to deploy")
	}

	// An import replica whose healthcheck fails keeps running, out of the
	// load balancer's rotation, and Docker's restart policy acts only on a
	// process that exits. Every pass that did not run deploy-import, which
	// does the same itself, restarts each unhealthy replica alone, with no
	// commit or retry marker needed. Only with IMPORT_SERVICE_REPLICAS set:
	// the single process carries the same compose label and is left to its
	// deploy, which recreates it. A failure is a warning, as for the
	// service's retry: Piri and Ingot are not involved.
	if replicas, _ := n.ImportServiceReplicas(n.Getenv("IMPORT_SERVICE_REPLICAS")); !deployApps && !retryImport && replicas != "" {
		ids, ok := n.ImportServiceContainers()
		var unhealthy []string
		if ok {
			unhealthy, ok = n.UnhealthyContainers(ids...)
		}
		if ok {
			ok = n.RestartUnhealthy("import-service", unhealthy...)
		}
		if !ok {
			n.Warn("WARNING: could not restart the import service's unhealthy replicas. See above.")
		}
	}

	p.guardImportFirewall()

	if platformFailed {
		n.Die("the platform deploy failed; its output above says why")
	}

	// Stamped on every pass that gets this far, including a pass that
	// deployed nothing. That is what makes it a deadman: the metric goes
	// stale when the node stops reconciling, whether or not anyone was
	// shipping.
	n.StampDeploySuccess("reconcile")

	// Every pass, so a write whose snapshot failed, or one made by a command
	// that does not ask for a snapshot itself, goes up within five minutes
	// rather than at the next daily run.
	n.RequestOpenbaoSnapshot()
	// The same for the Postgres base backups: the timer follows versions.env,
	// and an archive with no base backup yet gets one.
	n.SyncPostgresBackups()
	n.Say("=== reconcile complete ===")
}

// guardImportFirewall runs on every pass on a node where the import service
// has a container, or has come up healthy, whose deploy records its
// configuration hash. Its port is open to every address whenever its firewall
// table is gone, and deploy-import loads the table only when it runs. The
// container counts as well as the hash because a deploy forgets the hash as
// soon as it renders a changed file, so a render or pull that fails after
// that leaves the old container running without one. When Docker cannot say
// whether the container exists, the hash alone decides.
//
// import-firewall loads nothing when the table matches the list. A failure
// that leaves the table loaded, such as a refused edit to the list, is a
// warning, as for the service's own deploy: the loaded table stays in force
// as it is, which is the last list applied unless its client set was changed
// by hand, and Piri and Ingot are not involved. A failure that leaves no table
// stops the service, so its port is never open to every address. That fires
// the container alert, and the retry marker has the next pass run
// deploy-import, which loads the table before it starts the service again.
// The service is stopped before the marker is written, so a marker that
// cannot be written still leaves the port closed. A node set back to
// placeholders has no container, since deploy-import removes it, and there is
// nothing to stop. With IMPORT_SERVICE_REPLICAS set, the port is the load
// balancer's, filone-import-lb, and the replicas publish nothing. Both names
// are in nodes/<node>/apps/compose.yml.
func (p *pass) guardImportFirewall() {
	n := p.Node
	deployed := n.Files.Exists(n.StateDir+"/apps-import-service.sha256") ||
		n.ContainerExists("filone-import-service") == 0 || n.ContainerExists("filone-import-lb") == 0
	if !deployed || n.Stream(n.Self, "import-firewall") == 0 {
		return
	}
	if n.Stream(n.Self, "import-firewall", "loaded") == 0 {
		n.Warn("WARNING: the import service's firewall table could not be applied; the loaded table stays in force as it is. import-firewall.sh status says what it admits. See above.")
		return
	}
	n.Warn("WARNING: the import service's firewall table is gone and could not be loaded; stopping the import service so its port is not open to every address. See above.")
	// Whichever publishes the port: the single process, or the load balancer
	// when replicas run. Only one of the two exists outside a deploy.
	for _, container := range []string{"filone-import-service", "filone-import-lb"} {
		switch n.ContainerExists(container) {
		case 0:
			if !n.Exec(sys.Cmd{Argv: []string{"docker", "stop", container}, Stderr: n.Stderr}).OK() {
				n.Die("could not stop %s, whose port is open to every address", container)
			}
		case 1:
			n.Say("  %s does not exist; nothing to stop", container)
		default:
			n.Die("could not ask Docker whether %s exists, whose port may be open to every address", container)
		}
	}
	retry := n.StateDir + "/import-retry"
	if err := n.Files.Touch(retry); err != nil {
		n.Warn("touch: cannot touch '%s': %s", retry, strerror(err))
		n.Die("could not write %s, which has the next pass load the firewall table", retry)
	}
}

// git is a git command line in the checkout.
func (p *pass) git(args ...string) []string {
	return append([]string{"git", "-C", p.Checkout}, args...)
}

// changedFiles is `git diff --name-only <from> <to>` read through a process
// substitution: its status is not looked at, its stderr passes through.
func (p *pass) changedFiles(from, to string) []string {
	r := p.Exec(sys.Cmd{Argv: p.git("diff", "--name-only", from, to), Stderr: p.Stderr})
	return strings.Split(string(r.Stdout), "\n")
}

// deployedRev is the revision a project was last deployed from, compared per
// project rather than against the checkout's previous HEAD. A deploy that
// failed leaves its revision unrecorded, so the next pass sees the same work
// still to do; diffing HEAD to HEAD would report nothing and stamp the pass a
// success.
//
// None for a recorded revision this repository no longer has, after a
// force-push or a gc. That deploys the project, which is the safe way to be
// wrong; diffing against a missing object fails the pass instead.
func (p *pass) deployedRev(project string) string {
	rev, _ := p.Files.ReadString(p.RevisionsDir + "/" + project)
	if rev == "" {
		return ""
	}
	if !p.Quiet(p.git("cat-file", "-e", rev+"^{commit}")...) {
		return ""
	}
	return rev
}

// projectIsStale reports whether a project has commits to deploy: no
// deployed revision, or a file matching pattern (an extended regular
// expression, as grep -E reads it) changed since the deployed one.
func (p *pass) projectIsStale(project, pattern string) bool {
	base := p.deployedRev(project)
	if base == "" {
		p.Say("  %s has no deployed revision to compare against", project)
		return true
	}
	if base == p.after {
		return false
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return false
	}
	files := p.changedFiles(base, p.after)
	// The last element is what follows the final newline, which grep never
	// reads as a line.
	matched := false
	for i, f := range files {
		if i == len(files)-1 && f == "" {
			break
		}
		if re.MatchString(f) {
			matched = true
			break
		}
	}
	if !matched {
		return false
	}
	p.Say("  %s changed since %s", project, short(base))
	return true
}

// stoppedServices is $(stopped_services ...) under set -e: a failure ends the
// pass with status 1.
func (p *pass) stoppedServices(project string, services ...string) string {
	stopped, ok := p.StoppedServices(project, services...)
	if !ok {
		p.Exit(1)
	}
	return stopped
}

// logStopped says why a project deploys: one line per service that should be
// running and is not, `<service> <state>` as StoppedServices gives it.
func (p *pass) logStopped(project, stopped string) {
	for _, line := range strings.Split(stopped, "\n") {
		// read -r service state: the first word, and the rest.
		line = strings.Trim(line, " \t")
		service, state, _ := strings.Cut(line, " ")
		state = strings.TrimLeft(state, " \t")
		if state == "missing" {
			p.Say("  %s: %s has no container; deploying %s to start it", project, service, project)
		} else {
			p.Say("  %s: %s is not running (%s); deploying %s to start it", project, service, state, project)
		}
	}
}

// short is ${rev:0:8}.
func short(rev string) string {
	if len(rev) > 8 {
		return rev[:8]
	}
	return rev
}

// hasLine is grep -qx: whether a line of output is exactly want.
func hasLine(lines []string, want string) bool {
	for i, l := range lines {
		if i == len(lines)-1 && l == "" {
			break
		}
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
