"""The rest of lib.sh: rendering, compose, change detection, Caddy and Alloy,
Piri, the apps, health, backups, metrics and the status document.

Everything here assumes root on the node: the secrets tmpfs is 0700 root, the
seal token file is 0400 root, and the docker socket is root's.
"""

from __future__ import annotations

import base64
import binascii
import calendar
import contextlib
import hashlib
import json
import os
import re
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass

from filone import node as node_mod
from filone import openbao
from filone.node import BAO_MOUNT, Node
from filone.system import Die, Host, Result, Stream, split_lines

# A project's compose function: compose_platform, compose_apps, or a script's
# own such as deploy-import's. Called as compose(n, *args, stdout=..., ...).
Compose = Callable[..., Result]


def _or_echo(result: Result, fallback: str) -> str:
    """$(cmd || echo fallback): what cmd printed, and fallback after it when it failed."""
    if result.ok:
        return result.out
    return (result.stdout + fallback + "\n").rstrip("\n")


def _seconds(value: float) -> str:
    return str(int(value)) if value == int(value) else str(value)


def _version_key(name: str) -> tuple[str, int]:
    """sort -V for names of the form <prefix> or <prefix>-<n>."""
    prefix, _, number = name.rpartition("-")
    if prefix and number.isdigit():
        return (prefix, int(number))
    return (name, -1)


# --- Volumes and secrets -------------------------------------------------------


def create_volume_dirs(n: Node, project_dir: str) -> None:
    """Create the bind sources a compose project keeps on the control and data volumes.

    compose.yml sets create_host_path: false on them, so Docker no longer
    creates a missing one. Only under a mounted volume, so nothing lands on the
    root disk. Never a Piri's data directory: provision-apps creates those on an
    empty volume only, and a missing one means the Piri's data is gone, which an
    empty directory would hide.
    """
    h = n.h
    roots = [f"{root}/" for root in (n.control_dir, n.data_dir) if node_mod.is_mounted(h, root)]
    if not roots:
        return
    failed = f"could not read the bind mounts in {project_dir}/compose.yml"
    result = h.run(
        "docker",
        "compose",
        "--project-directory",
        h.files.path(project_dir),
        "config",
        "--no-interpolate",
        "--format",
        "json",
        stderr="pass",
    )
    if not result.ok:
        raise Die(failed)
    try:
        services = json.loads(result.stdout)["services"]
        dirs: list[str] = []
        for service in services.values():
            for volume in service.get("volumes") or []:
                if volume.get("type") != "bind" or volume.get("target") == "/data/piri":
                    continue
                source = volume.get("source")
                # jq's startswith refuses anything but a string.
                if not isinstance(source, str):
                    raise TypeError(source)
                if any(source.startswith(root) for root in roots):
                    dirs.append(source)
    except (ValueError, KeyError, TypeError, AttributeError):
        raise Die(failed) from None
    for directory in dirs:
        h.files.make_dirs(directory)


def require_apps_secrets(n: Node) -> None:
    """Refuse an apps deploy while OpenBao lacks a secret provision-apps asks for.

    The chain.love token, and on a node whose Piris use object storage its
    credentials. A store restored from a snapshot taken before provision-apps
    ran holds none of them.
    """
    names = ["chain_rpc_token"]
    if node_mod.piri_uses_s3(n):
        names += ["piri_s3_access_key_id", "piri_s3_secret_access_key"]
    for name in names:
        if not openbao.bao_has(n, "external", name):
            raise Die(
                f"OpenBao has no {BAO_MOUNT}/external#{name}. Run provision-apps.py,\n"
                "       which asks for it."
            )


_TEMPLATE_NAME = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}")


def render_template(h: Host, template: str, destination: str) -> bool:
    """Substitute ${NAME} in a template from the environment into a 0400 file.

    True when the destination changed, False when it already held the result,
    so the caller can restart only what changed.

    Only the exact form ${NAME} is replaced; a bare $ is left alone, and a
    name with no value in the environment (h.env, what bash exported) is an
    error rather than an empty string, because an empty password renders a
    config that starts and then fails somewhere far away. Never an eval'd
    heredoc, which would let a `$(...)` inside a secret run as root.
    """
    if not h.files.is_readable(template):
        raise Die(f"no template at {template}")
    try:
        # Read as Python's open() in text mode read it: universal newlines.
        text = h.files.read_text(template).replace("\r\n", "\n").replace("\r", "\n")
    except OSError:
        raise Die(f"rendering {template} failed") from None
    missing: list[str] = []

    def substitute(match: re.Match[str]) -> str:
        name = match.group(1)
        if name not in h.env:
            missing.append(name)
            return ""
        return h.env[name]

    rendered = _TEMPLATE_NAME.sub(substitute, text)
    if missing:
        h.warn("unset in the environment: " + ", ".join(sorted(set(missing))))
        raise Die(f"rendering {template} failed")
    return _write_secret(h, destination, rendered)


def write_secret_file(h: Host, destination: str, content: str) -> bool:
    """Write a literal secret into the tmpfs at 0400; True when it changed."""
    return _write_secret(h, destination, content)


def _write_secret(h: Host, destination: str, content: str) -> bool:
    # Compare before replacing, so the caller can restart only what changed.
    # Files.write creates the file 0400 before any byte reaches it and renames
    # it into place, so a failed write leaves the old file.
    try:
        return h.files.write_if_changed(destination, content, 0o400)
    except OSError:
        raise Die(f"could not write {destination}") from None


def piri_wallet_hex(raw_key: str) -> str:
    """Piri's --wallet-file content for a raw hex key.

    Not a private key: a hex-encoded Filecoin keystore record,
    {"Type":"delegated","PrivateKey":"<base64 raw key>"}, hex again on the
    outside. Piri reads the file, hex-decodes it and unmarshals the JSON.
    OpenBao holds the bare key, so the wrapping happens here, in process, so
    the key never reaches an argv.
    """
    try:
        raw = binascii.unhexlify(raw_key.strip())
    except (binascii.Error, ValueError):
        # The bash version's python3 died with a traceback here.
        raise Die("the Piri owner wallet key in OpenBao is not hex") from None
    record = json.dumps(
        {"Type": "delegated", "PrivateKey": base64.b64encode(raw).decode()},
        separators=(",", ":"),
    )
    return binascii.hexlify(record.encode()).decode()


# --- Compose -------------------------------------------------------------------


def compose_platform(
    n: Node,
    *args: str,
    input: str | None = None,
    stdout: Stream = "capture",
    stderr: Stream = "capture",
    extra_env: Mapping[str, str] | None = None,
    timeout: float | None = None,
) -> Result:
    """docker compose on the platform project.

    The seal token is in an env file of its own because of the order things
    come up in: OpenBao needs it before OpenBao can answer, and everything in
    platform.env is read out of OpenBao.
    """
    p = n.h.files.path
    return n.h.run(
        "docker",
        "compose",
        "--project-directory",
        p(f"{n.node_dir}/platform"),
        "-p",
        "filone-platform",
        "--env-file",
        p(f"{n.node_dir}/node.env"),
        "--env-file",
        p(f"{n.node_dir}/platform/versions.env"),
        "--env-file",
        p(f"{n.secrets_dir}/openbao.env"),
        "--env-file",
        p(f"{n.secrets_dir}/platform.env"),
        *args,
        input=input,
        stdout=stdout,
        stderr=stderr,
        extra_env=extra_env,
        timeout=timeout,
    )


