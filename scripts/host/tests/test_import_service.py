"""filone.import_service: the import service's helpers, ported from lib.test.sh's
import service cases.

The placeholders, address, password file, DSN checks and site secret file;
the containers removed when a setting is a placeholder again; and
container_exists, which tells a missing container from a daemon that did not
answer. Documentation networks and made-up values only.
"""

from __future__ import annotations

import base64
import os

import pytest
from fakes import Call, FakeRunner, Output, make_host

from filone import envfile, lib
from filone import import_service as imp
from filone.node import Node
from filone.system import Die, Host, Result

NODES = os.path.join(os.path.dirname(__file__), "..", "..", "..", "nodes")
NODE = "prod/us-east-2"
NODE_DIR = f"/opt/fil-one/nodes/{NODE}"
DOWN = "Cannot connect to the Docker daemon at unix:///var/run/docker.sock.\n"


class Docker(FakeRunner):
    """docker as lib.test.sh's stand-ins answered it.

    inspect succeeds for a container in containers and otherwise answers as
    Docker does for a missing one; ps lists replicas; rm succeeds. With down
    set, every call fails as a CLI that cannot reach the daemon.
    """

    def __init__(self) -> None:
        super().__init__()
        self.containers: set[str] = set()
        self.replicas: list[str] = []
        self.down = False

    def cmd_docker(self, call: Call) -> Result:
        if self.down:
            return Result(1, "", DOWN)
        command = call.argv[1]
        if command == "inspect":
            if call.argv[-1] in self.containers:
                return Result(0)
            return Result(1, "", f"Error: No such container: {call.argv[-1]}\n")
        if command == "ps":
            return Result(0, "".join(f"{replica}\n" for replica in self.replicas))
        if command == "rm":
            return Result(0)
        return Result(1)


@pytest.fixture
def root(tmp_path):
    return str(tmp_path)


def docker_host(root: str) -> tuple[Host, Docker, Output]:
    runner = Docker()
    h, output = make_host(root, runner=runner)
    return h, runner, output


# --- The placeholders ----------------------------------------------------------------

# Every setting import_service_placeholders reads from node.env, filled.
CONFIGURED = {
    "IMPORT_SERVICE_ALLOWED_CLIENTS": "box-1",
    "IMPORT_SERVICE_LEASE_HOLDER": "site-a",
    "IMPORT_SERVICE_S3_BUCKET": "packs",
    "IMPORT_SERVICE_RECOVERY_PUBLIC_KEY": "00ff",
}
PINNED = "registry.example/import:v1@sha256:" + "0" * 64


def import_node(root: str, pin: str | None = None) -> Node:
    """prod/us-east-2 as committed, its node.env loaded as filone_init loads it.

    pin replaces the versions.env's IMPORT_SERVICE_IMAGE line, as pin_image did.
    """
    h, _ = make_host(root)
    with open(os.path.join(NODES, NODE, "node.env")) as handle:
        node_env = envfile.parse(handle.read(), "node.env")
    with open(os.path.join(NODES, NODE, "apps", "versions.env")) as handle:
        versions = handle.read()
    if pin is not None:
        kept = [
            line
            for line in versions.splitlines(True)
            if not line.startswith("IMPORT_SERVICE_IMAGE=")
        ]
        versions = "".join(kept) + f"IMPORT_SERVICE_IMAGE={pin}\n"
    h.files.make_dirs(f"{NODE_DIR}/apps")
    h.files.write(f"{NODE_DIR}/apps/versions.env", versions)
    h.env.update(node_env)
    return Node(
        h=h,
        conf={},
        node_env=node_env,
        name=NODE,
        checkout="/opt/fil-one",
        node_dir=NODE_DIR,
        control_dir="/mnt/fil-one/control",
        data_dir="/mnt/fil-one/data",
        state_dir="/mnt/fil-one/control/state",
        metrics_dir="/mnt/fil-one/control/state/metrics",
        revisions_dir="/mnt/fil-one/control/state/revisions",
        regionkey_name="region-us-east-2",
        deploy_start=0,
    )


