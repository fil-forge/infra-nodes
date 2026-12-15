package reportpoolhealth

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const (
	nodeName = "testnode"
	control  = "/mnt/data/fil-one/control"
	metrics  = control + "/state/metrics"
	prom     = metrics + "/zfs_pool.prom"
)

// rc is one case: a node whose control volume is mounted, and a fake zpool
// answering with the JSON in status, in the shape OpenZFS 2.4's
// `zpool status -j --json-int` prints.
type rc struct {
	*systest.Env
	mu        sync.Mutex
	json      string
	fails     bool // as zpool does when the module is not loaded
	unmounted bool // the control volume on the root's device
	status    int
}

func newCase(t *testing.T) *rc {
	t.Helper()
	c := &rc{Env: systest.New(t)}
	c.Write("/opt/fil-one/nodes/"+nodeName+"/node.env", "FILONE_NODE="+nodeName+"\nSTAGE=test\nREGION_LABEL=test-1\nFILONE_CONTROL_DIR="+control+"\n")
	c.Write("/etc/fil-one/node.conf", "FILONE_NODE="+nodeName+"\nFILONE_CHECKOUT=/opt/fil-one\nFILONE_GIT_REF=main\n")
	c.Mkdir("/run/fil-one")
	c.Mkdir(control)
	device := c.Files.DeviceOf
	c.Files.DeviceOf = func(p string) (uint64, error) {
		c.mu.Lock()
		unmounted := c.unmounted
		c.mu.Unlock()
		if unmounted {
			return 1, nil
		}
		return device(p)
	}
	c.Run.OnFunc(func(cmd sys.Cmd) sys.Result {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.fails {
			return systest.Fail(1, "zpool stub: failing\n")
		}
		return systest.OK(c.json)
	}, "zpool")
	return c
}

// poolJSON is one pool as `zpool status -j --json-int <pool>` reports it: the
// vdev tree nested under "vdevs", the latest scan under "scan_stats", and the
// count of permanent data errors as "error_count". A scan function of "-"
// leaves out scan_stats.
func poolJSON(name, state, function, scanState, end, scanErrors, dataErrors, checksum string) string {
	scan := ""
	if function != "-" {
		scan = fmt.Sprintf(`,"scan_stats":{"function":"%s","state":"%s","start_time":1699990000,"end_time":%s,"to_examine":1000,"examined":1000,"skipped":0,"processed":0,"errors":%s,"bytes_per_scan":0,"pass_start":1699990000,"scrub_pause":0,"scrub_spent_paused":0,"issued_bytes_per_scan":0,"issued":1000}`,
			function, scanState, end, scanErrors)
	}
	return strings.NewReplacer("$1", name, "$2", state, "$7", dataErrors, "$8", checksum, "$scan", scan).Replace(`"$1": {
  "name": "$1", "type": "POOL", "state": "$2", "guid": 1, "txg": 1,
  "spa_version": 5000, "zpl_version": 5,
  "vdevs": {
    "$1": {
      "name": "$1", "vdev_type": "root", "guid": 2, "state": "$2",
      "read_errors": 0, "write_errors": 0, "checksum_errors": 0,
      "vdevs": {
        "mirror-0": {
          "name": "mirror-0", "vdev_type": "mirror", "guid": 3, "state": "$2",
          "read_errors": 0, "write_errors": 0, "checksum_errors": 0,
          "vdevs": {
            "disk-a": {
              "name": "disk-a", "vdev_type": "disk", "guid": 4, "state": "ONLINE",
              "read_errors": 0, "write_errors": 0, "checksum_errors": 0, "slow_ios": 0
            },
            "disk-b": {
              "name": "disk-b", "vdev_type": "disk", "guid": 5, "state": "ONLINE",
              "read_errors": 1, "write_errors": 2, "checksum_errors": $8, "slow_ios": 0
            }
          }
        }
      }
    }
  },
  "error_count": $7$scan
}
`)
}

