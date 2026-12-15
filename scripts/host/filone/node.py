"""The node a script runs on: its configuration, its directories and its lock.

The Python form of the first part of lib.sh: filone_init and the checks on
node.env that every script makes, the deploy lock, and installing the
checkout's systemd units. Node.load does what filone_init did and returns the
values filone_init set as shell variables.

Messages are lib.sh's, byte for byte: operators and runbooks search for them.
"""

from __future__ import annotations

import re
from dataclasses import dataclass, field

from filone import envfile
from filone.system import Die, Host, LockTimeout, Result

# --- Paths -------------------------------------------------------------------
# As lib.sh set them. A node's node.env may move the two volumes.

CONTROL_DIR = "/mnt/fil-one/control"
DATA_DIR = "/mnt/fil-one/data"
SECRETS_DIR = "/run/fil-one/secrets"
# Written by an apps deploy that finished healthy. It sits on the same tmpfs as
# the rendered secrets, so a reboot removes both, and reconcile deploys the
# apps when it is missing.
APPS_DEPLOYED_MARKER = "/run/fil-one/apps-deployed"
SEAL_TOKEN_FILE = "/etc/fil-one/seal-token"
BAO_TOKEN_FILE = "/etc/fil-one/bao-token"
BAO_CONTAINER = "filone-openbao"
# The bind mount OpenBao's unix listener puts its API socket on, and Ingot
# mounts to reach it. Created root-owned, like the secrets tmpfs: OpenBao's
# entrypoint chowns it to the user the server drops to before that drop
# happens, which is the same thing that makes the raft mount writable.
BAO_SOCKET_DIR = "/run/fil-one/bao"
# Where this node's secrets live in the local OpenBao. One KV v2 mount, one
# path per subject, so a policy can be written per subject later without moving
# anything.
BAO_MOUNT = "filone"
# The PKI engine holding the import service's capture CA, whose key never
# leaves this node's OpenBao, and the policy of the token that signs box
# certificates under it. import-ca.py sets both up.
IMPORT_PKI_MOUNT = "import-pki"
IMPORT_CA_ISSUER_POLICY = "import-ca-issuer"

NODE_CONF = "/etc/fil-one/node.conf"
SYSTEMD_DIR = "/etc/systemd/system"

# One lock for the checkout and every deploy entry point. The reconcile timer
# resets the checkout while an operator may be part-way through a manual deploy,
# and that reset replaces the very scripts and rendered configuration the manual
# run is reading: it would finish having run a mixture of two revisions and then
# record whichever HEAD won the race as the one it deployed.
DEPLOY_LOCK_FILE = "/run/fil-one/deploy.lock"
# Set in the environment by whoever holds the deploy lock, so the deploy
# scripts it starts do not wait for a lock their own parent holds. They inherit
# its descriptor, so they hold it too.
DEPLOY_LOCK_HELD = "FILONE_DEPLOY_LOCK_HELD"


@dataclass
class Node:
    """What filone_init established about this node.

    Values from node.env are also in h.env, exported, as `set -a` left them;
    get() reads a variable the way bash would have seen it after filone_init.
    """

    h: Host
    # /etc/fil-one/node.conf and nodes/<node>/node.env, as read.
    conf: dict[str, str]
    node_env: dict[str, str]
    name: str
    checkout: str
    node_dir: str
    control_dir: str
    data_dir: str
    state_dir: str
    metrics_dir: str
    revisions_dir: str
    regionkey_name: str
    # When this run started. wait_healthy uses it to tell a container that
    # crash-looped just now from one that restarted at some point in the past.
    deploy_start: int
    secrets_dir: str = SECRETS_DIR
    # How long take_deploy_lock waits. Long because a deploy waiting on Piri's
    # proving window legitimately takes most of an hour. Past that, something
    # is stuck, and saying so beats a timer that hangs forever.
    deploy_lock_wait: float = 3600
    # Containers stop_apps stopped, for start_apps.
    stopped_apps: list[str] = field(default_factory=list)

    @classmethod
    def load(cls, h: Host) -> Node:
        """filone_init: load node.conf and node.env and check the box agrees."""
        return load(h)

    def get(self, name: str, default: str | None = None) -> str | None:
        """A variable as bash saw it after filone_init.

        node.env wins over node.conf, which wins over the inherited environment.
        """
        if name in self.conf and name not in self.node_env:
            return self.conf[name]
        return self.h.env.get(name, default)

    def var(self, name: str) -> str:
        """${NAME:-}: the variable, or the empty string."""
        return self.get(name) or ""

    def env_path(self) -> str:
        return f"{self.node_dir}/node.env"


