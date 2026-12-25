package standby

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

const (
	readyHeader = `# HELP filone_standby_ready Whether this machine, which does not hold the active role, could take it: 1 when every check passes.
# TYPE filone_standby_ready gauge
`
	checkHeader = `# HELP filone_standby_check_ok Whether one check of a standby's readiness passes.
# TYPE filone_standby_check_ok gauge
`
	confirmedHeader = `# HELP filone_standby_synchronous_confirmed_timestamp_seconds Unix time of the primary's last answer that named this machine as its synchronous standby.
# TYPE filone_standby_synchronous_confirmed_timestamp_seconds gauge
`
)

func metricsFile(h *node.Host, name string) string {
	return filepath.Join(h.ControlDir, "state", "metrics", name)
}

func reportFile(h *node.Host) string { return metricsFile(h, "standby_readiness.prom") }

// writeReport writes the results for Alloy's textfile collector. Alloy adds the
// node and machine labels. confirmed is when the primary last named this machine
// its synchronous standby, or zero when it never has.
func writeReport(h *node.Host, results []result, confirmed time.Time) error {
	ready := 1
	var lines strings.Builder
	for _, r := range results {
		value := 1
		if !r.ok {
			value, ready = 0, 0
		}
		fmt.Fprintf(&lines, "filone_standby_check_ok{check=%q} %d\n", r.name, value)
	}
	content := fmt.Sprintf("%sfilone_standby_ready %d\n%s%s", readyHeader, ready, checkHeader, lines.String())
	if !confirmed.IsZero() {
		content += fmt.Sprintf("%sfilone_standby_synchronous_confirmed_timestamp_seconds %d\n", confirmedHeader, confirmed.Unix())
	}
	return node.WriteDurably(reportFile(h), content, 0o644, nil)
}
