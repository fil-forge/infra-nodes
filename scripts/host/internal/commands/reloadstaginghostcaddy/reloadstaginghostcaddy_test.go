package reloadstaginghostcaddy

// reload-staging-host-caddy.sh had no test of its own.

import (
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

type hc struct {
	*systest.Env
	status int
}

func newCase(t *testing.T, hostCaddy string) *hc {
	t.Helper()
	c := &hc{Env: systest.New(t)}
	c.Mkdir("/mnt/fil-one/control")
	c.Write("/etc/fil-one/node.conf", "FILONE_NODE=staging/eu-central-3\nFILONE_CHECKOUT=/opt/fil-one\n")
	env := "FILONE_NODE=staging/eu-central-3\n"
	if hostCaddy != "" {
		env += "FILONE_HOST_CADDY=" + hostCaddy + "\n"
	}
	c.Write("/opt/fil-one/nodes/staging/eu-central-3/node.env", env)
	c.Write(Caddyfile, "import /opt/fil-one/nodes/staging/eu-central-3/platform/config/caddy/host-caddy.caddy\n")
	c.WriteMode("/usr/bin/caddy", "", 0o755)
	return c
}

func (c *hc) run() { c.status = c.Main(func() { Main(c.Host, nil) }) }

func (c *hc) check(t *testing.T, description string, ok bool) {
	t.Helper()
	if !ok {
		t.Errorf("%s\ncalls: %q\noutput:\n%s", description, c.Run.Lines(), c.Output.String())
	}
}

func TestANodeWithoutTheHostCaddy(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"", "false"} {
		c := newCase(t, value)
		c.run()
		c.check(t, "exits zero", c.status == 0)
		c.check(t, "does nothing", len(c.Run.Lines()) == 0 && c.Output.String() == "")
	}
}

func TestReloads(t *testing.T) {
	t.Parallel()
	c := newCase(t, "true")
	c.run()
	c.check(t, "exits zero", c.status == 0)
	c.check(t, "validates, then reloads", strings.Join(c.Run.Lines(), "\n") ==
		"caddy validate --config /root/storacha/caddy/Caddyfile --adapter caddyfile\nsystemctl reload caddy-guppy")
	c.check(t, "says so", c.Output.String() == "host Caddy validated and caddy-guppy reloaded\n")
}

func TestAConfigurationCaddyRefuses(t *testing.T) {
	t.Parallel()
	c := newCase(t, "true")
	c.Run.On(systest.Fail(1, "Error: adapting config using caddyfile: unrecognized directive: bogus\n"), "caddy", "validate")
	c.run()
	c.check(t, "exits with caddy's status", c.status == 1)
	c.check(t, "passes on caddy's answer", strings.Contains(c.Output.String(), "unrecognized directive: bogus"))
	c.check(t, "reloads nothing", !c.Run.RanPrefix("systemctl"))
}

func TestTheReloadFails(t *testing.T) {
	t.Parallel()
	c := newCase(t, "true")
	c.Run.On(sys.Result{Code: 5}, "systemctl", "reload")
	c.run()
	c.check(t, "exits with systemctl's status", c.status == 5)
	c.check(t, "does not say it reloaded", !strings.Contains(c.Output.String(), "reloaded"))
}

func TestNoCaddyfile(t *testing.T) {
	t.Parallel()
	c := newCase(t, "true")
	if err := c.Files.Remove(Caddyfile); err != nil {
		t.Fatal(err)
	}
	c.run()
	c.check(t, "exits non-zero", c.status == 1)
	c.check(t, "says why", c.Output.String() == "ERROR: host Caddyfile is missing: /root/storacha/caddy/Caddyfile\n")
	c.check(t, "runs nothing", len(c.Run.Lines()) == 0)
}

func TestNoCaddy(t *testing.T) {
	t.Parallel()
	c := newCase(t, "true")
	if err := c.Files.Remove("/usr/bin/caddy"); err != nil {
		t.Fatal(err)
	}
	c.run()
	c.check(t, "exits non-zero", c.status == 1)
	c.check(t, "says why", c.Output.String() == "ERROR: caddy is not installed on the host\n")
	c.check(t, "runs nothing", len(c.Run.Lines()) == 0)
}
