package postgresrole

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

const (
	anySecret      = "any-replication-secret"
	anySystem      = "7000000000000000001"
	anotherSystem  = "7000000000000000999"
	anyPosition    = "0/6000028"
	anyImage       = "sha256:any-postgres-image"
	anyContainerID = "any-postgres-container"
)

// fakeHost is machine b of a node with machines a and b, as the commands on it
// see it: its files under a temporary root, and a Docker, a Postgres and
// another machine that answer from the fields below and change them as the real
// ones would. calls records what changed something, in order.
type fakeHost struct {
	t    *testing.T
	root string

	running   bool   // this machine's Postgres container runs
	container string // its container, running or stopped; empty when there is none

	inRecovery bool
	received   string
	replayed   string
	timeline   string

	pastPosition bool   // the standby has received past the position asked about
	standbys     string // standbys streaming from this machine
	receiver     string // pg_stat_wal_receiver's status once this Postgres runs as a standby

	clusterState    string // pg_controldata's cluster state while stopped
	clusterSystem   string
	clusterTimeline string

	peerAnswers  bool   // the other machine's Postgres port answers
	peerIdentity string // IDENTIFY_SYSTEM's row there; empty when it refuses
	peerSlot     string // READ_REPLICATION_SLOT's row there

	holdsRole bool
	baoLeads  bool
	password  string // the replication role's, in OpenBao

	fail map[string]bool // a call that fails: read, promote, reload, stop, start, seed

	calls       []string
	lockSeen    bool
	secretInEnv bool
}

func (f *fakeHost) path(name string) string { return filepath.Join(f.root, name) }
func (f *fakeHost) cluster() string         { return f.path("postgresql/18/docker") }