def is_mounted(h: Host, path: str) -> bool:
    """Whether a directory is on a filesystem other than the root one.

    fstab mounts the volumes nofail, so a volume that does not attach leaves an
    empty directory on the root disk, and a service started there runs on no
    data: an uninitialised OpenBao, a fresh Postgres, a Piri writing to the OS
    disk.
    """
    device = h.files.device(path)
    return device is not None and device != h.files.device("/")


def is_mount_root(h: Host, path: str) -> bool:
    """Whether a directory is a mount point: on another filesystem than its parent."""
    parent = path.rstrip("/").rsplit("/", 1)[0] or "/"
    return h.files.device(path) != h.files.device(parent)


def load(h: Host) -> Node:
    if h.euid != 0:
        raise Die("must run as root")

    if not h.files.is_readable(NODE_CONF):
        raise Die(f"{NODE_CONF} is missing; cloud-init did not finish")
    conf = _read_env(h, NODE_CONF)

    node = conf.get("FILONE_NODE") or h.env.get("FILONE_NODE") or ""
    checkout = conf.get("FILONE_CHECKOUT") or h.env.get("FILONE_CHECKOUT") or ""
    if not node:
        raise Die(f"FILONE_NODE not set in {NODE_CONF}")
    if not checkout:
        raise Die(f"FILONE_CHECKOUT not set in {NODE_CONF}")
    # Read by compose interpolation, which sees only the environment and the
    # env files. Left unset when node.conf has none, so compose.yml's guard says
    # so.
    if "FILONE_MACHINE" in conf:
        h.env["FILONE_MACHINE"] = conf["FILONE_MACHINE"]

    node_dir = f"{checkout}/nodes/{node}"
    if not h.files.is_dir(node_dir):
        raise Die(f"no directory for node '{node}' at {node_dir}")

    node_env = _read_env(h, f"{node_dir}/node.env")
    h.env.update(node_env)
    if node_env.get("FILONE_NODE", node) != node:
        raise Die(f"node.env says node '{node_env['FILONE_NODE']}' but this box is '{node}'")

    control_dir = node_env.get("FILONE_CONTROL_DIR") or CONTROL_DIR
    data_dir = node_env.get("FILONE_DATA_DIR") or DATA_DIR
    # Before the mkdir below, which would otherwise create the state directory
    # on the root disk under an empty mountpoint. Only the control volume and
    # the state directory: every script needs them, while a missing data
    # volume only stops its own services.
    if not is_mounted(h, control_dir):
        raise Die(
            f"the control volume is not mounted at {control_dir}; refusing to run.\n"
            f"       'findmnt {control_dir}' and 'lsblk -f' show what is attached."
        )

    state_dir = f"{control_dir}/state"
    n = Node(
        h=h,
        conf=conf,
        node_env=node_env,
        name=node,
        checkout=checkout,
        node_dir=node_dir,
        control_dir=control_dir,
        data_dir=data_dir,
        state_dir=state_dir,
        metrics_dir=f"{state_dir}/metrics",
        revisions_dir=f"{state_dir}/revisions",
        # Ingot's region KEK, in this node's own transit engine. Derived from
        # the one statement of the region string rather than committed a
        # second time, so a node that is renamed cannot end up wrapping under a
        # key named for the old region while its config asks for the new one.
        regionkey_name=f"region-{h.env.get('REGION_LABEL', '')}",
        deploy_start=h.now(),
    )

    require_state_mount(n)

    h.files.make_dirs(n.state_dir)
    h.files.make_dirs(n.metrics_dir)
    h.files.install_dir(SECRETS_DIR, 0o700)
    # cloud-init creates this too, so on a fresh node it is already there.
    # Here as well, so a node provisioned before the socket existed gets the
    # directory on its next deploy rather than on a re-bootstrap.
    h.files.install_dir(BAO_SOCKET_DIR, 0o700)
    return n


def _read_env(h: Host, path: str) -> dict[str, str]:
    try:
        return envfile.parse(h.files.read_text(path), path)
    except envfile.EnvFileError as error:
        raise Die(str(error)) from None
    except OSError as error:
        raise Die(f"could not read {path}: {error.strerror}") from None


def require_state_mount(n: Node) -> None:
    """Refuse to run when node.env says the state directory is a mount and it is not.

    On prod/us-east-2 the control directory is a parent ZFS dataset and the
    state directory the control/state dataset under it. load's check on the
    control directory passes while control/state is unmounted, and its mkdir
    would then create the state directory on the parent.

    Declared in node.env, because a state directory that is missing because its
    dataset is not mounted looks the same as one that was never created. Left
    out, it is false, as on staging, where the state directory is a plain
    directory on the control volume.
    """
    value = n.get("FILONE_STATE_DIR_IS_MOUNT", "false")
    if value == "false":
        return
    if value != "true":
        raise Die(
            f"FILONE_STATE_DIR_IS_MOUNT is '{value}' in {n.env_path()};\n"
            "       it must be true or false."
        )
    if not (n.h.files.is_dir(n.state_dir) and is_mount_root(n.h, n.state_dir)):
        raise Die(
            f"the state directory {n.state_dir} is not a mount point; refusing to run.\n"
            f"       'findmnt {n.state_dir}' shows what is mounted there, and\n"
            "       'zfs list -o name,mounted,mountpoint' which dataset is not."
        )


