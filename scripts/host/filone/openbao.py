"""The node's own OpenBao: starting it, running its CLI, the tokens it holds,
the secrets it stores and the snapshots taken of it. The Python form of
lib/openbao.sh.

Messages are lib/openbao.sh's, byte for byte, but for the names of the scripts
they point at. Secrets and tokens never go in an argv and never touch /tmp:
they reach a command on stdin or by name in its environment, and a file
holding one is written straight to its destination at 0400.
"""

from __future__ import annotations

import json
import re
import sys
from collections.abc import Callable
from typing import Any

from filone import lib, node
from filone.node import (
    BAO_CONTAINER,
    BAO_MOUNT,
    BAO_TOKEN_FILE,
    IMPORT_CA_ISSUER_POLICY,
    IMPORT_PKI_MOUNT,
    SEAL_TOKEN_FILE,
    Node,
)
from filone.system import ENCODING, ERRORS, Die, Host, Result, Stream

# The OpenBao snapshot job, as lib.sh names it.
SNAPSHOT_SERVICE = "filone-openbao-snapshot.service"
SNAPSHOT_TIMER = "filone-openbao-snapshot.timer"

# How often and how long the waits below poll: 30 tries 2 seconds apart, a
# minute, as the bash loops did.
WAIT_TRIES = 30
WAIT_INTERVAL = 2.0

# --- Running OpenBao -----------------------------------------------------------


def bao_in(
    n: Node,
    container: str,
    *args: str,
    token: str | None = None,
    input: str | None = None,
    stdout: Stream = "capture",
    stderr: Stream = "capture",
) -> Result:
    """Run the bao CLI in a container under token.

    The token goes to docker by name, -e BAO_TOKEN, from docker's own
    environment, so its value never appears in docker's argv.
    """
    extra = {"BAO_TOKEN": token} if token is not None else None
    return n.h.run(
        "docker",
        "exec",
        "-i",
        "-e",
        "BAO_ADDR=http://127.0.0.1:8200",
        "-e",
        "BAO_TOKEN",
        container,
        "bao",
        *args,
        extra_env=extra,
        input=input,
        stdout=stdout,
        stderr=stderr,
    )


def bao(
    n: Node,
    *args: str,
    token: str | None = None,
    input: str | None = None,
    stdout: Stream = "capture",
    stderr: Stream = "capture",
) -> Result:
    """Run the bao CLI inside the OpenBao container.

    The container publishes no port and its listener is on loopback, so
    `docker exec` is the only way in and the API is unreachable from anywhere
    but this box. Runs under token when the caller gives one, else BAO_TOKEN
    from the environment, else the host token.
    """
    if not token:
        token = n.h.env.get("BAO_TOKEN") or ""
    if not token:
        token = n.h.files.read_or(BAO_TOKEN_FILE).rstrip("\n")
    if not token:
        raise Die("no OpenBao token; run provision-platform.py first")
    return bao_in(n, BAO_CONTAINER, *args, token=token, input=input, stdout=stdout, stderr=stderr)


def _bao_status(h: Host, container: str, *args: str, stdout: Stream = "devnull") -> Result:
    """`bao status` in a container. Needs no token; stdin is /dev/null, so it swallows nothing."""
    return h.run(
        "docker",
        "exec",
        "-i",
        "-e",
        "BAO_ADDR=http://127.0.0.1:8200",
        container,
        "bao",
        "status",
        *args,
        stdout=stdout,
        stderr="devnull",
    )


def bao_is_unsealed(n: Node) -> bool:
    """`bao status` exits 0 unsealed, 2 sealed, 1 unreachable, and needs no token."""
    return _bao_status(n.h, BAO_CONTAINER).ok


def _exited(result: Result, what: str) -> None:
    """Stop where bash's set -e stopped the script: on a command that failed unguarded.

    Bash exited with the command's status and only the command's own message;
    this adds an ERROR line naming the command.
    """
    if not result.ok:
        raise Die(f"{what} failed (exit {result.status})", result.status)


def write_openbao_env(n: Node) -> None:
    """Put the seal token where compose can interpolate it, and make sure platform.env exists.

    Compose refuses to start when a named --env-file is missing, and on a first
    run the rest cannot exist yet: it is read out of the OpenBao this token is
    about to unseal. write_secret_file's "unchanged" is not a failure.
    """
    h = n.h
    if not h.files.is_readable(SEAL_TOKEN_FILE):
        raise Die(f"no seal token at {SEAL_TOKEN_FILE}; run provision-platform.py")
    seal_token = h.files.read_text(SEAL_TOKEN_FILE).rstrip("\n")
    lib.write_secret_file(h, f"{n.secrets_dir}/openbao.env", f"SEAL_TOKEN={seal_token}\n")
    platform_env = f"{n.secrets_dir}/platform.env"
    if not h.files.is_file(platform_env):
        h.files.write(platform_env, "", 0o400)


_SEAL_STANZA = re.compile(r'seal[ \t\n\r\f\v]+"')
_QUOTED = re.compile(r'"[^"]*"')


