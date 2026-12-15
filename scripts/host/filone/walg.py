"""The Postgres WAL archive: WAL-G sends every WAL segment, from Postgres's
archive_command, and a daily base backup, from a container of its own, to the
backup bucket. The Python form of lib/walg.sh.

The functions here use filone.lib's and filone.node's helpers, such as
node_takes_backups, load_backup_target, write_secret_file and
sync_systemd_units.

Two settings turn it on, and a node with neither gets nothing from this
module: no file, no timer, no query.

  WALG_VERSION and WALG_SHA256 in node.env  pin WAL-G; install-tools.py
                                            installs it. node_has_walg.
  POSTGRES_ARCHIVE_MODE=on in               starts Postgres with archiving
  platform/versions.env                     on. node_archives_wal.

docs/decisions/2026-12-postgres-wal-archive.md says why it is built this way.
"""

from __future__ import annotations

import contextlib
import hashlib
import json
import re
from collections.abc import Generator

from filone import lib, openbao
from filone import node as node_mod
from filone.node import Node
from filone.system import CAPTURE, DEVNULL, PASS, Die, Host, Result, Stream

# The postgres user of the Postgres image, which archive_command and the base
# backup run as, and so the owner of WAL-G's config.
POSTGRES_UID = 999

# A directory on tmpfs that compose.yml binds into the Postgres container
# whole, as /etc/wal-g. It holds:
#
#   <system identifier>.json  WAL-G's config for the cluster with that
#                             identifier, with the backup key in it
#   wal-g-version             the WAL-G version archive_command runs
#   discard-wal               the off switch, set by hand; see below
#   basebackup-archive        the archive the last good base backup went to,
#                             and basebackup-running, a run's claim on it;
#                             see postgres_backup_record
#   ca-certificates.crt       a copy of the host's CA bundle, which WAL-G
#                             verifies the bucket's certificate against: the
#                             Postgres image ships no CA certificates
#
# A directory rather than a file, and one Docker may create: tmpfs is empty
# after a reboot and Postgres has to start before a reconcile pass renders the
# config again. A missing config only fails archive_command, which Postgres
# retries, keeping the segment in pg_wal.
WALG_DIR = "/run/fil-one/walg"

# The off switch. While this file exists, archive_command reports every
# segment archived without uploading it, so pg_wal stops growing and the
# archive gains a gap. For an archive that is failing faster than it can be
# fixed and a control volume that would fill first; docs/RUNBOOK.md says when
# to use it. On tmpfs, so a reboot clears it.
WALG_DISCARD = f"{WALG_DIR}/discard-wal"

# install-tools.py installs each pinned WAL-G as <version>/wal-g under this
# directory, which compose.yml binds into the Postgres container as /opt/wal-g.
WALG_LIB = "/usr/local/lib/fil-one/wal-g"

# The host's CA bundle, copied into WALG_DIR for WAL-G, unless
# FILONE_HOST_CA_BUNDLE in the environment names another. The Postgres image
# has no ca-certificates package, so without it every upload fails with
# "x509: certificate signed by unknown authority".
HOST_CA_BUNDLE = "/etc/ssl/certs/ca-certificates.crt"

POSTGRES_BACKUP_SERVICE = "filone-postgres-backup.service"
POSTGRES_BACKUP_TIMER = "filone-postgres-backup.timer"

# Every base backup run holds this lock while it runs, whether the timer, a
# reconcile pass or a person started it. The unit's ExecStopPost names it too.
POSTGRES_BACKUP_LOCK = "/run/fil-one/postgres-backup.lock"

# The base backup runs in a container of its own, so that its memory and CPU
# are bounded apart from Postgres's. In the Docker test of WAL-G v3.0.10 on a
# 4.9 GB cluster, its peak resident memory was 170 to 230 MiB at an upload
# concurrency of 1 or 2 and 310 MiB at 16, and 2 took 18 to 22 seconds against
# 25 to 26 at 1. The cgroup limit counts page cache too, which the kernel
# reclaims under it.
POSTGRES_BACKUP_CONTAINER = "filone-postgres-backup"
POSTGRES_BACKUP_CONCURRENCY = 2
POSTGRES_BACKUP_MEMORY = "1g"
POSTGRES_BACKUP_CPUS = 2

# How long each Docker call that reads Postgres waits, in seconds, unless
# FILONE_POSTGRES_WAL_DOCKER_WAIT in the environment says otherwise: lib.sh's
# setting, shared with stamp_postgres_wal. Past psql's own ten, so psql's
# timeout ends a slow query first and the kill is left for a Docker daemon
# that has stopped answering.
POSTGRES_WAL_DOCKER_WAIT = 20.0

