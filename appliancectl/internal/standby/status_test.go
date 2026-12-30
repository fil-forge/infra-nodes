package standby

import (
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/testcert"
)

// showStatus runs status and compares its whole screen, in which {now} is this
// machine's time, {caddy} the first certificate's expiry and {5m}, {1h} and so
// on that long before now.
func (m *machine) showStatus(want string, ready bool) {
	m.t.Helper()
	m.out.Reset()
	if err := m.status(); ready && err != nil || !ready && !errors.Is(err, ErrNotReady) {
		m.t.Errorf("ended with %v, and ready is %t", err, ready)
	}
	pairs := []string{"{now}", formatTime(m.now), "{caddy}", formatTime(m.now.Add(30 * 24 * time.Hour))}
	for _, ago := range []string{"1m", "5m", "12m", "1h"} {
		duration, _ := time.ParseDuration(ago)
		pairs = append(pairs, "{"+ago+"}", formatTime(m.now.Add(-duration)))
	}
	want = strings.NewReplacer(pairs...).Replace(strings.TrimPrefix(want, "\n"))
	if got := m.out.String(); got != want {
		m.t.Errorf("showed\n%s\nnot\n%s", got, want)
	}
}

const readyChecks = `
Can machine b take over?  YES, all 12 checks pass
  ok    postgres_streaming    streaming from the primary
  ok    openbao_unsealed      unsealed
  ok    openbao_addresses     all 2 Raft members are recorded at their machine's address
  ok    tokens                the host token has 72h0m0s left, and the seal token was renewed at {1h}
  ok    images                all 2 pinned images are here
  ok    certificates          2 hostnames, the first certificate expires at {caddy}
  ok    storage               100 GiB free, and the ZFS pool tank is ONLINE
  ok    blob_copy             complete up to {1m}
  ok    postgres_synchronous  machine a named this machine at {now}
  ok    commit                both machines are at commit 11111111
  ok    chain_rpc             chain.example.invalid accepts the node's token
  ok    registrar             registrar.example.invalid answers

What a promotion keeps
  WAL received 3/7A0001C8, replayed 3/7A0001C0, last transaction 2026-12-25 13:58:01 UTC
  Machine a's last answer on its synchronous standby, at {now} (0 s ago), named this machine

docs/runbook/decide-failover.md says how to decide, and what comes next.
`

func TestStatusOfAReadyStandbyWithEveryPathUp(t *testing.T) {
	newMachine(t).showStatus(`
Machine b of staging/test, {now}

Paths to machine a
  public endpoint    UP       machine a answers
  private link       UP       Postgres 5432: answers. OpenBao 8210: leads
  management path    test it yourself: ssh to machine a through the jump host

  Machine a is alive and serves clients. There is nothing to decide.
`+readyChecks, true)
}

func TestStatusWhenOnlyThePrivateLinkIsDown(t *testing.T) {
	m := newMachine(t)
	m.unreachable = []string{"192.0.2.10:5432", "192.0.2.10:8210"}
	m.showStatus(`
Machine b of staging/test, {now}

Paths to machine a
  public endpoint    UP       machine a answers
  private link       DOWN     Postgres 5432: no answer. OpenBao 8210: no answer
  management path    test it yourself: ssh to machine a through the jump host

  The private link failed and replication fell back.
    Change no role; repair the link.
`+readyChecks, true)
}

