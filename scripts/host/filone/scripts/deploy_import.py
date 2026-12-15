"""Bring the import service to what the checkout says, on a node whose apps
compose.yml defines it. It touches the import service's containers (the one
process, or the replicas with their load balancer and PgBouncer) and nothing
else: it never starts, stops or recreates a Piri, Ingot or Bucket
Intelligence.

deploy-apps.py runs it last, after the Piris and Ingot are deployed and their
hashes recorded. reconcile.py runs it on its own while the retry marker is
present and no commit has touched the apps project. Neither caller fails when
this does: it logs a warning, exits non-zero and leaves the marker, and the
next reconcile pass runs it again.

Until every setting import_service_placeholders checks is filled in, it says
which are left, removes a container an earlier deploy left running, and exits
0 without starting anything and without a marker: there is nothing to retry
until a commit fills them, and that commit deploys the apps, which runs this.

In order: the firewall table from the host's client list, so the published
port is never open without it (with replicas, then the load balancer's bind,
which keeps it from starting until then); the service's address on the filone
network; its secrets from OpenBao; its image, pulled with a registry login
that lives only in the secrets tmpfs for the length of the pull; then the
container, recreated only when something it reads changed.

IMPORT_SERVICE_REPLICAS in node.env picks how it runs. Empty, the service is
one process with a fixed address that publishes the port, and no import-lb or
import-pgbouncer container is left. Set, the service runs as that many
replicas (apps/import-replicas.yml), each terminating its own mutual TLS,
behind import-lb, which publishes the port, with import-pgbouncer in front of
the ledger. That needs an image that keeps its state in the ledger, which this
checks before it starts anything. PgBouncer is deployed and healthy first,
then the replicas, then the load balancer, which takes the port the single
process gives up.
"""

from __future__ import annotations

import re

from filone import estate, lib, openbao
from filone import import_service as imp
from filone import node as node_mod
from filone.node import BAO_MOUNT, Node
from filone.system import DEVNULL, PASS, Die, Host, Result, Stream, shell_words

SERVICE = "import-service"
CONTAINER = "filone-import-service"
LB = "import-lb"
LB_CONTAINER = "filone-import-lb"
PGBOUNCER = "import-pgbouncer"
PGBOUNCER_CONTAINER = "filone-import-pgbouncer"
# PgBouncer's image user and group, which compose.yml runs it as. It reads its
# config and auth file from the tmpfs, so they are its own.
PGBOUNCER_UID = "998"
PGBOUNCER_GID = "996"
# The image's user, which compose.yml runs it as. Its files on the tmpfs are
# owned by it, since it cannot read root's.
SERVICE_UID = "10001"
# The OpenBao path, under the node's mount, that holds every secret below.
BAO_PATH = "import-service"
HASH_NAME = f"apps-{SERVICE}"

_PINNED = re.compile(r"[^@ \t\n\v\f\r]+:[^@ \t\n\v\f\r]+@sha256:[0-9a-f]{64}")
_PORT = re.compile(r"[1-9][0-9]{0,4}")


def pinned(reference: str) -> bool:
    return _PINNED.fullmatch(reference) is not None


def _exited(result: Result) -> None:
    """Stop where bash's set -e stopped the script: on a command that failed unguarded.

    Bash exited with the command's status and only the command's own message,
    which it has already printed.
    """
    if not result.ok:
        raise _Exit(result.status)


class _Exit(Exception):
    """set -e ending the script with a command's status, with no message of its own."""

    def __init__(self, status: int) -> None:
        super().__init__(status)
        self.status = status


