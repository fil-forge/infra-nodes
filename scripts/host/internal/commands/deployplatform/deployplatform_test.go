package deployplatform

// The port of tests/deploy-platform.test.sh: how a platform deploy applies a
// change to Alloy. A change to Alloy's config file alone is reloaded into the
// running Alloy with no gate, no stopped apps and no recreate; a change to
// Alloy's definition still recreates it behind the gate with the apps
// stopped; a reload Alloy refuses fails the deploy after the rest of the
// platform has deployed, without recording Alloy's hash; and staging's move to
// PostgreSQL 18 refused while the apps hold data fails the deploy before it
// changes anything. Also that the Postgres WAL archive's config is rendered
// before Postgres is recreated and again once the apps are back, and its base
// backups are synced after the deploy stamps success.
//
// The bash test stubbed lib.sh's functions. Here the node package runs for
// real against a fake docker, bao and systemctl, and each case reads the
// events the stub logged off the commands and output they make: "gate
// piri-0" is the pdp-gate child, "stop apps" a `docker stop`, "reload alloy"
// the exec into Alloy, "refresh walg config" the warning RefreshWalgConfig
// prints when WAL-G's config cannot be rendered (no Postgres runs here), and
// "sync postgres backups" SyncPostgresBackups's first question to systemctl.

import (
	"io"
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
	nodeName = "staging/eu-central-3"
	checkout = "/opt/fil-one"
	nodeDir  = checkout + "/nodes/" + nodeName
	stateDir = "/mnt/fil-one/control/state"
	piriData = "/mnt/fil-one/data/piri-0"
)

var services = []string{"openbao", "postgres", "caddy", "alloy"}

type pc struct {
	*systest.Env
	mu     sync.Mutex
	events []string
	status int

	changed     map[string]bool
	configOnly  bool
	reloadFails bool
	refused     bool

	hashes map[string]string // what each record should hold
	inodes map[string]uint64 // the records before the run
}

// deploy runs a platform deploy with <changed> services whose hash differs
// from the recorded one, Alloy's change to its config file alone or not, a
// reload Alloy refuses or not, and staging's move to PostgreSQL 18 refused or
// not.
func deploy(t *testing.T, changed string, configOnly, reloadFails, refused bool) *pc {
	t.Helper()
	c := &pc{Env: systest.New(t), changed: map[string]bool{}, configOnly: configOnly,
		reloadFails: reloadFails, refused: refused, hashes: map[string]string{}, inodes: map[string]uint64{}}
	for _, s := range sys.Fields(changed) {
		c.changed[s] = true
	}
	c.setup()
	c.Host.Stdout = io.MultiWriter(c.Host.Stdout, eventWriter{c})
	c.Host.Stderr = io.MultiWriter(c.Host.Stderr, eventWriter{c})
	c.status = c.Main(func() { Main(c.Host, nil) })
	return c
}

func (c *pc) setup() {
	for _, d := range []string{"/etc/systemd/system", "/run/fil-one", "/mnt/fil-one/control", "/mnt/fil-one/data", checkout + "/systemd"} {
		c.Mkdir(d)
	}
	c.Write("/etc/fil-one/node.conf", "FILONE_NODE="+nodeName+"\nFILONE_CHECKOUT="+checkout+"\n")
	c.Write("/etc/fil-one/bao-token", "host-token\n")
	c.Write("/etc/fil-one/seal-token", "seal\n")
	c.Write(nodeDir+"/node.env", "FILONE_NODE="+nodeName+"\nSTAGE=test\nREGION_LABEL=test-1\n"+
		"FILONE_TAKES_BACKUPS=true\nWALG_VERSION=v3.0.10\n"+
		"GRAFANA_LOGS_URL=https://logs.invalid\nGRAFANA_METRICS_URL=https://metrics.invalid\nGRAFANA_TRACES_URL=https://traces.invalid\n"+
		"GRAFANA_LOGS_USER=1\nGRAFANA_METRICS_USER=2\nGRAFANA_TRACES_USER=3\n")
	c.Write(nodeDir+"/platform/versions.env", "POSTGRES_ARCHIVE_MODE=on\n")
	c.Write(nodeDir+"/platform/templates/platform.env.tpl", "POSTGRES_ADMIN_PASSWORD=${POSTGRES_ADMIN_PASSWORD}\n")
	c.Write(nodeDir+"/"+node.AlloyConfigPath, "logging {}\n")
	// The apps still hold data, which only matters while the move to
	// PostgreSQL 18 is refused: otherwise its cluster already exists.
	c.Write(piriData+"/piri-config.toml", "proof_set = 1\n")
	if !c.refused {
		c.Write("/var/lib/fil-one/postgresql/18/docker/PG_VERSION", "18\n")
	}

	c.Run.Handle(func(cmd sys.Cmd) (sys.Result, bool) { return c.answer(cmd), true })

	// What the last deploy recorded: the current hash for an unchanged
	// service, another for a changed one. Alloy's definition matches unless
	// its change is to more than its config file.
	n := node.New(c.Host)
	n.NodeDir = nodeDir
	for _, s := range services {
		c.hashes["platform-"+s] = n.ComposeConfigHash(n.ComposePlatform, s, "")
		c.record("platform-"+s, c.hashes["platform-"+s], c.changed[s])
	}
	for _, s := range []string{"caddy", "alloy"} {
		name := "platform-" + s + "-definition"
		c.hashes[name] = n.ComposeConfigHash(n.ComposePlatform, s, "definition")
		c.record(name, c.hashes[name], s == "alloy" && !c.configOnly)
	}
	c.Run.Reset()
	c.events = nil
}

