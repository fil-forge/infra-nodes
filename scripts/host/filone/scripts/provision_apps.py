"""Start Piri and Ingot on a new node for the first time, and check that the node
actually works.

The only script that lets a Piri create a proof set; see
write_new_proof_set_markers in filone/lib.py.

Runs after onboarding. Piri's first `piri init` calls the registrar for
approval and gets a 403 for any DID that is not on the delegator's allow list,
so running this before central has registered the node produces a crash loop
that names nothing useful.

Interactive: it asks for the secrets only the apps read, the ones OpenBao
does not hold yet. Safe to re-run, because a stored secret is kept and not
asked for again.
"""

from __future__ import annotations

import posixpath
import signal
import threading
from collections.abc import Callable, Generator
from contextlib import contextmanager, suppress
from typing import Any

from filone import lib, node, openbao
from filone.node import BAO_CONTAINER, Node
from filone.system import STDOUT, Die, Host, Result

DEPLOY = "deploy-apps.py"
# How often the Piri log is read while the first deploy runs.
LOG_INTERVAL = 2.0
# How long the seal round trip waits for OpenBao to unseal again: 30 tries 2
# seconds apart.
UNSEAL_TRIES = 30
UNSEAL_INTERVAL = 2.0


def substituted(h: Host, value: Callable[[], str]) -> str:
    """A value as `echo "... $(...)"` saw it.

    A die inside $(...) ended only the subshell: its ERROR line went to
    stderr and the echo went on with an empty value.
    """
    try:
        return value()
    except Die as error:
        h.warn(f"ERROR: {error.message}")
        return ""


def piri_needs_init(n: Node, piris: list[str]) -> bool:
    """True on a node where some Piri has never finished `piri init`.

    Mirrors the first two conditions of the entrypoint's skip test, read from
    the host so this needs no container. A re-init triggered by a changed base
    config is not a first setup, and does not stream.
    """
    h = n.h
    for service in piris:
        config = f"{lib.piri_data_dir(n, service)}/piri-config.toml"
        if h.files.is_file(config) and b"proof_set" in _read_or_empty(h, config):
            continue
        return True
    return False


def _read_or_empty(h: Host, path: str) -> bytes:
    try:
        return h.files.read_bytes(path)
    except OSError:
        return b""


def drain_piri_log(n: Node, piris: list[str], since: int) -> None:
    """Print each Piri's log since a time, each line prefixed with its service name.

    Guarded on the container existing: on a first provision the poll starts
    before compose has created it, and `docker logs` on a missing container is
    an error per pass.

    Best-effort past that guard. The deploy runs `up -d --force-recreate
    <piri>`, so the container can go away between the check and the read; the
    next pass reads whatever container is current.
    """
    h = n.h
    for service in piris:
        if lib.container_exists(h, f"filone-{service}") != 0:
            continue
        result = h.run("docker", "logs", "--since", str(since), f"filone-{service}", stderr=STDOUT)
        # sed "s/^/  <service> | /", which keeps a last line with no newline.
        text = result.stdout
        if not text:
            continue
        lines = text.split("\n")
        last = lines.pop()
        prefixed = "".join(f"  {service} | {line}\n" for line in lines)
        if last:
            prefixed += f"  {service} | {last}"
        h.write_out(prefixed)


@contextmanager
def _interrupted_on_term() -> Generator[None]:
    """trap ... INT TERM: TERM raises KeyboardInterrupt, as INT does.

    Left alone where signals cannot be set, off the main thread.
    """

    def interrupt(signum: int, frame: object) -> None:
        raise KeyboardInterrupt

    saved: Any = None
    with suppress(ValueError):
        saved = signal.signal(signal.SIGTERM, interrupt)
    try:
        yield
    finally:
        if saved is not None:
            signal.signal(signal.SIGTERM, saved)


