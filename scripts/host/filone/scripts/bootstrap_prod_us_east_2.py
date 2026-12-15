"""Prepare the IST-1 host for the prod/us-east-2 FilOne appliance.

One host, as with bootstrap-staging-eu-central-3.py: the pool, the dataset
layout and the checks below are this machine's, and another node gets a
script of its own.

Run as root from the node's checkout, once before anything holds state and
again whenever in doubt. A second run changes nothing:

  cd /opt/fil-one/infra-nodes
  JUMP_HOST_ADDRESS=<jump host address> scripts/host/bootstrap-prod-us-east-2.py

The checkout is at /opt/fil-one/infra-nodes on the OS disk, as on the cloud
nodes, and section 1 refuses to run from anywhere else. It holds no state, so
it needs nothing the pool gives, and on the OS disk the scripts are still
there for whoever repairs a pool that is locked or missing.

The host arrives with its ZFS pool built, its key unit and Docker drop-in in
place, and SSH admitted from the jump host only, all as
docs/decisions/2026-11-prod-us-east-2.md records. Section 1 checks
all of that, and everything the later sections would refuse, before
anything changes; a failed check stops the run and names itself. Section 2
creates the node's datasets, section 3 sets Docker's log rotation, section 4
caps the ZFS ARC from the next boot on, and section 5 does what the staging
bootstrap does for FilOne's own paths, network, node.conf and units.

It never adds, removes or reorders a firewall rule. The host has no
out-of-band console, so a lost SSH rule leaves a provider ticket as the only
way back in. UFW does not filter ports Docker publishes; the node's compose
files decide those.

It does not enable the timers: provision-platform.py needs to run first, and
the runbook enables them after it.

It runs before node.conf exists, so it does not load the node: it writes
node.conf.
"""

from __future__ import annotations

import os
import re
from dataclasses import dataclass

from filone import node as node_mod
from filone.system import DEVNULL, PASS, Die, Host

SCRIPT = "bootstrap-prod-us-east-2.py"

CHECKOUT = "/opt/fil-one/infra-nodes"
NODE = "prod/us-east-2"
MACHINE = "a"
POOL = "data"
POOL_MOUNTPOINT = "/mnt/data"
POOL_KEYLOCATION = "file:///etc/zfs/keys/data.key"
KEY_UNIT = "zfs-load-key-data.service"
DOCKER_DROPIN = "/etc/systemd/system/docker.service.d/10-zfs-mounted.conf"
KEY_UNIT_FILE = f"/etc/systemd/system/{KEY_UNIT}"
DAEMON_JSON = "/etc/docker/daemon.json"
ZFS_MODPROBE_CONF = "/etc/modprobe.d/zfs.conf"
STAMP = "/etc/fil-one/bootstrap-complete"
# The same fixed subnet as staging. Nothing on this host filters by it today;
# it is fixed so that a later rule can.
FILONE_SUBNET = "172.18.0.0/16"

MIB = 1048576
GIB = 1024 * MIB
# The ZFS ARC's ceiling, sized in docs/decisions/2026-11-prod-us-east-2.md
# from the memory everything else on the host needs.
ARC_MAX = 300 * GIB

# Docker's log rotation: json-file for every container this Docker creates.
# A change applies only to containers created after the restart, so it is made
# before the first one exists.
DAEMON_JSON_TEXT = """\
{
  "log-driver": "json-file",
  "log-opts": {
    "max-size": "50m",
    "max-file": "5"
  }
}
"""

# The ARC cap: the zfs module reads it when it loads, at boot. The file holds
# this one line, exactly what the runbook's hand-run command writes, so a run
# after that command finds it the same.
ZFS_MODPROBE_TEXT = f"options zfs zfs_arc_max={ARC_MAX}\n"

# The key unit, as docs/decisions/2026-11-prod-us-east-2.md gives it: it loads
# the pool's key before zfs-mount.service mounts the pool.
KEY_UNIT_TEXT = """\
[Unit]
Description=Load the ZFS encryption key for the data pool
DefaultDependencies=no
After=zfs-import.target
Before=zfs-mount.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'zfs get -H -o value keystatus data | grep -qx available || zfs load-key data'

[Install]
WantedBy=zfs-mount.service
"""

# The Docker drop-in, as docs/decisions/2026-11-prod-us-east-2.md gives it:
# Docker waits for the pool to mount and refuses to start while the pool is
# missing or any dataset on it is unmounted.
DOCKER_DROPIN_TEXT = """\
[Unit]
Wants=zfs-mount.service
After=zfs-mount.service

[Service]
ExecStartPre=/bin/sh -c 'zfs list -H -o name data >/dev/null && \
! zfs get -H -r -t filesystem -o value mounted data | grep -vqx yes'
"""

TMPFILES_TEXT = """\
d /run/fil-one 0700 root root -
d /run/fil-one/secrets 0700 root root -
d /run/fil-one/bao 0700 root root -
"""

NODE_CONF_TEXT = f"""\
FILONE_NODE={NODE}
FILONE_MACHINE={MACHINE}
FILONE_CHECKOUT={CHECKOUT}
FILONE_GIT_REF=main
"""

