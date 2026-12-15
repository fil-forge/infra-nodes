package node

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// --- Piri --------------------------------------------------------------------

var libPiriServiceName = regexp.MustCompile(`^piri(-[0-9]+)?$`)

// libSortPiris is `sort -V` on Piri names, which differ only in their index:
// piri, then piri-0, piri-1, piri-2, piri-10.
func libSortPiris(names []string, prefix string) {
	index := func(s string) (int, string) {
		rest := strings.TrimPrefix(s, prefix)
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

// composeServices is `docker compose ... config --no-interpolate --services`
// for the apps project, or a death naming compose.yml.
func (n *Node) libAppsComposeServices() string {
	r := n.Exec(sys.Cmd{Argv: []string{"docker", "compose", "--project-directory", n.NodeDir + "/apps",
		"-p", "filone-apps", "config", "--no-interpolate", "--services"}, Stderr: n.Stderr})
	if !r.OK() {
		n.Die("could not read the services in nodes/%s/apps/compose.yml", n.Name)
	}
	return r.Out()
}

// PiriServices is piri_services: the Piri services in the node's apps
// project, in index order: piri-0, piri-1 and so on for a node that runs one
// Piri per storage volume, or the single `piri` of a node that has not moved
// to that layout. Every other name a Piri has on the box is derived from its
// service name: container filone-<service>, OpenBao path <service>, and
// secret files <service>.pem and <service>-owner-wallet.hex. Its Postgres
// database is the service name with `_` for `-` (piri_0), so a one-off query
// does not have to quote it.
//
// Read without interpolation, so it answers before apps.env has been
// rendered: keygen.sh needs the list on a node that has never deployed apps.
func (n *Node) PiriServices() []string {
	var services []string
	for _, s := range strings.Split(n.libAppsComposeServices(), "\n") {
		if libPiriServiceName.MatchString(s) {
			services = append(services, s)
		}
	}
	if len(services) == 0 {
		n.Die("nodes/%s/apps/compose.yml defines no Piri service", n.Name)
	}
	libSortPiris(services, "piri")
	return services
}

var libNonCoreService = regexp.MustCompile(`^(rag-embed|rag-engine|import-service|import-lb|import-pgbouncer)$`)

// AppsCoreServices is apps_core_services: the apps project's services other
// than Bucket Intelligence's two and the import service's three (the
// service, import-lb and import-pgbouncer). deploy-rag.sh and
// deploy-import.sh deploy and wait for those on their own, so a deploy that
// waits on these is never failed by them. Read without interpolation, as
// PiriServices does. `config --services` lists a service its profile leaves
// out too, and naming one to `up` would start it.
func (n *Node) AppsCoreServices() []string {
	var out []string
	for _, s := range sys.Lines(n.libAppsComposeServices()) {
		if !libNonCoreService.MatchString(s) && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// PiriPublicURL is piri_public_url: the URL a Piri service answers at and
// registers with sprue. A node that runs one Piri per storage volume names
// them piri-<n>.$PIRI_HOSTNAME_SUFFIX; a node with a single `piri` still has
// one PIRI_PUBLIC_URL.
func (n *Node) PiriPublicURL(service string) string {
	if suffix := n.Getenv("PIRI_HOSTNAME_SUFFIX"); suffix != "" {
		return "https://" + service + "." + suffix
	}
	if service != "piri" {
		n.Die("nodes/%s/node.env has no PIRI_HOSTNAME_SUFFIX to name %s by", n.Name, service)
	}
	url := n.Getenv("PIRI_PUBLIC_URL")
	if url == "" {
		n.Die("nodes/%s/node.env has no PIRI_PUBLIC_URL", n.Name)
	}
	return url
}

// PiriDID is piri_did: the DID a Piri service is known by, the did:web of
// its public URL. Piri derives the same one from the URL it is started with,
// so this is what the registrar and sprue have to hold for it. The key in
// OpenBao is only what the DID's document publishes, and can be replaced
// without the DID changing.
//
// A did:web names a host, with the colon before a port percent-encoded, so
// the URL has to be an https URL with no path.
func (n *Node) PiriDID(service string) string {
	url := n.PiriPublicURL(service)
	if !strings.HasPrefix(url, "https://") {
		n.Die("%s has the public URL %s, which is not an https URL, so it names no did:web", service, url)
	}
	host := strings.TrimPrefix(url, "https://")
	host = strings.TrimSuffix(host, "/")
	if host == "" || strings.ContainsAny(host, "/?#@") {
		n.Die("%s has the public URL %s, which is more than a host and a port, so it names no did:web", service, url)
	}
	host = libAsciiLower(host)
	switch {
	case strings.HasSuffix(host, ":443"):
		host = strings.TrimSuffix(host, ":443")
	case strings.Contains(host, ":"):
		host = sys.TrimSuffixLongest(host, ":") + "%3A" + sys.TrimPrefixShortest(host, ":")
	}
	return "did:web:" + host
}

// libAsciiLower is tr '[:upper:]' '[:lower:]', which leaves anything outside
// ASCII alone.
func libAsciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// PiriDataDir is piri_data_dir: the host directory a Piri service mounts at
// /data/piri, read from compose.yml because it differs per node: a directory
// on the shared data disk on staging, one on the piri dataset on prod.
func (n *Node) PiriDataDir(service string) string {
	r := n.libComposeConfigNoInterpolate("apps")
	if !r.OK() {
		n.Die("could not read nodes/%s/apps/compose.yml", n.Name)
	}
	dirs, ok := n.libDataDirsOf(r.Stdout, func(name string) (string, bool) {
		return "/data/piri", name == service
	}, service)
	if !ok {
		n.Die("could not read %s's volumes from compose.yml", service)
	}
	dir := strings.Join(dirs, "\n")
	if dir == "" {
		n.Die("%s in nodes/%s/apps/compose.yml mounts nothing at /data/piri", service, n.Name)
	}
	return dir
}

// libDataDirsOf reads a compose definition: for each service target picks,
// the source of every volume mounted at the target it names. With only set,
// that service alone, which must exist; otherwise every service in name order.
func (n *Node) libDataDirsOf(definition []byte, target func(name string) (string, bool), only string) ([]string, bool) {
	var config composeConfig
	if err := json.Unmarshal(definition, &config); err != nil {
		n.Warn("could not read the compose definition as JSON: %v", err)
		return nil, false
	}
	if config.Services == nil {
		n.Warn("the compose definition has no services")
		return nil, false
	}
	names := slices.Sorted(maps.Keys(config.Services))
	if only != "" {
		if _, ok := config.Services[only]; !ok {
			n.Warn("the compose definition has no service %q", only)
			return nil, false
		}
		names = []string{only}
	}
	var out []string
	for _, name := range names {
		want, ok := target(name)
		if !ok {
			continue
		}
		for _, vol := range config.Services[name].Volumes {
			if !vol.Long || vol.Target != want {
				continue
			}
			if vol.Source == nil {
				n.Warn("the compose definition mounts a volume at %s in %s with no source", want, name)
				return out, false
			}
			out = append(out, *vol.Source)
		}
	}
	return out, true
}

// WriteNewProofSetMarkers is write_new_proof_set_markers: allow the next
// `piri init` of each named Piri that has no config naming a proof set to
// create one, by writing allow-new-proof-set into its data directory. Every
// other start runs init with --require-existing-proof-set, so this marker is
// the only way a Piri creates a proof set, and provision-apps.sh the only
// caller. The entrypoint deletes the marker once a config names a proof set,
// and deletes and ignores one it finds next to such a config.
//
// A Piri that already has a config gets no marker: the test is the per-Piri
// form of provision-apps.sh's piri_needs_init. One whose data directory does
// not exist gets none either; deploy-apps.sh leaves an unmounted Piri
// stopped.
//
// Owned by root, mode 0644: the containers run as 0:0 (compose.yml's
// x-piri-base), so the entrypoint can delete it from the 0755 root-owned data
// directory.
func (n *Node) WriteNewProofSetMarkers(services ...string) {
	for _, service := range services {
		dir := n.PiriDataDir(service)
		config := dir + "/piri-config.toml"
		if n.Files.IsFile(config) {
			if data, err := n.Files.Read(config); err == nil && strings.Contains(string(data), "proof_set") {
				continue
			}
		}
		if !n.Files.IsDir(dir) {
			n.Warn("  %s: %s does not exist, so no permission to create a proof set", service, dir)
			continue
		}
		if err := n.Files.WriteAtomic(dir+"/allow-new-proof-set", nil, 0o644); err != nil {
			n.Die("could not write %s/allow-new-proof-set", dir)
		}
		n.Say("  %s: allowed to create a proof set on its first init", service)
	}
}

var libPiriContainerName = regexp.MustCompile(`^filone-piri(-[0-9]+)?$`)

// PiriContainers is piri_containers: the Piri containers on this box, in
// index order. Read from Docker rather than from compose, for the reason
// given at ContainerExists.
func (n *Node) PiriContainers() []string {
	r := n.Exec(sys.Cmd{Argv: []string{"docker", "ps", "-a", "--format", "{{.Names}}"}, Stderr: n.Stderr})
	if !r.OK() {
		n.Die("could not list containers")
	}
	var out []string
	for _, name := range strings.Split(r.Out(), "\n") {
		if libPiriContainerName.MatchString(name) {
			out = append(out, name)
		}
	}
	libSortPiris(out, "filone-piri")
	return out
}

var libAppDatabase = regexp.MustCompile(`^(ingot|piri(_[0-9]+)?)$`)

// EnsureAppDatabase is ensure_app_database: create an app's Postgres
// database unless it exists: `ingot` for Ingot, and `piri_<n>` for
// `piri-<n>`, owned by the role postgres-init creates for that app. Done by
// the apps deploy rather than by postgres-init, so adding a Piri to
// compose.yml needs no platform change: a platform deploy stops every app.
//
// Needs POSTGRES_ADMIN_PASSWORD. It reaches psql through the environment,
// never as an argument.
func (n *Node) EnsureAppDatabase(service string) {
	database := strings.ReplaceAll(service, "-", "_")
	// The name goes into SQL unquoted by psql, so only names of the apps.
	if !libAppDatabase.MatchString(database) {
		n.Die("'%s' is not an app service name", service)
	}
	owner := "piri"
	if database == "ingot" {
		owner = "ingot"
	}
	// By label rather than through ComposePlatform: after a reboot reconcile
	// runs the apps deploy alone, and the platform's env files on the tmpfs
	// are gone.
	// The password reaches the one docker exec below, as PGPASSWORD, and no
	// other process.
	env := n.Env.Clone()
	password := env.Get("POSTGRES_ADMIN_PASSWORD")
	env.Unset("POSTGRES_ADMIN_PASSWORD")
	ps := n.Exec(sys.Cmd{Argv: []string{"docker", "ps", "-q", "--filter", "label=com.docker.compose.project=filone-platform",
		"--filter", "label=com.docker.compose.service=postgres"}, Env: env.Environ(), Stderr: n.Stderr})
	if !ps.OK() {
		n.Exit(ps.Code)
	}
	container := ps.Out()
	if container == "" {
		n.Die("Postgres is not running; deploy the platform first")
	}
	sql := "SELECT 'CREATE DATABASE \"" + database + "\" OWNER \"" + owner + "\"' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = '" + database + "')\n\\gexec\n"
	r := n.Exec(sys.Cmd{
		Argv:   []string{"docker", "exec", "-i", "-e", "PGPASSWORD", container, "psql", "-h", "127.0.0.1", "-U", "admin", "-d", "admin", "-v", "ON_ERROR_STOP=1", "--quiet"},
		Env:    env.With("PGPASSWORD=" + password),
		Stdin:  []byte(sql),
		Stdout: n.Stdout, Stderr: n.Stderr,
	})
	if !r.OK() {
		n.Die("could not create the %s database", database)
	}
}
