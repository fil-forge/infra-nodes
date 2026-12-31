package standby

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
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
	// The field of a secret OpenBao does not hold.
	withoutSecret string
	emptySecret   bool
	lookup        string // what OpenBao says about the host token; "" refuses it
	capabilities  string // what the host token may do with raft promote; "" refuses to say
	members       string // the Raft configuration OpenBao holds; "" refuses it
	images        map[string]bool
	dockerDown    bool
	free          uint64 // GiB
	freeErr       error
	pool          node.Result // what zpool answers

	names       string // the primary's synchronous_standby_names
	primaryErr  error
	documentBy  string // the machine that wrote the status document machine a serves
	document    string // in place of the status document, when set
	peerCommit  string
	chainStatus int
	unreachable []string // addresses nothing answers at
	refuses     []string // addresses whose host is up and refuses connections
	noRoute     []string // addresses this machine has no route to
	routerDrops []string // addresses a router on the way says it has no route to
	// The public name has two addresses: no route to the first, no answer at the second.
	halfRouted   bool
	composeFails bool
	noAddress    bool   // DNS gives the public name no address
	lateAddress  bool   // DNS gives it just before the question ends
	resolver     string // the DNS server that is asked for it, when set
	entryTLS     string // "stalls" or "closes" once it has taken the connection
	entryText    string // in place of a document
	entryStatus  int    // the HTTP status it answers with in place of a document
	entryPoint   string // the machine a client reaches
	peerLeads    string // what machine a's OpenBao says to whether it leads
	peerVotes    bool
	leaderAsked  atomic.Int32
	wal          []string

	hangs   string // which question never gets an answer
	release chan struct{}
}

const (
	report      = "control/state/metrics/standby_readiness.prom"
	sealReport  = "control/state/metrics/seal_token_renew.prom"
	caddyReport = "control/state/metrics/caddy_certs.prom"
	peerCert    = "control/openbao-tls/openbao.crt"
	pulled      = "control/blob-sync-pulled"
	reconciled  = "control/state/revisions/reconcile"
	answersKept = "control/standby-peer-answers.json"
	versions    = "checkout/nodes/staging/test/apps/versions.env"
	hostToken   = "any-host-token"

	replicationPassword = "any-replication-password"
	chainToken          = "any-chain-token"

	commit        = "1111111122222222333333334444444455555555"
	anotherCommit = "9999999922222222333333334444444455555555"

	piriHost      = "piri-0.node.example.invalid"
	chainHost     = "chain.example.invalid"
	registrarHost = "registrar.example.invalid"
	peerAddress   = "192.0.2.10:443"
	nodeEnv       = "FILONE_NODE=staging/test\nPIRI_HOSTNAME_SUFFIX=node.example.invalid\n" +
		"LOTUS_RPC_URL=wss://any-user:any-url-secret@" + chainHost + "/ws?any=any-url-secret\nREGISTRAR_URL=https://" + registrarHost + "/any\n"
)