def run_deploy_streaming_piri_log(n: Node, piris: list[str]) -> None:
    """Run the deploy and print the Piri container logs alongside it.

    `docker logs --since` by container name each pass, rather than one
    `docker logs -f`: the deploy runs `up -d --force-recreate <piri>`, which
    replaces the container, and a follower attached to the old container ID
    exits silently at that moment. A fresh call per pass resolves whatever
    container is current.

    The deploy runs on a thread of this process, with stdin from /dev/null,
    because bao_get runs `docker exec -i`. The bash version ran it as a job of
    its own process group and forwarded INT and TERM to that group, since
    Ctrl+C reached only its own. Here the deploy stays in this script's
    process group, so the Ctrl+C of the terminal reaches the deploy and
    everything it started directly, and every child that holds the deploy
    lock goes with it. A TERM sent to this process alone is not forwarded:
    the deploy runs on to its end, and this script waits for it before it
    stops.
    """
    h = n.h
    results: list[Result] = []

    def deploy() -> None:
        results.append(h.run(f"{n.checkout}/scripts/host/{DEPLOY}", stdout="pass", stderr="pass"))

    worker = threading.Thread(target=deploy, name="deploy-apps", daemon=True)
    since = h.now()
    with _interrupted_on_term():
        try:
            worker.start()
            while worker.is_alive():
                # Read the clock before the log, then advance to it. A boundary
                # line printed twice is better than one lost between passes.
                next_since = h.now()
                drain_piri_log(n, piris, since)
                since = next_since
                h.sleep(LOG_INTERVAL)
        except KeyboardInterrupt:
            stop_deploy(h, worker)

    drain_piri_log(n, piris, since)
    worker.join()
    if not results or not results[0].ok:
        raise Die(f"{DEPLOY} failed")


def stop_deploy(h: Host, worker: threading.Thread) -> None:
    """Wait for the interrupted deploy to end, then stop.

    The deploy lock lives on an open file description that every child
    inherited, so this does not return before the deploy has gone.
    """
    h.say("", "  interrupted; stopping the deploy")
    if worker.is_alive():
        worker.join()
    raise Die("interrupted while deploying. Piri may be mid-restart; rerun this script.")


def seal_roundtrip(n: Node) -> bool:
    """Restart OpenBao and wait for it to unseal against central.

    "Unsealed" on its own proves nothing about now: OpenBao unseals at startup
    and stays unsealed even after central becomes unreachable. Restarting it is
    the only check that exercises the transit path, and it is the same path a
    reboot or an image bump will take.

    A failed restart does not end the check: bash ran this with set -e off,
    inside check's `if`, and went on to the wait.
    """
    h = n.h
    h.run("docker", "restart", BAO_CONTAINER, stdout="devnull", stderr="devnull")
    for _ in range(UNSEAL_TRIES):
        if openbao.bao_is_unsealed(n):
            return True
        h.sleep(UNSEAL_INTERVAL)
    return False


def quiet(h: Host, *argv: str) -> Callable[[], bool]:
    """A check that runs a command with its output dropped and passes when it exits 0."""
    return lambda: h.run(*argv, stdout="devnull", stderr="devnull").ok


def check(h: Host, description: str, test: Callable[[], bool]) -> bool:
    if test():
        h.say(f"  ok    {description}")
        return True
    h.say(f"  FAIL  {description}")
    return False