func (f *fakeHost) write(name, content string) {
	f.t.Helper()
	path := f.path(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// conf writes this machine's node.conf, under the runtime role or not.
func (f *fakeHost) conf(roleEnforced bool) {
	f.write("etc/fil-one/node.conf", fmt.Sprintf(
		"FILONE_NODE=staging/test\nFILONE_CHECKOUT=%s\nFILONE_MACHINE=b\nFILONE_ACTIVE_ROLE=%t\n", f.path("checkout"), roleEnforced))
}

// machine writes a machine's machine.env, with the address it publishes
// Postgres on, or without one when it is empty.
func (f *fakeHost) machine(letter, postgresAddress string) {
	env := "FILONE_CONTROL_DIR=" + f.path("control") + "\n"
	if postgresAddress != "" {
		env += "POSTGRES_ADDRESS=" + postgresAddress + "\n"
	}
	f.write("checkout/nodes/staging/test/machines/"+letter+"/machine.env", env)
}

// nonVoter gives this machine the permit of an OpenBao non-voter, or takes it.
func (f *fakeHost) nonVoter(is bool) {
	if is {
		f.write("control/openbao-non-voter", "permit\n")
	} else {
		os.Remove(f.path("control/openbao-non-voter"))
	}
}

// noteLock records the deploy lock, once, as soon as the command has taken it.
func (f *fakeHost) noteLock() {
	if _, err := os.Stat(f.path("run/fil-one/deploy.lock")); err == nil && !f.lockSeen {
		f.lockSeen = true
		f.calls = append(f.calls, "take deploy lock")
	}
}

func (f *fakeHost) call(format string, args ...any) {
	f.noteLock()
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func ok(output string) node.Result  { return node.Result{Stdout: output} }
func fails(said string) node.Result { return node.Result{Stderr: said, Code: 1} }

func (f *fakeHost) answer(c node.Command) node.Result {
	line := filepath.Base(c.Name) + " " + strings.Join(c.Args, " ")
	if strings.Contains(line, anySecret) {
		f.t.Errorf("a secret reached a command line: %s", c.Name)
	}
	for _, setting := range c.Env {
		if strings.Contains(setting, anySecret) {
			f.secretInEnv = true
		}
	}
	last := ""
	if len(c.Args) > 0 {
		last = c.Args[len(c.Args)-1]
	}
	switch {
	case strings.HasPrefix(line, "mv "):
		f.call("mv %s", filepath.Base(c.Args[0]))
		if err := os.Rename(c.Args[0], c.Args[1]); err != nil {
			return fails(err.Error())
		}
		return ok("")
	case strings.HasPrefix(line, "seed-postgres-standby.sh "):
		f.call("seed %s", last)
		if f.fail["seed"] {
			return fails("")
		}
		f.running, f.inRecovery, f.receiver = true, true, "streaming"
		return ok("")
	case strings.HasPrefix(line, "docker compose "):
		return ok(fmt.Sprintf(`{"services":{"postgres":{"volumes":[{"source":%q,"target":"/var/lib/postgresql"}]}}}`, f.path("postgresql")))
	case strings.HasPrefix(line, "docker ps "):
		if f.running || strings.Contains(line, " -aq ") {
			return ok(f.container + "\n")
		}
		return ok("")
	case strings.HasPrefix(line, "docker inspect "):
		return ok(anyImage + "\n")
	case strings.HasPrefix(line, "docker kill "):
		f.call("reload")
		if f.fail["reload"] {
			return fails("cannot kill container")
		}
		return ok("")
	case strings.HasPrefix(line, "docker stop "):
		f.call("stop")
		if f.fail["stop"] {
			return fails("cannot stop container")
		}
		f.running = false
		return ok("")
	case strings.HasPrefix(line, "docker start "):
		f.call("start")
		if f.fail["start"] {
			return fails("cannot start container")
		}
		f.running = true
		return ok("")
	case strings.HasPrefix(line, "docker run "):
		switch {
		case strings.Contains(line, "pg_controldata"):
			return ok("Database system identifier:           " + f.clusterSystem + "\n" +
				"Database cluster state:               " + f.clusterState + "\n" +
				"Latest checkpoint location:           " + anyPosition + "\n" +
				"Latest checkpoint's TimeLineID:       " + f.clusterTimeline + "\n")
		case last == "IDENTIFY_SYSTEM":
			if f.peerIdentity == "" {
				return fails("no pg_hba.conf entry")
			}
			return ok(f.peerIdentity + "\n")
		case strings.HasPrefix(last, "READ_REPLICATION_SLOT"):
			return ok(f.peerSlot + "\n")
		case strings.HasPrefix(last, "DROP_REPLICATION_SLOT"), strings.HasPrefix(last, "CREATE_REPLICATION_SLOT"):
			f.call("peer: %s", last)
			return ok("")
		case strings.Contains(last, "standby.signal"):
			f.call("write standby settings")
			f.inRecovery, f.clusterState = true, "shut down in recovery"
			return ok("")
		}
	case strings.HasPrefix(line, "docker exec "):
		switch {
		case strings.Contains(last, "pg_is_in_recovery"):
			if f.fail["read"] {
				return fails("psql: error: the database system is starting up")
			}
			if f.inRecovery {
				return ok("t|" + f.received + "|" + f.replayed + "|" + f.timeline + "\n")
			}
			return ok("f|||" + f.timeline + "\n")
		case strings.Contains(last, "pg_last_wal_receive_lsn() >"):
			f.call("psql: %s", last)
			return ok(map[bool]string{true: "t\n", false: "f\n"}[f.pastPosition])
		case strings.Contains(last, "pg_promote"):
			f.call("psql: %s", last)
			if f.fail["promote"] {
				return ok("f\n")
			}
			f.inRecovery = false
			return ok("t\n")
		case strings.Contains(last, "pg_stat_replication"):
			return ok(f.standbys + "\n")
		case strings.Contains(last, "pg_stat_wal_receiver"):
			return ok(f.receiver + "\n")
		default:
			f.call("psql: %s", last)
			return ok("")
		}
	}
	f.t.Fatalf("unexpected command: %s", line)
	return node.Result{}
}

// bao is this machine's OpenBao API.
func (f *fakeHost) bao(w http.ResponseWriter, r *http.Request) {
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/sys/leader":
		fmt.Fprintf(w, `{"is_self":%t}`, f.baoLeads)
	case "GET /v1/filone/data/postgres":
		if token := r.Header.Get("X-Vault-Token"); token != "host-token" {
			f.t.Errorf("read the replication password under the token %q", token)
		}
		fmt.Fprintf(w, `{"data":{"data":{"replication_password":%q},"metadata":{"version":1}}}`, f.password)
	default:
		f.t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
	}
}

// systemd answers for the active target alone.
type systemd struct {
	node.Systemd
	*fakeHost
}

func (s systemd) IsActive(unit string) bool { return unit == node.ActiveTarget && s.holdsRole }

// aStandby is machine b under the runtime role: its Postgres is a standby that
// has received and replayed up to 0/5000060 on timeline 3, its OpenBao leads the
// node, and machine a's Postgres does not answer.
func aStandby(t *testing.T) (*node.Host, *fakeHost, *bytes.Buffer) {
	t.Helper()
	f := &fakeHost{
		t: t, root: t.TempDir(), running: true, container: anyContainerID,
		inRecovery: true, received: "0/5000060", replayed: "0/5000060", timeline: "3",
		pastPosition: true, baoLeads: true, password: anySecret, fail: map[string]bool{},
	}
	f.conf(true)
	f.write("etc/fil-one/bao-token", "host-token\n")
	f.write("checkout/nodes/staging/test/node.env", "FILONE_NODE=staging/test\n")
	f.machine("a", "10.0.0.1")
	f.machine("b", "10.0.0.2")
	f.write("postgresql/18/docker/PG_VERSION", "18\n")

	out := &bytes.Buffer{}
	h := node.New()
	run := h.Run
	h.Root, h.BaoToken, h.Out, h.Err = f.root, "", out, out
	h.Euid = func() int { return 0 }
	h.Chown = func(string, int, int) error { return nil }
	h.Sleep = func(time.Duration) {}
	h.Now = func() time.Time { return time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC) }
	h.Device = func(path string) (uint64, error) {
		if path == "/" {
			return 1, nil
		}
		return 2, nil
	}
	h.Systemd = systemd{fakeHost: f}
	bao := httptest.NewServer(http.HandlerFunc(f.bao))
	t.Cleanup(bao.Close)
	h.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "unix" || address != f.path("run/fil-one/bao/api.sock") {
			return nil, fmt.Errorf("%s %s does not answer", network, address)
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", bao.Listener.Addr().String())
	}
	h.Answers = func(string, string) bool { return f.peerAnswers }
	h.Run = func(c node.Command) node.Result {
		if c.Name == "bash" {
			return run(c) // reads the configuration
		}
		return f.answer(c)
	}
	return h, f, out
}

// aPrimary is the same machine with its Postgres the primary instead, one
// standby streaming from it, stopping cleanly on timeline 3.
func aPrimary(t *testing.T) (*node.Host, *fakeHost, *bytes.Buffer) {
	t.Helper()
	h, f, out := aStandby(t)
	f.inRecovery, f.standbys = false, "1"
	f.clusterState, f.clusterSystem, f.clusterTimeline = "shut down", anySystem, "3"
	return h, f, out
}

// aReplacedPrimary was the primary, stepped down cleanly and is stopped.
// Machine a's Postgres answers on timeline 4 of the same cluster and has no slot
// for this machine. This machine's OpenBao is a non-voter. Started as a standby,
// its Postgres streams.
func aReplacedPrimary(t *testing.T) (*node.Host, *fakeHost, *bytes.Buffer) {
	t.Helper()
	h, f, out := aPrimary(t)
	f.running, f.baoLeads = false, false
	f.nonVoter(true)
	f.peerAnswers, f.peerIdentity, f.peerSlot = true, anySystem+"|4|0/7000000|", "||"
	f.receiver = "streaming"
	return h, f, out
}

func record(t *testing.T, f *fakeHost) string {
	t.Helper()
	content, err := os.ReadFile(f.path("control/postgres-promotions.log"))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func wantCalls(t *testing.T, f *fakeHost, want ...string) {
	t.Helper()
	f.noteLock()
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls:\n got  %q\n want %q", f.calls, want)
	}
}

func wantRefusal(t *testing.T, err error, f *fakeHost, says string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("error = %v, want one that says %q", err, says)
	}
	wantCalls(t, f)
}

