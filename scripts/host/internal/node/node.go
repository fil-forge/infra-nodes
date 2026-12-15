// Package node is the port of scripts/host/lib.sh and the libraries it
// sources (lib/openbao.sh, lib/walg.sh, lib/estate.sh): what every host
// command shares about the node it runs on.
//
// A bash function foo_bar is the method (*Node).FooBar. One that answers
// through its exit status returns a bool; one called for what it prints
// returns a string; die is Die. Global variables of lib.sh are fields of Node,
// and the node's node.conf and node.env values live in the Host's Env, where
// templates and child processes read them, as bash exported them.
package node

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Fixed paths and names, lib.sh's globals. Paths are the node's; Files maps
// them under a test root.
const (
	SecretsDir         = "/run/fil-one/secrets"
	AppsDeployedMarker = "/run/fil-one/apps-deployed"
	SealTokenFile      = "/etc/fil-one/seal-token"
	BaoTokenFile       = "/etc/fil-one/bao-token"
	BaoContainer       = "filone-openbao"
	BaoSocketDir       = "/run/fil-one/bao"
	BaoMount           = "filone"
	ImportPKIMount     = "import-pki"
	ImportCAIssuer     = "import-ca-issuer"
	NodeConf           = "/etc/fil-one/node.conf"
	SystemdDir         = "/etc/systemd/system"

	DefaultControlDir = "/mnt/fil-one/control"
	DefaultDataDir    = "/mnt/fil-one/data"
	DefaultLockFile   = "/run/fil-one/deploy.lock"
	DeployLockWait    = 3600 * time.Second

	DefaultPostgres18Dir     = "/var/lib/fil-one/postgresql"
	DefaultPostgresAlpineDir = "/var/lib/fil-one/postgres"
)

// Node is a host command's view of the node: the Host it runs on and what
// filone_init worked out.
type Node struct {
	*sys.Host

	// From node.conf and node.env, set by Init.
	Name     string // FILONE_NODE
	Checkout string // FILONE_CHECKOUT
	NodeDir  string // FILONE_NODE_DIR

	ControlDir   string // FILONE_CONTROL_DIR, node.env may move it
	DataDir      string // FILONE_DATA_DIR, node.env may move it
	StateDir     string // FILONE_STATE_DIR
	MetricsDir   string // FILONE_METRICS_DIR
	RevisionsDir string // FILONE_REVISIONS_DIR

	RegionKeyName string    // FILONE_REGIONKEY_NAME
	DeployStart   time.Time // FILONE_DEPLOY_START

	// DeployLockFile is FILONE_DEPLOY_LOCK_FILE, which a test moves.
	DeployLockFile string
	// DeployLockWait is how long TakeDeployLock waits.
	DeployLockWait time.Duration

	// StoppedApps is FILONE_STOPPED_APPS: the containers StopApps stopped,
	// each after a space, for StartApps.
	StoppedApps string

	// Postgres18Dir and PostgresAlpineDir are FILONE_POSTGRES_18_DIR and
	// FILONE_POSTGRES_ALPINE_DIR, which RequireResetForPostgres18 watches.
	// Neither is taken from the environment, which could switch the check
	// off; a test sets them.
	Postgres18Dir     string
	PostgresAlpineDir string

	// Backup is what LoadBackupTarget read: lib.sh's backup_* variables.
	Backup BackupTarget
	// S3PutStatus and S3PutError are S3_PUT_STATUS and S3_PUT_ERROR, what
	// S3PutFile's last refused put answered.
	S3PutStatus string
	S3PutError  string

	// unlock releases the deploy lock this process took, if any.
	unlock func()
}

// New is a Node on h before Init: the defaults lib.sh sets when sourced.
func New(h *sys.Host) *Node {
	return &Node{
		Host:           h,
		ControlDir:     DefaultControlDir,
		DataDir:        DefaultDataDir,
		DeployLockFile: h.Env.Default("FILONE_DEPLOY_LOCK_FILE", DefaultLockFile),
		DeployLockWait: DeployLockWait,

		Postgres18Dir:     DefaultPostgres18Dir,
		PostgresAlpineDir: DefaultPostgresAlpineDir,
	}
}

