"""Bring the platform project to what the checkout says it should be.

Runs on the node, as root, from the reconcile timer or by hand. Idempotent: a
run that changes nothing pulls, finds every rendered file identical and every
container already correct, stamps success and leaves Piri and Ingot alone.

A run that does have something to apply goes through Piri's proving gate first
and stops both apps while it works. Postgres and Caddy are underneath them, so
recreating either one under a running Piri is the same missed proof an apps
deploy is careful to avoid.

It does not initialise OpenBao and does not create any secret. Everything it
renders has to be in OpenBao already, which is provision-platform.py's job.
"""

from __future__ import annotations

from dataclasses import dataclass

from filone import lib, node, openbao, walg
from filone.node import Node
from filone.system import PASS, Die, Host

# The node.env values a node that ships its own telemetry must have set, each
# with the placeholder it was committed with, in the order they are checked.
TELEMETRY_PLACEHOLDERS = (
    ("GRAFANA_LOGS_URL", "PLACEHOLDER"),
    ("GRAFANA_METRICS_URL", "PLACEHOLDER"),
    ("GRAFANA_TRACES_URL", "PLACEHOLDER"),
    ("GRAFANA_LOGS_USER", "000000"),
    ("GRAFANA_METRICS_USER", "000000"),
    ("GRAFANA_TRACES_USER", "000000"),
)

SEALED = (
    "OpenBao is sealed. Either the seal token is revoked or expired, or the transit key\n"
    "       named in platform/config/openbao/bao.hcl does not exist on the central\n"
    "       OpenBao yet. 'docker logs filone-openbao' says which."
)
ALLOY_REFUSED = "Alloy refused its new config and keeps running the old one; its answer is above"
RESTORING = "platform deploy failed; bringing Piri and Ingot back up"

# How long the health waits give the platform, and the apps it restarted.
PLATFORM_HEALTH_TIMEOUT = 300
APPS_HEALTH_TIMEOUT = 420


class _Exit(Exception):
    """End the run with a command's status and no message, as `set -e` did.

    For a compose or gate command whose failure stopped the bash script with
    only the command's own output.
    """

    def __init__(self, status: int) -> None:
        super().__init__(status)
        self.status = status


@dataclass
class _Run:
    # Set while Piri and Ingot are down because this run stopped them: any
    # failure then brings them back rather than waiting for the next reconcile
    # pass to notice. Cleared before the restart, so a failure inside it
    # cannot loop.
    apps_stopped: bool = False


def main(h: Host, argv: list[str]) -> int:
    n = Node.load(h)

    # Reconcile resets the checkout under whatever is running, so a
    # hand-started deploy waits for it rather than reading half of one
    # revision and half of the next. A deploy reconcile started itself
    # already holds this.
    node.take_deploy_lock(n)

    run = _Run()
    try:
        deploy(n, run)
    except _Exit as stop:
        return _restore_apps(n, run, stop.status)
    except Die as error:
        if not run.apps_stopped:
            raise
        # bash's die printed its message and then the EXIT trap ran, so the
        # message comes before the restart's.
        h.warn(f"ERROR: {error.message}")
        return _restore_apps(n, run, error.status)
    except BaseException:
        _restore_apps(n, run, 1)
        raise
    return 0


def _restore_apps(n: Node, run: _Run, status: int) -> int:
    """The bash EXIT trap: bring Piri and Ingot back up after a failure that left them down.

    Returns the status the run exits with: the failure's, or 1 when starting
    the apps itself fails, as a die inside the trap made it.
    """
    if status == 0 or not run.apps_stopped:
        return status
    run.apps_stopped = False
    n.h.warn(RESTORING)
    try:
        lib.start_apps(n)
    except Die as error:
        n.h.warn(f"ERROR: {error.message}")
        return error.status
    return status


def _compose(n: Node, *args: str) -> None:
    """compose_platform with its output passed through, stopping the run if it fails."""
    result = lib.compose_platform(n, *args, stdout=PASS, stderr=PASS)
    if not result.ok:
        raise _Exit(result.status)


