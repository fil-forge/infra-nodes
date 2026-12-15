package node

// The port of scripts/host/tests/add-piri.test.sh and alloy-reload.test.sh:
// the lib.sh helpers that let a Piri join a running node without a platform
// restart, and that reload the platform Alloy's config without one.

import (
	"strings"
	"sync"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// laPlatform is what the docker stub of add-piri.test.sh and
// alloy-reload.test.sh answers from, and what it recorded.
type laPlatform struct {
	mu                         sync.Mutex
	config                     string // the platform project's resolved definition
	container, running         string // `compose ps -aq` and `compose ps -q`
	runningImage, desiredImage string
	containerConfig            string // what `docker exec <c> cat` prints
	reloadResponse             string
	reloadStatus               int
	execStdin, execPassword    string
	execRan                    bool
}

func (p *laPlatform) set(fn func(p *laPlatform)) { p.mu.Lock(); fn(p); p.mu.Unlock() }

// laPlatformCase is new_case: a node directory and state directory, and a
// docker that answers from a laPlatform.
func laPlatformCase(t *testing.T) (*Node, *systest.Env, *laPlatform) {
	n, e := laNew(t)
	p := &laPlatform{container: "any-container\n", running: "any-container\n",
		runningImage: "any-image-id\n", desiredImage: "any-image-id\n", reloadStatus: 0,
		reloadResponse: "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\nconfig reloaded\n"}
	e.Run.OnFunc(func(c sys.Cmd) sys.Result {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch c.Argv[1] {
		case "compose":
			sub := laComposeSub(c.Argv)
			switch sub[0] {
			case "config":
				return laOK(p.config)
			case "ps":
				// `ps -aq` lists a stopped container too; `ps -q` only a
				// running one.
				if sub[1] == "-aq" {
					return laOK(p.container)
				}
				return laOK(p.running)
			}
		case "ps":
			return laOK(p.container)
		case "inspect":
			return laOK(p.runningImage)
		case "image":
			return laOK(p.desiredImage)
		case "exec":
			switch {
			case c.Argv[3] == "cat":
				return laOK(p.containerConfig)
			case c.Argv[3] == "timeout":
				return sys.Result{Stdout: []byte(p.reloadResponse), Code: p.reloadStatus}
			}
			p.execRan = true
			p.execStdin = string(c.Stdin)
			for _, kv := range c.Env {
				if v, ok := strings.CutPrefix(kv, "PGPASSWORD="); ok {
					p.execPassword = v
				}
			}
		}
		return laOK("")
	}, "docker")
	return n, e, p
}

// --- add-piri.test.sh --------------------------------------------------------

const laCaddyfile = "/platform/config/caddy/Caddyfile"

// laCaddyCase is add-piri.test.sh's new_case: a Caddyfile in the node
// directory and Caddy's definition.
func laCaddyCase(t *testing.T) (*Node, *systest.Env, *laPlatform) {
	n, e, p := laPlatformCase(t)
	e.Write(n.NodeDir+laCaddyfile, "https://piri-0.any-suffix {\n}\n")
	laWriteCaddyDefinition(n, p, "PIRI_HOSTNAME_SUFFIX=any-suffix")
	return n, e, p
}

// laWriteCaddyDefinition is write_caddy_definition: one caddy service with
// the given environment entry and the Caddyfile bind-mounted from the node
// directory.
func laWriteCaddyDefinition(n *Node, p *laPlatform, env string) {
	p.set(func(p *laPlatform) {
		p.config = `{"services": {"caddy": {
  "image": "caddy@sha256:any",
  "environment": ["` + env + `"],
  "volumes": [{"type": "bind",
               "source": "` + n.Files.Path(n.NodeDir+laCaddyfile) + `",
               "target": "/etc/caddy/Caddyfile"}]
}}}
`
	})
}

// laRecordDefinition is record_caddy_definition and record_alloy_definition:
// the definition hash as the last deploy would have recorded it.
func laRecordDefinition(n *Node, service string) {
	n.ConfigHashRecord("platform-"+service+"-definition", n.ComposeConfigHash(n.ComposePlatform, service, "definition"))
}

func TestEnsureAppDatabase(t *testing.T) {
	t.Parallel()
	t.Run("creates a missing Piri database named after its service", func(t *testing.T) {
		t.Parallel()
		n, e, p := laCaddyCase(t)
		n.Env.Set("POSTGRES_ADMIN_PASSWORD", "any-password")
		n.EnsureAppDatabase("piri-3")
		e.Check(strings.Contains(p.execStdin, `SELECT 'CREATE DATABASE "piri_3" OWNER "piri"' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'piri_3')`), "sends a guarded CREATE for piri_3 owned by piri")
		e.Check(p.execPassword == "any-password", "passes the admin password through the environment")
		e.Check(!strings.Contains(strings.Join(e.Run.Lines(), "\n"), "any-password"), "never puts the admin password on the command line")
	})
	t.Run("creates Ingot's database owned by the ingot role", func(t *testing.T) {
		t.Parallel()
		n, e, p := laCaddyCase(t)
		n.Env.Set("POSTGRES_ADMIN_PASSWORD", "any-password")
		n.EnsureAppDatabase("ingot")
		e.Check(strings.Contains(p.execStdin, `SELECT 'CREATE DATABASE "ingot" OWNER "ingot"' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'ingot')`), "sends a guarded CREATE for ingot owned by ingot")
	})
	// No platform.env or openbao.env exist here, as on a node after a
	// reboot, where reconcile runs the apps deploy without a platform deploy
	// first.
	t.Run("creates the database when the platform's env files are gone", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laCaddyCase(t)
		n.Env.Set("POSTGRES_ADMIN_PASSWORD", "any-password")
		n.EnsureAppDatabase("piri-0")
		lines := strings.Join(e.Run.Lines(), "\n")
		e.Check(strings.Contains(lines, "docker ps -q --filter label=com.docker.compose.project=filone-platform --filter label=com.docker.compose.service=postgres"), "finds Postgres by its compose labels")
		e.Check(strings.Contains(lines, "docker exec -i -e PGPASSWORD any-container psql"), "sends the CREATE to that container")
	})
	t.Run("refuses a service name that is not an app", func(t *testing.T) {
		t.Parallel()
		n, e, p := laCaddyCase(t)
		n.Env.Set("POSTGRES_ADMIN_PASSWORD", "any-password")
		// A quote and a semicolon would reach the SQL unescaped.
		e.Check(laRun(func() { n.EnsureAppDatabase("piri-3'; DROP DATABASE ingot; --") }) != 0, "fails")
		e.Check(!p.execRan, "runs nothing in Postgres")
	})
}

