// Package resetapps is the port of reset-apps.sh: wipe Piri's and Ingot's
// state on a node, and keep everything that identifies the node. For staging.
// Production is refused unless --production is given, for a production stage
// that holds nothing worth keeping.
//
// Wiped: the ingot database, every Piri database (piri on a one-Piri node,
// piri_0, piri_1 and so on after the move to one Piri per volume), and the
// contents of each app's data directory. That is the blobs, Ingot's local
// state and the config `piri init` writes; the next init writes a fresh one
// and creates a new proof set, because it looks proof sets up in its own
// database.
//
// Kept: the control volume's OpenBao and its unseal token at
// /etc/fil-one/seal-token, every key, wallet and DID in the node's OpenBao,
// and the stored hilt-to-ingot delegation. The databases come back empty with
// the same roles and passwords, so nothing has to be rendered again: the
// deploy that provision-apps runs recreates them.
//
// This is the node half of an app reset. Central is reset after it, and the
// apps stay stopped here until then, with filone-reconcile.timer disabled so
// no pass starts them. usage has the rest.
package resetapps

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "reset-apps"

const (
	postgresContainer   = "filone-platform-postgres-1"
	appDatabasePattern  = `^(ingot|piri|piri_[0-9]+)$`
	reconcileTimer      = "filone-reconcile.timer"
	reconcileService    = "filone-reconcile.service"
	segmentsDestination = "/data/segments"
)

// usage is the script's header comment, which -h prints.
const usage = `Wipe Piri's and Ingot's state on a node, and keep everything that identifies
the node. For staging. Production is refused unless --production is
given, for a production stage that holds nothing worth keeping.

Wiped: the ingot database, every Piri database (piri on a one-Piri node,
piri_0, piri_1 and so on after the move to one Piri per volume), and the
contents of each app's data directory. That is the blobs, Ingot's local state
and the config ` + "`" + `piri init` + "`" + ` writes; the next init writes a fresh one and
creates a new proof set, because it looks proof sets up in its own database.

Kept: the control volume's OpenBao and its unseal token at
/etc/fil-one/seal-token, every key, wallet and DID in the node's OpenBao, and
the stored hilt-to-ingot delegation. The databases come back empty with the
same roles and passwords, so nothing has to be rendered again: the deploy
that provision-apps.sh runs recreates them.

This is the node half of an app reset. Central is reset after it, and the apps
stay stopped here until then, with filone-reconcile.timer disabled so no pass
starts them. To bring them back, the operator runs keygen.sh, which reissues
a Piri's delegation to sprue if SPRUE_DID changed, and onboarding-request.sh,
which prints a make onboard-appliance command for each Piri. Once central has
run those, provision-apps.sh starts the apps; it is the only script that lets
a Piri create a proof set, so a plain deploy-apps.sh leaves every Piri
refusing to start. Last, the operator enables the timer. infra-central's
docs/reset-apps.md covers central's side of the reset.

On a node whose Ingot keeps its catalog log on a filesystem of its own, bound
over the data directory's segments folder, that filesystem is not emptied. The
reset stops before it changes anything when it holds data.

Not touched either: blobs a Piri keeps in object storage instead of its data
directory.

Usage:
  scripts/host/reset-apps.sh [--yes]
  scripts/host/reset-apps.sh --production

--production allows the reset on the prod stage. The confirmation is always
asked for there: --yes is refused with it.
`

