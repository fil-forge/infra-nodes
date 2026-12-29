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

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

const (
	anySecret      = "any-replication-secret"
	anySystem      = "7000000000000000001"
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

	clusterState    string // pg_controldata's cluster state while stopped
	clusterSystem   string
	clusterTimeline string

	peerAnswers bool     // the other machine's Postgres port answers
	journal     []string // lines sent to the machine's journal

	holdsRole bool
	baoLeads  bool

	fail map[string]bool // a call that fails: read, promote, reload, stop, start, seed

	promotesLate bool // pg_promote promotes after this stopped waiting for it
	refusal      error

	calls    []string
	lockSeen bool
	owners   map[string][2]int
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

func (f *fakeHost) answer(c node.Command) node.Result {
	line := filepath.Base(c.Name) + " " + strings.Join(c.Args, " ")
	if strings.Contains(line, anySecret) {
		f.t.Errorf("a secret reached a command line: %s", c.Name)
	}
	switch {
	case strings.HasPrefix(line, "docker compose "):
		return node.Result{Stdout: fmt.Sprintf(`{"services":{"postgres":{"volumes":[{"source":%q,"target":"/var/lib/postgresql"}]}}}`, f.path("postgresql"))}
	}
	f.t.Fatalf("unexpected command: %s", line)
	return node.Result{}
}

// docker answers for the Postgres container; a call of another command panics.
type docker struct {
	node.Docker
	*fakeHost
}

func (d docker) ServiceContainer(project, service string, stopped bool) (string, error) {
	if project != "filone-platform" || service != "postgres" {
		d.t.Errorf("asked for %s of %s", service, project)
	}
	if d.running || stopped {
		return d.container, nil
	}
	return "", nil
}

func (d docker) isPostgres(container string) {
	d.t.Helper()
	if container != d.container {
		d.t.Errorf("named the container %q", container)
	}
}

func (d docker) Image(container string) (string, error) {
	d.isPostgres(container)
	return anyImage, nil
}

func (d docker) StopWithin(container string, seconds int) error {
	d.isPostgres(container)
	if seconds != 120 {
		d.t.Errorf("gave Postgres %d seconds to stop", seconds)
	}
	d.call("stop")
	if d.fail["stop"] {
		return errors.New("cannot stop container")
	}
	d.running = false
	return nil
}

func (d docker) RunOneOff(run node.OneOff) (string, error) {
	if run.Image != anyImage || run.User != "999:999" {
		d.t.Errorf("ran %s as %s", run.Image, run.User)
	}
	if strings.Contains(strings.Join(run.Args, " "), anySecret) {
		d.t.Error("a secret reached a command line")
	}
	switch run.Program {
	case "pg_controldata":
		if want := []string{d.cluster() + ":/cluster:ro"}; !reflect.DeepEqual(run.Binds, want) || !reflect.DeepEqual(run.Env, []string{"LC_ALL=C"}) {
			d.t.Errorf("read the control file with %q and %q", run.Binds, run.Env)
		}
		state := d.clusterState
		if d.running {
			state = "in production"
		}
		return "Database system identifier:           " + d.clusterSystem + "\n" +
			"Database cluster state:               " + state + "\n" +
			"Latest checkpoint location:           " + anyPosition + "\n" +
			"Latest checkpoint's TimeLineID:       " + d.clusterTimeline + "\n", nil
	}
	d.t.Errorf("ran %s", run.Program)
	return "", errors.New("no such program")
}

// postgres answers for this machine's Postgres and the other one's.
type postgres struct{ *fakeHost }

func (p postgres) Query(statement string, limit time.Duration) ([]string, error) {
	promotes := strings.Contains(statement, "pg_promote")
	if want := map[bool]time.Duration{true: 90 * time.Second, false: node.StatementLimit}[promotes]; limit != want {
		p.t.Errorf("gave %q %s", statement, limit)
	}
	if !p.running {
		return nil, errors.New("connect: no such file or directory")
	}
	switch {
	case strings.Contains(statement, "pg_is_in_recovery"):
		if p.fail["read"] {
			return nil, errors.New("FATAL: the database system is starting up (SQLSTATE 57P03)")
		}
		if p.inRecovery {
			return []string{"t", p.received, p.replayed, p.timeline}, nil
		}
		return []string{"f", "", "", p.timeline}, nil
	case strings.Contains(statement, "pg_last_wal_receive_lsn() >"):
		p.call("query: %s", statement)
		return []string{map[bool]string{true: "t", false: "f"}[p.pastPosition]}, nil
	case promotes:
		p.call("query: %s", statement)
		if p.refusal != nil {
			return nil, p.refusal
		}
		if p.promotesLate {
			p.inRecovery = false
			return nil, fmt.Errorf("timeout: %w", context.DeadlineExceeded)
		}
		if p.fail["promote"] {
			return []string{"f"}, nil
		}
		p.inRecovery = false
		return []string{"t"}, nil
	case strings.Contains(statement, "pg_reload_conf"):
		p.call("query: %s", statement)
		if p.fail["reload"] {
			return nil, errors.New("FATAL: terminating connection due to administrator command (SQLSTATE 57P01)")
		}
		return []string{"t"}, nil
	case strings.Contains(statement, "pg_stat_replication"):
		return []string{p.standbys}, nil
	}
	p.call("query: %s", statement)
	return nil, nil
}

func (p postgres) Replicate(address, password, command string) ([]string, error) {
	p.call("peer: %s", command)
	return nil, nil
}

// bao is this machine's OpenBao API.
func (f *fakeHost) bao(w http.ResponseWriter, r *http.Request) {
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/sys/leader":
		fmt.Fprintf(w, `{"is_self":%t}`, f.baoLeads)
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
		pastPosition: true, baoLeads: true, fail: map[string]bool{}, owners: map[string][2]int{},
	}
	f.conf(true)
	f.write("etc/fil-one/bao-token", "host-token\n")
	f.write("etc/fil-one/seal-token", "seal-token\n")
	f.write("checkout/nodes/staging/test/node.env", "FILONE_NODE=staging/test\n")
	f.machine("a", "10.0.0.1")
	f.machine("b", "10.0.0.2")
	f.write("postgresql/18/docker/PG_VERSION", "18\n")

	out := &bytes.Buffer{}
	h := node.New()
	run := h.Run
	h.Root, h.BaoToken, h.Out, h.Err = f.root, "", out, out
	h.Euid = func() int { return 0 }
	h.Chown = func(path string, uid, gid int) error { f.owners[path] = [2]int{uid, gid}; return nil }
	h.Sleep = func(time.Duration) {}
	h.Now = func() time.Time { return time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC) }
	h.Device = func(path string) (uint64, error) {
		if path == "/" {
			return 1, nil
		}
		return 2, nil
	}
	h.Docker, h.Systemd, h.Postgres = docker{fakeHost: f}, systemd{fakeHost: f}, postgres{f}
	bao := httptest.NewServer(http.HandlerFunc(f.bao))
	t.Cleanup(bao.Close)
	h.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "unix" || address != f.path("run/fil-one/bao/api.sock") {
			return nil, fmt.Errorf("%s %s does not answer", network, address)
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", bao.Listener.Addr().String())
	}
	h.Answers = func(string, string) bool { return f.peerAnswers }
	h.Journal = func(message string) error {
		if f.fail["journal"] {
			return errors.New("the journal is down")
		}
		f.journal = append(f.journal, message)
		return nil
	}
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
			"query: SELECT pg_promote(true, 60)",
			"query: ALTER SYSTEM RESET synchronous_standby_names",
			"query: SELECT pg_reload_conf()")
		if got, want := record(t, f), "2026-12-23T10:00:00Z machine b promoted: received 0/5000060, replayed 0/5000060, timeline 3\n"; got != want {
			t.Errorf("record = %q, want %q", got, want)
		}
		for _, says := range []string{"received 0/5000060, replayed 0/5000060", "appliancectl active-role resume", "commits without its standby"} {
			if !strings.Contains(out.String(), says) {
				t.Errorf("output lacks %q:\n%s", says, out)
			}
		}
	})

	t.Run("sends where the standby stood to the journal, which leaves the machine", func(t *testing.T) {
		m, f, _ := aStandby(t)
		if err := Promote(m, nil); err != nil {
			t.Fatal(err)
		}
		want := []string{"postgres promote: machine b promoted: received 0/5000060, replayed 0/5000060, timeline 3"}
		if !reflect.DeepEqual(f.journal, want) {
			t.Errorf("journal = %q, want %q", f.journal, want)
		}
	})

	t.Run("promotes with a warning when the journal does not take the record", func(t *testing.T) {
		m, f, out := aStandby(t)
		f.fail["journal"] = true
		if err := Promote(m, nil); err != nil {
			t.Fatal(err)
		}
		if got := record(t, f); !strings.Contains(got, "received 0/5000060") {
			t.Errorf("record = %q, want the positions", got)
		}
		if says := "warning: the record did not reach the journal (the journal is down)"; !strings.Contains(out.String(), says) {
			t.Errorf("output lacks %q:\n%s", says, out)
		}
	})

	t.Run("keeps /run/fil-one to root", func(t *testing.T) {
		m, f, _ := aStandby(t)
		dir := f.path("run/fil-one")
		// As Docker makes it for a container that binds a directory in it.
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := m.Init(); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if owner, set := f.owners[dir]; info.Mode().Perm() != 0o700 || !set || owner != [2]int{0, 0} {
			t.Errorf("mode %s, owner %v, set %t", info.Mode(), owner, set)
		}
	})

	t.Run("keeps the directory of Postgres's socket to Postgres and root", func(t *testing.T) {
		m, f, _ := aStandby(t)
		if err := os.MkdirAll(f.path("run/fil-one/postgres"), 0o775); err != nil {
			t.Fatal(err)
		}
		if err := Promote(m, nil); err != nil {
			t.Fatal(err)
		}
		dir := f.path("run/fil-one/postgres")
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 || f.owners[dir] != [2]int{999, 999} {
			t.Errorf("mode %s, owner %v", info.Mode(), f.owners[dir])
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
		wantCalls(t, f, "query: ALTER SYSTEM RESET synchronous_standby_names", "query: SELECT pg_reload_conf()")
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
		wantCalls(t, f, "take deploy lock", "query: SELECT pg_promote(true, 60)")
		if got := record(t, f); !strings.Contains(got, "received 0/5000060") {
			t.Errorf("record = %q", got)
		}
	})

	t.Run("does not know the outcome when Postgres does not answer in time, and a second run finds it", func(t *testing.T) {
		m, f, out := aStandby(t)
		f.promotesLate = true
		err := Promote(m, nil)
		if err == nil || !strings.Contains(err.Error(), "not known whether") || strings.Contains(err.Error(), "refused") {
			t.Errorf("error = %v", err)
		}
		f.calls = nil
		if err := Promote(m, nil); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f, "query: ALTER SYSTEM RESET synchronous_standby_names", "query: SELECT pg_reload_conf()")
		if !strings.Contains(out.String(), "is the primary already") {
			t.Errorf("output:\n%s", out)
		}
	})

	for _, refusal := range []error{
		&pgconn.PgError{Severity: "ERROR", Message: "recovery is not in progress"},
		&pgconn.ConnectError{Config: &pgconn.Config{}},
	} {
		t.Run(fmt.Sprintf("says that Postgres refused on a %T", refusal), func(t *testing.T) {
			m, f, _ := aStandby(t)
			f.refusal = refusal
			err := Promote(m, nil)
			if err == nil || !strings.Contains(err.Error(), "Postgres refused the promotion") {
				t.Errorf("error = %v", err)
			}
		})
	}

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
		wantCalls(t, f, "query: ALTER SYSTEM RESET synchronous_standby_names", "query: SELECT pg_reload_conf()")
	})

	t.Run("with a position, promotes once the standby has received past it", func(t *testing.T) {
		m, f, _ := aStandby(t)
		if err := Promote(m, []string{"--after", anyPosition}); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f,
			"query: SELECT pg_last_wal_receive_lsn() > '0/6000028'",
			"take deploy lock",
			"query: SELECT pg_promote(true, 60)",
			"query: ALTER SYSTEM RESET synchronous_standby_names",
			"query: SELECT pg_reload_conf()")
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