func (c *rc) writeStatus(pools ...string) {
	var b strings.Builder
	b.WriteString(`{"output_version": {"command": "zpool status", "vers_major": 0, "vers_minor": 1}, "pools": {` + "\n")
	for i, p := range pools {
		if i > 0 {
			b.WriteString(",\n")
		}
		b.WriteString(p)
	}
	b.WriteString("}}\n")
	c.mu.Lock()
	c.json = b.String()
	c.mu.Unlock()
}

func (c *rc) run(args ...string) {
	c.Output.Reset()
	c.Out.Reset()
	c.Err.Reset()
	c.status = c.Main(func() { Main(c.Host, args) })
}

func (c *rc) succeeded() bool { return c.status == 0 }
func (c *rc) failed() bool    { return c.status != 0 }

func (c *rc) hasLine(line string) bool {
	if !c.Files.IsFile(prom) {
		return false
	}
	for _, l := range sys.Lines(c.Read(prom)) {
		if l == line {
			return true
		}
	}
	return false
}

func (c *rc) lacksMetric(name string) bool {
	if !c.Files.IsFile(prom) {
		return false
	}
	for _, l := range sys.Lines(c.Read(prom)) {
		if strings.HasPrefix(l, name) && len(l) > len(name) && (l[len(name)] == '{' || l[len(name)] == ' ') {
			return false
		}
	}
	return true
}

func (c *rc) called(line string) bool { return c.Run.Ran(line) }

func (c *rc) noTempFiles() bool {
	names, _ := c.Files.ReadDir(metrics)
	for _, n := range names {
		if strings.HasPrefix(n, ".") {
			return false
		}
	}
	return true
}

var sample = regexp.MustCompile(`^[a-z_]+\{[^}]*\} [0-9]+$`)

// wellFormed: every sample's family has exactly one HELP and one TYPE line,
// which is what the textfile collector needs to parse the file. A family
// declared twice would take every textfile metric on the node down with it.
func (c *rc) wellFormed() bool {
	if !c.Files.IsFile(prom) {
		return false
	}
	lines := sys.Lines(c.Read(prom))
	families := map[string]bool{}
	for _, l := range lines {
		if strings.HasPrefix(l, "#") {
			continue
		}
		if !sample.MatchString(l) {
			return false
		}
		families[l[:strings.IndexAny(l, "{ ")]] = true
	}
	for family := range families {
		help, typ := 0, 0
		for _, l := range lines {
			if strings.HasPrefix(l, "# HELP "+family+" ") {
				help++
			}
			if l == "# TYPE "+family+" gauge" {
				typ++
			}
		}
		if help != 1 || typ != 1 {
			return false
		}
	}
	return true
}

