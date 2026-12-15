"""Wipe Piri's and Ingot's state on a node, and keep everything that identifies
the node. For staging. Production is refused unless --production is
given, for a production stage that holds nothing worth keeping.

Wiped: the ingot database, every Piri database (piri on a one-Piri node,
piri_0, piri_1 and so on after the move to one Piri per volume), and the
contents of each app's data directory. That is the blobs, Ingot's local state
and the config `piri init` writes; the next init writes a fresh one and
creates a new proof set, because it looks proof sets up in its own database.

Kept: the control volume's OpenBao and its unseal token at
/etc/fil-one/seal-token, every key, wallet and DID in the node's OpenBao, and
the stored hilt-to-ingot delegation. The databases come back empty with the
same roles and passwords, so nothing has to be rendered again: the deploy
that provision-apps.py runs recreates them.

This is the node half of an app reset. Central is reset after it, and the apps
stay stopped here until then, with filone-reconcile.timer disabled so no pass
starts them. To bring them back, the operator runs keygen.py, which reissues
a Piri's delegation to sprue if SPRUE_DID changed, and onboarding-request.py,
which prints a make onboard-appliance command for each Piri. Once central has
run those, provision-apps.py starts the apps; it is the only script that lets
a Piri create a proof set, so a plain deploy-apps.py leaves every Piri
refusing to start. Last, the operator enables the timer. infra-central's
docs/reset-apps.md covers central's side of the reset.

On a node whose Ingot keeps its catalog log on a filesystem of its own, bound
over the data directory's segments folder, that filesystem is not emptied. The
reset stops before it changes anything when it holds data.

Not touched either: blobs a Piri keeps in object storage instead of its data
directory.

Usage:
  scripts/host/reset-apps.py [--yes]
  scripts/host/reset-apps.py --production

--production allows the reset on the prod stage. The confirmation is always
asked for there: --yes is refused with it.
"""

from __future__ import annotations

import os
import re
import stat
import sys
from collections.abc import Callable

from filone import lib
from filone.node import Node, is_app_data_dir, take_deploy_lock
from filone.system import DEVNULL, PASS, Die, Host, shell_words, split_lines

POSTGRES_CONTAINER = "filone-platform-postgres-1"
APP_DATABASE_PATTERN = "^(ingot|piri|piri_[0-9]+)$"
RECONCILE_TIMER = "filone-reconcile.timer"
RECONCILE_SERVICE = "filone-reconcile.service"

# What reads the operator's confirmation: given the Host and the prompt,
# returns the line they typed, as `read -rp <prompt> answer` sets answer, or
# None at the end of input, where read failed and set -e stopped the script.
LineReader = Callable[[Host, str], str | None]


def read_line(h: Host, prompt: str) -> str | None:
    """read -rp: print the prompt on stderr where stdin is a terminal, and read a line.

    Leading and trailing blanks are dropped and backslashes kept, as `read -r`
    with the default IFS does. None at the end of input, a partial last line
    included, where read exits non-zero.
    """
    stdin = sys.stdin
    if stdin.isatty():
        h.err.write(prompt)
        h.err.flush()
    line = stdin.readline()
    if not line.endswith("\n"):
        return None
    return line[:-1].strip(" \t\n")


def stdin_is_terminal() -> bool:
    """[ -t 0 ]"""
    try:
        return os.isatty(sys.stdin.fileno())
    except (AttributeError, OSError, ValueError):
        return False


def _version_key(name: str) -> tuple[str, int]:
    """sort -V for filone-piri and filone-piri-<n>."""
    prefix, _, number = name.rpartition("-")
    if prefix and number.isdigit():
        return (prefix, int(number))
    return (name, -1)


def _unmapped(h: Host, real: str) -> str:
    """A real path named as the node names it: the inverse of Files.path."""
    if h.files.root == "/":
        return real
    root = os.path.realpath(h.files.root)
    if real == root:
        return "/"
    if real.startswith(root + "/"):
        return real[len(root) :]
    return real


def _readlink_f(h: Host, path: str) -> str | None:
    """readlink -f: the path with every symlink resolved, or None where it fails.

    readlink -f needs every component but the last to exist.
    """
    if not path:
        return None
    resolved = os.path.realpath(h.files.path(path))
    if not os.path.isdir(os.path.dirname(resolved) or "/"):
        return None
    return _unmapped(h, resolved)