_PUBLIC_BEGIN = "-----BEGIN PGP PUBLIC KEY BLOCK-----"
_PUBLIC_END = "-----END PGP PUBLIC KEY BLOCK-----"


def host_ca_bundle(h: Host) -> str:
    """${FILONE_HOST_CA_BUNDLE:-/etc/ssl/certs/ca-certificates.crt}"""
    return h.env.get("FILONE_HOST_CA_BUNDLE") or HOST_CA_BUNDLE


def _docker_wait(h: Host) -> float:
    value = h.env.get("FILONE_POSTGRES_WAL_DOCKER_WAIT") or ""
    try:
        return float(value)
    except ValueError:
        return POSTGRES_WAL_DOCKER_WAIT


def node_has_walg(n: Node) -> bool:
    """Whether this node is set up to archive: it takes backups and pins WAL-G.

    Everything in this module returns straight away on a node that is not.
    """
    return node_mod.node_takes_backups(n) and bool(n.var("WALG_VERSION"))


def postgres_archive_mode_wanted(n: Node) -> str:
    """The archive_mode the node's platform/versions.env starts Postgres with.

    compose.yml interpolates it from the same line. Unquoted, as the file
    writes it: the last POSTGRES_ARCHIVE_MODE= line's value, as it stands.
    """
    text = n.h.files.read_or(f"{n.node_dir}/platform/versions.env")
    value = ""
    for line in text.split("\n"):
        if line.startswith("POSTGRES_ARCHIVE_MODE="):
            value = line[len("POSTGRES_ARCHIVE_MODE=") :]
    return value


def node_archives_wal(n: Node) -> bool:
    """Whether this node archives: it is set up to, and versions.env turns archiving on.

    What the running Postgres does can lag behind until the deploy that
    applies the change has restarted it.
    """
    return node_has_walg(n) and postgres_archive_mode_wanted(n) == "on"


def walg_binary(n: Node) -> str:
    """The host's path to the WAL-G of the node's pin."""
    return f"{WALG_LIB}/{n.var('WALG_VERSION')}/wal-g"


def walg_installed(n: Node) -> bool:
    """Whether the WAL-G of the node's pin is installed.

    The deploys only warn when it is not: archive_command then fails, keeping
    every segment in pg_wal, and the archive alert fires, while the platform
    and the apps carry on. install-tools.py installs it; the deploys never
    download anything.
    """
    if not n.var("WALG_VERSION"):
        return False
    # [ -x ], as root sees it: any execute bit.
    mode = n.h.files.mode(walg_binary(n))
    return mode is not None and bool(mode & 0o111)


def warn_unless_walg_installed(n: Node) -> None:
    if walg_installed(n):
        return
    version = n.var("WALG_VERSION") or "(no pin in node.env)"
    n.h.say(
        f"  WARNING: WAL-G {version} is not installed at {walg_binary(n)}, "
        "so Postgres cannot archive WAL. Run scripts/host/install-tools.py."
    )


def postgres_docker(h: Host, *args: str, stdout: Stream = CAPTURE, stderr: Stream = PASS) -> Result:
    """docker, killed after FILONE_POSTGRES_WAL_DOCKER_WAIT seconds, for the short reads below.

    Reconcile makes some of them before it fetches, so a Docker daemon that has
    stopped answering must not hold the pass up ahead of its checkout update.
    Elsewhere, a deploy or a base backup, a read that runs out fails as any
    other failed read does. A killed command's status is 137, as from
    `timeout -s KILL`.
    """
    return h.run("docker", *args, stdout=stdout, stderr=stderr, timeout=_docker_wait(h))


def postgres_container(h: Host) -> str | None:
    """The ID of the platform project's running Postgres container.

    Found by its Compose labels as stamp_postgres_wal finds it. "" when none
    runs; None when Docker cannot be asked or does not answer in time.
    """
    result = postgres_docker(
        h,
        "ps",
        "-q",
        "--filter",
        "label=com.docker.compose.project=filone-platform",
        "--filter",
        "label=com.docker.compose.service=postgres",
    )
    if not result.ok:
        return None
    return result.out.split("\n", 1)[0]


def postgres_system_identifier(h: Host, container: str) -> str | None:
    """The system identifier of the cluster in the given Postgres container, or None.

    initdb picks it, and it stays with the cluster for life, through restarts,
    restores and a standby's promotion. Read with pg_controldata, from the data
    directory the image names in PGDATA, so it answers while the server is
    starting too, as archive_command's wrapper reads it.
    """
    # $PGDATA is the container's, expanded by its shell.
    result = postgres_docker(
        h,
        "exec",
        "-e",
        "LC_ALL=C",
        container,
        "sh",
        "-c",
        'pg_controldata -D "$PGDATA"',
        stderr=DEVNULL,
    )
    # The bash piped this through sed under pipefail, so docker's failure
    # failed the read.
    if not result.ok:
        return None
    label = "Database system identifier:"
    found = [
        line[len(label) :].lstrip(" ")
        for line in result.stdout.split("\n")
        if line.startswith(label)
    ]
    sysid = "\n".join(found).rstrip("\n")
    if not re.fullmatch(r"[1-9][0-9]*", sysid):
        return None
    return sysid