func TestReport(t *testing.T) {
	t.Parallel()
	t.Run("healthy mirror, last scrub clean", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.writeStatus(poolJSON("data", "ONLINE", "SCRUB", "FINISHED", "1700000000", "0", "0", "0"))
		c.run()
		c.Check(c.succeeded(), "succeeds")
		c.Check(c.called("zpool status -j --json-int"), "asks zpool for every pool as JSON with integers")
		c.Check(c.Mode(prom) == 0o644, "writes zfs_pool.prom readable by Alloy")
		c.Check(c.wellFormed(), "the file parses as one family per name")
		c.Check(c.hasLine(`zfs_pool_scan_errors{zpool="data",function="scrub"} 0`), "reports the scrub's errors")
		c.Check(c.hasLine(`zfs_pool_scan_end_timestamp{zpool="data",function="scrub"} 1700000000`), "reports when the scrub ended")
		c.Check(c.hasLine(`zfs_pool_data_errors{zpool="data"} 0`), "reports the pool's data errors")
		c.Check(c.hasLine(`zfs_pool_vdev_errors{zpool="data",vdev="data",type="checksum"} 0`), "reports the root vdev")
		c.Check(c.hasLine(`zfs_pool_vdev_errors{zpool="data",vdev="mirror-0",type="read"} 0`), "reports the mirror")
		c.Check(c.hasLine(`zfs_pool_vdev_errors{zpool="data",vdev="disk-b",type="read"} 1`), "reports each disk's read errors")
		c.Check(c.hasLine(`zfs_pool_vdev_errors{zpool="data",vdev="disk-b",type="write"} 2`), "reports each disk's write errors")
		c.Check(c.hasLine(`zfs_pool_vdev_errors{zpool="data",vdev="disk-b",type="checksum"} 0`), "reports each disk's checksum errors")
		c.Check(c.noTempFiles(), "leaves no temporary file behind")
		c.Check(c.lacksMetric("zfs_pool_state"), "leaves the pool state to the zfs collector")
	})
	t.Run("scrub found errors", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.writeStatus(poolJSON("data", "ONLINE", "SCRUB", "FINISHED", "1700000000", "3", "2", "7"))
		c.run()
		c.Check(c.succeeded(), "succeeds")
		c.Check(c.hasLine(`zfs_pool_scan_errors{zpool="data",function="scrub"} 3`), "reports the scrub's errors")
		c.Check(c.hasLine(`zfs_pool_data_errors{zpool="data"} 2`), "reports the permanent data errors")
		c.Check(c.hasLine(`zfs_pool_vdev_errors{zpool="data",vdev="disk-b",type="checksum"} 7`), "reports the disk's checksum errors")
	})
	t.Run("resilver in progress", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.writeStatus(poolJSON("data", "DEGRADED", "RESILVER", "SCANNING", "0", "0", "0", "0"))
		c.run()
		c.Check(c.succeeded(), "succeeds")
		c.Check(c.hasLine(`zfs_pool_scan_errors{zpool="data",function="resilver"} 0`), "labels the scan a resilver")
		c.Check(c.hasLine(`zfs_pool_scan_end_timestamp{zpool="data",function="resilver"} 0`), "reports no end time while it runs")
		c.Check(c.lacksMetric(`zfs_pool_scan_errors{zpool="data",function="scrub"}`), "reports no scrub")
	})
	t.Run("never scanned", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.writeStatus(poolJSON("data", "ONLINE", "NONE", "NONE", "0", "0", "0", "0"))
		c.run()
		c.Check(c.succeeded(), "succeeds")
		c.Check(c.lacksMetric("zfs_pool_scan_errors"), "reports no scan")
		c.Check(c.lacksMetric("zfs_pool_scan_end_timestamp"), "reports no scan end")
		c.Check(c.hasLine(`zfs_pool_data_errors{zpool="data"} 0`), "still reports the data errors")
		c.Check(c.wellFormed(), "the file parses as one family per name")
	})
	t.Run("no scan stats at all", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.writeStatus(poolJSON("data", "ONLINE", "-", "-", "-", "-", "0", "0"))
		c.run()
		c.Check(c.succeeded(), "succeeds")
		c.Check(c.lacksMetric("zfs_pool_scan_errors"), "reports no scan")
		c.Check(c.wellFormed(), "the file parses as one family per name")
	})
	t.Run("two pools", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.writeStatus(poolJSON("data", "ONLINE", "SCRUB", "FINISHED", "1700000000", "0", "0", "0"),
			poolJSON("spare", "ONLINE", "SCRUB", "FINISHED", "1700000500", "1", "0", "0"))
		c.run()
		c.Check(c.succeeded(), "succeeds")
		c.Check(c.hasLine(`zfs_pool_scan_errors{zpool="data",function="scrub"} 0`), "reports the first pool")
		c.Check(c.hasLine(`zfs_pool_scan_errors{zpool="spare",function="scrub"} 1`), "reports the second pool")
		c.Check(c.hasLine(`zfs_pool_vdev_errors{zpool="spare",vdev="disk-b",type="read"} 1`), "keeps each pool's vdevs apart")
		c.Check(c.wellFormed(), "the file parses as one family per name")
	})
	t.Run("zpool fails", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.writeStatus(poolJSON("data", "ONLINE", "SCRUB", "FINISHED", "1700000000", "0", "0", "0"))
		c.run()
		previous := c.Read(prom)
		c.fails = true
		c.run()
		c.Check(c.failed(), "exits non-zero")
		c.Check(c.Said("zpool status"), "says zpool status failed")
		c.Check(previous != "" && c.Read(prom) == previous, "leaves the last report in place")
		c.Check(c.noTempFiles(), "leaves no temporary file behind")
	})
	t.Run("zpool prints something other than JSON", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.writeStatus(poolJSON("data", "ONLINE", "SCRUB", "FINISHED", "1700000000", "0", "0", "0"))
		c.run()
		previous := c.Read(prom)
		c.mu.Lock()
		c.json = "no pools available\n"
		c.mu.Unlock()
		c.run()
		c.Check(c.failed(), "exits non-zero")
		c.Check(previous != "" && c.Read(prom) == previous, "leaves the last report in place")
		c.Check(c.noTempFiles(), "leaves no temporary file behind")
	})
	t.Run("control volume not mounted", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.writeStatus(poolJSON("data", "ONLINE", "SCRUB", "FINISHED", "1700000000", "0", "0", "0"))
		c.unmounted = true
		c.run()
		c.Check(c.failed(), "exits non-zero")
		c.Check(c.Said("control volume is not mounted"), "says the control volume is not mounted")
		c.Check(!c.Exists(prom), "writes nothing")
	})
	t.Run("help and unknown options", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.run("--help")
		c.Check(c.succeeded(), "help succeeds")
		c.Check(c.Said("Usage:"), "help prints the header")
		c.run("--bogus")
		c.Check(c.failed(), "an unknown option fails")
		c.Check(c.Said("unknown option: --bogus"), "and names it")
	})
}