def central_seal_addr(n: Node) -> str:
    """Where the central OpenBao is, read from the seal stanza in the node's bao.hcl.

    That stanza is the only statement of the address, so nothing here keeps a
    second copy that can disagree with the one OpenBao actually seals against.

    Scoped to the stanza rather than to the whole file. `address` appears in
    the listener block too, and that block comes first, so the first match in
    the file is this node's own loopback.
    """
    config = f"{n.node_dir}/platform/config/openbao/bao.hcl"
    value = ""
    inside = False
    for line in n.h.files.read_or(config).split("\n"):
        if _SEAL_STANZA.match(line):
            inside = True
            continue
        if inside and line.startswith("}"):
            inside = False
        fields = line.split()
        if inside and fields and fields[0] == "address":
            match = _QUOTED.search(line)
            if match:
                value = match.group(0)[1:-1]
                break
    if not value:
        raise Die(f"no address in the seal stanza of {config}")
    return value


def unwrap_at_central(n: Node, wrapping_token: str, reissue_flag: str) -> str:
    """Exchange a wrapping token minted at central for what it wraps; return the body.

    reissue_flag is the mint flag that replaces the credential, which the
    failure messages tell the operator to ask for. On a 200 the body holds the
    credential, so callers keep it and never print it.

    curl puts --header values in its own argv, where anything on the host that
    can read /proc can take the token while the request is in flight, so the
    header goes in on stdin. curl's exit status is kept because it is what says
    whether the request ever left.
    """
    central = central_seal_addr(n)
    result = n.h.run(
        "curl",
        "-sS",
        "--max-time",
        "30",
        # A literal backslash-n: curl's own -w format turns it into a newline.
        "-w",
        "\\n%{http_code}",
        "--header",
        "@-",
        "--request",
        "POST",
        f"{central}/v1/sys/wrapping/unwrap",
        input=f"X-Vault-Token: {wrapping_token}\n",
        stderr="pass",
    )
    curl_status = result.status
    if curl_status in (6, 7):
        raise Die(
            f"could not reach the central OpenBao at {central} (curl {curl_status}).\n"
            "       Nothing left this node, so the wrapping token is unspent: fix the route to\n"
            "       central and re-run with the same token."
        )
    if curl_status != 0:
        raise Die(
            f"the exchange with {central} broke off mid-flight (curl {curl_status}), so\n"
            "       whether central spent the wrapping token is unknown, and so is whether the\n"
            "       credential it unwrapped went anywhere. Do not paste this token again: if it\n"
            "       was spent, the next attempt is refused and that refusal says nothing about\n"
            f"       who spent it. Re-mint at central with MINT_ARGS={reissue_flag}, which\n"
            "       replaces the credential, and claim the token that comes back."
        )

    # tail -1 and sed '$d' of $(...)'s output.
    lines = result.out.split("\n")
    status = lines[-1]
    body = "\n".join(lines[:-1]).rstrip("\n")

    if status == "200":
        return body
    if status in ("400", "403", "404"):
        raise Die(
            f"central refused the wrapping token (HTTP {status}): {body}\n"
            "       A wrapping token can be spent once and expires 24 hours after it is minted,\n"
            "       so this is a token that has already been exchanged or one that has run out.\n"
            "       An earlier run of this script that broke off mid-flight spends it the same\n"
            "       way; failing that, somebody who could read the channel it was delivered on\n"
            "       spent it. Either way this is not a retry: re-mint at central with\n"
            f"       MINT_ARGS={reissue_flag}, which replaces the credential that was taken."
        )
    raise Die(f"the exchange with {central} failed with HTTP {status}: {body}")


# What reads a secret from the operator: given the Host and the prompt, returns
# what they typed, as `read -rsp <prompt> value` sets value.
SecretReader = Callable[[Host, str], str]


def read_secret(h: Host, prompt: str) -> str:
    """read -rsp: print the prompt on stderr and read a line without echoing it.

    Echo is turned off only where stdin is a terminal. Leading and trailing
    blanks are dropped and backslashes kept, as `read -r` with the default IFS
    does. End of input with nothing typed reads as the empty string.
    """
    h.err.write(prompt)
    h.err.flush()
    stdin = sys.stdin
    if not stdin.isatty():
        line = stdin.readline()
    else:
        import termios

        fd = stdin.fileno()
        saved = termios.tcgetattr(fd)
        quiet = termios.tcgetattr(fd)
        quiet[3] &= ~termios.ECHO
        try:
            termios.tcsetattr(fd, termios.TCSADRAIN, quiet)
            line = stdin.readline()
        finally:
            termios.tcsetattr(fd, termios.TCSADRAIN, saved)
    return line.removesuffix("\n").strip(" \t\n")


def _reader(reader: SecretReader | None) -> SecretReader:
    # Looked up at call time, so a test can replace openbao.read_secret.
    return reader if reader is not None else read_secret


def claim_seal_token(n: Node, reader: SecretReader | None = None) -> None:
    """Ask for the wrapping token of this node's seal token, exchange it, and store it 0400.

    The caller says where the wrapping token comes from before calling this.

    Central mints the seal token wrapped, so an operator carries a single-use
    wrapping token here and the seal token itself stays inside the central
    OpenBao until this node claims it. Nothing but this exchange ever sees the
    credential, and because the exchange can happen once, a token central
    refuses is one that has already been spent, whether by somebody else or by
    a run that broke off before it stored anything.
    """
    h = n.h
    wrapping_token = _reader(reader)(h, "unseal-token wrapping token: ")
    h.say("")
    if not wrapping_token:
        raise Die("no wrapping token given")

    # On success this holds the seal token, so it is never printed.
    body = unwrap_at_central(n, wrapping_token, "--reissue-unseal-token")
    del wrapping_token

    # Assert the one path the credential comes back on rather than searching
    # for it. A response shaped any other way is worth stopping on: the
    # alternative is storing an empty file and finding out at the unseal.
    seal_token = _field_of(
        h, body, ("auth", "client_token"), "the unwrapped response carries no auth.client_token"
    )
    if seal_token is None:
        raise Die("central returned something other than a wrapped token; nothing was stored")
    del body

    h.files.write(SEAL_TOKEN_FILE, f"{seal_token}\n", 0o400)
    del seal_token
    h.say(f"  stored in {SEAL_TOKEN_FILE}")


