package standby

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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
Can machine b take over?  YES, all 11 checks pass
  ok    postgres_streaming    streaming from the primary
  ok    openbao_unsealed      unsealed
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
  public endpoint    UP     machine a answers
  private link       UP     Postgres 5432: answers. OpenBao 8210: leads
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
  public endpoint    UP     machine a answers
  private link       DOWN   Postgres 5432: no answer. OpenBao 8210: no answer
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
  public endpoint    DOWN   connection refused
  private link       DOWN   Postgres 5432: no answer. OpenBao 8210: no answer
  management path    test it yourself: ssh to machine a through the jump host

  Management path down too: machine a is dead, hung, powered off or cut off.
    Fail over, after making sure machine a is stopped and stays stopped.
  Management path up: machine a is alive. Do not promote.

Can machine b take over?  NO, 3 of 11 checks fail
  FAIL  postgres_streaming    Postgres's WAL receiver is not running
  ok    openbao_unsealed      unsealed
  ok    tokens                the host token has 72h0m0s left, and the seal token was renewed at {1h}
  ok    images                all 2 pinned images are here
  ok    certificates          2 hostnames, the first certificate expires at {caddy}
  ok    storage               100 GiB free, and the ZFS pool tank is ONLINE
  ok    blob_copy             complete up to {1m}
  FAIL  postgres_synchronous  machine a's last answer, at {12m}, is older than 10 minutes and named this machine; now: no route to host
  FAIL  commit                machine a's commit was last read at {12m}, over 10 minutes ago; now: connection refused
  ok    chain_rpc             chain.example.invalid accepts the node's token
  ok    registrar             registrar.example.invalid answers

What a promotion keeps
  WAL received 3/7A0001C8, replayed 3/7A0001C0, last transaction 2026-12-25 13:58:01 UTC
  Machine a's last answer on its synchronous standby, at {12m} (12 min ago), named this machine

docs/runbook/decide-failover.md says how to decide, and what comes next.
`, false)
}

func TestReadPathsGivesTheRowsThatMatch(t *testing.T) {
	for _, test := range []struct {
		public  bool
		private string
		want    []string
	}{
		{true, linkUp, []string{"nothing to decide"}},
		{true, linkDown, []string{"Change no role; repair the link."}},
		{true, linkPart, []string{"Machine a is alive", "Change no role"}},
		{false, linkPart, []string{"Machine a is alive", "Do not promote"}},
		{false, linkUp, []string{"Management path down too: machine a is alive", "Do not promote; reach it through this machine.",
			"Management path up: the entry point failed.", "Repair it in place."}},
		{false, linkDown, []string{"Management path down too: machine a is dead", "Fail over, after making sure machine a is stopped",
			"Management path up: machine a is alive. Do not promote."}},
	} {
		got := strings.Join(readPaths("a", test.public, test.private), "\n")
		for _, want := range test.want {
			if !strings.Contains(got, want) {
				t.Errorf("public %t, private %s: %q, without %q", test.public, test.private, got, want)
			}
		}
		if fails := strings.Contains(got, "Fail over"); fails != (!test.public && test.private == linkDown) {
			t.Errorf("public %t, private %s: %q", test.public, test.private, got)
		}
	}
}

func TestStatusShowsAPathAs(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*machine)
		want   []string
	}{
		"HERE when this machine answers clients": {func(m *machine) { m.entryPoint = "b" },
			[]string{"public endpoint    HERE   this machine answers: the entry point routes clients to it", "Management path up: the entry point failed."}},
		"DOWN when no machine is named": {func(m *machine) { m.entryPoint = "" },
			[]string{"public endpoint    DOWN   " + piriHost + " does not say which machine answered"}},
		"PART when Postgres alone does not answer": {func(m *machine) { m.unreachable = []string{"192.0.2.10:5432"} },
			[]string{"private link       PART   Postgres 5432: no answer. OpenBao 8210: leads", "Machine a is alive: part of the private link answers."}},
		"PART when OpenBao alone does not answer": {func(m *machine) { m.unreachable = []string{"192.0.2.10:8210"} },
			[]string{"private link       PART   Postgres 5432: answers. OpenBao 8210: no answer"}},
		"UP without a Postgres link": {func(m *machine) { m.dropPostgresAddress("b") },
			[]string{"private link       UP     Postgres 5432: not configured. OpenBao 8210: leads"}},
		"DOWN without a Postgres link and an OpenBao that answers": {func(m *machine) {
			m.dropPostgresAddress("a")
			m.unreachable = []string{"192.0.2.10:8210"}
		}, []string{"private link       DOWN   Postgres 5432: not configured. OpenBao 8210: no answer"}},
		"UP when machine a does not lead": {func(m *machine) { m.peerLeads = `{"is_self":false}` },
			[]string{"private link       UP     Postgres 5432: answers. OpenBao 8210: does not lead"}},
		"UP when machine a votes and has no leader": {func(m *machine) { m.peerLeads, m.peerVotes = `{"is_self":false}`, true },
			[]string{"OpenBao 8210: votes, and does not lead now"}},
		"UP when machine a's OpenBao is unclear": {func(m *machine) { m.peerLeads = `{}` },
			[]string{"private link       UP     Postgres 5432: answers. OpenBao 8210: answers, and does not say whether it leads"}},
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
	before := limit
	t.Cleanup(func() { limit = before })
	limit = 1500 * time.Millisecond
	m := newMachine(t)
	m.hangs = "entry point"
	if err := m.status(); err != nil {
		t.Error(err)
	}
	if want := "public endpoint    DOWN   gave no answer within 1.5s\n"; !strings.Contains(m.out.String(), want) {
		t.Errorf("showed\n%s\nwithout %s", m.out.String(), want)
	}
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