def app_databases(h: Host) -> str:
    """The app databases that exist now, one a line, as $(...) gives them.

    No docker exec in this script takes -i: on a node it would read from the
    operator's terminal.
    """
    result = h.run(
        "docker",
        "exec",
        POSTGRES_CONTAINER,
        "psql",
        "-U",
        "admin",
        "-d",
        "admin",
        "-v",
        "ON_ERROR_STOP=1",
        "-At",
        "-c",
        f"SELECT datname FROM pg_database WHERE datname ~ '{APP_DATABASE_PATTERN}' "
        "ORDER BY datname",
        stderr=PASS,
    )
    if not result.ok:
        raise Die(f"could not list the databases in {POSTGRES_CONTAINER}")
    return result.out


def checked_data_dir(n: Node, container: str, source_dir: str) -> str:
    """The host directory a container mounts its data from, resolved and checked.

    Checked before anything is deleted in it. Only the data roots of the two
    layouts pass: /mnt/fil-one on the cloud nodes, and /mnt/data/fil-one and
    /var/lib/fil-one (Ingot) on the bare-metal nodes, at a path
    is_app_data_dir accepts. The control volume is under the first root and
    holds Postgres and OpenBao, so it is refused by name.
    """
    h = n.h
    resolved = _readlink_f(h, source_dir)
    if resolved is None:
        raise Die(f"{container} mounts {source_dir}, which does not resolve")
    if resolved in ("", "/"):
        raise Die(f"{container} mounts {source_dir}, which resolves to '{resolved}'")
    if not h.files.is_dir(resolved):
        raise Die(f"{container} mounts {resolved}, which is not a directory")

    control = n.control_dir
    if resolved == control or resolved.startswith(control + "/"):
        raise Die(f"{container} mounts {resolved}, on the control volume; refusing to empty it")
    if not resolved.startswith(("/mnt/fil-one/", "/mnt/data/fil-one/", "/var/lib/fil-one/")):
        raise Die(
            f"{container} mounts {resolved}, outside /mnt/fil-one, /mnt/data/fil-one and "
            "/var/lib/fil-one; refusing to empty it"
        )
    if not is_app_data_dir(resolved):
        raise Die(
            f"{container} mounts {resolved}, which is not named for an app; refusing to empty it"
        )
    return resolved


def _mount_source(h: Host, container: str, destination: str) -> str:
    """The host path a container mounts at destination, or "" for none."""
    result = h.run(
        "docker",
        "inspect",
        "-f",
        f'{{{{range .Mounts}}}}{{{{if eq .Destination "{destination}"}}}}'
        "{{.Source}}{{end}}{{end}}",
        container,
        stderr=PASS,
    )
    if not result.ok:
        raise Die(f"could not inspect {container}")
    return result.out


def _first_entry(h: Host, directory: str) -> str:
    """find <dir> -mindepth 1 ! -name lost+found -print -quit.

    The first thing below directory, at any depth, that is not named
    lost+found, or "" when there is none. A lost+found is still descended
    into, as find does. Symlinks are not followed.
    """

    def walk(path: str) -> str:
        try:
            names = sorted(os.listdir(h.files.path(path)))
        except OSError:
            raise Die(f"could not look in {directory}") from None
        for name in names:
            child = f"{path}/{name}"
            if name != "lost+found":
                return child
            real = h.files.path(child)
            if os.path.isdir(real) and not os.path.islink(real):
                found = walk(child)
                if found:
                    return found
        return ""

    return walk(directory.rstrip("/") or "/")


def _remove_tree(h: Host, path: str, device: int) -> bool:
    """rm -rf --one-file-system <path>: False when anything could not be removed.

    A directory on another filesystem than the argument's is skipped, as rm
    skips it, and counts as a failure.
    """
    real = h.files.path(path)
    try:
        info = os.lstat(real)
    except FileNotFoundError:
        return True
    except OSError as error:
        h.warn(f"rm: cannot remove '{path}': {error.strerror}")
        return False
    ok = True
    if stat.S_ISDIR(info.st_mode):
        if info.st_dev != device:
            h.warn(f"rm: skipping '{path}', since it's on a different device")
            return False
        try:
            names = os.listdir(real)
        except OSError as error:
            h.warn(f"rm: cannot remove '{path}': {error.strerror}")
            return False
        for name in names:
            ok = _remove_tree(h, f"{path}/{name}", device) and ok
        try:
            os.rmdir(real)
        except OSError as error:
            h.warn(f"rm: cannot remove '{path}': {error.strerror}")
            return False
        return ok
    try:
        os.unlink(real)
    except OSError as error:
        h.warn(f"rm: cannot remove '{path}': {error.strerror}")
        return False
    return True