def require_configured(n: Node, name: str, placeholder: str) -> None:
    """Fail on a node.env value that is still the placeholder it was committed with.

    Some values cannot be known until the account they name exists, so they
    are committed as an obviously-wrong string. Nothing downstream rejects
    them: a Grafana push with user id 000000 is refused by Grafana and Alloy
    keeps running, so without this the deploy stamps success while the node is
    invisible.
    """
    value = n.get(name)
    if value is None:
        # bash's ${!name} under set -u.
        raise Die(f"{name}: unbound variable")
    if value == placeholder:
        raise Die(f"{name} is still the placeholder {placeholder}; set it in {n.env_path()}")


def piri_uses_s3(n: Node) -> bool:
    """Whether this node's Piris keep their blobs in S3-compatible object storage.

    From whether node.env defines PIRI_S3_ENDPOINT, empty or not. Its Piri base
    config then has a [repo.s3] section rendered from these settings.
    """
    return n.get("PIRI_S3_ENDPOINT") is not None


def require_apps_inputs(n: Node) -> None:
    """Fail on a node.env that lacks a value the apps need that only the host can supply.

    Ingot's byte budget, and on a node whose Piris keep their blobs in object
    storage, its endpoint and path. provision-apps checks these before it asks
    for anything, and deploy-apps on every deploy.
    """
    # Ingot reads 0 as no budget, and then its cache keeps every body until the
    # disk fills.
    budget = n.var("INGOT_LOCAL_BLOB_MAX_BYTES")
    if not re.fullmatch(r"[1-9][0-9]*", budget):
        raise Die(
            f"INGOT_LOCAL_BLOB_MAX_BYTES in {n.env_path()} is '{budget}', not a\n"
            "       positive byte count. Size it by the rule in docs/RUNBOOK.md and commit it."
        )
    # A Piri started without its object storage would keep its blobs on its
    # own dataset, which is sized for its config and state, and fill it.
    if piri_uses_s3(n):
        for name in ("PIRI_S3_ENDPOINT", "PIRI_S3_PATH"):
            if not n.var(name):
                raise Die(
                    f"{name} in {n.env_path()} is empty. This node's Piris keep their blobs in\n"
                    "       object storage; commit its endpoint and path."
                )


TELEMETRY_NAMES = (
    "GRAFANA_LOGS_URL",
    "GRAFANA_LOGS_USER",
    "GRAFANA_METRICS_URL",
    "GRAFANA_METRICS_USER",
    "GRAFANA_TRACES_URL",
    "GRAFANA_TRACES_USER",
)


def node_ships_telemetry(n: Node) -> bool:
    """Whether this node ships its own telemetry: node.env carries the Grafana endpoints.

    A node whose host owns Alloy leaves all six out and needs no push token; a
    node that runs Alloy in the platform project has all six and does. All six
    or none: a node.env missing one of them would otherwise deploy as if it
    shipped nothing, and the operator's first sign of it would be a template
    complaining about GRAFANA_PUSH_TOKEN several steps later.
    """
    set_names = "".join(f" {name}" for name in TELEMETRY_NAMES if n.var(name))
    unset_names = "".join(f" {name}" for name in TELEMETRY_NAMES if not n.var(name))
    if not set_names:
        return False
    if unset_names:
        raise Die(
            f"{n.env_path()} sets{set_names} but not{unset_names}.\n"
            "       Alloy needs all six to push, or none of them for a node whose host ships\n"
            "       its telemetry instead."
        )
    return True


def node_takes_backups(n: Node) -> bool:
    """Whether this node pushes backups to central, from FILONE_TAKES_BACKUPS.

    Every node.env must say true or false. With a default, a node.env that left
    the line out would run as if it took no backups, and nothing would notice
    until a backup was needed.
    """
    value = n.var("FILONE_TAKES_BACKUPS")
    if value == "true":
        return True
    if value == "false":
        return False
    if not value:
        raise Die(
            f"FILONE_TAKES_BACKUPS is not set in {n.env_path()}. Set it to\n"
            "       true on a node that pushes its backups to central, or false on one that\n"
            "       takes none."
        )
    raise Die(
        f"FILONE_TAKES_BACKUPS is '{value}' in {n.env_path()};\n       it must be true or false."
    )


