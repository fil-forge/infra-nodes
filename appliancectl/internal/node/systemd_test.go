package node

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
)

// fakeSystemd serves the D-Bus calls of systemd's manager. A call it has no
// reply for gets none, as from a systemd that hangs.
type fakeSystemd struct {
	t       *testing.T
	replies map[string][]any // by method
	result  string           // how each job ends; "" for jobs that never do

	mutex sync.Mutex
	conns []*fakeConn
	calls []string
}

type fakeConn struct {
	net.Conn
	mutex sync.Mutex
}

func (c *fakeConn) send(message *godbus.Message) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if len(message.Body) > 0 {
		message.Headers[godbus.FieldSignature] = godbus.MakeVariant(godbus.SignatureOf(message.Body...))
	}
	_ = message.EncodeTo(c, binary.LittleEndian)
}

// connect is what dbus.NewSystemdConnectionContext does, to the fake.
func (f *fakeSystemd) connect(ctx context.Context) (*dbus.Conn, error) {
	return dbus.NewConnection(func() (*godbus.Conn, error) {
		// A unix socket, as systemd's: godbus panics when it closes a TCP
		// connection that is part-way through a message. Not in t.TempDir, whose
		// path is too long for one on macOS.
		dir, err := os.MkdirTemp("", "bus")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		listener, err := net.Listen("unix", filepath.Join(dir, "s"))
		if err != nil {
			return nil, err
		}
		go func() {
			defer listener.Close()
			if conn, err := listener.Accept(); err == nil {
				f.serve(&fakeConn{Conn: conn})
			}
		}()
		conn, err := godbus.Dial("unix:path="+listener.Addr().String(), godbus.WithContext(ctx))
		if err != nil {
			return nil, err
		}
		return conn, conn.Auth([]godbus.Auth{godbus.AuthExternal("0")})
	})
}

func (f *fakeSystemd) serve(conn *fakeConn) {
	defer conn.Close()
	in := bufio.NewReader(conn)
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		switch line = strings.Trim(line, "\x00\r\n"); {
		case line == "AUTH":
			fmt.Fprint(conn, "REJECTED EXTERNAL\r\n")
		case strings.HasPrefix(line, "AUTH "):
			fmt.Fprint(conn, "DATA\r\n")
		case strings.HasPrefix(line, "DATA"):
			fmt.Fprint(conn, "OK 0123456789abcdef0123456789abcdef\r\n")
		case line == "NEGOTIATE_UNIX_FD":
			fmt.Fprint(conn, "AGREE_UNIX_FD\r\n")
		}
		if line == "BEGIN" {
			break
		}
	}
	f.mutex.Lock()
	f.conns = append(f.conns, conn)
	f.mutex.Unlock()
	for {
		call, err := godbus.DecodeMessage(in)
		if err != nil {
			return
		}
		f.answer(conn, call)
	}
}

func (f *fakeSystemd) answer(conn *fakeConn, call *godbus.Message) {
	member := call.Headers[godbus.FieldMember].Value().(string)
	reply := &godbus.Message{Type: godbus.TypeMethodReply, Headers: map[godbus.HeaderField]godbus.Variant{
		godbus.FieldReplySerial: godbus.MakeVariant(call.Serial()),
	}}
	if member == "AddMatch" {
		// systemd has no bus daemon behind its private socket.
		reply.Type = godbus.TypeError
		reply.Headers[godbus.FieldErrorName] = godbus.MakeVariant("org.freedesktop.DBus.Error.UnknownObject")
		conn.send(reply)
		return
	}
	body, known := f.replies[member]
	f.mutex.Lock()
	f.calls = append(f.calls, fmt.Sprintf("%s %v", member, call.Body))
	job := godbus.ObjectPath(fmt.Sprintf("/org/freedesktop/systemd1/job/%d", len(f.calls)))
	conns := slices.Clone(f.conns)
	f.mutex.Unlock()
	if !known {
		return
	}
	if strings.HasSuffix(member, "Unit") {
		body = []any{job}
	}
	reply.Body = body
	conn.send(reply)
	if !strings.HasSuffix(member, "Unit") || f.result == "" {
		return
	}
	// As systemd does: to every private connection, whether it subscribed or not.
	for _, other := range conns {
		other.send(&godbus.Message{Type: godbus.TypeSignal,
			Headers: map[godbus.HeaderField]godbus.Variant{
				godbus.FieldPath:      godbus.MakeVariant(godbus.ObjectPath("/org/freedesktop/systemd1")),
				godbus.FieldInterface: godbus.MakeVariant("org.freedesktop.systemd1.Manager"),
				godbus.FieldMember:    godbus.MakeVariant("JobRemoved"),
			},
			Body: []any{uint32(1), job, call.Body[0], f.result}})
	}
}

