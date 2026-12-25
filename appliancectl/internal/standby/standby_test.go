package standby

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
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/testcert"
)

// machine is machine b of a node with machines a and b, at documentation
// addresses (RFC 5737), as the command on it sees it. The fields a case does not
// set are a standby that is ready.
type machine struct {
	t    *testing.T
	root string
	host *node.Host
	out  bytes.Buffer
	now  time.Time

	active       bool   // filone-active.target runs
	claim        string // filone-claim.service's state
	roleEnforced bool   // FILONE_ACTIVE_ROLE in node.conf
	runsPostgres bool   // FILONE_POSTGRES in node.conf
	unmounted    bool   // the data directory is on the root disk

	row         []string // what Postgres answers
	postgresErr error
	asked       bool // Postgres was asked anything
	claims      bool // the machine opens its apps gate while the checks run
	sealed      bool
	baoDown     bool
	lookup      string // what OpenBao says about the host token; "" refuses it
	images      map[string]bool
	dockerDown  bool
	free        uint64 // GiB
	freeErr     error
	pool        node.Result // what zpool answers

	hangs   string // which of postgres, bao, docker and zpool never answers
	release chan struct{}
}

const (
	report      = "control/state/metrics/standby_readiness.prom"
	sealReport  = "control/state/metrics/seal_token_renew.prom"
	caddyReport = "control/state/metrics/caddy_certs.prom"
	peerCert    = "control/openbao-tls/openbao.crt"
	pulled      = "control/blob-sync-pulled"
	versions    = "checkout/nodes/staging/test/apps/versions.env"
	hostToken   = "any-host-token"
)

func newMachine(t *testing.T) *machine {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, root: root, now: time.Now(), claim: "inactive", roleEnforced: true, runsPostgres: true,
		row: []string{"t", "streaming"}, lookup: `{"data":{"ttl":259200}}`, free: 100,
		images:  map[string]bool{"any/piri:main@sha256:1": true, "any/ingot:main@sha256:1": true},
		pool:    node.Result{Stdout: "ONLINE\n"},
		release: make(chan struct{}),
	}
	m.write("checkout/nodes/staging/test/node.env", "FILONE_NODE=staging/test\n")
	m.addMachine("a", "192.0.2.10")
	m.addMachine("b", "192.0.2.20")
	m.write("etc/fil-one/bao-token", hostToken+"\n")
	m.write(versions, "PIRI_IMAGE=any/piri:main@sha256:1\n\nINGOT_IMAGE=any/ingot:main@sha256:1\n\nIMPORT_SERVICE_IMAGE=PLACEHOLDER\n")
	m.write("data/any", "")
	m.mount("zfs tank/filone/data")
	m.renewSealToken(time.Hour)
	m.reportCaddy("any.example.invalid", "1", 60*24*time.Hour, "another.example.invalid", "1", 30*24*time.Hour)
	// It expires an hour from now.
	_, pem, err := testcert.New("192.0.2.20")
	if err != nil {
		t.Fatal(err)
	}
	m.write(peerCert, pem)
	m.recordCopy(time.Minute)

	api := httptest.NewServer(http.HandlerFunc(m.bao))
	t.Cleanup(api.Close) // waits for the calls that hang
	t.Cleanup(func() { close(m.release) })
	h := node.New()
	run := h.Run
	// The check is about the host token, whatever the environment gives.
	h.Root, h.Out, h.Err, h.BaoToken = root, &m.out, &m.out, "another-token"
	h.Docker, h.Systemd, h.Postgres = docker{machine: m}, systemd{machine: m}, postgres{machine: m}
	h.Euid = func() int { return 0 }
	h.Chown = func(string, int, int) error { return nil }
	h.Now = func() time.Time { return m.now }
	h.Device = func(path string) (uint64, error) {
		if path == "/" || m.unmounted && path == m.path("data") {
			return 1, nil
		}
		return 2, nil
	}
	h.FreeBytes = func(path string) (uint64, error) {
		if path != m.path("data") {
			return 0, fmt.Errorf("asked for the free space of %s", path)
		}
		return m.free << 30, m.freeErr
	}
	h.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "unix" || address != m.path("run/fil-one/bao/api.sock") || m.baoDown {
			return nil, fmt.Errorf("%s %s does not answer", network, address)
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", api.Listener.Addr().String())
	}
	h.Run = func(command node.Command) node.Result {
		if command.Name == "bash" {
			return run(command) // reads the configuration
		}
		if line := strings.Join(append([]string{command.Name}, command.Args...), " "); line != "zpool list -H -o health tank" {
			return node.Result{Code: 127, Stderr: "unexpected command: " + line}
		}
		m.wait("zpool")
		return m.pool
	}
	m.host = h
	return m
}