# Port 22 from the jump host: `22`, `22/tcp` or the OpenSSH profile, allowed
# or rate-limited, from the address itself or a network that holds it. A rule
# scoped to one interface or one destination address may not admit the
# address SSH arrives on, so it does not count.
SSH_RULE = re.compile(r"^(22(/tcp)?|OpenSSH) +(ALLOW|LIMIT)( IN)? +([0-9.]+(/[0-9]+)?)( |$)")
# Any rule: To, action, direction and the first word of From.
UFW_RULE = re.compile(r"^(.*[^ ]) +(ALLOW|DENY|REJECT|LIMIT)( (IN|OUT|FWD))? +([^ ]+)")

# The datasets zfs create -p makes on the way, which set nothing of their own.
PARENTS = ("fil-one", "fil-one/control", "fil-one/ingot")


def running_from() -> str:
    """Where this script runs from, which section 1 checks is CHECKOUT.

    The checkout holding this file, its symlinks resolved, as bash's
    `readlink -f "$0"` resolved them.
    """
    here = os.path.dirname(os.path.realpath(__file__))
    return os.path.realpath(os.path.join(here, "..", "..", "..", ".."))


class _Exit(Exception):
    """Stop with a status and no message of our own, as `set -e` did."""

    def __init__(self, status: int) -> None:
        super().__init__(status)
        self.status = status


class _ArithError(Exception):
    """A bash arithmetic error: a number with a leading 0 and a digit 8 or 9.

    Bash reads such a number as octal and refuses it. The error aborts the
    whole top-level command it happens in, so the caller decides how far to
    unwind.
    """

    def __init__(self, token: str) -> None:
        super().__init__(token)
        self.token = token

    def message(self) -> str:
        return f'{SCRIPT}: {self.token}: value too great for base (error token is "{self.token}")'


def fail(check: str, message: str) -> Die:
    raise Die(f"check '{check}' failed: {message}")


# --- Helpers -------------------------------------------------------------------


def compare_file(h: Host, path: str, data: str) -> str:
    """Compare data with a file: same, differs or absent.

    cmp exits 2 when it cannot read the file, which for root means it is not
    there.
    """
    try:
        content = h.files.read_text(path)
    except OSError:
        return "absent"
    return "same" if content == data else "differs"


def install_if_changed(h: Host, destination: str, data: str) -> None:
    """Install data at a path, mode 0644, unless the path already holds exactly that.

    Says so when it writes.
    """
    try:
        wrote = h.files.write_if_changed(destination, data, 0o644)
    except OSError:
        raise Die(f"could not write {destination}") from None
    if wrote:
        h.say(f"  wrote {destination}")


def install_dirs(h: Host, mode: int, *paths: str) -> None:
    """install -d -m <mode> <path>...: every one it can, failing if any failed."""
    failed = False
    for path in paths:
        try:
            h.files.install_dir(path, mode)
        except OSError as error:
            h.warn(f"install: cannot create directory '{path}': {error.strerror}")
            failed = True
    if failed:
        raise _Exit(1)


def show_diff(h: Host, path: str, data: str) -> None:
    """`printf %s data | diff -u path - >&2 || true`"""
    result = h.run("diff", "-u", h.files.path(path), "-", input=data, stderr=PASS)
    h.err.write(result.stdout)


def _test_int(h: Host, text: str) -> int | None:
    """An integer as `[ ... -lt ... ]` reads it, or None after test's complaint."""
    if re.fullmatch(r"[ \t]*[-+]?[0-9]+[ \t]*", text):
        value = int(text.strip(" \t"))
        if -(2**63) <= value < 2**63:
            return value
    h.warn(f"{SCRIPT}: [: {text}: integer expression expected")
    return None


def _test_compare(h: Host, text: str, operator: str, number: int) -> bool:
    """`[ text -lt number ]` or `[ text -eq number ]`."""
    value = _test_int(h, text)
    if value is None:
        return False
    return value < number if operator == "lt" else value == number


def _arith_number(text: str) -> int:
    """A string of digits as bash arithmetic reads it: a leading 0 makes it octal."""
    if len(text) > 1 and text.startswith("0"):
        if not re.fullmatch(r"[0-7]+", text):
            raise _ArithError(text)
        return int(text, 8)
    return int(text)


def ipv4_to_int(text: str) -> int | None:
    """The address as a number, or None.

    Each octet is read as decimal, leading zeros and all (bash's 10#), so
    010.0.0.1 is 10.0.0.1 here, as it was in the bash script.
    """
    if not re.fullmatch(r"[0-9]{1,3}(\.[0-9]{1,3}){3}", text):
        return None
    octets = [int(octet, 10) for octet in text.split(".")]
    if any(octet > 255 for octet in octets):
        return None
    a, b, c, d = octets
    return (a << 24) | (b << 16) | (c << 8) | d


def in_network(address: str, network: str) -> bool:
    """Whether an address is inside an address or network as UFW prints it.

    Raises _ArithError for a prefix bash's arithmetic refused (08, 09).
    """
    address_value = ipv4_to_int(address)
    if address_value is None:
        return False
    prefix = network.split("/", 1)[1] if "/" in network else "32"
    if not re.fullmatch(r"[0-9]{1,2}", prefix):
        return False
    if int(prefix, 10) > 32:
        return False
    network_value = ipv4_to_int(network.rsplit("/", 1)[0])
    if network_value is None:
        return False
    bits = _arith_number(prefix)
    mask = (0xFFFFFFFF << (32 - bits)) & 0xFFFFFFFF
    return (address_value & mask) == (network_value & mask)