func (c *pc) record(name, hash string, stale bool) {
	if stale {
		hash = "stale"
	}
	p := stateDir + "/" + name + ".sha256"
	c.Write(p, hash+"\n")
	c.inodes[name] = c.inode(p)
}

func (c *pc) inode(p string) uint64 {
	fi, err := os.Stat(c.Files.Path(p))
	if err != nil {
		return 0
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}

// recorded reports whether the deploy wrote a record of name, holding the
// hash it should.
func (c *pc) recorded(name string) bool {
	p := stateDir + "/" + name + ".sha256"
	return c.inode(p) != c.inodes[name] && c.Read(p) == c.hashes[name]+"\n"
}

func (c *pc) recordedAny() bool {
	for name := range c.inodes {
		if c.inode(stateDir+"/"+name+".sha256") != c.inodes[name] {
			return true
		}
	}
	return false
}

func (c *pc) event(e string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, e)
}

type eventWriter struct{ c *pc }

func (w eventWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "could not render WAL-G's config this pass") {
		w.c.event("refresh walg config")
	}
	return len(p), nil
}

var composeArgs = regexp.MustCompile(`^docker compose .* --env-file \S+ (.*)$`)

func (c *pc) answer(cmd sys.Cmd) sys.Result {
	line := strings.Join(cmd.Argv, " ")
	switch {
	case cmd.Argv[0] == c.Self:
		c.event("gate " + strings.Join(cmd.Argv[2:], " "))
		return sys.Result{}
	case cmd.Argv[0] == "systemctl":
		if strings.HasPrefix(line, "systemctl is-enabled --quiet "+node.PostgresBackupTimer) {
			c.event("sync postgres backups")
		}
		return sys.Result{Code: 1}
	case strings.HasPrefix(line, "git -C "+checkout+" rev-parse HEAD"):
		c.event("stamp platform")
		return systest.OK("0123456789abcdef0123456789abcdef01234567\n")
	case line == "docker inspect --type container filone-platform-postgres-1":
		c.event("postgres 18 check")
		return systest.Fail(1, "Error: No such container: filone-platform-postgres-1\n")
	case strings.HasPrefix(line, "docker compose --project-directory "+nodeDir+"/apps -p filone-apps config --no-interpolate --format json"):
		c.event("postgres 18 check")
		return systest.OK(`{"services": {"piri-0": {"volumes": [{"type": "bind", "source": "` + piriData + `", "target": "/data/piri"}]}}}` + "\n")
	case line == "docker compose --project-directory "+nodeDir+"/platform config --no-interpolate --format json":
		c.event("create volume dirs")
		return systest.OK(`{"services": {}}` + "\n")
	case strings.HasPrefix(line, "docker exec -i -e BAO_ADDR="):
		if strings.Contains(line, " kv get ") {
			return systest.OK("value")
		}
		return sys.Result{}
	case strings.HasPrefix(line, "docker ps -a --format {{.Names}}"):
		return systest.OK("filone-ingot\nfilone-piri-0\n")
	case strings.HasPrefix(line, "docker inspect -f {{.State.Running}} "):
		return systest.OK("true\n")
	case strings.HasPrefix(line, "docker stop "):
		c.event("stop apps")
		return systest.OK(cmd.Argv[2] + "\n")
	case strings.HasPrefix(line, "docker start "):
		c.event("start apps")
		return systest.OK(cmd.Argv[2] + "\n")
	case strings.HasPrefix(line, "docker inspect -f {{.Image}} "):
		return systest.OK("sha256:" + strings.TrimPrefix(cmd.Argv[4], "id-") + "\n")
	case strings.HasPrefix(line, "docker image inspect -f {{.Id}} "):
		return systest.OK("sha256:" + strings.TrimPrefix(cmd.Argv[5], "img-") + "\n")
	case strings.HasPrefix(line, "docker inspect -f {{.Name}}|"):
		var out strings.Builder
		for _, id := range cmd.Argv[4:] {
			out.WriteString("/" + id + "|running|healthy|0|0|2020-01-01T00:00:00Z\n")
		}
		return systest.OK(out.String())
	case strings.HasPrefix(line, "docker exec id-alloy cat "):
		data, _ := c.Files.Read(nodeDir + "/" + node.AlloyConfigPath)
		return sys.Result{Stdout: data}
	case strings.HasPrefix(line, "docker exec id-alloy timeout 60 bash -c"):
		c.event("reload alloy")
		if c.reloadFails {
			return systest.OK("HTTP/1.0 400 Bad Request\r\n\r\nunrecognized block name \"bogus\"\n")
		}
		return systest.OK("HTTP/1.0 200 OK\r\n\r\nconfig reloaded\n")
	}
	m := composeArgs.FindStringSubmatch(line)
	if m == nil {
		return sys.Result{}
	}
	args := strings.Fields(m[1])
	switch args[0] {
	case "up", "pull":
		c.event(m[1])
		return sys.Result{}
	case "config":
		if len(args) > 1 && args[1] == "--services" {
			return systest.OK(strings.Join(services, "\n") + "\n")
		}
		var b strings.Builder
		b.WriteString(`{"name": "filone-platform", "services": {`)
		for i, s := range services {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(`"` + s + `": {"image": "img-` + s + `"}`)
		}
		b.WriteString("}}\n")
		return systest.OK(b.String())
	case "ps":
		names := args[2:]
		if len(names) == 0 {
			names = services
			if strings.Contains(line, " -p filone-apps ") {
				names = []string{"piri-0", "ingot"}
			}
		}
		var out strings.Builder
		for _, s := range names {
			out.WriteString("id-" + s + "\n")
		}
		return systest.OK(out.String())
	}
	return sys.Result{}
}