func TestStatusWhenMachineADoesNotAnswer(t *testing.T) {
	m := newMachine(t)
	m.pass(0)
	m.row, m.primaryErr = []string{"t", ""}, errors.New("no route to host")
	m.unreachable = []string{"192.0.2.10:5432", "192.0.2.10:8210", peerAddress, piriHost + ":443"}
	m.now = m.now.Add(12 * time.Minute)
	m.renewSealToken(time.Hour)
	m.recordCopy(time.Minute)
	m.age(caddyReport, 0)
	m.reportCaddy("any.example.invalid", "1", 60*24*time.Hour, "another.example.invalid", "1", 30*24*time.Hour)
	m.showStatus(`
Machine b of staging/test, {now}

Paths to machine a
  public endpoint    DOWN     no route to host
  private link       DOWN     Postgres 5432: no answer. OpenBao 8210: no answer
  management path    test it yourself: ssh to machine a through the jump host

  Management path down too: machine a is dead, hung, powered off or cut off.
    Fail over, after making sure machine a is stopped and stays stopped.
    Machine b does not pass its checks: fix every FAIL below that machine a being down does not cause, or do not promote it.
  Management path up: machine a is alive. Do not promote.

Can machine b take over?  NO, 3 of 12 checks fail
  FAIL  postgres_streaming    Postgres's WAL receiver is not running
  ok    openbao_unsealed      unsealed
  ok    openbao_addresses     all 2 Raft members are recorded at their machine's address
  ok    tokens                the host token has 72h0m0s left, and the seal token was renewed at {1h}
  ok    images                all 2 pinned images are here
  ok    certificates          2 hostnames, the first certificate expires at {caddy}
  ok    storage               100 GiB free, and the ZFS pool tank is ONLINE
  ok    blob_copy             complete up to {1m}
  FAIL  postgres_synchronous  machine a's last answer, at {12m}, is older than 10 minutes and named this machine; now: no route to host
  FAIL  commit                machine a's commit was last read at {12m}, over 10 minutes ago; now: no route to host
  ok    chain_rpc             chain.example.invalid accepts the node's token
  ok    registrar             registrar.example.invalid answers

What a promotion keeps
  WAL received 3/7A0001C8, replayed 3/7A0001C0, last transaction 2026-12-25 13:58:01 UTC
  Machine a's last answer on its synchronous standby, at {12m} (12 min ago), named this machine

docs/runbook/decide-failover.md says how to decide, and what comes next.
`, false)
}

func TestStatusWhenMachineAIsUpWithItsServicesDown(t *testing.T) {
	m := newMachine(t)
	m.refuses = []string{"192.0.2.10:5432", "192.0.2.10:8210"}
	m.unreachable = []string{piriHost + ":443"}
	m.showStatus(`
Machine b of staging/test, {now}

Paths to machine a
  public endpoint    DOWN     no route to host
  private link       PART     Postgres 5432: the host is up and refuses the connection. OpenBao 8210: the host is up and refuses the connection
  management path    test it yourself: ssh to machine a through the jump host

  Machine a is alive: its host answers on the private link, and not every service does. Do not promote.
    Change no role; repair what does not answer.
`+readyChecks, true)
}

func TestStatusWhenSomethingElseAnswersClients(t *testing.T) {
	m := newMachine(t)
	m.entryStatus = http.StatusBadGateway
	m.unreachable = []string{"192.0.2.10:5432", "192.0.2.10:8210"}
	m.showStatus(`
Machine b of staging/test, {now}

Paths to machine a
  public endpoint    OTHER    piri-0.node.example.invalid answered with status 502
  private link       DOWN     Postgres 5432: no answer. OpenBao 8210: no answer
  management path    test it yourself: ssh to machine a through the jump host

  Something answers at the public name, so machine a may be alive.
    Do not promote until it is known to be stopped.
`+readyChecks, true)
}

func TestStatusWhenClientsAreRoutedToTheStandby(t *testing.T) {
	m := newMachine(t)
	m.entryPoint = "b"
	m.showStatus(`
Machine b of staging/test, {now}

Paths to machine a
  public endpoint    HERE     this machine answers: the entry point routes clients to it
  private link       UP       Postgres 5432: answers. OpenBao 8210: leads
  management path    test it yourself: ssh to machine a through the jump host

  Machine a is alive, and clients are routed to this machine, which runs no apps.
    Do not promote. Route clients back to machine a.
`+readyChecks, true)
}