def empty_dir(h: Host, data_dir: str) -> None:
    """Remove everything in data_dir but lost+found, and keep the directory.

    find <dir> -xdev -mindepth 1 -maxdepth 1 ! -name lost+found
    -exec rm -rf --one-file-system -- {} +. Docker refuses to start a Piri
    whose directory is missing, so the directory itself stays. lost+found
    belongs to a filesystem whose root is emptied. --one-file-system keeps the
    removal from following a mount someone put further down.
    """
    try:
        names = sorted(os.listdir(h.files.path(data_dir)))
    except OSError:
        raise Die(f"could not empty {data_dir}") from None
    ok = True
    for name in names:
        if name == "lost+found":
            continue
        child = f"{data_dir}/{name}"
        try:
            device = os.lstat(h.files.path(child)).st_dev
        except FileNotFoundError:
            continue
        except OSError:
            ok = False
            continue
        ok = _remove_tree(h, child, device) and ok
    if not ok:
        raise Die(f"could not empty {data_dir}")


def _systemctl_quiet(h: Host, *args: str) -> bool:
    """systemctl <args> --quiet <timer> 2>/dev/null, as a yes or no."""
    return h.run("systemctl", *args, stdout=DEVNULL, stderr=DEVNULL).ok


def main(
    h: Host,
    argv: list[str],
    reader: LineReader | None = None,
    is_terminal: Callable[[], bool] | None = None,
) -> int:
    """reader reads the confirmation, read_line by default; is_terminal is [ -t 0 ]."""
    assume_yes = False
    production = False
    for arg in argv:
        if arg == "--yes":
            assume_yes = True
        elif arg == "--production":
            production = True
        elif arg in ("-h", "--help"):
            h.write_out(__doc__ or "")
            return 0
        else:
            raise Die(f"unknown argument: {arg} (usage: reset-apps.py [--yes] | --production)")

    n = Node.load(h)

    # Bash stopped on an unset STAGE with "STAGE: unbound variable"; an empty
    # one is refused below with the other stages.
    stage = n.var("STAGE")
    if stage == "staging":
        if production:
            raise Die(f"--production is for the prod stage; this node's stage is '{stage}'")
    elif stage == "prod":
        if not production:
            raise Die("refusing to reset the apps on stage 'prod' without --production")
        if assume_yes:
            raise Die(
                "--yes is refused with --production; the confirmation is always asked for on prod"
            )
    else:
        raise Die(
            f"refusing to reset the apps on stage '{stage}'; only staging and prod can be reset"
        )

    if not lib.container_running(h, POSTGRES_CONTAINER):
        raise Die(f"{POSTGRES_CONTAINER} is not running; run deploy-platform.py first")

    # A reconcile pass that deployed apps halfway through would start Piri
    # against a database that is about to be dropped.
    take_deploy_lock(n)

    h.say(f"=== reset apps ({n.name}, {stage}) ===")

    # Every Piri on the box, whichever layout it runs, then Ingot. Read from
    # Docker so a stopped container counts too, which is what a rerun after a
    # failure finds.
    listed = h.run("docker", "ps", "-a", "--format", "{{.Names}}", stderr=PASS)
    if not listed.ok:
        raise Die("could not list containers")
    names = listed.out.split("\n")
    app_containers = sorted(
        (name for name in names if re.fullmatch(r"filone-piri(-[0-9]+)?", name)),
        key=_version_key,
    )
    if "filone-ingot" in names:
        app_containers.append("filone-ingot")
    if not app_containers:
        raise Die("no filone-piri* or filone-ingot container on this box; nothing to reset")

    # Where each data directory is on the host, read off the container before
    # it is stopped. The compose file is not asked: the containers are what
    # was deployed, and the checkout may already be ahead of them.
    data_dirs: dict[str, str] = {}
    for container in app_containers:
        destination = "/data" if container == "filone-ingot" else "/data/piri"
        source_dir = _mount_source(h, container, destination)
        if not source_dir:
            raise Die(f"{container} has nothing mounted at {destination}")
        data_dirs[container] = checked_data_dir(n, container, source_dir)

    # Ingot's catalog log, where it has a filesystem of its own. The emptying
    # below stays on the data directory's filesystem and would leave the log
    # behind, so a log with anything in it stops the reset here, before
    # anything is changed.
    if "filone-ingot" in app_containers:
        segments_dir = _mount_source(h, "filone-ingot", "/data/segments")
        if segments_dir:
            leftover = _first_entry(h, segments_dir)
            if leftover:
                raise Die(
                    f"filone-ingot keeps its catalog log in {segments_dir}, a mount of its "
                    "own that this\n"
                    f"       reset does not empty, and it holds data ({leftover}). "
                    "Nothing was changed."
                )

    databases = app_databases(h)

    h.say("  containers to stop, and the data directories to empty:")
    for container in app_containers:
        h.say(f"    {container}  {data_dirs[container]}")
    h.say("  databases to drop; provision-apps.py recreates them empty:")
    if databases:
        for database in shell_words(databases):
            h.say(f"    {database}")
    else:
        h.say("    none left")
    h.say("  kept: OpenBao, the seal token, every key and wallet, the hilt proof")

    if not assume_yes:
        if not (is_terminal or stdin_is_terminal)():
            raise Die("no terminal to confirm on; pass --yes to reset without asking")
        h.say("")
        answer = (reader or read_line)(h, f"Type reset-{stage} to continue: ")
        if answer is None:
            # read hit the end of input, and set -e stopped the script silently.
            return 1
        if answer != f"reset-{stage}":
            raise Die("not confirmed; nothing was changed")

    h.say("[1/3] Stopping the apps")
    # Reconcile starts any app container that is not running, so it is kept
    # off until central is reset too. Disabled, so a reboot in between does
    # not start it again, and stopped whether or not it was enabled: a timer
    # started by hand without being enabled is active all the same. With the
    # deploy lock held no pass is past the point where it takes the lock, so
    # stopping the service cuts none off mid-deploy and cancels a retry
    # systemd queued after a failed one. All of it before the apps are
    # stopped, so no pass can start them again.
    if _systemctl_quiet(h, "is-enabled", "--quiet", RECONCILE_TIMER):
        if not h.run(
            "systemctl", "disable", "--now", RECONCILE_TIMER, stdout=DEVNULL, stderr=DEVNULL
        ).ok:
            raise Die(f"could not disable {RECONCILE_TIMER}")
        h.say(f"  disabled {RECONCILE_TIMER}")
    if _systemctl_quiet(h, "is-active", "--quiet", RECONCILE_TIMER):
        if not h.run("systemctl", "stop", RECONCILE_TIMER, stdout=PASS, stderr=PASS).ok:
            raise Die(f"could not stop {RECONCILE_TIMER}")
        h.say(f"  stopped {RECONCILE_TIMER}")
    h.run("systemctl", "stop", RECONCILE_SERVICE, stdout=PASS, stderr=DEVNULL)
    if not lib.stop_apps(n):
        h.say("  the apps were already stopped")
    # stop_apps on a lib.sh from before the move knew only filone-piri. The
    # rest are stopped here as well, since emptying the directory of a running
    # Piri corrupts it.
    for container in app_containers:
        if lib.container_running(h, container):
            h.say(f"  stopping {container}")
            if not h.run("docker", "stop", container, stdout=DEVNULL, stderr=PASS).ok:
                raise Die(f"could not stop {container}")

    h.say("[2/3] Dropping the databases")
    # WITH (FORCE) terminates the remaining connections first. The apps are
    # stopped, so any left are a psql session someone forgot about.
    for line in split_lines(databases):
        database = line.strip(" \t")
        if not database:
            continue
        dropped = h.run(
            "docker",
            "exec",
            POSTGRES_CONTAINER,
            "psql",
            "-U",
            "admin",
            "-d",
            "admin",
            "-v",
            "ON_ERROR_STOP=1",
            "--quiet",
            "-c",
            f'DROP DATABASE IF EXISTS "{database}" WITH (FORCE)',
            stdout=PASS,
            stderr=PASS,
        )
        if not dropped.ok:
            raise Die(f"could not drop database {database}")
        h.say(f"  dropped {database}")

    h.say("[3/3] Emptying the data directories")
    for container in app_containers:
        data_dir = data_dirs[container]
        empty_dir(h, data_dir)
        h.say(f"  emptied {data_dir}")

    h.say(
        "",
        "=== apps reset; they stay stopped ===",
        f"{RECONCILE_TIMER} is disabled, so nothing starts them early.",
        "Next: reset central (make reset-apps in infra-central), then:",
        "  1. scripts/host/keygen.py",
        "  2. scripts/host/onboarding-request.py, and run the make onboard-appliance",
        "     commands it prints in infra-central",
        "  3. scripts/host/provision-apps.py",
        "     (not deploy-apps.py: only provision-apps.py lets a Piri create a proof set)",
        f"  4. systemctl enable --now {RECONCILE_TIMER}",
    )
    return 0
