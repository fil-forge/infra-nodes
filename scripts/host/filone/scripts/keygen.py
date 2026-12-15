"""Generate this node's identities, wallet and passwords, straight into its own
OpenBao.

Run once by provision-platform.py, and safe to run again: every secret is
written only if it is not already there. That matters more than it sounds —
a second run that minted a new Piri identity would leave a node whose DID is
registered at central and whose key no longer matches it.

No private key ever leaves this box, and none is written to a disk that
survives a reboot. The one file that has to exist on disk, the PEM the
delegation is signed with, is written into the secrets tmpfs and removed on
the way out. Every other key goes from the command that made it to OpenBao
in memory, on stdin, never in an argv.
"""

from __future__ import annotations

import random
import re
import string

from filone import lib, openbao
from filone import node as node_mod
from filone.node import BAO_MOUNT, Node
from filone.system import DEVNULL, PASS, Die, Host

# The commands sprue invokes on each Piri, and so the ones its delegation grants.
SPRUE_PROOF_COMMANDS = (
    "/blob/allocate",
    "/blob/accept",
    "/blob/release",
    "/blob/reject",
    "/blob/replica/allocate",
    "/pdp/info",
)

_DID_KEY = re.compile(r"did:key:z[a-zA-Z0-9]+")


class _Exit(Exception):
    """Stop with a command's status and no message of our own, as `set -e` did."""

    def __init__(self, status: int) -> None:
        super().__init__(status)
        self.status = status


def have_command(h: Host, name: str) -> bool:
    """`command -v name`: whether an executable file of that name is on PATH."""
    for directory in h.env.get("PATH", "").split(":"):
        path = f"{directory or '.'}/{name}"
        if h.files.is_file(path) and (h.files.mode(path) or 0) & 0o111:
            return True
    return False


def _shown(n: Node, path: str, field: str) -> str:
    """$(bao_get path field) inside an echo or a test.

    A die in there exits only the subshell: its ERROR line is printed and the
    value comes out empty, and the script carries on.
    """
    try:
        return openbao.bao_get(n, path, field)
    except Die as error:
        n.h.warn(f"ERROR: {error.message}")
        return ""


def _make_work_dir(n: Node) -> str:
    """mktemp -d "$FILONE_SECRETS_DIR/.keygen.XXXXXX", at 0700."""
    chars = string.ascii_letters + string.digits
    pick = random.SystemRandom()
    while True:
        path = f"{n.secrets_dir}/.keygen.{''.join(pick.choice(chars) for _ in range(6))}"
        if not n.h.files.exists(path):
            n.h.files.install_dir(path, 0o700)
            return path


def _awk_field(text: str, prefix: str, index: int) -> str:
    """$(printf '%s\\n' "$text" | awk '/^<prefix>/ { print $<index> }')"""
    found = []
    for line in text.split("\n"):
        if line.startswith(prefix):
            fields = re.split(r"[ \t]+", line.strip(" \t"))
            found.append(fields[index - 1] if len(fields) >= index else "")
    return "\n".join(found).rstrip("\n")


# --- Identities -------------------------------------------------------------


def generate_identity(n: Node, name: str) -> None:
    """Generate an identity at OpenBao path name unless it has one.

    Both DIDs printed here are did:keys: the DIDs of the keys. Neither service
    is known by one. Piri is the did:web of its public URL (lib.piri_did) and
    Ingot the did:web in node.env; each key is what that DID's document
    publishes, and the other host scripts print the pair.

    ucantool prints the PEM on stdout and the DID on stderr. The DID goes into
    OpenBao in the same write as the key, and every later run reads it rather
    than deriving it. ucantool v0.1.0 gained `identity inspect`, which prints
    the DID of an existing PEM; switching to it would let the DID be derived
    on demand instead of stored.

    The PEM is held in memory between ucantool and OpenBao; the bash version
    put it in a file on the secrets tmpfs.
    """
    h = n.h
    if openbao.bao_has(n, name, "identity_pem"):
        if not openbao.bao_has(n, name, "did"):
            raise Die(
                f"{name} has a key in OpenBao but no DID beside it. Derive it — read the PEM"
                " from OpenBao\n"
                f"       and pipe it to 'ucantool identity inspect' — and write it to"
                f" {BAO_MOUNT}/{name}#did."
            )
        h.say(f"  {name} identity already generated ({_shown(n, name, 'did')})")
        return

    generated = h.run("ucantool", "identity", "generate")
    if not generated.ok:
        raise _Exit(generated.status)
    dids = _DID_KEY.findall(generated.stderr)
    if not dids:
        raise Die("ucantool identity generate printed no DID")
    did = "\n".join(dids)

    openbao.bao_put_if_absent(n, name, "identity_pem", generated.out, "did", did)
    h.say(f"  {name} identity: {did}")


