// Package reportpoolhealth is the port of scripts/host/report-pool-health.sh:
// report the node's ZFS pools' scrub results and error counts to Alloy's
// textfile collector.
//
// The pool's state (online, degraded, faulted and so on) does not come from
// here: Alloy's zfs collector reads it from the kernel on every scrape, as
// node_zfs_zpool_state. What the kernel does not publish is what the last scrub
// found and the error counters `zpool status` prints, so this reads them from
// `zpool status -j --json-int` (OpenZFS 2.3 or later) and writes zfs_pool.prom.
// A pool that has never been scrubbed or resilvered has no scan series.
//
// Runs from filone-pool-health.timer every five minutes on a node whose state
// is on ZFS; the runbook enables the timer there. It reads the pool and changes
// nothing but its own file, so it takes no lock. When zpool fails, the last
// report stays in place and the run fails: node_textfile_mtime_seconds for the
// file then stops moving, which is what central's not-reporting alert reads.
package reportpoolhealth

import (
	"fmt"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name.
const Name = "report-pool-health"

// help is what --help prints: the bash script's header comment.
const help = `Report the node's ZFS pools' scrub results and error counts to Alloy's
textfile collector.

The pool's state (online, degraded, faulted and so on) does not come from
here: Alloy's zfs collector reads it from the kernel on every scrape, as
node_zfs_zpool_state. What the kernel does not publish is what the last scrub
found and the error counters ` + "`zpool status`" + ` prints, so this reads them from
` + "`zpool status -j --json-int`" + ` (OpenZFS 2.3 or later) and writes zfs_pool.prom:

  zfs_pool_scan_errors{zpool, function}         errors the latest scrub or
                                                resilver could not repair
  zfs_pool_scan_end_timestamp{zpool, function}  when it ended; 0 while it runs
  zfs_pool_data_errors{zpool}                   files with permanent errors
  zfs_pool_vdev_errors{zpool, vdev, type}       read, write and checksum
                                                errors per vdev since the
                                                pool was imported (at boot)
                                                or last cleared

A pool that has never been scrubbed or resilvered has no scan series.

Runs from filone-pool-health.timer every five minutes on a node whose state
is on ZFS; the runbook enables the timer there. Run it by hand, as root, to
report now. It reads the pool and changes nothing but its own file, so it
takes no lock. When zpool fails, the last report stays in place and the run
fails: node_textfile_mtime_seconds for the file then stops moving, which is
what central's not-reporting alert reads.

Usage:
  scripts/host/report-pool-health.sh
`

// Main runs the command.
func Main(h *sys.Host, args []string) {
	arg := ""
	if len(args) > 0 {
		arg = args[0]
	}
	switch arg {
	case "":
	case "-h", "--help":
		h.Stdout.Write([]byte(help))
		h.Exit(0)
	default:
		h.Die("unknown option: %s", arg)
	}

	n := node.New(h)
	n.Init()

	status, ok := h.OutOK("zpool", "status", "-j", "--json-int")
	if !ok {
		h.Die("zpool status failed; see its error above")
	}

	report, err := Report(status + "\n")
	if err != nil {
		h.Warn("jq: %v", err)
		h.Die("could not read zpool status output as JSON")
	}

	// Written aside and moved, as deploy.prom is, so a scrape never reads half
	// a file. Every family is declared once, here, and in no other file.
	if err := h.Files.WriteAtomic(n.MetricsDir+"/zfs_pool.prom", []byte(report), 0o644); err != nil {
		h.Warn("mktemp: failed to create file via template '%s/.zfs-pool.XXXXXX': %v", n.MetricsDir, err)
		h.Exit(1)
	}
}

// Report is the textfile for the output of `zpool status -j --json-int`,
// exactly as the bash version's jq program printed it with jq -r:
//
//	zfs_pool_scan_errors{zpool, function}         errors the latest scrub or
//	                                              resilver could not repair
//	zfs_pool_scan_end_timestamp{zpool, function}  when it ended; 0 while it runs
//	zfs_pool_data_errors{zpool}                   files with permanent errors
//	zfs_pool_vdev_errors{zpool, vdev, type}       read, write and checksum
//	                                              errors per vdev since the
//	                                              pool was imported (at boot)
//	                                              or last cleared
//
// Like jq, it runs the program on every JSON value in the input in turn, and
// fails where jq would stop with an error.
func Report(input string) (string, error) {
	values, err := decodeAll(input)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, v := range values {
		if err := report(&b, v); err != nil {
			// jq names the line it had read up to, all of it for an input
			// as short as zpool's.
			at := fmt.Sprintf("(at <stdin>:%d)", strings.Count(input, "\n"))
			return "", &jqError{strings.Replace(err.Error(), "(at <stdin>:0)", at, 1)}
		}
	}
	return b.String(), nil
}

type pool struct {
	name value // the key: a string, or an index when .pools is an array
	item value
}

func report(b *strings.Builder, input value) error {
	line := func(s string) { b.WriteString(s); b.WriteByte('\n') }
	family := func(name, help string) {
		line("# HELP " + name + " " + help)
		line("# TYPE " + name + " gauge")
	}

	pools, err := input.index("pools")
	if err != nil {
		return err
	}
	if !pools.truthy() {
		pools = value{kind: kObject}
	}
	entries, err := pools.entries()
	if err != nil {
		return err
	}
	var all []pool
	for _, e := range entries {
		all = append(all, pool{e.key, e.val})
	}

	// The pools whose latest scan is a scrub or a resilver.
	var scanned []pool
	for _, p := range all {
		fn, err := p.item.path("scan_stats", "function")
		if err != nil {
			return err
		}
		if !fn.truthy() {
			fn = str("NONE")
		}
		if fn.kind == kString && (fn.s == "SCRUB" || fn.s == "RESILVER") {
			scanned = append(scanned, p)
		}
	}

	scan := func(p pool, field string) string {
		fn, _ := p.item.path("scan_stats", "function")
		v, _ := p.item.path("scan_stats", field)
		return "{zpool=\"" + esc(p.name) + "\",function=\"" + asciiDowncase(fn.s) + "\"} " + v.tostring()
	}

	family("zfs_pool_scan_errors", "Errors the latest scrub or resilver of the pool could not repair.")
	for _, p := range scanned {
		line("zfs_pool_scan_errors" + scan(p, "errors"))
	}
	family("zfs_pool_scan_end_timestamp", "Unix time the latest scrub or resilver of the pool ended, 0 while it runs.")
	for _, p := range scanned {
		line("zfs_pool_scan_end_timestamp" + scan(p, "end_time"))
	}
	family("zfs_pool_data_errors", "Files in the pool with permanent errors.")
	for _, p := range all {
		count, err := p.item.index("error_count")
		if err != nil {
			return err
		}
		if count.kind != kNull {
			line("zfs_pool_data_errors{zpool=\"" + esc(p.name) + "\"} " + count.tostring())
		}
	}
	family("zfs_pool_vdev_errors", "Read, write and checksum errors on a vdev of the pool since it was imported or last cleared.")
	for _, p := range all {
		vdevs, err := p.item.index("vdevs")
		if err != nil {
			return err
		}
		if !vdevs.truthy() {
			vdevs = value{kind: kObject}
		}
		// .. | objects | select(has("checksum_errors")): every object in the
		// tree, parents before children, in the order the JSON lists them.
		var walk func(v value)
		walk = func(v value) {
			if v.kind == kObject {
				if _, ok := v.get("checksum_errors"); ok {
					name, _ := v.get("name")
					for _, t := range []string{"read", "write", "checksum"} {
						n, _ := v.get(t + "_errors")
						line("zfs_pool_vdev_errors{zpool=\"" + esc(p.name) + "\",vdev=\"" + esc(name) + "\",type=\"" + t + "\"} " + n.tostring())
					}
				}
				for _, m := range v.obj {
					walk(m.val)
				}
			}
			if v.kind == kArray {
				for _, e := range v.arr {
					walk(e)
				}
			}
		}
		walk(vdevs)
	}
	return nil
}

// esc is the label value escaping of the jq program:
// tostring | gsub("\\\\"; "\\\\") | gsub("\""; "\\\"") | gsub("\n"; "\\n").
func esc(v value) string {
	s := v.tostring()
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return strings.ReplaceAll(s, "\n", `\n`)
}

func asciiDowncase(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
