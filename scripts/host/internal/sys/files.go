package sys

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// Files is every file operation a host command makes, rooted at Root and
// creating what it writes as UID:GID.
//
// Callers name files by their path on the node, /etc/fil-one/node.conf. A test
// sets Root to a temporary directory, and every path is then taken under it. A
// path already under Root, such as a checkout path read from a node.conf the
// test wrote, is left as it is, so mapping twice changes nothing.
type Files struct {
	Root string
	// UID and GID own what Install, InstallDir and WriteAtomic create. -1
	// leaves ownership to the process.
	UID, GID int
	// DeviceOf, when set, answers Device in place of stat(2), so a test can
	// put a directory on a volume of its own.
	DeviceOf func(p string) (uint64, error)
}

// Path is where the node's path p is on this machine.
func (f *Files) Path(p string) string {
	if f.Root == "" || !filepath.IsAbs(p) {
		return p
	}
	if p == f.Root || strings.HasPrefix(p, f.Root+"/") {
		return p
	}
	return f.Root + p
}

// Unroot is the node's path for a path on this machine: the inverse of Path,
// for printing a path the way the node names it.
func (f *Files) Unroot(p string) string {
	if f.Root != "" && strings.HasPrefix(p, f.Root+"/") {
		return strings.TrimPrefix(p, f.Root)
	}
	return p
}

// Read returns a file's content.
func (f *Files) Read(p string) ([]byte, error) { return os.ReadFile(f.Path(p)) }

// ReadString is Read as a string, with trailing newlines stripped as
// $(cat file) does.
func (f *Files) ReadString(p string) (string, error) {
	b, err := f.Read(p)
	return TrimNewlines(string(b)), err
}

// Stat follows symlinks.
func (f *Files) Stat(p string) (fs.FileInfo, error) { return os.Stat(f.Path(p)) }

// Lstat does not follow symlinks.
func (f *Files) Lstat(p string) (fs.FileInfo, error) { return os.Lstat(f.Path(p)) }

// Exists is [ -e p ].
func (f *Files) Exists(p string) bool { _, err := f.Stat(p); return err == nil }

