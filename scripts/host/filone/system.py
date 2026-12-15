"""Everything the host scripts do to the machine, behind three small seams.

The scripts run as root on a node nobody watches, against Docker, git,
systemd, strongSwan, ZFS and the filesystem. Each of those is reached through
one of the classes here and nothing else, so a test can run a whole script in
process against a temporary root and a fake runner:

- Runner runs a command and returns its Result. SubprocessRunner is the real
  one; tests use tests/fakes.py's FakeRunner.
- Files reads and writes files under a root, "/" on a node and a temporary
  directory in a test, and sets the owner a node needs on what it creates.
- Locks takes flock(2) locks on files, waiting with the Host's clock and sleep.

Host bundles them with the environment children inherit, the output streams,
the clock and sleep, so a script takes one argument and a test builds one
object.

Paths. Code always names files by their path on the node, such as
/etc/fil-one/node.conf, and Files maps that under its root. A path handed to a
real command in an argument has to be mapped the same way, with Files.path; on
a node the mapping is the identity.

Only the standard library of Python 3.12, staging's Ubuntu 24.04, may be
imported here or anywhere under filone/: a node runs these files straight from
its git checkout with the system python3, with nothing installed.
"""

from __future__ import annotations

import contextlib
import fcntl
import os
import subprocess
import sys
import tempfile
import time
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass, field
from typing import Literal, Protocol, TextIO

# What to do with a command's stdout or stderr. CAPTURE keeps it in the Result,
# PASS lets it through to this process's own stream (a node's journal), DEVNULL
# drops it, and for stderr only, STDOUT sends it wherever stdout goes, as 2>&1.
Stream = Literal["capture", "pass", "devnull", "stdout"]
CAPTURE: Stream = "capture"
PASS: Stream = "pass"
DEVNULL: Stream = "devnull"
STDOUT: Stream = "stdout"

# Text is decoded and encoded with surrogateescape throughout, so bytes that
# are not UTF-8 come back out exactly as they went in.
ENCODING = "utf-8"
ERRORS = "surrogateescape"


class Die(Exception):
    """Stop the script: print "ERROR: <message>" on stderr and exit <status>.

    The Python form of lib.sh's die. Raised rather than exiting on the spot, so
    a test sees it as an exception and a caller that has to clean up can.
    """

    def __init__(self, message: str, status: int = 1) -> None:
        super().__init__(message)
        self.message = message
        self.status = status


def die(message: str, status: int = 1) -> Die:
    """Raise Die. Typed as returning it, so `raise die(...)` also reads right."""
    raise Die(message, status)


@dataclass(frozen=True)
class Result:
    """What a command did: its exit status and what it printed."""

    status: int
    stdout: str = ""
    stderr: str = ""
    # Set when the runner killed the command at its deadline. status is then
    # 137, as from `timeout -s KILL`.
    timed_out: bool = False

    @property
    def ok(self) -> bool:
        return self.status == 0

    @property
    def out(self) -> str:
        """stdout as bash's $(...) gives it: trailing newlines removed, nothing else."""
        return self.stdout.rstrip("\n")

    def lines(self) -> list[str]:
        """stdout's lines, as `while read -r line` reads them."""
        return self.stdout.splitlines()


class Runner(Protocol):
    """Runs one command. The only way any host script starts a process."""

    def run(
        self,
        *argv: str,
        env: Mapping[str, str] | None = None,
        input: str | None = None,
        stdout: Stream = CAPTURE,
        stderr: Stream = CAPTURE,
        timeout: float | None = None,
        cwd: str | None = None,
    ) -> Result: ...


def _stream(mode: Stream) -> int | None:
    if mode == CAPTURE:
        return subprocess.PIPE
    if mode == DEVNULL:
        return subprocess.DEVNULL
    if mode == STDOUT:
        return subprocess.STDOUT
    return None


def _text(data: bytes | None) -> str:
    return data.decode(ENCODING, ERRORS) if data else ""


