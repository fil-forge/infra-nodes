package node

import (
	"regexp"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// --- Piri and Ingot ----------------------------------------------------------

// ContainerExists is container_exists, for the containers a platform deploy
// has to take down before it touches anything underneath them, and bring
// back once it is done: Ingot and every Piri.
//
// By container name rather than through ComposeApps, because the apps
// project takes an --env-file that does not exist until provision-apps.sh has
// run and compose refuses to start without it. A node that has never
// deployed apps still has to be able to deploy the platform.
//
// Returns 0 when the container exists, 1 when Docker says there is no such
// container, and 2 when Docker did not answer, so a caller that has to act on
// a container can tell a missing one from a daemon it could not reach. Typed,
// so an image or network of the same name does not count.
func (n *Node) ContainerExists(container string) int {
	r := n.Cmd("docker", "inspect", "--type", "container", container)
	if r.OK() {
		return 0
	}
	if strings.Contains(sys.TrimNewlines(string(r.Stderr)), "No such container") {
		return 1
	}
	return 2
}

// ContainerRunning is container_running.
func (n *Node) ContainerRunning(container string) bool {
	return libOrEcho(n.Cmd("docker", "inspect", "-f", "{{.State.Running}}", container), "false") == "true"
}

// StopApps is stop_apps. Ingot first: it writes through to Piri, so it
// should not outlive it. Returns false when there was nothing to stop, so a
// caller can tell a node whose apps it took down from one that has never
// deployed them. Records what it stopped in StoppedApps, for StartApps.
//
// Every caller asks it in a condition, where bash turns errexit off, so a
// Docker that cannot list the containers leaves Ingot alone to stop, after
// PiriContainers has said so.
func (n *Node) StopApps() bool {
	stopped := false
	var piris []string
	sys.Catch(func() { piris = n.PiriContainers() })
	for _, container := range append([]string{"filone-ingot"}, piris...) {
		if !n.ContainerRunning(container) {
			continue
		}
		n.Say("  stopping %s", container)
		if !n.Exec(sys.Cmd{Argv: []string{"docker", "stop", container}, Stderr: n.Stderr}).OK() {
			n.Die("could not stop %s", container)
		}
		n.StoppedApps += " " + container
		stopped = true
	}
	return stopped
}

// StartApps is start_apps. Piri first, the same order in reverse: Ingot
// started against a Piri that is still coming up produces a burst of
// failures for no reason. Only what StopApps stopped: a Piri that was already
// down, such as one whose volume is not mounted, stays down, and is
// deploy-apps.sh's to report.
func (n *Node) StartApps() {
	containers := append(sys.Fields(strings.Replace(n.StoppedApps, "filone-ingot", "", 1)), "filone-ingot")
	for _, container := range containers {
		if !strings.Contains(" "+n.StoppedApps+" ", " "+container+" ") {
			continue
		}
		n.Say("  starting %s", container)
		if !n.Exec(sys.Cmd{Argv: []string{"docker", "start", container}, Stderr: n.Stderr}).OK() {
			n.Die("could not start %s", container)
		}
	}
}

// --- Staging's move to PostgreSQL 18 -------------------------------------------

var libAppDataService = regexp.MustCompile(`^piri(-[0-9]+)?$`)

// RequireResetForPostgres18 is require_reset_for_postgres_18. Temporary.
// Remove this, its call in deploy-platform and its tests when the Alpine
// cluster is deleted, as the runbook's last step of the move says;
// docs/decisions/2026-12-staging-postgres-18.md says why it is here.
//
// staging/eu-central-3's compose.yml binds Postgres to a new directory, where
// the image initialises an empty cluster. A platform deploy that started it
// under Piris and Ingot that still hold their data directories would bring
// them back on that empty cluster with their old state: each Piri with a
// config naming a proof set its database has no record of, Ingot with a
// catalog log its database knows nothing of. So until the new cluster exists,
// a platform deploy on staging is refused, before it stops or starts
// anything, while any app data directory holds data. reset-apps.sh empties
// them. The old cluster keeps running until then.
//
// It returns at once on every other node, and on staging once the new cluster
// exists and the Postgres container does not bind the Alpine cluster's
// directory. A new cluster left behind by a rollback does not count while the
// Alpine container is there; with no Postgres container at all it would,
// which is why the runbook's rollback deletes it.
func (n *Node) RequireResetForPostgres18() {
	if n.Name != "staging/eu-central-3" {
		return
	}
	if n.Files.NonEmpty(n.Postgres18Dir + "/18/docker/PG_VERSION") {
		switch n.ContainerExists("filone-platform-postgres-1") {
		case 0:
			r := n.Exec(sys.Cmd{Argv: []string{"docker", "inspect", "-f", "{{range .Mounts}}{{println .Source}}{{end}}",
				"filone-platform-postgres-1"}, Stderr: n.Stderr})
			if !r.OK() {
				n.Die("could not inspect filone-platform-postgres-1")
			}
			alpine := false
			for _, m := range strings.Split(r.Out(), "\n") {
				if m == n.PostgresAlpineDir {
					alpine = true
				}
			}
			if !alpine {
				return
			}
		case 1:
			return
		default:
			n.Die("could not ask Docker whether filone-platform-postgres-1 exists")
		}
	}

	// Every Piri's directory at /data/piri, and Ingot's at /data, from the
	// checkout's compose.yml, the same directories reset-apps.sh empties.
	r := n.libComposeConfigNoInterpolate("apps")
	if !r.OK() {
		n.Die("could not read nodes/%s/apps/compose.yml", n.Name)
	}
	dirs, ok := n.libDataDirsOf(r.Stdout, func(name string) (string, bool) {
		switch {
		case libAppDataService.MatchString(name):
			return "/data/piri", true
		case name == "ingot":
			return "/data", true
		}
		return "", false
	}, "")
	if !ok {
		n.Die("could not read the apps' data directories from compose.yml")
	}
	if len(dirs) == 0 {
		n.Die("nodes/%s/apps/compose.yml names no app data directory", n.Name)
	}

	// A missing directory counts as holding data: it may be a volume that is
	// not mounted, and reset-apps.sh empties directories but never removes
	// them.
	held := ""
	for _, line := range strings.Split(strings.Join(dirs, "\n"), "\n") {
		dir := strings.Trim(line, " \t")
		if !n.Files.IsDir(dir) {
			held += "\n         " + dir + " (missing)"
			continue
		}
		names, err := n.Files.ReadDir(dir)
		if err != nil {
			n.Warn("find: '%s': Permission denied", dir)
			n.Die("could not look in %s", dir)
		}
		for _, name := range names {
			if name != "lost+found" {
				held += "\n         " + dir
				break
			}
		}
	}
	if held != "" {
		n.Die("Postgres moves to the PostgreSQL 18 cluster in %s, which holds\n       none of the apps' data, and these app data directories still hold data or are missing:%s\n       Nothing was changed, and the old cluster keeps running. Reset the apps\n       first: docs/RUNBOOK.md, \"Move staging's Postgres to PostgreSQL 18\".", n.Postgres18Dir, held)
	}
}