func (c *pc) check(t *testing.T, description string, ok bool) {
	t.Helper()
	if !ok {
		t.Errorf("%s\nevents: %q\noutput:\n%s", description, c.events, c.Output.String())
	}
}

func (c *pc) lines(pattern string) []int {
	re := regexp.MustCompile("^(?:" + pattern + ")$")
	var out []int
	for i, e := range c.events {
		if re.MatchString(e) {
			out = append(out, i)
		}
	}
	return out
}

func (c *pc) called(pattern string) bool { return len(c.lines(pattern)) > 0 }

// before: the first call is recorded before the second.
func (c *pc) before(first, second string) bool {
	a, b := c.lines(first), c.lines(second)
	return len(a) > 0 && len(b) > 0 && a[0] < b[0]
}

// againAfter: the second call is recorded again after the first.
func (c *pc) againAfter(first, second string) bool {
	a, b := c.lines(first), c.lines(second)
	return len(a) > 0 && len(b) > 0 && a[0] < b[len(b)-1]
}

// lastBefore: the last first call is recorded before the last second.
func (c *pc) lastBefore(first, second string) bool {
	a, b := c.lines(first), c.lines(second)
	return len(a) > 0 && len(b) > 0 && a[len(a)-1] < b[len(b)-1]
}

func (c *pc) said(s string) bool { return strings.Contains(c.Output.String(), s) }