// Getenv is a node.env or environment value.
func (n *Node) Getenv(k string) string { return n.Env.Get(k) }

// SourceEnvFile sets every assignment in a sourced shell file into the Env,
// as `set -a; . file; set +a` does.
func (n *Node) SourceEnvFile(path string) error {
	data, err := n.Files.Read(path)
	if err != nil {
		return err
	}
	kv, err := sys.ParseEnvFile(string(data))
	if err != nil {
		return err
	}
	for _, p := range kv {
		n.Env.Set(p[0], p[1])
	}
	return nil
}

// Init is filone_init: load /etc/fil-one/node.conf and the node's own
// node.env, and check that the box agrees with the checkout about which node
// it is. A node running another node's configuration would render another
// node's hostnames into its certificates and register the wrong URL with
// sprue, so this is worth failing on.
func (n *Node) Init() {
	if n.UID != 0 {
		n.Die("must run as root")
	}
	if !n.Files.IsFile(NodeConf) {
		n.Die("/etc/fil-one/node.conf is missing; cloud-init did not finish")
	}
	if err := n.SourceEnvFile(NodeConf); err != nil {
		n.Die("/etc/fil-one/node.conf: %v", err)
	}
	if n.Getenv("FILONE_NODE") == "" {
		n.Die("FILONE_NODE not set in /etc/fil-one/node.conf")
	}
	if n.Getenv("FILONE_CHECKOUT") == "" {
		n.Die("FILONE_CHECKOUT not set in /etc/fil-one/node.conf")
	}
	n.Name = n.Getenv("FILONE_NODE")
	n.Checkout = n.Getenv("FILONE_CHECKOUT")
	n.NodeDir = n.Checkout + "/nodes/" + n.Name
	if !n.Files.IsDir(n.NodeDir) {
		n.Die("no directory for node '%s' at %s", n.Name, n.NodeDir)
	}

	hostNode := n.Name
	if err := n.SourceEnvFile(n.NodeDir + "/node.env"); err != nil {
		n.Die("%s/node.env: %v", n.NodeDir, err)
	}
	if n.Getenv("FILONE_NODE") != hostNode {
		n.Die("node.env says node '%s' but this box is '%s'", n.Getenv("FILONE_NODE"), hostNode)
	}
	n.ControlDir = n.Env.Default("FILONE_CONTROL_DIR", DefaultControlDir)
	n.DataDir = n.Env.Default("FILONE_DATA_DIR", DefaultDataDir)

	// Before the mkdir below, which would otherwise create the state directory
	// on the root disk under an empty mountpoint.
	if !n.IsMounted(n.ControlDir) {
		n.Die("the control volume is not mounted at %s; refusing to run.\n       'findmnt %s' and 'lsblk -f' show what is attached.", n.ControlDir, n.ControlDir)
	}

	n.StateDir = n.ControlDir + "/state"
	n.MetricsDir = n.StateDir + "/metrics"
	n.RevisionsDir = n.StateDir + "/revisions"
	n.Env.Set("FILONE_CONTROL_DIR", n.ControlDir)
	n.Env.Set("FILONE_DATA_DIR", n.DataDir)
	n.Env.Set("FILONE_STATE_DIR", n.StateDir)

	n.RequireStateMount()

	for _, d := range []string{n.StateDir, n.MetricsDir} {
		if err := n.Files.MkdirAll(d, 0o755); err != nil {
			n.Die("could not create %s: %v", d, err)
		}
	}
	for _, d := range []string{SecretsDir, BaoSocketDir} {
		if err := n.Files.InstallDir(d, 0o700); err != nil {
			n.Die("could not create %s: %v", d, err)
		}
	}

	n.RegionKeyName = "region-" + n.Getenv("REGION_LABEL")
	n.DeployStart = n.Now()
}