func (m *machine) path(name string) string { return filepath.Join(m.root, name) }

func (m *machine) write(name, content string) {
	m.t.Helper()
	path := m.path(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) remove(name string) {
	m.t.Helper()
	if err := os.RemoveAll(m.path(name)); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) addMachine(letter, address string) {
	m.write("checkout/nodes/staging/test/machines/"+letter+"/machine.env", fmt.Sprintf(
		"FILONE_CONTROL_DIR=%s\nFILONE_DATA_DIR=%s\nOPENBAO_ADDRESS=%s\n", m.path("control"), m.path("data"), address))
}

// mount puts the data directory on a filesystem, given as its type and source.
func (m *machine) mount(filesystem string) {
	m.write("proc/self/mountinfo", fmt.Sprintf(
		"22 1 8:1 / / rw shared:1 - ext4 /dev/sda1 rw\n31 22 0:41 / %s rw shared:2 - %s rw\n", m.path("data"), filesystem))
}

// renewSealToken writes the seal token's report, as renew-seal-token.sh does.
func (m *machine) renewSealToken(ago time.Duration) { m.reportSealRenewal(1, ago) }

func (m *machine) reportSealRenewal(success int, ago time.Duration) {
	m.write(sealReport, fmt.Sprintf(`# HELP openbao_seal_token_renew_success Any help.
# TYPE openbao_seal_token_renew_success gauge
openbao_seal_token_renew_success %d
# HELP openbao_seal_token_renew_last_success_timestamp_seconds Any help.
# TYPE openbao_seal_token_renew_last_success_timestamp_seconds gauge
openbao_seal_token_renew_last_success_timestamp_seconds %d
`, success, m.now.Add(-ago).Unix()))
}

// reportCaddy writes the report of report-caddy-certs.sh for two hosts: whether the
// probe succeeded, and how long the certificate has left, or 0 for no date.
func (m *machine) reportCaddy(host1, probe1 string, left1 time.Duration, host2, probe2 string, left2 time.Duration) {
	content := "# HELP caddy_site_tls_probe_success Any help.\n# TYPE caddy_site_tls_probe_success gauge\n"
	content += fmt.Sprintf("caddy_site_tls_probe_success{host=%q} %s\ncaddy_site_tls_probe_success{host=%q} %s\n", host1, probe1, host2, probe2)
	for host, left := range map[string]time.Duration{host1: left1, host2: left2} {
		if left != 0 {
			content += fmt.Sprintf("caddy_site_tls_not_after_timestamp_seconds{host=%q} %d\n", host, m.now.Add(left).Unix())
		}
	}
	m.write(caddyReport, content)
}

// recordCopy records the start of the blob sync's last pass that succeeded.
func (m *machine) recordCopy(ago time.Duration) {
	m.write(pulled, m.now.Add(-ago).UTC().Format(time.RFC3339)+"\n")
}

func (m *machine) wait(who string) {
	if m.hangs == who {
		<-m.release
	}
}

func (m *machine) bao(w http.ResponseWriter, r *http.Request) {
	m.wait("bao")
	switch r.URL.Path {
	case "/v1/sys/seal-status":
		fmt.Fprintf(w, `{"sealed":%t}`, m.sealed)
	case "/v1/auth/token/lookup-self":
		if m.lookup == "" || r.Header.Get("X-Vault-Token") != hostToken {
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		fmt.Fprint(w, m.lookup)
	default:
		http.NotFound(w, r)
	}
}

type postgres struct {
	node.Postgres
	*machine
}

func (p postgres) Query(statement string, _ time.Duration) ([]string, error) {
	p.asked = true
	if p.claims {
		p.write("run/fil-one/gate/apps", "")
	}
	p.wait("postgres")
	if statement != "SELECT pg_is_in_recovery(), (SELECT status FROM pg_stat_wal_receiver)" {
		return nil, fmt.Errorf("unexpected statement: %s", statement)
	}
	return p.row, p.postgresErr
}

// A claim can complete while the checks run.
func TestCheckLeavesNoReportOnAMachineThatTookTheRoleMeanwhile(t *testing.T) {
	m := newMachine(t)
	m.write(report, "filone_standby_ready 1\n")
	m.sealed, m.claims = true, true
	if err := m.check(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.path(report)); !m.asked || !os.IsNotExist(err) || m.out.Len() != 0 {
		t.Errorf("ran the checks: %t, report: %v, printed %q", m.asked, err, m.out.String())
	}
}

type docker struct {
	node.Docker
	*machine
}

func (d docker) HasImage(image string) (bool, error) {
	d.wait("docker")
	if d.dockerDown {
		return false, errors.New("Cannot connect to the Docker daemon")
	}
	return d.images[image], nil
}

type systemd struct {
	node.Systemd
	*machine
}

func (s systemd) IsActive(unit string) bool { return unit == node.ActiveTarget && s.active }

func (s systemd) ActiveState(unit string) string {
	if unit != "filone-claim.service" {
		return ""
	}
	return s.claim
}

func (m *machine) check() error {
	m.t.Helper()
	m.write("etc/fil-one/node.conf", fmt.Sprintf(
		"FILONE_NODE=staging/test\nFILONE_CHECKOUT=%s\nFILONE_MACHINE=b\nFILONE_ACTIVE_ROLE=%t\nFILONE_POSTGRES=%t\n",
		m.path("checkout"), m.roleEnforced, m.runsPostgres))
	return Check(m.host)
}

func (m *machine) readReport() string {
	m.t.Helper()
	content, err := os.ReadFile(m.path(report))
	if err != nil {
		m.t.Fatal(err)
	}
	return string(content)
}

var allChecks = []string{"postgres_streaming", "openbao_unsealed", "tokens", "images", "certificates", "storage", "blob_copy"}

// makeReport is the report of a standby on which the named checks fail.
func makeReport(names []string, failing ...string) string {
	ready := 1
	var lines string
	for _, name := range names {
		value := 1
		for _, failed := range failing {
			if name == failed {
				value, ready = 0, 0
			}
		}
		lines += fmt.Sprintf("filone_standby_check_ok{check=%q} %d\n", name, value)
	}
	return fmt.Sprintf(`# HELP filone_standby_ready Whether this machine, which does not hold the active role, could take it: 1 when every check passes.
# TYPE filone_standby_ready gauge
filone_standby_ready %d
# HELP filone_standby_check_ok Whether one check of a standby's readiness passes.
# TYPE filone_standby_check_ok gauge
%s`, ready, lines)
}

func TestCheckReportsAReadyStandbyAndPrintsNothing(t *testing.T) {
	m := newMachine(t)
	if err := m.check(); err != nil {
		t.Fatal(err)
	}
	if got, want := m.readReport(), makeReport(allChecks); got != want {
		t.Errorf("reported\n%s\nnot\n%s", got, want)
	}
	if m.out.Len() != 0 {
		t.Errorf("printed %q", m.out.String())
	}
	if info, err := os.Stat(m.path(report)); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("the report is %v (%v), and Alloy has to read it", info, err)
	}
}

func TestEachCheckSaysWhatItFound(t *testing.T) {
	m := newMachine(t)
	if err := m.check(); err != nil {
		t.Fatal(err)
	}
	when := func(moment time.Time) string { return moment.UTC().Format(time.RFC3339) }
	want := []result{
		{"postgres_streaming", true, "streaming from the primary"},
		{"openbao_unsealed", true, "unsealed"},
		{"tokens", true, "the host token has 72h0m0s left, and the seal token was renewed at " + when(m.now.Add(-time.Hour))},
		{"images", true, "all 2 pinned images are here"},
		{"certificates", true, "2 hostnames, the first certificate expires at " + when(m.now.Add(30*24*time.Hour))},
		{"storage", true, "100 GiB free, and the ZFS pool tank is ONLINE"},
		{"blob_copy", true, "complete up to " + when(m.now.Add(-time.Minute))},
	}
	got := runChecks(m.host)
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Errorf("found\n%+v\nnot\n%+v", got, want)
	}
}