def placeholders(n: Node, settings: dict[str, str] | None = None) -> list[str]:
    n.h.env.update(settings or {})
    return imp.import_service_placeholders(n)


def test_prod_us_east_2_as_committed(root):
    n = import_node(root)
    assert placeholders(n) == [], "names nothing"


def test_every_setting_and_the_pin_filled(root):
    n = import_node(root, PINNED)
    assert placeholders(n, CONFIGURED) == [], "names nothing"


def test_one_setting_left(root):
    n = import_node(root, PINNED)
    assert placeholders(n, {**CONFIGURED, "IMPORT_SERVICE_LEASE_HOLDER": "PLACEHOLDER"}) == [
        "IMPORT_SERVICE_LEASE_HOLDER"
    ], "names it"
    empty = {**CONFIGURED, "IMPORT_SERVICE_S3_BUCKET": ""}
    assert placeholders(n, empty) == ["IMPORT_SERVICE_S3_BUCKET"], "names an empty one too"


def test_pin_left(root):
    n = import_node(root, "PLACEHOLDER")
    assert placeholders(n, CONFIGURED) == ["IMPORT_SERVICE_IMAGE"], "names the image"


# --- Address, password file, DSN and recovery key ----------------------------------------


def test_the_import_services_address_on_the_filone_network():
    assert imp.import_service_address("172.18.0.0/16") == "172.18.255.254", (
        "is the last usable address of a /16"
    )
    assert imp.import_service_address("192.0.2.0/30") == "192.0.2.2", (
        "is the last usable address of a /30"
    )
    for subnet, description in (
        ("192.0.2.0/31", "refuses a network with no room"),
        ("2001:db8::/64", "refuses an IPv6 network"),
        ("filone", "refuses something that is no network"),
    ):
        with pytest.raises(imp.Refused):
            imp.import_service_address(subnet)
            pytest.fail(description)  # reached only when nothing was refused


def test_the_ledgers_password_file_line():
    assert imp.import_pgpass_line("plain") == "*:*:*:*:plain", (
        "matches any host, port, database and user"
    )
    assert imp.import_pgpass_line("a:b\\c") == "*:*:*:*:a\\:b\\\\c", (
        "escapes a colon and a backslash"
    )


def test_a_ledger_dsn_carrying_a_password():
    for dsn in (
        "host=db.example dbname=ledger password=x",
        "host=db.example PASSWORD=x",
        "postgresql://import:x@db.example/ledger",
        "postgresql://db.example/ledger?password=x",
    ):
        assert imp.ledger_dsn_has_password(dsn), f"is refused: {dsn}"
    for dsn in (
        "host=db.example dbname=ledger user=import",
        "postgresql://import@db.example/ledger",
        "postgresql://import@db.example:5432/ledger",
        "postgresql://db.example:5432/ledger",
    ):
        assert not imp.ledger_dsn_has_password(dsn), f"is accepted without one: {dsn}"


def test_the_import_services_recovery_public_key():
    for key in ("00ff", "00FFab"):
        assert imp.import_recovery_key_is_hex(key), f"is accepted: {key}"
    for key in ("", "0ff", "00f", "00fg", "00 ff", "0x00ff"):
        assert not imp.import_recovery_key_is_hex(key), f"is refused: '{key}'"


def test_the_import_services_replica_count():
    assert imp.import_service_replicas("") == "", "is nothing when empty, one process"
    for count in ("2", "16"):
        assert imp.import_service_replicas(count) == count, f"is accepted: {count}"
    for count in ("0", "1", "17", "02", "x", "2x", " 2"):
        assert imp.import_service_replicas(count) is None, f"is refused: '{count}'"


# --- The ledger DSN's fields for PgBouncer --------------------------------------------------

DSN = "host=db.example port=5433 dbname=ledger user=import sslmode=verify-full"