func (f *fakeSystemd) made() []string {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return slices.Clone(f.calls)
}

// newSystemdWith is a client of a systemd that gives these replies.
func newSystemdWith(t *testing.T, result string, replies map[string][]any) (systemdBus, *fakeSystemd) {
	fake := &fakeSystemd{t: t, replies: replies, result: result}
	return systemdBus{limits: systemdLimits{call: 5 * time.Second, reload: 5 * time.Second},
		connections: []connectSystemd{fake.connect}}, fake
}

func TestSystemdCallsAreMadeInOrderAndWaitForTheirJobs(t *testing.T) {
	replies := map[string][]any{"StartUnit": {}, "StopUnit": {}, "Reload": nil,
		"EnableUnitFiles":  {true, []struct{ Type, File, Destination string }{{"symlink", "/any", "/other"}}},
		"DisableUnitFiles": {[]struct{ Type, File, Destination string }{{"unlink", "/any", ""}}}}
	for name, test := range map[string]struct {
		call   func(Systemd) error
		result string
		want   string // the error, "" for none
		calls  []string
	}{
		"start": {func(s Systemd) error { return s.Start("any.target") }, "done", "", []string{"StartUnit [any.target replace]"}},
		"a start that fails": {func(s Systemd) error { return s.Start("any.target") }, "dependency",
			"could not start any.target: the systemd job ended as 'dependency'", []string{"StartUnit [any.target replace]"}},
		"a start nobody waits for": {func(s Systemd) error { return s.StartWithoutWaiting("any.service") }, "", "",
			[]string{"StartUnit [any.service replace]"}},
		"a stop of two units": {func(s Systemd) error { return s.Stop("one", "two") }, "done", "",
			[]string{"StopUnit [one replace]", "StopUnit [two replace]"}},
		"enable": {func(s Systemd) error { return s.EnableNow("any.timer") }, "done", "",
			[]string{"EnableUnitFiles [[any.timer] false false]", "Reload []", "StartUnit [any.timer replace]"}},
		"an enable whose start fails": {func(s Systemd) error { return s.EnableNow("any.timer") }, "failed",
			"could not start any.timer: the systemd job ended as 'failed'",
			[]string{"EnableUnitFiles [[any.timer] false false]", "Reload []", "StartUnit [any.timer replace]"}},
		"disable": {func(s Systemd) error { return s.DisableNow("any.timer") }, "done", "",
			[]string{"DisableUnitFiles [[any.timer] false]", "Reload []", "StopUnit [any.timer replace]"}},
	} {
		t.Run(name, func(t *testing.T) {
			systemd, fake := newSystemdWith(t, test.result, replies)
			err := test.call(systemd)
			if (err == nil) != (test.want == "") || err != nil && err.Error() != test.want {
				t.Errorf("ended with %v, not %q", err, test.want)
			}
			if calls := fake.made(); !slices.Equal(calls, test.calls) {
				t.Errorf("made the calls %q, not %q", calls, test.calls)
			}
		})
	}
}