func newMachine(t *testing.T) *machine {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, root: root, now: time.Now(), claim: "inactive", roleEnforced: true, runsPostgres: true,
		row: []string{"t", "streaming"}, lookup: `{"data":{"ttl":259200}}`, free: 100,
		capabilities: `"update"`, members: listMembers("any-a", "192.0.2.10:8201", "any-b", "192.0.2.20:8201"),
		images: map[string]bool{"any/piri:main@sha256:1": true, "any/ingot:main@sha256:1": true},
		pool:   node.Result{Stdout: "ONLINE\n"},
		names:  "machine_b", documentBy: "a", entryPoint: "a", peerLeads: `{"is_self":true}`,
		wal: []string{"3/7A0001C8", "3/7A0001C0", "2026-12-25 13:58:01 UTC"}, peerCommit: commit, chainStatus: http.StatusSwitchingProtocols,
		release: make(chan struct{}),
	}
	m.write("checkout/nodes/staging/test/node.env", nodeEnv)
	m.write(reconciled, commit+"\n")
	m.addMachine("a", "192.0.2.10")
	m.addMachine("b", "192.0.2.20")
	m.write("etc/fil-one/bao-token", hostToken+"\n")
	m.write(versions, "PIRI_IMAGE=any/piri:main@sha256:1\n\nINGOT_IMAGE=any/ingot:main@sha256:1\n\nIMPORT_SERVICE_IMAGE=PLACEHOLDER\n")
	m.write("data/any", "")
	m.write("var/lib/fil-one/ingot/any", "")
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
	roots := x509.NewCertPool()
	serve := func(handler http.HandlerFunc, trust func(pem string), names ...string) *httptest.Server {
		server := httptest.NewUnstartedServer(handler)
		server.TLS = &tls.Config{}
		server.Config.ErrorLog = log.New(io.Discard, "", 0) // one case refuses its certificate
		for _, name := range names {
			certificate, pem, err := testcert.New(name)
			if err != nil {
				t.Fatal(err)
			}
			server.TLS.Certificates = append(server.TLS.Certificates, certificate)
			trust(pem)
		}
		server.StartTLS()
		t.Cleanup(server.Close)
		return server
	}
	addRoot := func(pem string) { roots.AppendCertsFromPEM([]byte(pem)) }
	public := serve(m.public, addRoot, piriHost, chainHost, registrarHost)
	entryPoint := serve(func(w http.ResponseWriter, _ *http.Request) {
		m.wait("entry point")
		if m.entryStatus != 0 {
			http.Error(w, "any text", m.entryStatus)
			return
		}
		if m.hangs == "document" {
			w.WriteHeader(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			m.wait("document")
		}
		if m.entryText != "" {
			fmt.Fprint(w, m.entryText)
			return
		}
		fmt.Fprintf(w, `{"machine":%q}`, m.entryPoint)
	}, addRoot, piriHost)
	peerBao := serve(m.peerBao, func(pem string) { m.write("checkout/nodes/staging/test/machines/a/openbao.crt", pem) }, "192.0.2.10")
	t.Cleanup(func() { close(m.release) })
	h := node.New()
	run := h.Run
	// The check is about the host token, whatever the environment gives.
	h.Root, h.Out, h.Err, h.BaoToken = root, &m.out, &m.out, "another-token"
	h.Roots = roots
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
		server := api
		switch {
		case slices.Contains(m.unreachable, address):
			tryAddress(ctx, address)
			return nil, errors.New("no route to host")
		case slices.Contains(m.noRoute, address):
			return nil, failToSend(ctx, address)
		case slices.Contains(m.routerDrops, address) && network == "udp":
			// This machine has a route, which is all that connecting a UDP socket asks.
			return (&net.Dialer{}).DialContext(ctx, "udp", "127.0.0.1:9")
		case slices.Contains(m.routerDrops, address):
			return nil, failToSend(ctx, address)
		case m.halfRouted && address == piriHost+":443":
			// As net.Dialer does: it tries each address and returns the first error.
			err := failToSend(ctx, address)
			tryAddress(ctx, address)
			<-ctx.Done()
			endTry(ctx, address, ctx.Err())
			return nil, err
		case slices.Contains(m.refuses, address):
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:1") // nothing listens there
			if m.hangs == "the next address" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return conn, err
		case network == "unix" && address == m.path("run/fil-one/bao/api.sock") && !m.baoDown:
		case network == "tcp" && (address == peerAddress || address == chainHost+":443" || address == registrarHost+":443"):
			server = public
		case network == "tcp" && address == piriHost+":443":
			if m.noAddress {
				return nil, &net.OpError{Op: "dial", Net: network, Err: &net.DNSError{Err: "no such host", Name: piriHost, IsNotFound: true}}
			}
			if m.resolver != "" {
				return (&net.Dialer{Resolver: &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "udp", m.resolver)
				}}}).DialContext(ctx, network, address)
			}
			if m.lateAddress {
				time.Sleep(limit * 7 / 10) // the question ends at 8/10
			}
			if m.lateAddress || m.hangs == "connection to the entry point" {
				tryAddress(ctx, address)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if m.entryTLS != "" {
				ours, theirs := net.Pipe()
				if m.entryTLS == "closes" {
					theirs.Close()
				}
				return ours, nil
			}
			server = entryPoint
		case network == "tcp" && (address == "192.0.2.10:8210" || address == "192.0.2.10:5432"):
			server = peerBao
		default:
			return nil, fmt.Errorf("%s %s does not answer", network, address)
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
	h.Run = func(command node.Command) node.Result {
		if command.Name == "bash" {
			return run(command) // reads the configuration
		}
		line := strings.Join(append([]string{command.Name}, command.Args...), " ")
		if strings.HasPrefix(line, "docker compose ") && strings.HasSuffix(line, " config --no-interpolate --format json") {
			m.wait("compose")
			if m.composeFails {
				return node.Result{Code: 1, Stderr: "any failure"}
			}
			// Of Ingot's binds only its data directory is one no deploy creates: the
			// gate is under /run, and the deploy makes what is under a volume.
			return node.Result{Stdout: `{"services": {"piri-10": {}, "piri-0": {}, "piri-2": {}, "ingot": {"volumes": [
				{"type": "bind", "source": "/var/lib/fil-one/ingot", "target": "/data", "bind": {"create_host_path": false}},
				{"type": "bind", "source": "/run/fil-one/gate/apps", "target": "/run/filone-gate", "bind": {"create_host_path": false}},
				{"type": "bind", "source": "${FILONE_DATA_DIR}/any-app", "target": "/any", "bind": {"create_host_path": false}},
				{"type": "bind", "source": "/any/directory/docker/may/create", "target": "/other"}]}}}`}
		}
		if line != "zpool list -H -o health tank" {
			return node.Result{Code: 127, Stderr: "unexpected command: " + line}
		}
		m.wait("zpool")
		return m.pool
	}
	m.host = h
	return m
}

