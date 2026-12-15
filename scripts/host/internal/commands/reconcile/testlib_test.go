package reconcile

// The port of tests/reconcile.test.sh's stubs: a docker that answers bao and
// psql from an in-memory stub state, a systemctl that fails, a git checkout
// of a fake origin, and the deploy commands reconcile starts as children of
// this binary, which record that they ran and succeed unless told to fail.

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const (
	testNode = "testnode"
	checkout = "/opt/fil-one"
	nodeDir  = checkout + "/nodes/" + testNode
	stateDir = "/mnt/fil-one/control/state"
	metrics  = stateDir + "/metrics"
	report   = metrics + "/postgres.prom"
)

// stub is what the bash test kept in files under $STUB_STATE.
type stub struct {
	mu sync.Mutex
	// files is the stub state's marker files: bao-down, fail-deploy-apps,
	// import-container and so on.
	files map[string]bool
	bao   map[string]map[string]string
	// deploys is every deploy command run, as the stubs' deploys file had it.
	deploys []string
	// lockHeld is FILONE_DEPLOY_LOCK_HELD as each deploy saw it.
	lockHeld []string

	replicas   string
	unhealthy  map[string]bool
	psqlAnswer string
	psqlError  string
	psqlStatus int

	// platformDefinition and appsDefinition answer `config --no-interpolate
	// --format json`; containers answers the labelled `docker ps -a` with
	// `<service> <state>` lines per project; appsServices answers
	// `config --no-interpolate --services` for the apps.
	platformDefinition, appsDefinition string
	containers                         map[string]string
	appsServices                       string

	git *fakeGit
}

// fakeGit is the checkout and its origin: a line of commits, each with the
// files it changed.
type fakeGit struct {
	commits []string
	files   map[string][]string
	head    int
	origin  int
}