# --- systemd -------------------------------------------------------------------


def current_service_unit(h: Host) -> str:
    """The service unit this process runs inside, or "" when started from a shell.

    Read from the cgroup, which is where systemd records it.
    """
    lines = h.cgroup().rstrip("\n").split("\n")
    match = re.search(r"/([^/\s]+\.service)", lines[-1] if lines else "")
    return match.group(1) if match else ""


def is_app_data_dir(path: str) -> bool:
    """Whether a path is one an app keeps its data in, by its name alone.

    A directory named for a Piri or for Ingot, or the blobs directory of an
    Ingot whose data is split across filesystems. reset-apps empties nothing
    else.
    """
    base = path.rstrip("/").rsplit("/", 1)[-1] if path.rstrip("/") else path
    return bool(re.fullmatch(r"piri(-[0-9]+)?|ingot", base)) or path.endswith("/ingot/blobs")


def sync_systemd_units(h: Host, checkout: str) -> None:
    """Install the checkout's units and remove the ones the checkout no longer has.

    Called by every reconcile pass and by provisioning, which needs the units on
    the box before the operator can enable the timers. Against the whole
    directory rather than against the diff: a unit deleted or renamed in the
    checkout has to leave /etc/systemd/system too. daemon-reload leaves an
    orphan installed, and an orphan that was enabled goes on running a workflow
    git no longer contains.
    """
    self_unit = current_service_unit(h)
    changed = False
    wanted: set[str] = set()

    names = h.files.listdir(f"{checkout}/systemd")
    units = [n for n in names if _is_unit(n, ".service")] + [
        n for n in names if _is_unit(n, ".timer")
    ]
    for name in units:
        wanted.add(name)
        source = f"{checkout}/systemd/{name}"
        if not h.files.is_file(source):
            continue
        content = h.files.read_bytes(source)
        if h.files.same_content(f"{SYSTEMD_DIR}/{name}", content):
            continue
        h.files.write(f"{SYSTEMD_DIR}/{name}", content, 0o644)
        h.say(f"  installed {name}")
        changed = True

    # Only this project's units. Anything else in /etc/systemd/system belongs
    # to the distribution or to whoever put it there.
    #
    # Timers before services, because a service stopped while its timer is
    # still enabled gets started again on the timer's next tick.
    installed = h.files.listdir(SYSTEMD_DIR)
    stale = [n for n in installed if _is_unit(n, ".timer")] + [
        n for n in installed if _is_unit(n, ".service")
    ]
    for name in stale:
        if name in wanted:
            continue
        h.say(f"  removing {name}, which the checkout no longer has")
        if name == self_unit:
            # The caller is running inside that unit, and `--now` would stop it
            # here, before the removal, the daemon-reload and the rest of the
            # run ever happen. Disabling is enough: the unit goes when this run
            # ends.
            h.say("    it is the unit this run is inside, so it is disabled and left to exit")
            h.run("systemctl", "disable", name, stdout="devnull", stderr="devnull")
        else:
            h.run("systemctl", "disable", "--now", name, stdout="devnull", stderr="devnull")
        h.files.remove(f"{SYSTEMD_DIR}/{name}")
        changed = True

    if changed:
        result = h.run("systemctl", "daemon-reload", stdout="pass", stderr="pass")
        if not result.ok:
            raise Die(f"systemctl daemon-reload failed (exit {result.status})", result.status)


def _is_unit(name: str, suffix: str) -> bool:
    return name.startswith("filone-") and name.endswith(suffix)


# --- Serialising deploys -------------------------------------------------------


def take_deploy_lock(n: Node) -> None:
    """Take the deploy lock, unless a parent already holds it for this process.

    flock does not nest, so a deploy script called by reconcile would wait for
    a lock its own parent holds. The parent exports FILONE_DEPLOY_LOCK_HELD
    instead, and children see the lock as already taken because they inherit
    the descriptor with it.
    """
    h = n.h
    if h.env.get(DEPLOY_LOCK_HELD):
        return
    h.files.install_dir("/run/fil-one", 0o700)
    try:
        h.locks.take(DEPLOY_LOCK_FILE, n.deploy_lock_wait)
    except LockTimeout:
        raise Die(
            f"another deploy has held {DEPLOY_LOCK_FILE} for {_seconds(n.deploy_lock_wait)}s.\n"
            f"       'fuser -v {DEPLOY_LOCK_FILE}' names the process holding it."
        ) from None
    h.env[DEPLOY_LOCK_HELD] = "1"


def _seconds(value: float) -> str:
    return str(int(value)) if value == int(value) else str(value)


def git(n: Node, *args: str) -> Result:
    """git -C <checkout> <args>, with stdout captured."""
    return n.h.run("git", "-C", n.h.files.path(n.checkout), *args)
