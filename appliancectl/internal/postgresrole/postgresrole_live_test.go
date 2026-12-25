//go:build linux && postgreslive

package postgresrole

import (
	"net"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// These tests run the commands against two real Postgres servers, a primary and
// a standby that streams from it as machine_a. Docker, systemd and OpenBao stay
// fakes. scripts/dev/test-appliancectl-postgres.sh starts the servers and runs
// them, as root. They go on from each other, so they run in this order.

const (
	livePrimary = "/live/primary"
	liveStandby = "/live/standby"
)

// liveHost is a machine whose Postgres is the server under root.
func liveHost(t *testing.T, root string) *node.Host {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Fatal("the live Postgres tests must run as root")
	}
	h := node.New()
	h.Root, h.ControlDir = root, "/live"
	return h
}

func liveQuery(t *testing.T, h *node.Host, statement string) []string {
	t.Helper()
	row, err := h.Postgres.Query(statement, node.StatementLimit)
	if err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
	return row
}

func wantRow(t *testing.T, h *node.Host, statement string, want ...string) {
	t.Helper()
	if got := liveQuery(t, h, statement); !reflect.DeepEqual(got, want) {
		t.Errorf("%s: %q, want %q", statement, got, want)
	}
}

func TestLiveSocketRefusesEveryUserButRootAndPostgres(t *testing.T) {
	if os.Getenv("LIVE_AS_ANOTHER_USER") != "" {
		h := node.New()
		h.Root = livePrimary
		if _, err := h.Postgres.Query("SELECT 1", node.StatementLimit); err != nil {
			t.Fatal(err)
		}
		return
	}
	wantRow(t, liveHost(t, livePrimary), "SELECT current_user", "admin")
	for uid, connects := range map[uint32]bool{999: true, 1234: false} {
		again := exec.Command("/proc/self/exe", "-test.run", "^"+t.Name()+"$")
		again.Env = append(os.Environ(), "LIVE_AS_ANOTHER_USER=1")
		again.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid}}
		output, err := again.CombinedOutput()
		if (err == nil) != connects || !connects && !strings.Contains(string(output), "permission denied") {
			t.Errorf("uid %d: %v\n%s", uid, err, output)
		}
	}
}

func TestLiveAnswersAreTheTextPsqlPrints(t *testing.T) {
	wantRow(t, liveHost(t, livePrimary),
		"SELECT true, false, NULL::pg_lsn, '0/05000060'::pg_lsn, 42::bigint, 'streaming'::text, NULL::boolean, "+
			"'2026-12-23 10:00:00+00'::timestamptz AT TIME ZONE 'UTC'",
		"t", "f", "", "0/5000060", "42", "streaming", "", "2026-12-23 10:00:00")
	if row := liveQuery(t, liveHost(t, livePrimary), "SELECT status FROM pg_stat_wal_receiver"); row != nil {
		t.Errorf("no row is %q", row)
	}
}

func TestLiveStepDownFindsTheStandby(t *testing.T) {
	m, f, _ := aPrimary(t)
	m.Postgres = liveHost(t, livePrimary).Postgres
	if err := StepDown(m, nil); err != nil {
		t.Fatal(err)
	}
	wantCalls(t, f, "take deploy lock", "stop")
	m, f, _ = aPrimary(t)
	m.Postgres = liveHost(t, liveStandby).Postgres
	wantRefusal(t, StepDown(m, nil), f, "is a standby")
}

func TestLiveRejoinFollowsThePrimaryInPlace(t *testing.T) {
	primary, standby := liveHost(t, livePrimary), liveHost(t, liveStandby)
	addresses, err := net.LookupHost("primary")
	if err != nil {
		t.Fatal(err)
	}
	const slots = "SELECT count(*), count(restart_lsn), min(wal_status) FROM pg_replication_slots WHERE slot_name = 'machine_b'"
	rejoin := func(password string) (*fakeHost, error) {
		m, f, _ := aReplacedPrimary(t)
		f.machine("a", addresses[0])
		f.password = password
		// This cluster is the primary's, and a timeline behind it.
		f.clusterSystem = liveQuery(t, primary, "SELECT system_identifier FROM pg_control_system()")[0]
		f.clusterTimeline = "0"
		m.Postgres = standby.Postgres
		return f, Rejoin(m, []string{"a"})
	}

	if _, err := rejoin("another-password"); err == nil || !strings.Contains(err.Error(), "password authentication failed") {
		t.Errorf("with another password: %v", err)
	}

	// What the standby has left from when it was the primary.
	liveQuery(t, standby, "SELECT pg_create_physical_replication_slot('machine_a')")
	f, err := rejoin(os.Getenv("LIVE_REPLICATION_PASSWORD"))
	if err != nil {
		t.Fatal(err)
	}
	wantCalls(t, f, "take deploy lock", "write standby settings", "start")
	wantRow(t, primary, slots, "1", "1", "reserved")
	wantRow(t, standby, "SELECT count(*) FROM pg_replication_slots", "0")

	// The slot falls behind its cap: it is dropped and made anew.
	liveQuery(t, primary, "ALTER SYSTEM SET max_slot_wal_keep_size = '1MB'")
	liveQuery(t, primary, "SELECT pg_reload_conf()")
	for range 5 {
		liveQuery(t, primary, "SELECT pg_logical_emit_message(false, 'any', 'any')")
		liveQuery(t, primary, "SELECT pg_switch_wal()")
	}
	liveQuery(t, primary, "CHECKPOINT")
	wantRow(t, primary, slots, "1", "0", "lost")
	if _, err := rejoin(os.Getenv("LIVE_REPLICATION_PASSWORD")); err != nil {
		t.Fatal(err)
	}
	wantRow(t, primary, slots, "1", "1", "reserved")
}

func TestLivePromoteMakesTheStandbyAPrimary(t *testing.T) {
	standby := liveHost(t, liveStandby)
	liveQuery(t, standby, "ALTER SYSTEM SET synchronous_standby_names = 'machine_b'")
	promote := func(after string) (*fakeHost, error) {
		m, f, _ := aStandby(t)
		m.Postgres = standby.Postgres
		return f, Promote(m, []string{"--after", after})
	}

	f, err := promote("FF/0")
	if err == nil || !strings.Contains(err.Error(), "has not received the WAL up to FF/0") {
		t.Errorf("past what it has received: %v", err)
	}
	wantCalls(t, f)
	wantRow(t, standby, "SELECT pg_is_in_recovery()", "t")

	f, err = promote("0/1")
	if err != nil {
		t.Fatal(err)
	}
	wantCalls(t, f, "take deploy lock", "reload")
	if got := record(t, f); !strings.Contains(got, "timeline 1") || strings.Contains(got, "nothing") {
		t.Errorf("record = %q", got)
	}
	wantRow(t, standby, "SELECT pg_is_in_recovery()", "f")
	wantRow(t, standby, "SELECT count(*) FROM pg_file_settings WHERE name = 'synchronous_standby_names'", "0")

	// Again, on what is the primary now.
	if _, err = promote("0/1"); err != nil {
		t.Error(err)
	}
}