def _field_of(h: Host, text: str, keys: tuple[str, ...], missing: str) -> str | None:
    """The value at keys in a JSON document, or None after printing why on stderr.

    The bash versions ran a python3 one-liner that exited with the message
    missing, or with a traceback where the document was not JSON at all. Every
    key but the last may be missing or null, as `.get(k) or {}` read it.
    """
    try:
        value: Any = json.loads(text)
        for key in keys[:-1]:
            value = value.get(key) or {}
        value = value.get(keys[-1])
    except (ValueError, AttributeError) as error:
        h.warn(f"{type(error).__name__}: {error}")
        return None
    if not value:
        h.warn(missing)
        return None
    # print(token), read back through $(...).
    return str(value).rstrip("\n")


def start_openbao(n: Node) -> None:
    """Start the OpenBao container with the seal token on disk, and wait until it answers."""
    write_openbao_env(n)
    _exited(
        lib.compose_platform(n, "up", "-d", "openbao", stdout="pass", stderr="pass"),
        "docker compose up -d openbao",
    )
    wait_for_bao(n.h, BAO_CONTAINER)


def wait_for_bao(
    h: Host, container: str, tries: int = WAIT_TRIES, interval: float = WAIT_INTERVAL
) -> None:
    """Wait up to a minute for the OpenBao in a container to answer.

    An uninitialised OpenBao reports sealed, so this waits for it to answer at
    all rather than for it to be unsealed. One that never answers is left for
    bao_is_initialised to report.
    """
    for _ in range(tries):
        status = _bao_status(h, container).status
        if status in (0, 2):
            return
        h.sleep(interval)


def bao_is_initialised(n: Node, container: str = BAO_CONTAINER) -> bool:
    """Whether the OpenBao in a container, the node's own by default, has been initialised.

    Dies when it cannot tell, because both answers lead somewhere
    irreversible: one to an init, the other past it. `bao status` exits 2 on a
    sealed server, which an uninitialised one is, so its status is ignored and
    only its output read.
    """
    output = _bao_status(n.h, container, "-format=json", stdout="capture").out
    try:
        # As python3 printed the value: True, False, or anything else.
        initialised = str(json.loads(output)["initialized"])
    except (ValueError, KeyError, TypeError, IndexError):
        initialised = "unknown"
    if initialised == "True":
        return True
    if initialised == "False":
        return False
    raise Die(f"cannot tell whether OpenBao is initialised; check 'docker logs {container}'")


# --- Tokens --------------------------------------------------------------------


def renew_bao_token(n: Node) -> None:
    """Renew the node's local host token.

    It is periodic, which means it renews forever but only for as long as
    something calls renew, and nothing on the node holds it long enough to:
    every use is a one-shot `docker exec ... bao` that exits when the command
    does, leaving no client behind to keep a lease alive. The seal token works
    the other way, and the local OpenBao renews that one itself through the
    lifetime watcher on its transit seal.

    So this runs on every reconcile pass, including a pass with nothing to
    deploy. Let the period lapse and the next deploy stops at its first secret
    read.
    """
    if not bao(n, "token", "renew", stdout="devnull", stderr="pass").ok:
        raise Die("could not renew the local OpenBao host token")


def renew_ingot_regionkey_token(n: Node) -> None:
    """Renew the token Ingot holds for the region wrap key.

    Periodic like the deploy token, and renewed on the same schedule and for
    the same reason: Ingot's own lifetime watcher is not shipped yet, so
    nothing inside the running process keeps its lease alive.

    The read and the renewal use different tokens on purpose: bao_get runs
    under the host token that is allowed to read the secret, and the renewal
    under the region token it read.
    """
    if not bao_has(n, "ingot", "regionkey_token"):
        raise Die(
            "OpenBao has no token for the region wrap key. Run\n"
            "       scripts/host/provision-regionkey.py; without it Ingot cannot encrypt or\n"
            "       decrypt any object."
        )
    token = bao_get(n, "ingot", "regionkey_token")
    if not bao(n, "token", "renew", token=token, stdout="devnull", stderr="pass").ok:
        raise Die(
            "could not renew Ingot's region-key token. If it has already lapsed,\n"
            "       scripts/host/provision-regionkey.py mints a replacement."
        )


def host_policy() -> str:
    return f"""path "{BAO_MOUNT}/data/*" {{
  capabilities = ["create", "read", "update", "patch"]
}}
path "{BAO_MOUNT}/metadata/*" {{
  capabilities = ["read", "list"]
}}
path "sys/storage/raft/snapshot" {{
  capabilities = ["read"]
}}
path "sys/generate-root-token/attempt" {{
  capabilities = ["read", "update", "delete"]
}}
path "sys/generate-root-token/update" {{
  capabilities = ["update"]
}}
path "{IMPORT_PKI_MOUNT}/cert/*" {{
  capabilities = ["read", "list"]
}}
path "{IMPORT_PKI_MOUNT}/certs" {{
  capabilities = ["read", "list"]
}}
"""