def may_cover_ssh(h: Host, to: str) -> bool:
    """Whether a UFW rule's To column may take in TCP port 22.

    Only a port list or range that leaves 22 out, or a UDP rule, is taken not
    to; an address alone, Anywhere and any application profile are taken to.
    A port test bash could not read as a number counts as covering it, as the
    `|| return 0` after it did.
    """
    to = to.split(" on ", 1)[0]
    ports = to.rsplit(" ", 1)[-1]
    if ports.endswith("/udp"):
        return False
    ports = ports.removesuffix("/tcp")
    if not re.fullmatch(r"[0-9][0-9,:]*", ports):
        return True
    # `IFS=, read -a` drops one empty field at the end, and keeps the others.
    items = ports.removesuffix(",").split(",")
    for item in items:
        if ":" in item:
            low, high = item.split(":", 1)
            value = _test_int(h, low)
            if value is not None and value > 22:
                continue
            value = _test_int(h, high)
            if value is not None and value < 22:
                continue
            return True
        value = _test_int(h, item)
        if value is None or value == 22:
            return True
    return False


@dataclass
class PoolLayout:
    """What the awk program made of `zpool status`."""

    vdevs: int = 0
    vdev: str = ""
    members: int = 0
    bad: str = ""
    kernel: str = ""
    extra: str = ""
    errors: str = ""


def _awk_fields(line: str) -> list[str]:
    return [field for field in re.split(r"[ \t\n]+", line) if field]


def pool_layout(status: str, pool: str) -> PoolLayout:
    """Read one pool's config tree out of `zpool status`.

    zpool status indents the config by two spaces per level after a tab: the
    pool, its top-level vdevs, then their members. Sections such as logs,
    cache, special or spares sit at the pool's level after the pool's own
    tree. A pool and its drives stay ONLINE while they count read, write or
    checksum errors, so every row of the pool's tree is counted.
    """
    layout = PoolLayout()
    in_config = False
    section = ""

    def count_errors(fields: list[str]) -> None:
        # awk's $1, $3, $4 and $5; a field past the last reads empty.
        padded = [*fields, "", "", "", "", ""]
        name, read, write, cksum = padded[0], padded[2], padded[3], padded[4]
        if read != "0" or write != "0" or cksum != "0":
            layout.errors += f" {name}={read}/{write}/{cksum}"

    for line in status.split("\n"):
        fields = _awk_fields(line)
        if line.startswith("\tNAME"):
            in_config = True
            continue
        if in_config and line == "":
            in_config = False
        if not in_config:
            continue
        if re.match(r"\t[^ \t]", line):
            section = fields[0]
            if section != pool:
                layout.extra += f" {section}"
            else:
                count_errors(fields)
            continue
        if section != pool:
            continue
        if re.match(r"\t  [^ ]", line):
            layout.vdevs += 1
            layout.vdev = fields[0] if fields else ""
            count_errors(fields)
        if re.match(r"\t    [^ ]", line):
            layout.members += 1
            name = fields[0] if fields else ""
            state = fields[1] if len(fields) > 1 else ""
            if state != "ONLINE":
                layout.bad += f" {name}={state}"
            if re.match(r"(nvme[0-9]+n[0-9]+|sd[a-z]+)", name):
                layout.kernel += f" {name}"
            count_errors(fields)
    return layout


def pool_value(h: Host, check: str, prop: str) -> str:
    """A pool property, failing the named check when zfs cannot read it."""
    result = h.run("zfs", "get", "-H", "-o", "value", prop, POOL, stderr=PASS)
    if not result.ok:
        raise fail(check, f"cannot read {prop} of {POOL}")
    return result.out


def dataset_value(h: Host, prop: str, dataset: str) -> str:
    result = h.run("zfs", "get", "-Hp", "-o", "value", prop, dataset, stderr=PASS)
    if not result.ok:
        raise fail("datasets", f"cannot read {prop} of {dataset}")
    return result.out


def _dataset_value_in_test(h: Host, prop: str, dataset: str) -> str:
    """`[ "$(dataset_value ...)" = ... ]`: the die inside $(...) ends only the subshell.

    Its message is printed, the value reads empty, and the test goes on.
    """
    try:
        return dataset_value(h, prop, dataset)
    except Die as error:
        h.warn(f"ERROR: {error.message}")
        return ""


def _zfs_exists(h: Host, dataset: str) -> bool:
    return h.run("zfs", "list", "-H", "-o", "name", dataset, stdout=DEVNULL, stderr=DEVNULL).ok


