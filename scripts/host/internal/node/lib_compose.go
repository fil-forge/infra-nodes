package node

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// --- Compose -----------------------------------------------------------------

// ComposeFunc is one of lib.sh's compose wrappers, compose_platform,
// compose_apps or a script's own such as deploy-import.sh's compose_import:
// the docker compose command line for a project, with args at its end. The
// caller runs it the way the bash line did: n.StreamOK(argv...) for a plain
// command, n.Out(argv...) for a $(...).
type ComposeFunc func(args ...string) []string

// ComposePlatform is compose_platform. The seal token is in an env file of
// its own because of the order things come up in: OpenBao needs it before
// OpenBao can answer, and everything in platform.env is read out of OpenBao.
func (n *Node) ComposePlatform(args ...string) []string {
	return append([]string{"docker", "compose",
		"--project-directory", n.NodeDir + "/platform",
		"-p", "filone-platform",
		"--env-file", n.NodeDir + "/node.env",
		"--env-file", n.NodeDir + "/platform/versions.env",
		"--env-file", SecretsDir + "/openbao.env",
		"--env-file", SecretsDir + "/platform.env",
	}, args...)
}

// ComposeApps is compose_apps.
func (n *Node) ComposeApps(args ...string) []string {
	return append([]string{"docker", "compose",
		"--project-directory", n.NodeDir + "/apps",
		"-p", "filone-apps",
		"--env-file", n.NodeDir + "/node.env",
		"--env-file", n.NodeDir + "/apps/versions.env",
		"--env-file", SecretsDir + "/apps.env",
	}, args...)
}

// composeConfigNoInterpolate is `docker compose --project-directory
// <node>/<project> -p filone-<project> config --no-interpolate --format
// json`, which answers before the project's env files exist.
func (n *Node) libComposeConfigNoInterpolate(project string) sys.Result {
	return n.Exec(sys.Cmd{Argv: []string{"docker", "compose", "--project-directory", n.NodeDir + "/" + project,
		"-p", "filone-" + project, "config", "--no-interpolate", "--format", "json"}, Stderr: n.Stderr})
}

// StoppedServices is stopped_services: the services of a compose project
// that should be running and are not, one per line as `<service> <state>`.
// The state is Docker's (exited, created, paused, dead), or `missing` for a
// service with no container at all. A container Docker is restarting counts
// as running: starting it again would change nothing. A one-shot service,
// one whose restart policy is "no" or unset, such as postgres-init, is left
// out, since exiting is its job.
//
// The definition is read without interpolation and the containers by their
// compose labels, so it answers before the project's env files exist and for
// services that set no container_name. With service names, only those are
// checked.
//
// It returns the lines as $(stopped_services ...) gives them, and false when
// it failed, having said why on stderr, as a name the project does not
// define does.
func (n *Node) StoppedServices(project string, services ...string) (string, bool) {
	r := n.libComposeConfigNoInterpolate(project)
	if !r.OK() {
		n.Die("could not read nodes/%s/%s/compose.yml", n.Name, project)
	}
	ps := n.Exec(sys.Cmd{Argv: []string{"docker", "ps", "-a",
		"--filter", "label=com.docker.compose.project=filone-" + project,
		"--filter", "label=com.docker.compose.oneoff=False",
		"--format", `{{.Label "com.docker.compose.service"}} {{.State}}`}, Stderr: n.Stderr})
	if !ps.OK() {
		n.Die("could not list the filone-%s containers", project)
	}
	states := sys.TrimNewlines(string(ps.Stdout))

	doc, err := libPyDecodeJSON(append(r.Stdout, '\n'))
	if err != nil {
		n.Warn("json.decoder.JSONDecodeError: %v", err)
		return "", false
	}
	defined, ok := libJsonObject(doc)["services"].(map[string]any)
	if !ok {
		n.Warn("KeyError: 'services'")
		return "", false
	}
	up := func(s string) bool { return s == "running" || s == "restarting" }
	seen := map[string]string{}
	for _, line := range libPySplitlines(states) {
		name, state, _ := strings.Cut(line, " ")
		if prev, ok := seen[name]; !ok || !up(prev) {
			seen[name] = state
		}
	}
	wanted := services
	if len(wanted) == 0 {
		wanted = libSortedKeys(defined)
	}
	var out []string
	for _, name := range wanted {
		svc, ok := defined[name]
		if !ok {
			n.Warn("KeyError: %s", libPyRepr(name))
			return strings.Join(out, "\n"), false
		}
		restart, has := libJsonObject(svc)["restart"]
		if !has || restart == "no" {
			continue
		}
		state, ok := seen[name]
		if !ok {
			state = "missing"
		}
		if !up(state) {
			out = append(out, name+" "+state)
		}
	}
	return strings.Join(out, "\n"), true
}