def write_host_policy(n: Node) -> None:
    """The filone-host policy: what the node's automation does and nothing else.

    Deploys read and write the node's own secrets, keygen and the provisioning
    scripts add to them, and the snapshot job reads raft snapshots to push off
    the host. It cannot delete a secret, restore a snapshot, or touch a policy,
    a mount or the transit engine, so everything that changes OpenBao itself
    still needs the root token. A host job that needs more extends this policy
    rather than getting a token of its own.

    The one exception is root generation. OpenBao 2.6 serves generate-root only
    to an authenticated caller, and a node that has lost its root token has no
    other token to start it with. The attempt still needs the recovery key,
    which is never on the node, so this token alone yields nothing.

    The import service's capture CA is readable and its issued certificates
    listable, so an expiry exporter can report when the CA and every box and
    server certificate run out. Nothing here signs or issues: a box certificate
    takes the separate issuer token, and the server's the root token.

    Written by provision_host_token, and by import-ca.py init so a node gains
    the capture CA lines without a new host token. A policy change applies to
    tokens already minted under it.
    """
    _exited(
        bao(
            n,
            "policy",
            "write",
            "filone-host",
            "-",
            input=host_policy(),
            stdout="devnull",
            stderr="pass",
        ),
        "bao policy write filone-host",
    )


def import_ca_issuer_policy() -> str:
    return f"""path "{IMPORT_PKI_MOUNT}/sign/client" {{
  capabilities = ["update"]
  # The role's max_ttl does not cap an explicit not_after, so the 180-day
  # bound holds only while the token cannot set one.
  denied_parameters = {{
    "not_after" = []
  }}
}}
"""


def write_import_ca_issuer_policy(n: Node) -> None:
    """The policy of the import service's issuer token: sign a capture box's CSR, nothing else.

    It cannot issue a server certificate, read a secret or change the PKI
    mount. renew-self comes from OpenBao's default policy, which the token
    keeps, so each signing extends it.
    """
    _exited(
        bao(
            n,
            "policy",
            "write",
            IMPORT_CA_ISSUER_POLICY,
            "-",
            input=import_ca_issuer_policy(),
            stdout="devnull",
            stderr="pass",
        ),
        f"bao policy write {IMPORT_CA_ISSUER_POLICY}",
    )


def provision_host_token(n: Node) -> None:
    """Create the KV mount, the filone-host policy and the token the node's automation runs as.

    Every deploy, every reconcile pass and the OpenBao snapshot job run as it.
    Called by provision-platform.py on a new node and by
    provision-host-token.py on one that holds an older token; both run it
    under the root token, which is what writing a policy and minting an orphan
    need.

    Minted on every run, like the region-key token, because this is also the
    rotation path. The new token is in place before the old one is revoked, so
    a reconcile pass that starts in between reads one or the other and both
    work.
    """
    h = n.h
    if not bao(
        n,
        "secrets",
        "enable",
        f"-path={BAO_MOUNT}",
        "-version=2",
        "kv",
        stdout="devnull",
        stderr="devnull",
    ).ok:
        h.say(f"  kv mount {BAO_MOUNT} already enabled")

    write_host_policy(n)

    # Orphan, so revoking the root token later does not take the node's
    # deploys with it. Periodic, so it renews forever; every reconcile pass
    # renews it, which is every five minutes.
    result = bao(
        n,
        "token",
        "create",
        "-policy=filone-host",
        "-orphan",
        "-period=72h",
        "-field=token",
        stderr="pass",
    )
    if not result.ok:
        raise Die("could not create the filone-host token")
    token = result.out
    if not token:
        raise Die("OpenBao returned an empty filone-host token")

    old_token = ""
    if h.files.is_readable(BAO_TOKEN_FILE):
        old_token = h.files.read_text(BAO_TOKEN_FILE).rstrip("\n")

    h.files.install_dir(BAO_TOKEN_FILE.rsplit("/", 1)[0], 0o755)
    h.files.write(BAO_TOKEN_FILE, f"{token}\n", 0o400)
    del token
    h.say(f"  filone-host token stored in {BAO_TOKEN_FILE}")

    # The old token revokes itself, through revoke-self in OpenBao's default
    # policy, so it never travels in an argv. A token that has already lapsed
    # cannot, and needs nothing.
    if old_token:
        if bao(
            n, "token", "revoke", "-self", token=old_token, stdout="devnull", stderr="devnull"
        ).ok:
            h.say("  previous host token revoked")
        else:
            h.say(
                "  previous host token could not revoke itself; it has most likely lapsed already"
            )
    del old_token

    # The policy the host token held before it was named for the whole host.
    # Nothing references it once the token above is revoked. A new node never
    # had it.
    if bao(n, "policy", "read", "filone-deploy", stdout="devnull", stderr="devnull").ok:
        if not bao(n, "policy", "delete", "filone-deploy", stdout="devnull", stderr="pass").ok:
            raise Die("could not delete the filone-deploy policy")
        h.say("  filone-deploy policy deleted")

    mark_openbao_written(n)


def regionkey_policy(name: str) -> str:
    return f"""path "transit/encrypt/{name}" {{
  capabilities = ["update"]
}}
path "transit/decrypt/{name}" {{
  capabilities = ["update"]
}}
"""


