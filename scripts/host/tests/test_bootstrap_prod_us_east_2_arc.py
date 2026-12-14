"""bootstrap-prod-us-east-2.py: the ZFS ARC cap.

The Python form of bootstrap-prod-us-east-2.arc.test.sh.
"""

from __future__ import annotations

from bootstrap_prod_fakes import EXPECT_ZFS_CONF, new_case

ZFS_CONF = "/etc/modprobe.d/zfs.conf"


def test_zfs_conf_already_holds_the_cap(tmp_path):
    c = new_case(tmp_path)
    c.files.make_dirs("/etc/modprobe.d")
    c.files.write(ZFS_CONF, EXPECT_ZFS_CONF + "\n")
    before = c.files.mtime(ZFS_CONF)
    c.expect_success()
    # Files writes no install command, so the file's own mtime and bytes stand
    # for `install -m ... /etc/modprobe.d/zfs.conf`.
    assert c.files.mtime(ZFS_CONF) == before and c.read(ZFS_CONF) == EXPECT_ZFS_CONF + "\n", (
        "leaves zfs.conf as it was"
    )
    assert c.not_called(r"^(lsinitramfs|update-initramfs)"), "leaves the initramfs alone"


def test_initramfs_holding_the_zfs_module(tmp_path):
    c = new_case(tmp_path)
    c.runner.initramfs = "usr/lib/modules/7.0.0-1-generic/kernel/zfs/zfs.ko.zst\n"
    c.expect_success()
    assert c.called(r"^update-initramfs -u -k all$"), "builds the initramfs again"


def test_initramfs_that_cannot_be_listed(tmp_path):
    c = new_case(tmp_path)
    c.runner.lsinitramfs_fails = True
    c.run()
    assert c.failed(), "exits non-zero"
    assert c.said("check 'zfs arc cap' failed"), "names the check 'zfs arc cap'"
    assert c.said("run 'update-initramfs -u -k all'"), "says to update the initramfs by hand"


def test_zfs_conf_with_other_options(tmp_path):
    c = new_case(tmp_path)
    c.files.make_dirs("/etc/modprobe.d")
    c.files.write(ZFS_CONF, "options zfs zfs_arc_max=17179869184\n")
    c.snapshot()
    c.expect_check_failure("zfs arc cap")
    assert c.said("+options zfs zfs_arc_max=322122547200"), "shows how the file differs"