def compose_apps(
    n: Node,
    *args: str,
    input: str | None = None,
    stdout: Stream = "capture",
    stderr: Stream = "capture",
    extra_env: Mapping[str, str] | None = None,
    timeout: float | None = None,
) -> Result:
    """docker compose on the apps project."""
    p = n.h.files.path
    return n.h.run(
        "docker",
        "compose",
        "--project-directory",
        p(f"{n.node_dir}/apps"),
        "-p",
        "filone-apps",
        "--env-file",
        p(f"{n.node_dir}/node.env"),
        "--env-file",
        p(f"{n.node_dir}/apps/versions.env"),
        "--env-file",
        p(f"{n.secrets_dir}/apps.env"),
        *args,
        input=input,
        stdout=stdout,
        stderr=stderr,
        extra_env=extra_env,
        timeout=timeout,
    )


def _uninterpolated(n: Node, project: str, *args: str) -> Result:
    """docker compose config --no-interpolate on a project, which needs no env file."""
    return n.h.run(
        "docker",
        "compose",
        "--project-directory",
        n.h.files.path(f"{n.node_dir}/{project}"),
        "-p",
        f"filone-{project}",
        "config",
        "--no-interpolate",
        *args,
        stderr="pass",
    )


def stopped_services(n: Node, project: str, *services: str) -> list[str]:
    """The services of a compose project that should be running and are not.

    One item a line, `<service> <state>`. The state is Docker's (exited,
    created, paused, dead), or `missing` for a service with no container at
    all. A container Docker is restarting counts as running: starting it again
    would change nothing. A one-shot service, one whose restart policy is "no"
    or unset, such as postgres-init, is left out, since exiting is its job.

    The definition is read without interpolation and the containers by their
    compose labels, so it answers before the project's env files exist and for
    services that set no container_name. With service names, only those are
    checked.
    """
    h = n.h
    definition = _uninterpolated(n, project, "--format", "json")
    if not definition.ok:
        raise Die(f"could not read nodes/{n.name}/{project}/compose.yml")
    listed = h.run(
        "docker",
        "ps",
        "-a",
        "--filter",
        f"label=com.docker.compose.project=filone-{project}",
        "--filter",
        "label=com.docker.compose.oneoff=False",
        "--format",
        '{{.Label "com.docker.compose.service"}} {{.State}}',
        stderr="pass",
    )
    if not listed.ok:
        raise Die(f"could not list the filone-{project} containers")
    try:
        defined = json.loads(definition.stdout)["services"]
    except (ValueError, KeyError, TypeError):
        raise Die(f"could not read nodes/{n.name}/{project}/compose.yml") from None
    up = ("running", "restarting")
    states: dict[str, str] = {}
    for line in listed.out.splitlines():
        name, _, state = line.partition(" ")
        if states.get(name) not in up:
            states[name] = state
    stopped = []
    for name in services or sorted(defined):
        if name not in defined:
            # The bash version's python3 died with a KeyError here.
            raise Die(f"nodes/{n.name}/{project}/compose.yml defines no service {name}")
        if defined[name].get("restart", "no") == "no":
            continue
        state = states.get(name, "missing")
        if state not in up:
            stopped.append(f"{name} {state}")
    return stopped


# --- Change detection ----------------------------------------------------------


def compose_config_hash(n: Node, compose: Compose, service: str = "", scope: str = "") -> str:
    """The project's fully resolved definition and the committed files it bind-mounts, hashed.

    An edit to node.env changes a service's environment or its command without
    changing any rendered file, and an edit to the Caddyfile or to Piri's
    entrypoint changes neither: compose resolves a bind mount to a path and
    never looks at what is behind it, so a definition-only hash reads those
    edits as no change, the deploy picks --no-recreate, and the container
    keeps serving its old configuration while the hash is recorded as applied.

    Only bind sources under the node directory are read. That is where the
    committed files live. A bind-mounted directory, such as Alloy's config
    directory, counts with every file under it. The rendered secrets on the
    tmpfs are already covered by what render_template and write_secret_file
    return, and the data volumes are not configuration.

    With a service name, that service's definition is hashed together with the
    top-level networks, volumes, secrets and configs it references. Those live
    outside the service block, so a change to one of them would otherwise read
    as no change to any service. Without one, the whole project's definition
    is hashed.

    With scope "definition", the bind-mounted files are left out, so the hash
    changes only when the service definition itself does.

    The same sha256 the bash version's python3 printed for the same input.
    """
    h = n.h
    result = compose(n, "config", "--format", "json", stderr="pass")
    try:
        if not result.ok:
            raise ValueError(result.status)
        document = json.loads(result.stdout)

        def referenced(definition: dict) -> dict:
            keys = {
                "networks": list(definition.get("networks") or {}),
                "volumes": [
                    v["source"]
                    for v in definition.get("volumes") or []
                    if isinstance(v, dict) and v.get("type") == "volume"
                ],
                "secrets": [
                    s["source"] for s in definition.get("secrets") or [] if isinstance(s, dict)
                ],
                "configs": [
                    c["source"] for c in definition.get("configs") or [] if isinstance(c, dict)
                ],
            }
            return {
                kind: {key: (document.get(kind) or {}).get(key) for key in names}
                for kind, names in keys.items()
                if names
            }

        if service:
            services = {service: document["services"][service]}
            config = {"service": services[service], "referenced": referenced(services[service])}
        else:
            services = document.get("services", {})
            config = document
    except (ValueError, KeyError, TypeError, AttributeError):
        # The bash version's python3 died with a traceback here.
        raise Die(
            f"could not hash the compose definition{' of ' + service if service else ''}"
        ) from None

    # Paths are resolved on the real filesystem and named in the hash as the
    # node names them, which on a node is the same thing.
    root = _real(h, n.node_dir) + os.sep
    mounted: dict[str, str] = {}
    for name in sorted(services) if scope != "definition" else []:
        for volume in services[name].get("volumes") or []:
            if not isinstance(volume, dict) or volume.get("type") != "bind":
                continue
            source = volume.get("source")
            if not source:
                continue
            resolved = _real(h, source)
            if not resolved.startswith(root):
                continue
            real = h.files.path(resolved)
            if os.path.isdir(real):
                files = sorted(
                    os.path.join(directory, file)
                    for directory, _, names in os.walk(real)
                    for file in names
                )
            else:
                files = [real]
            for path in files:
                if not os.path.isfile(path):
                    continue
                digest = hashlib.sha256(h.files.read_bytes(path)).hexdigest()
                mounted[_unmapped(h, path)] = digest

    payload = {"config": config, "mounted": mounted}
    return hashlib.sha256(json.dumps(payload, sort_keys=True).encode()).hexdigest()


def _real(h: Host, path: str) -> str:
    """os.path.realpath of a node path, named as the node names it."""
    return _unmapped(h, os.path.realpath(h.files.path(path)))


def _unmapped(h: Host, real: str) -> str:
    if h.files.root == "/":
        return real
    root = os.path.realpath(h.files.root)
    if real == root:
        return "/"
    if real.startswith(root + "/"):
        return real[len(root) :]
    return real


def config_changed(n: Node, name: str, current: str) -> bool:
    """Whether a hash differs from the one the last successful deploy recorded under name.

    A name nothing has recorded yet counts as changed.
    """
    previous = n.h.files.read_or(f"{n.state_dir}/{name}.sha256").rstrip("\n")
    return current != previous