def adopt_single_piri(n: Node, piris: list[str]) -> None:
    """Copy a single Piri's secrets to piri-0 when the node moves to several.

    A node moving from one Piri to several keeps that Piri as piri-0: same
    key, same DID, same funded wallet, so central needs no new identity for
    it. Copied rather than moved, in one write, so the old path stays readable
    until someone deletes it. Values go through a pipe, never an argument.
    """
    h = n.h
    if piris[0] != "piri-0":
        return
    if not openbao.bao_path_exists(n, "piri"):
        return
    if openbao.bao_path_exists(n, "piri-0"):
        h.say(f"  piri-0 already in OpenBao ({_shown(n, 'piri-0', 'did')}); leaving piri alone")
        return
    # bao kv get | jq -c '.data.data' | bao kv put piri-0 -, under pipefail.
    # A stage that fails stops the copy here rather than feeding the next one
    # nothing.
    copied = False
    read = openbao.bao(n, "kv", "get", f"-mount={BAO_MOUNT}", "-format=json", "piri", stderr=PASS)
    if read.ok:
        data = h.run("jq", "-c", ".data.data", input=read.stdout, stderr=PASS)
        if data.ok:
            copied = openbao.bao(
                n,
                "kv",
                "put",
                f"-mount={BAO_MOUNT}",
                "piri-0",
                "-",
                input=data.stdout,
                stdout=DEVNULL,
                stderr=PASS,
            ).ok
    if not copied:
        raise Die(f"could not copy {BAO_MOUNT}/piri to {BAO_MOUNT}/piri-0")
    openbao.mark_openbao_written(n)
    h.say(f"  copied piri to piri-0 ({_shown(n, 'piri-0', 'did')})")


# --- The Piri delegation to sprue ------------------------------------------


def issue_sprue_proof(n: Node, work_dir: str, service: str) -> None:
    """Issue the delegation from a Piri to sprue, unless the stored one still fits.

    Signed by Piri's own key, so central cannot issue it: this is the half of
    onboarding that has to originate on the node. Onboarding hands it to sprue
    as the third argument of `provider register`.

    The audience travels with the proof. A delegation's audience is fixed at
    issue time, so a node.env change to SPRUE_DID does not reach a proof
    already sitting in OpenBao; without a recorded audience to compare
    against, a stale proof would look "already issued" forever while every
    call it backs is addressed to a DID sprue no longer answers to.

    The commands travel with it for the same reason: sprue invokes each of
    them on Piri, and one added here does not reach a proof issued before it.

    So does the issuer. The delegation is issued as the Piri's did:web, the
    DID sprue knows the provider by, and one issued under another DID
    authorises nothing for it.
    """
    h = n.h
    commands = " ".join(SPRUE_PROOF_COMMANDS)
    issuer = lib.piri_did(n, service)
    # set -u: the bash script stopped on the first use of an unset SPRUE_DID,
    # which every path below makes.
    sprue_did = n.get("SPRUE_DID")
    if sprue_did is None:
        raise Die("SPRUE_DID: unbound variable")

    if (
        openbao.bao_has(n, service, "sprue_proof")
        and openbao.bao_has(n, service, "sprue_proof_audience")
        and openbao.bao_has(n, service, "sprue_proof_commands")
        and openbao.bao_has(n, service, "sprue_proof_issuer")
        and _shown(n, service, "sprue_proof_audience") == sprue_did
        and _shown(n, service, "sprue_proof_commands") == commands
        and _shown(n, service, "sprue_proof_issuer") == issuer
    ):
        h.say(f"  {service}: already issued")
        return

    if openbao.bao_has(n, service, "sprue_proof"):
        h.say(
            f"  {service}: stored delegation predates SPRUE_DID={sprue_did},"
            f' commands "{commands}" or issuer {issuer}; reissuing'
        )

    pem = f"{work_dir}/{service}-signing.pem"
    # The trailing newline matters: a PEM whose END line runs into EOF is not
    # reliably decodable, and OpenBao returns the value without one. Written
    # at 0600 from the first byte.
    h.files.write(pem, openbao.bao_get(n, service, "identity_pem") + "\n", 0o600)

    # No expiration: the delegation authorises Piri's ongoing relationship with
    # sprue, and one that expires takes the node's uploads down at a moment
    # nobody chose. Revocation is by removing the provider at sprue.
    delegated = h.run(
        "ucantool",
        "delegate",
        f"--issuer-private-key-file={h.files.path(pem)}",
        f"--issuer-did-web={issuer}",
        f"--audience={sprue_did}",
        *(f"--command={command}" for command in SPRUE_PROOF_COMMANDS),
        "--container=base64+gzip",
        stderr=PASS,
    )
    if not delegated.ok:
        raise _Exit(delegated.status)
    proof = delegated.out

    h.files.remove(pem)
    openbao.bao_replace_fields(
        n,
        service,
        "sprue_proof",
        proof,
        "sprue_proof_audience",
        sprue_did,
        "sprue_proof_commands",
        commands,
        "sprue_proof_issuer",
        issuer,
    )
    h.say(f"  {service}: issued")