// Mark is mark: set a flag when a check reports "changed", which set -e
// would otherwise read as a failure on every unchanged file.
func (n *Node) Mark(flag *bool, changed bool) {
	if changed {
		*flag = true
	}
}

// --- Change detection --------------------------------------------------------

// ComposeConfigHash is compose_config_hash: the project's fully resolved
// definition, plus the contents of every committed file it bind-mounts,
// hashed together. An edit to node.env changes a service's environment or its
// command without changing any rendered file, and an edit to the Caddyfile or
// to Piri's entrypoint changes neither: compose resolves a bind mount to a
// path and never looks at what is behind it, so a definition-only hash reads
// those edits as no change, the deploy picks --no-recreate, and the container
// keeps serving its old configuration while the hash is recorded as applied.
//
// Only bind sources under the node directory are read. That is where the
// committed files live. A bind-mounted directory, such as Alloy's config
// directory, counts with every file under it. The rendered secrets on the
// tmpfs are already covered by what RenderTemplate and WriteSecretFile
// return, and the data volumes are not configuration.
//
// With a service name, that service's definition is hashed together with the
// top-level networks, volumes, secrets and configs it references. Those live
// outside the service block, so a change to one of them would otherwise read
// as no change to any service. Without a service name, the whole project's
// definition is hashed.
//
// With scope "definition", the bind-mounted files are left out, so the hash
// changes only when the service definition itself does.
//
// The hash is the one lib.sh's Python program printed, byte for byte: the
// SHA-256 of json.dumps({"config": ..., "mounted": ...}, sort_keys=True).
// A failure stops the run, as `x="$(compose_config_hash ...)"` does under
// set -e.
func (n *Node) ComposeConfigHash(compose ComposeFunc, service, scope string) string {
	h, code := n.libComposeConfigHash(compose, service, scope)
	if code != 0 {
		n.Exit(code)
	}
	return h
}

// ComposeConfigHashOK is ComposeConfigHash where the caller carries on after
// a failure, as an argument's $(compose_config_hash ...) does: the hash, or
// "" and false.
func (n *Node) ComposeConfigHashOK(compose ComposeFunc, service, scope string) (string, bool) {
	h, code := n.libComposeConfigHash(compose, service, scope)
	return h, code == 0
}

func (n *Node) libComposeConfigHash(compose ComposeFunc, service, scope string) (string, int) {
	r := n.Exec(sys.Cmd{Argv: compose("config", "--format", "json"), Stderr: n.Stderr})
	doc, err := libPyDecodeJSON(r.Stdout)
	if err != nil {
		n.Warn("json.decoder.JSONDecodeError: %v", err)
		return "", 1
	}
	h, msg := libComposeHash(n.Files, n.NodeDir, doc, service, scope)
	if msg != "" {
		n.Warn("%s", msg)
		return "", 1
	}
	if !r.OK() {
		// pipefail: the pipeline fails with docker's status.
		return "", r.Code
	}
	return h, 0
}