def config_hash_record(n: Node, name: str, value: str) -> None:
    n.h.files.write(f"{n.state_dir}/{name}.sha256", f"{value}\n", 0o644)


def forget_hash_on_change(n: Node, name: str, changed: bool) -> bool:
    """Forget the hash recorded under name when a render reported a change.

    Called with what write_secret_file or render_template returned:
    `forget_hash_on_change(n, name, render_template(...))`. Rendering compares
    by content, so a run that writes a new file and then dies before its
    service is recreated would read that file as unchanged on the next pass and
    keep the old container. With the hash gone, config_changed keeps the
    service marked changed until a run records it healthy. Returns changed, and
    stops the run when the hash cannot be removed, since a changed render would
    then read as unchanged.
    """
    if not changed:
        return False
    path = f"{n.state_dir}/{name}.sha256"
    try:
        n.h.files.remove(path)
    except OSError:
        raise Die(f"could not forget the recorded hash {path}") from None
    return True


def image_differs(n: Node, compose: Compose, service: str) -> bool:
    """Whether a service's container runs another image than the one its tag now names.

    A moving tag resolving to a new digest is invisible to compose, which
    compares the tag string, so the running image id is compared against the
    pulled one. A service with no container yet counts as different: it has to
    be created.
    """
    h = n.h
    listed = compose(n, "ps", "-aq", service, stderr="devnull")
    container = listed.stdout.split("\n", 1)[0]
    if not container:
        return True
    # As in bash, a definition that cannot be read leaves the image empty, and
    # Docker then knows no such image.
    image = ""
    defined = compose(n, "config", "--format", "json", stderr="pass")
    with contextlib.suppress(ValueError, KeyError, TypeError):
        image = str(json.loads(defined.stdout)["services"][service]["image"])
    running = _or_echo(
        h.run("docker", "inspect", "-f", "{{.Image}}", container, stderr="devnull"), "none"
    )
    desired = _or_echo(
        h.run("docker", "image", "inspect", "-f", "{{.Id}}", image, stderr="devnull"), "unknown"
    )
    return running != desired


# --- Caddy ---------------------------------------------------------------------


def caddy_only_caddyfile_changed(n: Node) -> bool:
    """Whether the platform's Caddy changed in its Caddyfile alone.

    Same image, same definition as the last deploy recorded under
    platform-caddy-definition. Such a change, like the site block for a new
    Piri, is applied by reload_caddy without a restart. A Caddy that has never
    recorded a definition is not one, and neither is a stopped Caddy, which has
    nothing to reload into and needs the recreate that starts it.
    """
    return (
        bool(compose_platform(n, "ps", "-q", "caddy", stderr="pass").out)
        and not image_differs(n, compose_platform, "caddy")
        and not config_changed(
            n,
            "platform-caddy-definition",
            compose_config_hash(n, compose_platform, "caddy", "definition"),
        )
    )


def reload_caddy(n: Node) -> None:
    """Load the checkout's Caddyfile into the running Caddy.

    Caddy validates the new config before it swaps it in and keeps serving the
    old one if it is invalid. Sent over stdin rather than read from Caddy's
    bind mount: the mount holds the file the container started with, and the
    checkout replaces the file rather than writing into it, so the mounted
    copy goes stale.
    """
    h = n.h
    container = compose_platform(n, "ps", "-q", "caddy", stderr="pass").out
    if not container:
        raise Die("Caddy is not running, so there is nothing to reload")
    caddyfile = h.files.read_text(f"{n.node_dir}/platform/config/caddy/Caddyfile")
    result = h.run(
        "docker",
        "exec",
        "-i",
        container,
        "sh",
        "-c",
        "cat >/tmp/Caddyfile && caddy reload --config /tmp/Caddyfile --adapter caddyfile",
        input=caddyfile,
        stdout="pass",
        stderr="pass",
    )
    if not result.ok:
        raise Die("Caddy refused the new Caddyfile and kept serving the old one")


# --- Alloy ---------------------------------------------------------------------

# Where the checkout keeps the platform Alloy's config, and where the container
# reads it. compose.yml mounts the directory rather than the file: a single-file
# bind mount keeps the file the container started with after the checkout
# replaces it, so a reload would read the old config.
ALLOY_CONFIG_PATH = "platform/config/alloy/config.alloy"
ALLOY_CONTAINER_CONFIG = "/etc/alloy/config.alloy"

# Run by bash inside the Alloy container. The image has no HTTP client, so the
# request goes through bash's /dev/tcp.
_ALLOY_RELOAD = r"""
    exec 3<>/dev/tcp/127.0.0.1/12345 || exit 1
    printf "POST /-/reload HTTP/1.0\r\nHost: localhost\r\nContent-Length: 0\r\n\r\n" >&3
    cat <&3"""


def alloy_only_config_changed(n: Node) -> bool:
    """Whether the platform's Alloy changed in its config file alone.

    Same image, same definition as the last deploy recorded under
    platform-alloy-definition, and a running container that already sees the
    checkout's file. Such a change is applied by reload_alloy without a
    restart. A stopped Alloy, one that has never recorded a definition, and
    one still on a single-file mount that shows it the old file all need the
    recreate.
    """
    h = n.h
    container = compose_platform(n, "ps", "-q", "alloy", stderr="pass").out
    if not (
        container
        and not image_differs(n, compose_platform, "alloy")
        and not config_changed(
            n,
            "platform-alloy-definition",
            compose_config_hash(n, compose_platform, "alloy", "definition"),
        )
    ):
        return False
    seen = h.run("docker", "exec", container, "cat", ALLOY_CONTAINER_CONFIG, stderr="devnull")
    return seen.ok and h.files.same_content(f"{n.node_dir}/{ALLOY_CONFIG_PATH}", seen.stdout)


def reload_alloy(n: Node) -> bool:
    """Ask the running Alloy to load its config file again, through /-/reload.

    Alloy validates the new config first and keeps running the old one when it
    does not load. False, after printing Alloy's answer, for anything but HTTP
    200: a refused config, a refused connection, or no answer within a minute.
    """
    h = n.h
    container = compose_platform(n, "ps", "-q", "alloy", stderr="pass").out
    if not container:
        h.warn("ERROR: Alloy is not running, so there is nothing to reload")
        return False
    response = h.run(
        "docker", "exec", container, "timeout", "60", "bash", "-c", _ALLOY_RELOAD, stderr="stdout"
    ).out
    status_line = response.split("\n", 1)[0]
    if re.match(r"HTTP/1\.[01] 200", status_line):
        return True
    h.warn(
        "ERROR: Alloy did not load the new config and keeps running the old one.",
        "       Its answer to POST /-/reload:",
    )
    for line in (response or "<none>").replace("\r", "").split("\n"):
        h.warn(f"       {line}")
    return False


# --- Piri ----------------------------------------------------------------------