def _datasets(pool_size: int) -> list[tuple[str, str, int]]:
    """The datasets, and the one property each sets.

    Following the appliance layout RFC's fast pool: control state is reserved
    or capped, Ingot's two are capped.

    piri holds what piri init writes and the config provision-apps.py renders;
    its blobs go to object storage.

    caddy holds Caddy's certificates, ACME account keys and autosaved config,
    and alloy the write-ahead log Alloy buffers telemetry in while Grafana Cloud
    is unreachable. Each has a quota of its own so that neither can grow into
    the pool the other datasets share. The two sizes are this script's choice;
    no record sets them.

    nodes/prod/us-east-2 binds these mount points, under /mnt/data/fil-one,
    into the containers, and tests/ checks that every bind there under /mnt
    lies in one of them. Two things there depend on this layout. Its node.env
    sets FILONE_CONTROL_DIR=/mnt/data/fil-one/control and
    FILONE_DATA_DIR=/mnt/data/fil-one/ingot, because the library's defaults are
    the cloud nodes' /mnt/fil-one paths, and FILONE_STATE_DIR_IS_MOUNT=true, so
    that Node.load refuses to run while control/state is unmounted as well as
    while the control directory is. And Ingot keeps its segments and cache
    under one data directory, so its compose file binds ingot/blobs as that
    directory, for the cache, and ingot/segments over its segments.
    """

    def percent(share: int) -> int:
        return pool_size * share // 100 // MIB * MIB

    return [
        ("control/postgres", "reservation", percent(20)),
        ("control/openbao", "reservation", 10 * GIB),
        ("control/state", "quota", 50 * GIB),
        ("control/caddy", "quota", 1 * GIB),
        ("control/alloy", "quota", 10 * GIB),
        ("piri", "quota", 50 * GIB),
        ("ingot/segments", "quota", percent(5)),
        ("ingot/blobs", "quota", percent(50)),
    ]


# --- 1. Verify, changing nothing ---------------------------------------------


def check_checkout(h: Host, here: str) -> None:
    # git prints the real path, so a symlink at CHECKOUT that leads to the pool
    # is refused as well. Its own message stays visible: it also refuses a
    # checkout another user owns.
    result = h.run("git", "-C", h.files.path(here), "rev-parse", "--show-toplevel", stderr=PASS)
    if not result.ok:
        raise fail("checkout", f"expected a git checkout at {here}")
    toplevel = result.out
    if toplevel != CHECKOUT:
        raise fail(
            "checkout",
            f"this script runs from the checkout at {toplevel}; the node's checkout belongs at"
            f" {CHECKOUT}, on the OS disk. Clone the repository there and run it from there",
        )


def check_jump_host(h: Host) -> str:
    # The address SSH is admitted from. Read at run time rather than committed:
    # this repository is public.
    jump = h.env.get("JUMP_HOST_ADDRESS", "")
    if not jump:
        raise fail(
            "jump host address", "set JUMP_HOST_ADDRESS to the jump host's public IPv4 address"
        )
    if ipv4_to_int(jump) is None:
        raise fail("jump host address", f"JUMP_HOST_ADDRESS is '{jump}', not an IPv4 address")
    return jump


def check_docker(h: Host) -> None:
    # `command -v docker` and then `docker info`: a docker the runner cannot
    # find or start is one `command -v` would not have found.
    # Asked first, so that a later failed `docker network inspect` means the
    # network is missing rather than that the daemon is down.
    result = h.run("docker", "info", stdout=DEVNULL, stderr=DEVNULL)
    if result.status in (126, 127):
        raise fail("docker", "docker is not installed")
    if not result.ok:
        raise fail("docker daemon", "the Docker daemon is not answering")
    # deploy-apps.py runs `pull --policy missing`, and 2.40 is the oldest
    # Compose verified to have it. Only the major and minor are compared, as on
    # staging.
    result = h.run("docker", "compose", "version", "--short", stderr=DEVNULL)
    if not result.ok:
        raise fail("compose version", "the docker compose plugin is not installed")
    compose_version = result.out
    match = re.match(r"v?([0-9]+)\.([0-9]+)", compose_version)
    if match is None:
        raise fail("compose version", f"cannot read the Compose version from '{compose_version}'")
    major, minor = match.group(1), match.group(2)
    # Each test as bash ran it, in turn: one that cannot read its number
    # complains and is false.
    if _test_compare(h, major, "lt", 2) or (
        _test_compare(h, major, "eq", 2) and _test_compare(h, minor, "lt", 40)
    ):
        raise fail(
            "compose version",
            f"Docker Compose {compose_version} is installed; FilOne needs 2.40 or later",
        )


