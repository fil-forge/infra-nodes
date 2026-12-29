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
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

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
	receiver     string // pg_stat_wal_receiver's status once this Postgres runs as a standby; empty for no row

	clusterState    string // pg_controldata's cluster state while stopped
	clusterSystem   string
	clusterTimeline string

	peerAnswers  bool     // the other machine's Postgres port answers
	journal      []string // lines sent to the machine's journal
	peerIdentity string   // IDENTIFY_SYSTEM's row there; empty when it refuses
	peerSlot     string   // READ_REPLICATION_SLOT's row there

	holdsRole bool
	baoLeads  bool
	password  string // the replication role's, in OpenBao

	fail map[string]bool // a call that fails: read, promote, reload, stop, start, seed

	withoutSocket bool // its container was made before the platform bound the socket
	oldCheckout   bool // the checkout's platform does not bind it either
	promotesLate  bool // pg_promote promotes after this stopped waiting for it
	refusal       error
	losesDocker   bool // Docker stops answering which container runs, once Postgres was started
	crashes       bool // Postgres ends right after it was started
	asked         bool // the new primary was asked which cluster it is, the last question before the copy
	// What changes at a lookup of the running container: once the lock is taken,
	// or once the new primary was asked.
	losesDockerAtLock, losesDockerLate, startsAgain bool

	calls    []string
	lockSeen bool
	settings string // what a standby's settings were written from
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

