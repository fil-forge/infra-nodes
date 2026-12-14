"""The node's own OpenBao: starting it, running its CLI, the tokens it holds,
the secrets it stores and the snapshots taken of it. The Python form of
lib/openbao.sh.
"""

from __future__ import annotations

from filone.node import BAO_CONTAINER, BAO_MOUNT, BAO_TOKEN_FILE, Node
from filone.system import Die, Result, Stream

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


def bao_is_unsealed(n: Node) -> bool:
    """`bao status` exits 0 unsealed, 2 sealed, 1 unreachable, and needs no token."""
    return n.h.run(
        "docker",
        "exec",
        "-i",
        "-e",
        "BAO_ADDR=http://127.0.0.1:8200",
        BAO_CONTAINER,
        "bao",
        "status",
        stdout="devnull",
        stderr="devnull",
    ).ok


# --- Secrets -------------------------------------------------------------------


def bao_get(n: Node, path: str, field: str) -> str:
    """Read one field. A missing path, field or value stops the script."""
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