// The jq program's rendering, beyond what the cases above reach: what jq 1.7
// prints for values zpool does not send today.
func TestReportRendering(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"1.0", "1.0"}, {"1e3", "1E+3"}, {"-0", "-0"}, {"1.5e300", "1.5E+300"},
		{"3.0e0", "3.0"}, {"100000000000000000001", "100000000000000000001"},
		{"0.0001e-10", "1E-14"}, {"0.000001", "0.000001"}, {"0.0000001", "1E-7"},
		{"0e5", "0E+5"}, {"0.000", "0.000"}, {"12.5e-1", "1.25"},
	} {
		if tc.in == "" {
			continue
		}
		if got := canonicalNumber(tc.in); got != tc.want {
			t.Errorf("canonicalNumber(%s) = %s, want %s", tc.in, got, tc.want)
		}
	}
	out, err := Report("")
	if err != nil || out != "" {
		t.Errorf("empty input: %q, %v; want no output, as jq gives", out, err)
	}
	out, err = Report(`{"pools":{"a\"b\\c":{"error_count":null,"scan_stats":{"function":"SCRUB","errors":1.0},"vdevs":[{"name":{"x":"\n"},"checksum_errors":1}]}}}` + "\n")
	want := `zfs_pool_scan_errors{zpool="a\"b\\c",function="scrub"} 1.0` + "\n"
	if err != nil || !strings.Contains(out, want) || !strings.Contains(out, `vdev="{\"x\":\"\\n\"}",type="read"} null`) {
		t.Errorf("escaping: %q, %v", out, err)
	}
	if _, err := Report(`{"pools":5}`); err == nil || err.Error() != "error (at <stdin>:0): number (5) has no keys" {
		t.Errorf("pools a number: %v", err)
	}
	if _, err := Report(`{"pools":{"a":5}}` + "\n"); err == nil || err.Error() != `error (at <stdin>:1): Cannot index number with string "scan_stats"` {
		t.Errorf("pool a number: %v", err)
	}
	if _, err := Report(`{"pools":{"a":{}}`); err == nil {
		t.Errorf("truncated input: no error")
	}
}