def provision_regionkey(n: Node) -> None:
    """Create the transit engine, the region key, the policy that reaches it and Ingot's token.

    Called by provision-platform.py on a new node and by
    provision-regionkey.py on one that predates the key; both run it under
    the root token, which is what enabling an engine and writing a policy
    need.
    """
    h = n.h
    name = n.regionkey_name
    if not bao(
        n, "secrets", "enable", "-path=transit", "transit", stdout="devnull", stderr="devnull"
    ).ok:
        h.say("  transit engine already enabled")

    # aes256-gcm96 with derived keys: Ingot passes each object's own context to
    # encrypt and decrypt, so one region key produces a distinct key per object
    # and the ciphertexts cannot be moved between them.
    if bao(n, "read", f"transit/keys/{name}", stdout="devnull", stderr="devnull").ok:
        h.say(f"  transit key {name} already exists")
    else:
        if not bao(
            n,
            "write",
            f"transit/keys/{name}",
            "type=aes256-gcm96",
            "derived=true",
            stdout="devnull",
            stderr="pass",
        ).ok:
            raise Die(f"could not create transit/keys/{name}")
        h.say(f"  transit key {name} created")

    # Wrap and unwrap under this one key, and nothing else. Reading the key
    # material is not on the list, so a copy of the token lifted out of Ingot's
    # config wraps and unwraps against this node's OpenBao while it is running
    # and is worth nothing once the node is out of service.
    _exited(
        bao(
            n,
            "policy",
            "write",
            "ingot-regionkey",
            "-",
            input=regionkey_policy(name),
            stdout="devnull",
            stderr="pass",
        ),
        "bao policy write ingot-regionkey",
    )

    # No -no-default-policy: renew-self and lookup-self come from `default`,
    # which is how the host token renews as well.
    #
    # Orphan, so revoking the root token later does not take Ingot's writes
    # with it. Periodic, so it renews forever; every reconcile pass renews it,
    # which is every five minutes, because nothing inside the running Ingot
    # keeps its lease alive yet.
    #
    # Minted on every run, unlike everything above it. This is the path back
    # from a revoked or lapsed token, and a re-run that kept the dead one would
    # report success and leave Ingot unable to write an object.
    result = bao(
        n,
        "token",
        "create",
        "-policy=ingot-regionkey",
        "-orphan",
        "-period=72h",
        "-field=token",
        stderr="pass",
    )
    if not result.ok:
        raise Die("could not create the ingot-regionkey token")
    token = result.out

    # patch where the path exists, so Ingot's key, DID and hilt proof survive;
    # put where it does not, because patch fails on a missing path and on a new
    # node this runs before keygen creates it. Over stdin either way: on the
    # command line the token would be in the container's argv.
    if bao_path_exists(n, "ingot"):
        if not bao(
            n,
            "kv",
            "patch",
            f"-mount={BAO_MOUNT}",
            "ingot",
            "regionkey_token=-",
            input=f"{token}\n",
            stdout="devnull",
            stderr="pass",
        ).ok:
            raise Die(f"could not write {BAO_MOUNT}/ingot#regionkey_token")
    elif not bao(
        n,
        "kv",
        "put",
        f"-mount={BAO_MOUNT}",
        "ingot",
        "regionkey_token=-",
        input=f"{token}\n",
        stdout="devnull",
        stderr="pass",
    ).ok:
        raise Die(f"could not create {BAO_MOUNT}/ingot")
    del token
    h.say("  ingot#regionkey_token written")
    mark_openbao_written(n)


# --- Secrets -------------------------------------------------------------------


def bao_get(n: Node, path: str, field: str) -> str:
    """Read one field.

    Missing paths and missing fields both fail loudly rather than rendering an
    empty string into a config file.
    """
    result = bao(n, "kv", "get", f"-mount={BAO_MOUNT}", f"-field={field}", path, stderr="devnull")
    if not result.ok:
        raise Die(f"OpenBao has no {BAO_MOUNT}/{path}#{field}")
    value = result.out
    if not value:
        raise Die(f"OpenBao returned an empty value for {BAO_MOUNT}/{path}#{field}")
    return value


def bao_has(n: Node, path: str, field: str) -> bool:
    return bao(
        n,
        "kv",
        "get",
        f"-mount={BAO_MOUNT}",
        f"-field={field}",
        path,
        stdout="devnull",
        stderr="devnull",
    ).ok


def bao_path_exists(n: Node, path: str) -> bool:
    return bao(n, "kv", "get", f"-mount={BAO_MOUNT}", path, stdout="devnull", stderr="devnull").ok


def _check_pairs(name: str, path: str, pairs: tuple[str, ...]) -> None:
    if len(pairs) < 2 or len(pairs) % 2 != 0:
        raise Die(f"{name} {path}: expected field/value pairs, got {len(pairs)} arguments")


def bao_put_if_absent(n: Node, path: str, *pairs: str) -> None:
    """Write field/value pairs in a single OpenBao write, only if the first field is not there.

    Key generation runs on every provision, and a second run must not mint a
    new identity for a node that is already registered with central.

    The whole group lands or none of it does, because a key and the metadata
    that names it are useless apart. A Piri key written without its DID leaves
    a node that cannot be provisioned and cannot be retried either: the next
    run finds the key, refuses to mint a second identity, and has nothing to
    derive the DID from. The first field is the one that is looked up, so pass
    the key itself first and its metadata after it.
    """
    _check_pairs("bao_put_if_absent", path, pairs)
    field = pairs[0]
    if bao_has(n, path, field):
        n.h.say(f"  {path}#{field} already set, keeping it")
        return
    bao_write_fields(n, path, *pairs)


