"""Fakes and helpers shared by the tests for bootstrap-prod-us-east-2.py.

The Python form of bootstrap-prod-us-east-2.testlib.sh. The script runs as
root against a real pool, so here it runs in process against a BootstrapRunner
that answers zfs, zpool, docker, ufw, systemctl, git, lsinitramfs, uname and
diff from its own state, as the bash stubs answered from files, and logs every
call for the assertions. Files are StubbedFiles: a path under /etc, /run,
/mnt, /var/lib or /root is moved under the case's root, as the bash install,
cmp, diff and rm stubs moved it, and every other path, the checkout's own
systemd units among them, is read where it is.

Each test starts with new_case(tmp_path), a host that passes every check.
"""

from __future__ import annotations

import difflib
import os
import re
from dataclasses import dataclass, field

from fakes import Call, FakeRunner, Output, make_host

from filone.scripts import bootstrap_prod_us_east_2 as bootstrap
from filone.system import Die, Files, Result

# 7 TB, a round number so the expected values below can be checked by hand.
POOL_SIZE = 7000000000000
MIB = 1048576
GIB = 1073741824
# Documentation addresses (RFC 5737), never real ones.
JUMP = "192.0.2.10"
OTHER = "198.51.100.7"

# The values bootstrap must compute from POOL_SIZE: a percentage of the pool,
# rounded down to a whole MiB, or a fixed size.
EXPECT_POSTGRES_RESERVATION = POOL_SIZE * 20 // 100 // MIB * MIB
EXPECT_OPENBAO_RESERVATION = 10 * GIB
EXPECT_STATE_QUOTA = 50 * GIB
EXPECT_CADDY_QUOTA = 1 * GIB
EXPECT_ALLOY_QUOTA = 10 * GIB
EXPECT_PIRI_QUOTA = 50 * GIB
EXPECT_SEGMENTS_QUOTA = POOL_SIZE * 5 // 100 // MIB * MIB
EXPECT_BLOBS_QUOTA = POOL_SIZE * 50 // 100 // MIB * MIB
EXPECT_BLOB_BUDGET = EXPECT_BLOBS_QUOTA * 80 // 100
# 300 GiB, written out so that a change to the script's arithmetic shows.
EXPECT_ZFS_CONF = "options zfs zfs_arc_max=322122547200"

# The command the key unit runs to load the pool's key.
LOAD_KEY = "zfs get -H -o value keystatus data | grep -qx available || zfs load-key data"
# The mount guard the drop-in runs before Docker starts.
GUARD = (
    "zfs list -H -o name data >/dev/null && "
    "! zfs get -H -r -t filesystem -o value mounted data | grep -vqx yes"
)

KEY_UNIT = f"""\
[Unit]
Description=Load the ZFS encryption key for the data pool
DefaultDependencies=no
After=zfs-import.target
Before=zfs-mount.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c '{LOAD_KEY}'

[Install]
WantedBy=zfs-mount.service
"""

DOCKER_DROPIN = f"""\
[Unit]
Wants=zfs-mount.service
After=zfs-mount.service

[Service]
ExecStartPre=/bin/sh -c '{GUARD}'
"""

KEY_UNIT_PATH = "/etc/systemd/system/zfs-load-key-data.service"
DROPIN_PATH = "/etc/systemd/system/docker.service.d/10-zfs-mounted.conf"

# Anything that would change the host. Only calls the runner saw count, so a
# write through Files shows up in root_unchanged instead.
CHANGES = (
    r"^(zfs (create|set|destroy|inherit|rename)|zpool (set|export|import)"
    r"|docker network (create|rm)"
    r"|systemctl (restart|start|stop|enable|disable|daemon-reload)|install -m|rm .*/etc/"
    r"|update-initramfs)"
)

# is-enabled exits 0 for static, indirect and the other states systemctl
# documents with 0, not only for enabled.
ENABLED_OK = {"enabled", "enabled-runtime", "static", "indirect", "alias", "generated", "transient"}