def load_walg_pgp_key(n: Node) -> str | None:
    """The public key WAL-G encrypts to, from the optional pgp_public_key field.

    Read from filone/backup-target: "" when the field is absent. None when
    OpenBao cannot be read, so that a failed read is never taken for an absent
    key and the archive never falls back to plaintext. Refuses (None) anything
    but one ASCII-armoured public key block: WAL-G would take a private key
    just as well, and the node must never hold one.

    Not set anywhere yet. Encryption waits on the overwrite check WAL-G makes
    on a timeline history file, which reads the existing file back and so needs
    the private key; the decision record says what breaks.
    """
    h = n.h
    try:
        result = openbao.bao(
            n,
            "kv",
            "get",
            f"-mount={node_mod.BAO_MOUNT}",
            "-format=json",
            lib.BACKUP_PATH,
            stderr=PASS,
        )
    except Die as error:
        # bash's die inside $(...) ended only the substitution, after saying why.
        h.warn(f"ERROR: {error.message}")
        return None
    if not result.ok:
        return None
    # The document holds the backup key too, so it stays in this process.
    try:
        value = json.loads(result.stdout)["data"]["data"].get("pgp_public_key", "")
    except (ValueError, KeyError, TypeError, AttributeError):
        return None
    if not isinstance(value, str):
        value = str(value)
    key = value.rstrip("\n")
    if not key:
        return ""

    lines = key.split("\n")
    nonempty = [line for line in lines if line]
    first = nonempty[0] if nonempty else ""
    last = nonempty[-1] if nonempty else ""
    if (
        first != _PUBLIC_BEGIN
        or last != _PUBLIC_END
        or sum("-----BEGIN " in line for line in lines) != 1
        or "PRIVATE" in key
    ):
        h.warn(
            f"  {node_mod.BAO_MOUNT}/{lib.BACKUP_PATH}#pgp_public_key is not one "
            "ASCII-armoured PGP public key block"
        )
        return None
    return key


def walg_archive_name(sysid: str, key: str = "") -> str:
    """The archive a cluster's WAL and base backups go to, under the key prefix's postgres/.

    Its system identifier, and with encryption also the first 16 hex digits of
    the public key's SHA-256. A new key or a switch to encryption starts a new
    archive, with a base backup of its own, rather than mixing segments a
    restore would need two keys, or none, to read.
    """
    if not key:
        return sysid
    digest = hashlib.sha256((key + "\n").encode("utf-8", "surrogateescape")).hexdigest()
    return f"{sysid}-pgp-{digest[:16]}"


def walg_config_archive(h: Host, sysid: str) -> str | None:
    """The archive the rendered config for a cluster writes to, from its WALG_S3_PREFIX.

    None when there is none.
    """
    config = f"{WALG_DIR}/{sysid}.json"
    if not h.files.is_readable(config):
        return None
    try:
        prefix = json.loads(h.files.read_text(config))["WALG_S3_PREFIX"]
        return prefix.rstrip("/").rsplit("/", 1)[1].rstrip("\n")
    except (OSError, ValueError, KeyError, TypeError, AttributeError, IndexError):
        return None


def _render_config(
    bucket: str, prefix: str, archive: str, region: str, key_id: str, secret: str, key: str
) -> str:
    """WAL-G's config, as the bash's python3 rendered it from its lines on stdin.

    Split from the same lines, so a value with a newline in it lands where it
    did, and with the trailing newline its $(...) removed left off.
    """
    lines = "".join(
        f"{value}\n" for value in (bucket, prefix, archive, region, key_id, secret, key)
    ).split("\n")
    bucket, prefix, archive, region, key_id, secret = lines[:6]
    pgp = "\n".join(lines[6:]).strip()
    config = {
        "WALG_S3_PREFIX": f"s3://{bucket}/{prefix}postgres/{archive}",
        "AWS_REGION": region,
        "AWS_ACCESS_KEY_ID": key_id,
        "AWS_SECRET_ACCESS_KEY": secret,
        # A CRC32 checksum on every PUT and part, which Object Lock on the
        # bucket requires in place of Content-MD5. The SDK default today,
        # pinned so a later default cannot drop it.
        "AWS_REQUEST_CHECKSUM_CALCULATION": "WHEN_SUPPORTED",
        # List current versions only. Left unset, WAL-G first asks whether the
        # bucket keeps versions, which the key may not ask, and a refusal has
        # the same effect.
        "S3_ENABLE_VERSIONING": "disabled",
        # The CA bundle of the host, copied beside this config: the image has
        # none.
        "WALG_S3_CA_CERT_FILE": "/etc/wal-g/ca-certificates.crt",
    }
    if pgp:
        config["WALG_PGP_KEY"] = pgp + "\n"
    return json.dumps(config, indent=2, sort_keys=True)