func TestCheckPassesWith(t *testing.T) {
	for name, change := range map[string]func(*machine){
		"a host token that never expires":          func(m *machine) { m.lookup = `{"data":{"creation_ttl":0,"expire_time":null,"ttl":0}}` },
		"a host token with just over a day left":   func(m *machine) { m.lookup = `{"data":{"ttl":86401}}` },
		"a seal token renewed just under 48 h ago": func(m *machine) { m.renewSealToken(48*time.Hour - time.Minute) },
		"a Caddy report just under an hour old":    func(m *machine) { m.age(caddyReport, 59*time.Minute) },
		"a claim of the role that failed":          func(m *machine) { m.claim = "failed" },
		"times half a minute ahead of the clock": func(m *machine) {
			m.renewSealToken(-30 * time.Second)
			m.age(caddyReport, -30*time.Second)
			m.recordCopy(-30 * time.Second)
		},
		"a blob copy just under 15 minutes behind": func(m *machine) { m.recordCopy(14 * time.Minute) },
		"blobs of its own, since it ran the apps after its last pull": func(m *machine) {
			m.recordCopy(time.Hour)
			m.write("control/active-role-claimed", "")
			claimed := m.now.Add(time.Hour)
			if err := os.Chtimes(m.path("control/active-role-claimed"), claimed, claimed); err != nil {
				m.t.Fatal(err)
			}
		},
		"free space at the reserve of the blob sync": func(m *machine) { m.free = 50 },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			change(m)
			if err := m.check(); err != nil {
				t.Fatal(err)
			}
			if got, want := m.readReport(), makeReport(allChecks); got != want {
				t.Errorf("printed %q and reported\n%s\nnot\n%s", m.out.String(), got, want)
			}
		})
	}
}