func TestReadPathsSaysToFailOverOnlyWhenNothingAnswers(t *testing.T) {
	const part = "Machine a is alive: its host answers on the private link, and not every service does. Do not promote.\n  Change no role; repair what does not answer."
	const answered = "Something answers at the public name, so machine a may be alive.\n  Do not promote until it is known to be stopped."
	for _, test := range []struct{ public, private, want string }{
		{pathUp, pathUp, "Machine a is alive and serves clients. There is nothing to decide."},
		{pathUp, pathPart, part},
		{pathUp, pathDown, "The private link failed and replication fell back.\n  Change no role; repair the link."},
		{pathHere, pathUp, "Machine a is alive, and clients are routed to this machine, which runs no apps.\n" +
			"  Do not promote. Route clients back to machine a."},
		{pathHere, pathPart, part},
		{pathHere, pathDown, answered},
		{pathOther, pathUp, "Machine a is alive, and the public name gives no status document of its own.\n  Do not promote; repair the entry point in place."},
		{pathOther, pathPart, part},
		{pathOther, pathDown, answered},
		{pathUnknown, pathUp, "Machine a is alive: the private link answers. Do not promote."},
		{pathUnknown, pathPart, part},
		{pathUnknown, pathDown, "The public name could not be checked from here, so machine a may be alive.\n" +
			"  Test it from elsewhere before you read the table in the runbook. Do not promote before that."},
		{pathDown, pathUp, "Management path down too: machine a is alive and lost its uplink.\n  Do not promote; reach it through this machine.\n" +
			"Management path up: the entry point failed.\n  Repair it in place."},
		{pathDown, pathPart, part},
		{pathUp, pathUnknown, "The private link failed and replication fell back.\n  Change no role; repair the link."},
		{pathHere, pathUnknown, answered},
		{pathOther, pathUnknown, answered},
		{pathUnknown, pathUnknown, "The public name could not be checked from here, so machine a may be alive.\n" +
			"  Test it from elsewhere before you read the table in the runbook. Do not promote before that."},
		{pathDown, pathUnknown, "This machine could not send on the private link, so it has not asked machine a there.\n" +
			"  Do not promote until that link is repaired here, or machine a is known to be stopped."},
		{pathDown, pathDown, "Management path down too: machine a is dead, hung, powered off or cut off.\n" +
			"  Fail over, after making sure machine a is stopped and stays stopped.\nManagement path up: machine a is alive. Do not promote."},
	} {
		got := strings.Join(readPaths("a", "b", false, test.public, test.private), "\n")
		if got != test.want {
			t.Errorf("public %s, private %s:\n%s\nnot\n%s", test.public, test.private, got, test.want)
		}
		if failsOver := strings.Contains(got, "Fail over"); failsOver != (test.public == pathDown && test.private == pathDown) {
			t.Errorf("public %s, private %s says to fail over: %t", test.public, test.private, failsOver)
		}
	}
}