def write_walg_config(n: Node) -> None:
    """Render WAL-G's config from filone/backup-target into the tmpfs directory compose.yml binds.

    provision-backups.py stored the key and its target there. The WAL-G
    version archive_command runs goes beside it. The archive goes under the
    key prefix's postgres/, the place central's writer policy gives it, in a
    directory walg_archive_name names. A cluster initialised again, on a node
    rebuilt after losing its control volume, starts its WAL at the same
    segment names as the one before it; under one prefix its uploads would
    become the current versions of the old cluster's segments, and a restore of
    the old cluster would read them. The file is named for the identifier too,
    and archive_command (config/postgres/wal-push.sh in the node's platform)
    reads the one named for the cluster it runs, so a config left from an
    earlier cluster is never used for a later one. Configs of other clusters
    are removed. Readable by the container's postgres user alone.

    The config holds the storage settings only. Each command's upload
    concurrency is set where it runs: 1 for archive_command, so that WAL-G
    uploads no segments in the background, which it would check for an earlier
    copy by reading them back while it pushes a timeline history file, and the
    key may not read them; POSTGRES_BACKUP_CONCURRENCY for the base backup.
    """
    h = n.h
    container = postgres_container(h)
    if container is None:
        raise Die("could not ask Docker for the Postgres container")
    if not container:
        raise Die(
            "Postgres is not running, so its cluster's system identifier,\n"
            "       which names its archive, cannot be read"
        )
    sysid = postgres_system_identifier(h, container)
    if sysid is None:
        raise Die(
            "could not read the Postgres cluster's system identifier, which names its archive"
        )
    target = lib.load_backup_target(n)
    key = load_walg_pgp_key(n)
    if key is None:
        raise Die("could not read the archive's encryption key from OpenBao")
    archive = walg_archive_name(sysid, key)

    h.files.install_dir(WALG_DIR, 0o755)
    bundle = host_ca_bundle(h)
    if not h.files.is_nonempty(bundle):
        raise Die(f"the host has no CA bundle at {bundle}, which WAL-G needs to verify the bucket")
    copy = f"{WALG_DIR}/ca-certificates.crt"
    try:
        same = h.files.same_content(copy, h.files.read_bytes(bundle))
    except OSError:
        same = False
    if not same:
        try:
            h.files.copy(bundle, copy, 0o444)
        except OSError:
            raise Die("could not copy the host's CA bundle for WAL-G") from None

    # Built here, so the secret is never in an argv.
    content = _render_config(
        target.bucket,
        target.key_prefix,
        archive,
        target.aws_region,
        target.access_key_id,
        target.secret_access_key,
        key,
    )
    del target

    config = f"{WALG_DIR}/{sysid}.json"
    lib.write_secret_file(h, config, content)
    del content
    chown = h.run(
        "chown", f"{POSTGRES_UID}:{POSTGRES_UID}", h.files.path(config), stdout=PASS, stderr=PASS
    )
    if not chown.ok:
        raise Die(f"could not hand {config} to the Postgres container's user")
    # As the glob "$FILONE_WALG_DIR"/*.json, which skips dotfiles.
    for name in h.files.listdir(WALG_DIR):
        stale = f"{WALG_DIR}/{name}"
        if name.endswith(".json") and not name.startswith(".") and stale != config:
            h.files.remove(stale)

    # The version archive_command runs, so a new pin applies without restarting
    # Postgres. Only once it is installed: until then the one before goes on
    # archiving.
    if walg_installed(n):
        version = n.var("WALG_VERSION")
        current = h.files.read_or(f"{WALG_DIR}/wal-g-version").rstrip("\n")
        if current != version:
            h.files.write(f"{WALG_DIR}/wal-g-version", f"{version}\n", 0o444)
            h.say(f"  archive_command now runs WAL-G {version}")
    else:
        warn_unless_walg_installed(n)