// tryAddress tells the trace of a request that a connection is tried, as
// net.Dialer does once it has an address.
func tryAddress(ctx context.Context, address string) {
	if trace := httptrace.ContextClientTrace(ctx); trace != nil && trace.ConnectStart != nil {
		trace.ConnectStart("tcp", address)
	}
}

func endTry(ctx context.Context, address string, err error) {
	if trace := httptrace.ContextClientTrace(ctx); trace != nil && trace.ConnectDone != nil {
		trace.ConnectDone("tcp", address, err)
	}
}

// failToSend is a connection that ends with "network is unreachable": from the
// kernel for want of a route, or from a router that has none.
func failToSend(ctx context.Context, address string) error {
	err := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}
	tryAddress(ctx, address)
	endTry(ctx, address, err)
	return err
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
		"FILONE_CONTROL_DIR=%s\nFILONE_DATA_DIR=%s\nOPENBAO_ADDRESS=%[3]s\nPOSTGRES_ADDRESS=%[3]s\nOPENBAO_NODE_ID=any-%[4]s\n",
		m.path("control"), m.path("data"), address, letter))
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

// runAppsAfterPull records a claim of the role after the last pull.
func (m *machine) runAppsAfterPull(pulledAgo time.Duration) {
	m.t.Helper()
	m.recordCopy(pulledAgo)
	m.write("control/active-role-claimed", "")
	m.age("control/active-role-claimed", -time.Hour)
}

// rejoinAfterRunningApps makes this machine's OpenBao a non-voter again, and
// then the other machine silent.
func (m *machine) rejoinAfterRunningApps(pulledAgo time.Duration) {
	m.runAppsAfterPull(pulledAgo)
	m.write("control/openbao-non-voter", "any text\n")
	m.unreachable = []string{"192.0.2.10:8210"}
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
	case "/v1/sys/capabilities-self":
		body, _ := io.ReadAll(r.Body)
		if m.capabilities == "" || r.Header.Get("X-Vault-Token") != hostToken || !strings.Contains(string(body), `"sys/storage/raft/promote"`) {
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		fmt.Fprintf(w, `{"data":{"capabilities":[%[1]s],"sys/storage/raft/promote":[%[1]s]}}`, m.capabilities)
	case "/v1/sys/storage/raft/configuration":
		if m.members == "" || r.Header.Get("X-Vault-Token") != hostToken {
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		fmt.Fprint(w, m.members)
	case "/v1/filone/data/postgres":
		m.secret(w, r, "replication_password", replicationPassword)
	case "/v1/filone/data/external":
		m.secret(w, r, "chain_rpc_token", chainToken)
	default:
		http.NotFound(w, r)
	}
}

// listMembers is a Raft configuration of these members, each an id and an address.
func listMembers(members ...string) string {
	var servers []string
	for i := 0; i < len(members); i += 2 {
		servers = append(servers, fmt.Sprintf(`{"node_id":%q,"address":%q,"voter":%t}`, members[i], members[i+1], i == 0))
	}
	return `{"data":{"config":{"servers":[` + strings.Join(servers, ",") + `]}}}`
}

// dropPostgresAddress takes a machine off the Postgres peer link.
func (m *machine) dropPostgresAddress(letter string) {
	name := "checkout/nodes/staging/test/machines/" + letter + "/machine.env"
	content, err := os.ReadFile(m.path(name))
	if err != nil {
		m.t.Fatal(err)
	}
	m.write(name, strings.Replace(string(content), "POSTGRES_ADDRESS", "ANY", 1))
}

func (m *machine) peerBao(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/sys/leader":
		m.wait("leadership")
		if m.leaderAsked.Add(1) > 1 {
			m.wait("leadership asked again")
		}
		fmt.Fprint(w, m.peerLeads)
	case "/v1/sys/storage/raft/configuration":
		fmt.Fprintf(w, `{"data":{"config":{"servers":[{"node_id":"any-a","voter":%t}]}}}`, m.peerVotes)
	default:
		http.NotFound(w, r)
	}
}