// libComposeHash is compose_config_hash's Python program on a decoded
// definition. A non-empty second value is the error it died with.
func libComposeHash(files *sys.Files, nodeDir string, doc any, service, scope string) (string, string) {
	document, ok := doc.(map[string]any)
	if !ok {
		return "", "AttributeError: the compose definition is not an object"
	}
	var services map[string]any
	var config any
	if service != "" {
		all, ok := document["services"].(map[string]any)
		if !ok {
			return "", "KeyError: 'services'"
		}
		svc, ok := all[service]
		if !ok {
			return "", "KeyError: " + libPyRepr(service)
		}
		services = map[string]any{service: svc}
		ref, msg := libComposeReferenced(document, libJsonObject(svc))
		if msg != "" {
			return "", msg
		}
		config = map[string]any{"service": svc, "referenced": ref}
	} else {
		services = libJsonObject(document["services"])
		config = document
	}

	root := libRealPath(files.Path(nodeDir)) + "/"
	mounted := map[string]any{}
	if scope != "definition" {
		for _, name := range libSortedKeys(services) {
			vols, _ := libJsonObject(services[name])["volumes"].([]any)
			for _, v := range vols {
				vol, ok := v.(map[string]any)
				if !ok || vol["type"] != "bind" {
					continue
				}
				source, _ := vol["source"].(string)
				if source == "" {
					continue
				}
				resolved := libRealPath(files.Path(source))
				if !strings.HasPrefix(resolved, root) {
					continue
				}
				var paths []string
				if files.IsDir(resolved) {
					paths = libWalkFiles(files, resolved)
					sort.Strings(paths)
				} else {
					paths = []string{resolved}
				}
				for _, p := range paths {
					if !files.IsFile(p) {
						continue
					}
					data, err := files.Read(p)
					if err != nil {
						return "", "PermissionError: " + err.Error()
					}
					sum := sha256.Sum256(data)
					mounted[files.Unroot(p)] = hex.EncodeToString(sum[:])
				}
			}
		}
	}
	payload := map[string]any{"config": config, "mounted": mounted}
	sum := sha256.Sum256([]byte(libPyDumpsSorted(payload)))
	return hex.EncodeToString(sum[:]), ""
}

// libComposeReferenced is the program's referenced(service): the top-level
// networks, volumes, secrets and configs a service names.
func libComposeReferenced(document, service map[string]any) (map[string]any, string) {
	var networks []string
	switch x := service["networks"].(type) {
	case map[string]any:
		networks = libSortedKeys(x)
	case []any:
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, "TypeError: unhashable type"
			}
			networks = append(networks, s)
		}
	}
	sources := func(key string, onlyVolumes bool) ([]string, string) {
		var out []string
		list, _ := service[key].([]any)
		for _, e := range list {
			m, ok := e.(map[string]any)
			if !ok || (onlyVolumes && m["type"] != "volume") {
				continue
			}
			src, ok := m["source"]
			if !ok {
				return nil, "KeyError: 'source'"
			}
			s, ok := src.(string)
			if !ok {
				return nil, "TypeError: unhashable type"
			}
			out = append(out, s)
		}
		return out, ""
	}
	kinds := map[string][]string{"networks": networks}
	for _, k := range []string{"volumes", "secrets", "configs"} {
		names, msg := sources(k, k == "volumes")
		if msg != "" {
			return nil, msg
		}
		kinds[k] = names
	}
	out := map[string]any{}
	for kind, names := range kinds {
		if len(names) == 0 {
			continue
		}
		top := libJsonObject(document[kind])
		m := map[string]any{}
		for _, name := range names {
			m[name] = top[name] // nil, null, when it is not there
		}
		out[kind] = m
	}
	return out, ""
}

// libRealPath is os.path.realpath: symlinks resolved, and the path left as it
// is, made absolute, when it cannot be.
func libRealPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	return filepath.Clean(abs)
}

// libWalkFiles is os.walk's file names under dir, joined to their directory:
// every entry that is not a directory, a symlink to one counting as one, and
// the walk going into real directories only.
func libWalkFiles(files *sys.Files, dir string) []string {
	var out []string
	names, _ := files.ReadDir(dir)
	for _, name := range names {
		p := dir + "/" + name
		fi, err := files.Stat(p)
		if err == nil && fi.IsDir() {
			if li, err := files.Lstat(p); err == nil && li.Mode()&fs.ModeSymlink == 0 {
				out = append(out, libWalkFiles(files, p)...)
			}
			continue
		}
		out = append(out, p)
	}
	return out
}

// ConfigChanged is config_changed: compare a hash against the one the last
// successful deploy recorded under this name. A name nothing has recorded
// yet counts as changed.
func (n *Node) ConfigChanged(name, current string) bool {
	previous, _ := n.Files.ReadString(n.StateDir + "/" + name + ".sha256")
	return current != previous
}