def piri_services(n: Node) -> list[str]:
    """The Piri services in the node's apps project, in index order.

    piri-0, piri-1 and so on for a node that runs one Piri per storage volume,
    or the single `piri` of a node that has not moved to that layout. Every
    other name a Piri has on the box is derived from its service name:
    container filone-<service>, OpenBao path <service>, and secret files
    <service>.pem and <service>-owner-wallet.hex. Its Postgres database is the
    service name with `_` for `-` (piri_0), so a one-off query does not have
    to quote it.

    Read without interpolation, so it answers before apps.env has been
    rendered: keygen needs the list on a node that has never deployed apps.
    """
    result = _uninterpolated(n, "apps", "--services")
    if not result.ok:
        raise Die(f"could not read the services in nodes/{n.name}/apps/compose.yml")
    services = sorted(
        (s for s in result.out.split("\n") if re.fullmatch(r"piri(-[0-9]+)?", s)),
        key=_version_key,
    )
    if not services:
        raise Die(f"nodes/{n.name}/apps/compose.yml defines no Piri service")
    return services


_NOT_CORE = {"rag-embed", "rag-engine", "import-service", "import-lb", "import-pgbouncer"}


def apps_core_services(n: Node) -> list[str]:
    """The apps project's services other than Bucket Intelligence's and the import service's.

    deploy-rag and deploy-import deploy and wait for those on their own, so a
    deploy that waits on these is never failed by them. Read without
    interpolation, as piri_services does. `config --services` lists a service
    its profile leaves out too, and naming one to `up` would start it.
    """
    result = _uninterpolated(n, "apps", "--services")
    if not result.ok:
        raise Die(f"could not read the services in nodes/{n.name}/apps/compose.yml")
    return [s for s in split_lines(result.out) if s not in _NOT_CORE]


def ensure_app_database(n: Node, service: str) -> None:
    """Create an app's Postgres database if it is missing.

    A new Piri joins a running node with its database created here, so
    compose.yml needs no platform change: a platform deploy stops every app.
    Needs POSTGRES_ADMIN_PASSWORD in h.env. It reaches psql through the
    environment, never as an argument.
    """
    h = n.h
    database = service.replace("-", "_")
    # The name goes into SQL unquoted by psql, so only names of the apps.
    if not re.fullmatch(r"ingot|piri(_[0-9]+)?", database):
        raise Die(f"'{service}' is not an app service name")
    owner = "ingot" if database == "ingot" else "piri"
    # By label rather than through compose_platform: after a reboot reconcile
    # runs the apps deploy alone, and the platform's env files on the tmpfs are
    # gone.
    listed = h.run(
        "docker",
        "ps",
        "-q",
        "--filter",
        "label=com.docker.compose.project=filone-platform",
        "--filter",
        "label=com.docker.compose.service=postgres",
        stderr="pass",
    )
    if not listed.ok:
        # bash's set -e stopped the script here, with no message of its own.
        raise Die("could not list the Postgres container", listed.status)
    container = listed.out
    if not container:
        raise Die("Postgres is not running; deploy the platform first")
    password = h.env.get("POSTGRES_ADMIN_PASSWORD")
    if password is None:
        raise Die("POSTGRES_ADMIN_PASSWORD: unbound variable")
    sql = (
        f'SELECT \'CREATE DATABASE "{database}" OWNER "{owner}"\' WHERE NOT EXISTS '
        f"(SELECT FROM pg_database WHERE datname = '{database}')\n\\gexec\n"
    )
    result = h.run(
        "docker",
        "exec",
        "-i",
        "-e",
        "PGPASSWORD",
        container,
        "psql",
        "-h",
        "127.0.0.1",
        "-U",
        "admin",
        "-d",
        "admin",
        "-v",
        "ON_ERROR_STOP=1",
        "--quiet",
        input=sql,
        extra_env={"PGPASSWORD": password},
        stdout="pass",
        stderr="pass",
    )
    if not result.ok:
        raise Die(f"could not create the {database} database")


def piri_public_url(n: Node, service: str) -> str:
    """The URL a Piri service answers at and registers with sprue.

    A node that runs one Piri per storage volume names them
    piri-<n>.$PIRI_HOSTNAME_SUFFIX; a node with a single `piri` still has one
    PIRI_PUBLIC_URL.
    """
    suffix = n.var("PIRI_HOSTNAME_SUFFIX")
    if suffix:
        return f"https://{service}.{suffix}"
    if service != "piri":
        raise Die(f"nodes/{n.name}/node.env has no PIRI_HOSTNAME_SUFFIX to name {service} by")
    url = n.var("PIRI_PUBLIC_URL")
    if not url:
        raise Die(f"nodes/{n.name}/node.env has no PIRI_PUBLIC_URL")
    return url


_ASCII_LOWER = str.maketrans("ABCDEFGHIJKLMNOPQRSTUVWXYZ", "abcdefghijklmnopqrstuvwxyz")


def piri_did(n: Node, service: str) -> str:
    """The DID a Piri service is known by: the did:web of its public URL.

    Piri derives the same one from the URL it is started with, so this is what
    the registrar and sprue have to hold for it. The key in OpenBao is only
    what the DID's document publishes, and can be replaced without the DID
    changing. A did:web names a host, with the colon before a port
    percent-encoded, so the URL has to be an https URL with no path.
    """
    url = piri_public_url(n, service)
    if not url.startswith("https://"):
        raise Die(
            f"{service} has the public URL {url}, which is not an https URL, so it names no did:web"
        )
    host = url[len("https://") :]
    host = host.removesuffix("/")
    if not host or any(c in host for c in "/?#@"):
        raise Die(
            f"{service} has the public URL {url}, which is more than a host and a port, "
            "so it names no did:web"
        )
    host = host.translate(_ASCII_LOWER)
    if host.endswith(":443"):
        host = host.removesuffix(":443")
    elif ":" in host:
        before, _, after = host.partition(":")
        host = f"{before}%3A{after}"
    return f"did:web:{host}"


def _apps_definition(n: Node) -> dict:
    result = _uninterpolated(n, "apps", "--format", "json")
    if not result.ok:
        raise Die(f"could not read nodes/{n.name}/apps/compose.yml")
    try:
        document = json.loads(result.stdout)
    except ValueError:
        document = None
    return document if isinstance(document, dict) else {}


def piri_data_dir(n: Node, service: str) -> str:
    """The host directory a Piri service mounts at /data/piri, from compose.yml.

    It differs per node: a directory on the shared data disk on staging, one
    on the piri dataset on prod.
    """
    definition = _apps_definition(n)
    try:
        sources = [
            str(volume["source"])
            for volume in definition["services"][service].get("volumes") or []
            if isinstance(volume, dict) and volume.get("target") == "/data/piri"
        ]
    except (KeyError, TypeError, AttributeError):
        raise Die(f"could not read {service}'s volumes from compose.yml") from None
    directory = "\n".join(sources)
    if not directory:
        raise Die(f"{service} in nodes/{n.name}/apps/compose.yml mounts nothing at /data/piri")
    return directory


def write_new_proof_set_markers(n: Node, *services: str) -> None:
    """Allow the next `piri init` of each named Piri with no proof set to create one.

    Writes allow-new-proof-set into its data directory. Every other start runs
    init with --require-existing-proof-set, so this marker is the only way a
    Piri creates a proof set, and provision-apps the only caller. The
    entrypoint deletes the marker once a config names a proof set, and deletes
    and ignores one it finds next to such a config.

    A Piri that already has a config gets no marker: the test is the per-Piri
    form of provision-apps's piri_needs_init. One whose data directory does
    not exist gets none either; deploy-apps leaves an unmounted Piri stopped.

    Owned by root, mode 0644: the containers run as 0:0 (compose.yml's
    x-piri-base), so the entrypoint can delete it from the 0755 root-owned
    data directory.
    """
    h = n.h
    for service in services:
        directory = piri_data_dir(n, service)
        config = f"{directory}/piri-config.toml"
        if h.files.is_file(config) and b"proof_set" in _read_or_empty(h, config):
            continue
        if not h.files.is_dir(directory):
            h.warn(
                f"  {service}: {directory} does not exist, so no permission to create a proof set"
            )
            continue
        try:
            h.files.write(f"{directory}/allow-new-proof-set", "", 0o644)
        except OSError:
            raise Die(f"could not write {directory}/allow-new-proof-set") from None
        h.say(f"  {service}: allowed to create a proof set on its first init")