class Deploy:
    """One run, with the state the bash script kept in globals."""

    def __init__(self, n: Node) -> None:
        self.n = n
        self.h = n.h
        secrets = n.secrets_dir
        self.pgbouncer_secrets = f"{secrets}/import-pgbouncer"
        # An empty directory the load balancer binds with create_host_path:
        # false. A reboot empties the tmpfs, so dockerd cannot start the load
        # balancer at boot, and with it publish the port, until this script has
        # loaded the firewall table and created the directory again.
        self.lb_gate = f"{secrets}/import-lb"
        self.service_secrets = f"{secrets}/import-service"
        # reconcile.py reads this as a reason to run this script on its next pass.
        self.import_retry = f"{n.state_dir}/import-retry"
        self.replicas = ""
        self.image = ""
        # The Docker config directory of a pull in progress, as the real path
        # mktemp printed, removed on the way out whatever happens.
        self.docker_config = ""
        self.rendered = False
        self.pgbouncer_rendered = False

    # --- Commands --------------------------------------------------------------

    def compose_import(
        self,
        n: Node,
        *args: str,
        input: str | None = None,
        stdout: Stream = "capture",
        stderr: Stream = "capture",
        timeout: float | None = None,
    ) -> Result:
        """The service with the file that turns it into replicas, when there are any.

        Every compose call below goes through this, so the hash, the image check
        and the health wait see the definition that runs.
        """
        if self.replicas:
            p = n.h.files.path
            args = (
                "-f",
                p(f"{n.node_dir}/apps/compose.yml"),
                "-f",
                p(f"{n.node_dir}/apps/import-replicas.yml"),
                *args,
            )
        return lib.compose_apps(
            n, *args, input=input, stdout=stdout, stderr=stderr, timeout=timeout
        )

    def compose_up(self, *args: str) -> None:
        _exited(self.compose_import(self.n, *args, stdout=PASS, stderr=PASS))

    def install_dir(self, path: str, mode: str, owner: tuple[str, str] | None = None) -> Result:
        argv = ["install", "-d", "-m", mode]
        if owner is not None:
            argv += ["-o", owner[0], "-g", owner[1]]
        return self.h.run(*argv, self.h.files.path(path), stdout=PASS, stderr=PASS)

    def chown_all(self, directory: str, owner: str) -> bool:
        """chown <owner> <directory>/*: every name the glob matches, or the glob itself."""
        names = [name for name in self.h.files.listdir(directory) if not name.startswith(".")]
        paths = [self.h.files.path(f"{directory}/{name}") for name in names] or [
            self.h.files.path(f"{directory}/*")
        ]
        return self.h.run("chown", owner, *paths, stdout=PASS, stderr=PASS).ok

    def bao_get(self, field: str) -> str:
        return openbao.bao_get(self.n, BAO_PATH, field)

    # --- Rendering -------------------------------------------------------------

    def render(self, changed: bool) -> None:
        """Each changed file forgets the recorded hash at once.

        So a run that dies part way through still leaves the service marked
        changed for the next pass.
        """
        if lib.forget_hash_on_change(self.n, HASH_NAME, changed):
            self.rendered = True

    def render_pgbouncer(self, changed: bool) -> None:
        if lib.forget_hash_on_change(self.n, f"apps-{PGBOUNCER}", changed):
            self.pgbouncer_rendered = True

    def plain_value(self, field: str, value: str) -> None:
        """A value written into the single-quoted env file or the password file.

        One line, no quote. Named in the message, never printed.
        """
        if "'" in value or "\n" in value or "\r" in value:
            raise Die(
                f"OpenBao's {BAO_MOUNT}/{BAO_PATH}#{field} holds a quote or a line break,"
                " which the\n"
                "       service's env file cannot carry. Store it again without one."
            )

    def remove_if_present(self, path: str) -> bool:
        """Remove a rendered file that is no longer wanted.

        Answers "changed" as write_secret_file does: True when there was one to
        remove.
        """
        if not self.h.files.exists(path):
            return False
        try:
            self.h.files.remove(path)
        except OSError:
            raise Die(f"could not remove {path}") from None
        return True

    # --- The run ---------------------------------------------------------------

    def run(self) -> int:
        n, h = self.n, self.h
        # Read without interpolation, as piri_services does, so a node without
        # the service never asks OpenBao for its secrets.
        services = h.run(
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
        if not services.ok:
            raise Die(f"could not read the services in nodes/{n.name}/apps/compose.yml")
        if SERVICE not in services.out.split("\n"):
            h.files.remove(self.import_retry)
            return 0

        h.say(f"=== deploy the import service ({n.name}) ===")

        unset_settings = imp.import_service_placeholders(n)
        if unset_settings:
            h.say("  not configured, so not started. Still a placeholder:")
            for name in unset_settings:
                h.say(f"    {name}")
            h.say("  docs/runbook/set-up-import-service.md says where each comes from.")
            imp.import_service_remove(h, LB_CONTAINER)
            imp.import_service_remove(h, PGBOUNCER_CONTAINER)
            imp.import_service_remove(h, CONTAINER)
            imp.import_service_remove_replicas(h)
            h.files.remove_tree(self.pgbouncer_secrets)
            h.files.remove_tree(self.lb_gate)
            h.files.remove(self.import_retry)
            return 0

        value = n.var("IMPORT_SERVICE_REPLICAS")
        replicas = imp.import_service_replicas(value)
        if replicas is None:
            raise Die(
                f"IMPORT_SERVICE_REPLICAS in nodes/{n.name}/node.env is '{value}'; leave\n"
                "       it empty for one process, or set a number from 2 to 16."
            )
        self.replicas = replicas

        # Written first and removed only once the service passes its health
        # wait, so any failure on the way, a die included, leaves it for the
        # next pass.
        h.files.touch(self.import_retry)
        try:
            self.deploy()
        except Die as error:
            # As die printed it, ahead of the EXIT trap's warning.
            h.warn(f"ERROR: {error.message}")
            self.finish(error.status)
            return error.status
        except _Exit as error:
            self.finish(error.status)
            return error.status
        except BaseException:
            self.finish(1)
            raise
        self.finish(0)
        return 0

    def finish(self, status: int) -> None:
        """The bash EXIT trap: remove a pull's Docker config, and warn on a failure."""
        if self.docker_config:
            self.h.files.remove_tree(self.docker_config)
            self.docker_config = ""
        if status == 0:
            return
        self.h.warn(
            "WARNING: the import service is not deployed and healthy.",
            "         Piri and Ingot are not affected; the next reconcile pass retries it.",
        )

    def deploy(self) -> None:
        n, h = self.n, self.h

        if not openbao.bao_is_unsealed(n):
            raise Die("OpenBao is sealed; run deploy-platform.py first")

        # compose_apps reads apps.env, which deploy-apps.py renders into the
        # tmpfs. A reboot empties it, and the first reconcile pass after boot
        # runs the apps deploy that renders it again.
        if not h.files.is_file(f"{n.secrets_dir}/apps.env"):
            raise Die(f"{n.secrets_dir}/apps.env is missing; run deploy-apps.py")

        self.image = imp.import_service_image(n)
        if not pinned(self.image):
            raise Die(
                f"IMPORT_SERVICE_IMAGE in nodes/{n.name}/apps/versions.env is not pinned as\n"
                "       <image>:<tag>@sha256:<digest>."
            )
        if self.replicas:
            for pin in ("IMPORT_LB_IMAGE", "IMPORT_PGBOUNCER_IMAGE"):
                if not pinned(imp.apps_pin(n, pin)):
                    raise Die(
                        f"{pin} in nodes/{n.name}/apps/versions.env is not pinned as\n"
                        "       <image>:<tag>@sha256:<digest>."
                    )
        port = n.var("IMPORT_SERVICE_PORT")
        if not (_PORT.fullmatch(port) and int(port) <= 65535):
            raise Die(f"IMPORT_SERVICE_PORT in nodes/{n.name}/node.env is '{port}', not a port.")
        if not imp.import_recovery_key_is_hex(n.var("IMPORT_SERVICE_RECOVERY_PUBLIC_KEY")):
            raise Die(
                f"IMPORT_SERVICE_RECOVERY_PUBLIC_KEY in nodes/{n.name}/node.env is not hex, two\n"
                "       digits a byte."
            )

        self.firewall()
        self.address()
        self.render_secrets()
        self.pull()
        self.deploy_services()

        h.files.remove(self.import_retry)
        h.say("=== import service deploy complete ===")

    # --- 1. Firewall -----------------------------------------------------------

    def firewall(self) -> None:
        n, h = self.n, self.h
        h.say("[1/5] Firewall")
        _exited(h.run(f"{n.checkout}/scripts/host/import-firewall.py", stdout=PASS, stderr=PASS))
        if self.replicas and not self.install_dir(self.lb_gate, "0555").ok:
            raise Die(f"could not create {self.lb_gate}")

    # --- 2. Address ------------------------------------------------------------

    def address(self) -> None:
        """The service's fixed address on the filone network.

        The service refuses the wildcard address, and its healthcheck dials the
        same address, so the container gets a fixed one, import_service_address's.
        Derived here rather than committed. A container that already holds it
        stops the deploy rather than sharing it.
        """
        h = self.h
        h.say("[2/5] Address on the filone network")
        if self.replicas:
            # Each replica listens on the address its own host name resolves to.
            h.say(f"  none fixed: {self.replicas} replicas")
            return
        inspected = h.run(
            "docker",
            "network",
            "inspect",
            "-f",
            "{{(index .IPAM.Config 0).Subnet}}",
            "filone",
            stderr=PASS,
        )
        if not inspected.ok:
            raise Die("could not read the subnet of the filone network")
        subnet = inspected.out
        try:
            address = imp.import_service_address(subnet)
        except imp.Refused as refusal:
            h.warn(refusal.message)
            raise Die(
                f"could not derive the service's address from the filone network's {subnet}"
            ) from None
        listed = h.run(
            "docker",
            "network",
            "inspect",
            "-f",
            '{{range .Containers}}{{.Name}} {{.IPv4Address}}{{"\\n"}}{{end}}',
            "filone",
            stderr=PASS,
        )
        if not listed.ok:
            raise Die("could not list the containers on the filone network")
        # awk '{ split($2, a, "/") } a[1] == address && $1 != self { print $1 }'
        holders = []
        for line in listed.out.split("\n"):
            fields = line.split()
            name = fields[0] if fields else ""
            held = fields[1].split("/", 1)[0] if len(fields) > 1 else ""
            if held == address and name != CONTAINER:
                holders.append(name)
        if holders:
            holder = "\n".join(holders)
            raise Die(
                f"{holder} holds {address} on the filone network, the address the\n"
                f"       import service listens on. Recreate {holder} so Docker gives it another."
            )
        h.env["IMPORT_SERVICE_CONTAINER_ADDRESS"] = address
        h.say(f"  {address}")

    # --- 3. Render -------------------------------------------------------------

    def render_secrets(self) -> None:
        """Each read before it is used, so a missing secret ends the run.

        Rather than rendering an empty one. The PEMs get back the trailing
        newline OpenBao drops. Each changed file forgets the recorded hash at
        once, so a run that dies part way through still leaves the service
        marked changed for the next pass.
        """
        n, h = self.n, self.h
        secrets = self.service_secrets
        h.say("[3/5] Rendering the service's secrets")
        _exited(self.install_dir(secrets, "0500", (SERVICE_UID, SERVICE_UID)))

        tls_cert = self.bao_get("tls_cert")
        self.render(lib.write_secret_file(h, f"{secrets}/server.pem", f"{tls_cert}\n"))
        tls_key = self.bao_get("tls_key")
        self.render(lib.write_secret_file(h, f"{secrets}/server-key.pem", f"{tls_key}\n"))
        client_ca = self.bao_get("client_ca")
        self.render(lib.write_secret_file(h, f"{secrets}/client-ca.pem", f"{client_ca}\n"))
        del tls_cert, tls_key, client_ca

        # libpq's password file, matching any host, port, database and user,
        # since the DSN names them.
        ledger_password = self.bao_get("ledger_password")
        self.plain_value("ledger_password", ledger_password)
        pgpass = imp.import_pgpass_line(ledger_password)
        self.render(lib.write_secret_file(h, f"{secrets}/pgpass", f"{pgpass}\n"))
        del ledger_password, pgpass

        s3_secret_key = self.bao_get("s3_secret_key")
        self.render(lib.write_secret_file(h, f"{secrets}/s3-secret-key", s3_secret_key))
        del s3_secret_key

        # The site secret every pack's keys derive from. OpenBao holds it as
        # base64 of exactly 32 bytes and the file holds the same text, which
        # the service decodes itself. import_site_secret_file refuses a value
        # the service would refuse.
        site_secret = self.bao_get("site_secret")
        self.render(
            imp.import_site_secret_file(
                h, f"{BAO_MOUNT}/{BAO_PATH}#site_secret", f"{secrets}/site-secret", site_secret
            )
        )
        del site_secret

        # The buckets the service assigns accounts to, in fill order, which
        # create-estate-buckets.py writes. Without a list the service assigns
        # none and every account's packs go to IMPORT_SERVICE_S3_BUCKET, and a
        # list rendered before is removed. A list the service would refuse
        # stops the deploy here.
        field = estate.ESTATE_BUCKETS_BAO_FIELD
        if openbao.bao_has(n, BAO_PATH, field):
            buckets = self.bao_get(field)
            why = estate.bucket_list_valid(buckets)
            if why is not None:
                raise Die(
                    f"OpenBao's {BAO_MOUNT}/{BAO_PATH}#{field} is not a list the service\n"
                    f"       would read: {why}"
                )
            self.render(lib.write_secret_file(h, f"{secrets}/buckets", f"{buckets}\n"))
            h.env["IMPORT_SERVICE_S3_BUCKETS_FILE"] = "/run/import/buckets"
            h.say(f"  {estate.count_lines(buckets)} buckets to assign accounts from")
            del buckets
        else:
            self.render(self.remove_if_present(f"{secrets}/buckets"))
            h.env["IMPORT_SERVICE_S3_BUCKETS_FILE"] = ""

        # The service reads its files as its own user; compose reads the env
        # file as root.
        if not self.chown_all(secrets, f"{SERVICE_UID}:{SERVICE_UID}"):
            raise Die(f"could not give {secrets} to the service's user")

        dsn = self.bao_get("ledger_dsn")
        access_key_id = self.bao_get("s3_access_key_id")
        self.plain_value("ledger_dsn", dsn)
        self.plain_value("s3_access_key_id", access_key_id)
        # The password lives in the password file; libpq would use one in the
        # DSN first, and the DSN is the less guarded of the two.
        if imp.ledger_dsn_has_password(dsn):
            raise Die(
                f"OpenBao's {BAO_MOUNT}/{BAO_PATH}#ledger_dsn carries a password. Store the DSN\n"
                "       without it; the password goes in #ledger_password."
            )

        if self.replicas:
            dsn = self.render_pgbouncer_files(dsn)

        h.env["IMPORT_SERVICE_LEDGER_DSN"] = dsn
        h.env["IMPORT_SERVICE_S3_ACCESS_KEY_ID"] = access_key_id
        self.render(
            lib.render_template(
                h,
                f"{n.node_dir}/apps/templates/import-service.env.tpl",
                f"{n.secrets_dir}/import-service.env",
            )
        )
        for name in (
            "IMPORT_SERVICE_LEDGER_DSN",
            "IMPORT_SERVICE_S3_ACCESS_KEY_ID",
            "IMPORT_SERVICE_S3_BUCKETS_FILE",
        ):
            h.env.pop(name, None)

    def render_pgbouncer_files(self, ledger_dsn: str) -> str:
        """PgBouncer's config and auth file; the DSN that names PgBouncer, returned.

        With replicas, PgBouncer holds the connection to the ledger: its
        database line, timeouts and keepalives come from the DSN, its pool from
        the replica count, and its auth file from the same password the
        replicas' password file carries, which they send it over SCRAM. The
        replicas get a DSN that names PgBouncer instead. Each changed file
        forgets PgBouncer's recorded hash, as the service's do.
        """
        n, h = self.n, self.h
        secrets = self.pgbouncer_secrets
        imp.import_ledger_fields_export(h, f"{BAO_MOUNT}/{BAO_PATH}#ledger_dsn", ledger_dsn)
        imp.import_pgbouncer_pool_export(h, int(self.replicas))
        _exited(self.install_dir(secrets, "0500", (PGBOUNCER_UID, PGBOUNCER_GID)))
        self.render_pgbouncer(
            lib.render_template(
                h,
                f"{n.node_dir}/apps/templates/import-pgbouncer.ini.tpl",
                f"{secrets}/pgbouncer.ini",
            )
        )
        ledger_password = self.bao_get("ledger_password")
        auth_line = imp.import_pgbouncer_auth_line(h.env["LEDGER_USER"], ledger_password)
        self.render_pgbouncer(lib.write_secret_file(h, f"{secrets}/userlist.txt", f"{auth_line}\n"))
        del ledger_password, auth_line
        if not self.chown_all(secrets, f"{PGBOUNCER_UID}:{PGBOUNCER_GID}"):
            raise Die(f"could not give {secrets} to PgBouncer's user")
        env = h.env
        dsn = f"host={PGBOUNCER} port=6432 dbname={env['LEDGER_DBNAME']} user={env['LEDGER_USER']}"
        dsn += f" sslmode=disable connect_timeout={env['LEDGER_CONNECT_TIMEOUT']}"
        if env.get("LEDGER_APPLICATION_NAME"):
            dsn += f" application_name={env['LEDGER_APPLICATION_NAME']}"
        for name in (
            "IMPORT_PGBOUNCER_POOL",
            "IMPORT_PGBOUNCER_CLIENTS",
            "LEDGER_HOST",
            "LEDGER_PORT",
            "LEDGER_DBNAME",
            "LEDGER_USER",
            "LEDGER_CONNECT_TIMEOUT",
            "LEDGER_APPLICATION_NAME",
            "LEDGER_CONNECT_QUERY",
            "LEDGER_TCP_KEEPALIVE",
            "LEDGER_TCP_KEEPIDLE",
            "LEDGER_TCP_KEEPINTVL",
            "LEDGER_TCP_KEEPCNT",
        ):
            env.pop(name, None)
        return dsn

    # --- 4. Pull ---------------------------------------------------------------

    def pull(self) -> None:
        """Only when the host lacks the pinned image, as deploy-apps.py pulls.

        The image is private: the login goes into a Docker config directory on
        the secrets tmpfs, used for this one pull and removed with it, so no
        registry credential is left on the disk. The token reaches docker on
        stdin.
        """
        n, h = self.n, self.h
        image = self.image
        h.say("[4/5] Image")
        if h.run("docker", "image", "inspect", image, stdout=DEVNULL, stderr=DEVNULL).ok:
            h.say("  present")
        else:
            registry = image.split("/", 1)[0]
            username = self.bao_get("registry_username")
            token = self.bao_get("registry_token")
            made = h.run(
                "mktemp", "-d", h.files.path(f"{n.secrets_dir}/.docker.XXXXXX"), stderr=PASS
            )
            if not made.ok:
                raise Die(f"mktemp failed in {n.secrets_dir}")
            self.docker_config = made.out
            config = {"DOCKER_CONFIG": self.docker_config}
            login = h.run(
                "docker",
                "login",
                registry,
                "--username",
                username,
                "--password-stdin",
                extra_env=config,
                input=f"{token}\n",
                stdout=DEVNULL,
                stderr=PASS,
            )
            del token
            if not login.ok:
                raise Die(
                    f"could not log in to {registry} with {BAO_MOUNT}/{BAO_PATH}#registry_username"
                )
            pulled = h.run(
                "docker", "pull", "--quiet", image, extra_env=config, stdout=DEVNULL, stderr=PASS
            )
            if not pulled.ok:
                raise Die(f"could not pull {image}")
            h.files.remove_tree(self.docker_config)
            self.docker_config = ""
            h.say("  pulled")

        if self.replicas:
            # An image from before the ledger held the imports keeps them in
            # process memory, so replicas of it would answer for each other
            # wrongly. Read from the image's label, with nothing run.
            if not imp.import_image_is_stateless(h, image):
                raise Die(
                    f"IMPORT_SERVICE_REPLICAS is set in nodes/{n.name}/node.env, but {image}\n"
                    "       keeps its imports in process memory: it has no"
                    " io.fil-one.import-service.stateless=5\n"
                    "       label. Pin an image that has, or leave IMPORT_SERVICE_REPLICAS empty."
                )
            # Both are public images.
            _exited(
                self.compose_import(
                    n,
                    "pull",
                    "--quiet",
                    "--policy",
                    "missing",
                    PGBOUNCER,
                    LB,
                    stdout=PASS,
                    stderr=PASS,
                )
            )
            h.say("  the load balancer's and PgBouncer's images are present")

    # --- 5. Deploy -------------------------------------------------------------

    def start_unchanged(self, service: str) -> None:
        """Start a service whose image and definition match what was recorded.

        As deploy-rag's: and bring back a container that went unhealthy after it
        was. One process is recreated, as always. A replica is restarted on its
        own, by restart_unhealthy, which reconcile.py also runs on every pass;
        the up after it restores the replica count.
        """
        h = self.h
        listed = self.compose_import(self.n, "ps", "-aq", service, stderr=PASS)
        if not listed.ok:
            raise Die(f"could not list {service}'s containers")
        unhealthy = imp.unhealthy_containers(h, shell_words(listed.out))
        if unhealthy is None:
            raise Die(f"could not inspect {service}'s containers")
        if not unhealthy:
            h.say(f"  {service}: nothing changed")
        elif not self.replicas:
            h.say(f"  {service}: nothing changed, but it is unhealthy; recreating it")
            self.compose_up("up", "-d", "--force-recreate", "--no-deps", service)
            return
        elif not imp.restart_unhealthy(h, service, unhealthy):
            raise Die(f"could not restart {service}'s unhealthy container")
        self.compose_up("up", "-d", "--no-recreate", "--no-deps", service)

    def deploy_one(self, service: str, name: str, changed: bool) -> None:
        """Deploy one service and wait for it.

        Recreated when changed, or when its image or definition differs from
        what was recorded under name.
        """
        n = self.n
        if lib.image_differs(n, self.compose_import, service):
            changed = True
        digest = lib.compose_config_hash(n, self.compose_import, service)
        if lib.config_changed(n, name, digest):
            changed = True
        if changed:
            self.compose_up("up", "-d", "--force-recreate", "--no-deps", service)
        else:
            self.start_unchanged(service)
        lib.wait_healthy(n, self.compose_import, 180, [service])
        lib.config_hash_record(n, name, digest)

    def deploy_services(self) -> None:
        """Same change detection as deploy-rag's.

        --no-recreate alone would never apply a new digest or a re-rendered
        file to a running container.
        """
        n, h = self.n, self.h
        h.say("[5/5] The service")
        if self.replicas:
            # One at a time, each healthy before the next: replicas that start
            # before PgBouncer listens fail their start check, and the load
            # balancer can only take the port once the single process,
            # recreated as replicas, gives it up.
            h.say(
                f"  {self.replicas} replicas behind {LB}, with {PGBOUNCER} in front of the ledger"
            )
            self.deploy_one(PGBOUNCER, f"apps-{PGBOUNCER}", self.pgbouncer_rendered)
            self.deploy_one(SERVICE, HASH_NAME, self.rendered)
            self.deploy_one(LB, f"apps-{LB}", False)
        else:
            # The load balancer, when replicas ran before, holds the port.
            imp.import_service_remove(h, LB_CONTAINER)
            imp.import_service_remove(h, PGBOUNCER_CONTAINER)
            h.files.remove_tree(self.pgbouncer_secrets)
            h.files.remove_tree(self.lb_gate)
            h.files.remove(f"{n.state_dir}/apps-{LB}.sha256")
            h.files.remove(f"{n.state_dir}/apps-{PGBOUNCER}.sha256")
            self.deploy_one(SERVICE, HASH_NAME, self.rendered)


def main(h: Host, argv: list[str]) -> int:
    n = node_mod.load(h)
    node_mod.take_deploy_lock(n)
    return Deploy(n).run()
