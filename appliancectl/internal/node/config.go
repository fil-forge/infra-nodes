package node

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The settings node.conf may leave unexported and the commands read.
var confSettings = []string{
	"FILONE_NODE", "FILONE_CHECKOUT", "FILONE_MACHINE", "FILONE_POSTGRES",
	"FILONE_ACTIVE_ROLE", "FILONE_HOST_CADDY", "FILONE_CONTROL_DIR",
	"FILONE_STATE_DIR_IS_MOUNT",
}

// loadScript sources node.conf, then each further file with its settings
// exported, as filone_init does, and prints the result NUL-separated: the
// settings above that are set, an empty record, then the environment a child
// process gets. bash reads the files because they are shell, and a second parser
// could read one of them differently.
var loadScript = `set -euo pipefail
. "$1"
shift
export FILONE_MACHINE
set -a
for file in "$@"; do . "$file"; done
set +a
for name in ` + strings.Join(confSettings, " ") + `; do
  [ -z "${!name+set}" ] || printf '%s=%s\0' "$name" "${!name}"
done
printf '\0'
exec env -0`

var (
	letterPattern   = regexp.MustCompile(`^[a-z]$`)
	imagePinPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]*_IMAGE=`)
)

// Var is a setting of this machine, or "" when nothing sets it.
func (h *Host) Var(name string) string { return h.vars[name] }

// IsSet reports whether anything sets a setting, to an empty value too.
func (h *Host) IsSet(name string) bool { _, set := h.vars[name]; return set }

func (h *Host) load(files ...string) error {
	args := append([]string{"-c", loadScript, "load", h.path("/etc/fil-one/node.conf")}, files...)
	r := h.exec("bash", args...)
	if !r.OK() {
		return fmt.Errorf("could not read %s%s", strings.Join(args[3:], ", "), detail(r))
	}
	settings, environment, found := strings.Cut(r.Stdout, "\x00\x00")
	if !found {
		// No setting at all: the output starts with the empty record.
		settings, environment = "", strings.TrimPrefix(r.Stdout, "\x00")
	}
	h.vars = map[string]string{}
	h.env = nil
	for _, record := range strings.Split(environment, "\x00") {
		if name, value, ok := strings.Cut(record, "="); ok {
			h.vars[name] = value
			h.env = append(h.env, record)
		}
	}
	for _, record := range strings.Split(settings, "\x00") {
		if name, value, ok := strings.Cut(record, "="); ok {
			h.vars[name] = value
		}
	}
	return nil
}

// Init loads this machine's configuration and checks that the box agrees with
// the checkout about which node and machine it is, and that the control volume
// is mounted.
func (h *Host) Init() error {
	if h.Euid() != 0 {
		return fmt.Errorf("must run as root")
	}
	if _, err := os.ReadFile(h.path("/etc/fil-one/node.conf")); err != nil {
		return fmt.Errorf("/etc/fil-one/node.conf is missing; cloud-init did not finish")
	}
	if err := h.load(); err != nil {
		return err
	}
	for _, name := range []string{"FILONE_NODE", "FILONE_CHECKOUT"} {
		if h.Var(name) == "" {
			return fmt.Errorf("%s not set in /etc/fil-one/node.conf", name)
		}
	}
	h.Node, h.Checkout = h.Var("FILONE_NODE"), h.Var("FILONE_CHECKOUT")
	h.NodeDir = filepath.Join(h.Checkout, "nodes", h.Node)
	if info, err := os.Stat(h.NodeDir); err != nil || !info.IsDir() {
		return fmt.Errorf("no directory for node '%s' at %s", h.Node, h.NodeDir)
	}

	nodeEnv := filepath.Join(h.NodeDir, "node.env")
	if err := h.load(nodeEnv); err != nil {
		return err
	}
	if named := h.Var("FILONE_NODE"); named != h.Node {
		return fmt.Errorf("node.env says node '%s' but this box is '%s'", named, h.Node)
	}
	h.Machine = h.Var("FILONE_MACHINE")
	if err := h.loadMachine(nodeEnv); err != nil {
		return err
	}

	h.ControlDir = h.Var("FILONE_CONTROL_DIR")
	if h.ControlDir == "" {
		h.ControlDir = h.path("/mnt/fil-one/control")
	}
	if !h.IsMounted(h.ControlDir) {
		return fmt.Errorf(`the control volume is not mounted at %[1]s; refusing to run.
       'findmnt %[1]s' and 'lsblk -f' show what is attached.`, h.ControlDir)
	}
	stateDir := filepath.Join(h.ControlDir, "state")
	if err := h.requireStateMount(stateDir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "metrics"), 0o755); err != nil {
		return err
	}
	for _, dir := range []string{h.path("/run/fil-one"), h.secretsDir(), h.path("/run/fil-one/bao")} {
		if err := h.ensureRootDir(dir); err != nil {
			return err
		}
	}
	return h.ensurePrivateDir(h.PostgresSocketDir(), PostgresUID)
}

func (h *Host) secretsDir() string { return h.path("/run/fil-one/secrets") }

// DataDir is where this machine keeps the apps' data.
func (h *Host) DataDir() string {
	if dir := h.Var("FILONE_DATA_DIR"); dir != "" {
		return dir
	}
	return h.path("/mnt/fil-one/data")
}

// ClaimRecord is written by every claim of the active role, before the apps gate
// opens, and removed by a blob-sync pull that succeeds: a machine that has it ran
// the apps since its blobs were last a copy.
// record_claim in scripts/host/lib.sh writes the same file.
func (h *Host) ClaimRecord() string { return filepath.Join(h.ControlDir, "active-role-claimed") }

func (h *Host) RecordClaim() error {
	return WriteDurably(h.ClaimRecord(), h.Now().UTC().Format(time.RFC3339)+"\n", 0o644, nil)
}

const roleGauge = `# HELP filone_active_role Whether this machine holds the node's active role and runs the apps.
# TYPE filone_active_role gauge
filone_active_role %d
`

// StampActiveRole publishes whether this machine holds the active role, for
// Alloy's textfile collector. A machine without the switch publishes nothing,
// and its old file is removed. stamp_active_role in scripts/host/lib.sh writes
// the same file. Call it after Init.
func (h *Host) StampActiveRole(active bool) error {
	path := filepath.Join(h.ControlDir, "state", "metrics", "role.prom")
	enforced, err := h.EnforcesActiveRole()
	if err != nil {
		return err
	}
	if !enforced {
		if err := os.Remove(path); !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	value := 0
	if active {
		value = 1
	}
	return WriteDurably(path, fmt.Sprintf(roleGauge, value), 0o644, nil)
}

// loadMachine reads machines/<letter>/machine.env after node.env, on a node
// that has machines.
func (h *Host) loadMachine(nodeEnv string) error {
	machines := filepath.Join(h.NodeDir, "machines")
	entries, err := os.ReadDir(machines)
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if h.Machine == "" {
		var letters []string
		for _, entry := range entries {
			letters = append(letters, entry.Name())
		}
		return fmt.Errorf(`nodes/%s has machines, and FILONE_MACHINE in /etc/fil-one/node.conf
       does not say which one this box is. Set it to the letter of one of:
       %s`, h.Node, strings.Join(letters, " "))
	}
	if !letterPattern.MatchString(h.Machine) {
		return fmt.Errorf("FILONE_MACHINE in /etc/fil-one/node.conf is '%s', not a single lowercase letter", h.Machine)
	}
	h.MachineDir = filepath.Join(machines, h.Machine)
	machineEnv := filepath.Join(h.MachineDir, "machine.env")
	if !exists(machineEnv) {
		return fmt.Errorf(`FILONE_MACHINE in /etc/fil-one/node.conf is '%s', and there is no
       %s`, h.Machine, machineEnv)
	}
	if err := h.load(nodeEnv, machineEnv); err != nil {
		return err
	}
	if h.Var("FILONE_NODE") != h.Node || h.Var("FILONE_MACHINE") != h.Machine {
		return fmt.Errorf(`%s sets FILONE_NODE or FILONE_MACHINE; node.env and
       /etc/fil-one/node.conf are the only statements of those`, machineEnv)
	}
	return checkImagePins(filepath.Join(h.MachineDir, "platform-versions.env"))
}

// checkImagePins refuses a machine's platform-versions.env that sets anything
// but images: every other setting is read from the node's versions.env alone.
func checkImagePins(path string) error {
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	var others []string
	for _, line := range strings.Split(string(content), "\n") {
		text := strings.TrimSpace(line)
		if text != "" && !strings.HasPrefix(text, "#") && !imagePinPattern.MatchString(line) {
			others = append(others, line)
		}
	}
	if len(others) > 0 {
		return fmt.Errorf("%s may only pin images (NAME_IMAGE=...), and has:\n%s", path, strings.Join(others, "\n"))
	}
	return nil
}

// ListAppsImages lists the images the node's apps project pins, leaving out a
// pin that is empty or PLACEHOLDER, which is not set. A machine cannot override
// them. apps_pin in scripts/host/lib.sh reads the same file.
func (h *Host) ListAppsImages() ([]string, error) {
	content, err := os.ReadFile(filepath.Join(h.NodeDir, "apps", "versions.env"))
	if err != nil {
		return nil, err
	}
	pins := map[string]string{}
	for _, line := range strings.Split(string(content), "\n") {
		if imagePinPattern.MatchString(line) {
			name, image, _ := strings.Cut(line, "=")
			pins[name] = image
		}
	}
	maps.DeleteFunc(pins, func(_, image string) bool { return image == "" || image == "PLACEHOLDER" })
	return slices.Compact(slices.Sorted(maps.Values(pins))), nil
}

// IsMounted reports whether a directory is on another filesystem than the root
// one. fstab mounts the volumes nofail, so a volume that does not attach leaves
// an empty directory on the root disk.
func (h *Host) IsMounted(dir string) bool {
	own, err := h.Device(dir)
	if err != nil {
		return false
	}
	root, err := h.Device("/")
	return err == nil && own != root
}

// mountinfo writes a space, a tab, a newline and a backslash in a path as octal.
var mountPointEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// FindFilesystem finds the filesystem a directory is on: its type, such as zfs,
// and its source, which is the dataset for ZFS and a device for most others.
func (h *Host) FindFilesystem(dir string) (kind, source string, err error) {
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return "", "", err
	}
	path := h.path("/proc/self/mountinfo")
	content, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	longest := ""
	for _, line := range strings.Split(string(content), "\n") {
		mount, filesystem, _ := strings.Cut(line, " - ")
		mounted, on := strings.Fields(mount), strings.Fields(filesystem)
		if len(mounted) < 5 || len(on) < 2 {
			continue
		}
		point := strings.TrimSuffix(mountPointEscapes.Replace(mounted[4]), "/") + "/"
		// Of two mounts at one point, the later one covers the earlier.
		if strings.HasPrefix(dir+"/", point) && len(point) >= len(longest) {
			longest, kind, source = point, on[0], on[1]
		}
	}
	if longest == "" {
		return "", "", fmt.Errorf("%s lists no filesystem for %s", path, dir)
	}
	return kind, source, nil
}

// isMountRoot reports whether a directory is a mount point, such as a ZFS
// dataset's.
func (h *Host) isMountRoot(dir string) (bool, error) {
	own, err := h.Device(dir)
	if err != nil {
		return false, err
	}
	parent, err := h.Device(filepath.Dir(dir))
	return own != parent, err
}

func (h *Host) requireStateMount(stateDir string) error {
	value, set := h.vars["FILONE_STATE_DIR_IS_MOUNT"]
	switch {
	case !set, value == "false":
		return nil
	case value != "true":
		return fmt.Errorf(`FILONE_STATE_DIR_IS_MOUNT is '%s' in %s/node.env;
       it must be true or false.`, value, h.NodeDir)
	}
	if mounted, err := h.isMountRoot(stateDir); err != nil || !mounted {
		return fmt.Errorf(`the state directory %[1]s is not a mount point; refusing to run.
       'findmnt %[1]s' shows what is mounted there, and
       'zfs list -o name,mounted,mountpoint' which dataset is not.`, stateDir)
	}
	return nil
}

// boolSetting is a switch in node.conf that is true, false or left out.
func (h *Host) boolSetting(name string, unset bool) (bool, error) {
	switch h.Var(name) {
	case "":
		return unset, nil
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%s in /etc/fil-one/node.conf is '%s'; it must be true or false.", name, h.Var(name))
}

// RunsPostgres reports whether this machine runs Postgres, and so the apps.
func (h *Host) RunsPostgres() (bool, error) { return h.boolSetting("FILONE_POSTGRES", true) }

// EnforcesActiveRole reports whether this machine takes the active role at run
// time. docs/decisions/2026-12-active-role.md says what the role is.
func (h *Host) EnforcesActiveRole() (bool, error) { return h.boolSetting("FILONE_ACTIVE_ROLE", false) }

// IsActive reports whether this machine runs the apps now.
func (h *Host) IsActive() (bool, error) {
	enforced, err := h.EnforcesActiveRole()
	if err != nil {
		return false, err
	}
	if !enforced {
		return h.RunsPostgres()
	}
	return h.Systemd.IsActive(ActiveTarget), nil
}

func (h *Host) shipsTelemetry() (bool, error) {
	var set, unset string
	for _, name := range []string{"GRAFANA_LOGS_URL", "GRAFANA_LOGS_USER", "GRAFANA_METRICS_URL",
		"GRAFANA_METRICS_USER", "GRAFANA_TRACES_URL", "GRAFANA_TRACES_USER"} {
		if h.Var(name) != "" {
			set += " " + name
		} else {
			unset += " " + name
		}
	}
	if set != "" && unset != "" {
		return false, fmt.Errorf(`%s/node.env sets%s but not%s.
       Alloy needs all six to push, or none of them for a node whose host ships
       its telemetry instead.`, h.NodeDir, set, unset)
	}
	return set != "", nil
}

// MachineSetting is a setting in a machine's machine.env, read without sourcing
// the file. The last line for it wins, and it is "" when there is none.
func (h *Host) MachineSetting(letter, name string) string {
	content, err := os.ReadFile(filepath.Join(h.NodeDir, "machines", letter, "machine.env"))
	if err != nil {
		return ""
	}
	var value string
	for _, line := range strings.Split(string(content), "\n") {
		if rest, ok := strings.CutPrefix(line, name+"="); ok {
			value = rest
		}
	}
	return value
}