def exec_line(command: str, ignore_errors: str = "no") -> str:
    """A command as systemctl show prints it: its argv joined by spaces."""
    return (
        f"{{ path=/bin/sh ; argv[]=/bin/sh -c {command} ; ignore_errors={ignore_errors} ;"
        " start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }\n"
    )


class StubbedFiles(Files):
    """Files that move only /etc, /run, /mnt, /var/lib and /root under root."""

    MAPPED = ("/etc/", "/run/", "/mnt/", "/var/lib/", "/root/")

    def path(self, path: str) -> str:
        if path.startswith(self.MAPPED):
            return self.root + path
        return path


def _fail(message: str, status: int = 1) -> Result:
    return Result(status, "", message + "\n")


class BootstrapRunner(FakeRunner):
    """The bash stubs, as methods. Every flag starts as a healthy host."""

    def __init__(self, files: Files) -> None:
        super().__init__()
        self.files = files
        self.running_from = bootstrap.running_from()
        # git: where the checkout is; None when the script is not in one.
        self.checkout: str | None = "/opt/fil-one/infra-nodes"
        self.compose_version = "2.40.3"
        self.containers = ""
        self.stopped_containers = ""
        self.ps_fails = False
        self.daemon_down = False
        self.network_subnet: str | None = None
        # zpool
        self.zpool_imported = True
        self.zpool_props = {"health": "ONLINE", "size": str(POOL_SIZE), "ashift": "12"}
        self.zpool_props["autotrim"] = "on"
        self.zpool_get_fails: set[str] = set()
        self.zpool_status = ""
        self.zpool_status_fails = False
        # zfs: datasets and their properties. An unset quota or reservation
        # reads 0, an unset mountpoint is inherited from the nearest ancestor
        # that sets one, an unset encryptionroot reads data and an unset
        # canmount on.
        self.datasets: dict[str, dict[str, str]] = {}
        self.get_fails: set[str] = set()
        self.create_unmounted = False
        self.load_key_fails = False
        # systemctl
        self.enabled = {"zfs-load-key-data.service": "enabled"}
        self.docker_dropins = DROPIN_PATH + "\n"
        self.docker_execstartpre = exec_line(GUARD)
        self.key_execstart = exec_line(LOAD_KEY)
        self.restart_fails = False
        # ufw, initramfs
        self.ufw_status = ""
        self.initramfs = ""
        self.lsinitramfs_fails = False

    def cmd_git(self, call: Call) -> Result:
        if call.argv[1:] != ("-C", self.running_from, "rev-parse", "--show-toplevel"):
            return Result(1)
        if self.checkout is None:
            return _fail("cat: checkout: No such file or directory")
        return Result(0, self.checkout + "\n")

    def _zfs_mountpoint(self, dataset: str) -> str:
        name, rest = dataset, ""
        while "mountpoint" not in self.datasets.get(name, {}):
            if "/" not in name:
                return "-"
            parent, base = name.rsplit("/", 1)
            rest = f"/{base}{rest}"
            name = parent
        return self.datasets[name]["mountpoint"] + rest

    def cmd_zfs(self, call: Call) -> Result:
        args = call.argv[1:]
        dataset = args[-1]
        missing = f"cannot open '{dataset}': dataset does not exist"
        if args[0] == "list":
            if dataset not in self.datasets:
                return _fail(missing)
            return Result(0, dataset + "\n")
        if args[0] == "get":
            prop = args[-2]
            if prop in self.get_fails:
                return _fail(f"stub zfs: get {prop} failed")
            if dataset not in self.datasets:
                return _fail(missing)
            props = self.datasets[dataset]
            if prop in props:
                value = props[prop]
            elif prop == "mountpoint":
                value = self._zfs_mountpoint(dataset)
            else:
                defaults = {"quota": "0", "reservation": "0", "encryptionroot": "data"}
                defaults["canmount"] = "on"
                value = defaults.get(prop, "-")
            return Result(0, value + "\n")
        if args[0] == "create":
            pairs = []
            rest = list(args[1:-1])
            while rest:
                word = rest.pop(0)
                if word == "-o":
                    pairs.append(rest.pop(0))
                elif word != "-p":
                    return _fail(f"stub zfs: unexpected create argument {word}", 2)
            if dataset in self.datasets:
                return _fail(f"cannot create '{dataset}': dataset already exists")
            mounted = "no" if self.create_unmounted else "yes"
            path = dataset
            while "/" in path:
                self.datasets.setdefault(path, {"mounted": mounted})
                path = path.rsplit("/", 1)[0]
            for pair in pairs:
                key, _, value = pair.partition("=")
                self.datasets[dataset][key] = value
            return Result(0)
        if args[0] == "load-key":
            if args[1] != "-n":
                return _fail("stub zfs: load-key without -n", 2)
            if self.load_key_fails:
                return _fail("Key load error: Failed to open key material file.", 255)
        return Result(0)

    def cmd_zpool(self, call: Call) -> Result:
        args = call.argv[1:]
        if not self.zpool_imported:
            return _fail("cannot open 'data': no such pool")
        if args[0] == "list":
            return Result(0, "data\n")
        if args[0] == "get":
            prop = args[-2]
            if prop in self.zpool_get_fails:
                return _fail(f"stub zpool: get {prop} failed")
            return Result(0, self.zpool_props[prop] + "\n")
        if args[0] == "status":
            if self.zpool_status_fails:
                return _fail("stub zpool: status failed")
            return Result(0, self.zpool_status)
        return Result(0)

    def cmd_docker(self, call: Call) -> Result:
        args = call.argv[1:]
        pair = " ".join(args[:2]) if len(args) > 1 else f"{args[0]} "
        if pair == "compose version":
            return Result(0, self.compose_version + "\n")
        if pair == "network inspect":
            if self.network_subnet is None:
                return _fail("network filone not found")
            if args[2] == "-f":
                return Result(0, self.network_subnet + "\n")
            return Result(0, "[]\n")
        if pair == "network create":
            self.network_subnet = args[3]
            return Result(0)
        if pair == "info ":
            if self.daemon_down:
                return _fail("Cannot connect to the Docker daemon")
            return Result(0)
        if pair in ("ps -q", "ps -aq"):
            if self.ps_fails:
                return _fail("Cannot connect to the Docker daemon")
            out = self.containers
            if pair == "ps -aq":
                out += self.stopped_containers
            return Result(0, out)
        return Result(0)

    def cmd_systemctl(self, call: Call) -> Result:
        args = call.argv[1:]
        if args[0] == "is-enabled":
            state = self.enabled.get(args[1], "disabled")
            return Result(0 if state in ENABLED_OK else 1, state + "\n")
        if args[0] == "show":
            line = call.line
            if "DropInPaths" in line:
                return Result(0, self.docker_dropins)
            if "ExecStartPre" in line:
                return Result(0, self.docker_execstartpre)
            if "ExecStart" in line:
                return Result(0, self.key_execstart)
            return Result(1)
        if args[0] == "restart":
            return Result(1 if self.restart_fails else 0)
        return Result(0)

    def cmd_ufw(self, call: Call) -> Result:
        if call.argv[1:] == ("status",):
            return Result(0, self.ufw_status)
        return Result(0)

    def cmd_lsinitramfs(self, call: Call) -> Result:
        if self.lsinitramfs_fails:
            return Result(1)
        return Result(0, self.initramfs)

    def cmd_uname(self, call: Call) -> Result:
        if call.argv[1:] == ("-r",):
            return Result(0, "7.0.0-1-generic\n")
        return Result(1)

    def cmd_diff(self, call: Call) -> Result:
        """diff -u <file> -: a unified diff, as the real one prints it but for the dates."""
        path = call.argv[2]
        with open(path, encoding="utf-8") as handle:
            old = handle.read().splitlines(keepends=True)
        new = (call.input or "").splitlines(keepends=True)
        lines = list(difflib.unified_diff(old, new, path, "-"))
        return Result(1 if lines else 0, "".join(lines))


