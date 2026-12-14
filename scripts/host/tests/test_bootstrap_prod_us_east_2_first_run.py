"""bootstrap-prod-us-east-2.py: a clean first run, a second, and daemon.json.

The Python form of bootstrap-prod-us-east-2.first-run.test.sh.
"""

from __future__ import annotations

from bootstrap_prod_fakes import (
    CHANGES,
    EXPECT_ALLOY_QUOTA,
    EXPECT_BLOB_BUDGET,
    EXPECT_BLOBS_QUOTA,
    EXPECT_CADDY_QUOTA,
    EXPECT_OPENBAO_RESERVATION,
    EXPECT_PIRI_QUOTA,
    EXPECT_POSTGRES_RESERVATION,
    EXPECT_SEGMENTS_QUOTA,
    EXPECT_STATE_QUOTA,
    EXPECT_ZFS_CONF,
    new_case,
)


def test_clean_first_run_then_a_second(tmp_path):
    c = new_case(tmp_path)
    c.run()
    assert c.succeeded(), f"succeeds\n{c.stderr}"
    assert c.prop_is("data/fil-one/control/postgres", "reservation", EXPECT_POSTGRES_RESERVATION), (
        "creates control/postgres with its reservation"
    )
    assert c.prop_is("data/fil-one/control/openbao", "reservation", EXPECT_OPENBAO_RESERVATION), (
        "creates control/openbao with its reservation"
    )
    assert c.prop_is("data/fil-one/control/state", "quota", EXPECT_STATE_QUOTA), (
        "creates control/state with its quota"
    )
    assert c.prop_is("data/fil-one/control/caddy", "quota", EXPECT_CADDY_QUOTA), (
        "creates control/caddy with its quota"
    )
    assert c.prop_is("data/fil-one/control/alloy", "quota", EXPECT_ALLOY_QUOTA), (
        "creates control/alloy with its quota"
    )
    assert c.prop_is("data/fil-one/piri", "quota", EXPECT_PIRI_QUOTA), "creates piri with its quota"
    assert c.prop_is("data/fil-one/ingot/segments", "quota", EXPECT_SEGMENTS_QUOTA), (
        "creates ingot/segments with its quota"
    )
    assert c.prop_is("data/fil-one/ingot/blobs", "quota", EXPECT_BLOBS_QUOTA), (
        "creates ingot/blobs with its quota"
    )
    assert c.called(r"^zfs load-key -n data$"), "tries the key file without loading it"
    assert c.count_calls(r"^zfs create") == 8, "creates exactly eight datasets"
    assert c.called(r"^zfs get .*mountpoint data/fil-one/ingot/blobs$"), (
        "checks where the blobs dataset mounted"
    )
    assert '"log-driver": "json-file"' in c.read("/etc/docker/daemon.json"), (
        "writes daemon.json with json-file rotation"
    )
    assert c.called(r"^systemctl restart docker"), "restarts Docker for the new daemon.json"
    assert c.called(r"^docker network create --subnet 172\.18\.0\.0/16 filone"), (
        "creates the filone network"
    )
    conf = "/etc/fil-one/node.conf"
    assert c.has_line(conf, "FILONE_NODE=prod/us-east-2"), "writes node.conf for prod/us-east-2"
    assert c.has_line(conf, "FILONE_MACHINE=a"), "node.conf names machine a"
    assert c.has_line(conf, "FILONE_GIT_REF=main"), "node.conf tracks main"
    assert c.has_line(conf, "FILONE_CHECKOUT=/opt/fil-one/infra-nodes"), (
        "node.conf names the checkout"
    )
    assert c.has_line("/etc/modprobe.d/zfs.conf", EXPECT_ZFS_CONF), (
        "caps the ARC from the next boot"
    )
    assert c.not_called(r"/sys/module/zfs"), "leaves the running ARC alone"
    assert c.called(r"^lsinitramfs /boot/initrd\.img-7\.0\.0-1-generic$"), (
        "looks for the zfs module in the running kernel's initramfs"
    )
    assert c.not_called(r"^update-initramfs"), "leaves an initramfs without the zfs module alone"
    assert c.has_line("/etc/tmpfiles.d/filone.conf", "d /run/fil-one/secrets 0700 root root -"), (
        "writes the tmpfiles.d entries"
    )
    assert c.files.is_dir("/run/fil-one/secrets"), "creates the secrets tmpfs directory"
    assert c.files.is_file("/etc/systemd/system/filone-reconcile.timer"), (
        "installs the systemd units"
    )
    assert c.not_called(r"^systemctl enable"), "does not enable any unit"
    assert c.files.is_nonempty("/etc/fil-one/bootstrap-complete"), "writes the completion stamp"
    assert c.printed(f"INGOT_LOCAL_BLOB_MAX_BYTES={EXPECT_BLOB_BUDGET}"), (
        "prints the Ingot blob budget"
    )
    assert c.no_temporary_file(), "leaves no temporary file"
    assert c.only_ufw_status(), "calls ufw only to read its status"

    # second run
    c.runner.calls.clear()
    before = c.root_files()
    c.run()
    assert c.succeeded(), f"succeeds\n{c.stderr}"
    assert c.not_called(CHANGES), "changes nothing"
    assert c.root_files() == before, "leaves every file as it was, the stamp included"
    assert c.printed(f"INGOT_LOCAL_BLOB_MAX_BYTES={EXPECT_BLOB_BUDGET}"), (
        "still prints the Ingot blob budget"
    )
    assert c.only_ufw_status(), "calls ufw only to read its status"

    # daemon.json matches while containers run
    c.runner.calls.clear()
    c.runner.containers = "0123456789ab\n"
    c.run()
    assert c.succeeded(), f"succeeds\n{c.stderr}"
    assert c.not_called(CHANGES), "changes nothing"


def test_daemon_json_with_other_settings(tmp_path):
    c = new_case(tmp_path)
    c.files.make_dirs("/etc/docker")
    other = '{"data-root": "/srv/docker", "iptables": false}'
    c.files.write("/etc/docker/daemon.json", other + "\n")
    c.run()
    assert c.failed(), "exits non-zero"
    assert c.said("check 'docker log config' failed"), "names the check 'docker log config'"
    assert c.said('"data-root": "/srv/docker"'), "shows how the file differs"
    assert c.has_line("/etc/docker/daemon.json", other), "leaves daemon.json as it was"
    assert c.not_called(CHANGES), "changes nothing"
    assert c.only_ufw_status(), "calls ufw only to read its status"