func sha(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

func newGit() *fakeGit {
	g := &fakeGit{files: map[string][]string{}}
	g.commit("node", "nodes/"+testNode+"/node.env", "nodes/"+testNode+"/apps/compose.yml",
		"nodes/"+testNode+"/platform/compose.yml", "systemd/.keep")
	g.head = 0
	return g
}

// commit adds a commit to the origin.
func (g *fakeGit) commit(message string, files ...string) string {
	id := sha(fmt.Sprintf("%d %s", len(g.commits), message))
	g.commits = append(g.commits, id)
	g.files[id] = files
	g.origin = len(g.commits) - 1
	return id
}

func (g *fakeGit) index(rev string) int {
	for i, c := range g.commits {
		if c == rev {
			return i
		}
	}
	return -1
}

func (s *stub) gitRun(c sys.Cmd) sys.Result {
	g := s.git
	args := c.Argv[3:] // git -C <checkout> ...
	line := strings.Join(args, " ")
	switch {
	case line == "diff --quiet", line == "diff --cached --quiet":
		if s.files["dirty"] {
			return sys.Result{Code: 1}
		}
		return sys.Result{}
	case line == "status --short --untracked-files=no":
		return systest.OK(" M nodes/" + testNode + "/node.env\n")
	case line == "rev-parse HEAD":
		return systest.OK(g.commits[g.head] + "\n")
	case line == "fetch --quiet --tags --force origin":
		if s.files["origin-gone"] {
			return systest.Fail(128, "fatal: '/origin.git' does not appear to be a git repository\n")
		}
		return sys.Result{}
	case strings.HasPrefix(line, "reset --quiet --hard "):
		ref := strings.TrimPrefix(line, "reset --quiet --hard ")
		if ref == "origin/main" {
			g.head = g.origin
			return sys.Result{}
		}
		if i := g.index(ref); i >= 0 {
			g.head = i
			return sys.Result{}
		}
		return systest.Fail(128, "fatal: ambiguous argument '"+ref+"'\n")
	case strings.HasPrefix(line, "diff --name-only "):
		f := strings.Fields(line)
		from, to := g.index(f[2]), g.index(f[3])
		if from < 0 || to < 0 {
			return systest.Fail(128, "fatal: bad object\n")
		}
		var out strings.Builder
		for i := from + 1; i <= to; i++ {
			for _, file := range g.files[g.commits[i]] {
				out.WriteString(file + "\n")
			}
		}
		return systest.OK(out.String())
	case strings.HasPrefix(line, "cat-file -e "):
		if g.index(strings.TrimSuffix(args[2], "^{commit}")) >= 0 {
			return sys.Result{}
		}
		return sys.Result{Code: 128}
	}
	return systest.Fail(1, "unexpected git "+line+"\n")
}

// docker is the bash test's docker stub, case for case.
func (s *stub) docker(c sys.Cmd) sys.Result {
	a := c.Argv[1:]
	last := a[len(a)-1]
	all := " " + strings.Join(a, " ") + " "
	if a[0] == "stop" && s.files["docker-stop-fails"] {
		return sys.Result{Code: 1}
	}
	// docker-no-container makes Docker say no container exists, and
	// docker-not-answering makes it fail as a daemon it cannot reach does.
	// The import service's container exists only with import-container, and
	// its load balancer's only with import-lb-container.
	if a[0] == "inspect" {
		switch {
		case s.files["docker-no-container"]:
			return systest.Fail(1, "Error: No such container: "+last+"\n")
		case s.files["docker-not-answering"]:
			return systest.Fail(1, "Cannot connect to the Docker daemon\n")
		case last == "filone-import-service" && !s.files["import-container"]:
			return systest.Fail(1, "Error: No such container: filone-import-service\n")
		case last == "filone-import-lb" && !s.files["import-lb-container"]:
			return systest.Fail(1, "Error: No such container: filone-import-lb\n")
		}
	}
	// The import service's containers, listed by compose label, are the ids
	// in replicas, and those in unhealthy report unhealthy.
	if a[0] == "ps" && strings.Contains(all, " label=com.docker.compose.service=import-service ") {
		return systest.OK(s.replicas)
	}
	if a[0] == "inspect" && strings.Contains(all, "{{.State.Health.Status}}") {
		if s.unhealthy[last] {
			return systest.OK("running unhealthy\n")
		}
		return systest.OK("running healthy\n")
	}
	if a[0] == "restart" && s.files["docker-restart-fails"] {
		return sys.Result{Code: 1}
	}
	// Every container that exists is running, OpenBao's included, so a pass
	// renews its tokens, unless bao-not-running says OpenBao's is not.
	if a[0] == "inspect" && strings.Contains(all, " -f {{.State.Running}} ") {
		if last == "filone-openbao" && s.files["bao-not-running"] {
			return systest.OK("false\n")
		}
		return systest.OK("true\n")
	}
	if a[0] == "compose" {
		i := strings.Index(all, " config ")
		if i >= 0 && strings.Contains(all[i:], "--format json") {
			switch {
			case strings.Contains(all, " "+nodeDir+"/platform ") && s.platformDefinition != "":
				return systest.OK(s.platformDefinition + "\n")
			case strings.Contains(all, " "+nodeDir+"/apps ") && s.appsDefinition != "":
				return systest.OK(s.appsDefinition + "\n")
			}
			return systest.OK(`{"services": {}}` + "\n")
		}
		if strings.HasSuffix(all, " config --no-interpolate --services ") && strings.Contains(all, " "+nodeDir+"/apps ") {
			return systest.OK(s.appsServices)
		}
	}
	if a[0] == "ps" && strings.Contains(all, " --filter label=com.docker.compose.oneoff=False ") {
		for project, lines := range s.containers {
			if strings.Contains(all, " label=com.docker.compose.project=filone-"+project+" ") {
				return systest.OK(lines)
			}
		}
		return sys.Result{}
	}
	// The platform's Postgres is pg-container while postgres-running is set,
	// and listing it fails while docker-ps-fails is. psql in it prints
	// psqlAnswer, or fails with psqlError's text and psqlStatus when
	// psql-error is set. docker-ps-hangs and docker-exec-hangs make the
	// listing and the exec run past their deadline, which the real runner
	// ends with status 124.
	if a[0] == "ps" && strings.Contains(all, " label=com.docker.compose.service=postgres ") {
		switch {
		case s.files["docker-ps-fails"]:
			return systest.Fail(1, "Cannot connect to the Docker daemon\n")
		case s.files["docker-ps-hangs"]:
			return sys.Result{Code: 124}
		case s.files["postgres-running"]:
			return systest.OK("pg-container\n")
		}
		return sys.Result{}
	}
	if a[0] == "exec" && strings.Contains(all, " pg-container ") {
		if s.files["docker-exec-hangs"] {
			return sys.Result{Code: 124}
		}
		if s.files["psql-error"] {
			return systest.Fail(s.psqlStatus, s.psqlError)
		}
		return systest.OK(s.psqlAnswer)
	}
	if a[0] != "exec" {
		return sys.Result{}
	}
	i := 0
	for i < len(a) && a[i] != "bao" {
		i++
	}
	bao := a[i+1:]
	if s.files["bao-down"] {
		return sys.Result{Code: 2}
	}
	if len(bao) >= 2 && bao[0] == "token" && bao[1] == "renew" {
		return sys.Result{}
	}
	if len(bao) >= 2 && bao[0] == "kv" && bao[1] == "get" {
		field, path := "", ""
		for _, arg := range bao[2:] {
			switch {
			case strings.HasPrefix(arg, "-field="):
				field = strings.TrimPrefix(arg, "-field=")
			case strings.HasPrefix(arg, "-"):
			default:
				path = arg
			}
		}
		fields, ok := s.bao[path]
		if !ok {
			return sys.Result{Code: 2}
		}
		if field == "" {
			return sys.Result{}
		}
		v, ok := fields[field]
		if !ok {
			return sys.Result{Code: 1}
		}
		return systest.OK(v)
	}
	return sys.Result{}
}

// self answers the deploy commands reconcile runs as children of this
// binary: each records that it ran and succeeds unless fail-<name> is set.
// `import-firewall loaded` answers from firewall-loaded. The apps deploy
// fails, as the real one does, when OpenBao holds no hilt proof.
func (s *stub) self(c sys.Cmd) sys.Result {
	name := c.Argv[1]
	held := ""
	for _, kv := range c.Env {
		if v, ok := strings.CutPrefix(kv, "FILONE_DEPLOY_LOCK_HELD="); ok {
			held = v
		}
	}
	s.lockHeld = append(s.lockHeld, held)
	if name == "import-firewall" && len(c.Argv) > 2 && c.Argv[2] == "loaded" {
		s.deploys = append(s.deploys, "import-firewall loaded")
		if s.files["firewall-loaded"] {
			return sys.Result{}
		}
		return sys.Result{Code: 1}
	}
	s.deploys = append(s.deploys, name)
	if s.files["fail-"+name] {
		return sys.Result{Code: 1}
	}
	if name == "deploy-apps" {
		if _, ok := s.bao["ingot"]["hilt_proof"]; !ok {
			return systest.Fail(1, "ERROR: OpenBao has no hilt-to-ingot delegation\n")
		}
	}
	return sys.Result{}
}

// rc is one case: a node on its own root, deployed from a fake origin.
type rc struct {
	*systest.Env
	s      *stub
	base   *sys.Env
	status int
}

func newCase(t *testing.T, replicas string) *rc {
	t.Helper()
	e := systest.New(t)
	s := &stub{
		files:      map[string]bool{},
		bao:        map[string]map[string]string{},
		unhealthy:  map[string]bool{},
		containers: map[string]string{},
		psqlStatus: 2,
		git:        newGit(),
	}
	c := &rc{Env: e, s: s, base: e.Host.Env.Clone()}
	for _, d := range []string{"/etc/systemd/system", "/run/fil-one", "/mnt/fil-one/control", "/mnt/fil-one/data", checkout + "/systemd"} {
		e.Mkdir(d)
	}
	e.Write(nodeDir+"/node.env", "FILONE_NODE="+testNode+"\nSTAGE=test\nREGION_LABEL=test-1\nFILONE_TAKES_BACKUPS=false\nIMPORT_SERVICE_REPLICAS="+replicas+"\n")
	e.Write(nodeDir+"/apps/compose.yml", "services: {}\n")
	e.Write(nodeDir+"/platform/compose.yml", "services: {}\n")
	e.Write(checkout+"/systemd/.keep", "")
	e.Write("/etc/fil-one/node.conf", "FILONE_NODE="+testNode+"\nFILONE_CHECKOUT="+checkout+"\nFILONE_GIT_REF=main\n")
	e.Write("/etc/fil-one/bao-token", "host-token\n")
	// A provisioned node: Ingot has its identity and its region-key token.
	c.baoPut("ingot", "identity_pem", "pem")
	c.baoPut("ingot", "regionkey_token", "token")

	e.Run.Handle(func(cmd sys.Cmd) (sys.Result, bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case cmd.Argv[0] == e.Self:
			return s.self(cmd), true
		case cmd.Argv[0] == "docker":
			return s.docker(cmd), true
		case cmd.Argv[0] == "git":
			return s.gitRun(cmd), true
		case cmd.Argv[0] == "systemctl":
			// Nothing is enabled, so no snapshot is ever requested.
			return sys.Result{Code: 1}, true
		}
		return systest.Fail(127, cmd.Argv[0]+": command not found\n"), true
	})
	return c
}

