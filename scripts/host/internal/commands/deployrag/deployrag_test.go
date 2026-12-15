package deployrag

// deploy-rag.sh had no test of its own. These cover a node without Bucket
// Intelligence, a first deploy, a deploy with nothing to apply, an engine that
// went unhealthy since its last deploy, and the failures that leave the retry
// marker for the next reconcile pass.

import (
	"regexp"
	"strings"
	"sync"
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
	retry    = stateDir + "/rag-retry"
	envFile  = node.SecretsDir + "/rag-engine.env"
)

type rag struct {
	*systest.Env
	mu     sync.Mutex
	ups    []string
	status int

	noEngine, sealed bool
	// containers is each service's container state as docker inspect gives
	// it, "running healthy" say; a service missing has no container.
	containers map[string]string
	// broken services never turn healthy.
	broken map[string]bool
}

func newCase(t *testing.T) *rag {
	t.Helper()
	c := &rag{Env: systest.New(t), containers: map[string]string{}, broken: map[string]bool{}}
	for _, d := range []string{"/run/fil-one", "/mnt/fil-one/control"} {
		c.Mkdir(d)
	}
	c.Write("/etc/fil-one/node.conf", "FILONE_NODE="+nodeName+"\nFILONE_CHECKOUT="+checkout+"\n")
	c.Write("/etc/fil-one/bao-token", "host-token\n")
	c.Write(nodeDir+"/node.env", "FILONE_NODE="+nodeName+"\nSTAGE=test\nREGION_LABEL=test-1\nFILONE_TAKES_BACKUPS=false\n")
	c.Write(nodeDir+"/apps/templates/rag-engine.env.tpl", "RAG_ENGINE_TOKEN=${RAG_ENGINE_TOKEN}\nANTHROPIC_API_KEY=${RAG_ANTHROPIC_API_KEY}\n")
	c.WriteMode(node.SecretsDir+"/apps.env", "X=1\n", 0o400)
	c.Run.Handle(func(cmd sys.Cmd) (sys.Result, bool) { return c.answer(cmd), true })
	return c
}

// deployed is a node whose last deploy recorded both services as they are
// now, with the engine's env file rendered and both containers healthy.
func (c *rag) deployed() {
	c.WriteMode(envFile, "RAG_ENGINE_TOKEN=token-value\nANTHROPIC_API_KEY=key-value\n", 0o400)
	n := node.New(c.Host)
	n.NodeDir = nodeDir
	for _, s := range []string{"rag-embed", "rag-engine"} {
		c.containers[s] = "running healthy"
		c.Write(stateDir+"/apps-"+s+".sha256", n.ComposeConfigHash(n.ComposeApps, s, "")+"\n")
	}
	c.Run.Reset()
}

func (c *rag) run() {
	c.ups = nil
	c.Output.Reset()
	c.status = c.Main(func() { Main(c.Host, nil) })
}

var composeArgs = regexp.MustCompile(`^docker compose .* --env-file \S+ (.*)$`)