func TestStatusShowsAPathAs(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*machine)
		want   []string
	}{
		"HERE when this machine answers clients": {func(m *machine) {
			m.entryPoint = "b"
			m.unreachable = []string{"192.0.2.10:5432", "192.0.2.10:8210"}
		},
			[]string{"public endpoint    HERE     this machine answers: the entry point routes clients to it", "Something answers at the public name, so machine a may be alive."}},
		"OTHER when no machine is named": {func(m *machine) { m.entryPoint = "" },
			[]string{"public endpoint    OTHER    " + piriHost + " does not say which machine answered"}},
		"OTHER when an unknown machine is named": {func(m *machine) { m.entryPoint = "c" },
			[]string{"public endpoint    OTHER    machine \"c\" answers"}},
		"OTHER when no document comes back": {func(m *machine) { m.entryText = "any text" },
			[]string{"public endpoint    OTHER    " + piriHost + " serves no status document: "}},
		"PART when Postgres alone does not answer": {func(m *machine) { m.unreachable = []string{"192.0.2.10:5432"} },
			[]string{"private link       PART     Postgres 5432: no answer. OpenBao 8210: leads", "Machine a is alive: its host answers on the private link, and not every service does. Do not promote."}},
		"PART when OpenBao alone does not answer": {func(m *machine) { m.unreachable = []string{"192.0.2.10:8210"} },
			[]string{"private link       PART     Postgres 5432: answers. OpenBao 8210: no answer"}},
		"PART when Postgres alone refuses and OpenBao does not answer": {func(m *machine) {
			m.refuses, m.unreachable = []string{"192.0.2.10:5432"}, []string{"192.0.2.10:8210"}
		}, []string{"private link       PART     Postgres 5432: the host is up and refuses the connection. OpenBao 8210: no answer"}},
		"PART when OpenBao alone refuses and Postgres does not answer": {func(m *machine) {
			m.refuses, m.unreachable = []string{"192.0.2.10:8210"}, []string{"192.0.2.10:5432"}
		}, []string{"private link       PART     Postgres 5432: no answer. OpenBao 8210: the host is up and refuses the connection"}},
		"UNKNOWN when this machine has no route to machine a": {func(m *machine) { m.noRoute = []string{"192.0.2.10:5432", "192.0.2.10:8210"} },
			[]string{"private link       UNKNOWN  Postgres 5432: this machine could not send: network is unreachable. OpenBao 8210: this machine could not send: network is unreachable"}},
		"UNKNOWN when this machine has no route to one port and the other does not answer": {func(m *machine) {
			m.noRoute, m.unreachable = []string{"192.0.2.10:5432"}, []string{"192.0.2.10:8210"}
		}, []string{"private link       UNKNOWN  Postgres 5432: this machine could not send: network is unreachable. OpenBao 8210: no answer"}},
		"DOWN when one address of the public name does not answer and this machine has no route to the other": {func(m *machine) { m.halfRouted = true },
			[]string{"public endpoint    DOWN     "}},
		"DOWN when a router on the way has no route to the public name's address": {func(m *machine) { m.routerDrops = []string{piriHost + ":443"} },
			[]string{"public endpoint    DOWN     ", "network is unreachable"}},
		"DOWN when a router on the way has no route to machine a": {func(m *machine) { m.routerDrops = []string{"192.0.2.10:5432", "192.0.2.10:8210"} },
			[]string{"private link       DOWN     Postgres 5432: no answer. OpenBao 8210: no answer"}},
		"UP without a Postgres link": {func(m *machine) { m.dropPostgresAddress("b") },
			[]string{"private link       UP       Postgres 5432: not configured. OpenBao 8210: leads"}},
		"DOWN without a Postgres link and an OpenBao that answers": {func(m *machine) {
			m.dropPostgresAddress("a")
			m.unreachable = []string{"192.0.2.10:8210"}
		}, []string{"private link       DOWN     Postgres 5432: not configured. OpenBao 8210: no answer"}},
		"UP when machine a does not lead": {func(m *machine) { m.peerLeads = `{"is_self":false}` },
			[]string{"private link       UP       Postgres 5432: answers. OpenBao 8210: does not lead"}},
		"UP when machine a votes and does not say that it leads": {func(m *machine) { m.peerLeads, m.peerVotes = `{"is_self":false}`, true },
			[]string{"OpenBao 8210: leads or votes"}},
		"UP when machine a's OpenBao is unclear": {func(m *machine) { m.peerLeads = `{}` },
			[]string{"private link       UP       Postgres 5432: answers. OpenBao 8210: accepts connections, and did not say whether it leads"}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			test.change(m)
			_ = m.status()
			for _, want := range test.want {
				if !strings.Contains(m.out.String(), want) {
					t.Errorf("showed\n%s\nwithout %s", m.out.String(), want)
				}
			}
		})
	}
}

func TestStatusGoesOnPastAPathThatHangs(t *testing.T) {
	setShortLimit(t)
	m := newMachine(t)
	m.hangs = "connection to the entry point"
	if err := m.status(); err != nil {
		t.Error(err)
	}
	if want := "public endpoint    DOWN     no answer\n"; !strings.Contains(m.out.String(), want) {
		t.Errorf("showed\n%s\nwithout %s", m.out.String(), want)
	}
}