func (c *rc) baoPut(path, field, value string) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	if c.s.bao[path] == nil {
		c.s.bao[path] = map[string]string{}
	}
	c.s.bao[path][field] = value
}

// touch sets stub state markers.
func (c *rc) touch(names ...string) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	for _, n := range names {
		c.s.files[n] = true
	}
}

func (c *rc) rm(names ...string) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	for _, n := range names {
		delete(c.s.files, n)
	}
}

// run is one pass, as a fresh process: the environment it started with, no
// lock held, and the calls and deploys of this pass alone.
func (c *rc) run() {
	c.s.mu.Lock()
	c.s.deploys = nil
	c.s.lockHeld = nil
	c.s.mu.Unlock()
	c.Output.Reset()
	c.Out.Reset()
	c.Err.Reset()
	c.Host.Env = c.base.Clone()
	c.Host.Locks = &systest.Locks{}
	c.status = c.Main(func() { Main(c.Host, nil) })
}

// resetCalls forgets the calls so far, as `: >"$STUB_STATE/calls"` did.
func (c *rc) resetCalls() { c.Run.Reset() }

// deployedAtHead is a node whose platform and apps are deployed at HEAD since
// boot, so a pass has nothing to deploy unless a retry marker asks for one.
func (c *rc) deployedAtHead() {
	c.baoPut("ingot", "hilt_proof", "proof")
	head := c.s.git.commits[c.s.git.head]
	c.Write(stateDir+"/revisions/platform", head+"\n")
	c.Write(stateDir+"/revisions/apps", head+"\n")
	c.Write("/run/fil-one/apps-deployed", "")
}

