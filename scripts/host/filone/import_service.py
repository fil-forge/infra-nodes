"""The import service's helpers from lib.sh: its pin and placeholders, its
containers and their health, its address on the filone network, the ledger's
password file and DSN, PgBouncer's settings, and its site secret file.
"""

from __future__ import annotations

import base64
import binascii
import ipaddress
import re

from filone import lib
from filone.node import Node
from filone.system import DEVNULL, ENCODING, ERRORS, PASS, Die, Host, shell_words

# Server connections each import service replica may hold, so none of its
# threads ever waits for one: 16 import threads (IST1_IMPORT_THREADS in the
# apps compose.yml), a serving lease keeper for each, the 10 threads of its
# request pool, its import lease heartbeat, and 2 spare. A heartbeat kept
# waiting would let running imports' leases lapse.
IMPORT_PGBOUNCER_POOL_PER_REPLICA = 45


class Refused(Exception):
    """A value a helper refuses, with the message the bash version printed on stderr.

    import_service_address and ledger_dsn_fields ran an inline Python that
    printed this message on stderr and exited 1. Here they raise it, and the
    caller prints it with h.warn before it stops, as the line the bash
    caller's die then referred to ("as the line above says").
    """

    def __init__(self, message: str) -> None:
        super().__init__(message)
        self.message = message


# --- The pin and the settings ----------------------------------------------------


def apps_pin(n: Node, name: str) -> str:
    """The image the node's apps versions.env pins under name, or "".

    Read from the file, which filone_init does not load. The last assignment
    wins, as `sed -n "s/^name=//p" | tail -n 1` took it. An unreadable file
    gives "", as the pipeline did (sed's complaint on stderr is not kept).
    """
    text = n.h.files.read_or(f"{n.node_dir}/apps/versions.env")
    prefix = f"{name}="
    value = ""
    for line in text.split("\n"):
        if line.startswith(prefix):
            value = line[len(prefix) :]
    return value


def import_service_image(n: Node) -> str:
    """The image the node's apps versions.env pins for the import service, or ""."""
    return apps_pin(n, "IMPORT_SERVICE_IMAGE")


def import_service_placeholders(n: Node) -> list[str]:
    """The import service's settings still empty or PLACEHOLDER, or [] once every one is set.

    Its image pin and the node.env values apps/compose.yml interpolates into
    it. deploy-import leaves the service stopped while this names any.
    IMPORT_SERVICE_S3_PREFIX may be empty.
    """
    names: list[str] = []
    if import_service_image(n) in ("", "PLACEHOLDER"):
        names.append("IMPORT_SERVICE_IMAGE")
    for name in (
        "IMPORT_SERVICE_PORT",
        "IMPORT_SERVICE_ALLOWED_CLIENTS",
        "IMPORT_SERVICE_LEASE_HOLDER",
        "IMPORT_SERVICE_S3_BUCKET",
        "IMPORT_SERVICE_RECOVERY_PUBLIC_KEY",
    ):
        if n.var(name) in ("", "PLACEHOLDER"):
            names.append(name)
    return names


# --- Containers ----------------------------------------------------------------


def import_service_remove(h: Host, container: str) -> None:
    """Remove the import service's container, if there is one.

    deploy-import calls it when a setting is a placeholder again, so a service
    deployed with earlier settings does not keep running and publishing its
    port. By container name, as container_exists is, since compose_apps needs
    an apps.env that may not be rendered.
    """
    status = lib.container_exists(h, container)
    if status == 1:
        return
    if status != 0:
        raise Die(f"could not ask Docker whether {container} exists")
    h.say(f"  removing {container}, left from the earlier settings")
    if not h.run("docker", "rm", "-f", container, stdout=DEVNULL, stderr=PASS).ok:
        raise Die(f"could not remove {container}")


def import_service_containers(h: Host) -> list[str] | None:
    """The ids of every container of the import service's compose service, or None.

    The replicas apps/import-replicas.yml runs, filone-apps-import-service-<n>,
    and the single process. By compose label, as stopped_services finds
    containers, since compose_apps needs an apps.env that may not be rendered.
    None when Docker does not answer (bash: status 1), with Docker's own
    complaint on stderr.
    """
    result = h.run(
        "docker",
        "ps",
        "-aq",
        "--filter",
        "label=com.docker.compose.project=filone-apps",
        "--filter",
        "label=com.docker.compose.service=import-service",
        stderr=PASS,
    )
    if not result.ok:
        return None
    # Read as `for id in $ids` read them: split on any whitespace.
    return shell_words(result.stdout)