def has_field(dsn: str, line: str) -> bool:
    return line in imp.ledger_dsn_fields(dsn)


def refused_naming(dsn: str, text: str) -> bool:
    try:
        imp.ledger_dsn_fields(dsn)
    except imp.Refused as refusal:
        return text in refusal.message
    return False


def test_the_ledger_dsns_fields_for_pgbouncer():
    fields = imp.ledger_dsn_fields(DSN)
    assert "LEDGER_HOST=db.example" in fields, "reads the host"
    assert "LEDGER_PORT=5433" in fields, "reads the port"
    assert "LEDGER_DBNAME=ledger" in fields, "reads the database"
    assert "LEDGER_USER=import" in fields, "reads the user"
    assert has_field(
        "host=db.example dbname=ledger user=import sslmode=verify-full", "LEDGER_PORT=5432"
    ), "takes 5432 for a port it does not name"
    assert "LEDGER_CONNECT_TIMEOUT=10" in fields, (
        "takes ten seconds for a connect timeout it does not name"
    )
    assert has_field(f"{DSN} connect_timeout=7", "LEDGER_CONNECT_TIMEOUT=7"), (
        "reads a connect timeout"
    )
    assert has_field(
        "host = db.example dbname= ledger user =import sslmode=verify-full", "LEDGER_DBNAME=ledger"
    ), "reads spaces around the equals sign as libpq does"
    assert "LEDGER_TCP_KEEPALIVE=1" in fields, "keeps libpq's keepalive defaults when it names none"
    assert "LEDGER_TCP_KEEPIDLE=0" in fields, (
        "leaves the keepalive timings to the system when it names none"
    )
    keepalive = imp.ledger_dsn_fields(
        f"{DSN} keepalives=1 keepalives_idle=60 keepalives_interval=15 keepalives_count=4"
    )
    assert "LEDGER_TCP_KEEPALIVE=1" in keepalive, "maps keepalives"
    assert "LEDGER_TCP_KEEPIDLE=60" in keepalive, "maps keepalives_idle"
    assert "LEDGER_TCP_KEEPINTVL=15" in keepalive, "maps keepalives_interval"
    assert "LEDGER_TCP_KEEPCNT=4" in keepalive, "maps keepalives_count"
    assert "LEDGER_CONNECT_QUERY=" in fields, "has no connect query without options"
    assert has_field(
        f"{DSN} options=-cstatement_timeout=15s",
        "LEDGER_CONNECT_QUERY=connect_query='SET statement_timeout = ''15s'''",
    ), "turns options into a connect query, quoted for PgBouncer"
    assert has_field(
        f"{DSN} options=--lock-timeout=5s",
        "LEDGER_CONNECT_QUERY=connect_query='SET lock_timeout = ''5s'''",
    ), "reads the --name=value form of options too"
    assert has_field(f"{DSN} application_name=import", "LEDGER_APPLICATION_NAME=import"), (
        "keeps the application name"
    )
    assert has_field(f"{DSN} sslrootcert=/etc/roots.pem", "LEDGER_HOST=db.example"), (
        "accepts a root certificate path, which PgBouncer replaces with its own"
    )
    assert refused_naming(
        "host=db.example dbname=ledger user=import sslmode=require", "verify-full"
    ), "refuses sslmode require, which PgBouncer would tighten unasked"
    assert refused_naming("host=db.example dbname=ledger user=import", "verify-full"), (
        "refuses a DSN without sslmode"
    )
    assert refused_naming(f"{DSN} target_session_attrs=read-write", "target_session_attrs"), (
        "refuses a keyword it does not map, naming it"
    )
    assert refused_naming(f"{DSN} password=x", "password"), "refuses a password keyword"
    assert refused_naming("postgresql://import@db.example/ledger", "keyword form"), "refuses a URI"
    assert refused_naming("host=db.example dbname=ledger sslmode=verify-full", "user"), (
        "refuses a DSN without a user"
    )
    assert refused_naming("host=db.example user=import sslmode=verify-full", "dbname"), (
        "refuses a DSN without a database"
    )
    assert refused_naming(
        "host=a.example,b.example dbname=ledger user=import sslmode=verify-full", "host"
    ), "refuses several hosts"
    assert refused_naming(f"{DSN} port=x", "port"), "refuses a port that is no number"
    assert refused_naming(f"{DSN} connect_timeout=0", "connect_timeout"), (
        "refuses a connect timeout below one second"
    )
    assert refused_naming(f"{DSN} options=-c", "options"), (
        "refuses options it cannot turn into one SET"
    )
    assert refused_naming(
        "host=db\\.example dbname=ledger user=import sslmode=verify-full", "backslash"
    ), "refuses a backslash, which libpq reads as an escape"


