package bootstrapstaging

import (
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const caddyBefore = "example.org {\n\trespond \"hi\"\n}\n"

// newHost is a staging host that passes every check: the checkout, its
// units and Caddy snippet, the host Caddyfile, docker and ufw on PATH, and a
// Docker without a filone network.
func newHost(t *testing.T) *systest.Env {
	t.Helper()
	e := systest.New(t)
	e.Mkdir(checkout + "/.git")
	e.Write(snippet, "handle /fil-one/* {}\n")
	e.Write(caddyfile, caddyBefore)
	e.Write(checkout+"/systemd/filone-reconcile.service", "[Service]\n")
	e.Write(checkout+"/systemd/filone-reconcile.timer", "[Timer]\n")
	e.WriteMode("/usr/bin/docker", "", 0o755)
	e.WriteMode("/usr/sbin/ufw", "", 0o755)
	e.Mkdir("/etc/tmpfiles.d")
	e.Mkdir("/etc/systemd/system")
	e.Run.On(systest.OK("2.40.3+ds1-0ubuntu1\n"), "docker", "compose", "version", "--short")
	e.Run.On(systest.Fail(1, "network filone not found\n"), "docker", "network", "inspect")
	return e
}

func run(e *systest.Env) int { return e.Main(func() { Main(e.Host, nil) }) }

func TestFirstRun(t *testing.T) {
	t.Parallel()
	e := newHost(t)
	code := run(e)
	e.Check(code == 0, "succeeds")
	e.Check(e.Read("/etc/fil-one/node.conf") == "FILONE_NODE=staging/eu-central-3\nFILONE_CHECKOUT=/root/fil-one/infra-nodes\nFILONE_GIT_REF=main\nFILONE_HOST_CADDY=true\n", "writes node.conf")
	e.Check(e.Mode("/etc/fil-one/node.conf") == 0o644, "node.conf is 0644")
	e.Check(e.Read("/etc/tmpfiles.d/filone.conf") == "d /run/fil-one 0700 root root -\nd /run/fil-one/secrets 0700 root root -\nd /run/fil-one/bao 0700 root root -\n", "writes the tmpfiles.d entries")
	for _, d := range []string{"/mnt/data/fil-one/control/openbao", "/mnt/data/fil-one/control/state/metrics", "/mnt/data/fil-one/data/piri-0",
		"/mnt/data/fil-one/data/piri-1", "/mnt/data/fil-one/data/piri-2", "/var/lib/fil-one/ingot", "/var/lib/fil-one/postgresql", "/etc/fil-one"} {
		e.Check(e.Files.IsDir(d) && e.Mode(d) == 0o755, "creates %s 0755", d)
	}
	for _, d := range []string{"/run/fil-one", "/run/fil-one/secrets", "/run/fil-one/bao"} {
		e.Check(e.Files.IsDir(d) && e.Mode(d) == 0o700, "creates %s 0700", d)
	}
	e.Check(e.Read("/etc/systemd/system/filone-reconcile.timer") == "[Timer]\n" && e.Read("/etc/systemd/system/filone-reconcile.service") == "[Service]\n", "installs the units")
	e.Check(e.Mode("/etc/systemd/system/filone-reconcile.timer") == 0o644, "installs the units 0644")
	e.Check(e.Read(caddyfile) == caddyBefore+"\n# FilOne staging appliance. The snippet stays in the checked-out repository.\nimport "+snippet+"\n", "imports the snippet into the host Caddyfile")
	e.Check(strings.HasPrefix(e.Read("/etc/fil-one/bootstrap-complete"), "2027-01-15T"), "writes the completion stamp with date -Is")
	e.Check(e.Out.String() == "staging bootstrap complete\n", "says it is complete, and nothing else")
	want := []string{
		"docker compose version --short",
		"docker network inspect filone",
		"docker network create --subnet 172.18.0.0/16 filone",
		"systemctl daemon-reload",
		"ufw allow from 172.18.0.0/16 to any port 443 proto tcp comment FilOne Docker to host Caddy",
		"ufw allow from 172.18.0.0/16 to any port 4318 proto tcp comment FilOne Docker to host Alloy OTLP",
		"/usr/local/bin/filone-host reload-staging-host-caddy",
	}
	e.Check(strings.Join(e.Run.Lines(), "\n") == strings.Join(want, "\n"), "runs the commands in order:\n%s", strings.Join(e.Run.Lines(), "\n"))

	// A second run keeps one import.
	e.Run.Reset()
	e.Run.On(systest.OK(""), "docker", "network", "inspect", "filone")
	e.Run.On(systest.OK("172.18.0.0/16\n"), "docker", "network", "inspect", "-f")
	e.Check(run(e) == 0, "a second run succeeds")
	e.Check(strings.Count(e.Read(caddyfile), "import "+snippet) == 1, "a second run adds no second import")
	e.Check(!e.Run.RanPrefix("docker network create"), "a second run leaves the network alone")
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, message string
		setup         func(e *systest.Env)
	}{
		{"not root", "ERROR: must run as root\n", func(e *systest.Env) { e.UID = 1000 }},
		{"no checkout", "ERROR: expected checkout at /root/fil-one/infra-nodes\n", func(e *systest.Env) { e.Files.RemoveAll(checkout + "/.git") }},
		{"no snippet", "ERROR: staging Caddy snippet is missing: " + snippet + "\n", func(e *systest.Env) { e.Files.Remove(snippet) }},
		{"no Caddyfile", "ERROR: host Caddyfile is missing: " + caddyfile + "\n", func(e *systest.Env) { e.Files.Remove(caddyfile) }},
		{"no docker", "ERROR: docker is not installed\n", func(e *systest.Env) { e.Files.Remove("/usr/bin/docker") }},
		{"no compose plugin", "ERROR: the docker compose plugin is not installed\n", func(e *systest.Env) {
			e.Run.On(systest.Fail(1, "unknown command\n"), "docker", "compose")
		}},
		{"old Compose", "ERROR: Docker Compose v2.39.1 is installed; FilOne needs 2.40 or later\n", func(e *systest.Env) {
			e.Run.On(systest.OK("v2.39.1\n"), "docker", "compose")
		}},
		{"no ufw", "ERROR: ufw is not installed\n", func(e *systest.Env) { e.Files.Remove("/usr/sbin/ufw") }},
		{"filone network on another subnet", "ERROR: filone network uses 10.99.0.0/16, expected 172.18.0.0/16\n", func(e *systest.Env) {
			e.Run.On(systest.OK(""), "docker", "network", "inspect", "filone")
			e.Run.On(systest.OK("10.99.0.0/16\n"), "docker", "network", "inspect", "-f")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newHost(t)
			c.setup(e)
			e.Check(run(e) == 1, "exits 1")
			e.Check(e.Err.String() == c.message, "says %q", c.message)
			e.Check(!e.Files.Exists("/etc/fil-one/node.conf"), "writes no node.conf")
		})
	}
}

// A unit glob that matches nothing fails the run after the other units are
// installed, as install does with a source it cannot stat.
func TestNoTimers(t *testing.T) {
	t.Parallel()
	e := newHost(t)
	e.Files.Remove(checkout + "/systemd/filone-reconcile.timer")
	e.Check(run(e) == 1, "exits 1")
	e.Check(e.Err.String() == "install: cannot stat '/root/fil-one/infra-nodes/systemd/filone-*.timer': No such file or directory\n", "names the pattern")
	e.Check(e.Files.IsFile("/etc/systemd/system/filone-reconcile.service"), "installs the services")
	e.Check(!e.Run.Ran("systemctl daemon-reload"), "does not reload systemd")
}