def refresh_walg_config(n: Node) -> None:
    """Render WAL-G's config as write_walg_config does, warning instead of failing.

    For the reconcile pass and the platform deploy: Postgres runs without the
    config, archiving fails and alerts, and a problem with filone/backup-target
    must not keep the platform or the apps from deploying.

    The bash ran it in a subshell with errexit set, so any failure in it, a
    die or a failed command, ended the render where it stood and left a good
    config from an earlier pass alone. A Die or an OSError does the same here.
    """
    if not node_archives_wal(n):
        return
    h = n.h
    try:
        write_walg_config(n)
        return
    except Die as error:
        h.warn(f"ERROR: {error.message}")
    except OSError as error:
        h.warn(str(error))
    h.say(
        "  WARNING: could not render WAL-G's config this pass. Postgres archives with the "
        "one an earlier pass rendered for its cluster, and cannot archive without one. "
        "scripts/host/check-backup-target.py tests the key."
    )


def postgres_archive_state(h: Host, container: str) -> str | None:
    """archive_mode and whether the cluster is a standby, as "<archive_mode> <t|f>".

    From the running server; None when it cannot be asked.
    """
    result = postgres_docker(
        h,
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
        "SELECT current_setting('archive_mode'), pg_is_in_recovery()",
        stderr=DEVNULL,
    )
    return result.out if result.ok else None


def postgres_backup_record() -> str:
    """Where backup-postgres.py records the archive its last good base backup went to.

    request_postgres_backup compares it with the current archive. On tmpfs
    beside the off switch, so that whatever clears the switch before a
    reconcile pass has seen it, a reboot, clears the record too, and the first
    pass after a boot starts a base backup. Whatever else leaves a gap in the
    archive drops it (forget_postgres_base_backup).
    """
    return f"{WALG_DIR}/basebackup-archive"


def postgres_backup_claim() -> str:
    """A base backup's claim on the record, made before it starts.

    Whatever drops the record drops the claim with it, and a run whose claim
    has gone records nothing (stamp_postgres_backup_success).
    """
    return f"{WALG_DIR}/basebackup-running"


def claim_postgres_backup(h: Host) -> bool:
    """Place the claim; False if the off switch is set.

    Checked after the claim rather than before, so that a switch set at any
    point once this returns is either still set when the backup finishes or
    was seen by a pass, which drops the claim; but for one set and cleared
    between two passes.
    """
    claim = postgres_backup_claim()
    try:
        h.files.write(claim, "", 0o644)
    except OSError as error:
        # `: >file` that cannot be opened says so and goes on.
        h.warn(f"{claim}: {error.strerror}")
    return not h.files.exists(WALG_DISCARD)


def forget_postgres_base_backup(h: Host) -> None:
    """Drop the record of the archive's last base backup, and the claim of one running.

    When the archive gains a gap: the off switch is set, or the node or the
    running server stops archiving. A restore cannot replay WAL across the gap,
    so restores after it need a base backup taken after it, and
    request_postgres_backup starts one once the node archives again.
    """
    h.files.remove(postgres_backup_record())
    h.files.remove(postgres_backup_claim())


def _timer_enabled(h: Host) -> bool:
    return h.run(
        "systemctl", "is-enabled", "--quiet", POSTGRES_BACKUP_TIMER, stdout=PASS, stderr=DEVNULL
    ).ok


def sync_postgres_backups(n: Node) -> None:
    """Enable or disable the daily base backup, at the end of every platform deploy and pass.

    While the node archives, enable it, and ask for a first one into the
    current archive; while it does not, disable it, and forget the archive's
    base backup, as stamp_postgres_archive does on the next pass. A deploy that
    turns archiving off and on again before that pass would otherwise leave the
    archive's record standing across the gap. Failures only warn, since they
    come after the work the caller is there for.
    """
    h = n.h
    if not node_has_walg(n):
        return
    if not node_archives_wal(n):
        forget_postgres_base_backup(h)
        if _timer_enabled(h):
            disabled = h.run(
                "systemctl", "disable", "--now", POSTGRES_BACKUP_TIMER, stdout=DEVNULL, stderr=PASS
            )
            if disabled.ok:
                h.say(f"  versions.env turns archiving off, so {POSTGRES_BACKUP_TIMER} is disabled")
            else:
                h.say(f"  WARNING: could not disable {POSTGRES_BACKUP_TIMER}")
        return
    if not _timer_enabled(h):
        # The unit may not be on the box yet when this runs by hand, before a
        # reconcile pass has installed the checkout's units.
        node_mod.sync_systemd_units(h, n.checkout)
        enabled = h.run(
            "systemctl", "enable", "--now", POSTGRES_BACKUP_TIMER, stdout=DEVNULL, stderr=PASS
        )
        if not enabled.ok:
            h.say(f"  WARNING: could not enable {POSTGRES_BACKUP_TIMER}; the next pass retries")
            return
        h.say(f"  {POSTGRES_BACKUP_TIMER} enabled")
    request_postgres_backup(n)