class SubprocessRunner:
    """The real Runner, on subprocess.

    Python's own buffered output is flushed before each command, so what this
    process printed comes before what the command prints, in the journal as on
    a terminal. File descriptors registered with keep_fd, the held lock files,
    are inherited by every child, as bash children inherit an open descriptor.
    """

    def __init__(self) -> None:
        self.inherited_fds: set[int] = set()

    def keep_fd(self, fd: int) -> None:
        self.inherited_fds.add(fd)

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
        sys.stdout.flush()
        sys.stderr.flush()
        data = input.encode(ENCODING, ERRORS) if input is not None else None
        try:
            process = subprocess.Popen(
                list(argv),
                env=dict(env) if env is not None else None,
                stdin=subprocess.PIPE if data is not None else subprocess.DEVNULL,
                stdout=_stream(stdout),
                stderr=_stream(stderr),
                cwd=cwd,
                pass_fds=tuple(sorted(self.inherited_fds)),
            )
        except FileNotFoundError:
            return Result(127, "", f"{argv[0]}: command not found\n")
        except PermissionError:
            return Result(126, "", f"{argv[0]}: permission denied\n")
        timed_out = False
        try:
            out, err = process.communicate(data, timeout=timeout)
        except subprocess.TimeoutExpired:
            process.kill()
            out, err = process.communicate()
            timed_out = True
        status = process.returncode
        # As bash reports a command a signal ended: 128 plus the signal.
        if status < 0:
            status = 128 - status
        return Result(status, _text(out), _text(err), timed_out)


class Files:
    """The filesystem, under a root, with the owner a node gives what it creates.

    Every method takes a path as the node names it and maps it under root. On a
    node root is "/" and owner root's (0, 0); a test passes its temporary
    directory and its own uid and gid. A test that has to make one operation
    fail subclasses this and overrides that method.
    """

    def __init__(self, root: str = "/", owner: tuple[int, int] = (0, 0)) -> None:
        self.root = os.path.abspath(root)
        self.owner = owner

    # --- Paths ---------------------------------------------------------------

    def path(self, path: str) -> str:
        """Where a node path really is: itself on a node, under root in a test."""
        if self.root == "/" or not path.startswith("/"):
            return path
        if path == self.root or path.startswith(self.root + "/"):
            return path
        return self.root + path

    def exists(self, path: str) -> bool:
        return os.path.lexists(self.path(path))

    def is_file(self, path: str) -> bool:
        return os.path.isfile(self.path(path))

    def is_dir(self, path: str) -> bool:
        return os.path.isdir(self.path(path))

    def is_readable(self, path: str) -> bool:
        return os.access(self.path(path), os.R_OK) and os.path.isfile(self.path(path))

    def is_nonempty(self, path: str) -> bool:
        """[ -s path ]"""
        try:
            return os.stat(self.path(path)).st_size > 0
        except OSError:
            return False

    def device(self, path: str) -> int | None:
        """The device number of the filesystem a path is on, or None (stat -c %d)."""
        try:
            return os.stat(self.path(path)).st_dev
        except OSError:
            return None

    def mode(self, path: str) -> int | None:
        try:
            return os.stat(self.path(path)).st_mode & 0o7777
        except OSError:
            return None

    def mtime(self, path: str) -> float | None:
        try:
            return os.stat(self.path(path)).st_mtime
        except OSError:
            return None

    def listdir(self, path: str) -> list[str]:
        """Names in a directory, sorted as a bash glob sorts them in the C locale."""
        try:
            return sorted(os.listdir(self.path(path)))
        except OSError:
            return []

    # --- Reading -------------------------------------------------------------

    def read_bytes(self, path: str) -> bytes:
        with open(self.path(path), "rb") as handle:
            return handle.read()

    def read_text(self, path: str) -> str:
        return self.read_bytes(path).decode(ENCODING, ERRORS)

    def read_or(self, path: str, default: str = "") -> str:
        """The file's text, or default when it cannot be read: $(cat f 2>/dev/null || true)."""
        try:
            return self.read_text(path)
        except OSError:
            return default

    def same_content(self, path: str, data: str | bytes) -> bool:
        """Whether path is a file holding exactly data (cmp -s)."""
        raw = data.encode(ENCODING, ERRORS) if isinstance(data, str) else data
        try:
            return self.read_bytes(path) == raw
        except OSError:
            return False

    # --- Writing -------------------------------------------------------------

    def chown(self, path: str) -> None:
        """Give a file the configured owner. A no-op when it already has it."""
        real = self.path(path)
        stat = os.lstat(real)
        if (stat.st_uid, stat.st_gid) != self.owner:
            os.lchown(real, *self.owner)

    def chmod(self, path: str, mode: int) -> None:
        os.chmod(self.path(path), mode)

    def make_dirs(self, path: str) -> None:
        """mkdir -p"""
        os.makedirs(self.path(path), exist_ok=True)

    def install_dir(self, path: str, mode: int = 0o755) -> None:
        """install -d -m <mode> -o root -g root: create, then set mode and owner."""
        os.makedirs(self.path(path), exist_ok=True)
        os.chmod(self.path(path), mode)
        self.chown(path)

    def write(self, path: str, data: str | bytes, mode: int = 0o644) -> None:
        """Replace path with data, atomically, at mode and the configured owner.

        Written to a temporary file in the same directory and renamed over the
        destination, so a reader never sees half a file and a failed write
        leaves the old one in place. The temporary file is created at mode
        0600 and given its final mode before any data reaches it, so a secret
        is never readable by anyone else, even for a moment.
        """
        raw = data.encode(ENCODING, ERRORS) if isinstance(data, str) else data
        real = self.path(path)
        directory, name = os.path.split(real)
        fd, tmp = tempfile.mkstemp(prefix=f".{name}.", dir=directory)
        try:
            os.fchmod(fd, mode)
            if os.fstat(fd).st_uid != self.owner[0] or os.fstat(fd).st_gid != self.owner[1]:
                os.fchown(fd, *self.owner)
            with os.fdopen(fd, "wb") as handle:
                fd = -1
                handle.write(raw)
            os.replace(tmp, real)
        except BaseException:
            if fd >= 0:
                os.close(fd)
            with contextlib.suppress(OSError):
                os.unlink(tmp)
            raise

    def write_if_changed(self, path: str, data: str | bytes, mode: int = 0o644) -> bool:
        """Write data unless path already holds exactly that. True when it wrote."""
        if self.is_file(path) and self.same_content(path, data):
            return False
        self.write(path, data, mode)
        return True

    def append(self, path: str, data: str) -> None:
        with open(self.path(path), "a", encoding=ENCODING, errors=ERRORS) as handle:
            handle.write(data)

    def touch(self, path: str) -> None:
        with open(self.path(path), "a"):
            pass

    def copy(self, source: str, destination: str, mode: int = 0o644) -> None:
        """install -m <mode> <source> <destination>, atomically."""
        self.write(destination, self.read_bytes(source), mode)

    def rename(self, source: str, destination: str) -> None:
        os.replace(self.path(source), self.path(destination))

    def remove(self, path: str) -> None:
        """rm -f"""
        with contextlib.suppress(FileNotFoundError):
            os.unlink(self.path(path))

    def remove_tree(self, path: str) -> None:
        """rm -rf"""
        import shutil

        real = self.path(path)
        if os.path.isdir(real) and not os.path.islink(real):
            shutil.rmtree(real)
        else:
            self.remove(path)