func (c *rag) answer(cmd sys.Cmd) sys.Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	line := strings.Join(cmd.Argv, " ")
	switch {
	case cmd.Argv[0] == "systemctl":
		return sys.Result{Code: 1}
	case line == "docker compose --project-directory "+nodeDir+"/apps -p filone-apps config --no-interpolate --services":
		if c.noEngine {
			return systest.OK("ingot\npiri-0\n")
		}
		return systest.OK("ingot\npiri-0\nrag-embed\nrag-engine\n")
	case strings.HasPrefix(line, "docker exec -i -e BAO_ADDR="):
		if c.sealed {
			return sys.Result{Code: 2}
		}
		switch {
		case strings.HasSuffix(line, " -field=engine_token rag-engine"):
			return systest.OK("token-value")
		case strings.HasSuffix(line, " -field=anthropic_api_key rag-engine"):
			return systest.OK("key-value")
		}
		return sys.Result{}
	case strings.HasPrefix(line, "docker inspect --type container -f "):
		return systest.OK(c.containers[strings.TrimPrefix(cmd.Argv[len(cmd.Argv)-1], "id-")] + "\n")
	case strings.HasPrefix(line, "docker inspect -f {{.Image}} "):
		return systest.OK("sha256:new\n")
	case strings.HasPrefix(line, "docker image inspect -f {{.Id}} "):
		return systest.OK("sha256:new\n")
	case strings.HasPrefix(line, "docker inspect -f {{.Name}}|"):
		var out strings.Builder
		for _, id := range cmd.Argv[4:] {
			s := strings.TrimPrefix(id, "id-")
			health := "healthy"
			if c.broken[s] {
				health = "unhealthy"
			}
			out.WriteString("/filone-" + s + "|running|" + health + "|0|0|2020-01-01T00:00:00Z\n")
		}
		return systest.OK(out.String())
	}
	m := composeArgs.FindStringSubmatch(line)
	if m == nil {
		return sys.Result{}
	}
	args := strings.Fields(m[1])
	switch args[0] {
	case "up":
		c.ups = append(c.ups, m[1])
		// A recreated or started container is running, and healthy unless
		// broken.
		c.containers[args[len(args)-1]] = "running healthy"
	case "config":
		return systest.OK(`{"name": "filone-apps", "services": {"rag-embed": {"image": "e@sha256:1"}, "rag-engine": {"image": "r@sha256:1"}}}` + "\n")
	case "ps":
		if _, ok := c.containers[args[2]]; !ok {
			return sys.Result{}
		}
		return systest.OK("id-" + args[2] + "\n")
	}
	return sys.Result{}
}

func (c *rag) check(t *testing.T, description string, ok bool) {
	t.Helper()
	if !ok {
		t.Errorf("%s\nups: %q\noutput:\n%s", description, c.ups, c.Output.String())
	}
}

func (c *rag) said(s string) bool { return strings.Contains(c.Output.String(), s) }

func (c *rag) upped(want ...string) bool {
	if len(c.ups) != len(want) {
		return false
	}
	for i := range want {
		if c.ups[i] != want[i] {
			return false
		}
	}
	return true
}

const warning = "WARNING: Bucket Intelligence (rag-embed, rag-engine) is not deployed and healthy.\n" +
	"         Piri and Ingot are not affected; the next reconcile pass retries it.\n"

func TestANodeWithoutBucketIntelligence(t *testing.T) {
	t.Parallel()
	c := newCase(t)
	c.noEngine = true
	c.Write(retry, "")
	c.run()
	c.check(t, "exits zero", c.status == 0)
	c.check(t, "says nothing", c.Output.String() == "")
	c.check(t, "removes a retry marker left over", !c.Exists(retry))
	c.check(t, "asks OpenBao for nothing", !c.Run.RanPrefix("docker exec"))
}

func TestAFirstDeploy(t *testing.T) {
	t.Parallel()
	c := newCase(t)
	c.Write(stateDir+"/apps-rag-engine.sha256", "old\n")
	c.run()
	c.check(t, "exits zero", c.status == 0)
	c.check(t, "renders the engine's secrets", c.Read(envFile) == "RAG_ENGINE_TOKEN=token-value\nANTHROPIC_API_KEY=key-value\n" && c.Mode(envFile) == 0o400)
	c.check(t, "keeps them out of the environment it passes on", !c.Host.Env.IsSet("RAG_ENGINE_TOKEN") && !c.Host.Env.IsSet("RAG_ANTHROPIC_API_KEY"))
	c.check(t, "creates both, embedding model first",
		c.upped("up -d --force-recreate --no-deps rag-embed", "up -d --force-recreate --no-deps rag-engine"))
	c.check(t, "records both", c.Read(stateDir+"/apps-rag-embed.sha256") != "" && c.Read(stateDir+"/apps-rag-engine.sha256") != "old\n")
	c.check(t, "removes the retry marker", !c.Exists(retry))
	c.check(t, "says so", c.said("=== deploy Bucket Intelligence (testnode) ===\n") && c.said("=== Bucket Intelligence deploy complete ===\n"))
}