def _backup_lock_free(h: Host) -> bool:
    """[ ! -e lock ] || flock -n lock true"""
    if not h.files.exists(POSTGRES_BACKUP_LOCK):
        return True
    try:
        if not h.locks.take(POSTGRES_BACKUP_LOCK, 0):
            return False
    except OSError:
        return False
    h.locks.release(POSTGRES_BACKUP_LOCK)
    return True


def request_postgres_backup(n: Node) -> None:
    """Start a base backup in the background while the current archive has none.

    WAL is no use for a restore without a base backup in the same archive to
    replay it onto, so the first one does not wait for the timer. Every
    reconcile pass asks, so a first backup that fails is retried within a pass
    rather than a day; one that keeps failing shows in the unit's journal. Only
    on a primary that archives, and not while the off switch is set, when the
    WAL a backup needs would be thrown away.
    """
    h = n.h
    if not node_archives_wal(n):
        return
    if not _timer_enabled(h):
        return
    if h.files.exists(WALG_DISCARD):
        return
    container = postgres_container(h)
    if not container:
        return
    sysid = postgres_system_identifier(h, container)
    if sysid is None:
        return
    archive = walg_config_archive(h, sysid)
    if archive is None:
        return
    if h.files.read_or(postgres_backup_record()).rstrip("\n") == archive:
        return
    if postgres_archive_state(h, container) != "on f":
        return
    # A oneshot unit is activating, not active, for as long as it runs.
    state = h.run(
        "systemctl", "show", "-P", "ActiveState", POSTGRES_BACKUP_SERVICE, stderr=DEVNULL
    ).out
    if state in ("active", "activating", "deactivating", "reloading"):
        return
    # A run by hand holds the lock without the unit being active. Started now,
    # the unit would wait behind it and then take a second backup.
    if not _backup_lock_free(h):
        return

    h.say(f"  archive {archive} has no base backup yet; starting one")
    started = h.run(
        "systemctl", "start", "--no-block", POSTGRES_BACKUP_SERVICE, stdout=PASS, stderr=PASS
    )
    if not started.ok:
        h.say(
            f"  WARNING: could not start {POSTGRES_BACKUP_SERVICE}; the next reconcile pass retries"
        )


@contextlib.contextmanager
def _without_lock(h: Host, path: str) -> Generator[None]:
    """Run commands without the held lock on path, as `7>&-` closed it for one command."""
    fd = h.locks.held.get(path)
    inherited = getattr(h.runner, "inherited_fds", None)
    if fd is None or not isinstance(inherited, set) or fd not in inherited:
        yield
        return
    inherited.discard(fd)
    try:
        yield
    finally:
        inherited.add(fd)


def postgres_base_backup(n: Node, container: str, sysid: str) -> bool:
    """Take a base backup of the cluster in the given Postgres container.

    Into the archive its rendered config names. WAL-G runs from the Postgres
    container's own image, in a container of its own:

      --volumes-from <postgres>:ro  every mount of the Postgres container, at
                                    the same paths and read-only: the data
                                    directory, WAL-G and its config
      --network container:<postgres>  Postgres's network namespace, so WAL-G
                                    reaches it on 127.0.0.1, which the image's
                                    pg_hba.conf trusts; no password is involved
      --memory, --cpus              its own bounds, apart from Postgres's
      timeout                       inside the container, under the unit's
                                    TimeoutStartSec, so a run systemd gives up
                                    on does not go on uploading past the lock;
                                    the unit removes the container when it
                                    stops
      without the lock              the docker client does not hold
                                    backup-postgres.py's lock, so the lock goes
                                    when the script does, and the unit's
                                    cleanup still runs while a client outlives
                                    a stopped script

    True when WAL-G succeeded.
    """
    h = n.h
    inspected = h.run("docker", "inspect", "-f", "{{.Image}}", container, stderr=PASS)
    if not inspected.ok:
        raise Die("could not read the Postgres container's image")
    image = inspected.out
    printed = h.run("docker", "exec", container, "printenv", "PGDATA", stderr=PASS)
    if not printed.ok:
        raise Die("could not read PGDATA from the Postgres container")
    pgdata = printed.out
    # Left behind only by a run killed with the host; the lock rules out a live one.
    h.run("docker", "rm", "-f", POSTGRES_BACKUP_CONTAINER, stdout=DEVNULL, stderr=DEVNULL)
    uid = f"{POSTGRES_UID}:{POSTGRES_UID}"
    with _without_lock(h, POSTGRES_BACKUP_LOCK):
        result = h.run(
            "docker",
            "run",
            "--rm",
            "--name",
            POSTGRES_BACKUP_CONTAINER,
            "--volumes-from",
            f"{container}:ro",
            "--network",
            f"container:{container}",
            "--user",
            uid,
            "--read-only",
            "--tmpfs",
            "/tmp",
            "--memory",
            POSTGRES_BACKUP_MEMORY,
            "--memory-swap",
            POSTGRES_BACKUP_MEMORY,
            "--cpus",
            str(POSTGRES_BACKUP_CPUS),
            "-e",
            "PGHOST=127.0.0.1",
            "-e",
            "PGUSER=admin",
            "-e",
            "PGDATABASE=admin",
            "-e",
            f"WALG_UPLOAD_CONCURRENCY={POSTGRES_BACKUP_CONCURRENCY}",
            "--entrypoint",
            "timeout",
            image,
            "-k",
            "300",
            "41400",
            f"/opt/wal-g/{n.var('WALG_VERSION')}/wal-g",
            "--config",
            f"/etc/wal-g/{sysid}.json",
            "backup-push",
            pgdata,
            stdout=PASS,
            stderr=PASS,
        )
    return result.ok


