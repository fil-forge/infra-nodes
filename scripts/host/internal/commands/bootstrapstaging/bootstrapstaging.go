// Package bootstrapstaging is bootstrap-staging-eu-central-3: prepare the
// Servers.com host for the staging/eu-central-3 FilOne appliance.
//
// One host, not every staging node: the checkout path, the host Caddyfile and
// the data directories below are this machine's. Another bare-metal node gets
// a command of its own rather than a flag on this one.
//
// This command owns only FilOne paths, units, Docker networking and the one
// Caddy import below. Lotus, Caddy's other sites and unrelated host workloads
// remain under their existing owner.
package bootstrapstaging

import (
	"errors"
	"io/fs"
	"regexp"
	"strconv"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name.
const Name = "bootstrap-staging-eu-central-3"

const (
	checkout     = "/root/fil-one/infra-nodes"
	caddyfile    = "/root/storacha/caddy/Caddyfile"
	snippet      = checkout + "/nodes/staging/eu-central-3/platform/config/caddy/host-caddy.caddy"
	importLine   = "import " + snippet
	filoneSubnet = "172.18.0.0/16"
)

const tmpfilesConf = `d /run/fil-one 0700 root root -
d /run/fil-one/secrets 0700 root root -
d /run/fil-one/bao 0700 root root -
`

const nodeConf = `FILONE_NODE=staging/eu-central-3
FILONE_CHECKOUT=/root/fil-one/infra-nodes
FILONE_GIT_REF=main
FILONE_HOST_CADDY=true
`

var composeVersionRE = regexp.MustCompilePOSIX(`^v?([0-9]+)\.([0-9]+)`)

type bootstrap struct{ h *sys.Host }

// Main runs bootstrap-staging-eu-central-3.
func Main(h *sys.Host, args []string) {
	b := &bootstrap{h}
	b.run()
}

func (b *bootstrap) run() {
	h := b.h
	if h.UID != 0 {
		h.Die("must run as root")
	}
	if !h.Files.IsDir(checkout + "/.git") {
		h.Die("expected checkout at %s", checkout)
	}
	// [ -r ] is true of anything that exists, for root.
	if !h.Files.Exists(snippet) {
		h.Die("staging Caddy snippet is missing: %s", snippet)
	}
	if !h.Files.Exists(caddyfile) {
		h.Die("host Caddyfile is missing: %s", caddyfile)
	}
	if !b.lookPath("docker") {
		h.Die("docker is not installed")
	}
	// This host brings its own Docker, so it is the one place an old Compose
	// can appear. deploy-apps runs `pull --policy missing`, and 2.40 is the
	// oldest Compose verified to have it. The version reads like
	// 2.40.3+ds1-0ubuntu1 or 5.7.0; only the major and minor are compared.
	r := h.Cmd("docker", "compose", "version", "--short")
	if !r.OK() {
		h.Die("the docker compose plugin is not installed")
	}
	version := r.Out()
	m := composeVersionRE.FindStringSubmatch(version)
	if m == nil {
		h.Die("cannot read the Compose version from '%s'", version)
	}
	if major, minor := atoi(m[1]), atoi(m[2]); major < 2 || (major == 2 && minor < 40) {
		h.Die("Docker Compose %s is installed; FilOne needs 2.40 or later", version)
	}
	if !b.lookPath("ufw") {
		h.Die("ufw is not installed")
	}

	// Postgres's directory too: the image keeps the cluster 0700 in 18/docker
	// below it, and its postgres user has to pass through to reach that.
	b.installDirs(0o755,
		"/mnt/data/fil-one/control/openbao",
		"/mnt/data/fil-one/control/state/metrics",
		"/mnt/data/fil-one/data/piri-0",
		"/mnt/data/fil-one/data/piri-1",
		"/mnt/data/fil-one/data/piri-2",
		"/var/lib/fil-one/ingot",
		"/var/lib/fil-one/postgresql")
	b.installDirs(0o700, "/run/fil-one", "/run/fil-one/secrets", "/run/fil-one/bao")
	b.installDirs(0o755, "/etc/fil-one")
	b.redirect("/etc/tmpfiles.d/filone.conf", tmpfilesConf)

	if h.Quiet("docker", "network", "inspect", "filone") {
		actual := h.Out("docker", "network", "inspect", "-f", "{{(index .IPAM.Config 0).Subnet}}", "filone")
		if actual != filoneSubnet {
			h.Warn("ERROR: filone network uses %s, expected %s", actual, filoneSubnet)
			h.Exit(1)
		}
	} else {
		h.StreamOK("docker", "network", "create", "--subnet", filoneSubnet, "filone")
	}

	b.redirect("/etc/fil-one/node.conf", nodeConf)

	b.installUnits()
	h.StreamOK("systemctl", "daemon-reload")

	b.addCaddyImport()

	h.StreamOK("ufw", "allow", "from", filoneSubnet, "to", "any", "port", "443", "proto", "tcp", "comment", "FilOne Docker to host Caddy")
	h.StreamOK("ufw", "allow", "from", filoneSubnet, "to", "any", "port", "4318", "proto", "tcp", "comment", "FilOne Docker to host Alloy OTLP")

	h.StreamOK(h.Self, "reload-staging-host-caddy")
	b.redirect("/etc/fil-one/bootstrap-complete", h.Now().Format("2006-01-02T15:04:05-07:00")+"\n")
	h.Say("staging bootstrap complete")
}

// lookPath is command -v for a program: an executable file in a directory of
// PATH.
func (b *bootstrap) lookPath(name string) bool {
	for _, dir := range strings.Split(b.h.Env.Get("PATH"), ":") {
		if dir == "" {
			dir = "."
		}
		fi, err := b.h.Files.Stat(dir + "/" + name)
		if err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}

// installDirs is install -d -m mode: every directory is tried, and a failure
// ends the run after the rest, as set -e does with install's status.
func (b *bootstrap) installDirs(mode fs.FileMode, dirs ...string) {
	failed := false
	for _, d := range dirs {
		if err := b.h.Files.InstallDir(d, mode); err != nil {
			b.h.Warn("install: cannot create directory '%s': %s", d, strerror(err))
			failed = true
		}
	}
	if failed {
		b.h.Exit(1)
	}
}

// redirect is `cat >path`: the content replaced, a file that exists keeping
// its mode and a new one made 0644.
func (b *bootstrap) redirect(p, data string) {
	mode := fs.FileMode(0o644)
	if fi, err := b.h.Files.Stat(p); err == nil {
		mode = fi.Mode().Perm()
	}
	if err := b.h.Files.WriteAtomic(p, []byte(data), mode); err != nil {
		b.h.Warn("%s: %s", p, strerror(err))
		b.h.Exit(1)
	}
}

// installUnits is install -m 0644 <checkout>/systemd/filone-*.service
// <checkout>/systemd/filone-*.timer /etc/systemd/system/: a pattern that
// matches nothing is passed as it is, which install cannot stat, after it has
// copied the rest.
func (b *bootstrap) installUnits() {
	h := b.h
	failed := false
	for _, pattern := range []string{checkout + "/systemd/filone-*.service", checkout + "/systemd/filone-*.timer"} {
		units := h.Files.Glob(pattern)
		if len(units) == 0 {
			h.Warn("install: cannot stat '%s': No such file or directory", pattern)
			failed = true
		}
		for _, unit := range units {
			dst := "/etc/systemd/system/" + sys.TrimPrefixLongest(unit, "/")
			data, err := h.Files.Read(unit)
			if err == nil {
				err = h.Files.WriteAtomic(dst, data, 0o644)
			}
			if err != nil {
				h.Warn("install: cannot create regular file '%s': %s", dst, strerror(err))
				failed = true
			}
		}
	}
	if failed {
		h.Exit(1)
	}
}

// addCaddyImport adds the import of the staging snippet to the host
// Caddyfile, once.
func (b *bootstrap) addCaddyImport() {
	h := b.h
	data, err := h.Files.Read(caddyfile)
	if err != nil {
		// Root reads any file, so this is a directory, which bash's >> then
		// failed to open as well.
		h.Warn("grep: %s: %s", caddyfile, strerror(err))
		h.Exit(1)
	}
	for _, line := range sys.Lines(string(data)) {
		if line == importLine {
			return
		}
	}
	fi, err := h.Files.Stat(caddyfile)
	mode := fs.FileMode(0o644)
	if err == nil {
		mode = fi.Mode().Perm()
	}
	data = append(data, []byte("\n# FilOne staging appliance. The snippet stays in the checked-out repository.\n"+importLine+"\n")...)
	if err := h.Files.WriteAtomic(caddyfile, data, mode); err != nil {
		h.Warn("%s: %s", caddyfile, strerror(err))
		h.Exit(1)
	}
}

// strerror is an error's system message as the C library spells it, "No
// such file or directory".
func strerror(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	s := err.Error()
	if s != "" {
		s = strings.ToUpper(s[:1]) + s[1:]
	}
	return s
}

// atoi reads a decimal the way test's -lt does, leading zeros and all; a
// number too long for it compares as the largest.
func atoi(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 1<<63 - 1
	}
	return n
}