def test_the_ledger_dsns_fields_exported_for_the_pgbouncer_template(root):
    h, _ = make_host(root)
    imp.import_ledger_fields_export(
        h,
        "filone/import-service#ledger_dsn",
        "host=db.example dbname=ledger user=import sslmode=verify-full",
    )
    env = h.env
    assert (
        f"{env['LEDGER_HOST']} {env['LEDGER_DBNAME']} {env['LEDGER_USER']} {env['LEDGER_PORT']}"
        f" [{env['LEDGER_CONNECT_QUERY']}]"
    ) == "db.example ledger import 5432 []", "exports each field"
    with pytest.raises(Die) as error:
        imp.import_ledger_fields_export(h, "filone/import-service#ledger_dsn", "host=db.example")
    assert "filone/import-service#ledger_dsn" in error.value.message, (
        "stops on a refused DSN, naming the field"
    )


def test_pgbouncers_pool(root):
    h, _ = make_host(root)
    imp.import_pgbouncer_pool_export(h, 2)
    assert f"{h.env['IMPORT_PGBOUNCER_POOL']} {h.env['IMPORT_PGBOUNCER_CLIENTS']}" == "90 180", (
        "is 45 server connections a replica, and twice that in clients"
    )


def test_pgbouncers_auth_file_line():
    assert imp.import_pgbouncer_auth_line("import", "p w") == '"import" "p w"', (
        "quotes the user and password"
    )
    assert imp.import_pgbouncer_auth_line('a"b', 'c"d') == '"a""b" "c""d"', "doubles a double quote"


# --- The site secret file ---------------------------------------------------------------

SECRETS = "/run/fil-one/secrets/import-service"
SITE_SECRET = f"{SECRETS}/site-secret"
LABEL = "filone/import-service#site_secret"
SECRET_A = base64.b64encode(b"a" * 32).decode()
SECRET_B = base64.b64encode(b"b" * 32).decode()


class SiteSecret:
    """One site secret case: a secrets directory, and the last write's outcome."""

    def __init__(self, root: str) -> None:
        self.h, self.output = make_host(root)
        self.h.files.make_dirs(SECRETS)
        self.status = 0
        self.message = ""

    def write(self, value: str) -> None:
        """import_site_secret_file's status: 0 changed, 1 unchanged, 2 refused."""
        self.message = ""
        try:
            self.status = 0 if imp.import_site_secret_file(self.h, LABEL, SITE_SECRET, value) else 1
        except Die as error:
            self.status = 2
            self.message = error.message

    def content(self) -> str:
        return self.h.files.read_text(SITE_SECRET)

    def no_temp_left(self) -> bool:
        return not [name for name in self.h.files.listdir(SECRETS) if name.startswith(".")]

    def refused_unwritten(self, value: str) -> None:
        """The checks every refusal passes."""
        assert self.status != 0, "is refused"
        assert LABEL in self.message, "names the field"
        assert value not in self.message + self.output.getvalue(), "does not print the value"
        assert not self.h.files.exists(SITE_SECRET), "writes no file"
        assert self.no_temp_left(), "leaves no temp file"


