"""Put a staging node into the state a lost OpenBao store leaves it in,
for a restore drill. Moves things aside and deletes nothing, and prints the
commands that put them back.

Without options it simulates a failed control storage on a node that comes
back within hours: the raft directory is moved aside and an empty one takes
its place, while the seal token and the host token on the root disk stay
where they are.

With --lose-root-disk-tokens it simulates an outage of 72 hours or more, or a
rebuilt host: both tokens are moved aside too. The restore then needs a seal
token reissued by central, and provision-platform.py mints a new host token.

Everything moved goes into $FILONE_CONTROL_DIR/openbao-drill-<UTC timestamp>/,
together with rollback.sh, which puts the original store back. A copy of the
host token goes there in either mode, because the restore can replace it and a
rollback to the original store needs the one that store issued.
openbao-restore-cleanup.py deletes these directories once the drill is over.

Disables the reconcile, snapshot and seal-token-renew timers and stops the
apps and OpenBao. Asks the operator to type the node's name before it changes
anything.

Usage:
  scripts/host/simulate-openbao-loss.py [--lose-root-disk-tokens]
"""

from __future__ import annotations

import errno
import sys
import time
from collections.abc import Callable

from filone import lib, openbao
from filone.node import BAO_CONTAINER, BAO_TOKEN_FILE, SEAL_TOKEN_FILE, Node
from filone.system import Die, Host

# What reads the operator's answer: given the Host and the prompt, returns the
# line they typed, as `read -rp <prompt> answer` sets answer, or None at the
# end of input, where read failed and set -e stopped the script.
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


def _stamp(h: Host) -> str:
    """`date -u +%Y%m%dT%H%M%SZ`"""
    return time.strftime("%Y%m%dT%H%M%SZ", time.gmtime(h.clock()))


def _copy_file(h: Host, source: str, destination: str) -> None:
    """cp -p, but for the times: same bytes and mode."""
    mode = h.files.mode(source)
    h.files.write(destination, h.files.read_bytes(source), 0o600 if mode is None else mode)


def _move_file(h: Host, source: str, destination: str) -> None:
    """mv for one file, which copies and deletes where the two are on different filesystems.

    The tokens live on the root disk and the drill directory on the control
    volume, so on a node the rename fails with EXDEV and the file is copied.
    """
    try:
        h.files.rename(source, destination)
    except OSError as error:
        if error.errno != errno.EXDEV:
            raise Die(f"cannot move '{source}' to '{destination}': {error.strerror}") from None
        _copy_file(h, source, destination)
        h.files.remove(source)


def rollback_script(n: Node, drill_dir: str, raft_dir: str) -> str:
    """The script that puts back what this run moves aside.

    Every path is fixed now, so it runs from any directory and in any later
    shell. It stays a bash script named rollback.sh, as the runbook and
    openbao-restore-cleanup.py know it; move_dir_back, which it sourced from
    lib.sh before, now runs from filone.openbao in the checkout.
    """
    scripts = f"{n.checkout}/scripts/host"
    return f"""#!/usr/bin/env bash
# Roll {n.name} back to the OpenBao store simulate-openbao-loss.py moved
# aside into {drill_dir}.
#
# The seal token goes back only when there is none on disk: once central has
# reissued it, the one moved aside is revoked, and the reissued one unseals
# this store as well.
set -euo pipefail

if [ ! -d {drill_dir}/openbao ] || [ -e {drill_dir}/openbao.restored ]; then
  echo "ERROR: {drill_dir} no longer holds the original store; was it rolled back already?" >&2
  exit 1
fi

docker stop {BAO_CONTAINER} >/dev/null
# move_dir_back renames, or copies where the raft directory is a mount point of
# its own. Arguments: the raft directory, the store moved aside, and where the
# store the raft directory holds now goes.
python3 -I -B - {raft_dir} {drill_dir}/openbao {drill_dir}/openbao.restored <<'PYTHON'
import sys
sys.path.insert(0, "{scripts}")
from filone import openbao
from filone.system import entrypoint
entrypoint(lambda h, argv: openbao.move_dir_back(h, *argv))
PYTHON
[ ! -e {drill_dir}/bao-token ] || mv -f {drill_dir}/bao-token {BAO_TOKEN_FILE}
[ -e {SEAL_TOKEN_FILE} ] || mv {drill_dir}/seal-token {SEAL_TOKEN_FILE}
{scripts}/deploy-platform.py
{scripts}/deploy-apps.py
systemctl enable --now filone-reconcile.timer {openbao.SNAPSHOT_TIMER} filone-seal-token-renew.timer
echo "{n.name} runs on its original OpenBao store again."
"""