func (m *machine) age(name string, old time.Duration) {
	m.t.Helper()
	when := m.now.Add(-old)
	if err := os.Chtimes(m.path(name), when, when); err != nil {
		m.t.Fatal(err)
	}
}

func TestCheckFailsOneCheckAlone(t *testing.T) {
	const day = 24 * time.Hour
	for name, test := range map[string]struct {
		check  string
		change func(*machine)
		reason string
	}{
		"Postgres does not answer": {"postgres_streaming",
			func(m *machine) { m.postgresErr = errors.New("failed to connect:\n\tno such file") },
			"Postgres does not answer: failed to connect: no such file"},
		"Postgres returns no row": {"postgres_streaming", func(m *machine) { m.row = nil }, "Postgres does not answer: it returned no row"},
		"Postgres is a primary":   {"postgres_streaming", func(m *machine) { m.row = []string{"f", ""} }, "Postgres is a primary, not a standby"},
		"no WAL receiver runs":    {"postgres_streaming", func(m *machine) { m.row = []string{"t", ""} }, "Postgres's WAL receiver is not running"},
		"the WAL receiver waits": {"postgres_streaming", func(m *machine) { m.row = []string{"t", "waiting"} },
			"Postgres's WAL receiver is waiting, not streaming"},

		"OpenBao is sealed": {"openbao_unsealed", func(m *machine) { m.sealed = true }, "OpenBao is sealed or does not answer"},

		"OpenBao refuses the host token": {"tokens", func(m *machine) { m.lookup = "" }, "could not look up the host token: Error making API request."},
		"there is no host token":         {"tokens", func(m *machine) { m.remove("etc/fil-one/bao-token") }, "could not look up the host token: no OpenBao token"},
		"OpenBao gives no TTL":           {"tokens", func(m *machine) { m.lookup = `{"data":{}}` }, "could not look up the host token: OpenBao gave no TTL"},
		"the host token has a day left":  {"tokens", func(m *machine) { m.lookup = `{"data":{"ttl":86400}}` }, "the host token has 24h0m0s left"},
		"a host token in its last second": {"tokens", func(m *machine) {
			m.lookup = `{"data":{"creation_ttl":259200,"expire_time":"2026-12-25T17:29:14Z","ttl":0}}`
		}, "the host token has 0s left"},
		"a host token whose lease is gone": {"tokens", func(m *machine) {
			m.lookup = `{"data":{"creation_ttl":259200,"expire_time":null,"ttl":0}}`
		}, "the host token has 0s left"},
		"a host token with an expiry and no TTL of its own": {"tokens", func(m *machine) {
			m.lookup = `{"data":{"creation_ttl":0,"expire_time":"2026-12-25T17:29:14Z","ttl":0}}`
		}, "the host token has 0s left"},
		"a lookup that leaves the expiry out": {"tokens", func(m *machine) {
			m.lookup = `{"data":{"creation_ttl":0,"ttl":0}}`
		}, "the host token has 0s left"},
		"a TTL of 0 alone": {"tokens", func(m *machine) { m.lookup = `{"data":{"ttl":0}}` }, "the host token has 0s left"},
		"a seal token renewal that failed after a recent one": {"tokens", func(m *machine) {
			m.reportSealRenewal(0, time.Hour)
		}, "the last run could not renew the seal token; the journal of filone-seal-token-renew.service says why"},
		"no seal token report": {"tokens", func(m *machine) { m.remove(sealReport) },
			"no readable report of the seal token's renewal; enable filone-seal-token-renew.timer"},
		"an unreadable seal token report": {"tokens", func(m *machine) { m.write(sealReport, "any text\n") },
			"no readable report of the seal token's renewal; enable filone-seal-token-renew.timer"},
		"a seal token never renewed": {"tokens", func(m *machine) { m.write(sealReport, "openbao_seal_token_renew_success 0\n") },
			"no run has renewed the seal token; the journal of filone-seal-token-renew.service says why"},
		"a seal token renewed in the future": {"tokens", func(m *machine) { m.renewSealToken(-2 * time.Minute) },
			", which is in the future"},
		"a seal token renewed 48 h ago": {"tokens", func(m *machine) { m.renewSealToken(2 * day) }, "the seal token was last renewed at "},
		"both tokens": {"tokens", func(m *machine) { m.lookup = `{"data":{"ttl":60}}`; m.remove(sealReport) },
			"the host token has 1m0s left; no readable report of the seal token's renewal"},

		"a missing image": {"images", func(m *machine) { delete(m.images, "any/piri:main@sha256:1") },
			"1 of 2 pinned images are missing: any/piri:main@sha256:1"},
		"every image missing": {"images", func(m *machine) { m.images = nil },
			"2 of 2 pinned images are missing: any/ingot:main@sha256:1, any/piri:main@sha256:1"},
		"Docker does not answer": {"images", func(m *machine) { m.dockerDown = true }, "could not ask Docker for any/ingot:main@sha256:1: Cannot connect"},
		"no pins to read":        {"images", func(m *machine) { m.remove(versions) }, "versions.env: no such file"},

		"no Caddy report": {"certificates", func(m *machine) { m.remove(caddyReport) },
			"no readable report of Caddy's certificates; enable filone-caddy-certs.timer"},
		"an unreadable Caddy report": {"certificates", func(m *machine) { m.write(caddyReport, "caddy_site_tls_probe_success{host=\"any\"} yes\n") },
			"no readable report of Caddy's certificates; enable filone-caddy-certs.timer"},
		"a Caddy report from the future": {"certificates", func(m *machine) { m.age(caddyReport, -2*time.Minute) },
			", which is in the future"},
		"a Caddy report an hour old": {"certificates", func(m *machine) { m.age(caddyReport, time.Hour) },
			"the report of Caddy's certificates is 1h0m0s old; check filone-caddy-certs.timer"},
		"a Caddy report without a hostname": {"certificates", func(m *machine) { m.write(caddyReport, "") },
			"the report of Caddy's certificates names no host"},
		"a failed probe": {"certificates", func(m *machine) {
			m.reportCaddy("any.example.invalid", "0", 0, "another.example.invalid", "1", day)
		}, "Caddy serves no certificate for any.example.invalid"},
		"a certificate without a date": {"certificates", func(m *machine) {
			m.reportCaddy("any.example.invalid", "1", 0, "another.example.invalid", "1", day)
		}, "the report gives no expiry for any.example.invalid"},
		"an expired certificate": {"certificates", func(m *machine) {
			m.reportCaddy("any.example.invalid", "1", -time.Minute, "another.example.invalid", "1", day)
		}, "the certificate for any.example.invalid expired at "},
		"no OpenBao peer certificate": {"certificates", func(m *machine) { m.remove(peerCert) }, "openbao.crt: no such file"},
		"an OpenBao peer certificate that is none": {"certificates", func(m *machine) { m.write(peerCert, "any text\n") },
			"openbao.crt holds no certificate"},
		"an expired OpenBao peer certificate": {"certificates", func(m *machine) {
			// Everything else is as fresh as two hours ago.
			m.now = m.now.Add(2 * time.Hour)
			m.renewSealToken(0)
			m.recordCopy(0)
			m.age(caddyReport, 0)
		}, "OpenBao's peer certificate expired at "},

		"an unmounted data directory": {"storage", func(m *machine) { m.unmounted = true }, "/data is not mounted"},
		"a full disk":                 {"storage", func(m *machine) { m.free = 49 }, "49 GiB free, under the reserve of 50 GiB"},
		"a disk it cannot measure":    {"storage", func(m *machine) { m.freeErr = errors.New("any failure") }, "any failure"},
		"a degraded pool":             {"storage", func(m *machine) { m.pool.Stdout = "DEGRADED\n" }, "the ZFS pool tank is DEGRADED"},
		"a pool zpool does not know": {"storage", func(m *machine) { m.pool = node.Result{Code: 1, Stderr: "no such pool"} },
			"could not ask for the health of the ZFS pool tank: no such pool"},
		"no mount table":     {"storage", func(m *machine) { m.remove("proc") }, "mountinfo: no such file"},
		"both disk and pool": {"storage", func(m *machine) { m.free, m.pool.Stdout = 1, "DEGRADED\n" }, "50 GiB; the ZFS pool tank is DEGRADED"},

		"a copy never complete":    {"blob_copy", func(m *machine) { m.remove(pulled) }, "the copy has never been complete"},
		"a copy being built again": {"blob_copy", func(m *machine) { m.write("control/blob-sync-seeding", "") }, "the copy has never been complete, or is being built again"},
		"an empty stamp":           {"blob_copy", func(m *machine) { m.write(pulled, "") }, "blob-sync-pulled does not say up to when the copy is complete"},
		"a copy complete up to the future": {"blob_copy", func(m *machine) { m.recordCopy(-2 * time.Minute) },
			", which is in the future"},
		"a copy 15 minutes behind while the sync is held": {"blob_copy", func(m *machine) {
			m.recordCopy(15 * time.Minute)
			m.write("control/blob-sync-hold", "")
		}, "; the blob sync is held on machine "},
		"a copy never complete while the sync is held": {"blob_copy", func(m *machine) {
			m.remove(pulled)
			m.write("control/blob-sync-hold", "")
		}, "; the blob sync is held on machine "},
		"a copy 15 minutes behind": {"blob_copy", func(m *machine) { m.recordCopy(15 * time.Minute) }, "the copy is complete only up to "},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			test.change(m)
			if err := m.check(); err != nil {
				t.Fatal(err)
			}
			if got, want := m.readReport(), makeReport(allChecks, test.check); got != want {
				t.Errorf("reported\n%s\nnot\n%s", got, want)
			}
			out := m.out.String()
			if !strings.HasPrefix(out, test.check+": ") || !strings.Contains(out, test.reason) || strings.Count(out, "\n") != 1 {
				t.Errorf("printed %q, not one line for %s with %q", out, test.check, test.reason)
			}
			if strings.Contains(out, hostToken) {
				t.Error("printed the host token")
			}
		})
	}
}