func TestSystemdReadsAUnitsState(t *testing.T) {
	for state, want := range map[string]bool{"active": true, "reloading": true, "inactive": false, "failed": false, "activating": false} {
		systemd, fake := newSystemdWith(t, "", map[string][]any{"Get": {godbus.MakeVariant(state)}})
		if got := systemd.IsActive("any.target"); got != want {
			t.Errorf("%s counts as active: %t", state, got)
		}
		if got := systemd.ActiveState("any.target"); got != state {
			t.Errorf("%s reads as %q", state, got)
		}
		for _, call := range fake.made() {
			if call != "Get [org.freedesktop.systemd1.Unit ActiveState]" {
				t.Errorf("made the call %q", call)
			}
		}
	}
	for state, want := range map[string]bool{"enabled": true, "static": true, "disabled": false, "masked": false} {
		systemd, _ := newSystemdWith(t, "", map[string][]any{
			"ListUnitFilesByPatterns": {[]struct{ Path, Type string }{{"/any.timer", state}}}})
		if got := systemd.IsEnabled("any.timer"); got != want {
			t.Errorf("%s counts as enabled: %t", state, got)
		}
	}
}

func TestSystemdCallsGiveUpOnASystemdThatDoesNotAnswer(t *testing.T) {
	const short, long = 50 * time.Millisecond, time.Minute
	brief := systemdLimits{call: short, reload: long}
	disabled := []any{[]struct{ Type, File, Destination string }{}}
	enabled := append([]any{true}, disabled...)
	blocked := func(context.Context) (*dbus.Conn, error) { select {} }
	for name, test := range map[string]struct {
		limits  systemdLimits
		connect connectSystemd // the fake's when nil
		replies map[string][]any
		call    func(Systemd) bool // whether it took an answer
	}{
		"a connection":  {limits: brief, connect: blocked, call: func(s Systemd) bool { return s.IsActive("any") }},
		"is-active":     {limits: brief, call: func(s Systemd) bool { return s.IsActive("any") }},
		"a state":       {limits: brief, call: func(s Systemd) bool { return s.ActiveState("any") != "" }},
		"is-enabled":    {limits: brief, call: func(s Systemd) bool { return s.IsEnabled("any") }},
		"start":         {limits: brief, call: func(s Systemd) bool { return s.Start("any") == nil }},
		"start no wait": {limits: brief, call: func(s Systemd) bool { return s.StartWithoutWaiting("any") == nil }},
		"stop":          {limits: brief, call: func(s Systemd) bool { return s.Stop("any") == nil }},
		"enable":        {limits: brief, call: func(s Systemd) bool { return s.EnableNow("any") == nil }},
		"disable":       {limits: brief, call: func(s Systemd) bool { return s.DisableNow("any") == nil }},
		"enable's reload": {limits: systemdLimits{call: long, reload: short}, replies: map[string][]any{"EnableUnitFiles": enabled},
			call: func(s Systemd) bool { return s.EnableNow("any") == nil }},
		"disable's reload": {limits: systemdLimits{call: long, reload: short}, replies: map[string][]any{"DisableUnitFiles": disabled},
			call: func(s Systemd) bool { return s.DisableNow("any") == nil }},
	} {
		t.Run(name, func(t *testing.T) {
			systemd, _ := newSystemdWith(t, "", test.replies)
			systemd.limits = test.limits
			if test.connect != nil {
				systemd.connections = []connectSystemd{test.connect}
			}
			answered := make(chan bool, 1)
			go func() { answered <- test.call(systemd) }()
			select {
			case took := <-answered:
				if took {
					t.Error("took an answer that never came")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("still waits after its limit")
			}
		})
	}
}

func TestTheWaitForAJobHasNoLimit(t *testing.T) {
	ended := make(chan string, 1)
	time.AfterFunc(100*time.Millisecond, func() { ended <- "done" })
	queue := func(_ context.Context, _, _ string, results chan<- string) (int, error) {
		go func() { results <- <-ended }()
		return 1, nil
	}
	if err := runJobs(10*time.Millisecond, "start", queue, func() bool { return true }, "any"); err != nil {
		t.Error(err)
	}
}

func TestSystemdLimitsAndConnectionOrder(t *testing.T) {
	systemd := newSystemd()
	if want := (systemdLimits{call: 25 * time.Second, reload: 180 * time.Second}); systemd.limits != want {
		t.Errorf("the limits are %+v, not %+v", systemd.limits, want)
	}
	var got []uintptr
	for _, connect := range systemd.connections {
		got = append(got, reflect.ValueOf(connect).Pointer())
	}
	want := []uintptr{reflect.ValueOf(dbus.NewSystemdConnectionContext).Pointer(), reflect.ValueOf(dbus.NewSystemConnectionContext).Pointer()}
	if !slices.Equal(got, want) {
		t.Error("does not try systemd's own socket and then the system bus")
	}
}

func TestSystemdIsReachedOverTheBusOnlyWhenItsOwnSocketRefuses(t *testing.T) {
	refuse := func(context.Context) (*dbus.Conn, error) { return nil, errors.New("connection refused") }
	active := map[string][]any{"Get": {godbus.MakeVariant("active")}}
	systemd, first := newSystemdWith(t, "", active)
	_, second := newSystemdWith(t, "", active)
	systemd.connections = []connectSystemd{first.connect, second.connect}
	if !systemd.IsActive("any") || len(first.made()) != 1 || len(second.made()) != 0 {
		t.Error("did not ask on the first connection alone")
	}
	systemd.connections = []connectSystemd{refuse, second.connect}
	if !systemd.IsActive("any") || len(second.made()) != 1 {
		t.Error("did not fall back to the second connection")
	}
	systemd.connections = []connectSystemd{refuse, refuse}
	if err := systemd.Start("any"); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("ended with %v without a connection", err)
	}
}