def check_pool(h: Host) -> int:
    """The pool, its layout, properties and key. Returns its size in bytes."""
    if not h.run("zpool", "list", "-H", "-o", "name", POOL, stdout=DEVNULL, stderr=DEVNULL).ok:
        raise fail("pool imported", f"pool '{POOL}' is not imported")

    value = pool_value(h, "pool mountpoint", "mountpoint")
    if value != POOL_MOUNTPOINT:
        raise fail("pool mountpoint", f"{POOL} is mounted at '{value}', expected {POOL_MOUNTPOINT}")
    value = pool_value(h, "pool mounted", "mounted")
    if value != "yes":
        raise fail("pool mounted", f"{POOL} is not mounted")
    # A dataset with canmount=noauto or off can be mounted by hand, and still
    # stays unmounted at boot, where the Docker drop-in then refuses to start
    # Docker.
    value = pool_value(h, "pool canmount", "canmount")
    if value != "on":
        raise fail(
            "pool canmount",
            f"{POOL} canmount is '{value}', expected on; it would not mount at boot",
        )

    result = h.run("zpool", "get", "-H", "-o", "value", "health", POOL, stderr=PASS)
    if not result.ok:
        raise fail("pool health", f"cannot read the health of {POOL}")
    if result.out != "ONLINE":
        raise fail("pool health", f"{POOL} is {result.out}, expected ONLINE")

    # One mirror of two ONLINE drives, each named by /dev/disk/by-id, and
    # nothing else.
    result = h.run("zpool", "status", POOL, stderr=PASS)
    if not result.ok:
        raise fail("pool mirror", f"cannot read zpool status {POOL}")
    status = result.out
    layout = pool_layout(status, POOL)
    if not (layout.vdevs == 1 and layout.vdev.startswith("mirror-") and layout.members == 2):
        raise fail(
            "pool mirror",
            f"{POOL} should be one mirror of two drives; zpool status shows {layout.vdevs}"
            f" top-level vdev(s), the last '{layout.vdev}', with {layout.members} member(s)",
        )
    if layout.bad:
        raise fail("pool mirror", f"mirror members not ONLINE:{layout.bad}")
    if layout.kernel:
        raise fail(
            "pool mirror",
            f"members named by kernel name, which can change between boots:{layout.kernel}",
        )
    if layout.extra:
        raise fail(
            "pool mirror",
            f"{POOL} has devices outside its mirror, which the storage record does not"
            f" describe:{layout.extra}",
        )
    if layout.errors:
        raise fail(
            "pool errors",
            f"{POOL} counts read/write/checksum errors:{layout.errors}. Find the cause, then"
            f" clear them with 'zpool clear {POOL}'",
        )
    if "errors: No known data errors" not in status.split("\n"):
        raise fail("pool errors", f"zpool status {POOL} does not report 'No known data errors'")

    # The properties the storage record creates the pool with. ashift is fixed
    # when the pool is created, so a pool built without it must be built again.
    for prop, want in (("ashift", "12"), ("autotrim", "on")):
        result = h.run("zpool", "get", "-H", "-o", "value", prop, POOL, stderr=PASS)
        if not result.ok:
            raise fail("pool properties", f"cannot read {prop} of {POOL}")
        if result.out != want:
            raise fail("pool properties", f"{POOL} {prop} is '{result.out}', expected {want}")
    # OpenZFS reads acltype=posixacl back as posix.
    for prop, want in (
        ("compression", "lz4"),
        ("atime", "off"),
        ("xattr", "sa"),
        ("acltype", "posix"),
    ):
        value = pool_value(h, "pool properties", prop)
        if value == "posixacl":
            value = "posix"
        if value != want:
            raise fail("pool properties", f"{POOL} {prop} is '{value}', expected {want}")

    value = pool_value(h, "pool encryption", "encryption")
    if value != "aes-256-gcm":
        raise fail("pool encryption", f"{POOL} encryption is '{value}', expected aes-256-gcm")
    value = pool_value(h, "pool key status", "keystatus")
    if value != "available":
        raise fail("pool key status", f"{POOL} key status is '{value}', expected available")
    value = pool_value(h, "pool key location", "keylocation")
    if value != POOL_KEYLOCATION:
        raise fail(
            "pool key location",
            f"{POOL} key location is '{value}', expected {POOL_KEYLOCATION}; the key would not"
            " load at boot",
        )
    # The key status stays available when the key file goes after the pool is
    # unlocked. A dry-run load reads the file and tests it against the pool
    # without loading anything.
    if not h.run("zfs", "load-key", "-n", POOL, stdout=DEVNULL, stderr=PASS).ok:
        raise fail(
            "pool key file",
            f"{POOL_KEYLOCATION.removeprefix('file://')} does not unlock {POOL}, so the pool"
            " would stay locked after a reboot",
        )

    # Sizes come from the pool's size, which `zpool get size` reports as a
    # fixed number of bytes for a mirror, so every run computes the same values.
    result = h.run("zpool", "get", "-Hp", "-o", "value", "size", POOL, stderr=PASS)
    if not result.ok:
        raise fail("pool size", f"cannot read the size of {POOL}")
    pool_size = result.out
    if not re.fullmatch(r"[0-9]+", pool_size):
        raise fail("pool size", f"cannot read the size of {POOL} from '{pool_size}'")
    try:
        return _arith_number(pool_size)
    except _ArithError as error:
        # The datasets' sizes are worked out from it with bash arithmetic,
        # which refused it, and `set -e` ended the run.
        h.warn(error.message())
        raise _Exit(1) from None