class LockTimeout(Exception):
    """Raised by Locks.take when the lock stayed held past the wait."""


class Locks:
    """flock(2) locks on files, as flock(1) takes them.

    fcntl.flock rather than lockf, so a lock taken here contends with one
    taken by flock(1) in a shell script or a systemd unit's ExecStopPost on the
    same file. A held lock's descriptor is inherited by every command the
    runner starts, as a bash script's `exec 9>file; flock 9` is, so a child
    holds the lock for as long as it runs too.
    """

    # How often a waiting take tries again.
    POLL = 0.1

    def __init__(
        self,
        files: Files,
        runner: Runner,
        clock: Callable[[], float],
        sleep: Callable[[float], None],
    ) -> None:
        self.files = files
        self.runner = runner
        self.clock = clock
        self.sleep = sleep
        self.held: dict[str, int] = {}

    def take(self, path: str, wait: float | None) -> bool:
        """Lock path exclusively.

        wait=None waits forever, 0 tries once, anything else waits up to that
        many seconds. Returns False when wait was 0 and the lock is held, and
        raises LockTimeout when a positive wait ran out.
        """
        fd = os.open(self.files.path(path), os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o644)
        deadline = None if wait is None else self.clock() + wait
        while True:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if deadline is not None and self.clock() >= deadline:
                    os.close(fd)
                    if wait == 0:
                        return False
                    raise LockTimeout(path) from None
                self.sleep(self.POLL)
        os.set_inheritable(fd, True)
        keep = getattr(self.runner, "keep_fd", None)
        if keep is not None:
            keep(fd)
        self.held[path] = fd
        return True

    def release(self, path: str) -> None:
        fd = self.held.pop(path, None)
        if fd is None:
            return
        inherited = getattr(self.runner, "inherited_fds", None)
        if isinstance(inherited, set):
            inherited.discard(fd)
        os.close(fd)

    def release_all(self) -> None:
        for path in list(self.held):
            self.release(path)