func TestCaddyOnlyCaddyfileChanged(t *testing.T) {
	t.Parallel()
	t.Run("reloads when only the Caddyfile changed", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laCaddyCase(t)
		laRecordDefinition(n, "caddy")
		e.Write(n.NodeDir+laCaddyfile, "https://piri-0.any-suffix {\n}\nhttps://piri-3.any-suffix {\n}\n")
		e.Check(n.CaddyOnlyCaddyfileChanged(), "reports a Caddyfile-only change")
	})
	t.Run("recreates when Caddy's environment changed", func(t *testing.T) {
		t.Parallel()
		n, e, p := laCaddyCase(t)
		laRecordDefinition(n, "caddy")
		laWriteCaddyDefinition(n, p, "PIRI_HOSTNAME_SUFFIX=other-suffix")
		e.Check(!n.CaddyOnlyCaddyfileChanged(), "does not report a Caddyfile-only change")
	})
	t.Run("recreates when Caddy's image changed", func(t *testing.T) {
		t.Parallel()
		n, e, p := laCaddyCase(t)
		laRecordDefinition(n, "caddy")
		p.set(func(p *laPlatform) { p.desiredImage = "other-image-id\n" })
		e.Check(!n.CaddyOnlyCaddyfileChanged(), "does not report a Caddyfile-only change")
	})
	// The container exists but is stopped, so there is no Caddy to reload
	// into.
	t.Run("recreates when Caddy is stopped", func(t *testing.T) {
		t.Parallel()
		n, e, p := laCaddyCase(t)
		laRecordDefinition(n, "caddy")
		e.Write(n.NodeDir+laCaddyfile, "https://piri-0.any-suffix {\n}\nhttps://piri-3.any-suffix {\n}\n")
		p.set(func(p *laPlatform) { p.running = "" })
		e.Check(!n.CaddyOnlyCaddyfileChanged(), "does not report a Caddyfile-only change")
	})
	t.Run("recreates when no Caddy definition was recorded", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laCaddyCase(t)
		e.Check(!n.CaddyOnlyCaddyfileChanged(), "does not report a Caddyfile-only change")
	})
}