func TestCheckReportsEveryCheckThatFails(t *testing.T) {
	m := newMachine(t)
	m.baoDown, m.free = true, 1
	if err := m.check(); err != nil {
		t.Fatal(err)
	}
	if got, want := m.readReport(), makeReport(allChecks, "openbao_unsealed", "tokens", "storage"); got != want {
		t.Errorf("reported\n%s\nnot\n%s", got, want)
	}
	if lines := strings.Count(m.out.String(), "\n"); lines != 3 {
		t.Errorf("printed %d lines, not one for each check:\n%s", lines, m.out.String())
	}
}

func TestCheckGoesOnPastACheckThatHangs(t *testing.T) {
	before := limit
	t.Cleanup(func() { limit = before })
	limit = 300 * time.Millisecond
	for who, failing := range map[string][]string{
		"postgres": {"postgres_streaming"}, "bao": {"openbao_unsealed", "tokens"}, "docker": {"images"}, "zpool": {"storage"},
	} {
		t.Run(who, func(t *testing.T) {
			m := newMachine(t)
			m.hangs = who
			if err := m.check(); err != nil {
				t.Fatal(err)
			}
			if got, want := m.readReport(), makeReport(allChecks, failing...); got != want {
				t.Errorf("reported\n%s\nnot\n%s", got, want)
			}
			if want := failing[0] + ": gave no answer within 300ms\n"; !strings.HasPrefix(m.out.String(), want) {
				t.Errorf("printed %q, not %q", m.out.String(), want)
			}
		})
	}
}