def check_units(h: Host) -> None:
    """The key unit and the Docker drop-in, as the storage record gives them."""
    # The key unit must hold exactly what the storage record gives, and be
    # enabled in its own right. is-enabled also exits 0 for a static or
    # indirect unit, which nothing starts at boot, so its answer is read
    # rather than its status.
    state = compare_file(h, KEY_UNIT_FILE, KEY_UNIT_TEXT)
    if state == "absent":
        raise fail(
            "key unit",
            f"{KEY_UNIT_FILE} is missing, so the pool would stay locked after a reboot",
        )
    if state == "differs":
        show_diff(h, KEY_UNIT_FILE, KEY_UNIT_TEXT)
        raise fail(
            "key unit",
            f"{KEY_UNIT_FILE} differs from the storage record's unit above, so the pool may"
            " stay locked after a reboot",
        )
    value = h.run("systemctl", "is-enabled", KEY_UNIT, stderr=DEVNULL).out
    if value != "enabled":
        raise fail(
            "key unit",
            f"{KEY_UNIT} is '{value or 'unknown'}', not enabled, so the pool would stay locked"
            " after a reboot",
        )
    # A drop-in can empty ExecStart and put another command in its place, so
    # the key-loading command must be among the commands systemd will run,
    # with its failure failing the unit.
    load_key = _quoted_command(KEY_UNIT_TEXT, "ExecStart")
    shown = h.run("systemctl", "show", "-p", "ExecStart", "--value", KEY_UNIT, stderr=PASS).out
    if f"argv[]=/bin/sh -c {load_key} ; ignore_errors=no" not in shown:
        raise fail(
            "key unit",
            f"{KEY_UNIT} does not run the key-loading command, so a drop-in overrides"
            f" {KEY_UNIT_FILE} and the pool would stay locked after a reboot",
        )

    # The drop-in must hold exactly what the storage record gives, and systemd
    # must have loaded it.
    state = compare_file(h, DOCKER_DROPIN, DOCKER_DROPIN_TEXT)
    if state == "absent":
        raise fail(
            "docker drop-in",
            f"{DOCKER_DROPIN} is missing, so Docker could start before the pool mounts",
        )
    if state == "differs":
        show_diff(h, DOCKER_DROPIN, DOCKER_DROPIN_TEXT)
        raise fail(
            "docker drop-in",
            f"{DOCKER_DROPIN} differs from the storage record's drop-in above, so Docker could"
            " start before the pool mounts",
        )
    shown = h.run(
        "systemctl", "show", "-p", "DropInPaths", "--value", "docker.service", stderr=PASS
    ).stdout
    if DOCKER_DROPIN not in shown.replace(" ", "\n").split("\n"):
        raise fail(
            "docker drop-in",
            f"systemd does not load {DOCKER_DROPIN} for docker.service, so Docker could start"
            " before the pool mounts",
        )
    # A later drop-in can empty ExecStartPre and drop the guard with it, or add
    # it back with a "-" prefix that ignores its failure, so the guard must be
    # among the commands systemd will run, with its failure stopping the start.
    guard = _quoted_command(DOCKER_DROPIN_TEXT, "ExecStartPre")
    shown = h.run(
        "systemctl", "show", "-p", "ExecStartPre", "--value", "docker.service", stderr=PASS
    ).out
    if f"argv[]=/bin/sh -c {guard} ; ignore_errors=no" not in shown:
        raise fail(
            "docker drop-in",
            "docker.service does not run the mount guard before it starts, so another drop-in"
            f" overrides {DOCKER_DROPIN}",
        )


def _quoted_command(unit: str, key: str) -> str:
    """sed -n "s/^<key>=\\/bin\\/sh -c '\\(.*\\)'$/\\1/p": the command a unit line runs."""
    found = [
        match.group(1)
        for line in unit.split("\n")
        if (match := re.fullmatch(rf"{key}=/bin/sh -c '(.*)'", line))
    ]
    return "\n".join(found)


def check_ssh(h: Host, jump: str) -> None:
    """UFW is active and admits SSH from the jump host before anything shuts it out."""
    result = h.run("ufw", "status", stderr=PASS)
    if result.status in (126, 127):
        raise fail("ufw active", "ufw is not installed")
    if not result.ok:
        raise fail("ufw active", "could not read ufw status")
    ufw_status = result.out
    if "Status: active" not in ufw_status.split("\n"):
        raise fail("ufw active", "ufw is not active")

    # UFW applies the first rule that matches, so a rule that denies or rejects
    # the jump host's SSH above the one admitting it shuts SSH out, however the
    # current session survives. Rules are read in order up to the first of
    # either.
    ssh_admitted = False
    ssh_denied = ""
    try:
        for full_line in ufw_status.split("\n"):
            # A rule's comment can hold any word, an action among them.
            line = full_line.split(" # ", 1)[0]
            match = SSH_RULE.search(line)
            if match:
                if in_network(jump, match.group(5)):
                    ssh_admitted = True
                    break
                continue
            match = UFW_RULE.search(line)
            if not match:
                continue
            if match.group(2) not in ("DENY", "REJECT"):
                continue
            if (match.group(4) or "IN") != "IN":
                continue
            if "(v6)" in line:
                continue
            to = match.group(1)
            if match.group(5) != "Anywhere" and not in_network(jump, match.group(5)):
                continue
            if not may_cover_ssh(h, to):
                continue
            ssh_denied = line
            break
    except _ArithError as error:
        # Bash abandoned the whole loop at the arithmetic error and went on
        # with whatever it had found so far.
        h.warn(error.message())

    if ssh_denied:
        raise fail(
            "ssh rule",
            f"the UFW rule '{ssh_denied}' comes before any rule admitting port 22 from {jump},"
            " and UFW applies the first that matches. This script changes no firewall rule;"
            " fix it by hand, keeping your current session open",
        )
    if not ssh_admitted:
        raise fail(
            "ssh rule",
            f"no UFW rule admits port 22 from {jump} on every interface and local address."
            " This script changes no firewall rule; fix it by hand, keeping your current"
            " session open",
        )


def network_exists(h: Host) -> bool:
    return h.run("docker", "network", "inspect", "filone", stdout=DEVNULL, stderr=DEVNULL).ok


def check_network(h: Host) -> None:
    """An existing filone network must be the one staging uses."""
    if not network_exists(h):
        return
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
        raise fail("filone network", "cannot read the subnet of the filone network")
    if result.out != FILONE_SUBNET:
        raise fail(
            "filone network",
            f"the filone network uses {result.out}, expected {FILONE_SUBNET}",
        )