func (f *fakeHost) answer(c node.Command) node.Result {
	line := filepath.Base(c.Name) + " " + strings.Join(c.Args, " ")
	if strings.Contains(line, anySecret) {
		f.t.Errorf("a secret reached a command line: %s", c.Name)
	}
	switch {
	case strings.HasPrefix(line, "mv "):
		f.call("mv %s", filepath.Base(c.Args[0]))
		if err := os.Rename(c.Args[0], c.Args[1]); err != nil {
			return node.Result{Stderr: err.Error(), Code: 1}
		}
		return node.Result{}
	case strings.HasPrefix(line, "seed-postgres-standby.sh "):
		f.call("seed %s", c.Args[0])
		if f.fail["seed"] {
			return node.Result{Code: 1}
		}
		f.running, f.inRecovery, f.receiver = true, true, "streaming"
		return node.Result{}
	case strings.HasPrefix(line, "docker compose ") && !strings.HasSuffix(line, " config --no-interpolate --format json"):
		if !strings.HasSuffix(line, " --env-file "+f.path("run/fil-one/secrets/openbao.env")+
			" --env-file "+f.path("run/fil-one/secrets/platform.env")+" up --no-start --no-deps --force-recreate postgres") {
			f.t.Errorf("ran %s", line)
		}
		f.call("recreate container")
		if f.fail["recreate"] {
			return node.Result{Code: 1}
		}
		f.container, f.withoutSocket = "a-new-postgres-container", f.oldCheckout
		return node.Result{}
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
	if !stopped {
		_, err := os.Stat(d.path("run/fil-one/deploy.lock"))
		if d.losesDockerAtLock && err == nil || d.losesDockerLate && d.asked {
			return "", errors.New("Docker does not answer")
		}
		d.running = d.running || d.startsAgain && d.asked
	}
	if d.losesDocker && !stopped && slices.Contains(d.calls, "start") {
		return "", errors.New("Docker does not answer")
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

func (d docker) MountSources(container string) ([]string, error) {
	d.isPostgres(container)
	if d.withoutSocket {
		return []string{d.path("postgresql")}, nil
	}
	return []string{d.path("postgresql"), d.path("run/fil-one/postgres")}, nil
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

func (d docker) Start(container string) error {
	d.isPostgres(container)
	d.call("start")
	if d.fail["start"] {
		return errors.New("cannot start container")
	}
	d.running = !d.crashes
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
	case "sh":
		d.call("write standby settings")
		if want := []string{d.cluster() + ":/cluster"}; !reflect.DeepEqual(run.Binds, want) {
			d.t.Errorf("wrote the settings with %q", run.Binds)
		}
		d.settings = strings.Join(run.Env, "\n")
		d.inRecovery, d.clusterState = true, "shut down in recovery"
		return "", nil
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
	case strings.Contains(statement, "pg_stat_wal_receiver"):
		if p.receiver == "" {
			return nil, nil
		}
		return []string{p.receiver}, nil
	}
	p.call("query: %s", statement)
	return nil, nil
}

func (p postgres) Replicate(address, password, command string) ([]string, error) {
	if address != "10.0.0.1" || password != anySecret {
		p.t.Errorf("asked %s, with the right password: %t", address, password == anySecret)
	}
	switch {
	case command == "IDENTIFY_SYSTEM":
		p.asked = true
		if p.peerIdentity == "" {
			return nil, errors.New("no pg_hba.conf entry")
		}
		return strings.Split(p.peerIdentity, "|"), nil
	case command == "READ_REPLICATION_SLOT machine_b":
		return strings.Split(p.peerSlot, "|"), nil
	}
	p.call("peer: %s", command)
	return nil, nil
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
		pastPosition: true, baoLeads: true, password: anySecret, fail: map[string]bool{}, owners: map[string][2]int{},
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

func TestStandbySettings(t *testing.T) {
	const awkward = `any 'pass\word`
	settings := standbySettings("192.0.2.10", awkward, "machine_b")
	// The password is quoted for libpq, then the whole for postgresql.conf.
	want := `primary_conninfo = 'host=192.0.2.10 port=5432 user=replicator password=''any \\''pass\\\\word'' ` +
		`application_name=machine_b sslmode=verify-ca sslrootcert=/etc/postgres-tls/peers.crt'` + "\nprimary_slot_name = 'machine_b'\n"
	for name, c := range map[string]struct{ before, kept string }{
		"no settings yet": {},
		"another primary's settings": {
			before: "work_mem = '8MB'\nprimary_conninfo = 'host=192.0.2.99'\nprimary_slot_name='any'\n", kept: "work_mem = '8MB'\n"},
		"nothing but another primary's": {before: "primary_conninfo = 'host=192.0.2.99'\n"},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := t.TempDir()
			auto := filepath.Join(cluster, "postgresql.auto.conf")
			if c.before != "" {
				if err := os.WriteFile(auto, []byte(c.before), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			script := exec.Command("/bin/sh", "-c", strings.ReplaceAll(writeStandbySettings, "/cluster", cluster))
			script.Env = append(os.Environ(), "STANDBY_SETTINGS="+settings)
			if output, err := script.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, output)
			}
			content, err := os.ReadFile(auto)
			if err != nil {
				t.Fatal(err)
			}
			if string(content) != c.kept+want {
				t.Errorf("wrote\n%s\nwant\n%s", content, c.kept+want)
			}
			entries, _ := os.ReadDir(cluster)
			var modes []string
			for _, entry := range entries {
				info, _ := entry.Info()
				modes = append(modes, fmt.Sprint(entry.Name(), " ", info.Mode()))
			}
			if want := []string{"postgresql.auto.conf -rw-------", "standby.signal -rw-------"}; !reflect.DeepEqual(modes, want) {
				t.Errorf("left %q, want %q", modes, want)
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
			"query: SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name IN ('machine_a') AND NOT active")
		if want := "STANDBY_SETTINGS=primary_conninfo = 'host=10.0.0.1 port=5432 user=replicator password=''" + anySecret +
			"'' application_name=machine_b sslmode=verify-ca sslrootcert=/etc/postgres-tls/peers.crt'\nprimary_slot_name = 'machine_b'"; f.settings != want {
			t.Error("the standby's settings are not the new primary's address, the replication role and this machine's slot")
		}
		if !clusterIsThere(t, f) {
			t.Error("the cluster was moved")
		}
		if !strings.Contains(out.String(), "follows machine a's in place") {
			t.Errorf("output:\n%s", out)
		}
	})

	t.Run("makes a container without the socket anew, never starting the old one", func(t *testing.T) {
		m, f, _ := aReplacedPrimary(t)
		f.withoutSocket = true
		if err := Rejoin(m, []string{"a"}); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f,
			"take deploy lock",
			"recreate container",
			"peer: CREATE_REPLICATION_SLOT machine_b PHYSICAL (RESERVE_WAL)",
			"write standby settings",
			"start",
			"query: SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name IN ('machine_a') AND NOT active")
	})

	for _, c := range []struct {
		name   string
		change func(*fakeHost)
		says   string
	}{
		{"it cannot be made anew", func(f *fakeHost) { f.fail["recreate"] = true }, "docker compose says why above"},
		{"the checkout does not bind the socket", func(f *fakeHost) { f.oldCheckout = true }, "Do not deploy it"},
	} {
		t.Run("starts and moves nothing for a container without the socket when "+c.name, func(t *testing.T) {
			m, f, _ := aReplacedPrimary(t)
			f.withoutSocket = true
			c.change(f)
			err := Rejoin(m, []string{"a"})
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("error = %v, want one that says %q", err, c.says)
			}
			wantCalls(t, f, "take deploy lock", "recreate container")
			if !clusterIsThere(t, f) {
				t.Error("the cluster was moved")
			}
		})
	}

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
			"query: SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name IN ('machine_a') AND NOT active")
		if !movedAside(t, f) {
			t.Error("the cluster was not moved aside")
		}
		if !strings.Contains(out.String(), "before-rejoin-20261223T100000Z") {
			t.Errorf("output does not say where the old cluster is:\n%s", out)
		}
	})

	t.Run("moves nothing when Docker does not say whether the Postgres that does not stream still runs", func(t *testing.T) {
		m, f, _ := aReplacedPrimary(t)
		f.receiver, f.losesDocker = "", true
		err := Rejoin(m, []string{"a"})
		const says = "whether the Postgres that does not stream still runs, so nothing was moved: could not ask Docker for the Postgres container: Docker does not answer"
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("error = %v, want one that says %q", err, says)
		}
		wantCalls(t, f,
			"take deploy lock",
			"peer: CREATE_REPLICATION_SLOT machine_b PHYSICAL (RESERVE_WAL)",
			"write standby settings",
			"start")
		if !clusterIsThere(t, f) {
			t.Errorf("the cluster was moved aside while Postgres runs: %t", f.running)
		}
	})

	t.Run("copies the new primary's cluster when the Postgres it started has ended by itself", func(t *testing.T) {
		m, f, _ := aReplacedPrimary(t)
		f.receiver, f.crashes = "", true
		if err := Rejoin(m, []string{"a"}); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f,
			"take deploy lock",
			"peer: CREATE_REPLICATION_SLOT machine_b PHYSICAL (RESERVE_WAL)",
			"write standby settings",
			"start",
			"mv 18",
			"seed a",
			"query: SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name IN ('machine_a') AND NOT active")
		if !movedAside(t, f) {
			t.Error("the cluster was not moved aside")
		}
	})

	t.Run("stops a Postgres that a deploy started while it waited for the lock", func(t *testing.T) {
		m, f, out := aReplacedPrimary(t)
		if err := os.MkdirAll(f.path("run/fil-one"), 0o700); err != nil {
			t.Fatal(err)
		}
		deploy, err := os.Create(f.path("run/fil-one/deploy.lock"))
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(deploy.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		m.Sleep = func(time.Duration) {
			if !f.lockSeen {
				f.running = true
				deploy.Close()
			}
		}
		if err := Rejoin(m, []string{"a"}); err != nil {
			t.Fatal(err)
		}
		wantCalls(t, f,
			"take deploy lock",
			"stop",
			"peer: CREATE_REPLICATION_SLOT machine_b PHYSICAL (RESERVE_WAL)",
			"write standby settings",
			"start",
			"query: SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name IN ('machine_a') AND NOT active")
		if !strings.Contains(out.String(), "stopping the Postgres that runs here") {
			t.Errorf("output:\n%s", out)
		}
	})

	for _, c := range []struct {
		name   string
		change func(*fakeHost)
		says   string
	}{
		{"a Postgres that something started since", func(f *fakeHost) { f.startsAgain = true }, "runs again in container " + anyContainerID},
		{"a Docker that does not say what runs", func(f *fakeHost) { f.losesDockerLate = true }, "Docker does not answer"},
	} {
		t.Run("refuses to move the cluster aside under "+c.name, func(t *testing.T) {
			m, f, _ := aReplacedPrimary(t)
			// Straight to the copy.
			f.clusterState = "in production"
			c.change(f)
			err := Rejoin(m, []string{"a"})
			if err == nil || !strings.Contains(err.Error(), c.says) || !strings.Contains(err.Error(), "nothing was moved") {
				t.Errorf("error = %v, want one that says %q", err, c.says)
			}
			wantCalls(t, f, "take deploy lock")
			if !clusterIsThere(t, f) {
				t.Error("the cluster was moved")
			}
		})
	}

	t.Run("moves nothing when Docker does not say what runs once the lock is taken", func(t *testing.T) {
		m, f, _ := aReplacedPrimary(t)
		f.losesDockerAtLock = true
		err := Rejoin(m, []string{"a"})
		if err == nil || !strings.Contains(err.Error(), "Docker does not answer") {
			t.Errorf("error = %v", err)
		}
		wantCalls(t, f, "take deploy lock")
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
		wantCalls(t, f, "query: SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name IN ('machine_a') AND NOT active")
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

// Rejoin's copy path runs the checkout's seed script with the letter of the
// machine to replicate from.
func TestTheSeedScriptRejoinRunsIsInTheCheckout(t *testing.T) {
	script := filepath.Join("..", "..", "..", "scripts", "host", "seed-postgres-standby.sh")
	info, err := os.Stat(script)
	if err != nil {
		t.Fatalf("rejoin runs %s: %v", script, err)
	}
	if info.Mode()&0o111 == 0 {
		t.Errorf("%s is not executable", script)
	}
	content, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "seed-postgres-standby.sh <letter of the machine to replicate from>") {
		t.Errorf("%s does not say that it takes the letter of the machine to replicate from", script)
	}
}
