// Package libhelper is lib-helper: the few lib.sh helpers that
// scripts/ci/check-import-replicas.sh sourced lib.sh for, so that it checks
// PgBouncer on a pgbouncer.ini rendered by the same code deploy-import
// renders it with. Not a command a node runs.
//
//	lib-helper apps-pin <node-dir> <NAME>
//	    apps_pin: the pin <node-dir>/apps/versions.env gives NAME, and a
//	    newline.
//	lib-helper ledger-dsn-fields <dsn>
//	    ledger_dsn_fields: the LEDGER_<FIELD>=value lines of a DSN.
//	lib-helper render-pgbouncer-ini <label> <dsn> <replicas> <template> <destination>
//	    import_ledger_fields_export, import_pgbouncer_pool_export <replicas>,
//	    then render_template <template> <destination>, at 0400. Status 0
//	    whether or not the file changed, where render_template's 1 meant
//	    unchanged. Paths are under FILONE_HOST_ROOT, whose
//	    /run/fil-one/secrets must exist, as the tmpfs must on a node.
//	lib-helper pgbouncer-auth-line <user> <password>
//	    import_pgbouncer_auth_line, and the newline that `>file` kept.
package libhelper

import (
	"fmt"
	"io"
	"strconv"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name.
const Name = "lib-helper"

const usage = `usage: lib-helper apps-pin <node-dir> <NAME>
       lib-helper ledger-dsn-fields <dsn>
       lib-helper render-pgbouncer-ini <label> <dsn> <replicas> <template> <destination>
       lib-helper pgbouncer-auth-line <user> <password>
`

// Main runs the command.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	want := map[string]int{"apps-pin": 2, "ledger-dsn-fields": 1, "render-pgbouncer-ini": 5, "pgbouncer-auth-line": 2}
	if len(args) == 0 || want[args[0]] == 0 || len(args)-1 != want[args[0]] {
		io.WriteString(h.Stderr, usage)
		h.Exit(2)
	}
	a := args[1:]
	switch args[0] {
	case "apps-pin":
		n.NodeDir = a[0]
		pin, ok := n.AppsPin(a[1])
		if !ok {
			h.Exit(2)
		}
		fmt.Fprintln(h.Stdout, pin)
	case "ledger-dsn-fields":
		lines, ok := n.LedgerDSNFields(a[0])
		if !ok {
			h.Exit(1)
		}
		for _, l := range lines {
			fmt.Fprintln(h.Stdout, l)
		}
	case "render-pgbouncer-ini":
		replicas, err := strconv.Atoi(a[2])
		if err != nil || replicas < 1 {
			n.Die("replicas must be a positive number, not '%s'", a[2])
		}
		n.ImportLedgerFieldsExport(a[0], a[1])
		n.ImportPgbouncerPoolExport(replicas)
		n.RenderTemplate(a[3], a[4])
	case "pgbouncer-auth-line":
		fmt.Fprintln(h.Stdout, n.ImportPgbouncerAuthLine(a[0], a[1]))
	}
}