def deploy(n: Node, run: _Run) -> None:
    h = n.h
    h.say(f"=== deploy platform ({n.name}) ===")

    # Before anything is started or stopped. On staging until its move to
    # PostgreSQL 18 is done, and nowhere else; filone.lib says why.
    lib.require_reset_for_postgres_18(n)

    if node.node_ships_telemetry(n):
        for name, placeholder in TELEMETRY_PLACEHOLDERS:
            node.require_configured(n, name, placeholder)

    lib.create_volume_dirs(n, f"{n.node_dir}/platform")

    h.say("[1/7] Reading secrets")
    openbao.write_openbao_env(n)

    # Start OpenBao first and on its own. Everything below reads from it, and a
    # naive `up -d` would start Postgres with an unrendered password.
    #
    # --no-recreate: this only has to make sure OpenBao is running. A new
    # image, a rotated seal token or an edited bao.hcl is applied further down,
    # inside the gate, like every other platform change. Without the flag a new
    # image would recreate the root of trust here, under a running Ingot, and
    # then once more in the gated pass because the recorded hash still differs.
    _compose(n, "up", "-d", "--no-recreate", "openbao")

    if not openbao.bao_is_unsealed(n):
        # Give the transit handshake a moment on a cold start before calling it.
        h.sleep(10)
    if not openbao.bao_is_unsealed(n):
        raise Die(SEALED)

    # Also renewed on every reconcile pass, so this one is for the operator
    # running this script by hand on a node that has been quiet.
    openbao.renew_bao_token(n)
    openbao.renew_ingot_regionkey_token(n)

    for variable, field in (
        ("POSTGRES_ADMIN_PASSWORD", "admin_password"),
        ("PIRI_POSTGRES_PASSWORD", "piri_password"),
        ("INGOT_POSTGRES_PASSWORD", "ingot_password"),
    ):
        h.env[variable] = openbao.bao_get(n, "postgres", field)

    # Only where Alloy runs in this project. A node whose host ships its
    # telemetry has no such secret and no template asking for one.
    if node.node_ships_telemetry(n):
        h.env["GRAFANA_PUSH_TOKEN"] = openbao.bao_get(n, "external", "grafana_push_token")

    h.say("[2/7] Rendering secrets")
    # Its changed/unchanged answer is not needed here. Everything in
    # platform.env reaches a container through that service's environment, so
    # a re-rendered value shows up in the per-service hashes below.
    lib.render_template(
        h, f"{n.node_dir}/platform/templates/platform.env.tpl", f"{n.secrets_dir}/platform.env"
    )

    # The WAL archive's config and the WAL-G version archive_command runs,
    # rendered before anything below restarts Postgres, so that a Postgres
    # started with archiving on finds them. Only on a node that archives, and
    # never stops the deploy: without them Postgres runs and archiving fails,
    # which alerts.
    walg.refresh_walg_config(n)

    h.say("[3/7] Pulling images")
    # Before the gate, not after. Pulling can take minutes, and doing it inside
    # the safe window would spend the window on a download.
    _compose(n, "pull", "--quiet")

    h.say("[4/7] Deciding what changed")
    # Per service, as deploy-apps does, so that an edit to the Caddyfile
    # recreates Caddy and leaves OpenBao and Postgres running. One hash for the
    # whole project would have to recreate the whole project to be sure the
    # edit applied.
    changed: list[str] = []
    service_hash: dict[str, str] = {}
    # A failed `config --services` in bash's `for ... in $(...)` did not stop
    # the script: its stderr passed through and the loop ran over what it
    # printed, which is nothing.
    listed = lib.compose_platform(n, "config", "--services", stderr=PASS)
    for service in listed.stdout.split():
        service_changed = lib.image_differs(n, lib.compose_platform, service)
        service_hash[service] = lib.compose_config_hash(n, lib.compose_platform, service)
        if lib.config_changed(n, f"platform-{service}", service_hash[service]):
            service_changed = True
        if service_changed:
            changed.append(service)

    if changed:
        h.say(f"  changed: {' '.join(changed)}")
    else:
        h.say("  nothing changed")

    # A change to the Caddyfile alone, such as the site block for a new Piri, is
    # reloaded into the running Caddy: no restart, so no gate and no stopped
    # apps. Any other Caddy change still recreates it below, behind the gate.
    if "caddy" in changed and lib.caddy_only_caddyfile_changed(n):
        h.say("  caddy: only the Caddyfile changed; reloading it in place")
        lib.reload_caddy(n)
        changed = [s for s in changed if s != "caddy"]

    # The same for a change to Alloy's config file alone, such as a new relabel
    # rule. A config Alloy refuses fails this deploy rather than falling back
    # to the recreate: a recreate would stop the apps only to start an Alloy
    # that refuses the same file and restarts in a loop with no telemetry at
    # all, while the refused reload leaves the old config running and shipping.
    # The rest of the platform still deploys; the failure is reported after it,
    # with Alloy's hash left unrecorded so the next pass tries the reload again.
    alloy_reload_failed = False
    if "alloy" in changed and lib.alloy_only_config_changed(n):
        h.say("  alloy: only its config file changed; reloading it in place")
        if not lib.reload_alloy(n):
            alloy_reload_failed = True
            service_hash.pop("alloy", None)
        changed = [s for s in changed if s != "alloy"]

    # --- Applying ------------------------------------------------------------
    # Anything below that fails leaves Piri and Ingot down, so main brings them
    # back rather than waiting for the next reconcile pass to notice.

    h.say("[5/7] Applying")
    if changed:
        h.say("  waiting for a safe restart window")
        # Every Piri at once: stop_apps takes all of them down together, so all
        # of them have to be clear of a challenge window in the same moment.
        piris = [c.replace("filone-", "") for c in lib.piri_containers(h)]
        if piris:
            gate = h.run(f"{n.checkout}/scripts/host/pdp-gate.py", *piris, stdout=PASS, stderr=PASS)
            if not gate.ok:
                raise _Exit(gate.status)
        if lib.stop_apps(n):
            run.apps_stopped = True
        # --force-recreate because most of what changes here is the *content*
        # of a bind-mounted file: the Caddyfile, the Alloy config, bao.hcl.
        # Compose decides recreation from the service definition, which those
        # leave untouched, so a plain `up -d` would report success and leave
        # the old process serving the old file. Only the listed services are
        # forced; a dependency such as Postgres under postgres-init is
        # recreated only if its own definition differs. OpenBao is in the list
        # like any other service: the early start above never recreates it, so
        # this is where its changes land. Never run this without service names:
        # that recreates everything.
        _compose(n, "up", "-d", "--force-recreate", *changed)
    # Create a service added to compose.yml and remove one deleted from it,
    # without recreating anything else: whether a service restarts was decided,
    # and gated, further up. --no-recreate is the guarantee that goes with
    # skipping the gate: having decided nothing changed, this must not recreate
    # Postgres out from under a Piri that is mid-proof on the strength of
    # something the checks above missed. Removing a deleted service is not
    # gated. The only platform service one would delete under running apps is
    # Alloy, which they do not depend on.
    _compose(n, "up", "-d", "--no-recreate", "--remove-orphans")

    h.say("[6/7] Health")
    lib.wait_healthy(n, lib.compose_platform, PLATFORM_HEALTH_TIMEOUT)

    h.say("[7/7] Piri and Ingot")
    if run.apps_stopped:
        lib.start_apps(n)
        run.apps_stopped = False
        # What they should be running is deploy-apps's business. This only has
        # to know that the two it took down came back on the platform it
        # rebuilt. Bucket Intelligence is left out: an unhealthy engine must
        # not fail this deploy, which would leave the platform unrecorded and
        # take the gate again on every pass. Only the ones it stopped and
        # started again: a Piri that was already down stays down, and must not
        # fail this deploy.
        lib.wait_healthy(
            n,
            lib.compose_apps,
            APPS_HEALTH_TIMEOUT,
            [c.replace("filone-", "") for c in n.stopped_apps],
        )
    else:
        h.say("  left running")

    # Only now, with the apps back up. Recording the hashes any earlier would
    # make a run that left them down look like an up-to-date one on the next
    # pass, and the next pass would then skip the gate, skip the restart and
    # print "left running" over two stopped containers.
    for service, value in service_hash.items():
        lib.config_hash_record(n, f"platform-{service}", value)
    # What caddy_only_caddyfile_changed compares the next run's definition
    # against.
    if service_hash.get("caddy"):
        lib.config_hash_record(
            n,
            "platform-caddy-definition",
            lib.compose_config_hash(n, lib.compose_platform, "caddy", "definition"),
        )
    # And what alloy_only_config_changed compares against.
    if service_hash.get("alloy"):
        lib.config_hash_record(
            n,
            "platform-alloy-definition",
            lib.compose_config_hash(n, lib.compose_platform, "alloy", "definition"),
        )
    # The project-wide record the per-service ones replaced.
    h.files.remove(f"{n.state_dir}/platform.sha256")

    # After everything else has deployed and recorded, so a config Alloy
    # refuses holds back no other platform change. No success stamp: the
    # platform and reconcile stamps go stale, which is what pages for it.
    if alloy_reload_failed:
        raise Die(ALLOY_REFUSED)

    lib.stamp_deploy_success(n, "platform")
    openbao.request_openbao_snapshot(n)
    # WAL-G's config again, now that Postgres is up: a cluster this deploy
    # initialised, as in a reset, has a system identifier the render before the
    # restart could not know, and archives nothing until it has a config of its
    # own. Here rather than before the apps start, to keep its OpenBao reads out
    # of the time they are stopped; a deploy that fails first leaves it to the
    # next reconcile pass.
    walg.refresh_walg_config(n)
    walg.sync_postgres_backups(n)
    h.say("=== platform deploy complete ===")
