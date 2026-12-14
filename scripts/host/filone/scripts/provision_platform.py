"""Bring a new node's platform up for the first time.

Interactive and run once, by an operator in an SSM session. It,
provision-backups.py, which it calls, and provision-apps.py are the only
scripts that create secrets, and the only points at which anything is typed
into this node by a human. This one asks for what the platform needs, and
provision-apps.py for what only the apps read.

Safe to re-run: OpenBao is initialised only if it is not already, and every
secret is written only if absent, so a run that fails halfway can be repeated.
The one exception is Ingot's region-key token in step 5, which is minted on
every run because that step is also the rotation path. A re-run therefore ends
with a token the running Ingot does not hold yet; the next apps deploy renders
it, and the old one stays valid until its period lapses.
"""

from __future__ import annotations

import os

from filone import lib, node, openbao
from filone.node import BAO_CONTAINER, BAO_TOKEN_FILE, SEAL_TOKEN_FILE, Node
from filone.system import Die, Host


def run_script(n: Node, name: str) -> None:
    """Run another host script by its entry point, stopping where it fails, as set -e did.

    Bash exited with the script's status and only the script's own message;
    this adds an ERROR line naming it.
    """
    result = n.h.run(f"{n.checkout}/scripts/host/{name}", stdout="pass", stderr="pass")
    if not result.ok:
        raise Die(f"{name} failed (exit {result.status})", result.status)


def read_root_token(h: Host, reader: openbao.SecretReader) -> None:
    """read -rsp "root token: ", then export it as BAO_TOKEN for the bao calls that follow.

    By name in docker's environment, never in an argv. The caller removes it.
    """
    root_token = reader(h, "root token: ")
    h.say("")
    if not root_token:
        raise Die("no root token given")
    h.env["BAO_TOKEN"] = root_token