def import_service_remove_replicas(h: Host) -> None:
    """Remove every container import_service_containers lists."""
    ids = import_service_containers(h)
    if ids is None:
        raise Die("could not list the import service's containers")
    for container in ids:
        h.say(
            f"  removing the import service's container {container}, left from the earlier settings"
        )
        if not h.run("docker", "rm", "-f", container, stdout=DEVNULL, stderr=PASS).ok:
            raise Die(f"could not remove {container}")


def unhealthy_containers(h: Host, ids: list[str]) -> list[str] | None:
    """Those of the containers ids whose healthcheck reports unhealthy.

    None (bash: status 1) when Docker cannot inspect one, after saying which on
    stderr. The ids found before that are not returned: every bash caller read
    the output through $(...) and threw it away on failure.
    """
    unhealthy: list[str] = []
    for container in ids:
        result = h.run(
            "docker",
            "inspect",
            "--type",
            "container",
            "-f",
            "{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}",
            container,
            stderr=PASS,
        )
        if not result.ok:
            h.warn(f"could not inspect container {container}")
            return None
        if result.out.endswith(" unhealthy"):
            unhealthy.append(container)
    return unhealthy


def restart_unhealthy(h: Host, service: str, ids: list[str]) -> bool:
    """Restart each of service's unhealthy containers ids on its own. False on a failure.

    So one bad replica never takes the others down; the restarted process
    starts with a new lease holder. Docker's restart policy acts only on a
    process that exits, and an unhealthy one keeps running. deploy-import calls
    it for a service whose definition did not change, and reconcile on every
    pass for the import service's replicas. Stops, saying which on stderr and
    returning False (bash: status 1), at the first container Docker cannot
    restart.
    """
    for container in ids:
        h.say(f"  {service}: container {container} is unhealthy; restarting it alone")
        if not h.run("docker", "restart", container, stdout=DEVNULL, stderr=PASS).ok:
            h.warn(f"could not restart {service}'s container {container}")
            return False
    return True


def import_image_is_stateless(h: Host, reference: str) -> bool:
    """Whether the import service image at reference keeps its state in the ledger.

    So several replicas may run it: its label io.fil-one.import-service.stateless
    names schema version 5. An older image keeps imports in process memory and
    must never run as replicas. Read from the pulled image, with nothing run.
    Only the printed label counts, not docker's status, as in bash.
    """
    result = h.run(
        "docker",
        "image",
        "inspect",
        "-f",
        '{{index .Config.Labels "io.fil-one.import-service.stateless"}}',
        reference,
        stderr=DEVNULL,
    )
    return result.out == "5"


# --- The network -----------------------------------------------------------------


def import_service_address(subnet: str) -> str:
    """The address deploy-import gives the service on the filone network.

    The last usable one of the network's subnet, which Docker's allocator,
    counting up from the bottom, reaches last. Raises Refused on anything but
    an IPv4 network with room for it.
    """
    try:
        network = ipaddress.ip_network(subnet)
    except ValueError:
        raise Refused(f"not a network: {subnet}") from None
    if network.version != 4 or network.num_addresses < 4:
        raise Refused(f"not an IPv4 network with room for a container: {network}")
    return str(network.broadcast_address - 1)


# --- The ledger --------------------------------------------------------------------


def import_pgpass_line(password: str) -> str:
    """The line of libpq's password file that gives the ledger password for anything.

    Any host, port, database and user, with backslash and colon escaped as
    the format asks. Without its newline, and without any trailing newline of
    the password either, as $(...) saw the printf.
    """
    escaped = password.replace("\\", "\\\\").replace(":", "\\:")
    return f"*:*:*:*:{escaped}".rstrip("\n")


def ledger_dsn_has_password(dsn: str) -> bool:
    """Whether a ledger DSN carries a password.

    As a password keyword or parameter, or as user:password@ in a URI. libpq
    would use it ahead of the password file. Lowercased as tr did, ASCII only.
    """
    lowered = dsn.translate(_ASCII_LOWER)
    return "password" in lowered or re.search(r"://.*:.*@", lowered, re.DOTALL) is not None


_ASCII_LOWER = str.maketrans("ABCDEFGHIJKLMNOPQRSTUVWXYZ", "abcdefghijklmnopqrstuvwxyz")

