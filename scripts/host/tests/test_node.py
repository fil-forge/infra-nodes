"""filone.node: filone_init's checks, the node.env predicates, units and the deploy lock."""

from __future__ import annotations

import fcntl
import os

import pytest
from fakes import FakeClock, FakeRunner, MountedFiles, make_host, write_node

from filone import node as node_mod
from filone.system import Die


@pytest.fixture
def root(tmp_path):
    return str(tmp_path)


def test_load_reads_conf_and_env(root):
    files = MountedFiles(root)
    write_node(files)
    h, _ = make_host(root, files=files)
    n = node_mod.load(h)
    assert n.name == "testnode"
    assert n.node_dir == "/opt/fil-one/nodes/testnode"
    assert n.state_dir == "/mnt/fil-one/control/state"
    assert n.regionkey_name == "region-test-1"
    assert h.env["STAGE"] == "test"
    assert "FILONE_GIT_REF" not in h.env
    assert n.get("FILONE_GIT_REF") == "main"
    assert files.is_dir("/mnt/fil-one/control/state/metrics")
    assert files.mode("/run/fil-one/secrets") == 0o700


def test_load_refuses_non_root(root):
    files = MountedFiles(root)
    write_node(files)
    h, _ = make_host(root, files=files, euid=1000)
    with pytest.raises(Die, match=r"^must run as root$"):
        node_mod.load(h)


def test_load_refuses_another_nodes_env(root):
    files = MountedFiles(root)
    write_node(files, node_env="FILONE_NODE=other\n")
    h, _ = make_host(root, files=files)
    with pytest.raises(Die, match=r"node\.env says node 'other' but this box is 'testnode'"):
        node_mod.load(h)


def test_load_refuses_unmounted_control(root):
    files = MountedFiles(root, unmounted={"/mnt/fil-one/control"})
    write_node(files)
    h, _ = make_host(root, files=files)
    with pytest.raises(Die) as error:
        node_mod.load(h)
    assert error.value.message == (
        "the control volume is not mounted at /mnt/fil-one/control; refusing to run.\n"
        "       'findmnt /mnt/fil-one/control' and 'lsblk -f' show what is attached."
    )


def test_load_refuses_a_line_bash_would_expand(root):
    files = MountedFiles(root)
    write_node(files, node_env="FILONE_NODE=testnode\nX=$(reboot)\n")
    h, _ = make_host(root, files=files)
    with pytest.raises(Die, match=r"node\.env:2 holds a value bash would expand"):
        node_mod.load(h)


@pytest.mark.parametrize(("is_mount", "ok"), [(True, True), (False, False)])
def test_state_dir_mount(root, is_mount, ok):
    files = MountedFiles(root)
    write_node(
        files, node_env="FILONE_NODE=testnode\nREGION_LABEL=r\nFILONE_STATE_DIR_IS_MOUNT=true\n"
    )
    files.make_dirs("/mnt/fil-one/control/state")
    if is_mount:
        files.mount_roots.add("/mnt/fil-one/control/state")
    h, _ = make_host(root, files=files)
    if ok:
        node_mod.load(h)
    else:
        with pytest.raises(Die, match="is not a mount point; refusing to run"):
            node_mod.load(h)


def test_telemetry_all_or_none(root):
    files = MountedFiles(root)
    write_node(files, node_env="FILONE_NODE=testnode\nGRAFANA_LOGS_URL=x\n")
    h, _ = make_host(root, files=files)
    n = node_mod.load(h)
    with pytest.raises(Die) as error:
        node_mod.node_ships_telemetry(n)
    assert error.value.message.startswith(
        "/opt/fil-one/nodes/testnode/node.env sets GRAFANA_LOGS_URL but not GRAFANA_LOGS_USER "
    )


def test_sync_systemd_units(root):
    files = MountedFiles(root)
    write_node(files)
    files.write("/opt/fil-one/systemd/filone-a.service", "a\n")
    files.write("/opt/fil-one/systemd/filone-a.timer", "t\n")
    files.write("/etc/systemd/system/filone-old.service", "old\n")
    files.write("/etc/systemd/system/filone-self.service", "self\n")
    files.write("/etc/systemd/system/other.service", "x\n")
    runner = FakeRunner()
    h, out = make_host(
        root, runner=runner, files=files, cgroup="0::/system.slice/filone-self.service\n"
    )
    node_mod.sync_systemd_units(h, "/opt/fil-one")
    assert out.getvalue() == (
        "  installed filone-a.service\n"
        "  installed filone-a.timer\n"
        "  removing filone-old.service, which the checkout no longer has\n"
        "  removing filone-self.service, which the checkout no longer has\n"
        "    it is the unit this run is inside, so it is disabled and left to exit\n"
    )
    assert runner.lines == [
        "systemctl disable --now filone-old.service",
        "systemctl disable filone-self.service",
        "systemctl daemon-reload",
    ]
    assert files.read_text("/etc/systemd/system/filone-a.service") == "a\n"
    assert files.exists("/etc/systemd/system/other.service")
    runner.calls.clear()
    node_mod.sync_systemd_units(h, "/opt/fil-one")
    assert runner.calls == []


def test_deploy_lock_waits_then_dies(root):
    files = MountedFiles(root)
    write_node(files)
    clock = FakeClock()
    h, _ = make_host(root, files=files, clock=clock)
    n = node_mod.load(h)
    holder = os.open(files.path(node_mod.DEPLOY_LOCK_FILE), os.O_WRONLY | os.O_CREAT)
    fcntl.flock(holder, fcntl.LOCK_EX)
    try:
        with pytest.raises(Die) as error:
            node_mod.take_deploy_lock(n)
    finally:
        os.close(holder)
    assert error.value.message == (
        "another deploy has held /run/fil-one/deploy.lock for 3600s.\n"
        "       'fuser -v /run/fil-one/deploy.lock' names the process holding it."
    )
    assert clock.now >= 1_700_000_000 + 3600
    assert "FILONE_DEPLOY_LOCK_HELD" not in h.env


def test_deploy_lock_taken_and_exported(root):
    files = MountedFiles(root)
    write_node(files)
    h, _ = make_host(root, files=files)
    n = node_mod.load(h)
    node_mod.take_deploy_lock(n)
    assert h.env["FILONE_DEPLOY_LOCK_HELD"] == "1"
    probe = os.open(files.path(node_mod.DEPLOY_LOCK_FILE), os.O_WRONLY)
    with pytest.raises(BlockingIOError):
        fcntl.flock(probe, fcntl.LOCK_EX | fcntl.LOCK_NB)
    os.close(probe)
    h.locks.release_all()


def test_deploy_lock_skipped_when_parent_holds_it(root):
    files = MountedFiles(root)
    write_node(files)
    h, _ = make_host(root, files=files, env={"FILONE_DEPLOY_LOCK_HELD": "1"})
    n = node_mod.load(h)
    node_mod.take_deploy_lock(n)
    assert h.locks.held == {}