@dataclass
class Case:
    """One case: a fresh root, a healthy host, and what the run did."""

    root: str
    files: StubbedFiles
    runner: BootstrapRunner
    env: dict[str, str] = field(default_factory=dict)
    # What `id -u` says.
    euid: int = 0
    status: int = -1
    output: Output | None = None
    root_before: list[tuple[str, int, bytes]] = field(default_factory=list)

    # --- Setting up ---------------------------------------------------------

    def zfs_set(self, dataset: str, prop: str, value: str | int) -> None:
        self.runner.datasets.setdefault(dataset, {})[prop] = str(value)

    def write_key_unit(self, contents: str = KEY_UNIT) -> None:
        self.files.make_dirs("/etc/systemd/system")
        self.files.write(KEY_UNIT_PATH, contents)

    def write_docker_dropin(self, contents: str = DOCKER_DROPIN) -> None:
        self.files.make_dirs("/etc/systemd/system/docker.service.d")
        self.files.write(DROPIN_PATH, contents)

    def write_pool_status(
        self,
        *members: str,
        pool_row_counts: str = "0     0     0",
        vdev_row_counts: str = "0     0     0",
        extra: str = "",
        data_errors: str = "No known data errors",
    ) -> None:
        """zpool status for pool data with one mirror of the given members.

        A member is a name, name:STATE for one that is not ONLINE, or
        name:STATE:CKSUM for one that counts checksum errors. data_errors
        replaces the final "No known data errors". extra is appended after the
        pool's own tree, as a logs or cache section would be. The status and
        scan lines carry tab-indented continuations, as real output does, which
        the script must not take for the config.
        """
        text = (
            "  pool: data\n state: ONLINE\n"
            "status: Some supported and requested features are not enabled on the pool.\n"
            "\tThe pool can still be used, but some features are unavailable.\n"
            "  scan: scrub repaired 0B in 00:00:01 with 0 errors on Sun Nov  8 00:24:02 2026\n"
            "config:\n\n"
            "\tNAME                    STATE     READ WRITE CKSUM\n"
            f"\tdata                    ONLINE       {pool_row_counts}\n"
            f"\t  mirror-0              ONLINE       {vdev_row_counts}\n"
        )
        for member in members:
            name, _, state = member.partition(":")
            state = state or "ONLINE"
            state, _, cksum = state.partition(":")
            text += f"\t    {name:<20}  {state}       0     0     {cksum or '0'}\n"
        text += extra
        text += f"\nerrors: {data_errors}\n"
        self.runner.zpool_status = text

    def write_ufw_status(self, *rules: str) -> None:
        text = "Status: active\n\nTo                         Action      From\n"
        text += "--                         ------      ----\n"
        for rule in rules:
            text += rule + "\n"
        text += "80/tcp                     ALLOW       Anywhere\n"
        self.runner.ufw_status = text

    # --- Running ------------------------------------------------------------

    def run(self, jump: str | None = JUMP) -> int:
        """Run the script as its entry point would; jump=None leaves the address unset."""
        env = {"PATH": "/usr/bin:/bin", **self.env}
        if jump is not None:
            env["JUMP_HOST_ADDRESS"] = jump
        h, output = make_host(
            self.root, runner=self.runner, files=self.files, env=env, euid=self.euid
        )
        self.output = output
        try:
            self.status = bootstrap.main(h, [])
        except Die as error:
            h.err.write(f"ERROR: {error.message}\n")
            self.status = error.status
        return self.status

    # --- Reading the result ---------------------------------------------------

    @property
    def stdout(self) -> str:
        return self.output.stdout.getvalue() if self.output else ""

    @property
    def stderr(self) -> str:
        return self.output.stderr.getvalue() if self.output else ""

    def called(self, pattern: str) -> bool:
        return self.runner.ran_matching(pattern)

    def not_called(self, pattern: str) -> bool:
        return not self.called(pattern)

    def count_calls(self, pattern: str) -> int:
        return sum(1 for line in self.runner.lines if re.search(pattern, line))

    def failed(self) -> bool:
        return self.status != 0

    def succeeded(self) -> bool:
        return self.status == 0

    def said(self, text: str) -> bool:
        return text in self.stderr

    def printed(self, text: str) -> bool:
        return text in self.stdout

    def prop_is(self, dataset: str, prop: str, value: str | int) -> bool:
        return self.runner.datasets.get(dataset, {}).get(prop) == str(value)

    def read(self, path: str) -> str:
        return self.files.read_or(path)

    def has_line(self, path: str, line: str) -> bool:
        """grep -qx line path"""
        return line in self.read(path).split("\n")

    def root_tree(self) -> list[tuple[str, int, bytes]]:
        """Every path under the root, with its mode and, for a file, its contents."""
        tree = []
        for directory, dirs, names in os.walk(self.root):
            dirs.sort()
            for name in sorted(dirs + names):
                path = os.path.join(directory, name)
                stat = os.lstat(path)
                content = b""
                if os.path.isfile(path) and not os.path.islink(path):
                    with open(path, "rb") as handle:
                        content = handle.read()
                tree.append((os.path.relpath(path, self.root), stat.st_mode, content))
        return tree

    def root_files(self) -> list[tuple[str, int, bytes]]:
        return [entry for entry in self.root_tree() if os.path.isfile(self.root + "/" + entry[0])]

    def snapshot(self) -> None:
        """ROOT_BEFORE="$(root_tree)": the state root_unchanged compares with."""
        self.root_before = self.root_tree()

    def root_unchanged(self) -> bool:
        return self.root_tree() == self.root_before

    def changed_nothing(self) -> bool:
        return self.not_called(CHANGES) and self.root_unchanged()

    def only_ufw_status(self) -> bool:
        """The script must never change a firewall rule: only `ufw status` is allowed."""
        return all(line == "ufw status" for line in self.runner.lines if line.startswith("ufw "))

    def no_temporary_file(self) -> bool:
        """What Files.write leaves when it fails: a .<name>.<random> file."""
        return not any(os.path.basename(entry[0]).startswith(".") for entry in self.root_tree())

    # --- Expectations ---------------------------------------------------------

    def expect_check_failure(self, name: str, jump: str | None = JUMP) -> None:
        """A verify failure: dies, names its check, and changes nothing."""
        self.run(jump)
        assert self.failed(), "exits non-zero"
        assert self.said(f"check '{name}' failed"), f"names the check '{name}'"
        assert self.changed_nothing(), "changes nothing"
        assert self.only_ufw_status(), "calls ufw only to read its status"

    def expect_success(self) -> None:
        """A run the checks let through."""
        self.run()
        assert self.succeeded(), f"succeeds\n{self.stderr}"
        assert self.only_ufw_status(), "calls ufw only to read its status"


def new_case(tmp_path: object) -> Case:
    """A new case: fresh state, a host that passes every check, and no calls yet."""
    root = str(tmp_path)
    files = StubbedFiles(root, owner=(os.getuid(), os.getgid()))
    runner = BootstrapRunner(files)
    case = Case(root=root, files=files, runner=runner)

    case.write_pool_status("nvme-FIRST_DRIVE", "nvme-SECOND_DRIVE")
    for prop, value in (
        ("mountpoint", "/mnt/data"),
        ("mounted", "yes"),
        ("encryption", "aes-256-gcm"),
        ("keystatus", "available"),
        ("keylocation", "file:///etc/zfs/keys/data.key"),
        ("compression", "lz4"),
        ("atime", "off"),
        ("xattr", "sa"),
        ("acltype", "posix"),
    ):
        case.zfs_set("data", prop, value)
    case.write_key_unit()
    case.write_docker_dropin()
    case.write_ufw_status(f"22/tcp                     ALLOW       {JUMP}")
    case.snapshot()
    return case
