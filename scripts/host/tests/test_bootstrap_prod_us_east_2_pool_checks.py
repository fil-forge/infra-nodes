"""bootstrap-prod-us-east-2.py: refusing a host, checkout or pool it cannot use.

The Python form of bootstrap-prod-us-east-2.pool-checks.test.sh.
"""

from __future__ import annotations

import pytest
from bootstrap_prod_fakes import new_case

GOOD = ("nvme-FIRST_DRIVE", "nvme-SECOND_DRIVE")


def test_not_root(tmp_path):
    c = new_case(tmp_path)
    c.euid = 1000
    c.expect_check_failure("root")


def test_not_in_a_git_checkout(tmp_path):
    c = new_case(tmp_path)
    c.runner.checkout = None
    c.expect_check_failure("checkout")


@pytest.mark.parametrize(
    "elsewhere", ["/root/fil-one/infra-nodes", "/mnt/data/fil-one/infra-nodes"]
)
def test_checkout_elsewhere(tmp_path, elsewhere):
    c = new_case(tmp_path)
    c.runner.checkout = elsewhere
    c.expect_check_failure("checkout")
    assert c.said("belongs at /opt/fil-one/infra-nodes"), "names the expected location"


def test_old_compose(tmp_path):
    c = new_case(tmp_path)
    c.runner.compose_version = "2.39.1"
    c.expect_check_failure("compose version")


def test_pool_not_imported(tmp_path):
    c = new_case(tmp_path)
    c.runner.zpool_imported = False
    c.expect_check_failure("pool imported")


def test_pool_at_another_mount_point(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data", "mountpoint", "/data")
    c.expect_check_failure("pool mountpoint")


def test_pool_not_mounted(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data", "mounted", "no")
    c.expect_check_failure("pool mounted")


def test_pool_mounted_by_hand_with_canmount_noauto(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data", "canmount", "noauto")
    c.expect_check_failure("pool canmount")


def test_pool_degraded(tmp_path):
    c = new_case(tmp_path)
    c.runner.zpool_props["health"] = "DEGRADED"
    c.expect_check_failure("pool health")


def test_pool_health_unreadable(tmp_path):
    c = new_case(tmp_path)
    c.runner.zpool_get_fails.add("health")
    c.expect_check_failure("pool health")


def test_one_mirror_member(tmp_path):
    c = new_case(tmp_path)
    c.write_pool_status("nvme-FIRST_DRIVE")
    c.expect_check_failure("pool mirror")


def test_member_faulted_while_the_pool_reads_online(tmp_path):
    c = new_case(tmp_path)
    c.write_pool_status("nvme-FIRST_DRIVE", "nvme-SECOND_DRIVE:FAULTED")
    c.expect_check_failure("pool mirror")


def test_member_named_by_kernel_name(tmp_path):
    c = new_case(tmp_path)
    c.write_pool_status("nvme0n1", "nvme-SECOND_DRIVE")
    c.expect_check_failure("pool mirror")


def test_pool_with_a_log_device(tmp_path):
    c = new_case(tmp_path)
    c.write_pool_status(
        *GOOD, extra="\tlogs\n\t  nvme-LOG_DRIVE          ONLINE       0     0     0\n"
    )
    c.expect_check_failure("pool mirror")


def test_member_counting_checksum_errors_while_online(tmp_path):
    c = new_case(tmp_path)
    c.write_pool_status("nvme-FIRST_DRIVE", "nvme-SECOND_DRIVE:ONLINE:3")
    c.expect_check_failure("pool errors")
    assert c.said("nvme-SECOND_DRIVE=0/0/3"), "names the member and its counts"


def test_pool_row_counting_write_errors(tmp_path):
    c = new_case(tmp_path)
    c.write_pool_status(*GOOD, pool_row_counts="0     2     0")
    c.expect_check_failure("pool errors")
    assert c.said("data=0/2/0"), "names the pool and its counts"


def test_vdev_row_counting_read_errors(tmp_path):
    c = new_case(tmp_path)
    c.write_pool_status(*GOOD, vdev_row_counts="1.2K     0     0")
    c.expect_check_failure("pool errors")
    assert c.said("mirror-0=1.2K/0/0"), "names the vdev and its counts"


def test_pool_reporting_data_errors(tmp_path):
    c = new_case(tmp_path)
    c.write_pool_status(*GOOD, data_errors="1 data errors, use '-v' for a list")
    c.expect_check_failure("pool errors")


def test_pool_built_with_another_ashift(tmp_path):
    c = new_case(tmp_path)
    c.runner.zpool_props["ashift"] = "9"
    c.expect_check_failure("pool properties")


def test_pool_without_autotrim(tmp_path):
    c = new_case(tmp_path)
    c.runner.zpool_props["autotrim"] = "off"
    c.expect_check_failure("pool properties")


@pytest.mark.parametrize(
    ("prop", "value"),
    [("compression", "off"), ("atime", "on"), ("xattr", "on"), ("acltype", "off")],
)
def test_pool_with_another_property(tmp_path, prop, value):
    c = new_case(tmp_path)
    c.zfs_set("data", prop, value)
    c.expect_check_failure("pool properties")


def test_pool_acltype_read_back_as_posixacl(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data", "acltype", "posixacl")
    c.expect_success()


def test_zpool_status_unreadable(tmp_path):
    c = new_case(tmp_path)
    c.runner.zpool_status_fails = True
    c.expect_check_failure("pool mirror")


def test_pool_unencrypted(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data", "encryption", "off")
    c.expect_check_failure("pool encryption")


def test_encryption_unreadable(tmp_path):
    c = new_case(tmp_path)
    c.runner.get_fails.add("encryption")
    c.expect_check_failure("pool encryption")


def test_key_not_loaded(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data", "keystatus", "unavailable")
    c.expect_check_failure("pool key status")


def test_key_not_read_from_the_key_file(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data", "keylocation", "prompt")
    c.expect_check_failure("pool key location")


def test_pool_size_unreadable(tmp_path):
    c = new_case(tmp_path)
    c.runner.zpool_get_fails.add("size")
    c.expect_check_failure("pool size")
