"""Prepare the Servers.com host for the staging/eu-central-3 FilOne appliance.

One host, not every staging node: the checkout path, the host Caddyfile and
the data directories below are this machine's. Another bare-metal node gets a
script of its own rather than a flag on this one.

This script owns only FilOne paths, units, Docker networking and the one Caddy
import below. Lotus, Caddy's other sites and unrelated host workloads remain
under their existing owner.

It runs before node.conf exists, so it does not load the Node: it writes
node.conf. A command that fails stops the script with that command's exit
status, as `set -e` did.
"""

from __future__ import annotations

import re
import time

from filone.scripts import reload_staging_host_caddy
from filone.system import DEVNULL, PASS, Die, Host

CHECKOUT = "/root/fil-one/infra-nodes"
CADDYFILE = "/root/storacha/caddy/Caddyfile"
SNIPPET = f"{CHECKOUT}/nodes/staging/eu-central-3/platform/config/caddy/host-caddy.caddy"
IMPORT = f"import {SNIPPET}"
FILONE_SUBNET = "172.18.0.0/16"

# Postgres's directory too: the image keeps the cluster 0700 in 18/docker
# below it, and its postgres user has to pass through to reach that.
DATA_DIRS = (
    "/mnt/data/fil-one/control/openbao",
    "/mnt/data/fil-one/control/state/metrics",
    "/mnt/data/fil-one/data/piri-0",
    "/mnt/data/fil-one/data/piri-1",
    "/mnt/data/fil-one/data/piri-2",
    "/var/lib/fil-one/ingot",
    "/var/lib/fil-one/postgresql",
)
RUN_DIRS = ("/run/fil-one", "/run/fil-one/secrets", "/run/fil-one/bao")

TMPFILES = """\
d /run/fil-one 0700 root root -
d /run/fil-one/secrets 0700 root root -
d /run/fil-one/bao 0700 root root -
"""

NODE_CONF = """\
FILONE_NODE=staging/eu-central-3
FILONE_CHECKOUT=/root/fil-one/infra-nodes
FILONE_GIT_REF=main
FILONE_HOST_CADDY=true
"""

UFW_RULES = (
    ("443", "FilOne Docker to host Caddy"),
    ("4318", "FilOne Docker to host Alloy OTLP"),
)


class _Failed(Exception):
    """A command failed; exit with its status, as `set -e` did."""

    def __init__(self, status: int) -> None:
        super().__init__(status)
        self.status = status


def _must(h: Host, *argv: str) -> None:
    """Run a command with its output passed through; stop the script if it fails."""
    result = h.run(*argv, stdout=PASS, stderr=PASS)
    if not result.ok:
        raise _Failed(result.status)


def check_compose(h: Host) -> None:
    """Refuse a Compose older than 2.40.

    This host brings its own Docker, so it is the one place an old Compose can
    appear. deploy-apps.py runs `pull --policy missing`, and 2.40 is the oldest
    Compose verified to have it. The version reads like 2.40.3+ds1-0ubuntu1 or
    5.7.0; only the major and minor are compared.
    """
    result = h.run("docker", "compose", "version", "--short", stderr=DEVNULL)
    if not result.ok:
        raise Die("the docker compose plugin is not installed")
    compose_version = result.out
    match = re.match(r"v?([0-9]+)\.([0-9]+)", compose_version)
    if match is None:
        raise Die(f"cannot read the Compose version from '{compose_version}'")
    major, minor = int(match.group(1)), int(match.group(2))
    if major < 2 or (major == 2 and minor < 40):
        raise Die(f"Docker Compose {compose_version} is installed; FilOne needs 2.40 or later")


def ensure_network(h: Host) -> None:
    if h.run("docker", "network", "inspect", "filone", stdout=DEVNULL, stderr=DEVNULL).ok:
        result = h.run(
            "docker",
            "network",
            "inspect",
            "-f",
            "{{(index .IPAM.Config 0).Subnet}}",
            "filone",
            stderr=PASS,
        )
        if not result.ok:
            raise _Failed(result.status)
        actual_subnet = result.out
        if actual_subnet != FILONE_SUBNET:
            raise Die(f"filone network uses {actual_subnet}, expected {FILONE_SUBNET}")
    else:
        _must(h, "docker", "network", "create", "--subnet", FILONE_SUBNET, "filone")


def install_units(h: Host) -> None:
    """install -m 0644 filone-*.service filone-*.timer /etc/systemd/system/

    A pattern that matches nothing reaches install as it is, which says it
    cannot stat it, copies the rest and fails.
    """
    failed = False
    for suffix in (".service", ".timer"):
        names = [
            name
            for name in h.files.listdir(f"{CHECKOUT}/systemd")
            if name.startswith("filone-") and name.endswith(suffix)
        ]
        if not names:
            h.warn(
                f"install: cannot stat '{CHECKOUT}/systemd/filone-*{suffix}':"
                " No such file or directory"
            )
            failed = True
        for name in names:
            h.files.copy(f"{CHECKOUT}/systemd/{name}", f"/etc/systemd/system/{name}", 0o644)
    if failed:
        raise _Failed(1)


def iso_seconds(h: Host) -> str:
    """`date -Is`: local time to the second, with the offset as +00:00."""
    stamp = time.strftime("%Y-%m-%dT%H:%M:%S%z", time.localtime(h.clock()))
    return f"{stamp[:-2]}:{stamp[-2:]}"


def main(h: Host, argv: list[str]) -> int:
    try:
        bootstrap(h)
    except _Failed as failure:
        return failure.status
    return 0


def bootstrap(h: Host) -> None:
    if h.euid != 0:
        raise Die("must run as root")

    if not h.files.is_dir(f"{CHECKOUT}/.git"):
        raise Die(f"expected checkout at {CHECKOUT}")
    if not h.files.is_readable(SNIPPET):
        raise Die(f"staging Caddy snippet is missing: {SNIPPET}")
    if not h.files.is_readable(CADDYFILE):
        raise Die(f"host Caddyfile is missing: {CADDYFILE}")
    if not reload_staging_host_caddy.have_command(h, "docker"):
        raise Die("docker is not installed")
    check_compose(h)
    if not reload_staging_host_caddy.have_command(h, "ufw"):
        raise Die("ufw is not installed")

    for directory in DATA_DIRS:
        h.files.install_dir(directory, 0o755)
    for directory in RUN_DIRS:
        h.files.install_dir(directory, 0o700)
    h.files.install_dir("/etc/fil-one", 0o755)
    h.files.write("/etc/tmpfiles.d/filone.conf", TMPFILES)

    ensure_network(h)

    h.files.write("/etc/fil-one/node.conf", NODE_CONF)

    install_units(h)
    _must(h, "systemctl", "daemon-reload")

    # grep -qxF: a whole line equal to the import, the last one with or
    # without its newline.
    if IMPORT not in h.files.read_or(CADDYFILE).split("\n"):
        h.files.append(
            CADDYFILE,
            "\n# FilOne staging appliance. The snippet stays in the checked-out repository.\n"
            f"{IMPORT}\n",
        )

    for port, comment in UFW_RULES:
        _must(
            h,
            "ufw",
            "allow",
            "from",
            FILONE_SUBNET,
            "to",
            "any",
            "port",
            port,
            "proto",
            "tcp",
            "comment",
            comment,
        )

    _must(h, f"{CHECKOUT}/scripts/host/reload-staging-host-caddy.py")
    h.files.write("/etc/fil-one/bootstrap-complete", iso_seconds(h) + "\n")
    h.say("staging bootstrap complete")