def stamp_postgres_backup_success(n: Node, archive: str) -> bool:
    """Stamp a base backup into the given archive that reached the backup bucket.

    The deadman for the base backups, in the shape of the OpenBao snapshot
    stamp.

    Records nothing, and returns False, when the off switch is set, or when the
    run's claim has gone because a reconcile pass, or a platform deploy that
    turns archiving off, found the archive gaining a gap while the backup ran
    (forget_postgres_base_backup): segments the backup needs may not have been
    archived, so it may not restore. The record goes too, so a pass starts a
    base backup once the node archives again.
    """
    h = n.h
    if h.files.exists(WALG_DISCARD) or not h.files.exists(postgres_backup_claim()):
        forget_postgres_base_backup(h)
        return False
    h.files.write(postgres_backup_record(), f"{archive}\n", 0o644)
    h.files.remove(postgres_backup_claim())
    h.files.make_dirs(n.metrics_dir)
    h.files.write(
        f"{n.metrics_dir}/postgres-backup.prom",
        "# HELP postgres_basebackup_last_success_timestamp Unix time of the last Postgres base"
        " backup uploaded to the backup target.\n"
        "# TYPE postgres_basebackup_last_success_timestamp gauge\n"
        f"postgres_basebackup_last_success_timestamp {h.now()}\n",
        0o644,
    )
    return True


def _read_fields(line: str, count: int) -> list[str]:
    """`read -r a b c <<<"$line"` with the default IFS: count fields, the last taking the rest."""
    line = line.split("\n", 1)[0].strip(" \t\n")
    fields = re.split(r"[ \t\n]+", line, maxsplit=count - 1) if line else []
    return fields + [""] * (count - len(fields))


def _positive(value: str) -> bool:
    """[ "$value" -gt 0 ], where a value that is not a number is false."""
    text = value.strip(" \t\n")
    return bool(re.fullmatch(r"[+-]?[0-9]+", text)) and int(text) > 0


def _remove_archive_report(h: Host, prom: str) -> None:
    try:
        h.files.remove(prom)
    except OSError:
        h.warn(f"  WARNING: could not remove {prom}, which keeps its last values")


_ARCHIVER_QUERY = """
    SELECT current_setting('archive_mode'), pg_is_in_recovery(),
           a.archived_count, a.failed_count,
           coalesce(extract(epoch FROM a.last_archived_time)::bigint, 0),
           coalesce(extract(epoch FROM a.last_failed_time)::bigint, 0),
           r.pending, coalesce(extract(epoch FROM r.oldest)::bigint, 0)
    FROM pg_stat_archiver a,
         (SELECT count(*) AS pending, min(modification) AS oldest
          FROM pg_ls_archive_statusdir() WHERE name LIKE '%.ready') r"""