def _read_cgroup_file() -> str:
    try:
        with open("/proc/self/cgroup") as handle:
            return handle.read()
    except OSError:
        return ""


@dataclass
class Host:
    """One script's view of the machine. See the module docstring."""

    runner: Runner
    files: Files
    # The environment every command inherits, and the one bash's exported
    # variables live in. A script that exports a variable sets it here.
    env: dict[str, str]
    out: TextIO = field(default_factory=lambda: sys.stdout)
    err: TextIO = field(default_factory=lambda: sys.stderr)
    clock: Callable[[], float] = time.time
    sleep: Callable[[float], None] = time.sleep
    # The effective uid, which `id -u` prints.
    euid: int = field(default_factory=os.geteuid)
    # The contents of /proc/self/cgroup, read when a script asks which systemd
    # unit it runs in.
    cgroup: Callable[[], str] = _read_cgroup_file
    locks: Locks = field(init=False)

    def __post_init__(self) -> None:
        self.locks = Locks(self.files, self.runner, self.clock, self.sleep)

    @classmethod
    def system(cls) -> Host:
        """The real machine, for an entry point."""
        return cls(runner=SubprocessRunner(), files=Files(), env=dict(os.environ))

    # --- Output --------------------------------------------------------------

    def say(self, *lines: str) -> None:
        """Print each line on stdout, as echo does."""
        for line in lines:
            print(line, file=self.out)

    def warn(self, *lines: str) -> None:
        """Print each line on stderr, as echo >&2 does."""
        for line in lines:
            print(line, file=self.err)

    def write_out(self, text: str) -> None:
        """Print text on stdout as it is, as printf '%s' does."""
        self.out.write(text)

    # --- Commands ------------------------------------------------------------

    def run(
        self,
        *argv: str,
        env: Mapping[str, str] | None = None,
        extra_env: Mapping[str, str] | None = None,
        input: str | None = None,
        stdout: Stream = CAPTURE,
        stderr: Stream = CAPTURE,
        timeout: float | None = None,
        cwd: str | None = None,
    ) -> Result:
        """Run a command in this Host's environment.

        extra_env adds variables for this command alone, as `NAME=value cmd`
        does in bash; env replaces the environment altogether.
        """
        environment = dict(self.env if env is None else env)
        if extra_env:
            environment.update(extra_env)
        return self.runner.run(
            *argv,
            env=environment,
            input=input,
            stdout=stdout,
            stderr=stderr,
            timeout=timeout,
            cwd=cwd,
        )

    # --- Time ----------------------------------------------------------------

    def now(self) -> int:
        """The Unix time in whole seconds, as `date +%s` prints it."""
        return int(self.clock())

    def utc_stamp(self) -> str:
        """`date -u +%Y-%m-%dT%H:%M:%SZ`"""
        return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(self.clock()))


def entrypoint(main: Callable[[Host, list[str]], int | None]) -> None:
    """Run a script's main on the real machine and exit with its status.

    stdout and stderr are line-buffered, so each line reaches the journal as it
    is printed and in order with what the commands it starts print. A Die
    prints "ERROR: <message>" on stderr and exits with its status, as lib.sh's
    die does.
    """
    for stream in (sys.stdout, sys.stderr):
        reconfigure = getattr(stream, "reconfigure", None)
        if reconfigure is not None:
            reconfigure(line_buffering=True, errors=ERRORS)
    host = Host.system()
    try:
        status = main(host, sys.argv[1:]) or 0
    except Die as error:
        sys.stdout.flush()
        print(f"ERROR: {error.message}", file=sys.stderr)
        status = error.status
    except KeyboardInterrupt:
        status = 130
    finally:
        sys.stdout.flush()
        sys.stderr.flush()
    sys.exit(status)


def split_lines(text: str) -> list[str]:
    """Non-empty lines, as `for x in $(...)` over one item a line reads them."""
    return [line for line in text.split("\n") if line]


def shell_words(text: str) -> list[str]:
    """Words split on blanks and newlines, as an unquoted $(...) splits them."""
    return text.split()


def argv_text(argv: Sequence[str]) -> str:
    """A command as `$*` shows it: its words joined by one space."""
    return " ".join(argv)