def _read_or_empty(h: Host, path: str) -> bytes:
    try:
        return h.files.read_bytes(path)
    except OSError:
        return b""


def piri_containers(h: Host) -> list[str]:
    """The Piri containers on this box, in index order.

    Read from Docker rather than from compose, for the reason stop_apps gives.
    """
    result = h.run("docker", "ps", "-a", "--format", "{{.Names}}", stderr="pass")
    if not result.ok:
        raise Die("could not list containers")
    names = [c for c in result.out.split("\n") if re.fullmatch(r"filone-piri(-[0-9]+)?", c)]
    return sorted(names, key=_version_key)


# --- Piri and Ingot ------------------------------------------------------------
#
# The containers a platform deploy has to take down before it touches anything
# underneath them, and bring back once it is done: Ingot and every Piri.
#
# By container name rather than through compose_apps, because the apps project
# takes an --env-file that does not exist until provision-apps has run and
# compose refuses to start without it. A node that has never deployed apps
# still has to be able to deploy the platform.


def container_exists(h: Host, name: str) -> int:
    """0 when the container exists, 1 when Docker says there is none, 2 when it did not answer.

    Typed, so an image or network of the same name does not count. A caller
    that has to act on a container can tell a missing one from a daemon it
    could not reach.
    """
    result = h.run("docker", "inspect", "--type", "container", name, stdout="devnull")
    if result.ok:
        return 0
    if "No such container" in result.stderr:
        return 1
    return 2


def container_running(h: Host, name: str) -> bool:
    result = h.run("docker", "inspect", "-f", "{{.State.Running}}", name, stderr="devnull")
    return result.ok and result.out == "true"


def stop_apps(n: Node) -> bool:
    """Stop Ingot and every running Piri; False when there was nothing to stop.

    Ingot first: it writes through to Piri, so it should not outlive it. The
    answer lets a caller tell a node whose apps it took down from one that has
    never deployed them. Records what it stopped in n.stopped_apps, for
    start_apps.
    """
    h = n.h
    stopped = False
    for container in ["filone-ingot", *piri_containers(h)]:
        if container_running(h, container):
            h.say(f"  stopping {container}")
            if not h.run("docker", "stop", container, stdout="devnull", stderr="pass").ok:
                raise Die(f"could not stop {container}")
            n.stopped_apps.append(container)
            stopped = True
    return stopped


def start_apps(n: Node) -> None:
    """Start again what stop_apps stopped, Piri first.

    The same order in reverse: Ingot started against a Piri that is still
    coming up produces a burst of failures for no reason. Only what stop_apps
    stopped: a Piri that was already down, such as one whose volume is not
    mounted, stays down, and is deploy-apps's to report.
    """
    h = n.h
    order = list(n.stopped_apps)
    if "filone-ingot" in order:
        order.remove("filone-ingot")
    for container in [*order, "filone-ingot"]:
        if container not in n.stopped_apps:
            continue
        h.say(f"  starting {container}")
        if not h.run("docker", "start", container, stdout="devnull", stderr="pass").ok:
            raise Die(f"could not start {container}")


# --- Staging's move to PostgreSQL 18 -------------------------------------------

# Temporary. Remove this, its call in deploy-platform and its tests when the
# Alpine cluster is deleted, as the runbook's last step of the move says;
# docs/decisions/2026-12-staging-postgres-18.md says why it is here. Neither
# path is taken from the environment, which could switch the check off; a test
# sets them on the module.
POSTGRES_18_DIR = "/var/lib/fil-one/postgresql"
POSTGRES_ALPINE_DIR = "/var/lib/fil-one/postgres"


def require_reset_for_postgres_18(n: Node) -> None:
    """Refuse a platform deploy on staging while an app data directory holds data.

    staging/eu-central-3's compose.yml binds Postgres to a new directory, where
    the image initialises an empty cluster. A platform deploy that started it
    under Piris and Ingot that still hold their data directories would bring
    them back on that empty cluster with their old state: each Piri with a
    config naming a proof set its database has no record of, Ingot with a
    catalog log its database knows nothing of. So until the new cluster
    exists, a platform deploy on staging is refused, before it stops or starts
    anything, while any app data directory holds data. reset-apps empties
    them. The old cluster keeps running until then.

    It returns at once on every other node, and on staging once the new cluster
    exists and the Postgres container does not bind the Alpine cluster's
    directory. A new cluster left behind by a rollback does not count while the
    Alpine container is there; with no Postgres container at all it would,
    which is why the runbook's rollback deletes it.
    """
    h = n.h
    if n.name != "staging/eu-central-3":
        return
    if h.files.is_nonempty(f"{POSTGRES_18_DIR}/18/docker/PG_VERSION"):
        exists = container_exists(h, "filone-platform-postgres-1")
        if exists == 0:
            mounts = h.run(
                "docker",
                "inspect",
                "-f",
                "{{range .Mounts}}{{println .Source}}{{end}}",
                "filone-platform-postgres-1",
                stderr="pass",
            )
            if not mounts.ok:
                raise Die("could not inspect filone-platform-postgres-1")
            if POSTGRES_ALPINE_DIR not in mounts.out.split("\n"):
                return
        elif exists == 1:
            return
        else:
            raise Die("could not ask Docker whether filone-platform-postgres-1 exists")

    # Every Piri's directory at /data/piri, and Ingot's at /data, from the
    # checkout's compose.yml, the same directories reset-apps empties.
    definition = _apps_definition(n)
    dirs: list[str] = []
    try:
        for name, service in sorted(definition["services"].items()):
            if re.fullmatch(r"piri(-[0-9]+)?", name):
                target = "/data/piri"
            elif name == "ingot":
                target = "/data"
            else:
                continue
            for volume in service.get("volumes") or []:
                if isinstance(volume, dict) and volume.get("target") == target:
                    dirs.append(str(volume["source"]))
    except (KeyError, TypeError, AttributeError):
        raise Die("could not read the apps' data directories from compose.yml") from None
    if not dirs:
        raise Die(f"nodes/{n.name}/apps/compose.yml names no app data directory")

    # A missing directory counts as holding data: it may be a volume that is
    # not mounted, and reset-apps empties directories but never removes them.
    held = ""
    for line in "\n".join(dirs).split("\n"):
        directory = line.strip(" \t")
        if not h.files.is_dir(directory):
            held += f"\n         {directory} (missing)"
            continue
        try:
            entries = os.listdir(h.files.path(directory))
        except OSError:
            raise Die(f"could not look in {directory}") from None
        if any(entry != "lost+found" for entry in entries):
            held += f"\n         {directory}"
    if held:
        raise Die(
            f"Postgres moves to the PostgreSQL 18 cluster in {POSTGRES_18_DIR}, which holds\n"
            "       none of the apps' data, and these app data directories still hold data or "
            f"are missing:{held}\n"
            "       Nothing was changed, and the old cluster keeps running. Reset the apps\n"
            '       first: docs/RUNBOOK.md, "Move staging\'s Postgres to PostgreSQL 18".'
        )