func TestStatusKeepsWhatAnsweredWhenTheRestIsSlowOrFails(t *testing.T) {
	setShortLimit(t)
	postgresDown := func(m *machine) { m.unreachable = append(m.unreachable, "192.0.2.10:5432") }
	noPostgresLink := func(m *machine) { m.dropPostgresAddress("b") }
	publicDown := func(m *machine) { m.unreachable = append(m.unreachable, piriHost+":443") }
	openBaoDown := func(m *machine) { m.unreachable = append(m.unreachable, "192.0.2.10:8210") }
	const silent = "accepts connections, and did not say whether it leads"
	for name, test := range map[string]struct {
		hangs   string
		changes []func(*machine)
		want    string
	}{
		"OpenBao never says who leads, Postgres down": {"leadership", []func(*machine){postgresDown, publicDown},
			"private link       PART     Postgres 5432: no answer. OpenBao 8210: " + silent},
		"OpenBao never says who leads, no Postgres link": {"leadership", []func(*machine){noPostgresLink, publicDown},
			"private link       UP       Postgres 5432: not configured. OpenBao 8210: " + silent},
		"OpenBao stops answering after its first answer": {"leadership asked again", []func(*machine){postgresDown, publicDown},
			"private link       PART     Postgres 5432: no answer. OpenBao 8210: leads or votes"},
		"the public name starts a document and stops": {"document", []func(*machine){postgresDown, openBaoDown},
			"public endpoint    OTHER    " + piriHost + " serves no status document: "},
		"the public name accepts a connection and says nothing": {"entry point", []func(*machine){postgresDown, openBaoDown},
			"public endpoint    OTHER    " + piriHost + " accepts connections and gave no answer"},
		"the public name presents a certificate that is not trusted": {"", []func(*machine){postgresDown, openBaoDown,
			func(m *machine) { m.host.Roots = x509.NewCertPool() }},
			"public endpoint    OTHER    " + piriHost + " accepts connections, and its certificate is not trusted: x509: "},
		"the public name refuses the connection": {"", []func(*machine){postgresDown, openBaoDown,
			func(m *machine) { m.refuses = []string{piriHost + ":443"} }},
			"public endpoint    OTHER    the host at " + piriHost + " is up and refuses connections\n"},
		"the public name has an address that refuses and one that does not answer": {"the next address", []func(*machine){postgresDown, openBaoDown,
			func(m *machine) { m.refuses = []string{piriHost + ":443"} }},
			"public endpoint    OTHER    the host at " + piriHost + " is up and refuses connections\n"},
		"the public name stalls in the TLS handshake": {"", []func(*machine){postgresDown, openBaoDown,
			func(m *machine) { m.entryTLS = "stalls" }},
			"public endpoint    OTHER    " + piriHost + " accepts connections and did not finish the TLS handshake\n"},
		"the public name closes the connection at once": {"", []func(*machine){postgresDown, openBaoDown,
			func(m *machine) { m.entryTLS = "closes" }},
			"public endpoint    OTHER    " + piriHost + " accepts connections and did not finish the TLS handshake"},
		"OpenBao presents another certificate than the committed one": {"", []func(*machine){postgresDown, publicDown,
			func(m *machine) {
				_, another, err := testcert.New("192.0.2.10")
				if err != nil {
					m.t.Fatal(err)
				}
				m.write("checkout/nodes/staging/test/machines/a/openbao.crt", another)
			}},
			"private link       PART     Postgres 5432: no answer. OpenBao 8210: " + silent},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t)
			m.hangs = test.hangs
			for _, change := range test.changes {
				change(m)
			}
			_ = m.status()
			if out := m.out.String(); !strings.Contains(out, test.want) || strings.Contains(out, "Fail over") {
				t.Errorf("showed\n%s\nwithout %q, or with the words Fail over", out, test.want)
			}
		})
	}
}

func TestStatusDoesNotCallAPublicNameDownThatItCouldNotAsk(t *testing.T) {
	setShortLimit(t)
	for name, test := range map[string]struct {
		change func(*machine)
		reason string
	}{
		"docker compose fails": {func(m *machine) { m.composeFails = true },
			"could not work out the public name: could not read nodes/staging/test/apps/compose.yml: any failure"},
		"docker compose hangs": {func(m *machine) { m.hangs = "compose" }, "could not work out the public name: docker compose gave no answer"},
		"the node gives no hostname": {func(m *machine) {
			m.write("checkout/nodes/staging/test/node.env", strings.Replace(nodeEnv, "PIRI_HOSTNAME_SUFFIX", "ANY", 1))
		}, "could not work out the public name: nodes/staging/test/node.env has no PIRI_HOSTNAME_SUFFIX"},
		"DNS gives no address": {func(m *machine) { m.noAddress = true }, "could not find the public name's address: lookup " + piriHost + ": no such host"},
		"DNS never answers":    {func(m *machine) { m.resolver = listenSilently(m.t) }, "DNS gave no address for " + piriHost + " in time to try it"},
		"DNS answers too late to wait for a connection": {func(m *machine) { m.lateAddress = true },
			"DNS gave no address for " + piriHost + " in time to try it"},
		"this machine has no route to its address": {func(m *machine) { m.noRoute = []string{piriHost + ":443"} },
			"this machine could not send to " + piriHost + ": network is unreachable"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t)
			m.unreachable = []string{"192.0.2.10:5432", "192.0.2.10:8210"}
			test.change(m)
			_ = m.status()
			out := m.out.String()
			for _, want := range []string{"  public endpoint    UNKNOWN  " + test.reason + "\n",
				"  The public name could not be checked from here, so machine a may be alive.\n    Test it from elsewhere"} {
				if !strings.Contains(out, want) {
					t.Errorf("showed\n%s\nwithout %q", out, want)
				}
			}
			if strings.Contains(out, "Fail over") {
				t.Errorf("said to fail over:\n%s", out)
			}
		})
	}
}