// Main runs reset-apps.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	assumeYes, production := false, false
	for _, arg := range args {
		switch arg {
		case "--yes":
			assumeYes = true
		case "--production":
			production = true
		case "-h", "--help":
			fmt.Fprint(h.Stdout, usage)
			h.Exit(0)
		default:
			n.Die("unknown argument: %s (usage: reset-apps.sh [--yes] | --production)", arg)
		}
	}

	n.Init()

	stage := n.Getenv("STAGE")
	switch stage {
	case "staging":
		if production {
			n.Die("--production is for the prod stage; this node's stage is '%s'", stage)
		}
	case "prod":
		if !production {
			n.Die("refusing to reset the apps on stage 'prod' without --production")
		}
		if assumeYes {
			n.Die("--yes is refused with --production; the confirmation is always asked for on prod")
		}
	default:
		n.Die("refusing to reset the apps on stage '%s'; only staging and prod can be reset", stage)
	}

	if !n.ContainerRunning(postgresContainer) {
		n.Die("%s is not running; run deploy-platform.sh first", postgresContainer)
	}

	// A reconcile pass that deployed apps halfway through would start Piri
	// against a database that is about to be dropped.
	n.TakeDeployLock()

	h.Say("=== reset apps (%s, %s) ===", n.Name, stage)

	// Every Piri on the box, whichever layout it runs, then Ingot. Read from
	// Docker so a stopped container counts too, which is what a rerun after a
	// failure finds.
	names := h.Exec(sys.Cmd{Argv: []string{"docker", "ps", "-a", "--format", "{{.Names}}"}, Stderr: h.Stderr})
	if !names.OK() {
		n.Die("could not list containers")
	}
	containerNames := strings.Split(names.Out(), "\n")
	var appContainers []string
	hasIngot := false
	for _, name := range containerNames {
		if piriContainer.MatchString(name) {
			appContainers = append(appContainers, name)
		}
		if name == "filone-ingot" {
			hasIngot = true
		}
	}
	sortPiris(appContainers)
	if hasIngot {
		appContainers = append(appContainers, "filone-ingot")
	}
	if len(appContainers) == 0 {
		n.Die("no filone-piri* or filone-ingot container on this box; nothing to reset")
	}

	// Where each data directory is on the host, read off the container before
	// it is stopped. The compose file is not asked: the containers are what
	// was deployed, and the checkout may already be ahead of them.
	dataDirs := map[string]string{}
	for _, container := range appContainers {
		destination := "/data/piri"
		if container == "filone-ingot" {
			destination = "/data"
		}
		sourceDir, ok := mountSource(n, container, destination)
		if !ok {
			n.Die("could not inspect %s", container)
		}
		if sourceDir == "" {
			n.Die("%s has nothing mounted at %s", container, destination)
		}
		dataDirs[container] = checkedDataDir(n, container, sourceDir)
	}

	// Ingot's catalog log, where it has a filesystem of its own. The emptying
	// below stays on the data directory's filesystem and would leave the log
	// behind, so a log with anything in it stops the reset here, before
	// anything is changed.
	if hasIngot {
		segmentsDir, ok := mountSource(n, "filone-ingot", segmentsDestination)
		if !ok {
			n.Die("could not inspect filone-ingot")
		}
		if segmentsDir != "" {
			leftover, ok := findFirst(n, segmentsDir)
			if !ok {
				n.Die("could not look in %s", segmentsDir)
			}
			if leftover != "" {
				n.Die("filone-ingot keeps its catalog log in %s, a mount of its own that this\n       reset does not empty, and it holds data (%s). Nothing was changed.", segmentsDir, leftover)
			}
		}
	}

	// The app databases that exist now. No docker exec here takes -i: the
	// shell version's loops read their lines from stdin, and an exec with
	// stdin attached would have swallowed the rest of them.
	dbs := h.Exec(sys.Cmd{Argv: []string{"docker", "exec", postgresContainer, "psql", "-U", "admin", "-d", "admin",
		"-v", "ON_ERROR_STOP=1", "-At", "-c",
		"SELECT datname FROM pg_database WHERE datname ~ '" + appDatabasePattern + "' ORDER BY datname"}, Stderr: h.Stderr})
	if !dbs.OK() {
		n.Die("could not list the databases in %s", postgresContainer)
	}
	databases := dbs.Out()

	h.Say("  containers to stop, and the data directories to empty:")
	for _, container := range appContainers {
		h.Say("    %s  %s", container, dataDirs[container])
	}
	h.Say("  databases to drop; provision-apps.sh recreates them empty:")
	if databases != "" {
		for _, db := range sys.Fields(databases) {
			h.Say("    %s", db)
		}
	} else {
		h.Say("    none left")
	}
	h.Say("  kept: OpenBao, the seal token, every key and wallet, the hilt proof")

	if !assumeYes {
		if !isTerminal(h.Stdin) {
			n.Die("no terminal to confirm on; pass --yes to reset without asking")
		}
		h.Say("")
		fmt.Fprintf(h.Stderr, "Type reset-%s to continue: ", stage)
		answer, ok := readLine(h.Stdin)
		if !ok {
			h.Exit(1)
		}
		if answer != "reset-"+stage {
			n.Die("not confirmed; nothing was changed")
		}
	}

	h.Say("[1/3] Stopping the apps")
	// Reconcile starts any app container that is not running, so it is kept
	// off until central is reset too. Disabled, so a reboot in between does
	// not start it again, and stopped whether or not it was enabled: a timer
	// started by hand without being enabled is active all the same. With the
	// deploy lock held no pass is past the point where it takes the lock, so
	// stopping the service cuts none off mid-deploy and cancels a retry
	// systemd queued after a failed one.
	if h.Quiet("systemctl", "is-enabled", "--quiet", reconcileTimer) {
		if !h.Quiet("systemctl", "disable", "--now", reconcileTimer) {
			n.Die("could not disable %s", reconcileTimer)
		}
		h.Say("  disabled %s", reconcileTimer)
	}
	if h.Quiet("systemctl", "is-active", "--quiet", reconcileTimer) {
		if h.Stream("systemctl", "stop", reconcileTimer) != 0 {
			n.Die("could not stop %s", reconcileTimer)
		}
		h.Say("  stopped %s", reconcileTimer)
	}
	h.Exec(sys.Cmd{Argv: []string{"systemctl", "stop", reconcileService}, Stdout: h.Stdout})
	if !n.StopApps() {
		h.Say("  the apps were already stopped")
	}
	// stop_apps on a lib.sh from before the move knew only filone-piri. Stop
	// the rest here, since emptying the directory of a running Piri corrupts
	// it.
	for _, container := range appContainers {
		if n.ContainerRunning(container) {
			h.Say("  stopping %s", container)
			if !h.Exec(sys.Cmd{Argv: []string{"docker", "stop", container}, Stderr: h.Stderr}).OK() {
				n.Die("could not stop %s", container)
			}
		}
	}

	h.Say("[2/3] Dropping the databases")
	// WITH (FORCE) terminates the remaining connections first. The apps are
	// stopped, so any left are a psql session someone forgot about.
	for _, database := range strings.Split(databases, "\n") {
		database = strings.Trim(database, " \t")
		if database == "" {
			continue
		}
		if h.Stream("docker", "exec", postgresContainer, "psql", "-U", "admin", "-d", "admin", "-v", "ON_ERROR_STOP=1",
			"--quiet", "-c", `DROP DATABASE IF EXISTS "`+database+`" WITH (FORCE)`) != 0 {
			n.Die("could not drop database %s", database)
		}
		h.Say("  dropped %s", database)
	}

	h.Say("[3/3] Emptying the data directories")
	// The directory itself stays: Docker refuses to start a Piri whose
	// directory is missing. lost+found belongs to a filesystem whose root is
	// emptied. Nothing is removed on another filesystem, a mount someone put
	// further down.
	for _, container := range appContainers {
		dataDir := dataDirs[container]
		if !emptyDir(n, dataDir) {
			n.Die("could not empty %s", dataDir)
		}
		h.Say("  emptied %s", dataDir)
	}

	h.Say("")
	h.Say("=== apps reset; they stay stopped ===")
	h.Say("filone-reconcile.timer is disabled, so nothing starts them early.")
	h.Say("Next: reset central (make reset-apps in infra-central), then:")
	h.Say("  1. scripts/host/keygen.sh")
	h.Say("  2. scripts/host/onboarding-request.sh, and run the make onboard-appliance")
	h.Say("     commands it prints in infra-central")
	h.Say("  3. scripts/host/provision-apps.sh")
	h.Say("     (not deploy-apps.sh: only provision-apps.sh lets a Piri create a proof set)")
	h.Say("  4. systemctl enable --now filone-reconcile.timer")
}