_LEDGER_KEYWORDS = {
    "host",
    "port",
    "dbname",
    "user",
    "sslmode",
    "sslrootcert",
    "connect_timeout",
    "application_name",
    "options",
    "keepalives",
    "keepalives_idle",
    "keepalives_interval",
    "keepalives_count",
}


def ledger_dsn_fields(dsn: str) -> list[str]:
    """What PgBouncer needs from the ledger's DSN, one NAME=value line each.

    OpenBao holds the DSN in libpq's keyword form. The lines: LEDGER_HOST,
    LEDGER_PORT (5432 when unnamed), LEDGER_DBNAME, LEDGER_USER,
    LEDGER_CONNECT_TIMEOUT (10 when unnamed, as the ledger client's own
    default), LEDGER_APPLICATION_NAME, and LEDGER_CONNECT_QUERY, the database
    line's connect_query for an `options` value, or nothing.
    LEDGER_TCP_KEEPALIVE, LEDGER_TCP_KEEPIDLE, LEDGER_TCP_KEEPINTVL and
    LEDGER_TCP_KEEPCNT carry the DSN's keepalives*, since PgBouncer now owns
    the hop across the VPN, with libpq's defaults when unnamed (on, and the
    system's timings).

    Every keyword maps somewhere or stops the deploy, so no setting is
    silently lost: sslmode must be verify-full, which PgBouncer's
    server_tls_sslmode is, and sslrootcert is dropped for the RDS roots
    PgBouncer reads. A URI, several hosts, a backslash (libpq's escape) or an
    options value that is not a single -cname=value or --name=value raise
    Refused, with a message naming the keyword and never the DSN. Quotes never
    reach here: deploy-import refuses a DSN holding one.
    """

    def refuse(message: str) -> Refused:
        return Refused("the ledger DSN " + message)

    if "://" in dsn:
        raise refuse(
            "is a URI; store it in keyword form, host=... dbname=... user=... sslmode=verify-full"
        )
    if "\\" in dsn:
        raise refuse("holds a backslash, which libpq reads as an escape; store it without one")

    fields: dict[str, str] = {}
    rest = dsn
    while True:
        rest = rest.lstrip()
        if not rest:
            break
        match = re.match(r"([A-Za-z_]+)\s*=\s*(\S*)", rest)
        if not match:
            raise refuse("is not in keyword form")
        fields[match.group(1)] = match.group(2)
        rest = rest[match.end() :]

    for name in fields:
        if name not in _LEDGER_KEYWORDS:
            raise refuse(
                f"sets {name}, which PgBouncer would not carry; "
                "take it out or map it in ledger_dsn_fields"
            )

    if fields.get("sslmode") != "verify-full":
        raise refuse("must set sslmode=verify-full, the mode PgBouncer checks the ledger with")
    for name in ("host", "dbname", "user"):
        if not fields.get(name):
            raise refuse(f"names no {name}")
    if "," in fields["host"]:
        raise refuse("names several hosts in host; PgBouncer takes one")

    def number(name: str, default: str, low: int) -> str:
        value = fields.get(name, default)
        if not re.fullmatch(r"[0-9]+", value) or int(value) < low:
            raise refuse(f"sets {name} to {value!r}, not a whole number from {low}")
        return value

    port = number("port", "5432", 1)
    if int(port) > 65535:
        raise refuse(f"sets port to {port}, not a port")

    query = ""
    if "options" in fields:
        match = re.fullmatch(r"(?:-c|--)([A-Za-z_][A-Za-z0-9_.-]*)=(.+)", fields["options"])
        if not match:
            raise refuse("sets options to something other than one -cname=value")
        name = match.group(1).replace("-", "_")
        value = match.group(2).replace("'", "''")
        query = f"SET {name} = '{value}'"
        query = "connect_query='{}'".format(query.replace("'", "''"))

    return [
        "LEDGER_HOST=" + fields["host"],
        "LEDGER_PORT=" + port,
        "LEDGER_DBNAME=" + fields["dbname"],
        "LEDGER_USER=" + fields["user"],
        "LEDGER_CONNECT_TIMEOUT=" + number("connect_timeout", "10", 1),
        "LEDGER_APPLICATION_NAME=" + fields.get("application_name", ""),
        "LEDGER_CONNECT_QUERY=" + query,
        "LEDGER_TCP_KEEPALIVE=" + number("keepalives", "1", 0),
        "LEDGER_TCP_KEEPIDLE=" + number("keepalives_idle", "0", 0),
        "LEDGER_TCP_KEEPINTVL=" + number("keepalives_interval", "0", 0),
        "LEDGER_TCP_KEEPCNT=" + number("keepalives_count", "0", 0),
    ]


