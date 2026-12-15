"""Wait until restarting the named Piris will not cost a proof.

Usage: pdp-gate.py <piri service>...

An apps deploy gates one Piri at a time, because it recreates them one at a
time. A platform deploy restarts Postgres under every Piri at once, so it names
them all and the gate waits until every one of them reports safe in the same
poll. Gating them one after another would let the first drift back into a
challenge window while the gate waits on the last.

`piri status upgrade-check` answers the question directly, by exit code:
  0  safe
  1  not safe: proving, in a challenge window it has not proven yet, or in a
     fault state. The output says which.
  2  cannot tell

It fails closed. A Piri that owes proofs and will not say whether one is in
flight blocks the deploy until it answers or the timeout runs out; only a Piri
with no proof set at all skips the wait.

The gate runs in staging as well as production, because a gate that only runs
in production is a gate nobody has tested.

Env:
  PDP_GATE_TIMEOUT   seconds to wait (default 2700, comfortably past one
                     calibration proving period)
  PDP_GATE_INTERVAL  seconds between polls (default 30)

Exits 0 once every named Piri is safe to restart or has nothing to wait for,
and 1 with "ERROR: ..." on stderr when the wait ran out or the answer is
unknown.
"""

from __future__ import annotations

from filone import lib
from filone.system import DEVNULL, STDOUT, Die, Host

# Paths inside the container, the same for every Piri: each one mounts its own
# data directory at /data/piri.
PIRI_CONFIG = "/data/piri/piri-config.toml"
# Written by the entrypoint once `piri init` has returned. See the config probe
# in owes_proofs. The stamp replaced the snapshot; a Piri that has not re-run
# init since still has only the snapshot, and the entrypoint never deletes it,
# so a Piri where init has ever completed has at least one of them.
PIRI_INIT_STAMP = "/data/piri/piri-init.stamp"
PIRI_BASE_SNAPSHOT = "/data/piri/piri-base-config.applied.toml"


def main(h: Host, argv: list[str]) -> int:
    timeout_text = h.env.get("PDP_GATE_TIMEOUT") or "2700"
    interval_text = h.env.get("PDP_GATE_INTERVAL") or "30"
    if not argv:
        raise Die("usage: pdp-gate.py <piri service>...")

    waiting = [service for service in argv if owes_proofs(h, service)]
    if not waiting:
        return 0

    deadline = h.now() + int(timeout_text)
    names = " ".join(waiting)

    h.say(f"  waiting for a safe window for {names} (timeout {timeout_text}s)")
    while True:
        all_safe = True
        last_answers = ""
        for service in waiting:
            result = h.run(
                "docker",
                "exec",
                "-i",
                f"filone-{service}",
                "piri",
                "status",
                "upgrade-check",
                "--config",
                PIRI_CONFIG,
                stderr=STDOUT,
            )
            output = result.out
            if result.status == 0:
                h.say(f"  {service}: safe to restart")
            elif result.status == 1:
                # A definite no. Piri's output already says "not safe" and why,
                # so it is printed as it is.
                h.say(f"  {service}: {output}")
                all_safe = False
            else:
                # Piri is up and owes proofs but will not say whether one is in
                # flight, most often because the chain RPC is unreachable.
                # Treated as unsafe: the one benign cause was ruled out before
                # the loop.
                h.say(f"  {service}: cannot determine: {output}")
                all_safe = False
            last_answers += f"\n         {service}: {output}"

        if all_safe:
            return 0

        if h.now() >= deadline:
            raise Die(
                f"no safe restart window for {names} within {timeout_text}s.\n"
                "       Deploy aborted rather than risking a missed proof."
                f" The last answers were:{last_answers}\n"
                "       Re-run once the challenge window has passed, or raise"
                " PDP_GATE_TIMEOUT if the\n"
                "       proving period is longer than this. If a Piri is wedged"
                " and cannot answer at all,\n"
                "       'docker stop filone-<service>' and re-run: a Piri that"
                " is already down has no\n"
                "       proof in flight, and the deploy will proceed."
            )

        h.sleep(float(interval_text))