var piriContainer = regexp.MustCompile(`^filone-piri(-[0-9]+)?$`)

// sortPiris is `sort -V` on Piri container names, which differ only in their
// index: filone-piri, then filone-piri-0, filone-piri-1, filone-piri-10.
func sortPiris(names []string) {
	index := func(s string) (int, string) {
		rest := strings.TrimPrefix(s, "filone-piri")
		if rest == "" {
			return -1, ""
		}
		digits := strings.TrimPrefix(rest, "-")
		i, err := strconv.Atoi(digits)
		if err != nil || len(digits) > 18 {
			return 1 << 62, digits
		}
		return i, digits
	}
	sort.SliceStable(names, func(a, b int) bool {
		ia, da := index(names[a])
		ib, db := index(names[b])
		if ia != ib {
			return ia < ib
		}
		if len(da) != len(db) {
			// Equal numbers, more leading zeros first, as sort -V has it.
			return len(da) > len(db)
		}
		return da < db
	})
}

// mountSource is the host directory a container mounts at destination, read
// with docker inspect, or "" when it mounts nothing there; ok is false when
// docker failed, having said why on stderr.
func mountSource(n *node.Node, container, destination string) (string, bool) {
	r := n.Exec(sys.Cmd{Argv: []string{"docker", "inspect", "-f",
		`{{range .Mounts}}{{if eq .Destination "` + destination + `"}}{{.Source}}{{end}}{{end}}`, container},
		Stderr: n.Stderr})
	return r.Out(), r.OK()
}