def main(h: Host, argv: list[str], reader: LineReader | None = None) -> int:
    """reader reads the operator's confirmation; read_line by default."""
    lose_tokens = False
    for arg in argv:
        if arg == "--lose-root-disk-tokens":
            lose_tokens = True
        elif arg in ("-h", "--help"):
            h.write_out(__doc__ or "")
            return 0
        else:
            raise Die(f"unknown option: {arg}")

    n = Node.load(h)

    # Bash stopped on an unset STAGE with "STAGE: unbound variable"; Node.load
    # gives every node one, and an empty one is refused here all the same.
    stage = n.var("STAGE")
    if stage != "staging":
        raise Die(f"this node's stage is {stage}. Restore drills run on staging only.")

    raft_dir = f"{n.control_dir}/openbao"
    if not h.files.is_dir(raft_dir) or not h.files.listdir(raft_dir):
        raise Die(f"{raft_dir} is empty or missing, so there is no store to lose")

    if lose_tokens:
        scenario = (
            "an outage of 72 hours or more: the raft directory, the seal token and the host token"
        )
    else:
        scenario = "a failed control storage: the raft directory alone"
    h.say(f"This takes {n.name} out of service and simulates {scenario}.")
    answer = (reader or read_line)(h, "Type the node name to continue: ")
    if answer is None:
        # read hit the end of input, and set -e stopped the script silently.
        return 1
    if answer != n.name:
        raise Die(f"'{answer}' is not {n.name}; nothing was changed")

    drill_dir = f"{n.control_dir}/openbao-drill-{_stamp(h)}"

    h.say(f"=== simulate OpenBao loss ({n.name}) ===")

    h.say("[1/3] Pausing the timers")
    if not openbao.pause_node_timers(n):
        h.say("  none was enabled")

    h.say("[2/3] Stopping the apps and OpenBao")
    if not lib.stop_apps(n):
        h.say("  no app container was running")
    if lib.container_running(h, BAO_CONTAINER):
        h.say(f"  stopping {BAO_CONTAINER}")
        if not h.run("docker", "stop", BAO_CONTAINER, stdout="devnull", stderr="pass").ok:
            raise Die(f"could not stop {BAO_CONTAINER}")

    h.say(f"[3/3] Moving the store aside to {drill_dir}")
    h.files.install_dir(drill_dir, 0o700)
    openbao.move_bao_store_aside(n, f"{drill_dir}/openbao")
    h.say(f"  {raft_dir} is now empty")

    if lose_tokens:
        _move_file(h, SEAL_TOKEN_FILE, f"{drill_dir}/seal-token")
        h.say(f"  moved {SEAL_TOKEN_FILE} aside")
        if h.files.exists(BAO_TOKEN_FILE):
            _move_file(h, BAO_TOKEN_FILE, f"{drill_dir}/bao-token")
            h.say(f"  moved {BAO_TOKEN_FILE} aside")
    elif h.files.exists(BAO_TOKEN_FILE):
        _copy_file(h, BAO_TOKEN_FILE, f"{drill_dir}/bao-token")

    rollback = f"{drill_dir}/rollback.sh"
    h.files.write(rollback, rollback_script(n, drill_dir, raft_dir), 0o700)

    h.say(
        "",
        f"=== {n.name} has lost its OpenBao store ===",
        "Next: the restore, as docs/runbook/restore-openbao-from-snapshot.md describes.",
        "",
        "To roll back to the original store instead, at any point, run:",
        "",
        f"  {rollback}",
    )
    return 0