// ConfigHashRecord is config_hash_record.
func (n *Node) ConfigHashRecord(name, hash string) {
	p := n.StateDir + "/" + name + ".sha256"
	if err := n.Files.WriteAtomic(p, []byte(hash+"\n"), 0o644); err != nil {
		n.Warn("%s: %v", p, err)
		n.Exit(1)
	}
}

// ForgetHashOnChange is forget_hash_on_change: given what a command that
// reports "changed", such as WriteSecretFile or RenderTemplate, returned,
// forget the hash recorded under name the moment it reports a change.
// Rendering compares by content, so a run that writes a new file and then
// dies before its service is recreated would read that file as unchanged on
// the next pass and keep the old container. With the hash gone, ConfigChanged
// keeps the service marked changed until a run records it healthy. Returns
// changed, and stops the run when the hash cannot be removed, since a changed
// render would then read as unchanged.
func (n *Node) ForgetHashOnChange(name string, changed bool) bool {
	if !changed {
		return false
	}
	p := n.StateDir + "/" + name + ".sha256"
	if err := n.Files.Remove(p); err != nil {
		n.Die("could not forget the recorded hash %s", p)
	}
	return true
}

// ImageDiffers is image_differs. A moving tag resolving to a new digest is
// invisible to compose, which compares the tag string, so the running image
// id is compared against the pulled one. A service with no container yet
// counts as different: it has to be created.
func (n *Node) ImageDiffers(compose ComposeFunc, service string) bool {
	ps := n.Cmd(compose("ps", "-aq", service)...)
	container, _, _ := strings.Cut(string(ps.Stdout), "\n")
	if container == "" {
		return true
	}

	image := ""
	r := n.Exec(sys.Cmd{Argv: compose("config", "--format", "json"), Stderr: n.Stderr})
	if doc, err := libPyDecodeJSON(r.Stdout); err != nil {
		n.Warn("json.decoder.JSONDecodeError: %v", err)
	} else if svc, ok := libJsonObject(libJsonObject(doc)["services"])[service]; !ok {
		n.Warn("KeyError: %s", libPyRepr(service))
	} else if img, ok := libJsonObject(svc)["image"]; !ok {
		n.Warn("KeyError: 'image'")
	} else {
		image = libPyStr(img)
	}
	running := libOrEcho(n.Cmd("docker", "inspect", "-f", "{{.Image}}", container), "none")
	desired := libOrEcho(n.Cmd("docker", "image", "inspect", "-f", "{{.Id}}", image), "unknown")
	return running != desired
}

// libOrEcho is $(cmd 2>/dev/null || echo fallback): what the command printed,
// followed by the fallback when it failed.
func libOrEcho(r sys.Result, fallback string) string {
	out := string(r.Stdout)
	if !r.OK() {
		out += fallback + "\n"
	}
	return sys.TrimNewlines(out)
}

// --- Caddy -------------------------------------------------------------------

// CaddyOnlyCaddyfileChanged is caddy_only_caddyfile_changed: whether the
// platform's Caddy changed in its Caddyfile alone: same image, same
// definition as the last deploy recorded under platform-caddy-definition.
// Such a change, like the site block for a new Piri, is applied by
// ReloadCaddy without a restart. A Caddy that has never recorded a definition
// is not one, and neither is a stopped Caddy, which has nothing to reload into
// and needs the recreate that starts it.
func (n *Node) CaddyOnlyCaddyfileChanged() bool {
	running, _ := n.OutOK(n.ComposePlatform("ps", "-q", "caddy")...)
	if running == "" || n.ImageDiffers(n.ComposePlatform, "caddy") {
		return false
	}
	h, _ := n.ComposeConfigHashOK(n.ComposePlatform, "caddy", "definition")
	return !n.ConfigChanged("platform-caddy-definition", h)
}