func TestPromote(t *testing.T) {
	t.Run("promotes a standby whose primary is lost, recording where it stood first", func(t *testing.T) {
		m, f, out := aStandby(t)
		if err := Promote(m, nil); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f,
			"take deploy lock",
			"psql: SELECT pg_promote(true, 60)",
			"psql: ALTER SYSTEM RESET synchronous_standby_names",
			"reload")
		if got, want := record(t, f), "2026-12-23T10:00:00Z machine b promoted: received 0/5000060, replayed 0/5000060, timeline 3\n"; got != want {
			t.Errorf("record = %q, want %q", got, want)
		}
		for _, says := range []string{"received 0/5000060, replayed 0/5000060", "appliancectl active-role resume", "commits without its standby"} {
			if !strings.Contains(out.String(), says) {
				t.Errorf("output lacks %q:\n%s", says, out)
			}
		}
	})

	t.Run("records both positions of a standby that had received more than it had replayed", func(t *testing.T) {
		m, f, _ := aStandby(t)
		f.received = "0/7000000"
		if err := Promote(m, nil); err != nil {
			t.Fatal(err)
		}
		if got := record(t, f); !strings.Contains(got, "received 0/7000000, replayed 0/5000060") {
			t.Errorf("record = %q", got)
		}
	})

	t.Run("only clears the inherited setting on a machine that is the primary already", func(t *testing.T) {
		m, f, out := aStandby(t)
		f.inRecovery = false
		if err := Promote(m, nil); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f, "psql: ALTER SYSTEM RESET synchronous_standby_names", "reload")
		if got := record(t, f); got != "" {
			t.Errorf("record = %q, want none", got)
		}
		if !strings.Contains(out.String(), "is the primary already") {
			t.Errorf("output:\n%s", out)
		}
	})

	t.Run("fails, keeping its record, when Postgres does not finish the promotion", func(t *testing.T) {
		m, f, _ := aStandby(t)
		f.fail["promote"] = true
		err := Promote(m, nil)
		if err == nil || !strings.Contains(err.Error(), "did not finish the promotion") {
			t.Errorf("error = %v", err)
		}
		wantCalls(t, f, "take deploy lock", "psql: SELECT pg_promote(true, 60)")
		if got := record(t, f); !strings.Contains(got, "received 0/5000060") {
			t.Errorf("record = %q", got)
		}
	})

	t.Run("fails when the reload fails, and a second run clears the setting", func(t *testing.T) {
		m, f, _ := aStandby(t)
		f.fail["reload"] = true
		err := Promote(m, nil)
		if err == nil || !strings.Contains(err.Error(), "commits on this machine may wait") {
			t.Errorf("error = %v", err)
		}
		f.fail["reload"], f.calls = false, nil
		if err := Promote(m, nil); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f, "psql: ALTER SYSTEM RESET synchronous_standby_names", "reload")
	})

	t.Run("with a position, promotes once the standby has received past it", func(t *testing.T) {
		m, f, _ := aStandby(t)
		if err := Promote(m, []string{"--after", anyPosition}); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f,
			"psql: SELECT pg_last_wal_receive_lsn() > '0/6000028'",
			"take deploy lock",
			"psql: SELECT pg_promote(true, 60)",
			"psql: ALTER SYSTEM RESET synchronous_standby_names",
			"reload")
	})

	t.Run("with a position the standby has not received, refuses", func(t *testing.T) {
		m, f, _ := aStandby(t)
		f.pastPosition = false
		err := Promote(m, []string{"--after", anyPosition})
		if err == nil || !strings.Contains(err.Error(), "has not received the WAL up to 0/6000028") {
			t.Errorf("error = %v", err)
		}
		for _, c := range f.calls {
			if !strings.Contains(c, "pg_last_wal_receive_lsn") {
				t.Errorf("changed something: %s", c)
			}
		}
		if got := record(t, f); got != "" {
			t.Errorf("record = %q, want none", got)
		}
	})

	for _, c := range []struct {
		name   string
		change func(*fakeHost)
		args   []string
		says   string
	}{
		{"a machine without the runtime role, which would start the apps by itself", func(f *fakeHost) { f.conf(false) }, nil, "FILONE_ACTIVE_ROLE is not true"},
		{"a machine that publishes no Postgres to its peers", func(f *fakeHost) { f.machine("b", "") }, nil, "not on the Postgres peer link"},
		{"a machine whose Postgres is stopped", func(f *fakeHost) { f.running = false }, nil, "Postgres is not running"},
		{"a Postgres that does not answer", func(f *fakeHost) { f.fail["read"] = true }, nil, "the database system is starting up"},
		{"a machine whose OpenBao does not lead the node", func(f *fakeHost) { f.baoLeads = false }, nil, "appliancectl openbao promote"},
		{"a primary whose Postgres still answers", func(f *fakeHost) { f.peerAnswers = true }, nil, "machine a's Postgres still answers"},
		// "soon" is no WAL position.
		{"something that is no WAL position", func(*fakeHost) {}, []string{"--after", "soon"}, "'soon' is not a WAL position"},
	} {
		t.Run("refuses, changing nothing, on "+c.name, func(t *testing.T) {
			m, f, _ := aStandby(t)
			c.change(f)
			wantRefusal(t, Promote(m, c.args), f, c.says)
			if got := record(t, f); got != "" {
				t.Errorf("record = %q, want none", got)
			}
		})
	}
}