def service_reads(data: bytes) -> bool:
    """The service's own check of a site secret file: 32 bytes, or a failure."""
    return len(base64.b64decode(data.strip(), validate=True)) == 32


def test_a_site_secret_first_written(root):
    case = SiteSecret(root)
    case.write(SECRET_A)
    assert case.status == 0, "reports the change"
    assert case.content() == SECRET_A + "\n", "holds the base64 OpenBao holds, with a newline"
    assert service_reads(case.h.files.read_bytes(SITE_SECRET)), "is a file the service reads"
    assert case.h.files.mode(SITE_SECRET) == 0o400, "is read-only to its owner alone"
    assert case.no_temp_left(), "leaves no temp file"
    case.write(SECRET_A)
    assert case.status == 1, "reports no change when written again"
    assert case.no_temp_left(), "leaves no temp file then either"
    case.write(SECRET_B)
    assert case.status == 0, "reports a changed secret as a change"
    assert case.content() == SECRET_B + "\n", "holds the changed secret"


def test_a_site_secret_with_whitespace_around_the_base64(root):
    case = SiteSecret(root)
    case.write(f" {SECRET_A}\n")
    assert case.status == 0, "is accepted"
    assert case.content() == SECRET_A + "\n", "is written without it"
    case.write(SECRET_A)
    assert case.status == 1, "is the same file as the value without it"


# A secret written as hex is valid base64 too, of 48 bytes, so it is refused
# rather than read as some other secret.
@pytest.mark.parametrize("length", [31, 33, 48])
def test_a_site_secret_of_n_bytes(root, length):
    case = SiteSecret(root)
    value = base64.b64encode(b"c" * length).decode()
    case.write(value)
    case.refused_unwritten(value)
    assert "exactly 32 bytes" in case.message, "says why"


def test_a_site_secret_written_as_hex(root):
    case = SiteSecret(root)
    value = "e" * 64
    case.write(value)
    case.refused_unwritten(value)
    assert "hex secret decodes" in case.message, "says a hex secret decodes to 48 bytes"


def test_a_site_secret_that_is_not_base64(root):
    case = SiteSecret(root)
    case.write("not base64 at all!")
    case.refused_unwritten("not base64 at all!")
    assert "not base64" in case.message, "says why"


# Each of these decodes to 32 bytes with a lenient decoder, and the service's
# strict one refuses it.
def test_a_site_secret_in_url_safe_base64(root):
    case = SiteSecret(root)
    value = base64.urlsafe_b64encode(b"\xfb" * 32).decode()
    case.write(value)
    case.refused_unwritten(value)


def test_a_site_secret_without_its_padding(root):
    case = SiteSecret(root)
    value = SECRET_A.removesuffix("=")
    case.write(value)
    case.refused_unwritten(value)


def test_a_site_secret_wrapped_over_two_lines(root):
    case = SiteSecret(root)
    case.write(f"{SECRET_A[:20]}\n{SECRET_A[20:]}")
    case.refused_unwritten(SECRET_A[:20])


# --- Settings back to a placeholder -------------------------------------------------------


def test_settings_back_to_a_placeholder_with_the_service_running(root):
    h, runner, output = docker_host(root)
    runner.containers.add("filone-import-service")
    imp.import_service_remove(h, "filone-import-service")
    # succeeds: no Die above.
    assert runner.ran("docker inspect --type container filone-import-service"), (
        "inspects it as a container"
    )
    assert runner.ran("docker rm -f filone-import-service"), "removes the container"
    stdout = output.stdout.getvalue()
    assert "still runs" not in stdout, "does not claim it is running"
    assert "removing filone-import-service" in stdout, "says what it removes"


def test_settings_back_to_a_placeholder_with_no_container(root):
    h, runner, _ = docker_host(root)
    imp.import_service_remove(h, "filone-import-service")
    assert not runner.ran_matching(r"^docker rm"), "removes nothing"


