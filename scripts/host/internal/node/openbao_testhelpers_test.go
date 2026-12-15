package node

// The fake behind the tests of moving OpenBao's store aside and back, the
// port of lib.test.sh's stubs: a directory marked as a mount point is on a
// device of its own, cp copies unless the case makes it fail, and docker
// inspect says whether OpenBao runs.

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const lbControl = DefaultControlDir

type lbStore struct {
	*systest.Env
	n          *Node
	mounts     map[string]bool
	cpFails    bool
	baoRunning bool
	status     int
}

// lbNewStore is a control directory whose openbao directory holds a store:
// vault.db and raft/raft.db, mode 0700.
func lbNewStore(t *testing.T) *lbStore {
	t.Helper()
	e := systest.New(t)
	s := &lbStore{Env: e, n: New(e.Host), mounts: map[string]bool{}}
	e.Write(lbControl+"/openbao/vault.db", "store\n")
	e.Write(lbControl+"/openbao/raft/raft.db", "log\n")
	os.Chmod(e.Files.Path(lbControl+"/openbao"), 0o700)
	device := e.Files.DeviceOf
	e.Files.DeviceOf = func(p string) (uint64, error) {
		d, err := device(p)
		if err == nil && s.mounts[e.Files.Unroot(e.Files.Path(p))] {
			d = 3
		}
		return d, err
	}
	e.Run.OnFunc(s.cp, "cp")
	e.Run.OnFunc(func(c sys.Cmd) sys.Result {
		if s.baoRunning {
			return systest.OK("true\n")
		}
		return systest.Fail(1, "Error: No such object: "+c.Argv[len(c.Argv)-1]+"\n")
	}, "docker", "inspect")
	return s
}

func (s *lbStore) asMount() { s.mounts[lbControl+"/openbao"] = true }

// run calls a step, keeping its status and output.
func (s *lbStore) run(fn func()) {
	s.Output.Reset()
	s.status = sys.Main(fn)
}

// cp is `cp -a -- <src>/. <dst>/`.
func (s *lbStore) cp(c sys.Cmd) sys.Result {
	if s.cpFails {
		return systest.Fail(1, "cp: No space left on device\n")
	}
	src := strings.TrimSuffix(c.Argv[len(c.Argv)-2], "/.")
	dst := strings.TrimSuffix(c.Argv[len(c.Argv)-1], "/")
	err := filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		if fi.IsDir() {
			if err := os.MkdirAll(to, fi.Mode().Perm()); err != nil {
				return err
			}
			return os.Chmod(to, fi.Mode().Perm())
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode().Perm())
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
	if err != nil {
		return systest.Fail(1, "cp: "+err.Error()+"\n")
	}
	return sys.Result{}
}

// holdsStore is whether dir holds the store, its vault.db reading want.
func (s *lbStore) holdsStore(dir, want string) bool {
	return s.Read(dir+"/vault.db") == want+"\n" && s.Read(dir+"/raft/raft.db") == "log\n"
}

func (s *lbStore) isEmptyDir(dir string) bool {
	names, err := s.Files.ReadDir(dir)
	return err == nil && s.Files.IsDir(dir) && len(names) == 0
}

// inode identifies a directory, so a case can tell a rename from a copy.
func (s *lbStore) inode(p string) os.FileInfo {
	fi, err := os.Stat(s.Files.Path(p))
	if err != nil {
		return nil
	}
	return fi
}

func (s *lbStore) same(a os.FileInfo, p string) bool {
	b := s.inode(p)
	return a != nil && b != nil && os.SameFile(a, b)
}

func (s *lbStore) said(text string) bool { return strings.Contains(s.Output.String(), text) }

// drillThenRestore: the drill moves the store into its directory, a restore
// fills the raft directory with another, and the rollback puts the original
// back.
func (s *lbStore) drillThenRestore() {
	s.Mkdir(lbControl + "/drill")
	sys.Main(func() { s.n.MoveBaoStoreAside(lbControl + "/drill/openbao") })
	s.Write(lbControl+"/openbao/vault.db", "restored\n")
	s.Write(lbControl+"/openbao/raft/raft.db", "log\n")
	s.Run.Reset()
}
