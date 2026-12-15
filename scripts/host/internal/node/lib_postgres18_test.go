package node

import (
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// laPG18 is a postgres_18_case's fixture: what the docker stub answers.
type laPG18 struct {
	compose    string // "" for a compose.yml that cannot be read
	mounts     string // Postgres's bind sources, "-" for no such container
	dockerDown bool
}

// laPostgres18Case is postgres_18_case <description> <node>: two Piris,
// Ingot and rag-embed, bound as staging's apps compose.yml binds them, under
// /case. Every app directory starts out empty, as reset-apps.sh leaves it,
// and Postgres 18's has no cluster.
func laPostgres18Case(t *testing.T, node string) (*Node, *systest.Env, *laPG18) {
	n, e := laNew(t)
	n.Name = node
	n.NodeDir = "/case/node"
	n.Postgres18Dir = "/case/postgresql"
	for _, d := range []string{"/case/data/piri-0", "/case/data/piri-1", "/case/data/rag-embed", "/case/ingot", n.Postgres18Dir} {
		e.Mkdir(d)
	}
	f := &laPG18{mounts: "-", compose: `{"services": {
  "piri-0": {"volumes": [
    {"type": "bind", "source": "/run/fil-one/secrets/piri-0.pem", "target": "/keys/piri.pem"},
    {"type": "bind", "source": "/case/data/piri-0", "target": "/data/piri"}]},
  "piri-1": {"volumes": [{"type": "bind", "source": "/case/data/piri-1", "target": "/data/piri"}]},
  "ingot": {"volumes": [
    {"type": "bind", "source": "/run/fil-one/secrets/ingot.pem", "target": "/keys/ingot.pem"},
    {"type": "bind", "source": "/case/ingot", "target": "/data"}]},
  "rag-embed": {"volumes": [{"type": "bind", "source": "/case/data/rag-embed", "target": "/data"}]}
}}
`}
	e.Run.OnFunc(func(c sys.Cmd) sys.Result {
		switch c.Argv[1] {
		case "inspect":
			if c.Argv[len(c.Argv)-1] != "filone-platform-postgres-1" {
				return laFail(1, "")
			}
			if f.dockerDown {
				return laFail(1, "Cannot connect to the Docker daemon at unix:///var/run/docker.sock\n")
			}
			if f.mounts == "-" {
				return laFail(1, "Error: No such container: filone-platform-postgres-1\n")
			}
			if c.Argv[2] == "-f" {
				return laOK(f.mounts)
			}
			return laOK("")
		case "compose":
			if f.compose == "" {
				return laFail(1, "cat: compose.json: No such file or directory\n")
			}
			return laOK(f.compose)
		}
		return laFail(2, "")
	}, "docker")
	return n, e, f
}

func laWithCluster(n *Node, e *systest.Env) {
	e.Write(n.Postgres18Dir+"/18/docker/PG_VERSION", "18\n")
}

func TestRequireResetForPostgres18(t *testing.T) {
	t.Parallel()
	const staging = "staging/eu-central-3"
	said := func(e *systest.Env, s string) bool { return strings.Contains(e.Err.String(), s) }

	t.Run("staging's compose.yml", func(t *testing.T) {
		t.Parallel()
		compose := strings.Split(laReadRepo(t, "nodes/staging/eu-central-3/platform/compose.yml"), "\n")
		binds := false
		for i, l := range compose {
			if l == "        source: "+DefaultPostgres18Dir && i+1 < len(compose) && compose[i+1] == "        target: /var/lib/postgresql" {
				binds = true
			}
		}
		if !binds {
			t.Errorf("binds Postgres from the directory the guard watches")
		}
	})

	t.Run("require_reset_for_postgres_18, staging, apps reset", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laPostgres18Case(t, staging)
		e.Mkdir("/case/ingot/lost+found")
		e.Check(laRun(n.RequireResetForPostgres18) == 0, "passes")
		e.Check(laCalled(e, "^docker compose --project-directory /case/node/apps "), "reads the apps' compose.yml")
	})
	t.Run("require_reset_for_postgres_18, staging, a Piri still holds data", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laPostgres18Case(t, staging)
		e.Write("/case/data/piri-1/piri-config.toml", "")
		e.Check(laRun(n.RequireResetForPostgres18) != 0, "refuses")
		e.Check(said(e, "/case/data/piri-1"), "names that Piri's directory")
		e.Check(!said(e, "/case/data/piri-0"), "names no empty one")
		e.Check(said(e, "Nothing was changed"), "says nothing was changed")
		e.Check(said(e, "Move staging's Postgres to PostgreSQL 18"), "points at the runbook")
	})
	t.Run("require_reset_for_postgres_18, staging, Ingot still holds data", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laPostgres18Case(t, staging)
		e.Mkdir("/case/ingot/segments")
		e.Check(laRun(n.RequireResetForPostgres18) != 0, "refuses")
		e.Check(said(e, "/case/ingot"), "names Ingot's directory")
	})
	t.Run("require_reset_for_postgres_18, staging, a cluster directory with an empty PG_VERSION", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laPostgres18Case(t, staging)
		e.Write(n.Postgres18Dir+"/18/docker/PG_VERSION", "")
		e.Write("/case/ingot/catalog.db", "")
		e.Check(laRun(n.RequireResetForPostgres18) != 0, "refuses, as for no cluster")
	})
	t.Run("require_reset_for_postgres_18, staging, only rag-embed holds data", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laPostgres18Case(t, staging)
		e.Write("/case/data/rag-embed/model.safetensors", "")
		e.Check(laRun(n.RequireResetForPostgres18) == 0, "passes, since it is not an app with state in Postgres")
	})
	t.Run("require_reset_for_postgres_18, staging, a Piri's directory is missing", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laPostgres18Case(t, staging)
		_ = e.Files.RemoveAll("/case/data/piri-1")
		e.Check(laRun(n.RequireResetForPostgres18) != 0, "refuses, since it cannot tell")
		e.Check(said(e, "/case/data/piri-1 (missing)"), "names it as missing")
	})
	t.Run("require_reset_for_postgres_18, staging, the apps' compose.yml unreadable", func(t *testing.T) {
		t.Parallel()
		n, e, f := laPostgres18Case(t, staging)
		f.compose = ""
		e.Check(laRun(n.RequireResetForPostgres18) != 0, "refuses")
		e.Check(said(e, "could not read nodes/staging/eu-central-3/apps/compose.yml"), "says it could not read it")
	})
	t.Run("require_reset_for_postgres_18, staging, a compose.yml with no app data directory", func(t *testing.T) {
		t.Parallel()
		n, e, f := laPostgres18Case(t, staging)
		f.compose = `{"services": {"rag-embed": {}}}` + "\n"
		e.Check(laRun(n.RequireResetForPostgres18) != 0, "refuses")
		e.Check(said(e, "names no app data directory"), "says so")
	})
	t.Run("require_reset_for_postgres_18, staging, after the move", func(t *testing.T) {
		t.Parallel()
		n, e, f := laPostgres18Case(t, staging)
		laWithCluster(n, e)
		f.mounts = n.Postgres18Dir + "\n"
		e.Write("/case/data/piri-0/piri-config.toml", "")
		e.Write("/case/ingot/catalog.db", "")
		e.Check(laRun(n.RequireResetForPostgres18) == 0, "passes")
		e.Check(!laCalled(e, "^docker compose "), "does not read the apps' compose.yml")
	})
	t.Run("require_reset_for_postgres_18, staging, after the move, Postgres's container removed", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laPostgres18Case(t, staging)
		laWithCluster(n, e)
		e.Write("/case/data/piri-0/piri-config.toml", "")
		e.Check(laRun(n.RequireResetForPostgres18) == 0, "passes")
	})
	t.Run("require_reset_for_postgres_18, staging, a rollback left the new cluster behind", func(t *testing.T) {
		t.Parallel()
		n, e, f := laPostgres18Case(t, staging)
		laWithCluster(n, e)
		f.mounts = "/var/lib/fil-one/postgres\n"
		e.Write("/case/data/piri-0/piri-config.toml", "")
		e.Check(laRun(n.RequireResetForPostgres18) != 0, "refuses while the Alpine cluster runs")
		e.Check(said(e, "/case/data/piri-0"), "names that Piri's directory")
	})
	t.Run("require_reset_for_postgres_18, staging, a rollback left the new cluster behind, apps reset", func(t *testing.T) {
		t.Parallel()
		n, e, f := laPostgres18Case(t, staging)
		laWithCluster(n, e)
		f.mounts = "/var/lib/fil-one/postgres\n"
		e.Check(laRun(n.RequireResetForPostgres18) == 0, "passes")
	})
	t.Run("require_reset_for_postgres_18, staging, after the move, Docker not answering", func(t *testing.T) {
		t.Parallel()
		n, e, f := laPostgres18Case(t, staging)
		laWithCluster(n, e)
		f.dockerDown = true
		e.Check(laRun(n.RequireResetForPostgres18) != 0, "refuses")
		e.Check(said(e, "could not ask Docker whether filone-platform-postgres-1 exists"), "says Docker did not answer")
	})
	t.Run("require_reset_for_postgres_18, prod/us-east-2", func(t *testing.T) {
		t.Parallel()
		n, e, _ := laPostgres18Case(t, "prod/us-east-2")
		e.Write("/case/data/piri-0/piri-config.toml", "")
		e.Write("/case/ingot/catalog.db", "")
		e.Check(laRun(n.RequireResetForPostgres18) == 0, "passes")
		e.Check(!laCalled(e, "^docker "), "reads nothing")
	})
}