func TestStepDown(t *testing.T) {
	t.Run("stops a primary that gave up the role, and names the promotion for the other machine", func(t *testing.T) {
		m, f, out := aPrimary(t)
		if err := StepDown(m, nil); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f, "take deploy lock", "stop")
		if want := "On machine a: appliancectl postgres promote --after 0/6000028"; !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	})

	t.Run("names the promotion again, stopping nothing, once Postgres is stopped", func(t *testing.T) {
		m, f, out := aPrimary(t)
		f.running = false
		if err := StepDown(m, nil); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f)
		if !strings.Contains(out.String(), "promote --after 0/6000028") {
			t.Errorf("output:\n%s", out)
		}
	})

	for _, state := range []string{"in production", "shut down in recovery"} {
		t.Run("names no promotion for a cluster whose state is "+state, func(t *testing.T) {
			m, f, out := aPrimary(t)
			f.clusterState = state
			err := StepDown(m, nil)
			if err == nil || !strings.Contains(err.Error(), "did not shut down cleanly") {
				t.Errorf("error = %v", err)
			}
			if strings.Contains(out.String(), "promote --after") {
				t.Errorf("output names a promotion:\n%s", out)
			}
		})
	}

	t.Run("fails, naming no promotion, when Docker does not stop Postgres", func(t *testing.T) {
		m, f, out := aPrimary(t)
		f.fail["stop"] = true
		err := StepDown(m, nil)
		if err == nil || !strings.Contains(err.Error(), "could not stop Postgres") {
			t.Errorf("error = %v", err)
		}
		if strings.Contains(out.String(), "promote --after") {
			t.Errorf("output names a promotion:\n%s", out)
		}
	})

	for _, c := range []struct {
		name   string
		change func(*fakeHost)
		says   string
	}{
		{"a machine without the runtime role", func(f *fakeHost) { f.conf(false) }, "FILONE_ACTIVE_ROLE is not true"},
		{"a machine that publishes no Postgres to its peers", func(f *fakeHost) { f.machine("b", "") }, "not on the Postgres peer link"},
		{"a machine that still holds the active role, whose apps still write", func(f *fakeHost) { f.holdsRole = true }, "still holds the active role"},
		{"a machine whose Postgres is a standby", func(f *fakeHost) { f.inRecovery = true }, "is a standby"},
		{"a primary with no standby streaming from it", func(f *fakeHost) { f.standbys = "0" }, "no standby is streaming"},
		{"a machine with no Postgres container at all", func(f *fakeHost) { f.running, f.container = false, "" }, "has no Postgres container"},
	} {
		t.Run("refuses, changing nothing, on "+c.name, func(t *testing.T) {
			m, f, out := aPrimary(t)
			c.change(f)
			wantRefusal(t, StepDown(m, nil), f, c.says)
			if strings.Contains(out.String(), "promote --after") {
				t.Errorf("output names a promotion:\n%s", out)
			}
		})
	}
}