func (m *machine) secret(w http.ResponseWriter, r *http.Request, field, value string) {
	if m.withoutSecret == field || r.Header.Get("X-Vault-Token") != hostToken {
		http.Error(w, `{"errors":[]}`, http.StatusNotFound)
		return
	}
	if m.emptySecret && field == "chain_rpc_token" {
		value = ""
	}
	fmt.Fprintf(w, `{"data":{"data":{%q:"%s\n"},"metadata":{"created_time":"2026-01-01T00:00:00Z","deletion_time":"","destroyed":false,"version":1}}}`, field, value)
}

// public is machine a's Caddy, the chain RPC and the registrar.
func (m *machine) public(w http.ResponseWriter, r *http.Request) {
	if r.TLS.ServerName != r.Host {
		http.Error(w, "the names differ", http.StatusMisdirectedRequest)
		return
	}
	switch r.Host + r.URL.Path {
	case piriHost + "/.well-known/filone-node-status.json":
		m.wait("status")
		if m.document != "" {
			fmt.Fprint(w, m.document)
			return
		}
		fmt.Fprintf(w, `{"node":"staging/test","machine":%q,"projects":{"apps":{"revision":"any"},"reconcile":{"revision":%q,"stamped_at":1}}}`,
			m.documentBy, m.peerCommit)
	case chainHost + "/ws":
		m.wait("chain")
		for name, want := range map[string]string{"Authorization": "Bearer " + chainToken, "Connection": "Upgrade",
			"Upgrade": "websocket", "Sec-WebSocket-Version": "13"} {
			if r.Header.Get(name) != want {
				http.Error(w, "not that request", http.StatusBadRequest)
				return
			}
		}
		w.WriteHeader(m.chainStatus)
	case registrarHost + "/any":
		m.wait("registrar")
		http.Error(w, "any", http.StatusInternalServerError)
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
	if statement == walPositions {
		return p.wal, p.postgresErr
	}
	if statement != "SELECT pg_is_in_recovery(), (SELECT status FROM pg_stat_wal_receiver)" {
		return nil, fmt.Errorf("unexpected statement: %s", statement)
	}
	return p.row, p.postgresErr
}

func (p postgres) Replicate(address, password, command string) ([]string, error) {
	p.wait("primary")
	if address != "192.0.2.10" || password != replicationPassword || command != "SHOW synchronous_standby_names" {
		return nil, fmt.Errorf("unexpected command at %s: %s", address, command)
	}
	return []string{p.names}, p.primaryErr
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
	if _, err := os.Stat(m.path(answersKept)); !os.IsNotExist(err) {
		t.Errorf("kept the other machine's answers: %v", err)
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

func (s systemd) IsActive(unit string) bool {
	return unit == node.ActiveTarget && s.active
}

func (s systemd) ActiveState(unit string) string {
	if unit != "filone-claim.service" {
		return ""
	}
	return s.claim
}

func (m *machine) check() error  { return m.run(Check) }
func (m *machine) status() error { return m.run(Status) }

func (m *machine) run(command func(*node.Host) error) error {
	m.t.Helper()
	m.write("etc/fil-one/node.conf", fmt.Sprintf(
		"FILONE_NODE=staging/test\nFILONE_CHECKOUT=%s\nFILONE_MACHINE=b\nFILONE_ACTIVE_ROLE=%t\nFILONE_POSTGRES=%t\n",
		m.path("checkout"), m.roleEnforced, m.runsPostgres))
	return command(m.host)
}

func (m *machine) readReport() string {
	m.t.Helper()
	content, err := os.ReadFile(m.path(report))
	if err != nil {
		m.t.Fatal(err)
	}
	return string(content)
}

var allChecks = []string{"postgres_streaming", "openbao_unsealed", "openbao_addresses", "tokens", "images", "certificates", "storage", "blob_copy",
	"postgres_synchronous", "commit", "chain_rpc", "registrar"}

// makeReport is the report of a standby on which the named checks fail, named by
// the primary at this machine's time.
func (m *machine) makeReport(names []string, failing ...string) string {
	return makeUnconfirmedReport(names, failing...) + fmt.Sprintf(`# HELP filone_standby_synchronous_confirmed_timestamp_seconds Unix time of the primary's last answer that named this machine as its synchronous standby.
# TYPE filone_standby_synchronous_confirmed_timestamp_seconds gauge
filone_standby_synchronous_confirmed_timestamp_seconds %d
`, m.now.Unix())
}

// makeUnconfirmedReport is that report when the primary never named this machine.
func makeUnconfirmedReport(names []string, failing ...string) string {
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
	if got, want := m.readReport(), m.makeReport(allChecks); got != want {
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
	when := formatTime
	want := []result{
		{"postgres_streaming", true, "streaming from the primary"},
		{"openbao_unsealed", true, "unsealed"},
		{"openbao_addresses", true, "all 2 Raft members are recorded at their machine's address"},
		{"tokens", true, "the host token has 72h0m0s left, and the seal token was renewed at " + when(m.now.Add(-time.Hour))},
		{"images", true, "all 2 pinned images are here"},
		{"certificates", true, "2 hostnames, the first certificate expires at " + when(m.now.Add(30*24*time.Hour))},
		{"storage", true, "100 GiB free, and the ZFS pool tank is ONLINE"},
		{"blob_copy", true, "complete up to " + when(m.now.Add(-time.Minute))},
		{"postgres_synchronous", true, "machine a named this machine at " + when(m.now)},
		{"commit", true, "both machines are at commit 11111111"},
		{"chain_rpc", true, chainHost + " accepts the node's token"},
		{"registrar", true, registrarHost + " answers"},
	}
	got := runChecks(m.host, askPeer(m.host, node.Peer{Letter: "a", Address: "192.0.2.10"}))
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Errorf("found\n%+v\nnot\n%+v", got, want)
	}
}

func TestCheckPassesWith(t *testing.T) {
	for name, change := range map[string]func(*machine){
		"a host token that never expires":          func(m *machine) { m.lookup = `{"data":{"creation_ttl":0,"expire_time":null,"ttl":0}}` },
		"a host token that may do anything":        func(m *machine) { m.capabilities = `"root"` },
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
		"blobs of its own, beside a peer that was not promoted": func(m *machine) {
			m.runAppsAfterPull(time.Hour)
			m.peerLeads = `{"is_self":false}`
		},
		"blobs of its own, beside a peer that gives no answer": func(m *machine) {
			m.runAppsAfterPull(time.Hour)
			m.unreachable = []string{"192.0.2.10:8210"}
		},
		"a fresh copy on a standby whose peer gives no answer": func(m *machine) {
			m.rejoinAfterRunningApps(14 * time.Minute)
		},
		"a fresh copy, though it ran the apps before the peer was promoted": func(m *machine) { m.runAppsAfterPull(14 * time.Minute) },
		"free space at the reserve of the blob sync":                        func(m *machine) { m.free = 50 },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			change(m)
			if err := m.check(); err != nil {
				t.Fatal(err)
			}
			if got, want := m.readReport(), m.makeReport(allChecks); got != want {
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

		"machine a recorded at a loopback address": {"openbao_addresses", func(m *machine) {
			m.members = listMembers("any-a", "127.0.0.1:8201", "any-b", "192.0.2.20:8201")
		}, "the Raft configuration lists any-a at 127.0.0.1:8201, and machines/a/machine.env puts it at 192.0.2.10:8201"},
		"this machine recorded at another address": {"openbao_addresses", func(m *machine) {
			m.members = listMembers("any-a", "192.0.2.10:8201", "any-b", "192.0.2.99:8201")
		}, "the Raft configuration lists any-b at 192.0.2.99:8201, and machines/b/machine.env puts it at 192.0.2.20:8201"},
		"both machines recorded at other addresses": {"openbao_addresses", func(m *machine) {
			m.members = listMembers("any-a", "127.0.0.1:8201", "any-b", "192.0.2.99:8201")
		}, "puts it at 192.0.2.10:8201; the Raft configuration lists any-b at 192.0.2.99:8201"},
		"a Raft member no machine has the id of": {"openbao_addresses", func(m *machine) {
			m.members = listMembers("any-old", "192.0.2.10:8201", "any-b", "192.0.2.20:8201")
		}, "the Raft configuration lists any-old at 192.0.2.10:8201, and no machine.env gives that id"},
		"this machine not in the Raft configuration": {"openbao_addresses", func(m *machine) {
			m.members = listMembers("any-a", "192.0.2.10:8201")
		}, "the Raft configuration does not list any-b, so this machine cannot be promoted"},
		"OpenBao does not show the Raft configuration": {"openbao_addresses", func(m *machine) { m.members = "" },
			"OpenBao refused to show its Raft configuration: Error making API request."},

		"a host policy that predates promotions": {"tokens", func(m *machine) { m.capabilities = `"deny"` },
			"the host token may not make this machine a voter in autopilot's record, which a promotion ends with; run provision-host-token.sh while a leader is up"},
		"OpenBao does not say what the host token may do": {"tokens", func(m *machine) { m.capabilities = "" },
			"could not ask what the host token may do: Error making API request."},
		"OpenBao refuses the host token": {"tokens", func(m *machine) { m.lookup = "" }, "could not look up the host token: Error making API request."},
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
		"no mount table": {"storage", func(m *machine) { m.remove("proc") }, "mountinfo: no such file"},
		// As on a standby whose bootstrap never made Ingot's data directory.
		"a directory an app binds that no deploy creates": {"storage", func(m *machine) { m.remove("var/lib/fil-one/ingot") },
			"/var/lib/fil-one/ingot, which ingot binds, does not exist"},
		"both disk and pool": {"storage", func(m *machine) { m.free, m.pool.Stdout = 1, "DEGRADED\n" }, "50 GiB; the ZFS pool tank is DEGRADED"},

		"blobs of its own that a leading peer has replaced": {"blob_copy", func(m *machine) { m.runAppsAfterPull(time.Hour) },
			"machine a holds the role, and this machine has not pulled from it since it last ran the apps"},
		"blobs of its own that a peer has replaced, the sync held": {"blob_copy", func(m *machine) {
			m.runAppsAfterPull(time.Hour)
			m.write("control/blob-sync-hold", "")
		}, "since it last ran the apps; the blob sync is held on machine b"},
		"blobs of its own on a machine that rejoined, the sync held": {"blob_copy", func(m *machine) {
			m.rejoinAfterRunningApps(time.Hour)
			m.write("control/blob-sync-hold", "")
		}, "since it last ran the apps; the blob sync is held on machine b"},
		"blobs of its own that a voting peer has replaced": {"blob_copy", func(m *machine) {
			m.runAppsAfterPull(time.Hour)
			m.peerLeads, m.peerVotes = `{"is_self":false}`, true
		}, "machine a holds the role, and this machine has not pulled from it since it last ran the apps"},
		"blobs of its own that a peer has replaced, its copy being built again": {"blob_copy", func(m *machine) {
			m.runAppsAfterPull(time.Minute)
			m.write("control/blob-sync-seeding", "")
		}, "machine a holds the role, and this machine has not pulled from it since it last ran the apps"},
		"blobs of its own on a machine that rejoined, beside a silent peer": {"blob_copy", func(m *machine) {
			m.rejoinAfterRunningApps(time.Hour)
		}, "this machine's OpenBao is a non-voter, so it is a standby again, and it has not pulled from machine a since it last ran the apps"},
		"blobs of its own, never a copy, that a peer has replaced": {"blob_copy", func(m *machine) {
			m.runAppsAfterPull(0)
			m.remove(pulled)
		}, "machine a holds the role, and this machine has not pulled from it since it last ran the apps"},

		"no Postgres peer link": {"postgres_synchronous", func(m *machine) { m.dropPostgresAddress("b") },
			"this machine's machine.env sets no POSTGRES_ADDRESS"},
		"a peer off the Postgres link": {"postgres_synchronous", func(m *machine) { m.dropPostgresAddress("a") },
			"0 other machines set POSTGRES_ADDRESS, not one"},
		"a primary that never answered": {"postgres_synchronous", func(m *machine) { m.primaryErr = errors.New("any failure") },
			"machine a has never said which standby it waits for: any failure"},
		"no replication password": {"postgres_synchronous", func(m *machine) { m.withoutSecret = "replication_password" },
			"OpenBao has no filone/postgres#replication_password"},
		"a primary that waits for nobody": {"postgres_synchronous", func(m *machine) { m.names = "" }, "machine a's last answer, at "},
		"a primary that waits for another": {"postgres_synchronous", func(m *machine) { m.names = "FIRST 1 (machine_c)" },
			", gave FIRST 1 (machine_c), by which not every commit waits for this machine"},
		"a primary that waits for this machine or another": {"postgres_synchronous", func(m *machine) { m.names = "ANY 1 (machine_a, machine_b)" },
			", gave ANY 1 (machine_a, machine_b), by which not every commit waits for this machine"},

		"no revision of its own": {"commit", func(m *machine) { m.remove(reconciled) }, "this machine has recorded no reconcile revision"},
		"another commit": {"commit", func(m *machine) { m.peerCommit = anotherCommit },
			"machine a is at commit 99999999 and this machine at 11111111"},
		"a peer that never answered": {"commit", func(m *machine) { m.unreachable = []string{peerAddress} },
			"machine a's commit has never been read: no route to host"},
		"a peer whose certificate is not trusted": {"commit", func(m *machine) {
			m.write("checkout/nodes/staging/test/node.env", strings.Replace(nodeEnv, "SUFFIX=node", "SUFFIX=another", 1))
		}, "machine a's commit has never been read: tls: "},
		"this machine at the peer's address": {"commit", func(m *machine) { m.documentBy = "b" },
			`machine "b" answered at machine a's address`},
		"no status document": {"commit", func(m *machine) { m.document = "any text" }, piriHost + " serves no status document: "},
		"a status document without a revision": {"commit", func(m *machine) { m.peerCommit = "" },
			"the status document gives no reconcile revision"},
		"no hostname for the Piris": {"commit", func(m *machine) {
			m.write("checkout/nodes/staging/test/node.env", strings.Replace(nodeEnv, "PIRI_HOSTNAME_SUFFIX", "ANY", 1))
		}, "node.env has no PIRI_HOSTNAME_SUFFIX"},

		"a refused chain token": {"chain_rpc", func(m *machine) { m.chainStatus = http.StatusForbidden },
			chainHost + " answered with status 403, not 101"},
		"a chain RPC that opens no WebSocket": {"chain_rpc", func(m *machine) { m.chainStatus = http.StatusOK },
			chainHost + " answered with status 200, not 101"},
		"an unreachable chain RPC": {"chain_rpc", func(m *machine) { m.unreachable = []string{chainHost + ":443"} }, chainHost + " does not answer: "},
		"no chain token":           {"chain_rpc", func(m *machine) { m.withoutSecret = "chain_rpc_token" }, "OpenBao has no filone/external#chain_rpc_token"},
		"an empty chain token":     {"chain_rpc", func(m *machine) { m.emptySecret = true }, "OpenBao has no filone/external#chain_rpc_token"},
		"no chain RPC URL": {"chain_rpc", func(m *machine) {
			m.write("checkout/nodes/staging/test/node.env", strings.Replace(nodeEnv, "wss://", "https://", 1))
		}, "LOTUS_RPC_URL in node.env is no wss:// URL"},

		"an unreachable registrar": {"registrar", func(m *machine) { m.unreachable = []string{registrarHost + ":443"} }, registrarHost + " does not answer: "},
		"no registrar": {"registrar", func(m *machine) {
			m.write("checkout/nodes/staging/test/node.env", strings.Replace(nodeEnv, "REGISTRAR_URL", "ANY", 1))
		}, "REGISTRAR_URL in node.env is no URL"},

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
			want := m.makeReport(allChecks, test.check)
			if test.check == "postgres_synchronous" && name != "no Postgres peer link" {
				want = makeUnconfirmedReport(allChecks, test.check)
			}
			if got := m.readReport(); got != want {
				t.Errorf("reported\n%s\nnot\n%s", got, want)
			}
			out := m.out.String()
			if !strings.HasPrefix(out, test.check+": ") || !strings.Contains(out, test.reason) || strings.Count(out, "\n") != 1 {
				t.Errorf("printed %q, not one line for %s with %q", out, test.check, test.reason)
			}
			for _, secret := range []string{hostToken, replicationPassword, chainToken, "any-url-secret"} {
				if strings.Contains(out, secret) {
					t.Errorf("printed the secret %s", secret)
				}
			}
		})
	}
}

func TestCheckReportsEveryCheckThatFails(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*machine)
		failing []string
	}{
		"OpenBao down and a full disk": {func(m *machine) { m.baoDown, m.free = true, 1 },
			[]string{"openbao_unsealed", "openbao_addresses", "tokens", "storage", "postgres_synchronous", "chain_rpc"}},
		"no host token": {func(m *machine) { m.remove("etc/fil-one/bao-token") },
			[]string{"openbao_addresses", "tokens", "postgres_synchronous", "chain_rpc"}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			test.change(m)
			if err := m.check(); err != nil {
				t.Fatal(err)
			}
			if got, want := m.readReport(), makeUnconfirmedReport(allChecks, test.failing...); got != want {
				t.Errorf("reported\n%s\nnot\n%s", got, want)
			}
			if lines := strings.Count(m.out.String(), "\n"); lines != len(test.failing) {
				t.Errorf("printed %d lines, not one for each check:\n%s", lines, m.out.String())
			}
		})
	}
}

