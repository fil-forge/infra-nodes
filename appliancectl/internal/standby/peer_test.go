package standby

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWaitsForStandbyReadsEveryFormPostgresAccepts(t *testing.T) {
	for setting, want := range map[string]bool{
		"":                                 false,
		"machine_b":                        true,
		" machine_b ":                      true,
		`"machine_b"`:                      true,
		"MACHINE_B":                        true,
		"machine_a":                        false,
		"machine_bb":                       false,
		`"machine_b x"`:                    false,
		`"machine_a, machine_b"`:           false,
		`"a ""machine_b"" c"`:              false,
		"*":                                true,
		"FIRST 1 (*)":                      true,
		"ANY 1 (*)":                        true,
		"machine_a, *":                     false,
		"machine_b, machine_a":             true,
		"machine_a, machine_b":             false,
		`machine_a,"machine_b"`:            false,
		"1 (machine_b)":                    true,
		"1 (machine_a, machine_b)":         false,
		"2 (machine_a, machine_b)":         true,
		"FIRST 1 (machine_b)":              true,
		"FIRST 1 (other,machine_b)":        false,
		"FIRST 1 (machine_b,other)":        true,
		"first 2(machine_a, machine_b)":    true,
		"FIRST 2 (any, other, machine_b)":  false,
		"ANY 1 (machine_b)":                true,
		"ANY 1 (machine_a, machine_b)":     false,
		"any 1 (machine_b, machine_a)":     false,
		"ANY 1 (machine_b, machine_a)":     false,
		`any 2 (machine_a, "machine_b")`:   true,
		`ANY 2 (machine_a, "machine_b",c)`: false,
		"ANY 2 (machine_a, machine_c)":     false,
	} {
		if got := waitsForStandby(setting, "machine_b"); got != want {
			t.Errorf("%q makes every commit wait for machine_b: %t, not %t", setting, got, want)
		}
	}
}

func (m *machine) readAnswersFile() string {
	m.t.Helper()
	content, err := os.ReadFile(m.path(answersKept))
	if err != nil {
		m.t.Fatal(err)
	}
	return string(content)
}

// pass runs the check again this long after the last run, with everything but
// the other machine as fresh as then.
func (m *machine) pass(later time.Duration) {
	m.t.Helper()
	m.now = m.now.Add(later)
	m.renewSealToken(time.Hour)
	m.recordCopy(time.Minute)
	m.age(caddyReport, 0)
	m.out.Reset()
	if err := m.check(); err != nil {
		m.t.Fatal(err)
	}
}

func TestCheckKeepsTheAnswersOfAPeerThatStopsAnswering(t *testing.T) {
	m := newMachine(t)
	m.pass(0)
	first := m.now.UTC().Format(time.RFC3339)
	at := formatTime(m.now)
	keptThen := m.readAnswersFile()
	want := fmt.Sprintf(`{
  "synchronous_standby_names": {
    "answer": "machine_b",
    "at": %[1]q
  },
  "named_this_machine_at": %[1]q,
  "commit": {
    "answer": %[2]q,
    "at": %[1]q
  }
}
`, first, commit)
	if keptThen != want {
		t.Errorf("kept\n%s\nnot\n%s", keptThen, want)
	}
	ready := m.readReport()

	m.primaryErr, m.unreachable = errors.New("any failure"), []string{peerAddress}
	m.pass(10*time.Minute - 2*time.Second)
	if got := m.readReport(); got != ready || m.out.Len() != 0 {
		t.Errorf("printed %q and reported\n%s\nnot\n%s", m.out.String(), got, ready)
	}
	m.pass(2 * time.Second)
	if got := m.readAnswersFile(); got != keptThen {
		t.Errorf("a peer that does not answer changed the kept answers to\n%s", got)
	}
	wantOut := fmt.Sprintf("postgres_synchronous: machine a's last answer, at %[1]s, is older than 10 minutes and named this machine; now: any failure\n"+
		"commit: machine a's commit was last read at %[1]s, over 10 minutes ago; now: dial tcp 192.0.2.10:443", at)
	wantOut = strings.Split(wantOut, "dial tcp")[0]
	if !strings.HasPrefix(m.out.String(), wantOut) {
		t.Errorf("printed\n%s\nnot\n%s", m.out.String(), wantOut)
	}
	if !strings.HasSuffix(m.readReport(), "\n"+strings.Split(ready, "\n")[len(strings.Split(ready, "\n"))-2]+"\n") {
		t.Errorf("lost the time the primary named this machine:\n%s", m.readReport())
	}
}