func TestReloadCaddy(t *testing.T) {
	t.Parallel()
	t.Run("reloads the checkout's Caddyfile into the running Caddy", func(t *testing.T) {
		t.Parallel()
		n, e, p := laCaddyCase(t)
		e.Write(n.NodeDir+laCaddyfile, "https://piri-3.any-suffix {\n}\n")
		n.ReloadCaddy()
		e.Check(p.execStdin == e.Read(n.NodeDir+laCaddyfile), "sends the checkout's Caddyfile on stdin")
		e.Check(e.Run.Ran("docker exec -i any-container sh -c cat >/tmp/Caddyfile && caddy reload --config /tmp/Caddyfile --adapter caddyfile"), "runs caddy reload in the Caddy container")
	})
}

// --- alloy-reload.test.sh ----------------------------------------------------

// laAlloyCase is alloy-reload.test.sh's new_case: the checkout's Alloy
// config, which the container sees too, and Alloy's definition.
func laAlloyCase(t *testing.T) (*Node, *systest.Env, *laPlatform) {
	n, e, p := laPlatformCase(t)
	e.Write(n.NodeDir+"/"+AlloyConfigPath, "logging { level = \"info\" }\n")
	p.containerConfig = "logging { level = \"info\" }\n"
	laWriteAlloyDefinition(n, p, "FILONE_NODE=any-node")
	return n, e, p
}

// laWriteAlloyDefinition is write_alloy_definition: one alloy service with
// the given environment entry and its config directory bind-mounted from the
// node directory, as compose.yml has it.
func laWriteAlloyDefinition(n *Node, p *laPlatform, env string) {
	p.set(func(p *laPlatform) {
		p.config = `{"services": {"alloy": {
  "image": "grafana/alloy@sha256:any",
  "environment": ["` + env + `"],
  "volumes": [{"type": "bind",
               "source": "` + n.Files.Path(n.NodeDir+"/platform/config/alloy") + `",
               "target": "/etc/alloy"}]
}}}
`
	})
}

// laEditConfig is edit_config: edit the checkout's config, and let the
// container see the edit as it does through the directory mount.
func laEditConfig(n *Node, e *systest.Env, p *laPlatform) {
	e.Write(n.NodeDir+"/"+AlloyConfigPath, "logging { level = \"debug\" }\n")
	p.set(func(p *laPlatform) { p.containerConfig = "logging { level = \"debug\" }\n" })
}