func TestRejoin(t *testing.T) {
	clusterIsThere := func(t *testing.T, f *fakeHost) bool {
		t.Helper()
		_, err := os.Stat(f.cluster())
		return err == nil
	}
	movedAside := func(t *testing.T, f *fakeHost) bool {
		t.Helper()
		aside, _ := filepath.Glob(f.path("postgresql-18-before-rejoin-*"))
		return len(aside) == 1 && !clusterIsThere(t, f)
	}

	t.Run("makes a cleanly stopped cluster follow the promoted machine in place", func(t *testing.T) {
		m, f, out := aReplacedPrimary(t)
		if err := Rejoin(m, []string{"a"}); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f,
			"take deploy lock",
			"peer: CREATE_REPLICATION_SLOT machine_b PHYSICAL (RESERVE_WAL)",
			"write standby settings",
			"start",
			"psql: SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name IN ('machine_a') AND NOT active")
		if !f.secretInEnv {
			t.Error("the replication password never reached a command's environment")
		}
		if !clusterIsThere(t, f) {
			t.Error("the cluster was moved")
		}
		if !strings.Contains(out.String(), "follows machine a's in place") {
			t.Errorf("output:\n%s", out)
		}
	})

	t.Run("uses a slot the new primary already has", func(t *testing.T) {
		m, f, _ := aReplacedPrimary(t)
		f.peerSlot = "physical|0/7000000|4"
		if err := Rejoin(m, []string{"a"}); err != nil {
			t.Fatal(err)
		}
		for _, c := range f.calls {
			if strings.HasPrefix(c, "peer:") {
				t.Errorf("changed a slot: %s", c)
			}
		}
	})

	t.Run("drops and creates anew a slot that fell behind its cap", func(t *testing.T) {
		m, f, _ := aReplacedPrimary(t)
		f.peerSlot = "physical||"
		if err := Rejoin(m, []string{"a"}); err != nil {
			t.Fatal(err)
		}
		if got, want := f.calls[1:3], []string{"peer: DROP_REPLICATION_SLOT machine_b", "peer: CREATE_REPLICATION_SLOT machine_b PHYSICAL (RESERVE_WAL)"}; !reflect.DeepEqual(got, want) {
			t.Errorf("slot calls = %q, want %q", got, want)
		}
	})

	t.Run("stops an old primary that Docker started again, then follows in place", func(t *testing.T) {
		m, f, _ := aReplacedPrimary(t)
		f.running, f.standbys = true, "0"
		if err := Rejoin(m, []string{"a"}); err != nil {
			t.Fatal(err)
		}
		if got, want := f.calls[:2], []string{"take deploy lock", "stop"}; !reflect.DeepEqual(got, want) {
			t.Errorf("first calls = %q, want %q", got, want)
		}
		if !f.running || !f.inRecovery {
			t.Error("Postgres does not run as a standby")
		}
	})

	t.Run("moves aside a cluster that does not start streaming, and copies the new primary's", func(t *testing.T) {
		m, f, out := aReplacedPrimary(t)
		f.receiver = ""
		if err := Rejoin(m, []string{"a"}); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f,
			"take deploy lock",
			"peer: CREATE_REPLICATION_SLOT machine_b PHYSICAL (RESERVE_WAL)",
			"write standby settings",
			"start",
			"stop",
			"mv 18",
			"seed a",
			"psql: SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name IN ('machine_a') AND NOT active")
		if !movedAside(t, f) {
			t.Error("the cluster was not moved aside")
		}
		if !strings.Contains(out.String(), "before-rejoin-20261223T100000Z") {
			t.Errorf("output does not say where the old cluster is:\n%s", out)
		}
	})

	for _, c := range []struct {
		name   string
		change func(*fakeHost)
	}{
		{"a primary that crashed", func(f *fakeHost) { f.clusterState = "in production" }},
		{"a cluster of another lineage than the new primary's", func(f *fakeHost) { f.clusterSystem = anotherSystem }},
	} {
		t.Run("copies without trying in place for "+c.name, func(t *testing.T) {
			m, f, _ := aReplacedPrimary(t)
			c.change(f)
			if err := Rejoin(m, []string{"a"}); err != nil {
				t.Fatal(err)
			}
			if got, want := f.calls[:3], []string{"take deploy lock", "mv 18", "seed a"}; !reflect.DeepEqual(got, want) {
				t.Errorf("first calls = %q, want %q", got, want)
			}
			if !movedAside(t, f) {
				t.Error("the cluster was not moved aside")
			}
		})
	}

	t.Run("says where the old cluster is when the copy fails", func(t *testing.T) {
		m, f, _ := aReplacedPrimary(t)
		f.clusterState, f.fail["seed"] = "in production", true
		err := Rejoin(m, []string{"a"})
		if err == nil || !strings.Contains(err.Error(), "before-rejoin-") || !strings.Contains(err.Error(), "seed-postgres-standby.sh a") {
			t.Errorf("error = %v", err)
		}
	})

	t.Run("only drops the leftover slot on a machine that streams already", func(t *testing.T) {
		m, f, out := aReplacedPrimary(t)
		f.running, f.inRecovery = true, true
		if err := Rejoin(m, []string{"a"}); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f, "psql: SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name IN ('machine_a') AND NOT active")
		if !strings.Contains(out.String(), "streams from machine a already") {
			t.Errorf("output:\n%s", out)
		}
	})

	for _, c := range []struct {
		name   string
		change func(*fakeHost)
		args   []string
		says   string
	}{
		{"a machine without the runtime role", func(f *fakeHost) { f.conf(false) }, []string{"a"}, "FILONE_ACTIVE_ROLE is not true"},
		{"a machine that publishes no Postgres to its peers", func(f *fakeHost) { f.machine("b", "") }, []string{"a"}, "not on the Postgres peer link"},
		{"this machine named as the one to follow", func(*fakeHost) {}, []string{"b"}, "this is machine b"},
		{"a letter that is no machine on the Postgres peer link", func(*fakeHost) {}, []string{"c"}, "machine c publishes no Postgres"},
		// "machine-a" is a name, not a machine's letter.
		{"something that is no letter", func(*fakeHost) {}, []string{"machine-a"}, "pass the letter of the machine to follow"},
		{"the machine that holds the active role", func(f *fakeHost) { f.holdsRole = true }, []string{"a"}, "holds the active role"},
		{"a machine whose OpenBao was not rejoined as a non-voter", func(f *fakeHost) { f.nonVoter(false) }, []string{"a"}, "appliancectl openbao rejoin a"},
		{"a new primary whose Postgres does not answer", func(f *fakeHost) { f.peerAnswers = false }, []string{"a"}, "machine a's Postgres does not answer"},
		{"a primary that a standby still streams from", func(f *fakeHost) { f.running = true }, []string{"a"}, "the primary is here"},
	} {
		t.Run("refuses, changing nothing, on "+c.name, func(t *testing.T) {
			m, f, _ := aReplacedPrimary(t)
			c.change(f)
			wantRefusal(t, Rejoin(m, c.args), f, c.says)
			if !clusterIsThere(t, f) {
				t.Error("the cluster was moved")
			}
		})
	}

	for _, c := range []struct {
		name   string
		change func(*fakeHost)
		says   string
	}{
		{"an OpenBao without the replication password", func(f *fakeHost) { f.password = "" }, "OpenBao has no filone/postgres#replication_password"},
		{"a new primary that does not say which cluster it is", func(f *fakeHost) { f.peerIdentity = "" }, "did not say which cluster"},
		{"the other machine still on this cluster's timeline, so never promoted", func(f *fakeHost) { f.peerIdentity = anySystem + "|3|0/6000100|" }, "has not been promoted"},
	} {
		t.Run("refuses, with nothing but the lock taken, on "+c.name, func(t *testing.T) {
			m, f, _ := aReplacedPrimary(t)
			c.change(f)
			err := Rejoin(m, []string{"a"})
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("error = %v, want one that says %q", err, c.says)
			}
			wantCalls(t, f, "take deploy lock")
			if !clusterIsThere(t, f) {
				t.Error("the cluster was moved")
			}
		})
	}
}