def stamp_postgres_archive(n: Node) -> None:
    """Write the WAL archiver's state for the textfile collector.

    From pg_stat_archiver and the segments waiting in pg_wal/archive_status.
    Every reconcile pass calls it, before anything that could fail the pass, so
    the figures are at most five minutes old.

    The archive alert reads the oldest waiting segment's age, computed in
    Grafana from when it became ready, so the age goes on growing even if these
    figures stop being refreshed. It does not read the failure count: Postgres
    counts only an archive_command that exits 1 to 125, and an archiver that a
    missing binary (126, 127) or a signal kills leaves the count alone while
    the segments pile up.

    While the off switch is set, postgres_wal_archive_discarding_since_timestamp
    says since when, from the file's modification time, so touching it again
    restarts the alert's clock. The record of the last base backup is dropped,
    so a new one starts once the switch is cleared: the archive cannot be
    replayed across the gap.

    Nothing is written while the node does not archive, or while the running
    server has archiving off or is a standby, so a node never reports an
    archive it does not have; a file an earlier pass wrote is removed, so the
    alert does not read it. The record of the last base backup is dropped then
    too, since WAL written meanwhile is not archived. Only reads, and only
    warns.
    """
    h = n.h
    prom = f"{n.metrics_dir}/postgres-archive.prom"
    if not node_has_walg(n):
        return
    if not node_archives_wal(n):
        _remove_archive_report(h, prom)
        forget_postgres_base_backup(h)
        return
    container = postgres_container(h)
    if container is None:
        h.warn(
            "  WARNING: could not ask Docker whether Postgres is running; the WAL archiver's "
            "state goes unreported this pass"
        )
        return
    if not container:
        h.warn(
            "  WARNING: Postgres is not running; the WAL archiver's state goes unreported this pass"
        )
        return

    result = postgres_docker(
        h,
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
        _ARCHIVER_QUERY,
        stderr=DEVNULL,
    )
    if not result.ok:
        h.warn(
            "  WARNING: could not read the WAL archiver's state from Postgres "
            f"(status {result.status})"
        )
        return
    on, recovery, archived, failed, last_archived, last_failed, pending, oldest = _read_fields(
        result.out, 8
    )
    # A standby archives nothing with archive_mode=on, and its primary reports.
    if on != "on" or recovery != "f":
        _remove_archive_report(h, prom)
        forget_postgres_base_backup(h)
        return

    since = ""
    if h.files.exists(WALG_DISCARD):
        mtime = h.files.mtime(WALG_DISCARD)
        since = str(int(mtime)) if mtime is not None else str(h.now())
        forget_postgres_base_backup(h)

    lines = [
        "# HELP postgres_wal_archived_total WAL segments archived since the archiver's"
        " statistics were last reset, discarded ones included.",
        "# TYPE postgres_wal_archived_total counter",
        f"postgres_wal_archived_total {archived}",
        "# HELP postgres_wal_archive_failed_total Failed attempts to archive a WAL segment since"
        " the statistics were last reset. Attempts that killed the archiver are not counted.",
        "# TYPE postgres_wal_archive_failed_total counter",
        f"postgres_wal_archive_failed_total {failed}",
        "# HELP postgres_wal_last_archived_timestamp Unix time of the last WAL segment archived,"
        " 0 if none.",
        "# TYPE postgres_wal_last_archived_timestamp gauge",
        f"postgres_wal_last_archived_timestamp {last_archived}",
        "# HELP postgres_wal_last_failed_timestamp Unix time of the last failed archive attempt,"
        " 0 if none.",
        "# TYPE postgres_wal_last_failed_timestamp gauge",
        f"postgres_wal_last_failed_timestamp {last_failed}",
        "# HELP postgres_wal_archive_pending WAL segments waiting in pg_wal to be archived.",
        "# TYPE postgres_wal_archive_pending gauge",
        f"postgres_wal_archive_pending {pending}",
    ]
    # Absent while nothing waits, so the alert has no age to read.
    if _positive(pending):
        lines += [
            "# HELP postgres_wal_archive_oldest_pending_timestamp Unix time the oldest WAL"
            " segment waiting to be archived became ready.",
            "# TYPE postgres_wal_archive_oldest_pending_timestamp gauge",
            f"postgres_wal_archive_oldest_pending_timestamp {oldest}",
        ]
    # Absent while the off switch is clear.
    if since:
        lines += [
            "# HELP postgres_wal_archive_discarding_since_timestamp Unix time the off switch was"
            " set: WAL segments are discarded, not archived.",
            "# TYPE postgres_wal_archive_discarding_since_timestamp gauge",
            f"postgres_wal_archive_discarding_since_timestamp {since}",
        ]
    body = "\n".join(lines).rstrip("\n") + "\n"

    # Written aside and moved, as postgres.prom is, so a scrape never reads half
    # a file. reconcile.py calls this before it fetches, so a write that fails
    # (a full disk, say) warns and leaves the last report rather than ending
    # the pass.
    try:
        h.files.make_dirs(n.metrics_dir)
    except OSError:
        h.warn(
            f"  WARNING: could not create a file in {n.metrics_dir}; the WAL archiver's state "
            "goes unreported this pass"
        )
        return
    try:
        h.files.write(prom, body, 0o644)
    except OSError:
        h.warn(
            f"  WARNING: could not write {prom}; the WAL archiver's state goes unreported this pass"
        )