func TestCheckAsksForNoPoolOnAnotherFilesystem(t *testing.T) {
	m := newMachine(t)
	m.mount("ext4 /dev/sdb1")
	m.pool = node.Result{Code: 1, Stderr: "asked for a pool"}
	if err := m.check(); err != nil {
		t.Fatal(err)
	}
	if got, want := m.readReport(), makeReport(allChecks); got != want {
		t.Errorf("reported\n%s\nnot\n%s", got, want)
	}
	want := "100 GiB free, on ext4, so there is no ZFS pool to check"
	if reason, err := checkStorage(m.host); err != nil || reason != want {
		t.Errorf("found %q %v, not %q", reason, err, want)
	}
}

func TestCheckLeavesTheBlobCopyOutWhereBlobsAreInObjectStorage(t *testing.T) {
	m := newMachine(t)
	m.write("checkout/nodes/staging/test/node.env", "FILONE_NODE=staging/test\nPIRI_S3_ENDPOINT=https://any.example.invalid\n")
	m.remove(pulled)
	if err := m.check(); err != nil {
		t.Fatal(err)
	}
	if got, want := m.readReport(), makeReport(allChecks[:len(allChecks)-1]); got != want {
		t.Errorf("reported\n%s\nnot\n%s", got, want)
	}
}