func TestNothingToApply(t *testing.T) {
	t.Parallel()
	c := newCase(t)
	c.deployed()
	c.run()
	c.check(t, "exits zero", c.status == 0)
	c.check(t, "starts both as they are",
		c.upped("up -d --no-recreate --no-deps rag-embed", "up -d --no-recreate --no-deps rag-engine"))
	c.check(t, "says nothing changed", c.said("  rag-embed: nothing changed\n") && c.said("  rag-engine: nothing changed\n"))
}

func TestARenderedChangeForgetsTheEnginesHash(t *testing.T) {
	t.Parallel()
	c := newCase(t)
	c.deployed()
	c.WriteMode(envFile, "RAG_ENGINE_TOKEN=old\n", 0o400)
	c.broken["rag-engine"] = true
	c.run()
	c.check(t, "exits non-zero", c.status != 0)
	c.check(t, "recreates the engine", c.upped("up -d --no-recreate --no-deps rag-embed", "up -d --force-recreate --no-deps rag-engine"))
	c.check(t, "leaves its hash unrecorded, so the next pass recreates it again", !c.Exists(stateDir+"/apps-rag-engine.sha256"))
	c.check(t, "keeps the retry marker", c.Exists(retry))
	c.check(t, "warns", c.said(warning))
}

func TestAnEngineUnhealthySinceItsLastDeploy(t *testing.T) {
	t.Parallel()
	c := newCase(t)
	c.deployed()
	c.containers["rag-engine"] = "running unhealthy"
	c.run()
	c.check(t, "exits zero", c.status == 0)
	c.check(t, "says why it recreates it", c.said("  rag-engine: nothing changed, but it is running and unhealthy; recreating it\n"))
	c.check(t, "recreates the engine alone",
		c.upped("up -d --no-recreate --no-deps rag-embed", "up -d --force-recreate --no-deps rag-engine"))
}

func TestAnEmbeddingModelThatNeverTurnsHealthy(t *testing.T) {
	t.Parallel()
	c := newCase(t)
	c.broken["rag-embed"] = true
	c.run()
	c.check(t, "exits non-zero", c.status != 0)
	c.check(t, "neither starts nor recreates the engine", c.upped("up -d --force-recreate --no-deps rag-embed"))
	c.check(t, "records neither", !c.Exists(stateDir+"/apps-rag-embed.sha256") && !c.Exists(stateDir+"/apps-rag-engine.sha256"))
	c.check(t, "leaves the retry marker", c.Exists(retry))
	c.check(t, "warns last", strings.HasSuffix(c.Output.String(), warning))
}

func TestOpenBaoSealed(t *testing.T) {
	t.Parallel()
	c := newCase(t)
	c.sealed = true
	c.run()
	c.check(t, "exits non-zero", c.status != 0)
	c.check(t, "says why", c.said("ERROR: OpenBao is sealed; run deploy-platform.sh first\n"+warning))
	c.check(t, "leaves the retry marker", c.Exists(retry))
	c.check(t, "starts nothing", len(c.ups) == 0)
}

func TestAppsEnvMissing(t *testing.T) {
	t.Parallel()
	c := newCase(t)
	if err := c.Files.Remove(node.SecretsDir + "/apps.env"); err != nil {
		t.Fatal(err)
	}
	c.run()
	c.check(t, "exits non-zero", c.status != 0)
	c.check(t, "says why", c.said("ERROR: /run/fil-one/secrets/apps.env is missing; run deploy-apps.sh\n"))
	c.check(t, "leaves the retry marker", c.Exists(retry))
}

func TestComposeUnreadable(t *testing.T) {
	t.Parallel()
	c := newCase(t)
	c.Run.On(systest.Fail(15, "yaml: line 3: bad indentation\n"), "docker", "compose", "--project-directory", nodeDir+"/apps", "-p", "filone-apps",
		"config", "--no-interpolate", "--services")
	c.Write(retry, "")
	c.run()
	c.check(t, "exits non-zero", c.status == 1)
	c.check(t, "says why", c.said("yaml: line 3: bad indentation\nERROR: could not read the services in nodes/testnode/apps/compose.yml\n"))
	c.check(t, "warns of nothing more", !c.said("WARNING"))
	c.check(t, "leaves the retry marker", c.Exists(retry))
}
