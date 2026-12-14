"""Bring the Piris and Ingot to what the checkout says they should be, then hand
Bucket Intelligence to deploy-rag.py and the import service to
deploy-import.py on a node that runs them.

Runs on the node, as root, from the reconcile timer or by hand. Nothing here
restarts a Piri without first waiting for its proving window, because a
restart in the wrong minute is a missed proof. The Piris restart one at a
time, each behind its own gate, so the others keep serving meanwhile. A Piri
removed from compose.yml is stopped behind its gate too. A platform deploy that
has something to apply waits on the same gate and stops Ingot and every Piri
while it works.

A Piri that does not come up healthy keeps only itself down: the other Piris
and Ingot are still started, and the deploy fails at the end without recording
that Piri, so the next pass tries it again.

Idempotent. A run that changes nothing renders identical files, finds the
running images already correct, restarts nothing and never touches the gate.
"""

from __future__ import annotations

import json

from filone import lib, node, openbao
from filone.node import Node
from filone.system import PASS, Die, Host, Result

ZERO_ADDRESS = "0x0000000000000000000000000000000000000000"

# Values a new node's node.env may still hold at a placeholder. Each reaches
# Piri's config or its on-chain registration, where a wrong one fails far from
# here. Every committed node carries real values, which pass.
REQUIRED_CONFIGURED = (
    ("PDP_VERIFIER_ADDRESS", ZERO_ADDRESS),
    ("FWSS_VIEW_ADDRESS", ZERO_ADDRESS),
    ("LOTUS_RPC_URL", "PLACEHOLDER"),
    ("OPERATOR_EMAIL", "PLACEHOLDER"),
)

# How long each health wait gives a service, in seconds.
HEALTH_TIMEOUT = 420


def _set(n: Node, name: str) -> str:
    """$NAME under set -u: its value, or the error bash stopped with when it is unset."""
    value = n.get(name)
    if value is None:
        raise Die(f"{name}: unbound variable")
    return value


def _must(result: Result, what: str) -> None:
    """Stop where bash's set -e stopped the script, on a command that failed unguarded.

    Bash exited with the command's status and only the command's own message;
    this adds an ERROR line naming the command.
    """
    if not result.ok:
        raise Die(f"{what} failed (exit {result.status})", result.status)


def _script(n: Node, name: str) -> str:
    return f"{n.checkout}/scripts/host/{name}"


def _up_and_healthy(n: Node, service: str, *flags: str) -> bool:
    """compose up -d <flags> <service> || ! (wait_healthy compose_apps 420 <service>)

    wait_healthy dies on a failure. In bash it ran in a subshell, so its die
    printed its ERROR line and ended only the subshell; here it is caught and
    printed the same way, and the rollout goes on.
    """
    if not lib.compose_apps(n, "up", "-d", *flags, service, stdout=PASS, stderr=PASS).ok:
        return False
    try:
        lib.wait_healthy(n, lib.compose_apps, HEALTH_TIMEOUT, [service])
    except Die as error:
        n.h.warn(f"ERROR: {error.message}")
        return False
    return True


def _unpinned(n: Node, services: list[str]) -> list[str]:
    """The lines naming each of services whose image is not pinned by digest."""
    result = lib.compose_apps(n, "config", "--format", "json", stderr=PASS)
    _must(result, "docker compose config")
    try:
        defined = json.loads(result.stdout)["services"]
        lines = []
        for name in services:
            image = defined[name].get("image", "")
            if "@sha256:" not in image:
                lines.append("       " + name + ": " + (image or "(no image)"))
    except (ValueError, KeyError, TypeError, AttributeError):
        # The bash version's python3 died with a traceback here.
        raise Die("could not read the image of each service from the apps' compose.yml") from None
    return lines