func TestCheckRemovesTheReportAndChecksNothingOn(t *testing.T) {
	for name, change := range map[string]func(*machine){
		"the machine that holds the role":          func(m *machine) { m.active = true },
		"a machine whose apps gate is open":        func(m *machine) { m.write("run/fil-one/gate/apps", "") },
		"a machine that is taking the role":        func(m *machine) { m.claim = "activating" },
		"a machine that is giving up the role":     func(m *machine) { m.claim = "deactivating" },
		"a machine of a node without the switch":   func(m *machine) { m.roleEnforced = false },
		"a machine without Postgres or the switch": func(m *machine) { m.roleEnforced, m.runsPostgres = false, false },
		"a machine with no peer":                   func(m *machine) { m.remove("checkout/nodes/staging/test/machines/a") },
		"a machine with two peers":                 func(m *machine) { m.addMachine("c", "192.0.2.30") },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			change(m)
			m.write(report, "filone_standby_ready 1\n")
			// The second run finds no report to remove.
			for range 2 {
				if err := m.check(); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(m.path(report)); !os.IsNotExist(err) {
					t.Errorf("left its report: %v", err)
				}
			}
			if m.asked || m.out.Len() != 0 {
				t.Errorf("ran a check: %t, printed %q", m.asked, m.out.String())
			}
		})
	}
}

func TestCheckFailsAndKeepsItsReportWhenSystemdDoesNotAnswer(t *testing.T) {
	m := newMachine(t)
	m.claim = ""
	const last = "filone_standby_ready 1\n"
	m.write(report, last)
	err := m.check()
	if err == nil || !strings.Contains(err.Error(), "systemd gave no answer about filone-claim.service") {
		t.Errorf("error %v", err)
	}
	if got := m.readReport(); got != last || m.asked || m.out.Len() != 0 {
		t.Errorf("report %q, ran a check: %t, printed %q", got, m.asked, m.out.String())
	}
}

func TestCheckFailsWhenItCannotWriteTheReport(t *testing.T) {
	m := newMachine(t)
	// A directory in the report's place.
	m.write(report+"/any", "")
	if err := m.check(); err == nil || !strings.Contains(err.Error(), "standby_readiness.prom") {
		t.Errorf("error %v", err)
	}
}
