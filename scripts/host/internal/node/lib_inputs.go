package node

import (
	"regexp"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// --- What node.env and OpenBao must hold -------------------------------------

// CreateVolumeDirs is create_volume_dirs: create the bind sources a compose
// project keeps on the control and data volumes. compose.yml sets
// create_host_path: false on them, so Docker no longer creates a missing one.
// Only under a mounted volume, so nothing lands on the root disk. Never a
// Piri's data directory: provision-apps.sh creates those on an empty volume
// only, and a missing one means the Piri's data is gone, which an empty
// directory would hide.
func (n *Node) CreateVolumeDirs(projectDir string) {
	var roots []string
	for _, root := range []string{n.ControlDir, n.DataDir} {
		if n.IsMounted(root) {
			roots = append(roots, root+"/")
		}
	}
	if len(roots) == 0 {
		return
	}
	fail := func() { n.Die("could not read the bind mounts in %s/compose.yml", projectDir) }
	r := n.Exec(sys.Cmd{Argv: []string{"docker", "compose", "--project-directory", projectDir, "config", "--no-interpolate", "--format", "json"}, Stderr: n.Stderr})
	doc, err := libPyDecodeJSON(r.Stdout)
	if err != nil {
		n.Warn("jq: error (at <stdin>:0): Cannot parse the compose definition: %v", err)
		fail()
	}
	if !r.OK() {
		fail()
	}
	// .services[].volumes // [] | .[] | select(.type == "bind" and .target
	// != "/data/piri") | .source, when it starts with a mounted root.
	var dirs []string
	services, ok := libJsonObject(doc)["services"].(map[string]any)
	if !ok {
		fail()
	}
	for _, name := range libSortedKeys(services) {
		svc, ok := services[name].(map[string]any)
		if !ok {
			fail()
		}
		vols, _ := svc["volumes"].([]any)
		for _, v := range vols {
			vol, ok := v.(map[string]any)
			if !ok {
				fail()
			}
			if vol["type"] != "bind" || vol["target"] == "/data/piri" {
				continue
			}
			source, ok := vol["source"].(string)
			if !ok {
				fail()
			}
			for _, root := range roots {
				if strings.HasPrefix(source, root) {
					dirs = append(dirs, source)
					break
				}
			}
		}
	}
	for _, d := range dirs {
		if err := n.Files.MkdirAll(d, 0o755); err != nil {
			n.Warn("mkdir: cannot create directory '%s': %v", d, err)
			n.Exit(123)
		}
	}
}

// libJsonObject is v as an object, or an empty one.
func libJsonObject(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

// RequireConfigured is require_configured: fail on a node.env value that is
// still the placeholder it was committed with.
//
// Some values cannot be known until the account they name exists, so they
// are committed as an obviously-wrong string. Nothing downstream rejects
// them: a Grafana push with user id 000000 is refused by Grafana and Alloy
// keeps running, so without this the deploy stamps success while the node is
// invisible.
func (n *Node) RequireConfigured(name, placeholder string) {
	v, set := n.Env.Lookup(name)
	if !set {
		// set -u stops the script on the unset variable.
		n.Warn("%s: unbound variable", name)
		n.Exit(1)
	}
	if v == placeholder {
		n.Die("%s is still the placeholder %s; set it in %s/node.env", name, placeholder, n.NodeDir)
	}
}

// PiriUsesS3 is piri_uses_s3: whether this node's Piris keep their blobs in
// S3-compatible object storage, from whether its node.env defines
// PIRI_S3_ENDPOINT, empty or not. Its Piri base config then has a [repo.s3]
// section rendered from these settings.
func (n *Node) PiriUsesS3() bool { return n.Env.IsSet("PIRI_S3_ENDPOINT") }

var libPositiveCount = regexp.MustCompile(`^[1-9][0-9]*$`)

// RequireAppsInputs is require_apps_inputs: fail on a node.env that lacks a
// value the apps need and only the host or the storage provider can supply:
// Ingot's byte budget, and on a node whose Piris keep their blobs in object
// storage, its endpoint and path.
func (n *Node) RequireAppsInputs() {
	// Ingot reads 0 as no budget, and then its cache keeps every body until
	// the disk fills.
	if budget := n.Getenv("INGOT_LOCAL_BLOB_MAX_BYTES"); !libPositiveCount.MatchString(budget) {
		n.Die("INGOT_LOCAL_BLOB_MAX_BYTES in %s/node.env is '%s', not a\n       positive byte count. Size it by the rule in docs/RUNBOOK.md and commit it.", n.NodeDir, budget)
	}
	// A Piri started without its object storage would keep its blobs on its
	// own dataset, which is sized for its config and state, and fill it.
	if n.PiriUsesS3() {
		for _, name := range []string{"PIRI_S3_ENDPOINT", "PIRI_S3_PATH"} {
			if n.Getenv(name) == "" {
				n.Die("%s in %s/node.env is empty. This node's Piris keep their blobs in\n       object storage; commit its endpoint and path.", name, n.NodeDir)
			}
		}
	}
}

// RequireAppsSecrets is require_apps_secrets: refuse an apps deploy while
// OpenBao lacks a secret provision-apps.sh asks for: the chain.love token,
// and on a node whose Piris use object storage its credentials. A store
// restored from a snapshot taken before provision-apps.sh ran holds none of
// them.
func (n *Node) RequireAppsSecrets() {
	names := []string{"chain_rpc_token"}
	if n.PiriUsesS3() {
		names = append(names, "piri_s3_access_key_id", "piri_s3_secret_access_key")
	}
	for _, name := range names {
		if !n.BaoHas("external", name) {
			n.Die("OpenBao has no %s/external#%s. Run provision-apps.sh,\n       which asks for it.", BaoMount, name)
		}
	}
}

// NodeShipsTelemetry is node_ships_telemetry: whether this node ships its own
// telemetry, from whether its node.env carries the Grafana Cloud endpoints. A
// node whose host owns Alloy leaves all six out and needs no push token; a
// node that runs Alloy in the platform project has all six and does.
//
// All six or none. A node.env missing one of them would otherwise deploy as
// if it shipped nothing, and the operator's first sign of it would be a
// template complaining about GRAFANA_PUSH_TOKEN several steps later.
func (n *Node) NodeShipsTelemetry() bool {
	setNames, unsetNames := "", ""
	for _, name := range []string{"GRAFANA_LOGS_URL", "GRAFANA_LOGS_USER", "GRAFANA_METRICS_URL",
		"GRAFANA_METRICS_USER", "GRAFANA_TRACES_URL", "GRAFANA_TRACES_USER"} {
		if n.Getenv(name) != "" {
			setNames += " " + name
		} else {
			unsetNames += " " + name
		}
	}
	if setNames == "" {
		return false
	}
	if unsetNames != "" {
		n.Die("%s/node.env sets%s but not%s.\n       Alloy needs all six to push, or none of them for a node whose host ships\n       its telemetry instead.", n.NodeDir, setNames, unsetNames)
	}
	return true
}

// NodeTakesBackups is node_takes_backups: whether this node pushes backups to
// central, from FILONE_TAKES_BACKUPS in its node.env. Where the backups go is
// not in node.env: central wraps the bucket, prefix and AWS region with the
// access key, and provision-backups.sh stores all five at
// filone/backup-target, so the target and the key that writes there cannot
// disagree.
//
// Every node.env must say true or false. With a default, a node.env that
// left the line out would run as if it took no backups, and nothing would
// notice until a backup was needed.
func (n *Node) NodeTakesBackups() bool {
	switch v := n.Getenv("FILONE_TAKES_BACKUPS"); v {
	case "true":
		return true
	case "false":
		return false
	case "":
		n.Die("FILONE_TAKES_BACKUPS is not set in %s/node.env. Set it to\n       true on a node that pushes its backups to central, or false on one that\n       takes none.", n.NodeDir)
	default:
		n.Die("FILONE_TAKES_BACKUPS is '%s' in %s/node.env;\n       it must be true or false.", v, n.NodeDir)
	}
	return false
}

var libAppDataName = regexp.MustCompile(`^(piri(-[0-9]+)?|ingot)$`)

// IsAppDataDir is is_app_data_dir: whether a path is one an app keeps its
// data in, by its name alone: a directory named for a Piri or for Ingot, or
// the blobs directory of an Ingot whose data is split across filesystems.
// reset-apps.sh empties nothing else.
func (n *Node) IsAppDataDir(path string) bool {
	return libAppDataName.MatchString(libShellBasename(path)) || strings.HasSuffix(path, "/ingot/blobs")
}

// libShellBasename is basename(1): the last component, trailing slashes
// ignored, "/" for a path of slashes only.
func libShellBasename(p string) string {
	t := strings.TrimRight(p, "/")
	if t == "" {
		if p == "" {
			return ""
		}
		return "/"
	}
	return sys.TrimPrefixLongest(t, "/")
}