func (c *rc) postgresRunning(answer string) {
	c.touch("postgres-running")
	c.s.mu.Lock()
	c.s.psqlAnswer = answer + "\n"
	c.s.mu.Unlock()
}

func (c *rc) check(t *testing.T, description string, ok bool) {
	t.Helper()
	if !ok {
		t.Errorf("%s\noutput:\n%s", description, indent(c.Output.String()))
	}
}

func indent(s string) string {
	var b strings.Builder
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString("       | " + l + "\n")
	}
	return b.String()
}

func (c *rc) succeeded() bool       { return c.status == 0 }
func (c *rc) failed() bool          { return c.status != 0 }
func (c *rc) said(s string) bool    { return strings.Contains(c.Output.String(), s) }
func (c *rc) stamped(p string) bool { return c.Exists(stateDir + "/deploys/" + p) }

func (c *rc) deployed(name string) bool {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	for _, d := range c.s.deploys {
		if d == name {
			return true
		}
	}
	return false
}

func (c *rc) onlyDeployed(name string) bool {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	return len(c.s.deploys) == 1 && c.s.deploys[0] == name
}

func (c *rc) noDeploys() bool {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	return len(c.s.deploys) == 0
}

func (c *rc) stopped(container string) bool { return c.Run.Ran("docker stop " + container) }
func (c *rc) notStopped() bool              { return !c.Run.RanPrefix("docker stop") }
func (c *rc) restarted(id string) bool      { return c.Run.Ran("docker restart " + id) }
func (c *rc) restartedNone() bool           { return !c.Run.RanPrefix("docker restart") }

func (c *rc) reported() bool    { return c.Files.IsFile(report) }
func (c *rc) notReported() bool { return !c.Exists(report) }
func (c *rc) reports(line string) bool {
	for _, l := range strings.Split(c.Read(report), "\n") {
		if l == line {
			return true
		}
	}
	return false
}
func (c *rc) noTempReport() bool {
	m, _ := filepath.Glob(c.Files.Path(metrics) + "/.postgres.*")
	return len(m) == 0
}
func (c *rc) called(fragment string) bool {
	for _, l := range c.Run.Lines() {
		if strings.Contains(l, fragment) {
			return true
		}
	}
	return false
}