func TestCheckGoesOnPastACheckThatHangs(t *testing.T) {
	before := limit
	t.Cleanup(func() { limit = before })
	// Room for the checks that do answer, on a busy machine.
	limit = 1500 * time.Millisecond
	for who, failing := range map[string][]string{
		"postgres": {"postgres_streaming"}, "bao": {"openbao_unsealed", "openbao_addresses", "tokens", "postgres_synchronous", "chain_rpc"},
		"primary": {"postgres_synchronous"}, "status": {"commit"}, "chain": {"chain_rpc"}, "registrar": {"registrar"}, "docker": {"images"}, "zpool": {"storage"},
	} {
		t.Run(who, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t)
			m.hangs = who
			if err := m.check(); err != nil {
				t.Fatal(err)
			}
			want := m.makeReport(allChecks, failing...)
			if slices.Contains(failing, "postgres_synchronous") {
				want = makeUnconfirmedReport(allChecks, failing...)
			}
			if got := m.readReport(); got != want {
				t.Errorf("reported\n%s\nnot\n%s", got, want)
			}
			if want := "gave no answer within 1.5s\n"; !strings.HasPrefix(m.out.String(), failing[0]+": ") || !strings.HasSuffix(m.out.String(), want) {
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
	if got, want := m.readReport(), m.makeReport(allChecks); got != want {
		t.Errorf("reported\n%s\nnot\n%s", got, want)
	}
	want := "100 GiB free, on ext4, so there is no ZFS pool to check"
	if reason, err := checkStorage(m.host); err != nil || reason != want {
		t.Errorf("found %q %v, not %q", reason, err, want)
	}
}

func TestCheckLeavesTheBlobCopyOutWhereBlobsAreInObjectStorage(t *testing.T) {
	m := newMachine(t)
	m.write("checkout/nodes/staging/test/node.env", nodeEnv+"PIRI_S3_ENDPOINT=https://any.example.invalid\n")
	m.remove(pulled)
	if err := m.check(); err != nil {
		t.Fatal(err)
	}
	if got, want := m.readReport(), m.makeReport(slices.DeleteFunc(slices.Clone(allChecks), func(name string) bool { return name == "blob_copy" })); got != want {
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