func TestOnlyAlloysConfigFileChanged(t *testing.T) {
	t.Parallel()
	c := deploy(t, "alloy", true, false, false)
	c.check(t, "reloads Alloy", c.called("reload alloy"))
	c.check(t, "takes no gate", !c.called("gate .*"))
	c.check(t, "stops no app", !c.called("stop apps"))
	c.check(t, "recreates nothing", !c.called("up -d --force-recreate.*"))
	c.check(t, "records Alloy's hash", c.recorded("platform-alloy"))
	c.check(t, "records Alloy's definition", c.recorded("platform-alloy-definition"))
	c.check(t, "stamps success", c.Exists(stateDir+"/deploys/platform"))
	c.check(t, "syncs the Postgres base backups after it stamps", c.before("stamp platform", "sync postgres backups"))
	c.check(t, "succeeds", c.status == 0)
}

func TestAlloysDefinitionChanged(t *testing.T) {
	t.Parallel()
	c := deploy(t, "alloy", false, false, false)
	c.check(t, "does not reload Alloy", !c.called("reload alloy"))
	c.check(t, "takes the gate", c.called("gate piri-0"))
	c.check(t, "stops the apps", c.called("stop apps"))
	c.check(t, "recreates Alloy", c.called("up -d --force-recreate alloy"))
	c.check(t, "starts the apps again", c.called("start apps"))
	c.check(t, "records Alloy's hash", c.recorded("platform-alloy"))
	c.check(t, "succeeds", c.status == 0)
}

func TestAlloyRefusesItsNewConfigPostgresAlsoChanged(t *testing.T) {
	t.Parallel()
	c := deploy(t, "alloy postgres", true, true, false)
	c.check(t, "tries the reload", c.called("reload alloy"))
	c.check(t, "does not recreate Alloy", !c.called("up -d --force-recreate.*alloy.*"))
	c.check(t, "still recreates Postgres", c.called("up -d --force-recreate postgres"))
	c.check(t, "records Postgres's hash", c.recorded("platform-postgres"))
	c.check(t, "renders WAL-G's config before it recreates Postgres", c.before("refresh walg config", "up -d --force-recreate postgres"))
	c.check(t, "does not record Alloy's hash", !c.recorded("platform-alloy") && c.Read(stateDir+"/platform-alloy.sha256") == "stale\n")
	c.check(t, "does not record Alloy's definition", c.inode(stateDir+"/platform-alloy-definition.sha256") == c.inodes["platform-alloy-definition"])
	c.check(t, "stamps no success", !c.Exists(stateDir+"/deploys/platform"))
	c.check(t, "fails", c.status != 0)
	c.check(t, "passes on Alloy's error", c.said(`unrecognized block name "bogus"`))
}

func TestTheMoveToPostgreSQL18WaitsForAnAppReset(t *testing.T) {
	t.Parallel()
	c := deploy(t, "postgres", false, false, true)
	c.check(t, "asks whether Postgres may move", c.called("postgres 18 check"))
	c.check(t, "reads no secret and creates no directory",
		!c.called("create volume dirs") && !c.Exists(node.SecretsDir+"/openbao.env"))
	c.check(t, "pulls nothing", !c.called("pull .*"))
	c.check(t, "starts nothing", !c.called("up .*"))
	c.check(t, "takes no gate", !c.called("gate .*"))
	c.check(t, "stops no app", !c.called("stop apps"))
	c.check(t, "records no hash", !c.recordedAny())
	c.check(t, "stamps no success", !c.Exists(stateDir+"/deploys/platform"))
	c.check(t, "fails", c.status != 0)
	c.check(t, "says why", c.said("which holds\n       none of the apps' data"))
	// lib.test.sh: "asks before anything it starts or stops", which compared
	// the lines of require_reset_for_postgres_18 and create_volume_dirs.
	c.check(t, "asks before anything it starts or stops", c.lines("postgres 18 check")[0] == 0)
}

func TestPostgresChangedTheMoveAllowed(t *testing.T) {
	t.Parallel()
	c := deploy(t, "postgres", false, false, false)
	c.check(t, "asks whether Postgres may move", c.called("postgres 18 check"))
	c.check(t, "recreates Postgres behind the gate", c.called("gate piri-0"))
	c.check(t, "recreates Postgres", c.called("up -d --force-recreate postgres"))
	c.check(t, "renders WAL-G's config again once the apps are back", c.againAfter("start apps", "refresh walg config"))
	c.check(t, "renders it before it syncs the base backups, which read it", c.lastBefore("refresh walg config", "sync postgres backups"))
	c.check(t, "succeeds", c.status == 0)
	// lib.test.sh's order check, on an allowed move too.
	c.check(t, "asks before anything it starts or stops", c.before("postgres 18 check", "create volume dirs"))
}