func TestAlloyOnlyConfigChanged(t *testing.T) {
	t.Parallel()
	t.Run("reloads when only the config file changed", func(t *testing.T) {
		t.Parallel()
		n, e, p := laAlloyCase(t)
		laRecordDefinition(n, "alloy")
		laEditConfig(n, e, p)
		e.Check(n.AlloyOnlyConfigChanged(), "reports a config-only change")
	})
	t.Run("recreates when Alloy's environment changed", func(t *testing.T) {
		t.Parallel()
		n, e, p := laAlloyCase(t)
		laRecordDefinition(n, "alloy")
		laWriteAlloyDefinition(n, p, "FILONE_NODE=other-node")
		e.Check(!n.AlloyOnlyConfigChanged(), "does not report a config-only change")
	})
	t.Run("recreates when Alloy's image changed", func(t *testing.T) {
		t.Parallel()
		n, e, p := laAlloyCase(t)
		laRecordDefinition(n, "alloy")
		p.set(func(p *laPlatform) { p.desiredImage = "other-image-id\n" })
		e.Check(!n.AlloyOnlyConfigChanged(), "does not report a config-only change")
	})
	// The container exists but is stopped, so there is no Alloy to reload
	// into.
	t.Run("recreates when Alloy is stopped", func(t *testing.T) {
		t.Parallel()
		n, e, p := laAlloyCase(t)
		laRecordDefinition(n, "alloy")
		laEditConfig(n, e, p)
		p.set(func(p *laPlatform) { p.running = "" })
		e.Check(!n.AlloyOnlyConfigChanged(), "does not report a config-only change")
	})
	t.Run("recreates when no Alloy definition was recorded", func(t *testing.T) {
		t.Parallel()
		n, e, p := laAlloyCase(t)
		laEditConfig(n, e, p)
		e.Check(!n.AlloyOnlyConfigChanged(), "does not report a config-only change")
	})
	// A container started from a single-file mount keeps the file it started
	// with, so a reload would load the old config.
	t.Run("recreates when the container sees an older config", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laAlloyCase(t)
		laRecordDefinition(n, "alloy")
		e.Write(n.NodeDir+"/"+AlloyConfigPath, "logging { level = \"debug\" }\n")
		e.Check(!n.AlloyOnlyConfigChanged(), "does not report a config-only change")
	})
}

func TestReloadAlloy(t *testing.T) {
	t.Parallel()
	t.Run("reload accepted", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laAlloyCase(t)
		e.Check(n.ReloadAlloy(), "succeeds")
		e.Check(e.Run.RanPrefix("docker exec any-container timeout 60 bash -c"), "posts to /-/reload inside the Alloy container")
	})
	t.Run("reload refused", func(t *testing.T) {
		t.Parallel()
		n, e, p := laAlloyCase(t)
		p.set(func(p *laPlatform) {
			p.reloadResponse = "HTTP/1.1 400 Bad Request\r\n\r\nloading config: 1:1: unrecognized block name \"bogus\"\n"
		})
		e.Check(!n.ReloadAlloy(), "fails")
		e.Check(strings.Contains(e.Err.String(), `unrecognized block name "bogus"`), "prints Alloy's error")
	})
	t.Run("reload unanswered", func(t *testing.T) {
		t.Parallel()
		n, e, p := laAlloyCase(t)
		p.set(func(p *laPlatform) {
			p.reloadResponse = "bash: connect: Connection refused\n"
			p.reloadStatus = 1
		})
		e.Check(!n.ReloadAlloy(), "fails")
		e.Check(strings.Contains(e.Err.String(), "Connection refused"), "prints why")
	})
	t.Run("reload of a stopped Alloy", func(t *testing.T) {
		t.Parallel()
		n, e, p := laAlloyCase(t)
		p.set(func(p *laPlatform) { p.running = "" })
		e.Check(!n.ReloadAlloy(), "fails")
	})
}

func TestComposeConfigHashMountedDirectory(t *testing.T) {
	t.Parallel()
	t.Run("a file edited in a mounted directory changes the hash", func(t *testing.T) {
		t.Parallel()
		n, e, p := laAlloyCase(t)
		before := n.ComposeConfigHash(n.ComposePlatform, "alloy", "")
		laEditConfig(n, e, p)
		e.Check(n.ComposeConfigHash(n.ComposePlatform, "alloy", "") != before, "changes the full hash")
	})
	t.Run("a file edited in a mounted directory keeps the definition hash", func(t *testing.T) {
		t.Parallel()
		n, e, p := laAlloyCase(t)
		before := n.ComposeConfigHash(n.ComposePlatform, "alloy", "definition")
		laEditConfig(n, e, p)
		e.Check(n.ComposeConfigHash(n.ComposePlatform, "alloy", "definition") == before, "keeps the definition hash")
	})
}