def _probe(h: Host, container: str, *command: str) -> int:
    """The exit status of a command in the container, its output dropped."""
    return h.run("docker", "exec", "-i", container, *command, stdout=DEVNULL, stderr=DEVNULL).status


def owes_proofs(h: Host, service: str) -> bool:
    """Whether a restart of this Piri could cost a proof.

    False when there is nothing to wait for; raises Die when the answer is
    unknown.
    """
    container = f"filone-{service}"

    # Nothing to interrupt. A Piri that has not started yet, or is already
    # down, has no proof in flight.
    if not lib.container_running(h, container):
        h.say(f"  {service} is not running; nothing to wait for")
        return False

    # A Piri with no proof set has no proof to miss. That is the state a first
    # deploy is in, and it is also the one state where `upgrade-check` cannot
    # answer for a benign reason, so it is established here rather than
    # inferred from the check failing to answer. Everything past this point
    # owes proofs, and a check that will not answer is a reason to stop.
    #
    # The config is looked for before it is read. `piri init` writes it on the
    # first boot, and until init returns there is no file. Folding that case
    # into the read below would report it as a broken `docker exec` — grep
    # exits 2 for a file it cannot open, and the gate would stop a first
    # deploy every time.
    #
    # A missing config is not on its own proof that init never ran. Deleting
    # the file does not release an on-chain proof set, and a Piri already
    # serving from a config it loaded at startup keeps proving without it. So
    # a missing config sends the gate to a second question, below, and only a
    # Piri that answers "init has never completed" skips the wait.
    config_probe = _probe(h, container, "sh", "-c", 'test -f "$1"', "sh", PIRI_CONFIG)

    if config_probe == 1:
        # The entrypoint writes PIRI_INIT_STAMP (PIRI_BASE_SNAPSHOT, before it)
        # as its last step after `piri init` returns, so one exists only where
        # init has once completed. Neither, and no config, is the state a first
        # deploy is in: nothing on chain, nothing to miss, and interrupting
        # init costs nothing because init is safe to re-run.
        init_probe = _probe(
            h,
            container,
            "sh",
            "-c",
            'test -f "$1" || test -f "$2"',
            "sh",
            PIRI_INIT_STAMP,
            PIRI_BASE_SNAPSHOT,
        )
        if init_probe == 1:
            h.say(f"  {service} has not run init yet; nothing to wait for")
            return False
        if init_probe == 0:
            raise Die(
                f"{PIRI_CONFIG} is gone from {container} but init's stamp (or the older\n"
                "       snapshot) is still there, so init has completed before and this"
                " Piri may hold a\n"
                "       proof set and owe a proof. The deploy stops rather than restarting"
                " it. Restore\n"
                f"       the config, or if this Piri is being decommissioned, 'docker stop"
                f" {container}' and\n"
                "       re-run: a Piri that is already down has no proof in flight."
            )
        raise Die(
            f"could not look for init's stamp or snapshot in {container}"
            f" (docker exec exited {init_probe}).\n"
            "       Whether this Piri owes a proof is unknown, so the deploy stops rather"
            " than restarting it."
        )
    if config_probe != 0:
        raise Die(
            f"could not look for {PIRI_CONFIG} in {container}"
            f" (docker exec exited {config_probe}).\n"
            "       Whether this Piri owes a proof is unknown, so the deploy stops rather"
            " than restarting it."
        )

    # Only grep's own exit 1 counts as "no proof set". The file is known to
    # exist by now, so a grep that exits 2 found it unreadable, and a docker
    # exec that could not run at all exits 125 or higher. Reading either as an
    # absent proof set would skip the gate on a daemon hiccup — the failure
    # this check exists to close.
    proof_set_probe = _probe(h, container, "grep", "-q", "proof_set", PIRI_CONFIG)
    if proof_set_probe == 0:
        return True
    if proof_set_probe == 1:
        h.say(f"  {service} has no proof set yet; nothing to wait for")
        return False
    raise Die(
        f"could not read {PIRI_CONFIG} in {container} (exit {proof_set_probe}).\n"
        "       Whether this Piri owes a proof is unknown, so the deploy stops rather"
        " than restarting it."
    )