def test_settings_back_to_a_placeholder_with_the_docker_daemon_not_answering(root):
    h, runner, _ = docker_host(root)
    runner.down = True
    with pytest.raises(Die) as error:
        imp.import_service_remove(h, "filone-import-service")
    assert not runner.ran_matching(r"^docker rm"), "removes nothing"
    assert "could not ask Docker" in error.value.message, "says why"


def test_settings_back_to_a_placeholder_with_two_replicas_running(root):
    h, runner, _ = docker_host(root)
    runner.replicas = ["id-1", "id-2"]
    imp.import_service_remove_replicas(h)
    assert runner.ran(
        "docker ps -aq --filter label=com.docker.compose.project=filone-apps"
        " --filter label=com.docker.compose.service=import-service"
    ), "finds them by the service's compose labels"
    assert runner.ran("docker rm -f id-1"), "removes the first"
    assert runner.ran("docker rm -f id-2"), "removes the second"


def test_settings_back_to_a_placeholder_with_no_replica(root):
    h, runner, _ = docker_host(root)
    imp.import_service_remove_replicas(h)
    assert not runner.ran_matching(r"^docker rm"), "removes nothing"


def test_settings_back_to_a_placeholder_replicas_with_the_docker_daemon_not_answering(root):
    h, runner, _ = docker_host(root)
    runner.down = True
    with pytest.raises(Die) as error:
        imp.import_service_remove_replicas(h)
    assert "could not list" in error.value.message, "says why"


def test_container_exists(root):
    h, runner, _ = docker_host(root)
    assert lib.container_exists(h, "filone-import-service") == 1, "returns 1 for no such container"
    runner.containers.add("filone-import-service")
    assert lib.container_exists(h, "filone-import-service") == 0, "returns 0 for a container"
    runner.down = True
    assert lib.container_exists(h, "filone-import-service") == 2, (
        "returns 2 when the daemon does not answer"
    )


# --- Not covered by lib.test.sh: the health helpers reconcile and deploy-import use ---------


class Health(FakeRunner):
    """docker inspect answers each id's state from states; restart fails for failing."""

    def __init__(self, states: dict[str, str], failing: str = "") -> None:
        super().__init__()
        self.states = states
        self.failing = failing

    def cmd_docker(self, call: Call) -> Result:
        if call.argv[1] == "inspect":
            state = self.states.get(call.argv[-1])
            return Result(0, state + "\n") if state is not None else Result(1, "", "no such\n")
        if call.argv[1] == "restart":
            return Result(1 if call.argv[-1] == self.failing else 0)
        if call.argv[1] == "image":
            return Result(0, self.states.get("label", "") + "\n")
        return Result(1)


def test_unhealthy_containers_and_their_restart(root):
    runner = Health({"a": "running healthy", "b": "running unhealthy", "c": "exited "})
    h, output = make_host(root, runner=runner)
    assert imp.unhealthy_containers(h, ["a", "b", "c"]) == ["b"], "lists only the unhealthy one"
    assert imp.unhealthy_containers(h, ["a", "x"]) is None, "fails on one Docker cannot inspect"
    assert "could not inspect container x\n" in output.stderr.getvalue(), "says which"
    assert imp.restart_unhealthy(h, "import-service", ["b"]), "restarts it"
    assert runner.ran("docker restart b"), "by itself"
    assert "  import-service: container b is unhealthy; restarting it alone\n" in (
        output.stdout.getvalue()
    ), "says so"
    runner.failing = "b"
    assert not imp.restart_unhealthy(h, "import-service", ["b", "a"]), "fails when one fails"
    assert not runner.ran("docker restart a"), "stops at the first failure"
    assert "could not restart import-service's container b\n" in output.stderr.getvalue(), (
        "says which"
    )


def test_import_image_is_stateless(root):
    runner = Health({"label": "5"})
    h, _ = make_host(root, runner=runner)
    assert imp.import_image_is_stateless(h, "img"), "schema version 5 is stateless"
    runner.states["label"] = ""
    assert not imp.import_image_is_stateless(h, "img"), "an unlabelled image is not"