def import_ledger_fields_export(h: Host, label: str, dsn: str) -> None:
    """Export ledger_dsn_fields's LEDGER_* fields of dsn into h.env.

    The PgBouncer template reads them. Or stop naming label, the DSN's OpenBao
    field, after printing on stderr the reason ledger_dsn_fields gives.
    """
    try:
        lines = ledger_dsn_fields(dsn)
    except Refused as refusal:
        h.warn(refusal.message)
        raise Die(
            f"OpenBao's {label} cannot be carried to PgBouncer, as the line above says."
        ) from None
    for line in lines:
        name, _, value = line.partition("=")
        if not name.startswith("LEDGER_"):
            raise Die(f"ledger_dsn_fields printed '{name}', which is not a LEDGER_ field")
        h.env[name] = value


# --- PgBouncer ----------------------------------------------------------------------


def import_pgbouncer_pool_export(h: Host, replicas: int) -> None:
    """Export PgBouncer's pool sizes for replicas replicas, which its template reads.

    IMPORT_PGBOUNCER_POOL server connections, and twice that in
    IMPORT_PGBOUNCER_CLIENTS.
    """
    pool = IMPORT_PGBOUNCER_POOL_PER_REPLICA * replicas
    h.env["IMPORT_PGBOUNCER_POOL"] = str(pool)
    h.env["IMPORT_PGBOUNCER_CLIENTS"] = str(2 * pool)


def import_pgbouncer_auth_line(user: str, password: str) -> str:
    """The line of PgBouncer's auth file for user and password, without its newline.

    Both in double quotes, a double quote inside doubled, as the file's format
    asks.
    """
    return '"{}" "{}"'.format(user.replace('"', '""'), password.replace('"', '""'))


# --- Settings checks ---------------------------------------------------------------


def import_recovery_key_is_hex(key: str) -> bool:
    """Whether a recovery public key is one the import service can decode.

    Hex, two digits a byte, as Python's bytes.fromhex reads it. An odd number
    of digits stops the service at start. The key's length is the service's
    to check.
    """
    return re.fullmatch(r"(?:[0-9a-fA-F]{2})+", key) is not None


def import_service_replicas(value: str) -> str | None:
    """The import service's replica count, from IMPORT_SERVICE_REPLICAS in node.env.

    Empty gives "": one process with today's fixed address and published
    port. A number from 2 to 16 gives itself: that many replicas behind
    import-lb, whose config has 16 server slots. Anything else gives None
    (bash: status 1), which the caller turns into its own message.
    """
    if not value:
        return ""
    if re.fullmatch(r"[1-9][0-9]?", value) and 2 <= int(value) <= 16:
        return value
    return None


# --- The site secret ---------------------------------------------------------------


def import_site_secret_file(h: Host, label: str, destination: str, value: str) -> bool:
    """Write the import service's site secret file into the tmpfs. True when it changed.

    The same 0400 and the same changed/unchanged answer as write_secret_file.
    The file holds what OpenBao holds, the secret as base64 of exactly 32
    bytes, followed by a newline. The service strips the surrounding
    whitespace, decodes the rest as strict base64 and refuses any other
    length, so a value it would refuse stops the run here, with a message
    naming label and never the value, and the check is the service's own:
    Python's strict decoder on the stripped bytes. A hex secret is refused
    too, since its 64 characters are base64 of 48 bytes.

    Checked in process, so the value is never on a command line, and written
    straight to its destination through h.files.write, atomically.
    """
    text = value.encode(ENCODING, ERRORS).strip()
    try:
        secret = base64.b64decode(text, validate=True)
    except (binascii.Error, ValueError):
        raise Die(
            f"OpenBao's {label} is not base64. Store the site secret as base64 of exactly 32 bytes."
        ) from None
    if len(secret) != 32:
        raise Die(
            f"OpenBao's {label} does not decode to exactly 32 bytes, which the import service\n"
            "       refuses. Store the site secret as base64 of exactly 32 bytes; a hex secret"
            " decodes\n"
            "       to 48."
        )
    return h.files.write_if_changed(destination, text + b"\n", 0o400)
