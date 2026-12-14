"""bootstrap-prod-us-east-2.py: the node directory's binds.

The Python form of bootstrap-prod-us-east-2.node-dir.test.sh. nodes/prod/us-east-2
binds the datasets this script creates. Read statically, without docker: every
bind in its compose files is written as a source line followed by its target
line.
"""

from __future__ import annotations

import os
import re

from bootstrap_prod_fakes import new_case

from filone.scripts import bootstrap_prod_us_east_2 as bootstrap

NODE_DIR = os.path.join(bootstrap.running_from(), "nodes", "prod", "us-east-2")


def _binds() -> list[tuple[str, str, str]]:
    """One entry per bind: project, source, target."""
    binds = []
    for project in ("platform", "apps"):
        source = ""
        with open(os.path.join(NODE_DIR, project, "compose.yml"), encoding="utf-8") as handle:
            for line in handle:
                fields = line.split()
                first = fields[0] if fields else ""
                second = fields[1] if len(fields) > 1 else ""
                if first == "source:":
                    source = second
                    continue
                if first == "target:" and source:
                    binds.append((project, source, second))
                source = ""
    return binds


def _node_value(name: str) -> str:
    """The last NAME=value in node.env, as sed | tail -1 read it."""
    value = ""
    with open(os.path.join(NODE_DIR, "node.env"), encoding="utf-8") as handle:
        for line in handle:
            match = re.fullmatch(rf"{name}=(.*)", line.rstrip("\n"))
            if match:
                value = match.group(1)
    return value


def test_the_node_directory_matches_the_datasets(tmp_path):
    c = new_case(tmp_path)
    c.run()
    assert c.succeeded(), f"succeeds\n{c.stderr}"
    # Each dataset the run created, as the mount point bootstrap checked it at.
    mounts = [
        f"/mnt/data/{match.group(1)}"
        for line in c.runner.lines
        if (match := re.fullmatch(r"zfs create .* data/(fil-one/[^ ]+)", line))
    ]
    binds = _binds()

    def bind_source(project: str, target: str) -> str:
        return "\n".join(s for p, s, t in binds if p == project and t == target)

    def mount_of(path: str) -> str:
        best = ""
        for mount in mounts:
            if f"{path}/".startswith(f"{mount}/") and len(mount) > len(best):
                best = mount
        return best

    assert _node_value("FILONE_CONTROL_DIR") == "/mnt/data/fil-one/control", (
        "node.env's control directory is the control datasets' parent"
    )
    assert _node_value("FILONE_STATE_DIR_IS_MOUNT") == "true", (
        "node.env has filone_init require control/state to be mounted"
    )
    assert _node_value("FILONE_DATA_DIR") == "/mnt/data/fil-one/ingot", (
        "node.env's data directory is the Ingot datasets' parent"
    )
    assert mount_of(bind_source("platform", "/var/lib/postgresql")) == (
        "/mnt/data/fil-one/control/postgres"
    ), "Postgres is bound to control/postgres"
    assert mount_of(bind_source("platform", "/openbao/file")) == (
        "/mnt/data/fil-one/control/openbao"
    ), "OpenBao is bound to control/openbao"
    assert mount_of(bind_source("platform", "/srv/filone/.well-known")) == (
        "/mnt/data/fil-one/control/state"
    ), "the status document is served from control/state"
    assert mount_of(bind_source("platform", "/metrics")) == "/mnt/data/fil-one/control/state", (
        "the deploy stamps are read from control/state"
    )
    assert mount_of(bind_source("platform", "/data")) == "/mnt/data/fil-one/control/caddy", (
        "Caddy's certificates are on control/caddy"
    )
    assert mount_of(bind_source("platform", "/config")) == "/mnt/data/fil-one/control/caddy", (
        "Caddy's autosaved config is on control/caddy"
    )
    assert bind_source("platform", "/var/lib/alloy/data") == "/mnt/data/fil-one/control/alloy", (
        "Alloy's write-ahead log is control/alloy"
    )
    assert mount_of(bind_source("apps", "/data/piri")) == "/mnt/data/fil-one/piri", (
        "the Piri is bound to a directory on the piri dataset"
    )
    assert bind_source("apps", "/data/piri") != "/mnt/data/fil-one/piri", (
        "the Piri's directory is below the dataset's mount point"
    )
    assert bind_source("apps", "/data") == "/mnt/data/fil-one/ingot/blobs", (
        "Ingot's data directory is ingot/blobs"
    )
    assert bind_source("apps", "/data/segments") == "/mnt/data/fil-one/ingot/segments", (
        "Ingot's segments are ingot/segments"
    )
    # Every bind from /mnt, named above or not, lies on a dataset the run
    # created rather than on a parent such as control, which has no quota of
    # its own.
    off_dataset = [s for _, s, _ in binds if s.startswith("/mnt/") and not mount_of(s)]
    assert not off_dataset, "binds nothing from /mnt outside the created datasets"