func TestReadPathsQualifiesAFailoverToAMachineWhoseChecksFail(t *testing.T) {
	const qualification = "  Machine b does not pass its checks: fix every FAIL below that machine a being down does not cause, or do not promote it."
	for _, public := range []string{pathUp, pathHere, pathOther, pathUnknown, pathDown} {
		for _, private := range []string{pathUp, pathPart, pathUnknown, pathDown} {
			passing := readPaths("a", "b", false, public, private)
			failing := readPaths("a", "b", true, public, private)
			want := passing
			if public == pathDown && private == pathDown {
				// Right under the line that says to fail over.
				want = []string{passing[0], passing[1], qualification, passing[2]}
			}
			if !slices.Equal(failing, want) {
				t.Errorf("public %s, private %s, with a failing check:\n%s\nnot\n%s", public, private,
					strings.Join(failing, "\n"), strings.Join(want, "\n"))
			}
			if slices.Contains(passing, qualification) {
				t.Errorf("public %s, private %s: qualified with every check passing", public, private)
			}
		}
	}
}

func TestStatusSaysToFailOverWithoutAQualificationWhenEveryCheckPasses(t *testing.T) {
	m := newMachine(t)
	m.unreachable = []string{"192.0.2.10:5432", "192.0.2.10:8210", piriHost + ":443"}
	_ = m.status()
	out := m.out.String()
	for _, want := range []string{"    Fail over, after making sure machine a is stopped and stays stopped.\n  Management path up:",
		"Can machine b take over?  YES, all 12 checks pass"} {
		if !strings.Contains(out, want) {
			t.Errorf("showed\n%s\nwithout %q", out, want)
		}
	}
}

// The standby has lost its own network, and still has the public name's address.
func TestStatusDoesNotSayToFailOverFromAMachineWithNoRouteOut(t *testing.T) {
	m := newMachine(t)
	m.noRoute = []string{"192.0.2.10:5432", "192.0.2.10:8210", piriHost + ":443"}
	_ = m.status()
	out := m.out.String()
	for _, want := range []string{"  public endpoint    UNKNOWN  ", "  private link       UNKNOWN  ",
		"  The public name could not be checked from here, so machine a may be alive.\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("showed\n%s\nwithout %q", out, want)
		}
	}
	if strings.Contains(out, "Fail over") {
		t.Errorf("said to fail over:\n%s", out)
	}
}

// listenSilently starts a DNS server that takes questions and never answers.
func listenSilently(t *testing.T) string {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		for buffer := make([]byte, 512); ; {
			if _, _, err := conn.ReadFrom(buffer); err != nil {
				return
			}
		}
	}()
	return conn.LocalAddr().String()
}

func setShortLimit(t *testing.T) {
	before := limit
	t.Cleanup(func() { limit = before })
	limit = 1500 * time.Millisecond
}

func TestStatusSaysWhatAPromotionKeepsWhen(t *testing.T) {
	const names = "  Machine a"
	for name, test := range map[string]struct {
		change func(*machine)
		want   string
	}{
		"Postgres does not answer": {func(m *machine) { m.postgresErr = errors.New("failed:\n\tany failure") },
			"What a promotion keeps\n  Postgres does not answer: failed: any failure\n"},
		"Postgres has received and replayed nothing": {func(m *machine) { m.wal = []string{"", "3/7A0001C0", ""} },
			"  WAL received none, replayed 3/7A0001C0, last transaction none\n"},
		"the primary never answered": {func(m *machine) { m.primaryErr = errors.New("any failure") },
			names + " has never said which standby it waits for\n"},
		"the primary never named this machine": {func(m *machine) { m.names = "machine_c" },
			names + "'s last answer on its synchronous standby, at {now} (0 s ago), gave machine_c, by which not every commit waits for this machine\n  It has never named this machine\n"},
		"the primary stopped naming this machine": {func(m *machine) {
			m.pass(0)
			m.names, m.now = "", m.now.Add(5*time.Minute)
		}, names + "'s last answer on its synchronous standby, at {now} (0 s ago), named no standby\n  It last named this machine at {5m} (5 min ago)\n"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			test.change(m)
			_ = m.status()
			want := strings.NewReplacer("{now}", formatTime(m.now), "{5m}", formatTime(m.now.Add(-5*time.Minute))).Replace(test.want)
			if !strings.Contains(m.out.String(), want) {
				t.Errorf("showed\n%s\nwithout\n%s", m.out.String(), want)
			}
		})
	}
}

