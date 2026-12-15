"""install-tools.py: the pinned tools and WAL-G.

The port of install-tools.test.sh, case by case. Covers a node that pins no
WAL-G, which installs cast and ucantool alone; a node that pins it, which
installs WAL-G's build for its architecture into a directory of the version's
own, outside PATH; a re-run, which downloads nothing; a new pin, which leaves
the version before it in place; and a checksum that does not match, which
installs nothing.

ToolsRunner answers uname from its arch, serves each release archive to curl
from a fixture built here, named for the archive the URL ends in, and extracts
it for tar in process. Every download and every run of an installed binary is
logged in its calls, as the bash stubs appended to their calls file.
"""

from __future__ import annotations

import hashlib
import io
import os
import re
import tarfile
from functools import cache

import pytest
from fakes import Call, FakeRunner, MountedFiles, Output, make_host, write_node

from filone.scripts import install_tools
from filone.system import Files

NODE = "test/node"
WALG_LIB = "/usr/local/lib/fil-one/wal-g"


@cache
def fixture(member: str) -> bytes:
    """A release archive holding one binary, named member, that says what it is."""
    data = f"#!/bin/sh\n# {member}\n".encode()
    buffer = io.BytesIO()
    with tarfile.open(fileobj=buffer, mode="w:gz") as archive:
        info = tarfile.TarInfo(member)
        info.size, info.mode = len(data), 0o755
        archive.addfile(info, io.BytesIO(data))
    return buffer.getvalue()


FIXTURES = {
    "foundry_v1.7.1_linux_amd64.tar.gz": "cast",
    "ucantool_0.1.0_linux_amd64.tar.gz": "ucantool",
    "foundry_v1.7.1_linux_arm64.tar.gz": "cast",
    "ucantool_0.1.0_linux_arm64.tar.gz": "ucantool",
    "wal-g-pg-22.04-amd64.tar.gz": "wal-g-pg-22.04-amd64",
    "wal-g-pg-22.04-aarch64.tar.gz": "wal-g-pg-22.04-aarch64",
}


def archive(name: str) -> bytes:
    # The two platforms' cast and ucantool archives are the same bytes here, as
    # their binaries were in the bash fixtures.
    return fixture(FIXTURES[name])


def sha(name: str) -> str:
    return hashlib.sha256(archive(name)).hexdigest()


class ToolsRunner(FakeRunner):
    def __init__(self, files: Files, arch: str) -> None:
        super().__init__()
        self.files = files
        self.arch = arch
        self.log: list[str] = []
        self.temps = 0

    def cmd_uname(self, call: Call) -> str:
        return f"{self.arch}\n"

    def cmd_mktemp(self, call: Call) -> str:
        self.temps += 1
        path = f"/tmp/tmp.{self.temps}"
        self.files.make_dirs(path)
        return f"{path}\n"

    def cmd_curl(self, call: Call) -> None:
        args = call.argv[1:]
        out = args[args.index("-o") + 1]
        url = args[-1]
        self.log.append(f"curl {url}")
        with open(out, "wb") as handle:
            handle.write(archive(url.rsplit("/", 1)[-1]))

    def cmd_tar(self, call: Call) -> None:
        args = call.argv[1:]
        assert args[0] == "-xzf" and args[2] == "-C"
        with tarfile.open(args[1]) as tar:
            tar.extract(args[4], args[3], filter="data")

    def binary(self, path: str, args: tuple[str, ...]) -> int:
        """Run an installed fixture: log its member name and arguments."""
        member = self.files.read_text(path).split("\n")[1].removeprefix("# ")
        self.log.append(" ".join((member, *args)))
        return 0

    def cmd_cast(self, call: Call) -> int:
        return self.binary("/usr/local/bin/cast", call.argv[1:])

    def cmd_ucantool(self, call: Call) -> int:
        return self.binary("/usr/local/bin/ucantool", call.argv[1:])

    def cmd_wal_g(self, call: Call) -> int:
        return self.binary(call.argv[0], call.argv[1:])

    def called(self, pattern: str) -> bool:
        return any(re.search(pattern, line) for line in self.log)