// checkedDataDir is the host directory a container mounts its data from,
// resolved and checked before anything is deleted in it. Only the data roots
// of the two layouts pass: /mnt/fil-one on the cloud nodes, and
// /mnt/data/fil-one and /var/lib/fil-one (Ingot) on the bare-metal nodes, at a
// path IsAppDataDir accepts. The control volume is under the first root and
// holds Postgres and OpenBao, so it is refused by name.
func checkedDataDir(n *node.Node, container, sourceDir string) string {
	resolved, ok := readlinkF(n.Files, sourceDir)
	if !ok {
		n.Die("%s mounts %s, which does not resolve", container, sourceDir)
	}
	if resolved == "" || resolved == "/" {
		n.Die("%s mounts %s, which resolves to '%s'", container, sourceDir, resolved)
	}
	if !n.Files.IsDir(resolved) {
		n.Die("%s mounts %s, which is not a directory", container, resolved)
	}

	switch {
	case resolved == n.ControlDir || strings.HasPrefix(resolved, n.ControlDir+"/"):
		n.Die("%s mounts %s, on the control volume; refusing to empty it", container, resolved)
	case strings.HasPrefix(resolved, "/mnt/fil-one/"), strings.HasPrefix(resolved, "/mnt/data/fil-one/"),
		strings.HasPrefix(resolved, "/var/lib/fil-one/"):
	default:
		n.Die("%s mounts %s, outside /mnt/fil-one, /mnt/data/fil-one and /var/lib/fil-one; refusing to empty it", container, resolved)
	}
	if !n.IsAppDataDir(resolved) {
		n.Die("%s mounts %s, which is not named for an app; refusing to empty it", container, resolved)
	}
	return resolved
}

// readlinkF is readlink -f on the node's path p: every symlink resolved, an
// absolute one against the node's root, with every component but the last
// required to exist. ok is false when it cannot be resolved.
func readlinkF(files *sys.Files, p string) (string, bool) {
	if p == "" {
		return "", false
	}
	if !strings.HasPrefix(p, "/") {
		wd, err := os.Getwd()
		if err != nil {
			return "", false
		}
		p = files.Unroot(wd) + "/" + p
	}
	pending := strings.Split(p, "/")
	resolved := ""
	links := 0
	for len(pending) > 0 {
		c := pending[0]
		pending = pending[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			resolved = sys.TrimSuffixShortest(resolved, "/")
			continue
		}
		next := resolved + "/" + c
		fi, err := files.Lstat(next)
		if err != nil {
			// Only the last component may be missing.
			if sys.ErrNotExist(err) && len(remaining(pending)) == 0 {
				resolved = next
				continue
			}
			return "", false
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			if !fi.IsDir() && len(remaining(pending)) > 0 {
				return "", false
			}
			resolved = next
			continue
		}
		if links++; links > 40 {
			return "", false
		}
		target, err := files.Readlink(next)
		if err != nil {
			return "", false
		}
		target = files.Unroot(target)
		if strings.HasPrefix(target, "/") {
			resolved = ""
		}
		pending = append(strings.Split(target, "/"), pending...)
	}
	if resolved == "" {
		return "/", true
	}
	return resolved, true
}

// remaining is the components still to resolve that name something.
func remaining(pending []string) []string {
	var out []string
	for _, c := range pending {
		if c != "" && c != "." {
			out = append(out, c)
		}
	}
	return out
}