# --- The owner wallets ------------------------------------------------------


def generate_owner_wallet(n: Node, service: str) -> None:
    """Generate a Piri's owner wallet unless it has one.

    The EVM account a Piri registers as its owner on-chain. Registration sends
    5 FIL (tFIL on Calibration) from it to the provider registry, so each
    wallet has to be funded before its Piri's first start; docs/RUNBOOK.md
    step 6 says how much and from where. After registration Piri sends every
    PDP transaction from it, proofs included, and pays their gas and proof
    fees from its balance. It is also the identity the registry records, so
    losing it means re-registering.

    One wallet per Piri. The registry allows one provider per address, and
    Piris sending from one address would race each other for nonces.
    """
    h = n.h
    if openbao.bao_has(n, service, "owner_wallet_key"):
        if not openbao.bao_has(n, service, "owner_wallet_address"):
            raise Die(
                f"{service} has an owner wallet key in OpenBao but no address beside it."
                " Derive it — read\n"
                "       the key from OpenBao and pipe it to 'cast wallet address' — and write"
                " it to\n"
                f"       {BAO_MOUNT}/{service}#owner_wallet_address."
            )
        h.say(f"  {service}: already generated ({_shown(n, service, 'owner_wallet_address')})")
        return

    created = h.run("cast", "wallet", "new", stderr=PASS)
    if not created.ok:
        raise _Exit(created.status)
    wallet = created.out
    address = _awk_field(wallet, "Address:", 2)
    # Stored as 64 bare hex characters, without cast's 0x. Piri's --wallet-file
    # wants this key wrapped in hex-encoded Filecoin keystore JSON, and the
    # signing service wants it bare; keeping the bare form here means the
    # wrapping happens where it is needed rather than being undone twice.
    keys = _awk_field(wallet, "Private key:", 3)
    private_key = "\n".join(line.removeprefix("0x") for line in keys.split("\n"))
    del wallet, created

    if not address or not private_key:
        raise Die("could not parse 'cast wallet new' output")

    openbao.bao_put_if_absent(
        n, service, "owner_wallet_key", private_key, "owner_wallet_address", address
    )
    del private_key
    h.say(f"  {service}: generated {address}")


# --- Passwords --------------------------------------------------------------


def generate_password(n: Node, path: str, field: str) -> None:
    """Store a random password unless one is there.

    Hex, all of them. postgres-init interpolates these into SQL string
    literals, which is safe exactly because a hex string contains no quote to
    escape.
    """
    h = n.h
    if openbao.bao_has(n, path, field):
        h.say(f"  {path}#{field} already set")
        return
    # $(openssl rand -hex 32) as a function's argument: bash went on with
    # whatever it printed even when it failed, and so does this.
    password = h.run("openssl", "rand", "-hex", "32", stderr=PASS).out
    openbao.bao_put_if_absent(n, path, field, password)


def main(h: Host, argv: list[str]) -> int:
    n = node_mod.load(h)
    work_dir = _make_work_dir(n)
    try:
        _keygen(n, work_dir)
    except _Exit as stop:
        return stop.status
    finally:
        h.files.remove_tree(work_dir)
    return 0


def _keygen(n: Node, work_dir: str) -> None:
    h = n.h
    h.say(f"=== keygen ({n.name}) ===")

    if not have_command(h, "ucantool"):
        raise Die("ucantool is not on PATH; run scripts/host/install-tools.py")
    if not have_command(h, "cast"):
        raise Die("cast is not on PATH; run scripts/host/install-tools.py")

    piris = lib.piri_services(n)

    h.say("[1/4] Identities")
    adopt_single_piri(n, piris)
    for service in piris:
        generate_identity(n, service)
    generate_identity(n, "ingot")

    h.say("[2/4] Piri delegations to sprue")
    for service in piris:
        issue_sprue_proof(n, work_dir, service)

    h.say("[3/4] Owner wallets")
    for service in piris:
        generate_owner_wallet(n, service)

    h.say("[4/4] Passwords")
    generate_password(n, "postgres", "admin_password")
    generate_password(n, "postgres", "piri_password")
    generate_password(n, "postgres", "ingot_password")

    openbao.request_openbao_snapshot(n)
    h.say("=== keygen complete ===")