# --- Health --------------------------------------------------------------------

_INSPECT_HEALTH = (
    "{{.Name}}|{{.State.Status}}|"
    "{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}|"
    "{{.RestartCount}}|{{.State.ExitCode}}|{{.State.StartedAt}}"
)

_RFC3339 = re.compile(
    r"\s*(\d{4})-(\d{2})-(\d{2})[Tt ](\d{2}):(\d{2}):(\d{2})(?:[.,]\d+)?"
    r"\s*(?:([Zz])|([+-])(\d{2}):?(\d{2}))?\s*"
)


def epoch_of(stamp: str) -> int:
    """`date -d <stamp> +%s` for Docker's RFC 3339 timestamps, or 0 when unreadable.

    Docker writes StartedAt with nanoseconds and a Z, and 0001-01-01T00:00:00Z
    for a container that never started. The fraction is dropped, as date's %s
    drops it. A stamp with no zone is read as UTC, which is what the node's
    clock is set to.
    """
    match = _RFC3339.fullmatch(stamp)
    if not match:
        return 0
    year, month, day, hour, minute, second = (int(g) for g in match.groups()[:6])
    try:
        seconds = calendar.timegm((year, month, day, hour, minute, second, 0, 0, 0))
    except (ValueError, OverflowError):
        return 0
    if match.group(8):
        offset = int(match.group(9)) * 3600 + int(match.group(10)) * 60
        seconds -= offset if match.group(8) == "+" else -offset
    return seconds


def _int(value: str) -> int | None:
    return int(value) if re.fullmatch(r"\s*[+-]?[0-9]+\s*", value) else None


def wait_healthy(
    n: Node, compose: Compose, timeout: int = 300, services: Sequence[str] = ()
) -> None:
    """Wait until every container in a compose project is ready, or fail.

    Given service names, wait for those alone: a rolling restart waits for the
    service it just recreated, so one already unhealthy further down the line
    does not stop the rollout before it reaches it.

    Ported from smelt's staging deploy, including the two races it encodes. A
    crash-looping container oscillates faster than this polls, so a single
    `compose ps` snapshot can catch it mid-restart and read it as running:
    RestartCount from `docker inspect` is the non-racy signal, read together
    with StartedAt so an old restart is not mistaken for a crash loop now. And
    a service that comes up clean and dies two seconds later would pass a
    single poll, so the whole project has to read ready twice in a row, at
    least one sleep apart.
    """
    h = n.h
    deadline = h.now() + timeout
    ready_streak = 0
    h.say(f"==> waiting for health (timeout {timeout}s)")
    while True:
        bad = 0
        pending = 0
        # Both commands are read in full and their status checked: a docker
        # daemon that went down after `up` would otherwise yield no rows, leave
        # bad and pending at zero, and be read as every service healthy.
        listed = compose(n, "ps", "-aq", *services, stderr="pass")
        if not listed.ok:
            raise Die("could not list the project's containers")
        if not listed.out:
            raise Die(
                f"the project has no containers{' for ' + ' '.join(services) if services else ''}"
            )
        inspected = h.run(
            "docker", "inspect", "-f", _INSPECT_HEALTH, *listed.out.split(), stderr="pass"
        )
        if not inspected.ok:
            raise Die("could not inspect the project's containers")

        for row in inspected.out.split("\n"):
            fields = row.split("|", 5)
            fields += [""] * (6 - len(fields))
            name, status, health, restarts, exitcode, started_at = fields
            name = name.removeprefix("/")
            if status == "running":
                # RestartCount is cumulative over a container's whole life, so
                # one old restart would otherwise fail every deploy from here
                # on. Only a restart since this run began says anything about
                # what this run did.
                count = _int(restarts)
                if count is not None and count > 0 and epoch_of(started_at) >= n.deploy_start:
                    h.say(f"  crash-looping (restarts={restarts}): {name}")
                    bad += 1
                elif health == "starting":
                    pending += 1
                elif health == "unhealthy":
                    h.say(f"  unhealthy: {name}")
                    bad += 1
            elif status == "restarting":
                h.say(f"  restarting (restarts={restarts}): {name}")
                bad += 1
            elif status == "exited":
                # One-shot containers are fine once they exit 0.
                if exitcode != "0":
                    h.say(f"  exited ({exitcode}): {name}")
                    bad += 1
            elif status == "dead":
                h.say(f"  dead: {name}")
                bad += 1
            else:
                pending += 1

        if bad > 0:
            compose(n, "ps", "-a", *services, stdout="pass", stderr="pass")
            raise Die(f"{bad} service(s) crash-looping, dead or unhealthy")

        if pending == 0:
            ready_streak += 1
            if ready_streak >= 2:
                h.say("  all services healthy")
                return
        else:
            ready_streak = 0

        if h.now() >= deadline:
            compose(n, "ps", "-a", *services, stdout="pass", stderr="pass")
            raise Die("timed out waiting for health")
        h.sleep(5)


# --- Backups -------------------------------------------------------------------

BACKUP_PATH = "backup-target"
SNAPSHOT_SERVICE = "filone-openbao-snapshot.service"
SNAPSHOT_TIMER = "filone-openbao-snapshot.timer"


@dataclass(frozen=True)
class BackupTarget:
    """Where this node's backups go and the key that writes there.

    Callers keep it only as long as the upload takes: it holds the secret.
    """

    bucket: str
    key_prefix: str
    aws_region: str
    access_key_id: str
    secret_access_key: str

    def __repr__(self) -> str:
        return (
            f"BackupTarget(bucket={self.bucket!r}, key_prefix={self.key_prefix!r}, "
            f"aws_region={self.aws_region!r}, access_key_id={self.access_key_id!r})"
        )


def load_backup_target(n: Node) -> BackupTarget:
    """The backup target and its key, from filone/backup-target in OpenBao.

    provision-backups stored all five there.
    """
    if not openbao.bao_has(n, BACKUP_PATH, "access_key_id"):
        raise Die(
            f"OpenBao has no backup key at {BAO_MOUNT}/{BACKUP_PATH}; run\n"
            "       scripts/host/provision-backups.py"
        )
    if not openbao.bao_has(n, BACKUP_PATH, "bucket"):
        raise Die(
            f"{BAO_MOUNT}/{BACKUP_PATH} holds the key pair but not the target it\n"
            "       writes to, so it was stored before provision-backups.py kept the target\n"
            "       with it. Ask central to re-mint with MINT_ARGS=--reissue-backup-key, then\n"
            "       run scripts/host/provision-backups.py --replace."
        )
    target = BackupTarget(
        bucket=openbao.bao_get(n, BACKUP_PATH, "bucket"),
        key_prefix=openbao.bao_get(n, BACKUP_PATH, "key_prefix"),
        aws_region=openbao.bao_get(n, BACKUP_PATH, "aws_region"),
        access_key_id=openbao.bao_get(n, BACKUP_PATH, "access_key_id"),
        secret_access_key=openbao.bao_get(n, BACKUP_PATH, "secret_access_key"),
    )
    region = n.var("REGION_LABEL")
    if target.key_prefix != f"{region}/":
        raise Die(
            f"the stored backup key writes under {target.key_prefix}, but this node is {region}\n"
            f"       and central's writer for it can write only under {region}/"
        )
    # The key pair goes into a curl config line between double quotes, where a
    # quote or a backslash would change what curl reads. AWS keys contain
    # neither.
    if not re.fullmatch(r"[A-Z0-9]+", target.access_key_id):
        raise Die("the stored access key ID is not in the form AWS issues")
    if not re.fullmatch(r"[A-Za-z0-9/+=]+", target.secret_access_key):
        raise Die("the stored secret access key is not in the form AWS issues")
    return target