def prompt_secret(
    n: Node, path: str, field: str, description: str, reader: SecretReader | None = None
) -> None:
    """Ask the operator for a secret OpenBao lacks, without echoing it, and store it.

    A secret already stored is kept and not asked for, so a provisioning
    script that failed halfway can be re-run. reader reads the operator's
    answer; read_secret by default.
    """
    h = n.h
    if bao_has(n, path, field):
        h.say(f"  {description} already stored")
        return
    value = _reader(reader)(h, f"  {description}: ")
    h.say("")
    if not value:
        raise Die(f"no value given for {description}")
    bao_put_if_absent(n, path, field, value)


def bao_replace_fields(n: Node, path: str, *pairs: str) -> None:
    """Write field/value pairs unconditionally, overwriting any that are already there.

    For rotating a value bao_put_if_absent would otherwise leave alone, such
    as a delegation whose audience has changed underneath it.
    """
    _check_pairs("bao_replace_fields", path, pairs)
    bao_write_fields(n, path, *pairs)


def bao_write_fields(n: Node, path: str, *pairs: str) -> None:
    """The write both functions above share, in a single OpenBao write.

    The whole group lands or none of it does, because a value and the metadata
    that names it are useless apart.

    patch adds fields, put replaces the whole data map. Which one is correct
    depends on whether the path is there at all, so this asks rather than
    trying patch and falling back: a patch that failed for any other reason
    would send a put at a populated path and delete every field already on it.

    The values go in over stdin as one JSON object. On the command line they
    would be in the container's argv, which every user on the box can read.
    """
    try:
        encoded = bao_fields_json(*pairs)
    except UnicodeError:
        raise Die(f"could not encode the fields for {BAO_MOUNT}/{path}") from None

    fields = bao_field_names(*pairs)
    if bao_path_exists(n, path):
        if not bao(
            n,
            "kv",
            "patch",
            f"-mount={BAO_MOUNT}",
            path,
            "-",
            input=f"{encoded}\n",
            stdout="devnull",
            stderr="pass",
        ).ok:
            raise Die(f"could not add {fields} to {BAO_MOUNT}/{path}")
    elif not bao(
        n,
        "kv",
        "put",
        f"-mount={BAO_MOUNT}",
        path,
        "-",
        input=f"{encoded}\n",
        stdout="devnull",
        stderr="pass",
    ).ok:
        raise Die(f"could not create {BAO_MOUNT}/{path}")
    n.h.say(f"  {path}#{fields} written")
    mark_openbao_written(n)


def _utf8(text: str) -> str:
    """text as strict UTF-8 would decode its bytes: raises UnicodeError on bytes that are not."""
    return text.encode(ENCODING, ERRORS).decode(ENCODING)


def bao_fields_json(*pairs: str) -> str:
    """Encode field/value pairs as a JSON object, as python3's json.dump wrote it.

    Raises UnicodeError on a name or value that is not UTF-8, where the bash
    version's decode failed.
    """
    names = [_utf8(name) for name in pairs[0::2]]
    values = [_utf8(value) for value in pairs[1::2]]
    return json.dumps(dict(zip(names, values, strict=False)))


def bao_field_names(*pairs: str) -> str:
    """The field names of field/value pairs, comma separated."""
    return ",".join(pairs[0::2])


# --- Snapshots -----------------------------------------------------------------


def mark_openbao_written(n: Node) -> None:
    """Leave the marker that turns into a snapshot at the end of the script that wrote.

    Raft snapshots follow writes. The snapshot job removes the marker only
    after an upload succeeds and sets it after any run that fails, so a failed
    snapshot is retried on the next reconcile pass rather than waiting for the
    daily run.
    """
    n.h.files.touch(f"{n.state_dir}/openbao-snapshot-pending")


def request_openbao_snapshot(n: Node) -> None:
    """Start a snapshot in the background when something wrote to OpenBao since the last one.

    --no-block, because the caller is a deploy or a provisioning run that has
    no reason to wait on S3. Only where the timer is enabled: that is what
    provision-backups.py does once the node holds a working backup key, and
    before then there is nothing to upload with.
    """
    h = n.h
    if not h.files.exists(f"{n.state_dir}/openbao-snapshot-pending"):
        return
    if not node.node_takes_backups(n):
        return
    if not h.run(
        "systemctl", "is-enabled", "--quiet", SNAPSHOT_TIMER, stdout="pass", stderr="devnull"
    ).ok:
        return

    h.say("  OpenBao changed since its last snapshot; starting one")
    if not h.run(
        "systemctl", "start", "--no-block", SNAPSHOT_SERVICE, stdout="pass", stderr="pass"
    ).ok:
        h.say(f"  WARNING: could not start {SNAPSHOT_SERVICE}; the next reconcile pass retries")