// IsMounted is is_mounted: whether a directory exists on a filesystem other
// than the root one. fstab mounts the volumes nofail, so a volume that does
// not attach leaves an empty directory on the root disk.
func (n *Node) IsMounted(dir string) bool {
	dev, err := n.Files.Device(dir)
	if err != nil {
		return false
	}
	root, err := n.Files.Device("/")
	return err == nil && dev != root
}

// IsMountRoot is is_mount_root: whether a directory is on another filesystem
// than its parent, as a ZFS dataset's mountpoint is.
func (n *Node) IsMountRoot(dir string) bool {
	dev, err1 := n.Files.Device(dir)
	parent, err2 := n.Files.Device(parentDir(dir))
	return err1 == nil && err2 == nil && dev != parent
}

func parentDir(p string) string {
	p = strings.TrimRight(p, "/")
	i := strings.LastIndex(p, "/")
	switch {
	case i < 0:
		return "."
	case i == 0:
		return "/"
	}
	return p[:i]
}

// RequireStateMount is require_state_mount: refuse to run on a node whose
// node.env sets FILONE_STATE_DIR_IS_MOUNT=true while the state directory is
// not a mount point of its own.
func (n *Node) RequireStateMount() {
	v, set := n.Env.Lookup("FILONE_STATE_DIR_IS_MOUNT")
	if !set {
		v = "false"
	}
	switch v {
	case "false":
		return
	case "true":
	default:
		n.Die("FILONE_STATE_DIR_IS_MOUNT is '%s' in %s/node.env;\n       it must be true or false.", v, n.NodeDir)
	}
	if !(n.Files.IsDir(n.StateDir) && n.IsMountRoot(n.StateDir)) {
		n.Die("the state directory %s is not a mount point; refusing to run.\n       'findmnt %s' shows what is mounted there, and\n       'zfs list -o name,mounted,mountpoint' which dataset is not.", n.StateDir, n.StateDir)
	}
}

// --- systemd ---------------------------------------------------------------

var serviceInCgroup = regexp.MustCompile(`/([^/\s]+\.service)`)