def main(h: Host, argv: list[str]) -> int:
    n = node.load(h)

    # Reconcile resets the checkout under whatever is running, so a hand-started
    # deploy waits for it rather than reading half of one revision and half of the
    # next. A deploy reconcile started itself already holds this.
    node.take_deploy_lock(n)

    h.say(f"=== deploy apps ({n.name}) ===")

    if not openbao.bao_is_unsealed(n):
        raise Die("OpenBao is sealed; run deploy-platform.py first")

    if _set(n, "PAYER_ADDRESS") == ZERO_ADDRESS:
        raise Die(
            f"PAYER_ADDRESS in nodes/{n.name}/node.env is still the placeholder.\n"
            f"       Read the real address from central's {_set(n, 'STAGE')} stage"
            " (docs/RUNBOOK.md says how) and commit it."
        )

    node.require_apps_inputs(n)
    for name, placeholder in REQUIRED_CONFIGURED:
        node.require_configured(n, name, placeholder)
    lib.require_apps_secrets(n)

    piri_services = lib.piri_services(n)
    # A Piri whose volume is not mounted is left out of this deploy, and the rest
    # go ahead. Docker would refuse to start it anyway; the run fails at the end,
    # so the next reconcile pass tries again.
    piris: list[str] = []
    unmounted_piris: list[str] = []
    for service in piri_services:
        if node.is_mounted(h, lib.piri_data_dir(n, service)):
            piris.append(service)
        else:
            h.warn(f"WARNING: {service}'s volume is not mounted; leaving it stopped")
            unmounted_piris.append(service)
    piri_changed = dict.fromkeys(piris, False)
    # A change every Piri sees: the base config and the env file they share.
    piris_changed = False
    ingot_changed = False

    # Every service but Bucket Intelligence's two and the import service, which
    # deploy-rag.py and deploy-import.py deploy once these are deployed and
    # recorded, so nothing about them can fail this deploy.
    core_services = [s for s in lib.apps_core_services(n) if s not in unmounted_piris]

    # rag-embed's too, though deploy-rag.py starts it: it runs after this script.
    lib.create_volume_dirs(n, f"{n.node_dir}/apps")

    # --- 1. Render ------------------------------------------------------------

    h.say("[1/5] Rendering configuration and keys")

    # bao_get stops the run on a missing or empty secret, so a valid key is
    # never overwritten with nothing. (In bash every read needed its own
    # assignment for that: a die inside the command substitution of a
    # `mark ... write_secret_file "$(bao_get ...)"` only killed that subshell.)
    #
    # The trailing newline on the PEM is deliberate: OpenBao returns the value
    # without one and a PEM whose END line runs into EOF is not reliably
    # decodable.
    secrets = n.secrets_dir
    for service in piris:
        identity_pem = openbao.bao_get(n, service, "identity_pem")
        changed = lib.write_secret_file(h, f"{secrets}/{service}.pem", f"{identity_pem}\n")

        owner_wallet_key = openbao.bao_get(n, service, "owner_wallet_key")
        owner_wallet_hex = lib.piri_wallet_hex(owner_wallet_key)
        changed |= lib.write_secret_file(
            h, f"{secrets}/{service}-owner-wallet.hex", owner_wallet_hex
        )
        piri_changed[service] = changed

    # Piri's base config carries addresses and URLs from node.env, and on a node
    # whose Piris use object storage its credentials too. Every Piri on the node
    # reads the same one. Exported, as bash exported them, for the render.
    if node.piri_uses_s3(n):
        h.env["PIRI_S3_ACCESS_KEY_ID"] = openbao.bao_get(n, "external", "piri_s3_access_key_id")
        h.env["PIRI_S3_SECRET_ACCESS_KEY"] = openbao.bao_get(
            n, "external", "piri_s3_secret_access_key"
        )
    piris_changed |= lib.render_template(
        h,
        f"{n.node_dir}/apps/config/piri/piri-base-config.toml.tpl",
        f"{secrets}/piri-base-config.toml",
    )

    h.env["PIRI_POSTGRES_PASSWORD"] = openbao.bao_get(n, "postgres", "piri_password")
    h.env["CHAIN_RPC_TOKEN"] = openbao.bao_get(n, "external", "chain_rpc_token")
    piris_changed |= lib.render_template(
        h, f"{n.node_dir}/apps/templates/apps.env.tpl", f"{secrets}/apps.env"
    )

    # Ingot's identity, its config (which embeds the DSN and the region-key token)
    # and hilt's delegation to it.
    ingot_identity_pem = openbao.bao_get(n, "ingot", "identity_pem")
    ingot_changed |= lib.write_secret_file(h, f"{secrets}/ingot.pem", f"{ingot_identity_pem}\n")

    ingot_postgres_password = openbao.bao_get(n, "postgres", "ingot_password")
    # The token Ingot wraps object keys with, minted by provision-regionkey.py.
    # bao_get stops the run when it is absent, which is the right answer: Ingot
    # rendered without it starts, answers /health and fails on the first object
    # write.
    ingot_regionkey_token = openbao.bao_get(n, "ingot", "regionkey_token")
    h.env["INGOT_POSTGRES_PASSWORD"] = ingot_postgres_password
    h.env["INGOT_REGIONKEY_TOKEN"] = ingot_regionkey_token
    h.env["FILONE_REGIONKEY_NAME"] = n.regionkey_name
    ingot_changed |= lib.render_template(
        h, f"{n.node_dir}/apps/config/ingot/config.yaml.tpl", f"{secrets}/ingot-config.yaml"
    )

    # Issued by hilt during onboarding, because it names an Ingot DID that does
    # not exist until this node is provisioned.
    if not openbao.bao_has(n, "ingot", "hilt_proof"):
        raise Die(
            "OpenBao has no hilt-to-ingot delegation. Run store-hilt-proof.py with the\n"
            "       delegation central returned; without it every S3 request Ingot makes to\n"
            "       hilt is refused."
        )
    ingot_hilt_proof = openbao.bao_get(n, "ingot", "hilt_proof")
    ingot_changed |= lib.write_secret_file(
        h, f"{secrets}/hilt-ingot-proof.txt", f"{ingot_hilt_proof}\n"
    )

    # --- 2. Pull --------------------------------------------------------------

    h.say("[2/5] Pulling images")
    # Only the images the host does not have yet. Each one is pinned by digest, so
    # an image present under that reference is exactly the one wanted, and a pull
    # could only confirm it. The Piris and Ingot then come back after a reboot
    # without the registry. A pin bump changes the digest, and the new image is
    # pulled as before.
    #
    # A moving tag would break that: present would no longer mean current. Refuse
    # one rather than run a stale image.
    unpinned = _unpinned(n, core_services)
    if unpinned:
        raise Die(
            "these images are not pinned by digest:\n"
            + "\n".join(unpinned)
            + "\n       Pin each one as name:tag@sha256:<digest> in"
            f" nodes/{n.name}/apps/versions.env."
        )

    # Before the gate, not after. Pulling can take minutes, and doing it inside
    # the safe window would spend the window on a download. --policy needs
    # Compose 2.40 or later, the oldest version verified to have it.
    _must(
        lib.compose_apps(
            n, "pull", "--quiet", "--policy", "missing", *core_services, stdout=PASS, stderr=PASS
        ),
        "docker compose pull",
    )

    ingot_changed |= lib.image_differs(n, lib.compose_apps, "ingot")

    # And the definition itself: an edit to node.env changes a service's
    # environment or its command without changing any rendered file, and compose
    # would recreate the container for it. That has to go through the gate like
    # everything else, so it is detected here rather than discovered by `up -d`.
    piri_config_hash: dict[str, str] = {}
    for service in piris:
        changed = piri_changed[service] or piris_changed
        changed |= lib.image_differs(n, lib.compose_apps, service)
        piri_config_hash[service] = lib.compose_config_hash(n, lib.compose_apps, service)
        changed |= lib.config_changed(n, f"apps-{service}", piri_config_hash[service])
        piri_changed[service] = changed
    ingot_config_hash = lib.compose_config_hash(n, lib.compose_apps, "ingot")
    ingot_changed |= lib.config_changed(n, "apps-ingot", ingot_config_hash)

    # --- 3. Piri --------------------------------------------------------------

    h.say("[3/5] Piri")
    # Every app's database, before any app starts. A new Piri gets its own here.
    # ensure_app_database reads the password from the environment, as bash's
    # read the shell variable, and it is gone again once they are done.
    h.env["POSTGRES_ADMIN_PASSWORD"] = openbao.bao_get(n, "postgres", "admin_password")
    try:
        for service in [*piris, "ingot"]:
            lib.ensure_app_database(n, service)
    finally:
        h.env.pop("POSTGRES_ADMIN_PASSWORD", None)

    # A Piri gone from compose.yml first, behind its own gate. The
    # --remove-orphans below would otherwise remove it in whatever minute it
    # reaches it. Stopped here rather than left to that call, so the gate's
    # answer is still true when the container goes down, and before any new Piri
    # starts: a node that renames `piri` to `piri-0` hands the new service the
    # old one's identity, and the two must not run at once.
    for container in lib.piri_containers(h):
        service = container.removeprefix("filone-")
        if service in piri_services:
            continue
        if not lib.container_running(h, container):
            continue
        h.say(f"  {service}: gone from compose.yml; waiting for a safe window to stop it")
        gate = h.run(_script(n, "pdp-gate.py"), service, stdout=PASS, stderr=PASS)
        if not gate.ok:
            # set -e: the deploy ends here, with the gate's status and message.
            return gate.status
        if not h.run("docker", "stop", container, stdout="devnull", stderr=PASS).ok:
            raise Die(f"could not stop {container}")

    # A Piri that does not come up keeps only itself down. One can be broken
    # until someone steps in, by a bad config or a wallet out of funds, and the
    # other Piris and Ingot are still started. It is reported at the end, where
    # the deploy fails without recording it, so the next pass tries it again.
    failed_piris: list[str] = []
    # The first Piri recreated for a change that then failed its health check, or
    # whose proving gate never opened. The rest of the rollout leaves every
    # running Piri as it is, so a bad image takes out one Piri instead of all of
    # them, and a second gate that never opens cannot add its 45 minutes to the
    # first and push the reconcile pass past its systemd timeout. A Piri that is
    # not running is still started: there is nothing serving there to lose, and
    # no gate to wait on.
    halted_by = ""
    for service in piris:
        if piri_changed[service]:
            if halted_by and lib.container_running(h, f"filone-{service}"):
                h.warn(
                    f"WARNING: {service}: something changed; left running as it is"
                    f" because the rollout halted at {halted_by}"
                )
                failed_piris.append(service)
                continue
            h.say(f"  {service}: something changed; waiting for a safe restart window")
            if not h.run(_script(n, "pdp-gate.py"), service, stdout=PASS, stderr=PASS).ok:
                h.warn(f"WARNING: {service}: no safe restart window; left running as it is")
                failed_piris.append(service)
                halted_by = service
                continue
            # --force-recreate because most of what changes here is the *content*
            # of a bind-mounted file — a re-rendered config, a rotated password, a
            # new proof. Compose decides recreation from the service definition,
            # which those leave untouched, so a plain `up -d` would report success
            # and leave the old process running with the old secret.
            #
            # --no-deps because --force-recreate reaches the services this one
            # depends on, and each Piri depends on the one before it: recreating
            # piri-2 would recreate piri-0 and piri-1 too, past their own gates.
            # It also drops the wait compose.yml asks for, a Piri starting only
            # once the one before it is healthy, so the loop keeps the order
            # instead. A Piri with no container yet counts as changed and starts
            # here, after every Piri before it has been started and every
            # recreated one has passed its health check.
            #
            # Healthy before the next one goes down, so a bad image stops the
            # rollout at the first Piri instead of taking all of them out.
            if not _up_and_healthy(n, service, "--force-recreate", "--no-deps"):
                h.warn(
                    f"WARNING: {service} did not come up healthy; recreating no other running Piri"
                )
                failed_piris.append(service)
                halted_by = service
        else:
            h.say(f"  {service}: nothing changed")
            # An existing Piri with nothing to apply. --no-recreate leaves it
            # running, or starts it again if it was stopped. --no-deps so a Piri
            # before it whose volume is missing, or that is broken, is not started
            # as its dependency, and the health wait keeps the one-at-a-time order
            # compose.yml's depends_on would have.
            if not _up_and_healthy(n, service, "--no-recreate", "--no-deps"):
                h.warn(f"WARNING: {service} did not come up healthy")
                failed_piris.append(service)
    # Out of the steps below, which would otherwise try them again or fail on them.
    core_services = [s for s in core_services if s not in failed_piris]

    # --- 4. Ingot -------------------------------------------------------------

    # After the Piris: Ingot writes through to them, and starting against a Piri
    # that is still coming up produces a burst of failures for no reason.
    h.say("[4/5] Ingot")
    if ingot_changed:
        up = lib.compose_apps(n, "up", "-d", "--force-recreate", "ingot", stdout=PASS, stderr=PASS)
    else:
        h.say("  nothing changed")
        up = lib.compose_apps(n, "up", "-d", "--no-recreate", "ingot", stdout=PASS, stderr=PASS)
    _must(up, "docker compose up ingot")

    # Catch a service added to compose.yml and remove one deleted from it,
    # without recreating any of the services above: whether they restart was
    # decided, and gated, further up. Bucket Intelligence's two and the import
    # service are left out, since their own scripts deploy them below; a
    # container whose service is gone from compose.yml is still removed.
    # --no-deps keeps a Piri left out above from being started as a dependency.
    _must(
        lib.compose_apps(
            n,
            "up",
            "-d",
            "--no-recreate",
            "--no-deps",
            "--remove-orphans",
            *core_services,
            stdout=PASS,
            stderr=PASS,
        ),
        "docker compose up",
    )

    # --- 5. Health ------------------------------------------------------------

    h.say("[5/5] Health")
    lib.wait_healthy(n, lib.compose_apps, HEALTH_TIMEOUT, core_services)

    # Only now, after the deploy is known good. Recording the hashes earlier
    # would make a failed deploy look like an up-to-date one on the next pass.
    # Not for a Piri that failed: the next pass has to see its change as still
    # to apply.
    for service in piris:
        if service in failed_piris:
            continue
        lib.config_hash_record(n, f"apps-{service}", piri_config_hash[service])
    lib.config_hash_record(n, "apps-ingot", ingot_config_hash)

    # Neither the stamp nor the marker while a Piri is left out or failed, so the
    # next reconcile pass deploys again and the reconcile deadman fires until it
    # is back.
    if not unmounted_piris and not failed_piris:
        lib.stamp_deploy_success(n, "apps")
        h.files.touch(node.APPS_DEPLOYED_MARKER)
    openbao.request_openbao_snapshot(n)

    # Last, and outside this deploy's success: deploy-rag.py and
    # deploy-import.py each log their own warning and leave a marker that makes
    # the next reconcile pass retry them alone. Each exits at once on a node
    # without its service, and deploy-import.py also while the import service's
    # settings are placeholders.
    h.run(_script(n, "deploy-rag.py"), stdout=PASS, stderr=PASS)
    h.run(_script(n, "deploy-import.py"), stdout=PASS, stderr=PASS)

    if unmounted_piris:
        raise Die(
            f"deployed every app but {' '.join(unmounted_piris)}, whose volume is not mounted.\n"
            "       Mount it and the next reconcile pass starts it."
        )
    if failed_piris:
        raise Die(
            f"deployed every app but {' '.join(failed_piris)}, which did not come up healthy.\n"
            "       Its logs say why ('docker logs filone-<service>'); the next reconcile pass\n"
            "       tries it again."
        )
    h.say("=== apps deploy complete ===")
    return 0