class Case:
    """setup: a node with cast and ucantool pinned to the fixtures, and WAL-G too when given."""

    def __init__(self, root: str, arch: str, walg_version: str) -> None:
        self.root = root
        self.files = MountedFiles(root)
        self.runner = ToolsRunner(self.files, arch)
        self.platform = "linux_arm64" if arch == "aarch64" else "linux_amd64"
        self.walg_arch = "aarch64" if arch == "aarch64" else "amd64"
        self.walg_version = walg_version
        self.walg_sha256 = sha(f"wal-g-pg-22.04-{self.walg_arch}.tar.gz") if walg_version else ""
        self.files.make_dirs("/usr/local/bin")
        self.write_settings()
        self.status = 0
        self.output = Output()

    def write_settings(self) -> None:
        env = (
            f"FILONE_NODE={NODE}\n"
            "FILONE_TAKES_BACKUPS=true\n"
            f"TARGET_PLATFORM={self.platform}\n"
            "FOUNDRY_VERSION=v1.7.1\n"
            f"FOUNDRY_SHA256={sha(f'foundry_v1.7.1_{self.platform}.tar.gz')}\n"
            "UCANTOOL_VERSION=v0.1.0\n"
            f"UCANTOOL_SHA256={sha(f'ucantool_0.1.0_{self.platform}.tar.gz')}\n"
        )
        if self.walg_version:
            env += f"WALG_VERSION={self.walg_version}\nWALG_SHA256={self.walg_sha256}\n"
        write_node(self.files, node=NODE, node_env=env)

    def install_tools(self) -> None:
        h, self.output = make_host(self.root, self.runner, self.files)
        self.status = install_tools.main(h, [])

    def said(self, text: str) -> bool:
        return text in self.output.getvalue()

    def real(self, path: str) -> str:
        return self.files.path(path)

    def executable(self, path: str) -> bool:
        return os.access(self.real(path), os.X_OK) and os.path.isfile(self.real(path))

    def mode(self, path: str) -> int:
        return os.stat(self.real(path)).st_mode & 0o7777


def walg_at(version: str) -> str:
    return f"{WALG_LIB}/{version}/wal-g"


@pytest.fixture
def root(tmp_path):
    return str(tmp_path)


def test_a_node_that_pins_no_walg(root):
    c = Case(root, "x86_64", "")
    c.install_tools()
    assert c.status == 0, "succeeds"
    assert c.executable("/usr/local/bin/cast"), "installs cast"
    assert c.executable("/usr/local/bin/ucantool"), "installs ucantool"
    assert not c.runner.called("wal-g"), "downloads no WAL-G"
    assert not c.files.exists(WALG_LIB), "creates no WAL-G directory"


def test_a_node_that_pins_walg(root):
    c = Case(root, "x86_64", "v3.0.10")
    c.install_tools()
    assert c.status == 0, "succeeds"
    assert c.runner.called(
        "^curl https://github.com/wal-g/wal-g/releases/download/v3.0.10/wal-g-pg-22.04-amd64.tar.gz$"
    ), "downloads the Postgres build for its release and architecture"
    assert c.executable(walg_at("v3.0.10")), "installs it under a directory of its version"
    assert c.mode(walg_at("v3.0.10")) == 0o755, "executable by all, written by its owner"
    assert c.mode(os.path.dirname(walg_at("v3.0.10"))) % 8 >= 5, (
        "in a directory every user may read, the container's postgres user among them"
    )
    assert not c.files.exists("/usr/local/bin/wal-g"), "puts nothing named wal-g on PATH"
    assert "v3.0.10 linux_amd64" in c.files.read_text("/etc/fil-one/wal-g.version").split("\n"), (
        "stamps the version and platform"
    )
    assert c.runner.called("^wal-g-pg-22.04-amd64 --version$"), "runs it once installed"
    assert c.executable("/usr/local/bin/cast") and c.executable("/usr/local/bin/ucantool"), (
        "still installs cast and ucantool where they were"
    )
    c.runner.log.clear()
    c.install_tools()
    assert c.status == 0, "a re-run succeeds"
    assert not c.runner.called("^curl "), "downloading nothing"
    assert c.said("wal-g already at v3.0.10 linux_amd64"), "and says so"


def test_a_new_walg_pin(root):
    c = Case(root, "x86_64", "v3.0.10")
    c.install_tools()
    c.walg_version = "v3.0.11"
    c.write_settings()
    c.install_tools()
    assert c.status == 0, "succeeds"
    assert c.runner.called(
        "^curl https://github.com/wal-g/wal-g/releases/download/v3.0.11/wal-g-pg-22.04-amd64.tar.gz$"
    ), "downloads the new version"
    assert c.executable(walg_at("v3.0.11")), "installs it beside the old one"
    assert c.executable(walg_at("v3.0.10")), (
        "and leaves the old one for archive_command until a pass moves it on"
    )


def test_an_arm64_node_that_pins_walg(root):
    c = Case(root, "aarch64", "v3.0.10")
    c.install_tools()
    assert c.status == 0, "succeeds"
    assert c.runner.called(
        "^curl https://github.com/wal-g/wal-g/releases/download/v3.0.10/wal-g-pg-22.04-aarch64.tar.gz$"
    ), "downloads the aarch64 build"
    assert c.executable(walg_at("v3.0.10")), "installs it"


def test_a_walg_archive_that_does_not_match_its_pin(root):
    c = Case(root, "x86_64", "v3.0.10")
    c.walg_sha256 = "0" * 64
    c.write_settings()
    c.install_tools()
    assert c.status != 0, "fails"
    assert not c.files.exists(walg_at("v3.0.10")), "installs nothing"
    assert not c.files.exists("/etc/fil-one/wal-g.version"), "and stamps nothing"