def stamp_openbao_snapshot_success(n: Node) -> None:
    """Stamp an OpenBao snapshot that reached the backup target.

    The deadman for backups, in the same shape as the deploy stamp: a snapshot
    job that fails, or a timer that stops firing, leaves the value to age.
    """
    h = n.h
    h.files.make_dirs(n.metrics_dir)
    h.files.write(
        f"{n.metrics_dir}/openbao-snapshot.prom",
        "# HELP openbao_snapshot_last_success_timestamp Unix time of the last OpenBao raft"
        " snapshot uploaded to the backup target.\n"
        "# TYPE openbao_snapshot_last_success_timestamp gauge\n"
        f"openbao_snapshot_last_success_timestamp {h.now()}\n",
        0o644,
    )


# --- Restoring -----------------------------------------------------------------


def pause_node_timers(n: Node) -> list[str]:
    """Disable the node's timers and wait for a deploy in flight; return the timers disabled.

    So nothing resets the checkout, writes to OpenBao or snapshots it while
    its store is replaced. Nothing re-enables them: the operator does, once the
    node checks out.
    """
    h = n.h
    paused: list[str] = []
    for timer in ("filone-reconcile.timer", SNAPSHOT_TIMER, "filone-seal-token-renew.timer"):
        if not h.run(
            "systemctl", "is-enabled", "--quiet", timer, stdout="pass", stderr="devnull"
        ).ok:
            continue
        if not h.run("systemctl", "disable", "--now", timer, stdout="devnull", stderr="devnull").ok:
            raise Die(f"could not disable {timer}")
        paused.append(timer)
        h.say(f"  disabled {timer}")

    # Disabling a timer leaves a run already in flight alone. A snapshot in
    # flight is stopped, since it only reads. A reconcile pass may be part-way
    # through a deploy, so this waits for it on the deploy lock instead.
    h.run("systemctl", "stop", SNAPSHOT_SERVICE, stdout="pass", stderr="devnull")
    node.take_deploy_lock(n)
    # A failed reconcile pass is retried by systemd, not by its timer, so a
    # retry can still be queued. Stopping the service cancels it. With the lock
    # held, no pass is past the point where it takes the lock, so none is cut
    # off mid-deploy.
    h.run("systemctl", "stop", "filone-reconcile.service", stdout="pass", stderr="devnull")
    return paused


def move_bao_store_aside(n: Node, destination: str) -> None:
    """Move the store in <control dir>/openbao to destination, leaving an empty raft directory.

    The empty directory has the store's owner and mode. The caller stops
    OpenBao first, and this refuses while its container is running: on a node
    whose raft directory is a mount point the store is copied, and a copy
    taken while OpenBao writes can hold half of a change. The destination is in
    the control directory; move_dir_aside says how the store gets there.
    """
    if lib.container_running(n.h, BAO_CONTAINER):
        raise Die(f"{BAO_CONTAINER} is running; stop it before moving its store")
    move_dir_aside(n.h, f"{n.control_dir}/openbao", destination)


def is_mount_root(h: Host, path: str) -> bool:
    """Whether a directory is a mount point, such as a ZFS dataset's. filone.node's."""
    return node.is_mount_root(h, path)


def _rename(h: Host, source: str, destination: str) -> None:
    """mv -T, which stopped the script under set -e when the rename failed."""
    try:
        h.files.rename(source, destination)
    except OSError as error:
        raise Die(f"cannot move '{source}' to '{destination}': {error.strerror}") from None


def _install_dir(h: Host, path: str, uid: str, gid: str, mode: str) -> None:
    argv = ("install", "-d", "-o", uid, "-g", gid, "-m", mode, h.files.path(path))
    _exited(h.run(*argv, stdout="pass", stderr="pass"), f"install -d {path}")


def _copy_into(h: Host, source: str, destination: str) -> bool:
    """cp -a <source>/. <destination>/: owners, modes, times, links and all."""
    return h.run(
        "cp",
        "-a",
        "--",
        f"{h.files.path(source)}/.",
        f"{h.files.path(destination)}/",
        stdout="pass",
        stderr="pass",
    ).ok


def move_dir_aside(h: Host, directory: str, destination: str) -> None:
    """Move directory to destination and leave an empty directory with its owner and mode.

    destination must not exist yet and sits on the filesystem of directory's
    parent.

    Where directory is on its parent's filesystem, as on the cloud nodes and
    staging, the move is a rename and cannot leave half a directory behind. A
    mount point, as control/openbao is on prod/us-east-2, cannot be renamed:
    Linux refuses with EBUSY. Its contents are copied to destination instead
    and deleted from directory only once the copy is complete, so a failure
    leaves directory as it was. directory stays the mount point.

    Owner and mode come from stat and go to install, and the copy is cp -a, so
    whatever OpenBao's container user owns keeps that owner.
    """
    if h.files.exists(destination):
        raise Die(f"{destination} exists already")
    stat = h.run("stat", "-c", "%u %g %a", h.files.path(directory), stderr="pass")
    words = stat.out.split()
    if not stat.ok or len(words) < 3:
        # bash's `read` found nothing to read, and set -e stopped the script.
        raise Die(f"could not read the owner and mode of {directory}")
    uid, gid, mode = words[0], words[1], words[2]

    if not is_mount_root(h, directory):
        _rename(h, directory, destination)
        _install_dir(h, directory, uid, gid, mode)
        return

    _install_dir(h, destination, uid, gid, mode)
    if not _copy_into(h, directory, destination):
        h.files.remove_tree(destination)
        raise Die(f"could not copy {directory} to {destination}; {directory} is unchanged")
    try:
        for name in h.files.listdir(directory):
            h.files.remove_tree(f"{directory}/{name}")
    except OSError:
        raise Die(
            f"copied {directory} to {destination} but could not empty {directory};"
            f" the full copy is in {destination}"
        ) from None