@dataclass(frozen=True)
class S3Put:
    """What S3 answered a put: its HTTP status and its error code and message."""

    status: str
    error: str

    @property
    def ok(self) -> bool:
        return self.status == "200"


_S3_ERROR = re.compile(r".*<Code>(.*)</Code>.*<Message>(.*)</Message>.*")


def s3_put_file(
    h: Host, target: BackupTarget, file: str, object_key: str, content_type: str
) -> S3Put:
    """PUT one local file to s3://<bucket>/<object_key> with the target's key.

    The answer's ok is True on a 200. On any other answer it carries the HTTP
    status and S3's error code and message, so each caller can say what the
    failure means for it. A request that never got an answer stops the run
    here: the backup jobs and the check share the route, and the fix is the
    same for all of them.
    """
    url = f"https://{target.bucket}.s3.{target.aws_region}.amazonaws.com/{object_key}"

    # S3 signs over the payload's SHA-256, and Object Lock refuses a put that
    # carries no Content-MD5 or other checksum. Hashed in chunks, so a large
    # snapshot is not held in memory.
    sha, md = hashlib.sha256(), hashlib.md5()
    try:
        with open(h.files.path(file), "rb") as handle:
            for chunk in iter(lambda: handle.read(1 << 20), b""):
                sha.update(chunk)
                md.update(chunk)
    except OSError:
        raise Die(f"could not hash {file}") from None
    sha256 = sha.hexdigest()
    md5 = base64.b64encode(md.digest()).decode()

    # The key pair goes in on stdin as a curl config line. As a --user argument
    # it would sit in curl's argv, where anything on the host that can read
    # /proc can take it.
    result = h.run(
        "curl",
        "-sS",
        "--max-time",
        "300",
        "--config",
        "-",
        "--aws-sigv4",
        f"aws:amz:{target.aws_region}:s3",
        "--upload-file",
        h.files.path(file),
        "--header",
        f"Content-Type: {content_type}",
        "--header",
        f"Content-MD5: {md5}",
        "--header",
        f"x-amz-content-sha256: {sha256}",
        "--write-out",
        "\\n%{http_code}",
        url,
        input=f'user = "{target.access_key_id}:{target.secret_access_key}"\n',
        stderr="pass",
    )
    if not result.ok:
        raise Die(
            f"could not reach {url} (curl {result.status}). The backup jobs upload over the\n"
            f"       same route, so fix this node's HTTPS egress to S3 in {target.aws_region}."
        )
    lines = result.out.split("\n")
    status = lines[-1]
    # Joined onto one line first: S3 puts Code and Message on one line, but an
    # S3-compatible target or a proxy may indent its XML across several.
    match = _S3_ERROR.match("".join(lines[:-1]))
    error = f"{match.group(1)}: {match.group(2)}" if match else ""
    return S3Put(status, error)


# --- Metrics -------------------------------------------------------------------


def stamp_deploy_success(n: Node, project: str) -> None:
    """Stamp a successful deploy for Alloy's textfile collector to scrape.

    The metric a deadman alert watches: a node that stops deploying, stops
    reconciling or stops running at all goes stale here, which no per-deploy
    alert can see.

    Each project keeps a timestamp next door and the whole .prom file is
    rewritten from all of them. One family per file: the textfile collector
    concatenates what it finds, and the same metric name declared in two files
    is a parse error that takes every metric on the node down with it.
    """
    h = n.h
    deploys = f"{n.state_dir}/deploys"
    for directory in (n.metrics_dir, deploys, n.revisions_dir):
        h.files.make_dirs(directory)
    h.files.write(f"{deploys}/{project}", f"{h.now()}\n", 0o644)

    # Which revision this project was deployed from. reconcile diffs the new
    # checkout against it, so a deploy that failed is retried on the next pass:
    # the checkout HEAD has already moved to the failed commit by then, and
    # diffing against that would report nothing left to do.
    head = node_mod.git(n, "rev-parse", "HEAD")
    h.files.write(f"{n.revisions_dir}/{project}", head.stdout, 0o644)
    if not head.ok:
        # bash's set -e stopped the script here, with no message of its own.
        raise Die(f"git rev-parse HEAD failed in {n.checkout}", head.status)

    lines = [
        "# HELP deploy_last_success_timestamp Unix time of the last successful deploy.",
        "# TYPE deploy_last_success_timestamp gauge",
    ]
    for name in _glob(h, deploys):
        stamp = f"{deploys}/{name}"
        if not h.files.is_file(stamp):
            continue
        value = h.files.read_or(stamp).rstrip("\n")
        lines.append(f'deploy_last_success_timestamp{{project="{name}"}} {value}')
    h.files.write(f"{n.metrics_dir}/deploy.prom", "".join(f"{line}\n" for line in lines), 0o644)

    publish_node_status(n)


def _glob(h: Host, directory: str) -> list[str]:
    """The names `<directory>/*` matches: no dotfiles."""
    return [name for name in h.files.listdir(directory) if not name.startswith(".")]


# How long each Docker call that reads Postgres waits, in seconds:
# stamp_postgres_wal's, and filone.walg's. Past psql's own ten, so psql's
# timeout ends a slow query first and the kill is left for a Docker daemon that
# has stopped answering. Read at each call, so a test can shorten it.
POSTGRES_WAL_DOCKER_WAIT: float = 20

_WAL_QUERY = (
    "SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), '0/0'),\n"
    "            (SELECT sum(pg_database_size(oid)) FROM pg_database)"
)


