"""bootstrap-prod-us-east-2.py: refusing the key unit and Docker drop-in it finds.

The Python form of bootstrap-prod-us-east-2.unit-checks.test.sh.
"""

from __future__ import annotations

from bootstrap_prod_fakes import (
    DROPIN_PATH,
    GUARD,
    KEY_UNIT_PATH,
    LOAD_KEY,
    exec_line,
    new_case,
)

OVERRIDE = "/etc/systemd/system/docker.service.d/99-override.conf"


def test_key_unit_not_enabled(tmp_path):
    c = new_case(tmp_path)
    c.runner.enabled["zfs-load-key-data.service"] = "disabled"
    c.expect_check_failure("key unit")


def test_key_unit_static(tmp_path):
    c = new_case(tmp_path)
    c.runner.enabled["zfs-load-key-data.service"] = "static"
    c.expect_check_failure("key unit")


def test_key_unit_file_missing(tmp_path):
    c = new_case(tmp_path)
    c.files.remove(KEY_UNIT_PATH)
    c.snapshot()
    c.expect_check_failure("key unit")


def test_key_unit_without_its_boot_dependency(tmp_path):
    c = new_case(tmp_path)
    c.write_key_unit(
        "[Unit]\nDescription=Load the ZFS encryption key for the data pool\n\n"
        "[Service]\nType=oneshot\nExecStart=/sbin/zfs load-key data\n"
    )
    c.snapshot()
    c.expect_check_failure("key unit")
    assert c.said("+WantedBy=zfs-mount.service"), "shows how the unit differs"


def test_a_drop_in_replaces_the_key_units_execstart(tmp_path):
    c = new_case(tmp_path)
    c.runner.key_execstart = (
        "{ path=/bin/true ; argv[]=/bin/true ; ignore_errors=no ; start_time=[n/a] ;"
        " stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }\n"
    )
    c.expect_check_failure("key unit")


def test_a_drop_in_ignores_the_key_loading_commands_failure(tmp_path):
    c = new_case(tmp_path)
    c.runner.key_execstart = exec_line(LOAD_KEY, "yes")
    c.expect_check_failure("key unit")


def test_key_file_does_not_unlock_the_pool(tmp_path):
    c = new_case(tmp_path)
    c.runner.load_key_fails = True
    c.expect_check_failure("pool key file")


def test_docker_drop_in_missing(tmp_path):
    c = new_case(tmp_path)
    c.runner.docker_dropins = ""
    c.expect_check_failure("docker drop-in")


def test_docker_drop_in_file_gone_while_systemd_still_lists_it(tmp_path):
    c = new_case(tmp_path)
    c.files.remove(DROPIN_PATH)
    c.snapshot()
    c.expect_check_failure("docker drop-in")


def test_docker_drop_in_without_the_mount_guard(tmp_path):
    c = new_case(tmp_path)
    c.write_docker_dropin("[Unit]\nWants=zfs-mount.service\nAfter=zfs-mount.service\n")
    c.snapshot()
    c.expect_check_failure("docker drop-in")
    assert c.said("+ExecStartPre="), "shows how the drop-in differs"


def test_a_later_drop_in_empties_execstartpre(tmp_path):
    c = new_case(tmp_path)
    c.runner.docker_dropins = f"{DROPIN_PATH}\n{OVERRIDE}\n"
    c.runner.docker_execstartpre = ""
    c.expect_check_failure("docker drop-in")


def test_a_later_drop_in_ignores_the_guards_failure(tmp_path):
    c = new_case(tmp_path)
    c.runner.docker_dropins = f"{DROPIN_PATH}\n{OVERRIDE}\n"
    c.runner.docker_execstartpre = exec_line(GUARD, "yes")
    c.expect_check_failure("docker drop-in")