def main(h: Host, argv: list[str], reader: openbao.SecretReader | None = None) -> int:
    """reader reads every secret the operator types; openbao.read_secret by default.

    Arguments are ignored, as the bash version ignored them.
    """
    read = reader or openbao.read_secret
    n = Node.load(h)

    h.say(f"=== provision platform ({n.name}) ===")

    # --- 1. The seal token ------------------------------------------------------

    # Minting waits on the apply that allocated this node's Elastic IP, because
    # the token central mints is bound to that address.
    if not h.files.is_readable(SEAL_TOKEN_FILE):
        central = openbao.central_seal_addr(n)
        h.say(
            f"[1/9] Claiming the seal token from {central}",
            "",
            "  Central runs 'make mint-appliance-credentials' in infra-central and hands back an",
            "  unseal-token wrapping token and, on a node that takes backups, a backup-key",
            "  wrapping token, which step 4 asks for. Paste the unseal-token wrapping token",
            "  here; it is not echoed. Exchanging it spends it, and what comes back is stored",
            "  0400 root.",
        )
        openbao.claim_seal_token(n, read)
    else:
        h.say("[1/9] Seal token already present")

    # --- 2. OpenBao -------------------------------------------------------------

    h.say("[2/9] Starting OpenBao")
    openbao.start_openbao(n)

    initialised_now = False
    if openbao.bao_is_initialised(n):
        h.say("  already initialised")
    else:
        initialised_now = True
        h.say(
            "",
            "  Initialising OpenBao. The recovery key and the root token below are printed",
            "  once and are not stored on this node. Put both in 1Password before continuing:",
            "  losing the recovery key means the only way back into this OpenBao is to rebuild",
            "  the node and re-onboard it.",
            "",
        )
        # One recovery share. A transit-sealed OpenBao unseals without them, so
        # these exist only to regenerate a root token, and splitting that
        # across several operators buys nothing.
        result = h.run(
            "docker",
            "exec",
            "-i",
            "-e",
            "BAO_ADDR=http://127.0.0.1:8200",
            BAO_CONTAINER,
            "bao",
            "operator",
            "init",
            "-recovery-shares=1",
            "-recovery-threshold=1",
            stdout="pass",
            stderr="pass",
        )
        if not result.ok:
            raise Die(f"bao operator init failed (exit {result.status})", result.status)
        h.say(
            "",
            "  Store a second copy of both at central as well: run",
            "  'make store-appliance-root-credentials' in infra-central, which asks for them",
            "  without echoing either.",
            "",
        )

    if not openbao.bao_is_unsealed(n):
        raise Die(
            "OpenBao is sealed. The transit key named in platform/config/openbao/bao.hcl\n"
            "       has to exist on the central OpenBao, and this node's token has to be allowed"
            " to\n"
            f"       encrypt and decrypt with it. 'docker logs {BAO_CONTAINER}' says which of the"
            " two failed."
        )

    # --- 3. The host token ------------------------------------------------------

    # Everything after this point, and every later deploy, reconcile pass and
    # snapshot, runs as this token rather than as root. It reads and writes the
    # node's own secrets and reads raft snapshots, and can do nothing else, so
    # a copy of it lifted off the box is worth exactly this node's secrets,
    # which are already on the box. openbao.provision_host_token writes the
    # policy.
    if not h.files.is_readable(BAO_TOKEN_FILE):
        h.say("[3/9] Creating the host token")
        # A store restored from a snapshot, or one whose host token was lost,
        # was initialised on an earlier run, so its root token is in 1Password.
        if initialised_now:
            h.say("  paste the root token printed above (not echoed):")
        else:
            h.say("  paste the root token from 1Password (not echoed):")
        read_root_token(h, read)
        try:
            openbao.provision_host_token(n)
        finally:
            h.env.pop("BAO_TOKEN", None)
        if initialised_now:
            h.say(
                "",
                "  Store the root token in 1Password and at central, and clear it from your",
                "  shell history. Nothing on this node holds it.",
            )
    else:
        h.say("[3/9] Host token already present")

    # --- 4. The backup key ------------------------------------------------------

    # The access key this node writes its Postgres and OpenBao backups with,
    # stored in OpenBao with the target it writes to, then checks that it can
    # write there. It runs as the host token step 3 just created, enables the
    # daily OpenBao snapshot once the key has written to the target, and does
    # nothing on a node whose node.env sets FILONE_TAKES_BACKUPS=false. The
    # secrets the steps below write are snapshotted after step 9, when
    # deploy-platform.py finishes.
    h.say("[4/9] Storing the backup key")
    run_script(n, "provision-backups.py")

    # --- 5. The region key ------------------------------------------------------

    # Ingot wraps every object's content-encryption key under this one, in this
    # node's own transit engine, and refuses to start without it. Next to the
    # host token because it needs the same root token: enabling a secrets
    # engine and writing a policy are both outside what the host token is
    # granted.
    h.say("[5/9] Creating the region key", "  paste the root token again (not echoed):")
    read_root_token(h, read)
    try:
        openbao.provision_regionkey(n)
    finally:
        h.env.pop("BAO_TOKEN", None)

    # --- 6. Identity tooling ----------------------------------------------------

    # ucantool and cast, pinned in the node's node.env. keygen.py below is the
    # only consumer; installing here rather than at first boot means a version
    # bump is a commit and a re-run of install-tools.py, not a replaced
    # instance.
    h.say("[6/9] Installing identity tooling")
    run_script(n, "install-tools.py")

    # --- 7. Keys and passwords --------------------------------------------------

    h.say("[7/9] Generating keys and passwords")
    keygen = f"{n.checkout}/scripts/host/keygen.py"
    if not (h.files.is_file(keygen) and os.access(h.files.path(keygen), os.X_OK)):
        raise Die(f"scripts/host/keygen.py is missing or not executable in {n.checkout}")
    # keygen.py creates any identity OpenBao lacks: a Piri added to the node,
    # or one added after the snapshot a restore came from. Central has to
    # allow each new DID through onboarding, even on a node that holds hilt's
    # delegation already.
    creates_identity = False
    # `for name in $(piri_services) ingot`: a die inside that $(...) ended
    # only the subshell, and the loop went on over ingot alone.
    try:
        piris = lib.piri_services(n)
    except Die as error:
        h.warn(f"ERROR: {error.message}")
        piris = []
    for name in [*piris, "ingot"]:
        if not openbao.bao_has(n, name, "did"):
            creates_identity = True
    run_script(n, "keygen.py")

    # --- 8. Operator-supplied secrets -------------------------------------------

    h.say("[8/9] Operator-supplied secrets")
    if node.node_ships_telemetry(n):
        openbao.prompt_secret(n, "external", "grafana_push_token", "Grafana Cloud push token", read)
    else:
        h.say("  node.env names no Grafana endpoints, so no push token is needed")

    # --- 9. The rest of the platform --------------------------------------------

    # Which of them this node runs. The staging appliance has the host's Caddy
    # and the host's Alloy, so there it is Postgres alone.
    starting = "Postgres"
    if (n.var("FILONE_HOST_CADDY") or "false") != "true":
        starting = f"{starting}, Caddy"
    if node.node_ships_telemetry(n):
        starting = f"{starting} and Alloy"
    h.say(f"[9/9] Starting {starting}")
    run_script(n, "deploy-platform.py")

    h.say("", "=== platform provisioned ===")
    # A node restored from a snapshot, or re-provisioned after an expired seal
    # token, is onboarded already, unless step 7 created an identity.
    if openbao.bao_has(n, "ingot", "hilt_proof") and not creates_identity:
        h.say(
            "Next: deploy-apps.py. This node holds hilt's delegation already, so it needs",
            "no onboarding.",
        )
    else:
        h.say(
            "Next: onboarding-request.py, send what it prints to Forge Central, and",
            "store-hilt-proof.py with the delegation they return. Then provision-apps.py.",
        )
    return 0