def stamp_postgres_wal(n: Node) -> None:
    """Report the node's Postgres WAL position and database size in postgres.prom.

    They measure what archiving the WAL would cost before it is turned on:

      postgres_wal_position_bytes    where Postgres is writing WAL, in bytes
                                     from 0/0. It only moves forward, so its
                                     rate() is the WAL the node writes per
                                     second, and no statistics reset touches it.
      postgres_databases_size_bytes  pg_database_size summed over every
                                     database: about what a base backup copies,
                                     less the WAL it carries.

    reconcile calls it on every pass. It only reads, and it never fails or
    holds up the pass: psql gets ten seconds, its query eight, so a wedged
    Postgres is not left a backend per pass, and each Docker call gets
    POSTGRES_WAL_DOCKER_WAIT, so a Docker daemon that has stopped answering
    does not hold the pass up ahead of its checkout update. Every failure is a
    warning. When Postgres is not running or gives no answer, it removes
    postgres.prom, so the series stop rather than stay at a value that no
    longer moves.

    Over the container's own socket, as admin, as reset-apps queries it: the
    image trusts local connections, so no password is involved. The container
    is found by its Compose labels, as ensure_app_database finds it.
    """
    h = n.h
    deadline = POSTGRES_WAL_DOCKER_WAIT
    wait = _seconds(deadline)
    # Killed at the deadline, so a client that is stuck cannot outlive it.
    # Only the client dies; inside the container, psql's timeout still ends
    # the query.
    listed = h.run(
        "docker",
        "ps",
        "-q",
        "--filter",
        "label=com.docker.compose.project=filone-platform",
        "--filter",
        "label=com.docker.compose.service=postgres",
        stderr="pass",
        timeout=deadline,
    )
    if listed.timed_out or listed.status in (124, 137):
        postgres_wal_unreported(n, f"Docker did not list the Postgres container within {wait}s")
        return
    if not listed.ok:
        postgres_wal_unreported(n, "Docker did not list the Postgres container")
        return
    container = listed.out.split("\n", 1)[0]
    if not container:
        postgres_wal_unreported(n, "Postgres is not running")
        return

    # One row, the two numbers separated by a space. Anything else, an error
    # included, is no answer.
    answer = h.run(
        "docker",
        "exec",
        "-e",
        "PGOPTIONS=-c statement_timeout=8s",
        container,
        "timeout",
        "10",
        "psql",
        "-X",
        "-U",
        "admin",
        "-d",
        "admin",
        "-v",
        "ON_ERROR_STOP=1",
        "-At",
        "-F",
        " ",
        "-c",
        _WAL_QUERY,
        stderr="stdout",
        timeout=deadline,
    )
    status = answer.status
    values = answer.out
    # Either timeout stops its command silently: psql's with 124 from GNU's
    # (Debian) or 143 from BusyBox's (Alpine), the host's kill with 137. The
    # status cannot tell them apart, so the warning names both limits.
    if answer.timed_out or status in (124, 137, 143):
        values = f"no answer in time (psql has 10s, Docker {wait}s)"
    if status != 0 or not re.fullmatch(r"[0-9]+ [0-9]+", values):
        postgres_wal_unreported(
            n, f"Postgres gave no WAL position (status {status}): {values.replace(chr(10), ' ')}"
        )
        return

    # Written aside and moved, as deploy.prom is, so a scrape never reads half
    # a file. Both families are declared here and in no other file.
    position, _, size = values.partition(" ")
    text = (
        "# HELP postgres_wal_position_bytes Where Postgres is writing WAL, in bytes from 0/0. "
        "Its rate is the WAL written per second.\n"
        "# TYPE postgres_wal_position_bytes counter\n"
        f"postgres_wal_position_bytes {position}\n"
        "# HELP postgres_databases_size_bytes The size of every database in Postgres, summed.\n"
        "# TYPE postgres_databases_size_bytes gauge\n"
        f"postgres_databases_size_bytes {size}\n"
    )
    try:
        h.files.write(f"{n.metrics_dir}/postgres.prom", text, 0o644)
    except OSError:
        postgres_wal_unreported(n, f"could not write {n.metrics_dir}/postgres.prom")


def postgres_wal_unreported(n: Node, reason: str) -> None:
    """Warn that this pass reports no WAL position, and remove the last report."""
    h = n.h
    h.warn(f"WARNING: {reason}; Postgres's WAL position goes unreported this pass")
    try:
        h.files.remove(f"{n.metrics_dir}/postgres.prom")
    except OSError:
        h.warn(
            f"WARNING: could not remove {n.metrics_dir}/postgres.prom, which keeps its last values"
        )


# --- The status document -------------------------------------------------------


def publish_node_status(n: Node) -> None:
    """Write what this node is running to the file Caddy serves as its status.

    Served at https://<every piri hostname>/.well-known/filone-node-status.json.
    Nothing else on the node says which commit it reached, so nothing could
    tell a merged image bump from a broken one: the merge happens up to an
    hour before the node applies it. scripts/ci/smoke-test.sh reads both
    halves from here, and they answer different questions.

    `reconcile` is the commit the node has reached. Every pass stamps it,
    whether or not it deployed anything, so a merge that touches only CI or
    docs advances it too. That is the entry to wait on after a merge.

    `platform` and `apps` are the revision each project was last deployed
    from, which only moves when that project actually deploys. That is the
    entry the pin comparison has to be made against.

    The running digests are read off the containers rather than out of
    versions.env, which is the point. A pin the node never applied shows up as
    a mismatch instead of as agreement with itself.

    Public and unauthenticated, and it carries nothing else: a commit SHA from
    a public repository and digests of public images. Formatted as jq printed
    it, so a reader sees the same bytes as from the bash version.
    """
    h = n.h
    # Everything stamp_deploy_success has recorded, rather than a list here
    # that would go stale the next time a project or a pass is added.
    projects: dict[str, object] = {}
    for project in _glob(h, n.revisions_dir):
        revision_file = f"{n.revisions_dir}/{project}"
        if not h.files.is_file(revision_file):
            continue
        revision = h.files.read_or(revision_file).rstrip("\n")
        if not revision:
            continue
        stamp_file = f"{n.state_dir}/deploys/{project}"
        stamped_at = h.files.read_or(stamp_file).rstrip("\n") if h.files.is_file(stamp_file) else ""
        projects[project] = {
            "revision": _jq_string(revision),
            "stamped_at": None if stamped_at == "" else _jq_number(stamped_at),
        }

    # Absent rather than fatal when a container is not there. A platform
    # deploy stamps too, and platform is provisioned before apps exist. Each
    # Piri is listed under its own service name, so a Piri left on an old image
    # shows up as one mismatch rather than hiding behind the others.
    images: dict[str, object] = {}
    services = [c.replace("filone-", "") for c in piri_containers(h)] + ["ingot"]
    for service in services:
        # Two hops: the container carries an image ID, the image carries the
        # repository digest. Empty when the image was never pulled from a
        # registry.
        image_id = h.run(
            "docker",
            "container",
            "inspect",
            "--format",
            "{{.Image}}",
            f"filone-{service}",
            stderr="devnull",
        ).out
        repo_digest = ""
        if image_id:
            repo_digest = h.run(
                "docker",
                "image",
                "inspect",
                "--format",
                "{{if .RepoDigests}}{{index .RepoDigests 0}}{{end}}",
                image_id,
                stderr="devnull",
            ).out
        images[service] = _jq_string(repo_digest) if repo_digest else None

    document = {
        "node": _jq_string(n.name),
        "stage": _jq_string(n.var("STAGE")),
        "published_at": h.utc_stamp(),
        "projects": projects,
        "images": images,
    }
    # Written aside and moved: Caddy serves this file to the public and must
    # never see a half-written one.
    h.files.write(f"{n.state_dir}/filone-node-status.json", jq_pretty(document), 0o644)


def _jq_string(value: str) -> str:
    """A string as jq --arg holds it: bytes that are not UTF-8 become U+FFFD."""
    return value.encode("utf-8", "surrogateescape").decode("utf-8", "replace")


def _jq_number(text: str) -> int | float:
    """jq's tonumber, for the integers stamp_deploy_success writes."""
    if re.fullmatch(r"-?[0-9]+", text):
        return int(text)
    try:
        value = float(text)
    except ValueError:
        # jq stopped the script with an error of its own here.
        raise Die(f"cannot parse '{text}' as a number") from None
    if value.is_integer() and abs(value) < 1e17:
        return int(value)
    return value


def jq_pretty(value: object) -> str:
    """JSON as `jq` prints it: two-space indent, raw UTF-8, DEL escaped, a final newline."""
    text = json.dumps(value, indent=2, ensure_ascii=False)
    # The only raw DEL in the output is inside a string, where jq escapes it.
    return text.replace("\x7f", "\\u007f") + "\n"