def move_dir_back(h: Host, directory: str, aside: str, displaced: str) -> None:
    """Put back what move_dir_aside moved.

    directory's contents now go to displaced, which must not exist yet, and
    the directory at aside becomes directory again.

    Two renames where directory is on its parent's filesystem. Where it is a
    mount point, directory is moved aside by move_dir_aside, aside's contents
    are copied into it, and aside is then renamed <aside>.rolled-back, so
    nothing is deleted and a second run finds no aside to put back.
    """
    if not h.files.is_dir(aside):
        raise Die(f"{aside} is not a directory")
    if h.files.exists(displaced):
        raise Die(f"{displaced} exists already")
    if not is_mount_root(h, directory):
        _rename(h, directory, displaced)
        _rename(h, aside, directory)
        return
    move_dir_aside(h, directory, displaced)
    if not _copy_into(h, aside, directory):
        raise Die(
            f"could not copy {aside} into {directory}. {aside} still holds the store moved"
            " aside, and\n"
            f"       {displaced} the one {directory} held"
        )
    _rename(h, aside, f"{aside}.rolled-back")


def restore_bao_snapshot(n: Node, container: str, snapshot_name: str) -> None:
    """Initialise the empty store in a running OpenBao container and restore a snapshot over it.

    Waits until the snapshot's store is the one answering. The snapshot file
    has to be in the container's /openbao/logs.

    OpenBao restores only into an initialised, unsealed server and only under
    a root token, so this initialises one that exists for the restore alone.
    Its recovery key and root token are never printed or stored: the restore
    replaces the store they belong to, and from then on the valid root token is
    the one in 1Password that was valid when the snapshot was taken.
    """
    h = n.h
    init = h.run(
        "docker",
        "exec",
        "-i",
        "-e",
        "BAO_ADDR=http://127.0.0.1:8200",
        container,
        "bao",
        "operator",
        "init",
        "-recovery-shares=1",
        "-recovery-threshold=1",
        "-format=json",
        stderr="pass",
    )
    if not init.ok:
        raise Die(f"could not initialise the empty OpenBao in {container}")
    throwaway_root = _field_of(
        h, init.out, ("root_token",), "the init response carries no root_token"
    )
    if throwaway_root is None:
        raise Die(f"could not read the root token of the store just initialised in {container}")
    del init

    if not wait_for_bao_unsealed(h, container):
        raise Die(
            f"the empty store in {container} did not unseal. The seal token cannot reach\n"
            f"       or use central's transit key; 'docker logs {container}' says which."
        )

    if not bao_in(
        n,
        container,
        "operator",
        "raft",
        "snapshot",
        "restore",
        "-force",
        f"/openbao/logs/{snapshot_name}",
        token=throwaway_root,
        stdout="devnull",
        stderr="pass",
    ).ok:
        raise Die(f"OpenBao in {container} refused the snapshot {snapshot_name}")

    # Unsealed alone does not show the restore took: the store initialised
    # above was unsealed too. That store's root token is unknown to the
    # snapshot's, so an unsealed server that rejects it is serving the
    # snapshot.
    if not wait_for_snapshot_store(n, container, throwaway_root):
        h.say(f"  {container} has not unsealed the restored store yet; restarting it once")
        if not h.run("docker", "restart", container, stdout="devnull", stderr="pass").ok:
            raise Die(f"could not restart {container}")
        if not wait_for_snapshot_store(n, container, throwaway_root):
            region = n.var("REGION_LABEL")
            raise Die(
                f"{container} took the snapshot but did not unseal it. The snapshot's root key\n"
                f"       is wrapped by central's appliance-unseal-{region} key, so either that\n"
                "       key's min_decryption_version is now above the version that wrapped it, or\n"
                f"       the seal token cannot use the key. 'docker logs {container}' says which."
            )
    del throwaway_root


def wait_for_bao_unsealed(
    h: Host, container: str, tries: int = WAIT_TRIES, interval: float = WAIT_INTERVAL
) -> bool:
    """Wait up to a minute for the OpenBao in a container to report unsealed."""
    for _ in range(tries):
        if _bao_status(h, container).ok:
            return True
        h.sleep(interval)
    return False


def wait_for_snapshot_store(
    n: Node,
    container: str,
    replaced_token: str,
    tries: int = WAIT_TRIES,
    interval: float = WAIT_INTERVAL,
) -> bool:
    """Wait up to a minute for the OpenBao in a container to be unsealed and reject a token.

    The token is the one of the store it served before the restore.
    """
    for _ in range(tries):
        if _bao_status(n.h, container).ok and bao_rejects_token(n, container, replaced_token) == 0:
            return True
        n.h.sleep(interval)
    return False


def bao_rejects_token(n: Node, container: str, token: str) -> int:
    """Whether the OpenBao in a container answers a token with permission denied.

    0 when it does, 1 when it accepts the token, and 2 on any other answer,
    such as a sealed or unreachable server, which says nothing about the token.
    """
    result = bao_in(n, container, "token", "lookup", token=token, stderr="stdout")
    if result.ok:
        return 1
    if "Code: 403" in result.stdout:
        return 0
    return 2
