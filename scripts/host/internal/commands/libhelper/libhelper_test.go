package libhelper

import (
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

func run(e *systest.Env, args ...string) int {
	e.Output.Reset()
	e.Out.Reset()
	e.Err.Reset()
	return sys.Main(func() { Main(e.Host, args) })
}

func TestLibHelper(t *testing.T) {
	t.Parallel()
	e := systest.New(t)
	e.Write("/node/apps/versions.env", "IMPORT_LB_IMAGE=haproxy:old\nIMPORT_LB_IMAGE=haproxy:3@sha256:ab\n")
	e.Check(run(e, "apps-pin", "/node", "IMPORT_LB_IMAGE") == 0 && e.Out.String() == "haproxy:3@sha256:ab\n",
		"apps-pin prints the last pin, as sed -n did")
	e.Check(run(e, "apps-pin", "/nowhere", "IMPORT_LB_IMAGE") == 2, "apps-pin fails as sed did on a missing file")

	dsn := "host=ledger.example port=5432 dbname=ledger user=import sslmode=verify-full"
	e.Check(run(e, "ledger-dsn-fields", dsn) == 0 && e.Said("LEDGER_USER=import"), "ledger-dsn-fields prints the user")

	e.Mkdir(node.SecretsDir + "/x")
	e.Write("/t.tpl", "pool=${IMPORT_PGBOUNCER_POOL} clients=${IMPORT_PGBOUNCER_CLIENTS} user=${LEDGER_USER}\n")
	e.Check(run(e, "render-pgbouncer-ini", "the sample", dsn, "2", "/t.tpl", node.SecretsDir+"/x/pgbouncer.ini") == 0,
		"render-pgbouncer-ini succeeds")
	e.Check(e.Read(node.SecretsDir+"/x/pgbouncer.ini") == "pool=90 clients=180 user=import\n", "renders the pool and the fields")
	e.Check(run(e, "render-pgbouncer-ini", "the sample", dsn, "2", "/t.tpl", node.SecretsDir+"/x/pgbouncer.ini") == 0,
		"succeeds again with nothing changed")
	e.Check(run(e, "render-pgbouncer-ini", "the sample", "host=a host=b", "2", "/t.tpl", node.SecretsDir+"/x/y") != 0,
		"refuses a DSN PgBouncer cannot carry")

	e.Check(run(e, "pgbouncer-auth-line", `im"port`, "pw") == 0 && e.Out.String() == `"im""port" "pw"`+"\n",
		"pgbouncer-auth-line doubles quotes and ends the line")
	e.Write("/control/openbao/new.db", "new\n")
	e.Write("/control/drill/openbao/vault.db", "store\n")
	e.Check(run(e, "move-dir-back", "/control/openbao", "/control/drill/openbao", "/control/drill/openbao.restored") == 0,
		"move-dir-back succeeds")
	e.Check(e.Read("/control/openbao/vault.db") == "store\n" && e.Read("/control/drill/openbao.restored/new.db") == "new\n",
		"move-dir-back puts the store back and keeps the one it displaces")
	e.Check(run(e, "move-dir-back", "/control/openbao", "/control/drill/openbao", "/control/drill/openbao.restored") == 1 &&
		e.Err.String() == "ERROR: /control/drill/openbao is not a directory\n", "move-dir-back refuses a second run")

	e.Check(run(e, "nope") == 2, "refuses an unknown helper")
}