func TestStatusSaysThatAKeptAnswerIsFromTheFuture(t *testing.T) {
	m := newMachine(t)
	m.primaryErr = errors.New("any failure")
	at := m.now.Add(2 * time.Minute)
	m.write(answersKept, fmt.Sprintf(`{"synchronous_standby_names":{"answer":"machine_b","at":%q}}`, at.UTC().Format(time.RFC3339)))
	_ = m.status()
	if want := "synchronous standby, at " + formatTime(at) + " (in the future), named this machine\n"; !strings.Contains(m.out.String(), want) {
		t.Errorf("showed\n%s\nwithout %s", m.out.String(), want)
	}
}

func TestStatusSaysWhyAMachineIsNoStandby(t *testing.T) {
	for reason, change := range map[string]func(*machine){
		"it holds the active role": func(m *machine) { m.active = true },
		"it is taking the active role or giving it up: its apps gate is open, or its claim has not ended": func(m *machine) {
			m.write("run/fil-one/gate/apps", "")
		},
		"the node does not enforce the active role; FILONE_ACTIVE_ROLE is not true in /etc/fil-one/node.conf": func(m *machine) {
			m.roleEnforced = false
		},
		"the node has no other machine":                        func(m *machine) { m.remove("checkout/nodes/staging/test/machines/a") },
		"the node has 2 other machines, and a standby has one": func(m *machine) { m.addMachine("c", "192.0.2.30") },
	} {
		t.Run(reason, func(t *testing.T) {
			m := newMachine(t)
			change(m)
			m.showStatus("This machine of staging/test is not a standby: "+reason+"\n", false)
			if m.asked {
				t.Error("ran a check")
			}
		})
	}
}

func TestStatusFailsWhenSystemdDoesNotAnswer(t *testing.T) {
	m := newMachine(t)
	m.claim = ""
	err := m.status()
	if err == nil || errors.Is(err, ErrNotReady) || !strings.Contains(err.Error(), "systemd gave no answer about filone-claim.service") {
		t.Errorf("error %v", err)
	}
	if m.asked || m.out.Len() != 0 {
		t.Errorf("ran a check: %t, showed %q", m.asked, m.out.String())
	}
}

// listFiles lists every file under the machine's root with its time and content.
func (m *machine) listFiles() []string {
	m.t.Helper()
	var files []string
	err := filepath.WalkDir(m.root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil || entry.IsDir() {
			files = append(files, path)
			return err
		}
		content, err := os.ReadFile(path)
		files = append(files, fmt.Sprintf("%s %s %q", path, info.ModTime(), content))
		return err
	})
	if err != nil {
		m.t.Fatal(err)
	}
	return files
}

func TestStatusChangesNoFile(t *testing.T) {
	for name, change := range map[string]func(*machine){
		"a ready standby":                 func(*machine) {},
		"a machine that holds the role":   func(m *machine) { m.active = true },
		"a standby whose peer moved on":   func(m *machine) { m.names, m.peerCommit = "", anotherCommit },
		"a standby that has not reported": func(m *machine) { m.remove(report); m.remove(answersKept) },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			m.pass(0)
			change(m)
			m.now = m.now.Add(time.Minute)
			before := m.listFiles()
			if err := Status(m.host); err != nil && !errors.Is(err, ErrNotReady) {
				t.Fatal(err)
			}
			if after := m.listFiles(); !slices.Equal(before, after) {
				t.Errorf("the files were\n%s\nand are\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
			}
		})
	}
}