def check_daemon_json(h: Host) -> str:
    """daemon.json is written only where none exists.

    A file someone else wrote may hold settings of theirs, so a different one
    is shown and left alone rather than replaced. Writing means restarting
    Docker, so it needs Docker idle.
    """
    state = compare_file(h, DAEMON_JSON, DAEMON_JSON_TEXT)
    if state == "differs":
        show_diff(h, DAEMON_JSON, DAEMON_JSON_TEXT)
        raise fail(
            "docker log config",
            f"{DAEMON_JSON} differs from the log rotation above. Merge the rotation into it by"
            " hand and restart Docker, then run this again",
        )
    if state == "absent":
        # Stopped containers count too: they keep the log settings they were
        # created with, so they would start again without rotation.
        result = h.run("docker", "ps", "-aq", stderr=PASS)
        if not result.ok:
            raise fail(
                "docker idle",
                "cannot list containers, so cannot tell whether restarting Docker is safe",
            )
        if result.out:
            raise fail(
                "docker idle",
                f"{DAEMON_JSON} needs writing and Docker restarting, but containers exist, and"
                " they would keep logging without rotation. Remove them first",
            )
    return state


def check_zfs_conf(h: Host) -> str:
    """zfs.conf is written only where none exists.

    A file someone else wrote may hold other zfs module options, so a different
    one is shown and left alone.
    """
    state = compare_file(h, ZFS_MODPROBE_CONF, ZFS_MODPROBE_TEXT)
    if state == "differs":
        show_diff(h, ZFS_MODPROBE_CONF, ZFS_MODPROBE_TEXT)
        raise fail(
            "zfs arc cap",
            f"{ZFS_MODPROBE_CONF} differs from the ARC cap above. Move any other zfs options to"
            " a file of their own under /etc/modprobe.d, leave only the line above in it, then"
            " run this again",
        )
    return state


def check_datasets(h: Host, datasets: list[tuple[str, str, int]]) -> None:
    """Every existing dataset as this script would create it.

    An existing dataset is never changed: a smaller quota on one that holds
    data is not something to apply unattended. Every difference is reported
    before the run stops, and nothing is created while any remains.
    """
    mismatches = 0

    def mismatch(dataset: str, prop: str, actual: str, expected: str) -> None:
        nonlocal mismatches
        h.warn(f"ERROR: {dataset}: {prop} is {actual}, expected {expected}")
        mismatches += 1

    # What every existing dataset must be, parent or not: mounted where it
    # belongs, so that a dataset created under it lands on it, mounted again
    # at boot, and unlocked by the pool's key, the only one the key unit loads
    # at boot.
    def check_existing(dataset: str, mountpoint: str) -> None:
        actual = dataset_value(h, "mountpoint", dataset)
        if actual != mountpoint:
            mismatch(dataset, "mountpoint", actual, mountpoint)
        actual = dataset_value(h, "mounted", dataset)
        if actual != "yes":
            mismatch(dataset, "mounted", actual, "yes")
        actual = dataset_value(h, "canmount", dataset)
        if actual != "on":
            mismatch(dataset, "canmount", actual, "on")
        actual = dataset_value(h, "encryptionroot", dataset)
        if actual != POOL:
            mismatch(dataset, "encryptionroot", actual, POOL)

    # A quota above the six datasets caps them all together, and a reservation
    # there takes space they were promised, so the pool's root dataset and the
    # parents must set neither. zfs get -p reads none as 0.
    for name in ("", *PARENTS):
        dataset = f"{POOL}/{name}" if name else POOL
        if not _zfs_exists(h, dataset):
            continue
        for prop in ("quota", "reservation"):
            actual = dataset_value(h, prop, dataset)
            if actual != "0":
                mismatch(dataset, prop, actual, "0")
        # The pool checks above cover the root dataset's mount and key.
        if name:
            check_existing(dataset, f"{POOL_MOUNTPOINT}/{name}")
    for name, prop_set, want in datasets:
        dataset = f"{POOL}/fil-one/{name}"
        if not _zfs_exists(h, dataset):
            continue
        # Its other size property must be none, which zfs get -p reads as 0.
        for prop in ("quota", "reservation"):
            expected = str(want) if prop == prop_set else "0"
            actual = dataset_value(h, prop, dataset)
            if actual != expected:
                mismatch(dataset, prop, actual, expected)
        check_existing(dataset, f"{POOL_MOUNTPOINT}/fil-one/{name}")
    if mismatches:
        raise fail(
            "datasets",
            f"{mismatches} dataset value(s) differ from this script's and were left alone.\n"
            "       Change them by hand with 'zfs set' or 'zfs mount', or change this script,"
            " then run it again.\n"
            "       A quota or reservation expected to be 0 is cleared with"
            " 'zfs set <property>=none'.\n"
            "       A dataset with an encryption root of its own must be created again under"
            " the pool's key.",
        )


# --- 2. Datasets -------------------------------------------------------------


