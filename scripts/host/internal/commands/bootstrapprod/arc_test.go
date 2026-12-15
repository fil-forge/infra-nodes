package bootstrapprod

import (
	"os"
	"syscall"
	"testing"
)

// The ZFS ARC cap.
func TestARC(t *testing.T) {
	cases(t, []testCase{
		{"zfs.conf already holds the cap", func(f *fixture) {
			f.Write("/etc/modprobe.d/zfs.conf", expectZFSConf+"\n")
			ino := inode(f, "/etc/modprobe.d/zfs.conf")
			f.expectSuccess()
			f.Check(inode(f, "/etc/modprobe.d/zfs.conf") == ino && !f.printed("wrote /etc/modprobe.d/zfs.conf"), "leaves zfs.conf as it was")
			f.Check(!f.called(`^(lsinitramfs|update-initramfs)`), "leaves the initramfs alone")
		}},
		{"initramfs holding the zfs module", func(f *fixture) {
			f.initramfs = "usr/lib/modules/7.0.0-1-generic/kernel/zfs/zfs.ko.zst\n"
			f.expectSuccess()
			f.Check(f.called(`^update-initramfs -u -k all$`), "builds the initramfs again")
		}},
		{"initramfs that cannot be listed", func(f *fixture) {
			f.lsinitramfsFails = true
			f.run()
			f.Check(f.failed(), "exits non-zero")
			f.Check(f.said("check 'zfs arc cap' failed"), "names the check 'zfs arc cap'")
			f.Check(f.said("run 'update-initramfs -u -k all'"), "says to update the initramfs by hand")
		}},
		{"zfs.conf with other options", func(f *fixture) {
			f.Write("/etc/modprobe.d/zfs.conf", "options zfs zfs_arc_max=17179869184\n")
			f.resnapshot()
			f.expectCheckFailure("zfs arc cap")
			f.Check(f.said("+options zfs zfs_arc_max=322122547200"), "shows how the file differs")
		}},
	})
}

// inode is a file's inode number, which a write through a temporary file and
// a rename changes.
func inode(f *fixture, p string) uint64 {
	fi, err := os.Stat(f.Files.Path(p))
	if err != nil {
		return 0
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}