// ReloadCaddy is reload_caddy: load the checkout's Caddyfile into the
// running Caddy. Caddy validates the new config before it swaps it in and
// keeps serving the old one if it is invalid.
//
// Sent over stdin rather than read from Caddy's bind mount: the mount holds
// the file the container started with, and the checkout replaces the file
// rather than writing into it, so the mounted copy goes stale.
func (n *Node) ReloadCaddy() {
	container := n.Out(n.ComposePlatform("ps", "-q", "caddy")...)
	if container == "" {
		n.Die("Caddy is not running, so there is nothing to reload")
	}
	caddyfile := n.NodeDir + "/platform/config/caddy/Caddyfile"
	data, err := n.Files.Read(caddyfile)
	if err != nil {
		n.Warn("%s: No such file or directory", caddyfile)
		n.Die("Caddy refused the new Caddyfile and kept serving the old one")
	}
	r := n.Exec(sys.Cmd{Argv: []string{"docker", "exec", "-i", container, "sh", "-c",
		"cat >/tmp/Caddyfile && caddy reload --config /tmp/Caddyfile --adapter caddyfile"},
		Stdin: data, Stdout: n.Stdout, Stderr: n.Stderr})
	if !r.OK() {
		n.Die("Caddy refused the new Caddyfile and kept serving the old one")
	}
}

// --- Alloy -------------------------------------------------------------------

// Where the checkout keeps the platform Alloy's config, and where the
// container reads it. compose.yml mounts the directory rather than the file:
// a single-file bind mount keeps the file the container started with after
// the checkout replaces it, so a reload would read the old config.
const (
	AlloyConfigPath          = "platform/config/alloy/config.alloy"
	AlloyContainerConfigPath = "/etc/alloy/config.alloy"
)

// AlloyOnlyConfigChanged is alloy_only_config_changed: whether the platform's
// Alloy changed in its config file alone: same image, same definition as the
// last deploy recorded under platform-alloy-definition, and a running
// container that already sees the checkout's file. Such a change is applied
// by ReloadAlloy without a restart. A stopped Alloy, one that has never
// recorded a definition, and one still on a single-file mount that shows it
// the old file all need the recreate.
func (n *Node) AlloyOnlyConfigChanged() bool {
	container, _ := n.OutOK(n.ComposePlatform("ps", "-q", "alloy")...)
	if container == "" || n.ImageDiffers(n.ComposePlatform, "alloy") {
		return false
	}
	h, _ := n.ComposeConfigHashOK(n.ComposePlatform, "alloy", "definition")
	if n.ConfigChanged("platform-alloy-definition", h) {
		return false
	}
	seen := n.Cmd("docker", "exec", container, "cat", AlloyContainerConfigPath)
	want, err := n.Files.Read(n.NodeDir + "/" + AlloyConfigPath)
	return seen.OK() && err == nil && bytes.Equal(seen.Stdout, want)
}

var libHttpOK = regexp.MustCompile(`^HTTP/1\.[01] 200`)

// libAlloyReloadScript posts to Alloy's /-/reload through bash's /dev/tcp
// inside the container, which has no HTTP client.
const libAlloyReloadScript = `
    exec 3<>/dev/tcp/127.0.0.1/12345 || exit 1
    printf "POST /-/reload HTTP/1.0\r\nHost: localhost\r\nContent-Length: 0\r\n\r\n" >&3
    cat <&3`

// ReloadAlloy is reload_alloy: ask the running Alloy to load its config file
// again, through its /-/reload endpoint. Alloy validates the new config first
// and keeps running the old one when it does not load.
//
// Returns false, after printing Alloy's answer, for anything but HTTP 200: a
// refused config, a refused connection, or no answer within a minute.
func (n *Node) ReloadAlloy() bool {
	container, _ := n.OutOK(n.ComposePlatform("ps", "-q", "alloy")...)
	if container == "" {
		n.Warn("ERROR: Alloy is not running, so there is nothing to reload")
		return false
	}
	var both bytes.Buffer
	n.Exec(sys.Cmd{Argv: []string{"docker", "exec", container, "timeout", "60", "bash", "-c", libAlloyReloadScript},
		Stdout: &both, Stderr: &both})
	response := sys.TrimNewlines(both.String())
	statusLine, _, _ := strings.Cut(response, "\n")
	if libHttpOK.MatchString(statusLine) {
		return true
	}
	n.Warn("ERROR: Alloy did not load the new config and keeps running the old one.")
	n.Warn("       Its answer to POST /-/reload:")
	if response == "" {
		response = "<none>"
	}
	for _, line := range strings.Split(strings.ReplaceAll(response, "\r", ""), "\n") {
		fmt.Fprintf(n.Stderr, "       %s\n", line)
	}
	return false
}
