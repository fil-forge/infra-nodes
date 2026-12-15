"""In-process stand-ins for the machine, for the host scripts' tests.

A test builds a Host with make_host: a FakeRunner in place of every command,
Files rooted at a temporary directory and owned by the test's own user, a
FakeClock whose sleep advances it instantly, and stdout and stderr collected
in one Output, in the order they were written, as a journal would show them.

FakeRunner answers each command through a method named for it: a call to
`docker ...` goes to cmd_docker, `git ...` to cmd_git, a path such as
/opt/x/deploy-apps.py to cmd_deploy_apps_py. A command with no method succeeds
and prints nothing. A test file subclasses FakeRunner with the behaviour its
script needs, and injects a failure by overriding one method or by a flag the
method reads. Every call is recorded, with its argv, environment and input.
"""

from __future__ import annotations

import io
import os
import re
from collections.abc import Mapping
from dataclasses import dataclass, field

from filone.system import CAPTURE, DEVNULL, PASS, STDOUT, Files, Host, Result, Stream

Answer = Result | int | str | None


@dataclass
class Call:
    argv: tuple[str, ...]
    env: dict[str, str]
    input: str | None
    timeout: float | None = None

    @property
    def line(self) -> str:
        """The call as `echo "<name> $*"` logged it in the bash stubs."""
        return " ".join(self.argv)

    @property
    def name(self) -> str:
        return os.path.basename(self.argv[0])

    def has(self, *words: str) -> bool:
        """Whether every word is one of the arguments."""
        return all(word in self.argv[1:] for word in words)

    def contains(self, text: str) -> bool:
        """Whether the call, as one line, contains text: [[ " $* " == *text* ]]."""
        return text in f" {self.line} "


class Output(io.StringIO):
    """stdout and stderr together, in the order they were written."""

    def __init__(self) -> None:
        super().__init__()
        self.stdout = io.StringIO()
        self.stderr = io.StringIO()

    def stream(self, which: io.StringIO) -> _Tee:
        return _Tee(self, which)


class _Tee(io.StringIO):
    def __init__(self, both: Output, one: io.StringIO) -> None:
        super().__init__()
        self.both = both
        self.one = one

    def write(self, text: str) -> int:
        self.both.write(text)
        self.one.write(text)
        return len(text)


class FakeRunner:
    def __init__(self) -> None:
        self.calls: list[Call] = []
        self.out: io.StringIO | None = None
        self.err: io.StringIO | None = None

    def run(
        self,
        *argv: str,
        env: Mapping[str, str] | None = None,
        input: str | None = None,
        stdout: Stream = CAPTURE,
        stderr: Stream = CAPTURE,
        timeout: float | None = None,
        cwd: str | None = None,
    ) -> Result:
        call = Call(tuple(argv), dict(env or {}), input, timeout)
        self.calls.append(call)
        result = _result(self.handle(call))
        out, err = result.stdout, result.stderr
        if stderr == STDOUT:
            out, err = out + err, ""
            stderr = stdout
        if stdout == PASS and self.out is not None:
            self.out.write(out)
        if stderr == PASS and self.err is not None:
            self.err.write(err)
        return Result(
            result.status,
            out if stdout == CAPTURE else "",
            err if stderr == CAPTURE else "",
            result.timed_out,
        )

    def handle(self, call: Call) -> Answer:
        method = getattr(self, "cmd_" + re.sub(r"[^A-Za-z0-9]", "_", call.name), None)
        if method is None:
            return None
        return method(call)

    # --- Reading the log -----------------------------------------------------

    @property
    def lines(self) -> list[str]:
        return [call.line for call in self.calls]

    def named(self, name: str) -> list[Call]:
        return [call for call in self.calls if call.name == name]

    def ran(self, line: str) -> bool:
        """Whether a call, as one line, was exactly line."""
        return line in self.lines

    def ran_matching(self, pattern: str) -> bool:
        return any(re.search(pattern, line) for line in self.lines)


def _result(answer: Answer) -> Result:
    if answer is None:
        return Result(0)
    if isinstance(answer, Result):
        return answer
    if isinstance(answer, int):
        return Result(answer)
    return Result(0, answer)


def timed_out() -> Result:
    """What a runner returns for a command it killed at its deadline."""
    return Result(137, "", "", timed_out=True)


@dataclass
class FakeClock:
    """A clock that sleep advances, so a wait for a deadline takes no real time."""

    now: float = 1_700_000_000.0
    slept: list[float] = field(default_factory=list)

    def __call__(self) -> float:
        return self.now

    def sleep(self, seconds: float) -> None:
        self.slept.append(seconds)
        self.now += seconds


class MountedFiles(Files):
    """Files where every directory but / is on a mounted volume, unless listed in unmounted.

    The bash tests' stat stub answered 1 for / and 2 for everything else.
    """

    def __init__(self, root: str, unmounted: set[str] | None = None) -> None:
        super().__init__(root, owner=(os.getuid(), os.getgid()))
        self.unmounted = unmounted if unmounted is not None else set()
        self.mount_roots: set[str] = set()

    def device(self, path: str) -> int | None:
        if not os.path.lexists(self.path(path)):
            return None
        if path == "/":
            return 1
        if path in self.mount_roots:
            return 3
        if any(path == d or path.startswith(d.rstrip("/") + "/") for d in self.unmounted):
            return 1
        return 2


def make_host(
    root: str,
    runner: FakeRunner | None = None,
    files: Files | None = None,
    env: dict[str, str] | None = None,
    clock: FakeClock | None = None,
    euid: int = 0,
    cgroup: str = "",
) -> tuple[Host, Output]:
    """A Host on a temporary root, and the Output its stdout and stderr go to."""
    runner = runner or FakeRunner()
    files = files or MountedFiles(root)
    clock = clock or FakeClock()
    output = Output()
    out, err = output.stream(output.stdout), output.stream(output.stderr)
    runner.out, runner.err = out, err
    host = Host(
        runner=runner,
        files=files,
        env=dict(env if env is not None else {"PATH": "/usr/bin:/bin"}),
        out=out,
        err=err,
        clock=clock,
        sleep=clock.sleep,
        euid=euid,
        cgroup=lambda: cgroup,
    )
    return host, output


__all__ = ["CAPTURE", "DEVNULL", "PASS", "STDOUT"]


def write_node(
    files: Files,
    node: str = "testnode",
    node_env: str | None = None,
    conf_extra: str = "",
    checkout: str = "/opt/fil-one",
) -> None:
    """A provisioned node's /etc/fil-one/node.conf, its checkout's node.env and its volumes."""
    for directory in (
        "/etc/fil-one",
        "/etc/systemd/system",
        "/run/fil-one",
        "/mnt/fil-one/control",
        "/mnt/fil-one/data",
        f"{checkout}/nodes/{node}/platform",
        f"{checkout}/nodes/{node}/apps",
        f"{checkout}/systemd",
    ):
        files.make_dirs(directory)
    files.write(
        "/etc/fil-one/node.conf",
        f"FILONE_NODE={node}\nFILONE_CHECKOUT={checkout}\nFILONE_GIT_REF=main\n{conf_extra}",
    )
    if node_env is None:
        node_env = (
            f"FILONE_NODE={node}\nSTAGE=test\nREGION_LABEL=test-1\nFILONE_TAKES_BACKUPS=false\n"
        )
    files.write(f"{checkout}/nodes/{node}/node.env", node_env)