func TestCheckTakesNoKeptAnswerFromTheFuture(t *testing.T) {
	m := newMachine(t)
	m.primaryErr, m.unreachable = errors.New("any failure"), []string{peerAddress}
	keep := func(ahead time.Duration) {
		at := m.now.Add(ahead).UTC().Format(time.RFC3339)
		m.write(answersKept, fmt.Sprintf(`{"synchronous_standby_names":{"answer":"machine_b","at":%[1]q},"commit":{"answer":%[2]q,"at":%[1]q}}`, at, commit))
	}
	keep(30 * time.Second)
	m.pass(0)
	if m.out.Len() != 0 {
		t.Errorf("half a minute ahead, printed %q", m.out.String())
	}
	keep(2 * time.Minute)
	m.pass(0)
	at := formatTime(m.now.Add(2 * time.Minute))
	want := "postgres_synchronous: machine a's last answer is recorded at " + at + ", which is in the future\n" +
		"commit: machine a's commit is recorded as read at " + at + ", which is in the future\n"
	if m.out.String() != want {
		t.Errorf("printed\n%s\nnot\n%s", m.out.String(), want)
	}
}

func TestCheckRemembersWhenThePrimaryLastNamedThisMachine(t *testing.T) {
	m := newMachine(t)
	m.pass(0)
	named := m.now
	m.names = ""
	m.pass(5 * time.Minute)
	if want := "named no standby\n"; !strings.HasSuffix(m.out.String(), want) {
		t.Errorf("printed %q, without %q", m.out.String(), want)
	}
	if want := fmt.Sprintf("confirmed_timestamp_seconds %d\n", named.Unix()); !strings.HasSuffix(m.readReport(), want) {
		t.Errorf("reported\n%s\nwithout %s", m.readReport(), want)
	}
	m.primaryErr = errors.New("any failure")
	m.pass(10 * time.Minute)
	if want := "is older than 10 minutes and named no standby"; !strings.Contains(m.out.String(), want) {
		t.Errorf("printed %q, without %q", m.out.String(), want)
	}
}

func TestCheckStartsAfreshFromAnswersItCannotRead(t *testing.T) {
	m := newMachine(t)
	m.primaryErr = errors.New("any failure")
	for _, broken := range []string{
		`{"synchronous_standby_names": {"answer": "machine_b", "at": "2026-`,
		fmt.Sprintf(`{"synchronous_standby_names": {"answer": "machine_b", "at": %q}, "commit": 5}`, m.now.UTC().Format(time.RFC3339)),
	} {
		m.write(answersKept, broken)
		m.pass(0)
		if want := "machine a has never said"; !strings.Contains(m.out.String(), want) || !strings.Contains(m.readAnswersFile(), commit) {
			t.Errorf("%s: printed %q and kept\n%s", broken, m.out.String(), m.readAnswersFile())
		}
	}
}

func TestCheckFailsWhenItCannotKeepTheAnswers(t *testing.T) {
	m := newMachine(t)
	m.write(answersKept+"/any", "")
	if err := m.check(); err == nil || !strings.Contains(err.Error(), "standby-peer-answers.json") {
		t.Errorf("error %v", err)
	}
	if got, want := m.readReport(), m.makeReport(allChecks); got != want {
		t.Errorf("reported\n%s\nnot\n%s", got, want)
	}
}