def main(h: Host, argv: list[str], reader: openbao.SecretReader | None = None) -> int:
    """reader reads the secrets the operator types; openbao.read_secret by default.

    Arguments are ignored, as the bash version ignored them.
    """
    read = reader or openbao.read_secret
    n = Node.load(h)

    h.say(f"=== provision apps ({n.name}) ===")

    # Stop before anything is asked for or started if node.env lacks a value
    # the apps need.
    node.require_apps_inputs(n)

    # --- 1. What onboarding was supposed to leave behind ------------------------

    h.say("[1/4] Checking onboarding completed")
    if not openbao.bao_is_unsealed(n):
        raise Die("OpenBao is sealed; run provision-platform.py first")

    piris = lib.piri_services(n)

    for service in piris:
        if not openbao.bao_has(n, service, "did"):
            raise Die(f"no {service} DID in OpenBao; run keygen.py")
    if not openbao.bao_has(n, "ingot", "hilt_proof"):
        raise Die(
            "OpenBao has no hilt-to-ingot delegation, so onboarding has not finished.\n"
            "       onboarding-request.py prints what Forge Central needs; store-hilt-proof.py\n"
            "       installs the delegation they send back."
        )

    for service in piris:
        did = substituted(h, lambda s=service: lib.piri_did(n, s))
        key = substituted(h, lambda s=service: openbao.bao_get(n, s, "did"))
        h.say(f"  {service}: {did} (key: {key})")
    # Ingot has two identities: the did:web it signs as, and the key that
    # document publishes. The delegation's audience is the did:web, so that
    # one leads.
    ingot_key = substituted(h, lambda: openbao.bao_get(n, "ingot", "did"))
    h.say(f"  Ingot: {n.var('INGOT_DID')} (key: {ingot_key})")

    # A Piri's data directory sits one level below its volume's mount point,
    # and no deploy creates it. Here, on a new volume only: one holding
    # anything besides lost+found keeps its data at the root, from before the
    # move into the directory, and a new empty directory there would start
    # Piri without it.
    for service in piris:
        directory = lib.piri_data_dir(n, service)
        volume = posixpath.dirname(directory)
        if h.files.exists(directory) or not h.files.exists(volume):
            continue
        if not node.is_mount_root(h, volume):
            continue
        if [name for name in h.files.listdir(volume) if name != "lost+found"]:
            raise Die(f"{volume} holds data outside {directory}; move it into {directory} first")
        h.files.install_dir(directory, 0o755)
        h.say(f"  created {directory}")

    # --- 2. Operator-supplied secrets -------------------------------------------

    # deploy-apps.py refuses to start the apps without them.
    h.say("[2/4] Operator-supplied secrets")
    openbao.prompt_secret(n, "external", "chain_rpc_token", "chain.love access token", read)
    if node.piri_uses_s3(n):
        openbao.prompt_secret(
            n, "external", "piri_s3_access_key_id", "Piri object storage access key id", read
        )
        openbao.prompt_secret(
            n,
            "external",
            "piri_s3_secret_access_key",
            "Piri object storage secret access key",
            read,
        )
    else:
        h.say("  node.env names no object storage, so no object storage credentials are needed")

    # --- 3. Start ---------------------------------------------------------------

    h.say("[3/4] Starting")
    # The one step provisioning adds to the ordinary deploy path: permission
    # for a Piri with no config to create its proof set. Every other start,
    # from deploy-apps.py, reconcile or a standby after a failover, runs init
    # with --require-existing-proof-set and cannot. A first init that fails
    # keeps its marker, so rerunning this script retries.
    lib.write_new_proof_set_markers(n, *piris)
    if piri_needs_init(n, piris):
        # `piri init` registers the provider and creates the proof set,
        # waiting on both transactions. That wait is minutes long and every
        # sign of it living or being stuck is in Piri's log, which nothing
        # else here would show.
        h.say("  first Piri start; the Piri logs follow, each prefixed with its service name")
        run_deploy_streaming_piri_log(n, piris)
    else:
        result = h.run(f"{n.checkout}/scripts/host/{DEPLOY}", stdout="pass", stderr="pass")
        if not result.ok:
            # Bash's set -e exited with the deploy's status and only its own
            # message; this adds an ERROR line naming it.
            raise Die(f"{DEPLOY} failed (exit {result.status})", result.status)

    # --- 4. Acceptance ----------------------------------------------------------

    h.say("[4/4] Acceptance checks")
    failures = 0

    if not check(h, "OpenBao restarts and unseals against central", lambda: seal_roundtrip(n)):
        failures += 1

    for service in piris:
        if not check(
            h,
            f"{service} answers /readyz",
            quiet(
                h,
                "docker",
                "exec",
                f"filone-{service}",
                "wget",
                "-q",
                "-O",
                "-",
                "http://localhost:3000/readyz",
            ),
        ):
            failures += 1

    if not check(
        h,
        "Ingot answers /health",
        quiet(h, "docker", "exec", "filone-ingot", "curl", "-sf", "http://localhost:9000/health"),
    ):
        failures += 1

    for service in piris:
        url = lib.piri_public_url(n, service)
        if not check(
            h,
            f"Caddy serves {url} with an issued certificate",
            quiet(h, "curl", "-sf", "--max-time", "20", f"{url}/readyz"),
        ):
            failures += 1
        if not check(
            h,
            f"Caddy serves the node status document at {url}",
            quiet(
                h, "curl", "-sf", "--max-time", "20", f"{url}/.well-known/filone-node-status.json"
            ),
        ):
            failures += 1

    ingot_hostname = n.var("INGOT_HOSTNAME")
    if not check(
        h,
        f"Caddy serves {ingot_hostname} with an issued certificate",
        quiet(h, "curl", "-sf", "--max-time", "20", f"https://{ingot_hostname}/health"),
    ):
        failures += 1

    if failures > 0:
        raise Die(
            f"{failures} acceptance check(s) failed. The node is running but not finished;\n"
            "       docs/RUNBOOK.md has what each check means when it fails."
        )

    # Bootstrap installs the units too, but a node bootstrapped from a revision
    # that did not have them yet, or one whose checkout has moved since,
    # reaches this point with nothing in /etc/systemd/system for the operator
    # to enable. Only the reconcile timer would install them, and it cannot
    # run until it exists.
    h.say("", "Installing the systemd units")
    node.sync_systemd_units(h, n.checkout)

    h.say(
        "",
        "=== node provisioned ===",
        "Last step, the timers:",
        "  systemctl enable --now filone-reconcile.timer",
        "  systemctl enable --now filone-seal-token-renew.timer",
    )
    # The same test as the unit's ConditionPathExists: a node with a ZFS pool.
    if h.files.is_dir("/proc/spl/kstat/zfs"):
        h.say("  systemctl enable --now filone-pool-health.timer")
    return 0