// runTestJobs stops units whose jobs end with these results. A unit without one
// is not loaded.
func runTestJobs(results map[string]string, connected bool, units ...string) (queued []string, err error) {
	queue := func(_ context.Context, unit, mode string, ended chan<- string) (int, error) {
		queued = append(queued, unit+" "+mode)
		result, loaded := results[unit]
		if !loaded {
			return 0, errors.New("not loaded")
		}
		if result != "" {
			ended <- result
		}
		return 1, nil
	}
	err = runJobs(time.Second, "stop", queue, func() bool { return connected }, units...)
	return queued, err
}

func TestJobsAreAllQueuedAndSucceedWhenEachIsDone(t *testing.T) {
	queued, err := runTestJobs(map[string]string{"one": "done", "two": "skipped"}, true, "one", "two")
	if err != nil || !slices.Equal(queued, []string{"one replace", "two replace"}) {
		t.Errorf("queued %q: %v", queued, err)
	}
}

func TestJobsFailWhenOneDoes(t *testing.T) {
	for name, test := range map[string]struct {
		results   map[string]string
		connected bool
		want      string
	}{
		"a job that failed":     {map[string]string{"one": "done", "two": "failed"}, true, "could not stop two: the systemd job ended as 'failed'"},
		"a unit not loaded":     {map[string]string{"two": "done"}, true, "could not stop one: not loaded"},
		"a dependency's result": {map[string]string{"one": "dependency", "two": "done"}, true, "could not stop one: the systemd job ended as 'dependency'"},
		"a lost connection":     {map[string]string{"one": "done", "two": ""}, false, "could not stop two: lost the connection to systemd"},
	} {
		t.Run(name, func(t *testing.T) {
			queued, err := runTestJobs(test.results, test.connected, "one", "two")
			if err == nil || err.Error() != test.want || len(queued) != 2 {
				t.Errorf("queued %q: %v, not %s", queued, err, test.want)
			}
		})
	}
}