// IsFile is [ -f p ].
func (f *Files) IsFile(p string) bool {
	fi, err := f.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// IsDir is [ -d p ].
func (f *Files) IsDir(p string) bool {
	fi, err := f.Stat(p)
	return err == nil && fi.IsDir()
}

// NonEmpty is [ -s p ].
func (f *Files) NonEmpty(p string) bool {
	fi, err := f.Stat(p)
	return err == nil && fi.Size() > 0
}

// Owner is a file's uid and gid.
func (f *Files) Owner(p string) (uid, gid int, err error) {
	fi, err := f.Stat(p)
	if err != nil {
		return 0, 0, err
	}
	st := fi.Sys().(*syscall.Stat_t)
	return int(st.Uid), int(st.Gid), nil
}

// Same reports whether p holds exactly data, as cmp -s does.
func (f *Files) Same(p string, data []byte) bool {
	b, err := f.Read(p)
	return err == nil && bytes.Equal(b, data)
}

// SameFiles reports whether two files have the same content, as cmp -s a b.
func (f *Files) SameFiles(a, b string) bool {
	x, err := f.Read(a)
	if err != nil {
		return false
	}
	return f.Same(b, x)
}

// Matches reports whether p holds exactly data at mode, owned by Files' owner.
func (f *Files) Matches(p string, data []byte, mode fs.FileMode) bool {
	fi, err := f.Stat(p)
	if err != nil || fi.Mode().Perm() != mode.Perm() || !f.Same(p, data) {
		return false
	}
	if f.UID >= 0 {
		uid, gid, _ := f.Owner(p)
		if uid != f.UID || gid != f.GID {
			return false
		}
	}
	return true
}

// WriteAtomic writes data to p at mode, owned by Files' owner, through a
// temporary file in p's own directory that is created at mode and renamed
// over p. A secret is never in a file another user can read, and never in
// /tmp.
func (f *Files) WriteAtomic(p string, data []byte, mode fs.FileMode) error {
	dst := f.Path(p)
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	// CreateTemp makes the file 0600, which no mode below needs widened before
	// the content is in.
	if err := tmp.Chmod(mode.Perm()); err != nil {
		tmp.Close()
		return err
	}
	if f.UID >= 0 {
		if err := tmp.Chown(f.UID, f.GID); err != nil {
			tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, dst)
}

// Install writes data to p at mode unless p already holds it at that mode and
// owner, and reports whether it wrote.
func (f *Files) Install(p string, data []byte, mode fs.FileMode) (bool, error) {
	if f.Matches(p, data, mode) {
		return false, nil
	}
	return true, f.WriteAtomic(p, data, mode)
}

// InstallDir is install -d -m mode -o owner: create p and its parents, and set
// p's mode and owner whether or not it existed.
func (f *Files) InstallDir(p string, mode fs.FileMode) error {
	dst := f.Path(p)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dst, mode.Perm()); err != nil {
		return err
	}
	if f.UID >= 0 {
		return os.Chown(dst, f.UID, f.GID)
	}
	return nil
}

// MkdirAll is mkdir -p.
func (f *Files) MkdirAll(p string, mode fs.FileMode) error { return os.MkdirAll(f.Path(p), mode) }

// Remove is rm -f: a missing file is not an error.
func (f *Files) Remove(p string) error {
	err := os.Remove(f.Path(p))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// RemoveAll is rm -rf.
func (f *Files) RemoveAll(p string) error { return os.RemoveAll(f.Path(p)) }

// Rename is mv.
func (f *Files) Rename(from, to string) error { return os.Rename(f.Path(from), f.Path(to)) }

// Chmod is chmod.
func (f *Files) Chmod(p string, mode fs.FileMode) error { return os.Chmod(f.Path(p), mode) }

// Chown is chown, skipped when Files' owner is -1.
func (f *Files) Chown(p string, uid, gid int) error {
	if f.UID < 0 {
		return nil
	}
	return os.Chown(f.Path(p), uid, gid)
}

// Touch is touch: create p empty, or leave its content alone if it exists.
func (f *Files) Touch(p string) error {
	fh, err := os.OpenFile(f.Path(p), os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return fh.Close()
}

// Glob is the shell's glob with nullglob: matches in sorted order, by the
// node's path, and none when nothing matches. As in bash without dotglob, a
// wildcard never matches a name's leading dot.
func (f *Files) Glob(pattern string) []string {
	matches, _ := filepath.Glob(f.Path(pattern))
	sort.Strings(matches)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if hiddenMatch(pattern, f.Unroot(m)) {
			continue
		}
		out = append(out, f.Unroot(m))
	}
	return out
}

// hiddenMatch reports whether match has a dot-name in a path element where
// pattern's element does not start with a literal dot.
func hiddenMatch(pattern, match string) bool {
	pe := strings.Split(pattern, "/")
	me := strings.Split(match, "/")
	if len(pe) != len(me) {
		return false
	}
	for i := range pe {
		if strings.HasPrefix(me[i], ".") && !strings.HasPrefix(pe[i], ".") {
			return true
		}
	}
	return false
}

// ReadDir lists a directory's entry names in sorted order.
func (f *Files) ReadDir(p string) ([]string, error) {
	entries, err := os.ReadDir(f.Path(p))
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, err
}

// Symlink is ln -s target p.
func (f *Files) Symlink(target, p string) error { return os.Symlink(target, f.Path(p)) }

// Readlink is readlink.
func (f *Files) Readlink(p string) (string, error) { return os.Readlink(f.Path(p)) }

// Device is the filesystem device of p, which stat -c %d prints.
func (f *Files) Device(p string) (uint64, error) {
	if f.DeviceOf != nil {
		return f.DeviceOf(p)
	}
	fi, err := f.Stat(p)
	if err != nil {
		return 0, err
	}
	return uint64(fi.Sys().(*syscall.Stat_t).Dev), nil
}

// ModeString is a file's mode in octal, as stat -c %a prints it.
func (f *Files) ModeString(p string) (string, error) {
	fi, err := f.Stat(p)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%o", fi.Mode().Perm()), nil
}
