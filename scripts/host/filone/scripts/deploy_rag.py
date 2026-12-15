"""Bring Bucket Intelligence (rag-embed, the embedding model, and rag-engine,
which calls it) to what the checkout says, on a node whose apps compose.yml
defines it. It touches those two containers and nothing else: it never starts,
stops or recreates a Piri or Ingot, so a Piri stopped by hand stays stopped.

deploy-apps.py runs it last, after the Piris and Ingot are deployed and their
hashes recorded. reconcile.py runs it on its own while the retry marker is
present and no commit has touched the apps project. Neither caller fails when
this does: it logs a warning, exits non-zero and leaves the marker, and the
next reconcile pass runs it again.

Neither service is on the storage path, so nothing here waits for a proving
window.
"""

from __future__ import annotations

from filone import lib, node, openbao
from filone.node import Node
from filone.system import PASS, Die, Host, Result


def _must(result: Result, what: str) -> None:
    """Stop where bash's set -e stopped the script, on a command that failed unguarded.

    Bash exited with the command's status and only the command's own message;
    this adds an ERROR line naming the command.
    """
    if not result.ok:
        raise Die(f"{what} failed (exit {result.status})", result.status)


def _warn_not_deployed(h: Host) -> None:
    h.warn(
        "WARNING: Bucket Intelligence (rag-embed, rag-engine) is not deployed and healthy.",
        "         Piri and Ingot are not affected; the next reconcile pass retries it.",
    )


def main(h: Host, argv: list[str]) -> int:
    n = node.load(h)
    node.take_deploy_lock(n)

    # reconcile.py reads this as a reason to run this script on its next pass.
    rag_retry = f"{n.state_dir}/rag-retry"

    # Read without interpolation, as piri_services does, so a node without the
    # engine never asks OpenBao for its secrets.
    listed = h.run(
        "docker",
        "compose",
        "--project-directory",
        h.files.path(f"{n.node_dir}/apps"),
        "-p",
        "filone-apps",
        "config",
        "--no-interpolate",
        "--services",
        stderr=PASS,
    )
    if not listed.ok:
        raise Die(f"could not read the services in nodes/{n.name}/apps/compose.yml")
    if "rag-engine" not in listed.out.split("\n"):
        h.files.remove(rag_retry)
        return 0

    h.say(f"=== deploy Bucket Intelligence ({n.name}) ===")

    # Written first and removed only once both services pass their health waits,
    # so any failure on the way, a Die included, leaves it for the next pass.
    # Bash printed the warning from an EXIT trap, after die's ERROR line, so the
    # ERROR line is printed here rather than by the entry point, to keep that
    # order.
    h.files.touch(rag_retry)
    try:
        _deploy(n)
    except Die as error:
        h.warn(f"ERROR: {error.message}")
        _warn_not_deployed(h)
        return error.status
    except BaseException:
        _warn_not_deployed(h)
        raise
    h.files.remove(rag_retry)
    h.say("=== Bucket Intelligence deploy complete ===")
    return 0


def _deploy(n: Node) -> None:
    h = n.h
    if not openbao.bao_is_unsealed(n):
        raise Die("OpenBao is sealed; run deploy-platform.py first")

    # compose_apps reads apps.env, which deploy-apps.py renders into the tmpfs. A
    # reboot empties it, and the first reconcile pass after boot runs the apps
    # deploy that renders it again.
    if not h.files.is_file(f"{n.secrets_dir}/apps.env"):
        raise Die(f"{n.secrets_dir}/apps.env is missing; run deploy-apps.py")

    # --- 1. Render ------------------------------------------------------------

    h.say("[1/3] Rendering the engine's secrets")
    # The engine's bearer token and answer-model key, in an env file of their own
    # rather than apps.env, so a change to them restarts the engine and nothing
    # else. A missing secret ends the run instead of rendering an empty one.
    # Exported for the render alone, then unset.
    try:
        h.env["RAG_ENGINE_TOKEN"] = openbao.bao_get(n, "rag-engine", "engine_token")
        h.env["RAG_ANTHROPIC_API_KEY"] = openbao.bao_get(n, "rag-engine", "anthropic_api_key")
        rendered = lib.render_template(
            h,
            f"{n.node_dir}/apps/templates/rag-engine.env.tpl",
            f"{n.secrets_dir}/rag-engine.env",
        )
    finally:
        h.env.pop("RAG_ENGINE_TOKEN", None)
        h.env.pop("RAG_ANTHROPIC_API_KEY", None)
    # Rendering compares by content, so a run that dies after this would see no
    # change on the next pass. Forgetting the recorded hash keeps the engine
    # marked changed until a run records it healthy.
    lib.forget_hash_on_change(n, "apps-rag-engine", rendered)

    # --- 2. Pull --------------------------------------------------------------

    h.say("[2/3] Pulling images")
    _must(
        lib.compose_apps(n, "pull", "--quiet", "rag-embed", "rag-engine", stdout=PASS, stderr=PASS),
        "docker compose pull",
    )

    # --- 3. Deploy ------------------------------------------------------------

    # Same change detection as Ingot: --no-recreate alone would never apply a new
    # digest or a re-rendered env file to a running container. Each service's
    # hash is recorded once it is healthy, so a broken engine does not recreate a
    # healthy rag-embed on every retry.
    h.say("[3/3] rag-embed, then rag-engine")

    # An engine started before the embedding model is loaded fails its first
    # sync, so the engine is neither started nor recreated until rag-embed is
    # healthy.
    _deploy_service(n, "rag-embed", 300)
    _deploy_service(n, "rag-engine", 180)


def _deploy_service(n: Node, service: str, timeout: int) -> None:
    changed = lib.image_differs(n, lib.compose_apps, service)
    config_hash = lib.compose_config_hash(n, lib.compose_apps, service)
    changed |= lib.config_changed(n, f"apps-{service}", config_hash)
    if changed:
        _up(n, "--force-recreate", service)
    else:
        start_unchanged(n, service)
    lib.wait_healthy(n, lib.compose_apps, timeout, [service])
    lib.config_hash_record(n, f"apps-{service}", config_hash)


def _up(n: Node, flag: str, service: str) -> None:
    _must(
        lib.compose_apps(n, "up", "-d", flag, "--no-deps", service, stdout=PASS, stderr=PASS),
        f"docker compose up {service}",
    )


def start_unchanged(n: Node, service: str) -> None:
    """Start a service whose image and definition match what was recorded.

    One that went unhealthy after it was recorded is recreated: --no-recreate
    would leave it as it is, the restart policy acts only when a container
    exits, and every retry would wait on the same broken container.
    """
    h = n.h
    listed = lib.compose_apps(n, "ps", "-aq", service, stderr=PASS)
    if not listed.ok:
        raise Die(f"could not list {service}'s container")
    container = listed.out
    state = ""
    if container:
        inspected = h.run(
            "docker",
            "inspect",
            "--type",
            "container",
            "-f",
            "{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}",
            container,
            stderr=PASS,
        )
        if not inspected.ok:
            raise Die(f"could not inspect {service}'s container")
        state = inspected.out
    if state.endswith(" unhealthy"):
        h.say(
            f"  {service}: nothing changed, but it is {state.removesuffix(' unhealthy')}"
            " and unhealthy; recreating it"
        )
        _up(n, "--force-recreate", service)
    else:
        h.say(f"  {service}: nothing changed")
        _up(n, "--no-recreate", service)