// findFirst is `find <dir> -mindepth 1 ! -name lost+found -print -quit`: the
// first path under dir, in a depth-first walk, whose name is not
// lost+found, or "" when there is none. ok is false when dir cannot be read,
// having said why on stderr as find does.
func findFirst(n *node.Node, dir string) (string, bool) {
	if _, err := n.Files.Stat(dir); err != nil {
		n.Warn("find: '%s': %s", dir, errText(err))
		return "", false
	}
	var walk func(d string) (string, bool)
	walk = func(d string) (string, bool) {
		names, err := n.Files.ReadDir(d)
		if err != nil {
			n.Warn("find: '%s': %s", d, errText(err))
			return "", false
		}
		for _, name := range names {
			p := strings.TrimSuffix(d, "/") + "/" + name
			if name != "lost+found" {
				return p, true
			}
			if fi, err := n.Files.Lstat(p); err == nil && fi.IsDir() {
				if found, ok := walk(p); found != "" || !ok {
					return found, ok
				}
			}
		}
		return "", true
	}
	return walk(dir)
}

// emptyDir is
//
//	find <dir> -xdev -mindepth 1 -maxdepth 1 ! -name lost+found \
//	  -exec rm -rf --one-file-system -- {} +
//
// every entry of dir but lost+found removed, without removing anything on
// another filesystem than its parent directory's: rm says it skipped such a
// directory, and the emptying fails.
func emptyDir(n *node.Node, dir string) bool {
	names, err := n.Files.ReadDir(dir)
	if err != nil {
		n.Warn("find: '%s': %s", dir, errText(err))
		return false
	}
	ok := true
	for _, name := range names {
		if name == "lost+found" {
			continue
		}
		if !removeOneFS(n, strings.TrimSuffix(dir, "/")+"/"+name, dir) {
			ok = false
		}
	}
	return ok
}

// removeOneFS is rm -rf --one-file-system on p, whose parent directory is
// parent.
func removeOneFS(n *node.Node, p, parent string) bool {
	fi, err := n.Files.Lstat(p)
	if err != nil {
		if sys.ErrNotExist(err) {
			return true
		}
		n.Warn("rm: cannot remove '%s': %s", p, errText(err))
		return false
	}
	if fi.IsDir() {
		devP, err1 := n.Files.Device(p)
		devParent, err2 := n.Files.Device(parent)
		if err1 == nil && err2 == nil && devP != devParent {
			n.Warn("rm: skipping '%s', since it's on a different device", p)
			return false
		}
		names, err := n.Files.ReadDir(p)
		if err != nil {
			n.Warn("rm: cannot remove '%s': %s", p, errText(err))
			return false
		}
		ok := true
		for _, name := range names {
			if !removeOneFS(n, p+"/"+name, p) {
				ok = false
			}
		}
		if !ok {
			return false
		}
	}
	if err := n.Files.Remove(p); err != nil {
		n.Warn("rm: cannot remove '%s': %s", p, errText(err))
		return false
	}
	return true
}

// readLine is `read -r answer`: a line from stdin with leading and trailing
// blanks trimmed. ok is false at the end of input before a newline, where
// read fails and errexit ends the script.
func readLine(r io.Reader) (string, bool) {
	var line []byte
	buf := make([]byte, 1)
	for {
		k, err := r.Read(buf)
		if k == 1 {
			if buf[0] == '\n' {
				return strings.Trim(string(line), " \t"), true
			}
			if buf[0] != 0 {
				line = append(line, buf[0])
			}
			continue
		}
		if err != nil {
			return strings.Trim(string(line), " \t"), false
		}
	}
}

// Terminal is what a test's stdin implements to stand in for a terminal.
type Terminal interface{ IsTerminal() bool }

// isTerminal is [ -t 0 ].
func isTerminal(r io.Reader) bool {
	if t, ok := r.(Terminal); ok {
		return t.IsTerminal()
	}
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// errText is the strerror text coreutils prints for err.
func errText(err error) string {
	var errno syscall.Errno
	if pe, ok := err.(*fs.PathError); ok {
		err = pe.Err
	}
	if e, ok := err.(syscall.Errno); ok {
		errno = e
		s := errno.Error()
		return strings.ToUpper(s[:1]) + s[1:]
	}
	return err.Error()
}