// CurrentServiceUnit is current_service_unit: the service unit this process
// runs inside, from the last line of /proc/self/cgroup, or "" when it was
// started from a shell.
func (n *Node) CurrentServiceUnit() string {
	data, err := n.Files.Read("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	lines := sys.Lines(string(data))
	if len(lines) == 0 {
		return ""
	}
	m := serviceInCgroup.FindStringSubmatch(lines[len(lines)-1])
	if m == nil {
		return ""
	}
	return m[1]
}

// SyncSystemdUnits is sync_systemd_units: install the checkout's units into
// /etc/systemd/system and remove the ones the checkout no longer has.
func (n *Node) SyncSystemdUnits() {
	self := n.CurrentServiceUnit()
	wanted := map[string]bool{}
	changed := false

	units := append(n.Files.Glob(n.Checkout+"/systemd/filone-*.service"), n.Files.Glob(n.Checkout+"/systemd/filone-*.timer")...)
	for _, unit := range units {
		name := baseName(unit)
		wanted[name] = true
		dst := SystemdDir + "/" + name
		if n.Files.SameFiles(unit, dst) {
			continue
		}
		data, err := n.Files.Read(unit)
		if err == nil {
			err = n.Files.WriteAtomic(dst, data, 0o644)
		}
		if err != nil {
			n.Warn("install: cannot install %s: %v", dst, err)
			n.Exit(1)
		}
		n.Say("  installed %s", name)
		changed = true
	}

	// Timers before services, because a service stopped while its timer is
	// still enabled gets started again on the timer's next tick.
	installed := append(n.Files.Glob(SystemdDir+"/filone-*.timer"), n.Files.Glob(SystemdDir+"/filone-*.service")...)
	for _, unit := range installed {
		name := baseName(unit)
		if wanted[name] {
			continue
		}
		n.Say("  removing %s, which the checkout no longer has", name)
		if name == self {
			n.Say("    it is the unit this run is inside, so it is disabled and left to exit")
			n.Quiet("systemctl", "disable", name)
		} else {
			n.Quiet("systemctl", "disable", "--now", name)
		}
		_ = n.Files.Remove(unit)
		changed = true
	}

	if changed {
		n.StreamOK("systemctl", "daemon-reload")
	}
}

func baseName(p string) string { return sys.TrimPrefixLongest(p, "/") }

// --- Serialising deploys -----------------------------------------------------

// TakeDeployLock is take_deploy_lock: one lock for the checkout and every
// deploy entry point, held until the process exits. A child deploy started by
// a holder sees FILONE_DEPLOY_LOCK_HELD=1 and skips it, since flock does not
// nest.
func (n *Node) TakeDeployLock() {
	if n.Getenv("FILONE_DEPLOY_LOCK_HELD") != "" {
		return
	}
	if err := n.Files.InstallDir("/run/fil-one", 0o700); err != nil {
		n.Die("could not create /run/fil-one: %v", err)
	}
	unlock, err := n.Locks.Lock(n.Files.Path(n.DeployLockFile), n.DeployLockWait)
	if err != nil {
		if errors.Is(err, sys.ErrLocked) {
			n.Die("another deploy has held %s for %ss.\n       'fuser -v %s' names the process holding it.",
				n.DeployLockFile, strconv.Itoa(int(n.DeployLockWait/time.Second)), n.DeployLockFile)
		}
		n.Die("could not open %s: %v", n.DeployLockFile, err)
	}
	n.unlock = unlock
	n.Env.Set("FILONE_DEPLOY_LOCK_HELD", "1")
}

// ReleaseDeployLock releases a lock TakeDeployLock took, for a test that runs
// several commands in one process. A command's lock is otherwise released by
// its exit.
func (n *Node) ReleaseDeployLock() {
	if n.unlock != nil {
		n.unlock()
		n.unlock = nil
	}
}

// --- OpenBao basics ------------------------------------------------------------

// BaoIn is bao_in: run the bao CLI in a container under the token given,
// which goes to docker by name in the environment so its value never appears
// in docker's argv. stdin is the command's input.
func (n *Node) BaoIn(container, token string, stdin []byte, args ...string) sys.Result {
	argv := append([]string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN", container, "bao"}, args...)
	return n.Exec(sys.Cmd{Argv: argv, Env: n.Env.With("BAO_TOKEN=" + token), Stdin: stdin})
}

// BaoToken is the token bao runs under: BAO_TOKEN when set, the host token
// otherwise.
func (n *Node) BaoToken() string {
	token := n.Getenv("BAO_TOKEN")
	if token == "" {
		token, _ = n.Files.ReadString(BaoTokenFile)
	}
	if token == "" {
		n.Die("no OpenBao token; run provision-platform.sh first")
	}
	return token
}

// Bao is bao: the bao CLI inside the node's OpenBao container, output
// captured.
func (n *Node) Bao(args ...string) sys.Result {
	return n.BaoIn(BaoContainer, n.BaoToken(), nil, args...)
}

// BaoStdin is Bao with input on stdin.
func (n *Node) BaoStdin(stdin []byte, args ...string) sys.Result {
	return n.BaoIn(BaoContainer, n.BaoToken(), stdin, args...)
}

// BaoGet is bao_get: one field, failing loudly on a missing path, a missing
// field or an empty value.
func (n *Node) BaoGet(path, field string) string {
	r := n.Bao("kv", "get", "-mount="+BaoMount, "-field="+field, path)
	if !r.OK() {
		n.Die("OpenBao has no %s/%s#%s", BaoMount, path, field)
	}
	v := r.Out()
	if v == "" {
		n.Die("OpenBao returned an empty value for %s/%s#%s", BaoMount, path, field)
	}
	return v
}

// BaoHas is bao_has: whether a field exists.
func (n *Node) BaoHas(path, field string) bool {
	return n.Bao("kv", "get", "-mount="+BaoMount, "-field="+field, path).OK()
}

// BaoPathExists is bao_path_exists.
func (n *Node) BaoPathExists(path string) bool {
	return n.Bao("kv", "get", "-mount="+BaoMount, path).OK()
}