def create_datasets(h: Host, datasets: list[tuple[str, str, int]]) -> None:
    for name, prop, want in datasets:
        dataset = f"{POOL}/fil-one/{name}"
        if _zfs_exists(h, dataset):
            continue
        h.say(f"  creating {dataset} ({prop} {want})")
        result = h.run(
            "zfs", "create", "-p", "-o", f"{prop}={want}", dataset, stdout=PASS, stderr=PASS
        )
        if not result.ok:
            raise fail("datasets", f"could not create {dataset}")

    # Each one where the bind mounts will look for it, and mounted there, so
    # that nothing lands on the pool's root dataset instead.
    for name in (*PARENTS, *(f"fil-one/{entry[0]}" for entry in datasets)):
        dataset = f"{POOL}/{name}"
        actual = dataset_value(h, "mountpoint", dataset)
        if actual != f"{POOL_MOUNTPOINT}/{name}":
            raise fail(
                "datasets mounted",
                f"{dataset} is at '{actual}', expected {POOL_MOUNTPOINT}/{name}",
            )
        if _dataset_value_in_test(h, "mounted", dataset) != "yes":
            raise fail("datasets mounted", f"{dataset} is not mounted")


# --- 3. Docker's log rotation ------------------------------------------------


def write_daemon_json(h: Host) -> None:
    install_dirs(h, 0o755, "/etc/docker")
    install_if_changed(h, DAEMON_JSON, DAEMON_JSON_TEXT)
    h.say("  restarting Docker")
    if not h.run("systemctl", "restart", "docker.service", stdout=PASS, stderr=PASS).ok:
        raise fail("docker restart", f"Docker did not restart with the new {DAEMON_JSON}")
    if not h.run("docker", "info", stdout=DEVNULL, stderr=PASS).ok:
        raise fail("docker restart", "Docker did not come back after the restart")


# --- 4. The ZFS ARC cap ------------------------------------------------------


def write_zfs_conf(h: Host) -> None:
    """Cap the ARC from the next time the zfs module loads.

    The running ARC keeps its ceiling until then;
    docs/decisions/2026-11-prod-us-east-2.md gives the command that lowers it
    on a live host. An initramfs that holds the module loads it before the
    root filesystem, with the copy of zfs.conf it was built with, so it is
    built again, for every installed kernel: a kernel update waiting for a
    reboot boots from its own initramfs.
    """
    install_dirs(h, 0o755, "/etc/modprobe.d")
    install_if_changed(h, ZFS_MODPROBE_CONF, ZFS_MODPROBE_TEXT)
    result = h.run("uname", "-r", stderr=PASS)
    if not result.ok:
        raise _Exit(result.status)
    initramfs = f"/boot/initrd.img-{result.out}"
    result = h.run("lsinitramfs", h.files.path(initramfs), stderr=PASS)
    if not result.ok:
        raise fail(
            "zfs arc cap",
            f"cannot list {initramfs}. If it holds zfs.ko, run 'update-initramfs -u -k all',"
            " or the cap will not apply at boot",
        )
    if "/zfs.ko" in result.out:
        h.say("  updating the initramfs, which holds the zfs module")
        if not h.run("update-initramfs", "-u", "-k", "all", stdout=PASS, stderr=PASS).ok:
            raise fail(
                "zfs arc cap",
                "update-initramfs failed. Run 'update-initramfs -u -k all' by hand, or the cap"
                " will not apply at boot",
            )


# --- 5. FilOne's paths, network, node.conf and units -------------------------


def install_filone(h: Host, here: str) -> None:
    install_dirs(h, 0o700, "/run/fil-one", "/run/fil-one/secrets", "/run/fil-one/bao")
    install_dirs(h, 0o755, "/etc/fil-one", "/etc/tmpfiles.d")
    install_if_changed(h, "/etc/tmpfiles.d/filone.conf", TMPFILES_TEXT)

    # Section 1 checked the subnet of one that exists.
    if not network_exists(h):
        result = h.run(
            "docker",
            "network",
            "create",
            "--subnet",
            FILONE_SUBNET,
            "filone",
            stdout=PASS,
            stderr=PASS,
        )
        if not result.ok:
            raise fail("filone network", "could not create the filone network")

    # Node.load reads this and then nodes/<node>/node.env.
    install_if_changed(h, node_mod.NODE_CONF, NODE_CONF_TEXT)

    node_mod.sync_systemd_units(h, here)

    # When bootstrap first finished. Written once, so a later run changes
    # nothing.
    if compare_file(h, STAMP, "") == "absent":
        install_if_changed(h, STAMP, h.utc_stamp() + "\n")


def bootstrap(h: Host) -> None:
    here = running_from()

    if h.euid != 0:
        raise fail("root", "must run as root")
    check_checkout(h, here)
    jump = check_jump_host(h)
    check_docker(h)
    pool_size = check_pool(h)
    check_units(h)
    check_ssh(h, jump)
    check_network(h)
    daemon_json_state = check_daemon_json(h)
    zfs_conf_state = check_zfs_conf(h)
    datasets = _datasets(pool_size)
    blobs_quota = datasets[-1][2]
    check_datasets(h, datasets)

    create_datasets(h, datasets)
    if daemon_json_state == "absent":
        write_daemon_json(h)
    if zfs_conf_state == "absent":
        write_zfs_conf(h)
    install_filone(h, here)

    # node.env commits this value, so it is printed rather than written: 80%
    # of the blobs quota, leaving room above the budget for bodies in flight
    # and under the 10%-free alert. provision-apps.py refuses to start until it
    # is set.
    h.say(
        "prod/us-east-2 bootstrap complete",
        f"Set this in nodes/{NODE}/node.env:",
        f"  INGOT_LOCAL_BLOB_MAX_BYTES={blobs_quota * 80 // 100}",
    )


def main(h: Host, argv: list[str]) -> int:
    try:
        bootstrap(h)
    except _Exit as stop:
        return stop.status
    return 0
