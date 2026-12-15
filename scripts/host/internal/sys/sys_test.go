package sys_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

func TestTrimNewlines(t *testing.T) {
	for in, want := range map[string]string{"a\n\n": "a", "a \r\n": "a \r", "\n": "", "a\nb": "a\nb"} {
		if got := sys.TrimNewlines(in); got != want {
			t.Errorf("TrimNewlines(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAllGraph(t *testing.T) {
	for in, want := range map[string]bool{"abc!~": true, "": false, "a b": false, "é": false, "a\x7f": false} {
		if got := sys.AllGraph(in); got != want {
			t.Errorf("AllGraph(%q) = %v", in, got)
		}
	}
}

func TestParseIPv4(t *testing.T) {
	for in, want := range map[string]bool{"10.0.0.1": true, "255.255.255.255": true, "010.0.0.1": false,
		"1.2.3": false, "1.2.3.256": false, "1.2.3.4.": false, "0.0.0.0": true, "1.2.3.00": false, " 1.2.3.4": false} {
		if _, got := sys.ParseIPv4(in); got != want {
			t.Errorf("ParseIPv4(%q) = %v", in, got)
		}
	}
}

func TestTrims(t *testing.T) {
	if got := sys.TrimSuffixShortest("10.0.0.1/30", "/"); got != "10.0.0.1" {
		t.Error(got)
	}
	if got := sys.TrimPrefixShortest("10.0.0.1/30", "/"); got != "30" {
		t.Error(got)
	}
	if got := sys.TrimSuffixShortest("a/b/c", "/"); got != "a/b" {
		t.Error(got)
	}
	if got := sys.TrimPrefixShortest("a/b/c", "/"); got != "b/c" {
		t.Error(got)
	}
	if got := sys.TrimPrefixShortest("abc", "/"); got != "abc" {
		t.Error(got)
	}
}

func TestParseEnvFile(t *testing.T) {
	kv, err := sys.ParseEnvFile("# c\n\nA=1\nB='x y'\nC=\"z\"\nexport D=\nE=a/b:c@d,e+f\n")
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]string{{"A", "1"}, {"B", "x y"}, {"C", "z"}, {"D", ""}, {"E", "a/b:c@d,e+f"}}
	if len(kv) != len(want) {
		t.Fatalf("got %v", kv)
	}
	for i := range want {
		if kv[i] != want[i] {
			t.Errorf("got %v want %v", kv[i], want[i])
		}
	}
	for _, bad := range []string{"A=$(id)", "A=x y", "echo hi", "A=\"$B\""} {
		if _, err := sys.ParseEnvFile(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestFilesRootAndInstall(t *testing.T) {
	root := t.TempDir()
	f := &sys.Files{Root: root, UID: os.Getuid(), GID: os.Getgid()}
	if f.Path("/etc/x") != root+"/etc/x" || f.Path(root+"/etc/x") != root+"/etc/x" {
		t.Fatal("Path does not map once")
	}
	if err := f.InstallDir("/etc/fil-one", 0o700); err != nil {
		t.Fatal(err)
	}
	changed, err := f.Install("/etc/fil-one/key", []byte("k"), 0o600)
	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	if changed, _ := f.Install("/etc/fil-one/key", []byte("k"), 0o600); changed {
		t.Error("rewrote an unchanged file")
	}
	if changed, _ := f.Install("/etc/fil-one/key", []byte("k"), 0o400); !changed {
		t.Error("did not fix the mode")
	}
	if m, _ := f.ModeString("/etc/fil-one/key"); m != "400" {
		t.Error(m)
	}
	if got := f.Glob("/etc/fil-one/*"); len(got) != 1 || got[0] != "/etc/fil-one/key" {
		t.Error(got)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "etc/fil-one")); len(entries) != 1 {
		t.Error("left a temporary file behind")
	}
}

// A Go lock and flock(1) on the same file exclude each other.
func TestFlockContendsWithFlock1(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock(1)")
	}
	path := filepath.Join(t.TempDir(), "lock")
	l := &sys.FlockLocker{Clock: sys.RealClock{}}
	unlock, err := l.Lock(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if exec.Command("flock", "-n", path, "true").Run() == nil {
		t.Error("flock(1) took a lock the Go side holds")
	}
	unlock()
	if err := exec.Command("flock", "-n", path, "true").Run(); err != nil {
		t.Error("flock(1) could not take a released lock:", err)
	}
	holder := exec.Command("flock", path, "sleep", "0.5")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer holder.Wait()
	time.Sleep(100 * time.Millisecond)
	if _, err := l.Lock(path, 150*time.Millisecond); err != sys.ErrLocked {
		t.Errorf("Lock = %v while flock(1) holds it", err)
	}
}

func TestRunnerCodes(t *testing.T) {
	r := sys.ExecRunner{}
	if c := r.Run(sys.Cmd{Argv: []string{"sh", "-c", "exit 3"}}).Code; c != 3 {
		t.Error(c)
	}
	if c := r.Run(sys.Cmd{Argv: []string{"/nonexistent/x"}}).Code; c != 127 {
		t.Error(c)
	}
	if c := r.Run(sys.Cmd{Argv: []string{"sh", "-c", "sleep 5"}, Timeout: 100 * time.Millisecond}).Code; c != 124 {
		t.Error(c)
	}
	if out := r.Run(sys.Cmd{Argv: []string{"cat"}, Stdin: []byte("in")}).Out(); out != "in" {
		t.Error(out)
	}
}

func TestMainDie(t *testing.T) {
	var cleaned bool
	h := &sys.Host{Stderr: os.Stderr}
	code := sys.Main(func() {
		defer func() { cleaned = true }()
		h.Exit(4)
	})
	if code != 4 || !cleaned {
		t.Error(code, cleaned)
	}
}

func TestGlobSkipsDotNames(t *testing.T) {
	f := &sys.Files{Root: t.TempDir(), UID: -1, GID: -1}
	for _, p := range []string{"/d/a.service", "/d/.a.service", "/d/b.service"} {
		if _, err := f.Install(p, nil, 0o644); err != nil {
			if err := f.MkdirAll("/d", 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := f.Install(p, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := f.Glob("/d/*.service"); len(got) != 2 {
		t.Errorf("Glob = %v", got)
	}
	if got := f.Glob("/d/.*.service"); len(got) != 1 {
		t.Errorf("Glob of dot names = %v", got)
	}
}

// Stop takes down the command and the processes it started.
func TestRunnerStop(t *testing.T) {
	stop := make(chan struct{})
	done := make(chan sys.Result, 1)
	go func() {
		done <- sys.ExecRunner{}.Run(sys.Cmd{Argv: []string{"sh", "-c", "sleep 30 & wait"}, Stop: stop})
	}()
	time.Sleep(100 * time.Millisecond)
	close(stop)
	select {
	case r := <-done:
		if r.Code != 128+15 && r.Code != 128+9 {
			t.Errorf("Code = %d, want death by signal", r.Code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the command outlived Stop")
	}
}
