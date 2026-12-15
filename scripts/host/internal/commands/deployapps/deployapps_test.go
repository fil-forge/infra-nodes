package deployapps

// The port of tests/deploy-apps.test.sh: the Piri rollout. A Piri that never
// comes up healthy: the other Piris and Ingot are still started, the deploy
// fails naming it, and nothing records it as deployed. Also a Piri whose
// proving gate never opens, and a rollout halted by a Piri recreated for a
// change. Then the checks lib.test.sh made on deploy-apps.sh's source, as
// behaviour.
//
// The bash test stubbed lib.sh's functions. Here the node package runs for
// real against a fake docker and bao, with every rendered file and recorded
// hash already what this run produces, so that, as in the bash stubs, only
// an image that differs marks a Piri changed. Each case sets which Piris are
// running, which changed, which never turn healthy and whose gate never
// opens; it reads the compose ups and gates off the commands, and a hash
// record off the file it rewrites.

import (
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const (
	nodeName = "testnode"
	checkout = "/opt/fil-one"
	nodeDir  = checkout + "/nodes/" + nodeName
	stateDir = "/mnt/fil-one/control/state"
)

var piris = []string{"piri-0", "piri-1", "piri-2"}

type ac struct {
	*systest.Env
	mu     sync.Mutex
	calls  []string
	status int

	running, changed, broken, gateFails map[string]bool
	// mutate, when set, changes the node before the run.
	mutate func(c *ac)
	// failChild fails a child command by name.
	failChild map[string]bool

	hashes map[string]string
	inodes map[string]uint64
}

func set(list string) map[string]bool {
	m := map[string]bool{}
	for _, s := range sys.Fields(list) {
		m[s] = true
	}
	return m
}

// deploy runs an apps deploy with <running>, <changed>, <broken> and <gate
// fails>, each a space-separated list of services.
func deploy(t *testing.T, running, changed, broken, gateFails string, mutate ...func(c *ac)) *ac {
	t.Helper()
	c := &ac{Env: systest.New(t), running: set(running), changed: set(changed), broken: set(broken),
		gateFails: set(gateFails), failChild: map[string]bool{}, hashes: map[string]string{}, inodes: map[string]uint64{}}
	c.setup()
	for _, m := range mutate {
		m(c)
	}
	c.status = c.Main(func() { Main(c.Host, nil) })
	return c
}

func (c *ac) setup() {
	for _, d := range []string{"/etc/systemd/system", "/run/fil-one", "/mnt/fil-one/control", checkout + "/systemd"} {
		c.Mkdir(d)
	}
	for _, s := range piris {
		c.Mkdir("/mnt/fil-one/data/" + s)
	}
	c.Write("/etc/fil-one/node.conf", "FILONE_NODE="+nodeName+"\nFILONE_CHECKOUT="+checkout+"\n")
	c.Write("/etc/fil-one/bao-token", "host-token\n")
	c.Write(nodeDir+"/node.env", strings.Join([]string{
		"FILONE_NODE=" + nodeName, "STAGE=test", "REGION_LABEL=test-1", "FILONE_TAKES_BACKUPS=false",
		"PAYER_ADDRESS=0x1", "INGOT_LOCAL_BLOB_MAX_BYTES=1000000",
		"PDP_VERIFIER_ADDRESS=0x2", "FWSS_VIEW_ADDRESS=0x3",
		"LOTUS_RPC_URL=https://lotus.invalid", "OPERATOR_EMAIL=ops@example.invalid", ""}, "\n"))
	c.Write(nodeDir+"/apps/config/piri/piri-base-config.toml.tpl", "base\n")
	c.Write(nodeDir+"/apps/templates/apps.env.tpl", "CHAIN_RPC_TOKEN=${CHAIN_RPC_TOKEN}\n")
	c.Write(nodeDir+"/apps/config/ingot/config.yaml.tpl", "token: ${INGOT_REGIONKEY_TOKEN}\n")

	c.Run.Handle(func(cmd sys.Cmd) (sys.Result, bool) { return c.answer(cmd), true })

	// Every rendered file and key as this run renders it, so none reads as
	// changed.
	n := node.New(c.Host)
	n.NodeDir = nodeDir
	secrets := map[string]string{
		"piri-base-config.toml": "base\n",
		"apps.env":              "CHAIN_RPC_TOKEN=value\n",
		"ingot-config.yaml":     "token: value\n",
		"ingot.pem":             "value\n",
		"hilt-ingot-proof.txt":  "value\n",
	}
	for _, s := range piris {
		secrets[s+".pem"] = "value\n"
		secrets[s+"-owner-wallet.hex"] = n.PiriWalletHex("0a0b")
	}
	for f, content := range secrets {
		c.WriteMode(node.SecretsDir+"/"+f, content, 0o400)
	}
	// And every service's definition as recorded.
	for _, s := range append(append([]string(nil), piris...), "ingot") {
		name := "apps-" + s
		c.hashes[name] = n.ComposeConfigHash(n.ComposeApps, s, "")
		p := stateDir + "/" + name + ".sha256"
		c.Write(p, c.hashes[name]+"\n")
		c.inodes[name] = c.inode(p)
	}
	c.Run.Reset()
	c.calls = nil
}

func (c *ac) inode(p string) uint64 {
	fi, err := os.Stat(c.Files.Path(p))
	if err != nil {
		return 0
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}

func (c *ac) log(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, s)
}

func (c *ac) definition() string {
	var b strings.Builder
	b.WriteString(`{"name": "filone-apps", "services": {"ingot": {"image": "i@sha256:1", "restart": "unless-stopped"}`)
	for _, s := range piris {
		b.WriteString(`, "` + s + `": {"image": "p@sha256:1", "restart": "unless-stopped", "volumes": [{"type": "bind", "source": "/mnt/fil-one/data/` + s + `", "target": "/data/piri"}]}`)
	}
	b.WriteString("}}\n")
	return b.String()
}

var composeArgs = regexp.MustCompile(`^docker compose .* --env-file \S+ (.*)$`)

func (c *ac) answer(cmd sys.Cmd) sys.Result {
	line := strings.Join(cmd.Argv, " ")
	switch {
	case cmd.Argv[0] == c.Self:
		name := cmd.Argv[1]
		if name == "pdp-gate" {
			c.log("gate " + strings.Join(cmd.Argv[2:], " "))
			if c.gateFails[cmd.Argv[2]] {
				return sys.Result{Code: 1}
			}
			return sys.Result{}
		}
		c.log(name)
		if c.failChild[name] {
			return sys.Result{Code: 1}
		}
		return sys.Result{}
	case cmd.Argv[0] == "systemctl":
		return sys.Result{Code: 1}
	case strings.HasPrefix(line, "git -C "+checkout+" rev-parse HEAD"):
		return systest.OK("0123456789abcdef0123456789abcdef01234567\n")
	case strings.HasPrefix(line, "docker exec -i -e BAO_ADDR="):
		switch {
		case strings.Contains(line, " kv get -mount=filone -field=owner_wallet_key "):
			return systest.OK("0a0b")
		case strings.Contains(line, " kv get "):
			return systest.OK("value")
		}
		return sys.Result{}
	case strings.HasPrefix(line, "docker compose --project-directory "+nodeDir+"/apps") && strings.Contains(line, " config --no-interpolate --services"):
		return systest.OK("ingot\n" + strings.Join(piris, "\n") + "\n")
	case strings.HasPrefix(line, "docker compose --project-directory "+nodeDir+"/apps") && strings.HasSuffix(line, " config --no-interpolate --format json"):
		return systest.OK(c.definition())
	case strings.HasPrefix(line, "docker ps -q --filter label=com.docker.compose.project=filone-platform"):
		return systest.OK("pg\n")
	case strings.HasPrefix(line, "docker exec -i -e PGPASSWORD pg psql "):
		return sys.Result{}
	case strings.HasPrefix(line, "docker ps -a --format {{.Names}}"):
		return systest.OK("filone-piri-0\nfilone-piri-1\nfilone-piri-2\n")
	case strings.HasPrefix(line, "docker inspect -f {{.State.Running}} "):
		if c.running[strings.TrimPrefix(cmd.Argv[4], "filone-")] {
			return systest.OK("true\n")
		}
		return systest.OK("false\n")
	case strings.HasPrefix(line, "docker inspect -f {{.Image}} "):
		if c.changed[strings.TrimPrefix(cmd.Argv[4], "id-")] {
			return systest.OK("sha256:old\n")
		}
		return systest.OK("sha256:new\n")
	case strings.HasPrefix(line, "docker image inspect -f {{.Id}} "):
		return systest.OK("sha256:new\n")
	case strings.HasPrefix(line, "docker inspect -f {{.Name}}|"):
		var out strings.Builder
		for _, id := range cmd.Argv[4:] {
			health := "healthy"
			if c.broken[strings.TrimPrefix(id, "id-")] {
				health = "unhealthy"
			}
			out.WriteString("/filone-" + strings.TrimPrefix(id, "id-") + "|running|" + health + "|0|0|2020-01-01T00:00:00Z\n")
		}
		return systest.OK(out.String())
	case strings.HasPrefix(line, "docker stop "):
		c.log(line)
		return sys.Result{}
	}
	m := composeArgs.FindStringSubmatch(line)
	if m == nil {
		return sys.Result{}
	}
	args := strings.Fields(m[1])
	switch args[0] {
	case "up":
		c.log(m[1])
	case "config":
		return systest.OK(c.definition())
	case "ps":
		names := args[2:]
		if len(names) == 0 {
			names = append([]string{"ingot"}, piris...)
		}
		var out strings.Builder
		for _, s := range names {
			out.WriteString("id-" + s + "\n")
		}
		return systest.OK(out.String())
	}
	return sys.Result{}
}

func (c *ac) check(t *testing.T, description string, ok bool) {
	t.Helper()
	if !ok {
		t.Errorf("%s\ncalls: %q\noutput:\n%s", description, c.calls, c.Output.String())
	}
}

// called is grep -qxE over the calls: a compose up's arguments, "gate
// <service>", a child's name, or a docker stop.
func (c *ac) called(pattern string) bool {
	re := regexp.MustCompile("^(?:" + pattern + ")$")
	for _, l := range c.calls {
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

// recorded reports whether the deploy rewrote a service's recorded hash.
func (c *ac) recorded(name string) bool {
	p := stateDir + "/" + name + ".sha256"
	return c.inode(p) != c.inodes[name] && c.Read(p) == c.hashes[name]+"\n"
}

func (c *ac) stamped() bool { return c.Exists(stateDir + "/deploys/apps") }

func (c *ac) said(s string) bool { return strings.Contains(c.Output.String(), s) }

// --- A Piri that never comes up healthy ---------------------------------------

func TestNothingChangedEverythingStoppedPiri0Broken(t *testing.T) {
	t.Parallel()
	c := deploy(t, "", "", "piri-0", "")
	c.check(t, "tries piri-0", c.called("up -d --no-recreate --no-deps piri-0"))
	c.check(t, "starts piri-1", c.called("up -d --no-recreate --no-deps piri-1"))
	c.check(t, "starts piri-2", c.called("up -d --no-recreate --no-deps piri-2"))
	c.check(t, "starts Ingot", c.called("up -d --no-recreate ingot"))
	c.check(t, "fails", c.status != 0)
	c.check(t, "names piri-0 in the failure", c.said("deployed every app but piri-0, which did not come up healthy"))
	c.check(t, "records the Piris that came up", c.recorded("apps-piri-1") && c.recorded("apps-piri-2"))
	c.check(t, "does not record piri-0", !c.recorded("apps-piri-0"))
	c.check(t, "does not stamp a success", !c.stamped())
}

func TestNothingChangedEverythingStoppedIngotBroken(t *testing.T) {
	t.Parallel()
	c := deploy(t, "", "", "ingot", "")
	c.check(t, "starts every Piri", c.called("up .* piri-0") && c.called("up .* piri-1") && c.called("up .* piri-2"))
	c.check(t, "fails", c.status != 0)
	c.check(t, "does not stamp a success", !c.stamped())
}

// --- A rollout ----------------------------------------------------------------

func TestEveryPiriChangedPiri0BrokenPiri1RunningPiri2Stopped(t *testing.T) {
	t.Parallel()
	c := deploy(t, "piri-1", "piri-0 piri-1 piri-2", "piri-0", "")
	c.check(t, "recreates piri-0", c.called("up -d --force-recreate --no-deps piri-0"))
	c.check(t, "leaves the running piri-1 alone", !c.called("up .*piri-1"))
	c.check(t, "says why piri-1 was left", c.said("piri-1: something changed; left running as it is because the rollout halted at piri-0"))
	c.check(t, "recreates the stopped piri-2", c.called("up -d --force-recreate --no-deps piri-2"))
	c.check(t, "starts Ingot", c.called("up -d --no-recreate ingot"))
	c.check(t, "fails naming piri-0 and piri-1", c.said("deployed every app but piri-0 piri-1,"))
	c.check(t, "records only piri-2", c.recorded("apps-piri-2") && !c.recorded("apps-piri-0") && !c.recorded("apps-piri-1"))
}

func TestPiri0ChangedItsGateNeverOpens(t *testing.T) {
	t.Parallel()
	c := deploy(t, "piri-0 piri-1 piri-2", "piri-0", "", "piri-0")
	c.check(t, "does not recreate piri-0", !c.called("up .*piri-0"))
	c.check(t, "starts piri-1", c.called("up -d --no-recreate --no-deps piri-1"))
	c.check(t, "starts Ingot", c.called("up -d --no-recreate ingot"))
	c.check(t, "fails naming piri-0", c.said("deployed every app but piri-0,"))
}

func TestEveryPiriChangedPiri0GateNeverOpensPiri1RunningPiri2Stopped(t *testing.T) {
	t.Parallel()
	c := deploy(t, "piri-0 piri-1", "piri-0 piri-1 piri-2", "", "piri-0")
	c.check(t, "does not wait on piri-1's gate", !c.called("gate piri-1"))
	c.check(t, "leaves the running piri-1 alone", !c.called("up .*piri-1"))
	c.check(t, "recreates the stopped piri-2", c.called("up -d --force-recreate --no-deps piri-2"))
	c.check(t, "starts Ingot", c.called("up -d --no-recreate ingot"))
}

func TestEveryPiriChangedAllHealthy(t *testing.T) {
	t.Parallel()
	c := deploy(t, "piri-0 piri-1 piri-2", "piri-0 piri-1 piri-2", "", "")
	for _, service := range piris {
		c.check(t, "gates and recreates "+service,
			c.called("gate "+service) && c.called("up -d --force-recreate --no-deps "+service))
	}
	c.check(t, "succeeds", c.status == 0)
	c.check(t, "stamps a success", c.stamped())
}

// --- What lib.test.sh checked in deploy-apps.sh's source ----------------------

// lib.test.sh: "checks the apps' inputs".
func TestChecksTheAppsInputs(t *testing.T) {
	t.Parallel()
	c := deploy(t, "", "", "", "", func(c *ac) {
		c.Write(nodeDir+"/node.env", strings.Replace(c.Read(nodeDir+"/node.env"), "INGOT_LOCAL_BLOB_MAX_BYTES=1000000", "INGOT_LOCAL_BLOB_MAX_BYTES=0", 1))
	})
	c.check(t, "checks the apps' inputs", c.status != 0 && c.said("INGOT_LOCAL_BLOB_MAX_BYTES in "+nodeDir+"/node.env is '0', not a"))
	c.check(t, "before it starts anything", len(c.calls) == 0)
}

// lib.test.sh: "refuses a deploy without the apps' secrets".
func TestRefusesADeployWithoutTheAppsSecrets(t *testing.T) {
	t.Parallel()
	c := deploy(t, "", "", "", "", func(c *ac) {
		c.Run.OnFunc(func(sys.Cmd) sys.Result { return sys.Result{Code: 2} },
			"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN", node.BaoContainer, "bao", "kv", "get", "-mount=filone", "-field=chain_rpc_token", "external")
	})
	c.check(t, "refuses a deploy without the apps' secrets", c.status != 0 && c.said("OpenBao has no filone/external#chain_rpc_token."))
	c.check(t, "before it starts anything", len(c.calls) == 0)
}

// lib.test.sh: "hands the import service to deploy-import.sh, outside its own
// success".
func TestHandsTheImportServiceToDeployImport(t *testing.T) {
	t.Parallel()
	c := deploy(t, "", "", "", "", func(c *ac) {
		c.failChild["deploy-rag"] = true
		c.failChild["deploy-import"] = true
	})
	c.check(t, "hands Bucket Intelligence to deploy-rag", c.called("deploy-rag"))
	c.check(t, "hands the import service to deploy-import, outside its own success",
		c.called("deploy-import") && c.status == 0 && c.stamped())
}

// --- Not in the bash test ----------------------------------------------------

// A Piri whose volume is not mounted is left stopped and out of every step,
// and the deploy fails naming it after the rest.
func TestAPiriWhoseVolumeIsNotMounted(t *testing.T) {
	t.Parallel()
	c := deploy(t, "", "", "", "", func(c *ac) {
		dev := c.Files.DeviceOf
		c.Files.DeviceOf = func(p string) (uint64, error) {
			if p == "/mnt/fil-one/data/piri-1" {
				return 1, nil
			}
			return dev(p)
		}
	})
	c.check(t, "warns", c.said("WARNING: piri-1's volume is not mounted; leaving it stopped\n"))
	c.check(t, "starts the others", c.called("up -d --no-recreate --no-deps piri-0") && c.called("up -d --no-recreate --no-deps piri-2"))
	c.check(t, "leaves it out", !c.called("up .*piri-1.*"))
	c.check(t, "fails naming it", c.status != 0 && c.said("ERROR: deployed every app but piri-1, whose volume is not mounted.\n       Mount it and the next reconcile pass starts it.\n"))
	c.check(t, "does not stamp a success", !c.stamped())
}
