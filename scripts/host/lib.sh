#!/usr/bin/env bash
# Shared helpers for the scripts that run on a FilOne Appliance node.
#
# Sourced, never executed. Everything here assumes root on the node: the secrets
# tmpfs is 0700 root, the seal token file is 0400 root, and the docker socket is
# root's.

# shellcheck shell=bash
# SC2154: filone_init reads /etc/fil-one/node.conf and the node's node.env, so
# the variables from both are assigned at run time, in files no static check
# can see.
# shellcheck disable=SC2154

# The scripts use associative arrays and namerefs, and before 4.4 bash treats
# an empty array as unset under `set -u`.
if ((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] < 404)); then
  echo "ERROR: needs bash 4.4 or later; $BASH is bash $BASH_VERSION" >&2
  exit 1
fi

FILONE_CONTROL_DIR=/mnt/fil-one/control
# SC2034: provision-apps.sh uses this after sourcing the library.
# shellcheck disable=SC2034
FILONE_DATA_DIR=/mnt/fil-one/data
FILONE_SECRETS_DIR=/run/fil-one/secrets
# Written by an apps deploy that finished healthy. It sits on the same tmpfs as
# the rendered secrets, so a reboot removes both, and reconcile.sh deploys the
# apps when it is missing.
# SC2034: deploy-apps.sh and reconcile.sh use this after sourcing the library.
# shellcheck disable=SC2034
FILONE_APPS_DEPLOYED_MARKER=/run/fil-one/apps-deployed
FILONE_SEAL_TOKEN_FILE=/etc/fil-one/seal-token
FILONE_BAO_TOKEN_FILE=/etc/fil-one/bao-token
FILONE_BAO_CONTAINER=filone-openbao

# The bind mount OpenBao's unix listener puts its API socket on, and Ingot
# mounts to reach it. Created root-owned, like the secrets tmpfs: OpenBao's
# entrypoint chowns it to the user the server drops to before that drop
# happens, which is the same thing that makes the raft mount writable.
FILONE_BAO_SOCKET_DIR=/run/fil-one/bao

# The bind mount Postgres puts its unix socket on, for appliancectl. Whoever
# connects to it is admin without a password, so only root and Postgres's own
# user may: the socket's mode sees to that in the container, and /run/fil-one,
# which only root can enter, on the host.
FILONE_POSTGRES_SOCKET_DIR=/run/fil-one/postgres

# Where this node's secrets live in the local OpenBao. One KV v2 mount, one
# path per subject, so a policy can be written per subject later without moving
# anything.
FILONE_BAO_MOUNT=filone

# The PKI engine holding the import service's capture CA, whose key never
# leaves this node's OpenBao, and the policy of the token that signs box
# certificates under it. scripts/host/import-ca.sh sets both up.
FILONE_IMPORT_PKI_MOUNT=import-pki
FILONE_IMPORT_CA_ISSUER_POLICY=import-ca-issuer

die() {
  echo "ERROR: $*" >&2
  exit 1
}

# Load /etc/fil-one/node.conf and the node's own node.env, and check that the box
# agrees with the checkout about which node it is. A node running another node's
# configuration would render another node's hostnames into its certificates and
# register the wrong URL with sprue, so this is worth failing on.
filone_init() {
  [ "$(id -u)" -eq 0 ] || die "must run as root"

  [ -r /etc/fil-one/node.conf ] || die "/etc/fil-one/node.conf is missing; cloud-init did not finish"
  # shellcheck disable=SC1091
  . /etc/fil-one/node.conf

  : "${FILONE_NODE:?FILONE_NODE not set in /etc/fil-one/node.conf}"
  : "${FILONE_CHECKOUT:?FILONE_CHECKOUT not set in /etc/fil-one/node.conf}"
  # Read by compose interpolation, which sees only the environment and the env
  # files. Left unset when node.conf has none, so compose.yml's guard says so.
  export FILONE_MACHINE

  FILONE_NODE_DIR="$FILONE_CHECKOUT/nodes/$FILONE_NODE"
  [ -d "$FILONE_NODE_DIR" ] || die "no directory for node '$FILONE_NODE' at $FILONE_NODE_DIR"

  local host_node="$FILONE_NODE"
  set -a
  # shellcheck disable=SC1091
  . "$FILONE_NODE_DIR/node.env"
  set +a
  [ "$FILONE_NODE" = "$host_node" ] ||
    die "node.env says node '$FILONE_NODE' but this box is '$host_node'"

  # Before the mount check, since a machine's paths are in its machine.env.
  load_machine_env

  # Before the mkdir below, which would otherwise create the state directory on
  # the root disk under an empty mountpoint. Only the control volume and the
  # state directory: every script needs them, while a missing data volume only
  # stops its own services.
  is_mounted "$FILONE_CONTROL_DIR" ||
    die "the control volume is not mounted at $FILONE_CONTROL_DIR; refusing to run.
       'findmnt $FILONE_CONTROL_DIR' and 'lsblk -f' show what is attached."

  FILONE_STATE_DIR="$FILONE_CONTROL_DIR/state"
  FILONE_METRICS_DIR="$FILONE_STATE_DIR/metrics"
  FILONE_REVISIONS_DIR="$FILONE_STATE_DIR/revisions"

  require_state_mount

  mkdir -p "$FILONE_STATE_DIR" "$FILONE_METRICS_DIR"
  # The parent by itself: made along with a directory below it, by install or by
  # Docker, it would be open to every user.
  install -d -m 0700 -o root -g root /run/fil-one
  install -d -m 0700 -o root -g root "$FILONE_SECRETS_DIR"
  # cloud-init creates this too, so on a fresh node it is already there. Here as
  # well, so a node provisioned before the socket existed gets the directory on
  # its next deploy rather than on a re-bootstrap.
  install -d -m 0700 -o root -g root "$FILONE_BAO_SOCKET_DIR"
  # Postgres's own from the start: this runs beside a Postgres that is up too.
  install -d -m 0700 -o "$FILONE_POSTGRES_UID" -g "$FILONE_POSTGRES_UID" "$FILONE_POSTGRES_SOCKET_DIR"

  # Ingot's region KEK, in this node's own transit engine. Derived from the one
  # statement of the region string rather than committed a second time, so a
  # node that is renamed cannot end up wrapping under a key named for the old
  # region while its config asks for the new one.
  FILONE_REGIONKEY_NAME="region-$REGION_LABEL"

  # When this run started. wait_healthy uses it to tell a container that
  # crash-looped just now from one that restarted at some point in the past.
  FILONE_DEPLOY_START="$(date +%s)"
}

# Load the configuration of the machine this box is, on a node whose
# directory has a machines/ directory: FILONE_MACHINE in node.conf names it,
# and nodes/<node>/machines/<letter>/machine.env holds its paths and
# addresses, read after node.env so it can override them. A node without
# machines/ runs on node.env alone, whatever node.conf says.
#
# machine.env may not rename the node or the machine. Its platform-versions.env
# may only pin images: every other setting in platform/versions.env is read
# from that file alone (postgres_archive_mode_wanted), so an override of one
# would split what Postgres runs with from what the scripts believe.
FILONE_MACHINE_DIR=""
load_machine_env() {
  [ -d "$FILONE_NODE_DIR/machines" ] || return 0
  [ -n "${FILONE_MACHINE:-}" ] ||
    die "nodes/$FILONE_NODE has machines, and FILONE_MACHINE in /etc/fil-one/node.conf
       does not say which one this box is. Set it to the letter of one of:
       $(cd "$FILONE_NODE_DIR/machines" && printf '%s ' *)"
  [[ "$FILONE_MACHINE" =~ ^[a-z]$ ]] ||
    die "FILONE_MACHINE in /etc/fil-one/node.conf is '$FILONE_MACHINE', not a single lowercase letter"
  FILONE_MACHINE_DIR="$FILONE_NODE_DIR/machines/$FILONE_MACHINE"
  [ -r "$FILONE_MACHINE_DIR/machine.env" ] ||
    die "FILONE_MACHINE in /etc/fil-one/node.conf is '$FILONE_MACHINE', and there is no
       $FILONE_MACHINE_DIR/machine.env"

  local host_node="$FILONE_NODE" host_machine="$FILONE_MACHINE" overrides
  set -a
  # shellcheck disable=SC1091
  . "$FILONE_MACHINE_DIR/machine.env"
  set +a
  [ "$FILONE_NODE" = "$host_node" ] && [ "$FILONE_MACHINE" = "$host_machine" ] ||
    die "$FILONE_MACHINE_DIR/machine.env sets FILONE_NODE or FILONE_MACHINE; node.env and
       /etc/fil-one/node.conf are the only statements of those"

  if [ -f "$FILONE_MACHINE_DIR/platform-versions.env" ]; then
    overrides="$(grep -vE '^[[:space:]]*(#|$)' "$FILONE_MACHINE_DIR/platform-versions.env" |
      grep -vE '^[A-Z][A-Z0-9_]*_IMAGE=' || true)"
    [ -z "$overrides" ] ||
      die "$FILONE_MACHINE_DIR/platform-versions.env may only pin images (NAME_IMAGE=...), and has:
$overrides"
  fi
}

# Whether this machine runs Postgres, from FILONE_POSTGRES in
# /etc/fil-one/node.conf: true when it is left out, false on a machine that
# runs OpenBao, Caddy and Alloy. Such a machine has no apps and no WAL archive,
# and deploy-apps.sh and provision-apps.sh refuse to run there.
#
# A temporary switch, set by hand like FILONE_HOST_CADDY, until the machine's
# role in the node is decided at run time.
machine_runs_postgres() {
  case "${FILONE_POSTGRES:-true}" in
    true) return 0 ;;
    false) return 1 ;;
    *) die "FILONE_POSTGRES in /etc/fil-one/node.conf is '$FILONE_POSTGRES'; it must be true or false." ;;
  esac
}

# Whether this machine runs Caddy in the platform project: every machine but
# one whose host runs it, which /etc/fil-one/node.conf says with
# FILONE_HOST_CADDY=true.
machine_runs_caddy() {
  [ "${FILONE_HOST_CADDY:-false}" != true ]
}

# Stop a script that runs or provisions the apps on a machine without Postgres.
require_postgres_machine() {
  machine_runs_postgres ||
    die "this machine runs without Postgres (FILONE_POSTGRES=false in /etc/fil-one/node.conf),
       so it runs no apps. $(basename "$0") is for the node's machine that runs them."
}

# --- The active role -------------------------------------------------------

# The active role is runtime state: filone-active.target is running on the one
# machine that runs the apps, and git never says which machine that is. The
# target has no [Install] section, so every machine boots without the role.
# docs/decisions/2026-12-active-role.md says how a machine takes and gives it
# up.
#
# A machine runs this way only while FILONE_ACTIVE_ROLE=true is in its
# /etc/fil-one/node.conf, a switch like FILONE_POSTGRES. Without it a machine
# that runs Postgres runs the apps, as it always has.
FILONE_ACTIVE_TARGET=filone-active.target

# The gates. Each container of the active role bind-mounts its gate file with
# create_host_path: false, so Docker refuses to start it, also at its own start
# after a reboot, while the file is missing. filone-gates.service empties the
# directory at every boot, before Docker starts. The apps have one gate and
# OpenBao another; lib/openbao.sh says when OpenBao's opens. Until Postgres has
# one, platform_includes_postgres in lib/replication.sh decides which machine's
# deploys start it.
FILONE_GATE_DIR=/run/fil-one/gate
FILONE_APPS_GATE="$FILONE_GATE_DIR/apps"
FILONE_OPENBAO_GATE="$FILONE_GATE_DIR/openbao"
# The overrides that add the gates: the apps project's, written by compose_apps,
# and the platform's, written by platform_project_args.
FILONE_APPS_GATE_OVERRIDE=/run/fil-one/apps-gate.yml
FILONE_OPENBAO_GATE_OVERRIDE=/run/fil-one/openbao-gate.yml

# Whether this machine takes the active role at run time, from
# FILONE_ACTIVE_ROLE in /etc/fil-one/node.conf; false when it is left out.
is_active_role_enforced() {
  case "${FILONE_ACTIVE_ROLE:-false}" in
    true) return 0 ;;
    false) return 1 ;;
    *) die "FILONE_ACTIVE_ROLE in /etc/fil-one/node.conf is '$FILONE_ACTIVE_ROLE'; it must be true or false." ;;
  esac
}

# Whether this machine runs the apps now. Reconcile and the deploy scripts ask
# this and nothing else.
machine_is_active() {
  if ! is_active_role_enforced; then
    machine_runs_postgres
    return
  fi
  systemctl is-active --quiet "$FILONE_ACTIVE_TARGET"
}

open_gate() { # open_gate <gate file>
  install -d -m 0700 -o root -g root "$FILONE_GATE_DIR"
  : >"$1"
}

# Whether a container bind-mounts a gate file. One that does not was created
# before the switch was set, and Docker starts it gate or no gate.
binds_gate() { # binds_gate <container> <gate file>
  local mounts
  mounts="$(docker inspect -f '{{range .Mounts}}{{println .Source}}{{end}}' "$1")" ||
    die "could not inspect $1"
  grep -qxF "$2" <<<"$mounts"
}

# Reopen the apps gate on a machine that holds the active role and lost it. A
# reconcile pass that read "no role" just before a claim finished closes the
# gate that claim opened. The role is read again after the gate is open: the
# target goes inactive before the release starts, so a release this read does
# not see still has to close the gate.
ensure_apps_gate() {
  is_active_role_enforced && machine_is_active && [ ! -e "$FILONE_APPS_GATE" ] || return 0
  open_gate "$FILONE_APPS_GATE"
  if machine_is_active; then
    echo "  reopened the apps gate, which was missing on the machine that holds the active role"
  else
    rm -f "$FILONE_APPS_GATE"
  fi
}

# Record a claim of the active role, before the apps gate opens: appliancectl
# blob-sync takes the Piri blobs of a machine that has the record for the
# node's, and removes it once a pull has made them a copy.
record_claim() {
  local record="$FILONE_CONTROL_DIR/active-role-claimed"
  date -u +%Y-%m-%dT%H:%M:%SZ >"$record" || die "could not write $record"
  sync "$record" "$FILONE_CONTROL_DIR"
}

# Stop a blob sync pass in flight and keep the next one out until this process
# ends. A pass mirrors the other machine's Piri blob stores into this machine's,
# deletions included, so it must never run next to a Piri that writes to them.
# appliancectl blob-sync pull holds the same lock for the length of a pass.
FILONE_BLOB_SYNC_LOCK=/run/fil-one/blob-sync.lock
fence_blob_sync() {
  systemctl stop filone-blob-sync.service 2>/dev/null || true
  exec 8>"$FILONE_BLOB_SYNC_LOCK"
  flock -w "${FILONE_BLOB_SYNC_LOCK_WAIT:-30}" 8 ||
    die "a blob sync pass still holds $FILONE_BLOB_SYNC_LOCK, so the apps gate stays closed.
       'fuser -v $FILONE_BLOB_SYNC_LOCK' names the process holding it."
}

# Take the apps down on a machine without the active role. The gate first, so
# nothing can start an app again while they are stopped; then every container
# of the apps project, Ingot first, since it writes through to the Piris.
#
# A container without the gate bind, one deployed before the switch was set,
# is removed as well: Docker would start it again at its next start, gate or
# no gate. The next deploy on the active machine recreates it with the bind;
# its data is on bind mounts. Runs at every clean shutdown too, so it needs no
# control volume.
release_apps() {
  rm -f "$FILONE_APPS_GATE"
  local containers container running
  containers="$(docker ps -a --filter label=com.docker.compose.project=filone-apps \
    --format '{{.Names}}')" || die "could not list the filone-apps containers"
  for container in $(grep -x filone-ingot <<<"$containers" || true) \
    $(grep -vx filone-ingot <<<"$containers" || true); do
    running="$(docker inspect -f '{{.State.Running}}' "$container")" ||
      die "could not inspect $container"
    if [ "$running" = true ]; then
      echo "  stopping $container"
      docker stop "$container" >/dev/null || die "could not stop $container"
    fi
    if ! binds_gate "$container" "$FILONE_APPS_GATE"; then
      echo "  removing $container, which has no apps gate"
      docker rm "$container" >/dev/null || die "could not remove $container"
    fi
  done
}

# Publish whether this machine holds the active role, for Alloy's textfile
# collector: filone_active_role 1 or 0, in role.prom. A machine without the
# switch publishes nothing, and its old file is removed. The value is the
# caller's, or without one whether the target runs.
stamp_active_role() { # stamp_active_role [1|0]
  local value="${1:-}" tmp
  if ! is_active_role_enforced; then
    rm -f "$FILONE_METRICS_DIR/role.prom"
    return 0
  fi
  if [ -z "$value" ]; then
    value=0
    ! machine_is_active || value=1
  fi
  # One chain: claim and release call this where set -e is off.
  mkdir -p "$FILONE_METRICS_DIR" &&
    tmp="$(mktemp "$FILONE_METRICS_DIR/.role.XXXXXX")" &&
    printf '%s\n' \
      "# HELP filone_active_role Whether this machine holds the node's active role and runs the apps." \
      "# TYPE filone_active_role gauge" \
      "filone_active_role $value" >"$tmp" &&
    chmod 0644 "$tmp" &&
    mv "$tmp" "$FILONE_METRICS_DIR/role.prom"
}

# Stop a script that runs or provisions the apps on a machine without the
# active role, after require_postgres_machine.
require_active_machine() {
  machine_is_active ||
    die "this machine does not hold the active role ($FILONE_ACTIVE_TARGET is not running),
       so it runs no apps. 'active-role.sh status' says why."
}

# Whether the argument is a plain IPv4 address.
is_ipv4() {
  [[ "$1" =~ ^(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])(\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])){3}$ ]]
}

# A setting in a machine's machine.env, read without sourcing the file, so a
# script on one machine can read another's without taking on its settings.
# Prints the value of the file's last line for the setting, or nothing when the
# file or the line is missing. Values in machine.env are unquoted.
machine_setting() { # machine_setting <node dir> <letter> <NAME>
  local file="$1/machines/$2/machine.env"
  [ -r "$file" ] || return 0
  sed -n "s/^$3=//p" "$file" | tail -n 1
}

# The node's other machines that run OpenBao on the peer link, one
# "<letter> <address>" line each: every machine but the given one whose
# machine.env sets OPENBAO_ADDRESS. Nothing on a node without machines/.
openbao_peers() { # openbao_peers <node dir> <own letter>
  local env letter address
  for env in "$1"/machines/*/machine.env; do
    [ -r "$env" ] || continue
    letter="${env%/machine.env}"
    letter="${letter##*/}"
    [ "$letter" != "$2" ] || continue
    address="$(machine_setting "$1" "$letter" OPENBAO_ADDRESS)"
    [ -z "$address" ] || echo "$letter $address"
  done
}

# Whether a directory exists on a filesystem other than the root one. fstab
# mounts the volumes nofail, so a volume that does not attach leaves an empty
# directory on the root disk, and a service started there runs on no data: an
# uninitialised OpenBao, a fresh Postgres, a Piri writing to the OS disk.
is_mounted() {
  local dev
  dev="$(stat -c %d "$1" 2>/dev/null)" && [ "$dev" != "$(stat -c %d /)" ]
}

# Refuse to run on a node whose node.env sets FILONE_STATE_DIR_IS_MOUNT=true
# while the state directory is not a mount point of its own. On prod/us-east-2
# the control directory is a parent ZFS dataset and the state directory the
# control/state dataset under it. filone_init's check on the control directory
# passes while control/state is unmounted, and its mkdir would then create the
# state directory on the parent.
#
# Declared in node.env, because a state directory that is missing because its
# dataset is not mounted looks the same as one that was never created. Left out,
# it is false, as on staging, where the state directory is a plain directory on
# the control volume.
require_state_mount() {
  case "${FILONE_STATE_DIR_IS_MOUNT-false}" in
    false) return 0 ;;
    true) ;;
    *)
      die "FILONE_STATE_DIR_IS_MOUNT is '$FILONE_STATE_DIR_IS_MOUNT' in $FILONE_NODE_DIR/node.env;
       it must be true or false." ;;
  esac
  { [ -d "$FILONE_STATE_DIR" ] && is_mount_root "$FILONE_STATE_DIR"; } ||
    die "the state directory $FILONE_STATE_DIR is not a mount point; refusing to run.
       'findmnt $FILONE_STATE_DIR' shows what is mounted there, and
       'zfs list -o name,mounted,mountpoint' which dataset is not."
}

# Expand the path variables in bind sources read with `config
# --no-interpolate`, one per line on stdin, as this machine sets them. Only
# FILONE_CONTROL_DIR and FILONE_DATA_DIR: a source that names any other
# variable fails, so that no caller acts on a path it cannot know.
#
# Usage: expand_bind_sources <platform|apps>
expand_bind_sources() {
  # SC2016: the Python program is quoted whole; nothing in it is for bash.
  # shellcheck disable=SC2016
  FILONE_CONTROL_DIR="$FILONE_CONTROL_DIR" FILONE_DATA_DIR="$FILONE_DATA_DIR" \
    PROJECT_DIR="$FILONE_NODE_DIR/$1" python3 -c '
import os, re, sys

known = {name: os.environ[name] for name in ("FILONE_CONTROL_DIR", "FILONE_DATA_DIR")}
# Compose takes a source that starts with an unexpanded variable for a
# relative path and puts the project directory in front of it.
project_prefix = os.path.abspath(os.environ["PROJECT_DIR"]) + "/"

def expand(source):
    def substitute(match):
        name = match.group(1) or match.group(2)
        if name not in known:
            sys.exit("the bind source %s names %s, which only FILONE_CONTROL_DIR and "
                     "FILONE_DATA_DIR may be" % (source, name))
        return known[name]
    return re.sub(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)", substitute, source)

for source in sys.stdin.read().splitlines():
    if source.startswith(project_prefix + "$"):
        source = source[len(project_prefix):]
    print(expand(source))
'
}

# Create the bind sources a compose project keeps on the control and data
# volumes. compose.yml sets create_host_path: false on them, so Docker no longer
# creates a missing one. Only under a mounted volume, so nothing lands on the
# root disk. Never a Piri's data directory: provision-apps.sh creates those on
# an empty volume only, and a missing one means the Piri's data is gone, which
# an empty directory would hide.
#
# Read from project_definition, which runs before the secrets env files exist.
# A source expand_bind_sources refuses stops the deploy: it may lie under
# either volume, and skipping it would leave the service unable to start.
#
# Usage: create_volume_dirs <platform|apps>
create_volume_dirs() {
  local project="$1" root roots=() sources dirs dir
  for root in "$FILONE_CONTROL_DIR" "$FILONE_DATA_DIR"; do
    ! is_mounted "$root" || roots+=("$root")
  done
  [ "${#roots[@]}" -gt 0 ] || return 0
  sources="$(project_definition "$project" | python3 -c '
import json, sys

for service in json.load(sys.stdin)["services"].values():
    for volume in service.get("volumes") or []:
        if volume.get("type") == "bind" and volume.get("target") != "/data/piri":
            print(volume["source"])
')" || die "could not read the bind mounts in nodes/$FILONE_NODE/$project/compose.yml"
  dirs="$(expand_bind_sources "$project" <<<"$sources")" ||
    die "could not expand the bind mounts in nodes/$FILONE_NODE/$project/compose.yml"
  while IFS= read -r dir; do
    for root in "${roots[@]}"; do
      [[ "$dir" != "$root"/* ]] || mkdir -p "$dir" || die "could not create $dir"
    done
  done <<<"$dirs"
}

# Fail on a node.env value that is still the placeholder it was committed with.
#
# Some values cannot be known until the account they name exists, so they are
# committed as an obviously-wrong string. Nothing downstream rejects them: a
# Grafana push with user id 000000 is refused by Grafana and Alloy keeps
# running, so without this the deploy stamps success while the node is invisible.
require_configured() {
  local name="$1" placeholder="$2"
  [ "${!name}" != "$placeholder" ] ||
    die "$name is still the placeholder $placeholder; set it in $FILONE_NODE_DIR/node.env"
}

# Whether this node's Piris keep their blobs in S3-compatible object storage,
# from whether its node.env defines PIRI_S3_ENDPOINT, empty or not. Its Piri
# base config then has a [repo.s3] section rendered from these settings.
piri_uses_s3() {
  [ -n "${PIRI_S3_ENDPOINT+set}" ]
}

# Fail on a node.env that lacks a value the apps need and only the host or the
# storage provider can supply: Ingot's byte budget, and on a node whose Piris
# keep their blobs in object storage, its endpoint and path.
# provision-apps.sh checks these before it asks for anything, and deploy-apps.sh
# on every deploy.
require_apps_inputs() {
  # Ingot reads 0 as no budget, and then its cache keeps every body until the
  # disk fills.
  [[ "${INGOT_LOCAL_BLOB_MAX_BYTES:-}" =~ ^[1-9][0-9]*$ ]] ||
    die "INGOT_LOCAL_BLOB_MAX_BYTES in $FILONE_NODE_DIR/node.env is '${INGOT_LOCAL_BLOB_MAX_BYTES:-}', not a
       positive byte count. Size it by the rule in docs/RUNBOOK.md and commit it."
  # A Piri started without its object storage would keep its blobs on its own
  # dataset, which is sized for its config and state, and fill it.
  if piri_uses_s3; then
    local name
    for name in PIRI_S3_ENDPOINT PIRI_S3_PATH; do
      [ -n "${!name:-}" ] ||
        die "$name in $FILONE_NODE_DIR/node.env is empty. This node's Piris keep their blobs in
       object storage; commit its endpoint and path."
    done
  fi
}

# Refuse an apps deploy while OpenBao lacks a secret provision-apps.sh asks
# for: the chain.love token, and on a node whose Piris use object storage its
# credentials. A store restored from a snapshot taken before provision-apps.sh
# ran holds none of them.
require_apps_secrets() {
  local names=(chain_rpc_token) name
  ! piri_uses_s3 || names+=(piri_s3_access_key_id piri_s3_secret_access_key)
  for name in "${names[@]}"; do
    bao_has external "$name" ||
      die "OpenBao has no $FILONE_BAO_MOUNT/external#$name. Run provision-apps.sh,
       which asks for it."
  done
}

# Whether this node ships its own telemetry, from whether its node.env carries
# the Grafana Cloud endpoints. A node whose host owns Alloy leaves all six out
# and needs no push token; a node that runs Alloy in the platform project has
# all six and does.
#
# All six or none. A node.env missing one of them would otherwise deploy as if
# it shipped nothing, and the operator's first sign of it would be a template
# complaining about GRAFANA_PUSH_TOKEN several steps later.
node_ships_telemetry() {
  local name set_names="" unset_names=""
  for name in GRAFANA_LOGS_URL GRAFANA_LOGS_USER GRAFANA_METRICS_URL GRAFANA_METRICS_USER \
    GRAFANA_TRACES_URL GRAFANA_TRACES_USER; do
    if [ -n "${!name:-}" ]; then
      set_names+=" $name"
    else
      unset_names+=" $name"
    fi
  done

  [ -n "$set_names" ] || return 1
  [ -n "$unset_names" ] &&
    die "$FILONE_NODE_DIR/node.env sets$set_names but not$unset_names.
       Alloy needs all six to push, or none of them for a node whose host ships
       its telemetry instead."
  return 0
}

# Whether this node pushes backups to central, from FILONE_TAKES_BACKUPS in its
# node.env. Where the backups go is not in node.env: central wraps the bucket,
# prefix and AWS region with the access key, and provision-backups.sh stores
# all five at filone/backup-target, so the target and the key that writes there
# cannot disagree.
#
# Every node.env must say true or false. With a default, a node.env that left
# the line out would run as if it took no backups, and nothing would notice
# until a backup was needed.
node_takes_backups() {
  case "${FILONE_TAKES_BACKUPS:-}" in
    true) return 0 ;;
    false) return 1 ;;
    "")
      die "FILONE_TAKES_BACKUPS is not set in $FILONE_NODE_DIR/node.env. Set it to
       true on a node that pushes its backups to central, or false on one that
       takes none." ;;
    *)
      die "FILONE_TAKES_BACKUPS is '$FILONE_TAKES_BACKUPS' in $FILONE_NODE_DIR/node.env;
       it must be true or false." ;;
  esac
}

# --- systemd ---------------------------------------------------------------

# The service unit this process is running inside, or nothing when it was
# started from a shell. Read from the cgroup, which is where systemd records it
# and the one answer that stays right through a re-exec.
current_service_unit() {
  local cgroup
  cgroup="$(tail -1 /proc/self/cgroup 2>/dev/null || true)"
  [[ "$cgroup" =~ /([^/[:space:]]+\.service) ]] || return 0
  printf '%s' "${BASH_REMATCH[1]}"
}

# Whether a path is one an app keeps its data in, by its name alone: a
# directory named for a Piri or for Ingot, or the blobs directory of an Ingot
# whose data is split across filesystems. reset-apps.sh empties nothing else.
is_app_data_dir() {
  [[ "$(basename "$1")" =~ ^(piri(-[0-9]+)?|ingot)$ ]] || [[ "$1" == */ingot/blobs ]]
}

# Install the checkout's units into /etc/systemd/system and remove the ones the
# checkout no longer has. Called by every reconcile pass and by provisioning,
# which needs the units on the box before the operator can enable the timers.
#
# Against the whole directory rather than against the diff. A unit
# deleted or renamed in the checkout has to leave /etc/systemd/system too:
# daemon-reload leaves an orphan installed, and an orphan that was enabled goes
# on running a workflow git no longer contains.
sync_systemd_units() {
  local unit name wanted="" changed=0
  local self_unit
  self_unit="$(current_service_unit)"

  shopt -s nullglob
  for unit in "$FILONE_CHECKOUT"/systemd/filone-*.service "$FILONE_CHECKOUT"/systemd/filone-*.timer \
    "$FILONE_CHECKOUT"/systemd/filone-*.target; do
    name="$(basename "$unit")"
    wanted+="$name"$'\n'
    cmp -s "$unit" "/etc/systemd/system/$name" && continue
    install -m 0644 "$unit" "/etc/systemd/system/$name"
    echo "  installed $name"
    changed=1
  done

  # Only this project's units. Anything else in /etc/systemd/system belongs to
  # the distribution or to whoever put it there, and is none of our business.
  #
  # Timers before services, because a service stopped while its timer is still
  # enabled gets started again on the timer's next tick.
  for unit in /etc/systemd/system/filone-*.timer /etc/systemd/system/filone-*.service \
    /etc/systemd/system/filone-*.target; do
    name="$(basename "$unit")"
    grep -qxF "$name" <<<"$wanted" && continue
    echo "  removing $name, which the checkout no longer has"
    if [ "$name" = "$self_unit" ]; then
      # The caller is running inside that unit, and `--now` would stop it here,
      # before the removal, the daemon-reload and the rest of the run ever
      # happen. Disabling is enough: the unit goes when this run ends.
      echo "    it is the unit this run is inside, so it is disabled and left to exit"
      systemctl disable "$name" >/dev/null 2>&1 || true
    else
      systemctl disable --now "$name" >/dev/null 2>&1 || true
    fi
    rm -f "$unit"
    changed=1
  done
  shopt -u nullglob

  [ "$changed" -eq 0 ] || systemctl daemon-reload
}

# Enable filone-standby-check.timer on a machine whose node has another one, and
# disable it elsewhere. On both machines: a run checks nothing on the one that
# holds the active role, so a change of role needs no change here.
#
# A machine installs appliancectl apart from its checkout, so the unit can be
# here before a build that has the command. The help is what every build answers
# without doing anything. A failure only warns, and the next pass tries again.
sync_standby_check_timer() {
  local timer=filone-standby-check.timer wanted=0
  if [ -z "$FILONE_MACHINE_DIR" ] || [ -z "$(openbao_peers "$FILONE_NODE_DIR" "$FILONE_MACHINE")" ]; then
    # No later run would remove it.
    rm -f "$FILONE_METRICS_DIR/standby_readiness.prom" || true
  elif command -v appliancectl >/dev/null &&
    grep -qE '^ +appliancectl standby (.* )?check( |$)' < <(appliancectl --help 2>/dev/null); then
    wanted=1
  else
    echo "  the installed appliancectl has no 'standby check', so $timer stays off"
  fi
  if [ "$wanted" -eq 0 ]; then
    systemctl is-enabled --quiet "$timer" 2>/dev/null || return 0
    if ! systemctl disable --now "$timer" >/dev/null; then
      echo "WARNING: could not disable $timer; the next pass tries again" >&2
      return 0
    fi
    echo "  $timer disabled"
  # Enabled is not enough: its start can have failed, or someone stopped it.
  elif ! systemctl is-enabled --quiet "$timer" 2>/dev/null ||
    ! systemctl is-active --quiet "$timer" 2>/dev/null; then
    if ! systemctl enable --now "$timer" >/dev/null; then
      echo "WARNING: could not enable $timer; the next pass tries again" >&2
      return 0
    fi
    echo "  $timer enabled"
  fi
}

# --- Serialising deploys ---------------------------------------------------

# One lock for the checkout and every deploy entry point. The reconcile timer
# resets the checkout while an operator may be part-way through a manual deploy,
# and that reset replaces the very scripts and rendered configuration the manual
# run is reading: it would finish having run a mixture of two revisions and then
# record whichever HEAD won the race as the one it deployed.
#
# The wait is long because a deploy waiting on Piri's proving window legitimately
# takes most of an hour. Past that, something is stuck and saying so beats a
# timer that hangs forever.
# A test of a script that runs against stubs moves the lock file elsewhere.
FILONE_DEPLOY_LOCK_FILE="${FILONE_DEPLOY_LOCK_FILE:-/run/fil-one/deploy.lock}"
FILONE_DEPLOY_LOCK_WAIT=3600

# flock does not nest, so a deploy script called by reconcile.sh would wait for
# a lock its own parent holds. The parent exports this instead, and children see
# the lock as already taken because they inherit the descriptor with it.
take_deploy_lock() {
  [ -z "${FILONE_DEPLOY_LOCK_HELD:-}" ] || return 0

  install -d -m 0700 /run/fil-one
  exec 9>"$FILONE_DEPLOY_LOCK_FILE"
  flock -w "$FILONE_DEPLOY_LOCK_WAIT" 9 ||
    die "another deploy has held $FILONE_DEPLOY_LOCK_FILE for ${FILONE_DEPLOY_LOCK_WAIT}s.
       'fuser -v $FILONE_DEPLOY_LOCK_FILE' names the process holding it."
  export FILONE_DEPLOY_LOCK_HELD=1
}

# --- OpenBao ---------------------------------------------------------------

# shellcheck source=lib/openbao.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/openbao.sh"

# --- The Postgres WAL archive ----------------------------------------------

# shellcheck source=lib/walg.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/walg.sh"

# --- The estate's buckets --------------------------------------------------

# shellcheck source=lib/estate.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/estate.sh"

# Postgres on the peer link, for the node's standby to replicate from.
# shellcheck source=lib/replication.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/replication.sh"

# --- Pinned images ---------------------------------------------------------

# shellcheck source=lib/pinned-images.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/pinned-images.sh"

# --- Rendering -------------------------------------------------------------

# Substitute ${NAME} in a template from the environment, writing the result into
# the secrets tmpfs at 0400 root.
#
# Python rather than envsubst (not installed) or an eval'd heredoc (which would
# let a `$(...)` inside a secret run as root). Only the exact form ${NAME} is
# replaced; a bare $ is left alone, and a name with no value in the environment
# is an error rather than an empty string, because an empty password renders a
# config that starts and then fails somewhere far away.
render_template() {
  local template="$1" destination="$2" tmp
  [ -r "$template" ] || die "no template at $template"

  # Every write below is checked by hand. Both of these functions answer
  # "changed?" through their exit status, so callers invoke them in an OR-list,
  # and bash turns errexit off for the whole body of a function called that way.
  # An unchecked mktemp or mv would then be silently ignored and the caller
  # would carry on with a stale or missing file.
  tmp="$(mktemp "$FILONE_SECRETS_DIR/.render.XXXXXX")" || die "mktemp failed in $FILONE_SECRETS_DIR"
  chmod 0400 "$tmp" || die "could not chmod $tmp"

  if ! python3 -c '
import os, re, sys

template, destination = sys.argv[1], sys.argv[2]
missing = []

def substitute(match):
    name = match.group(1)
    if name not in os.environ:
        missing.append(name)
        return ""
    return os.environ[name]

with open(template) as handle:
    rendered = re.sub(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}", substitute, handle.read())

if missing:
    sys.exit("unset in the environment: " + ", ".join(sorted(set(missing))))

with open(destination, "w") as handle:
    handle.write(rendered)
' "$template" "$tmp"; then
    rm -f "$tmp"
    die "rendering $template failed"
  fi

  # Compare before replacing, so the caller can restart only what changed.
  if [ -f "$destination" ] && cmp -s "$tmp" "$destination"; then
    rm -f "$tmp"
    return 1
  fi

  mv "$tmp" "$destination" || die "could not write $destination"
  chmod 0400 "$destination" || die "could not chmod $destination"
  return 0
}

# Write a literal secret into the tmpfs, same 0400 and same changed/unchanged
# answer as render_template, and the same hand-checked writes.
write_secret_file() {
  local destination="$1" content="$2" tmp
  tmp="$(mktemp "$FILONE_SECRETS_DIR/.write.XXXXXX")" || die "mktemp failed in $FILONE_SECRETS_DIR"
  chmod 0400 "$tmp" || die "could not chmod $tmp"
  printf '%s' "$content" >"$tmp" || die "could not write $tmp"

  if [ -f "$destination" ] && cmp -s "$tmp" "$destination"; then
    rm -f "$tmp"
    return 1
  fi

  mv "$tmp" "$destination" || die "could not write $destination"
  chmod 0400 "$destination" || die "could not chmod $destination"
  return 0
}

# Piri's --wallet-file is not a private key. It is a hex-encoded Filecoin
# keystore record, {"Type":"delegated","PrivateKey":"<base64 raw key>"}, hex
# again on the outside — piri reads the file, hex-decodes it and unmarshals the
# JSON. OpenBao holds the bare key, so the wrapping happens here.
#
# The key goes in on stdin, not in argv. Another local process can read a root
# process's /proc/<pid>/cmdline, and this runs on every apps deploy.
piri_wallet_hex() {
  local raw_key="$1"
  printf '%s' "$raw_key" | python3 -c '
import base64, binascii, json, sys

raw = binascii.unhexlify(sys.stdin.read().strip())
record = json.dumps({"Type": "delegated", "PrivateKey": base64.b64encode(raw).decode()},
                    separators=(",", ":"))
sys.stdout.write(binascii.hexlify(record.encode()).decode())
'
}

# --- Compose ---------------------------------------------------------------

# The seal token is in an env file of its own because of the order things come
# up in: OpenBao needs it before OpenBao can answer, and everything in
# platform.env is read out of OpenBao.
compose_platform() {
  platform_project_args
  docker compose "${FILONE_PLATFORM_ARGS[@]}" \
    --env-file "$FILONE_SECRETS_DIR/openbao.env" \
    --env-file "$FILONE_SECRETS_DIR/platform.env" \
    "$@"
}

compose_apps() {
  local machine_env=() gate=()
  [ -z "$FILONE_MACHINE_DIR" ] || machine_env=(--env-file "$FILONE_MACHINE_DIR/machine.env")
  if is_active_role_enforced; then
    write_apps_gate_override
    gate=(-f "$FILONE_NODE_DIR/apps/compose.yml" -f "$FILONE_APPS_GATE_OVERRIDE")
  fi
  docker compose \
    --project-directory "$FILONE_NODE_DIR/apps" \
    -p filone-apps \
    ${gate[@]+"${gate[@]}"} \
    --env-file "$FILONE_NODE_DIR/node.env" \
    ${machine_env[@]+"${machine_env[@]}"} \
    --env-file "$FILONE_NODE_DIR/apps/versions.env" \
    --env-file "$FILONE_SECRETS_DIR/apps.env" \
    "$@"
}

# Write the override that gives OpenBao its gate. JSON, which is YAML too.
write_openbao_gate_override() {
  install -d -m 0700 -o root -g root "$(dirname "$FILONE_OPENBAO_GATE_OVERRIDE")"
  printf '{"services": {"openbao": {"volumes": [{"type": "bind", "source": "%s", "target": "/run/filone-gate", "read_only": true, "bind": {"create_host_path": false}}]}}}\n' \
    "$FILONE_OPENBAO_GATE" >"$FILONE_OPENBAO_GATE_OVERRIDE.tmp"
  mv "$FILONE_OPENBAO_GATE_OVERRIDE.tmp" "$FILONE_OPENBAO_GATE_OVERRIDE"
}

# Write the override that gives every service of the apps project the apps
# gate. Read from the project's own compose.yml each time, so a Piri added there
# is gated from its first deploy.
write_apps_gate_override() {
  local definition
  definition="$(docker compose --project-directory "$FILONE_NODE_DIR/apps" -p filone-apps \
    -f "$FILONE_NODE_DIR/apps/compose.yml" config --no-interpolate --format json)" ||
    die "could not read nodes/$FILONE_NODE/apps/compose.yml"
  install -d -m 0700 -o root -g root "$(dirname "$FILONE_APPS_GATE_OVERRIDE")"
  python3 -c '
import json, sys

gate = {
    "type": "bind",
    "source": sys.argv[1],
    "target": "/run/filone-gate",
    "read_only": True,
    "bind": {"create_host_path": False},
}
services = json.load(sys.stdin).get("services", {})
json.dump({"services": {name: {"volumes": [gate]} for name in sorted(services)}}, sys.stdout, indent=2)
print()
' "$FILONE_APPS_GATE" <<<"$definition" >"$FILONE_APPS_GATE_OVERRIDE.tmp"
  mv "$FILONE_APPS_GATE_OVERRIDE.tmp" "$FILONE_APPS_GATE_OVERRIDE"
}

# The platform project as this machine runs it, into FILONE_PLATFORM_ARGS: its
# compose files, its profiles and its committed env files, without the secrets.
#
#   without-postgres.yml          on a machine that runs no Postgres now
#                                 (platform_includes_postgres), which takes
#                                 Postgres out by giving it a profile nothing
#                                 enables, so the definitions in compose.yml
#                                 stay as the machine with Postgres hashes them
#   openbao-gate.yml              on a machine that takes the active role at run
#                                 time: OpenBao's gate
#   --profile alloy               where the machine ships its own telemetry
#   --profile caddy               where the machine's host runs no Caddy; only
#                                 a node whose machines differ gives its Caddy
#                                 the profile
#   machine.env                   after node.env
#   platform-versions.env         the machine's own pins, after versions.env,
#                                 during a rolling upgrade
FILONE_PLATFORM_ARGS=()
platform_project_args() {
  local platform="$FILONE_NODE_DIR/platform"
  FILONE_PLATFORM_ARGS=(--project-directory "$platform" -p filone-platform -f "$platform/compose.yml")
  platform_includes_postgres || FILONE_PLATFORM_ARGS+=(-f "$platform/without-postgres.yml")
  if is_active_role_enforced; then
    write_openbao_gate_override
    FILONE_PLATFORM_ARGS+=(-f "$FILONE_OPENBAO_GATE_OVERRIDE")
  fi
  ! node_ships_telemetry || FILONE_PLATFORM_ARGS+=(--profile alloy)
  ! machine_runs_caddy || FILONE_PLATFORM_ARGS+=(--profile caddy)
  FILONE_PLATFORM_ARGS+=(--env-file "$FILONE_NODE_DIR/node.env")
  [ -z "$FILONE_MACHINE_DIR" ] ||
    FILONE_PLATFORM_ARGS+=(--env-file "$FILONE_MACHINE_DIR/machine.env")
  FILONE_PLATFORM_ARGS+=(--env-file "$platform/versions.env")
  [ -z "$FILONE_MACHINE_DIR" ] || [ ! -f "$FILONE_MACHINE_DIR/platform-versions.env" ] ||
    FILONE_PLATFORM_ARGS+=(--env-file "$FILONE_MACHINE_DIR/platform-versions.env")
}

# A compose project's services as `config --no-interpolate` reads them, as
# JSON, with the platform's services this machine does not run left out. It
# answers before the project's secrets env files exist, after a reboot or on a
# node that has never deployed apps.
#
# The profiles are filtered here because `config --no-interpolate` lists every
# service whatever its profiles: Alloy on a machine whose host ships its
# telemetry, Caddy on one whose host runs it, Postgres on a machine without
# it. The apps project is read whole,
# as it always was.
#
# Usage: project_definition <platform|apps>
project_definition() {
  local project="$1" definition profiles=()
  if [ "$project" = apps ] || [ "$project" = compat ]; then
    docker compose --project-directory "$FILONE_NODE_DIR/$project" -p "filone-$project" \
      config --no-interpolate --format json
    return
  fi
  platform_project_args
  definition="$(docker compose "${FILONE_PLATFORM_ARGS[@]}" config --no-interpolate --format json)" ||
    return 1
  ! node_ships_telemetry || profiles=(alloy)
  ! machine_runs_caddy || profiles+=(caddy)
  python3 -c '
import json, sys

document = json.load(sys.stdin)
enabled = set(sys.argv[1:])
document["services"] = {
    name: service for name, service in document.get("services", {}).items()
    if not service.get("profiles") or enabled & set(service["profiles"])
}
json.dump(document, sys.stdout)
' ${profiles[@]+"${profiles[@]}"} <<<"$definition"
}

# The services of a compose project that should be running and are not, one
# per line as `<service> <state>`. The state is Docker's (exited, created,
# paused, dead), or `missing` for a service with no container at all. A
# container Docker is restarting counts as running: starting it again would
# change nothing. A one-shot service, one whose restart policy is "no" or
# unset, such as postgres-init, is left out, since exiting is its job.
#
# The definition is project_definition's and the containers are found by their
# compose labels, so it answers before the project's env files exist and for
# services that set no container_name, and leaves out the platform services
# this machine does not run.
#
# Usage: stopped_services <platform|apps> [service...]
# With service names, only those are checked.
stopped_services() {
  local project="$1" definition states
  shift
  definition="$(project_definition "$project")" ||
    die "could not read nodes/$FILONE_NODE/$project/compose.yml"
  states="$(docker ps -a \
    --filter "label=com.docker.compose.project=filone-$project" \
    --filter label=com.docker.compose.oneoff=False \
    --format '{{.Label "com.docker.compose.service"}} {{.State}}')" ||
    die "could not list the filone-$project containers"
  python3 -c '
import json, sys

services = json.load(sys.stdin)["services"]
up = ("running", "restarting")
states = {}
for line in sys.argv[1].splitlines():
    name, _, state = line.partition(" ")
    if states.get(name) not in up:
        states[name] = state
wanted = sys.argv[2:] or sorted(services)
for name in wanted:
    if services[name].get("restart", "no") == "no":
        continue
    state = states.get(name, "missing")
    if state not in up:
        print(name, state)
' "$states" "$@" <<<"$definition"
}

# --- Change detection --------------------------------------------------------

# Set a flag variable when a check reports "changed" by exit status, which
# `set -e` would otherwise read as a failure on every unchanged file.
#
# Usage: mark <flag variable name> <command> [args...]
mark() {
  local -n flag="$1"
  shift
  # shellcheck disable=SC2034 # flag is a nameref; the write lands in the caller
  if "$@"; then flag=1; fi
}

# The project's fully resolved definition, plus the contents of every committed
# file it bind-mounts, hashed together. An edit to node.env changes a service's
# environment or its command without changing any rendered file, and an edit to
# the Caddyfile or to Piri's entrypoint changes neither: compose resolves a bind
# mount to a path and never looks at what is behind it, so a definition-only
# hash reads those edits as no change, the deploy picks --no-recreate, and the
# container keeps serving its old configuration while the hash is recorded as
# applied.
#
# Only bind sources under the node directory are read. That is where the
# committed files live. A bind-mounted directory, such as Alloy's config
# directory, counts with every file under it. The rendered secrets on the tmpfs are already covered by
# what render_template and write_secret_file return, and the data volumes are
# not configuration.
#
# With a service name, that service's definition is hashed together with the
# top-level networks, volumes, secrets and configs it references. Those live
# outside the service block, so a change to one of them would otherwise read as
# no change to any service. Without a service name, the whole project's
# definition is hashed.
#
# With `definition` as the third argument, the bind-mounted files are left out,
# so the hash changes only when the service definition itself does.
compose_config_hash() {
  local compose_fn="$1" service="${2:-}" scope="${3:-}"
  "$compose_fn" config --format json |
    FILONE_HASH_ROOT="$FILONE_NODE_DIR" FILONE_HASH_SCOPE="$scope" python3 -c '
import hashlib, json, os, sys

document = json.load(sys.stdin)
root = os.path.realpath(os.environ["FILONE_HASH_ROOT"]) + os.sep

def referenced(service):
    keys = {
        "networks": list(service.get("networks") or {}),
        "volumes": [v["source"] for v in service.get("volumes") or []
                    if isinstance(v, dict) and v.get("type") == "volume"],
        "secrets": [s["source"] for s in service.get("secrets") or [] if isinstance(s, dict)],
        "configs": [c["source"] for c in service.get("configs") or [] if isinstance(c, dict)],
    }
    return {kind: {key: (document.get(kind) or {}).get(key) for key in names}
            for kind, names in keys.items() if names}

if len(sys.argv) > 1:
    name = sys.argv[1]
    services = {name: document["services"][name]}
    config = {"service": services[name], "referenced": referenced(services[name])}
else:
    services = document.get("services", {})
    config = document

mounted = {}
for name in sorted(services) if os.environ["FILONE_HASH_SCOPE"] != "definition" else []:
    for volume in services[name].get("volumes") or []:
        if not isinstance(volume, dict) or volume.get("type") != "bind":
            continue
        source = volume.get("source")
        if not source:
            continue
        resolved = os.path.realpath(source)
        if not resolved.startswith(root):
            continue
        if os.path.isdir(resolved):
            files = sorted(os.path.join(directory, file)
                           for directory, _, names in os.walk(resolved) for file in names)
        else:
            files = [resolved]
        for path in files:
            if not os.path.isfile(path):
                continue
            with open(path, "rb") as handle:
                mounted[path] = hashlib.sha256(handle.read()).hexdigest()

payload = {"config": config, "mounted": mounted}
print(hashlib.sha256(json.dumps(payload, sort_keys=True).encode()).hexdigest())
' ${service:+"$service"}
}

# Compare a hash against the one the last successful deploy recorded under this
# name. A name nothing has recorded yet counts as changed.
config_changed() {
  local name="$1" current="$2" previous
  previous="$(cat "$FILONE_STATE_DIR/$name.sha256" 2>/dev/null || true)"
  [ "$current" != "$previous" ]
}

config_hash_record() {
  printf '%s\n' "$2" >"$FILONE_STATE_DIR/$1.sha256"
}

# Run a command that reports "changed" by exit status, such as write_secret_file
# or render_template, and forget the hash recorded under <name> the moment it
# reports a change. Rendering compares by content, so a run that writes a new
# file and then dies before its service is recreated would read that file as
# unchanged on the next pass and keep the old container. With the hash gone,
# config_changed keeps the service marked changed until a run records it
# healthy. Returns the command's status, and stops the run when the hash
# cannot be removed, since a changed render would then read as unchanged.
#
# Usage: forget_hash_on_change <name> <command> [args...]
forget_hash_on_change() {
  local name="$1"
  shift
  "$@" || return
  rm -f "$FILONE_STATE_DIR/$name.sha256" ||
    die "could not forget the recorded hash $FILONE_STATE_DIR/$name.sha256"
  return 0
}

# A moving tag resolving to a new digest is invisible to compose, which compares
# the tag string, so the running image id is compared against the pulled one. A
# service with no container yet counts as different: it has to be created.
image_differs() {
  local compose_fn="$1" service="$2" container image running desired
  container="$("$compose_fn" ps -aq "$service" 2>/dev/null | head -n1)"
  [ -n "$container" ] || return 0

  image="$("$compose_fn" config --format json |
    python3 -c 'import json, sys; print(json.load(sys.stdin)["services"][sys.argv[1]]["image"])' \
      "$service")"
  running="$(docker inspect -f '{{.Image}}' "$container" 2>/dev/null || echo none)"
  desired="$(docker image inspect -f '{{.Id}}' "$image" 2>/dev/null || echo unknown)"
  [ "$running" != "$desired" ]
}

# --- Caddy -----------------------------------------------------------------

# Whether the platform's Caddy changed in its Caddyfile alone: same image, same
# definition as the last deploy recorded under platform-caddy-definition. Such a
# change, like the site block for a new Piri, is applied by reload_caddy without
# a restart. A Caddy that has never recorded a definition is not one, and
# neither is a stopped Caddy, which has nothing to reload into and needs the
# recreate that starts it.
caddy_only_caddyfile_changed() {
  [ -n "$(compose_platform ps -q caddy)" ] &&
    ! image_differs compose_platform caddy &&
    ! config_changed platform-caddy-definition "$(compose_config_hash compose_platform caddy definition)"
}

# Load the checkout's Caddyfile into the running Caddy. Caddy validates the new
# config before it swaps it in and keeps serving the old one if it is invalid.
#
# Sent over stdin rather than read from Caddy's bind mount: the mount holds the
# file the container started with, and the checkout replaces the file rather
# than writing into it, so the mounted copy goes stale.
reload_caddy() {
  local container
  container="$(compose_platform ps -q caddy)"
  [ -n "$container" ] || die "Caddy is not running, so there is nothing to reload"
  docker exec -i "$container" sh -c \
    'cat >/tmp/Caddyfile && caddy reload --config /tmp/Caddyfile --adapter caddyfile' \
    <"$FILONE_NODE_DIR/platform/config/caddy/Caddyfile" ||
    die "Caddy refused the new Caddyfile and kept serving the old one"
}

# --- Alloy -----------------------------------------------------------------

# Where the checkout keeps the platform Alloy's config, and where the container
# reads it. compose.yml mounts the directory rather than the file: a single-file
# bind mount keeps the file the container started with after the checkout
# replaces it, so a reload would read the old config.
ALLOY_CONFIG_PATH=platform/config/alloy/config.alloy
ALLOY_CONTAINER_CONFIG=/etc/alloy/config.alloy

# Whether the platform's Alloy changed in its config file alone: same image,
# same definition as the last deploy recorded under platform-alloy-definition,
# and a running container that already sees the checkout's file. Such a change
# is applied by reload_alloy without a restart. A stopped Alloy, one that has
# never recorded a definition, and one still on a single-file mount that shows
# it the old file all need the recreate.
alloy_only_config_changed() {
  local container
  container="$(compose_platform ps -q alloy)"
  [ -n "$container" ] &&
    ! image_differs compose_platform alloy &&
    ! config_changed platform-alloy-definition "$(compose_config_hash compose_platform alloy definition)" &&
    docker exec "$container" cat "$ALLOY_CONTAINER_CONFIG" 2>/dev/null |
    cmp -s - "$FILONE_NODE_DIR/$ALLOY_CONFIG_PATH"
}

# Ask the running Alloy to load its config file again, through its
# /-/reload endpoint. Alloy validates the new config first and keeps running
# the old one when it does not load. The image has no HTTP client, so the
# request goes through bash's /dev/tcp inside the container.
#
# Returns non-zero, after printing Alloy's answer, for anything but HTTP 200:
# a refused config, a refused connection, or no answer within a minute.
reload_alloy() {
  local container response status_line
  container="$(compose_platform ps -q alloy)"
  if [ -z "$container" ]; then
    echo "ERROR: Alloy is not running, so there is nothing to reload" >&2
    return 1
  fi
  # shellcheck disable=SC2016 # expanded by bash inside the container
  response="$(docker exec "$container" timeout 60 bash -c '
    exec 3<>/dev/tcp/127.0.0.1/12345 || exit 1
    printf "POST /-/reload HTTP/1.0\r\nHost: localhost\r\nContent-Length: 0\r\n\r\n" >&3
    cat <&3' 2>&1)" || true
  status_line="${response%%$'\n'*}"
  if [[ "$status_line" =~ ^HTTP/1\.[01]\ 200 ]]; then
    return 0
  fi
  echo "ERROR: Alloy did not load the new config and keeps running the old one." >&2
  echo "       Its answer to POST /-/reload:" >&2
  printf '%s\n' "${response:-<none>}" | tr -d '\r' | sed 's/^/       /' >&2
  return 1
}

# --- Piri ------------------------------------------------------------------

# The Piri services in the node's apps project, in index order: piri-0, piri-1
# and so on for a node that runs one Piri per storage volume, or the single
# `piri` of a node that has not moved to that layout. Every other name a Piri
# has on the box is derived from its service name: container filone-<service>,
# OpenBao path <service>, and secret files <service>.pem and
# <service>-owner-wallet.hex. Its Postgres database is the service name with
# `_` for `-` (piri_0), so a one-off query does not have to quote it.
#
# Read without interpolation, so it answers before apps.env has been rendered:
# keygen.sh needs the list on a node that has never deployed apps.
piri_services() {
  local services
  services="$(docker compose --project-directory "$FILONE_NODE_DIR/apps" -p filone-apps     config --no-interpolate --services)" ||
    die "could not read the services in nodes/$FILONE_NODE/apps/compose.yml"
  services="$(grep -E '^piri(-[0-9]+)?$' <<<"$services" | sort -V || true)"
  [ -n "$services" ] || die "nodes/$FILONE_NODE/apps/compose.yml defines no Piri service"
  printf '%s\n' "$services"
}

# The apps project's services other than Bucket Intelligence's two and the
# import service's three (the service, import-lb and import-pgbouncer), one per
# line. deploy-rag.sh and deploy-import.sh deploy and wait for those on their
# own, so a deploy that waits on these is never failed by them. Read without
# interpolation, as piri_services does. `config --services` lists a service
# its profile leaves out too, and naming one to `up` would start it.
apps_core_services() {
  local services
  services="$(docker compose --project-directory "$FILONE_NODE_DIR/apps" -p filone-apps \
    config --no-interpolate --services)" ||
    die "could not read the services in nodes/$FILONE_NODE/apps/compose.yml"
  grep -vxE 'rag-embed|rag-engine|import-service|import-lb|import-pgbouncer' <<<"$services" || true
}

# --- The IST-1 compatibility server -----------------------------------------

# The compat project, as deploy-compat.sh runs it: node.env, the machine's
# machine.env when it has one, and the project's own versions.env. Its secrets
# reach the server through compat.env, which compose.yml names itself.
compose_compat() {
  local machine_env=()
  [ -z "$FILONE_MACHINE_DIR" ] || machine_env=(--env-file "$FILONE_MACHINE_DIR/machine.env")
  docker compose \
    --project-directory "$FILONE_NODE_DIR/compat" \
    -p filone-compat \
    --env-file "$FILONE_NODE_DIR/node.env" \
    ${machine_env[@]+"${machine_env[@]}"} \
    --env-file "$FILONE_NODE_DIR/compat/versions.env" \
    "$@"
}

# Whether the node has a compat project in its checkout.
compat_defined() {
  [ -f "$FILONE_NODE_DIR/compat/compose.yml" ]
}

# Whether node.env switches the compat project on. Anything but the exact word
# true leaves it off.
compat_enabled() {
  [ "${COMPAT_ENABLED:-}" = true ]
}

# The image the node's compat versions.env pins under <name>, or nothing.
compat_pin() { # compat_pin <name>
  sed -n "s/^$1=//p" "$FILONE_NODE_DIR/compat/versions.env" | tail -n 1
}

# The compat project's settings still empty or PLACEHOLDER, one name per line,
# or nothing once every one is set: the server's image pin and the node.env
# values compat/compose.yml interpolates. deploy-compat.sh leaves the project
# stopped while this prints anything. The recovery key is the import service's,
# since one appliance is one site.
compat_placeholders() {
  local name
  case "$(compat_pin COMPAT_SERVER_IMAGE)" in "" | PLACEHOLDER) echo COMPAT_SERVER_IMAGE ;; esac
  for name in COMPAT_DATA_CENTER_NAME COMPAT_PACK_S3_BUCKET COMPAT_SUBNET \
    IMPORT_SERVICE_RECOVERY_PUBLIC_KEY; do
    case "${!name:-}" in "" | PLACEHOLDER) echo "$name" ;; esac
  done
}

# The compat network's fixed addresses, derived from COMPAT_SUBNET as
# import_service_address derives the import service's: the server's, the last
# usable one, then compat-pgbouncer's, the one below it. Docker's allocator
# counts up from the bottom, so the other containers never reach them. Fails on
# anything but an IPv4 network with room for both and a gateway.
compat_addresses() { # compat_addresses <subnet>
  python3 -c '
import ipaddress, sys
try:
    network = ipaddress.ip_network(sys.argv[1])
except ValueError:
    sys.exit("not a network: %s" % sys.argv[1])
if network.version != 4 or network.num_addresses < 8:
    sys.exit("not an IPv4 network with room for the server and PgBouncer: %s" % network)
print(network.broadcast_address - 1)
print(network.broadcast_address - 2)
' "$1"
}

# The ids of every container of the compat project, by compose label, as
# stopped_services finds containers, so it answers when the project's files are
# gone from the checkout. Fails when Docker does not answer.
compat_containers() {
  docker ps -aq --filter label=com.docker.compose.project=filone-compat
}

# What PgBouncer needs from the legacy account database's DSN, which OpenBao
# holds in libpq's keyword form, one NAME=value line each: ACCOUNTS_HOST,
# ACCOUNTS_PORT (5432 when unnamed), ACCOUNTS_DBNAME and
# ACCOUNTS_CONNECT_TIMEOUT (10 when unnamed). The database is reached over the
# tunnel with no TLS, so sslmode may only be absent or disable. Any other
# keyword, a URI, several hosts or a backslash stop the deploy, with a message
# naming the keyword and never the DSN.
accounts_dsn_fields() { # accounts_dsn_fields <dsn>
  python3 -c '
import re, sys

dsn = sys.argv[1]

def refuse(message):
    sys.exit("the legacy account database DSN " + message)

if "://" in dsn:
    refuse("is a URI; store it in keyword form, host=... port=... dbname=...")
if "\\" in dsn:
    refuse("holds a backslash, which libpq reads as an escape; store it without one")

fields, rest = {}, dsn
while True:
    rest = rest.lstrip()
    if not rest:
        break
    match = re.match(r"([A-Za-z_]+)\s*=\s*(\S*)", rest)
    if not match:
        refuse("is not in keyword form")
    fields[match.group(1)] = match.group(2)
    rest = rest[match.end():]

for name in fields:
    if name not in {"host", "port", "dbname", "sslmode", "connect_timeout"}:
        refuse("sets %s, which PgBouncer would not carry; take it out or map it in lib.sh" % name)
if fields.get("sslmode", "disable") != "disable":
    refuse("sets sslmode to something other than disable; the account database is reached over the tunnel without TLS")
for name in ("host", "dbname"):
    if not fields.get(name):
        refuse("names no %s" % name)
if "," in fields["host"]:
    refuse("names several hosts in host; PgBouncer takes one")

def number(name, default, low, high):
    value = fields.get(name, default)
    if not re.fullmatch(r"[0-9]+", value) or not low <= int(value) <= high:
        refuse("sets %s to %r, not a whole number from %d to %d" % (name, value, low, high))
    return value

print("ACCOUNTS_HOST=" + fields["host"])
print("ACCOUNTS_PORT=" + number("port", "5432", 1, 65535))
print("ACCOUNTS_DBNAME=" + fields["dbname"])
print("ACCOUNTS_CONNECT_TIMEOUT=" + number("connect_timeout", "10", 1, 3600))
' "$1"
}

# Export accounts_dsn_fields's ACCOUNTS_* fields of <dsn>, which compat-pgbouncer's template
# reads, or stop naming <label>, the DSN's OpenBao field.
accounts_fields_export() { # accounts_fields_export <label> <dsn>
  local fields line
  fields="$(accounts_dsn_fields "$2")" ||
    die "OpenBao's $1 cannot be carried to PgBouncer, as the line above says."
  while IFS= read -r line; do
    case "${line%%=*}" in
      ACCOUNTS_*) export "${line%%=*}=${line#*=}" ;;
      *) die "accounts_dsn_fields printed '${line%%=*}', which is not a ACCOUNTS_ field" ;;
    esac
  done <<<"$fields"
}

# --- The import service ----------------------------------------------------

# The image the node's apps versions.env pins under <name>, or nothing. Read
# from the file, which filone_init does not load.
apps_pin() { # apps_pin <name>
  sed -n "s/^$1=//p" "$FILONE_NODE_DIR/apps/versions.env" | tail -n 1
}

# The image the node's apps versions.env pins for the import service, or
# nothing.
import_service_image() {
  apps_pin IMPORT_SERVICE_IMAGE
}

# The import service's settings still empty or PLACEHOLDER, one name per line,
# or nothing once every one is set: its image pin and the node.env values
# apps/compose.yml interpolates into it. deploy-import.sh leaves the service
# stopped while this prints anything. IMPORT_SERVICE_S3_PREFIX may be empty.
import_service_placeholders() {
  local name
  case "$(import_service_image)" in "" | PLACEHOLDER) echo IMPORT_SERVICE_IMAGE ;; esac
  for name in IMPORT_SERVICE_PORT IMPORT_SERVICE_ALLOWED_CLIENTS IMPORT_SERVICE_LEASE_HOLDER \
    IMPORT_SERVICE_S3_BUCKET IMPORT_SERVICE_RECOVERY_PUBLIC_KEY; do
    case "${!name:-}" in "" | PLACEHOLDER) echo "$name" ;; esac
  done
}

# Remove the import service's container, if there is one. deploy-import.sh
# calls it when a setting is a placeholder again, so a service deployed with
# earlier settings does not keep running and publishing its port. By container
# name, as container_exists is, since compose_apps needs an apps.env that may
# not be rendered.
import_service_remove() { # import_service_remove <container>
  local status=0
  container_exists "$1" || status=$?
  case "$status" in
    0) ;;
    1) return 0 ;;
    *) die "could not ask Docker whether $1 exists" ;;
  esac
  echo "  removing $1, left from the earlier settings"
  docker rm -f "$1" >/dev/null || die "could not remove $1"
}

# The ids of every container of the import service's compose service: the
# replicas apps/import-replicas.yml runs, filone-apps-import-service-<n>, and
# the single process. By compose label, as stopped_services finds containers,
# since compose_apps needs an apps.env that may not be rendered. Fails when
# Docker does not answer.
import_service_containers() {
  docker ps -aq --filter label=com.docker.compose.project=filone-apps \
    --filter label=com.docker.compose.service=import-service
}

# Remove every container import_service_containers lists.
import_service_remove_replicas() {
  local ids id
  ids="$(import_service_containers)" || die "could not list the import service's containers"
  for id in $ids; do
    echo "  removing the import service's container $id, left from the earlier settings"
    docker rm -f "$id" >/dev/null || die "could not remove $id"
  done
}

# Those of the containers <id>... whose healthcheck reports unhealthy, one id a
# line. Fails, saying which, when Docker cannot inspect one.
unhealthy_containers() { # unhealthy_containers <id>...
  local id state
  for id in "$@"; do
    state="$(docker inspect --type container \
      -f '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}' "$id")" ||
      { echo "could not inspect container $id" >&2; return 1; }
    [[ "$state" != *" unhealthy" ]] || echo "$id"
  done
}

# Restart each of <service>'s unhealthy containers <id>... on its own, so one
# bad replica never takes the others down; the restarted process starts with a
# new lease holder. Docker's restart policy acts only on a process that exits,
# and an unhealthy one keeps running. deploy-import.sh calls it for a service
# whose definition did not change, and reconcile.sh on every pass for the
# import service's replicas. Fails, saying which, at the first container Docker
# cannot restart.
restart_unhealthy() { # restart_unhealthy <service> <id>...
  local service="$1" id
  shift
  for id in "$@"; do
    echo "  $service: container $id is unhealthy; restarting it alone"
    docker restart "$id" >/dev/null ||
      { echo "could not restart $service's container $id" >&2; return 1; }
  done
}

# The address deploy-import.sh gives the service on the filone network: the
# last usable one of the network's subnet, which Docker's allocator, counting
# up from the bottom, reaches last. Fails on anything but an IPv4 network with
# room for it.
import_service_address() { # import_service_address <subnet>
  python3 -c '
import ipaddress, sys
try:
    network = ipaddress.ip_network(sys.argv[1])
except ValueError:
    sys.exit("not a network: %s" % sys.argv[1])
if network.version != 4 or network.num_addresses < 4:
    sys.exit("not an IPv4 network with room for a container: %s" % network)
print(network.broadcast_address - 1)
' "$1"
}

# The line of libpq's password file that gives the ledger password for any
# host, port, database and user, with backslash and colon escaped as the
# format asks.
import_pgpass_line() { # import_pgpass_line <password>
  local password="${1//\\/\\\\}"
  printf '*:*:*:*:%s\n' "${password//:/\\:}"
}

# Write the import service's site secret file into the tmpfs, with the same
# 0400 and the same changed/unchanged answer as write_secret_file: 0 when the
# file changed, 1 when it already held the same text. The file holds what
# OpenBao holds, the secret as base64 of exactly 32 bytes, followed by a
# newline. The service strips the surrounding whitespace, decodes the rest as
# strict base64 and refuses any other length, so a value it would refuse stops
# the run here, with a message naming <label> and never the value, and the
# check is the service's own: Python's strict decoder on the stripped bytes. A
# hex secret is refused too, since its 64 characters are base64 of 48 bytes.
#
# The value goes to the checker on stdin, as piri_wallet_hex's key does, so it
# is never on a command line.
import_site_secret_file() { # import_site_secret_file <label> <destination> <base64>
  local label="$1" destination="$2" status=0 tmp
  tmp="$(mktemp "$FILONE_SECRETS_DIR/.write.XXXXXX")" || die "mktemp failed in $FILONE_SECRETS_DIR"
  printf '%s' "$3" | python3 -c '
import base64, binascii, sys

text = sys.stdin.buffer.read().strip()
try:
    secret = base64.b64decode(text, validate=True)
except (binascii.Error, ValueError):
    sys.exit(3)
if len(secret) != 32:
    sys.exit(4)
sys.stdout.buffer.write(text + b"\n")
' >"$tmp" 2>/dev/null || status=$?
  case "$status" in
    0) ;;
    3)
      rm -f "$tmp"
      die "OpenBao's $label is not base64. Store the site secret as base64 of exactly 32 bytes." ;;
    4)
      rm -f "$tmp"
      die "OpenBao's $label does not decode to exactly 32 bytes, which the import service
       refuses. Store the site secret as base64 of exactly 32 bytes; a hex secret decodes
       to 48." ;;
    *)
      rm -f "$tmp"
      die "could not decode OpenBao's $label" ;;
  esac
  chmod 0400 "$tmp" || die "could not chmod $tmp"

  if [ -f "$destination" ] && cmp -s "$tmp" "$destination"; then
    rm -f "$tmp"
    return 1
  fi

  mv "$tmp" "$destination" || die "could not write $destination"
  return 0
}

# Whether a recovery public key is one the import service can decode: hex, two
# digits a byte, as Python's bytes.fromhex reads it. An odd number of digits
# stops the service at start. The key's length is the service's to check.
import_recovery_key_is_hex() { # import_recovery_key_is_hex <key>
  [[ "$1" =~ ^([0-9a-fA-F]{2})+$ ]]
}

# The import service's replica count, from IMPORT_SERVICE_REPLICAS in
# node.env. Empty prints nothing: one process with today's fixed address and
# published port. A number from 2 to 16 prints itself: that many replicas
# behind import-lb, whose config has 16 server slots. Anything else fails.
import_service_replicas() { # import_service_replicas <value>
  [ -n "$1" ] || return 0
  [[ "$1" =~ ^[1-9][0-9]?$ ]] && [ "$1" -ge 2 ] && [ "$1" -le 16 ] || return 1
  echo "$1"
}

# What PgBouncer needs from the ledger's DSN, which OpenBao holds in libpq's
# keyword form, one NAME=value line each: LEDGER_HOST, LEDGER_PORT (5432 when
# unnamed), LEDGER_DBNAME, LEDGER_USER, LEDGER_CONNECT_TIMEOUT (10 when
# unnamed, as the ledger client's own default), LEDGER_APPLICATION_NAME, and
# LEDGER_CONNECT_QUERY, the database line's connect_query for an `options`
# value, or nothing. LEDGER_TCP_KEEPALIVE, LEDGER_TCP_KEEPIDLE,
# LEDGER_TCP_KEEPINTVL and LEDGER_TCP_KEEPCNT carry the DSN's keepalives*,
# since PgBouncer now owns the hop across the VPN, with libpq's defaults when
# unnamed (on, and the system's timings).
#
# Every keyword maps somewhere or stops the deploy, so no setting is silently
# lost: sslmode must be verify-full, which PgBouncer's server_tls_sslmode is,
# and sslrootcert is dropped for the RDS roots PgBouncer reads. A URI, several
# hosts, a backslash (libpq's escape) or an options value that is not a single
# -cname=value or --name=value fail, with a message on stderr naming the
# keyword and never the DSN. Quotes never reach here: deploy-import.sh refuses
# a DSN holding one.
ledger_dsn_fields() { # ledger_dsn_fields <dsn>
  python3 -c '
import re, sys

dsn = sys.argv[1]

def refuse(message):
    sys.exit("the ledger DSN " + message)

if "://" in dsn:
    refuse("is a URI; store it in keyword form, host=... dbname=... user=... sslmode=verify-full")
if "\\" in dsn:
    refuse("holds a backslash, which libpq reads as an escape; store it without one")

fields, rest = {}, dsn
while True:
    rest = rest.lstrip()
    if not rest:
        break
    match = re.match(r"([A-Za-z_]+)\s*=\s*(\S*)", rest)
    if not match:
        refuse("is not in keyword form")
    fields[match.group(1)] = match.group(2)
    rest = rest[match.end():]

known = {"host", "port", "dbname", "user", "sslmode", "sslrootcert", "connect_timeout",
         "application_name", "options", "keepalives", "keepalives_idle",
         "keepalives_interval", "keepalives_count"}
for name in fields:
    if name not in known:
        refuse("sets %s, which PgBouncer would not carry; take it out or map it in lib.sh" % name)

if fields.get("sslmode") != "verify-full":
    refuse("must set sslmode=verify-full, the mode PgBouncer checks the ledger with")
for name in ("host", "dbname", "user"):
    if not fields.get(name):
        refuse("names no %s" % name)
if "," in fields["host"]:
    refuse("names several hosts in host; PgBouncer takes one")

def number(name, default, low):
    value = fields.get(name, default)
    if not re.fullmatch(r"[0-9]+", value) or int(value) < low:
        refuse("sets %s to %r, not a whole number from %d" % (name, value, low))
    return value

port = number("port", "5432", 1)
if int(port) > 65535:
    refuse("sets port to %s, not a port" % port)

query = ""
if "options" in fields:
    match = re.fullmatch(r"(?:-c|--)([A-Za-z_][A-Za-z0-9_.-]*)=(.+)", fields["options"])
    if not match:
        refuse("sets options to something other than one -cname=value")
    name = match.group(1).replace("-", "_")
    value = match.group(2).replace("\x27", "\x27\x27")
    query = "SET %s = \x27%s\x27" % (name, value)
    query = "connect_query=\x27%s\x27" % query.replace("\x27", "\x27\x27")

for line in (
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
):
    print(line)
' "$1"
}

# Export ledger_dsn_fields's LEDGER_* fields of <dsn>, which the PgBouncer
# template reads, or stop naming <label>, the DSN's OpenBao field, after the
# reason ledger_dsn_fields gives.
import_ledger_fields_export() { # import_ledger_fields_export <label> <dsn>
  local fields line
  fields="$(ledger_dsn_fields "$2")" ||
    die "OpenBao's $1 cannot be carried to PgBouncer, as the line above says."
  while IFS= read -r line; do
    case "${line%%=*}" in
      LEDGER_*) export "${line%%=*}=${line#*=}" ;;
      *) die "ledger_dsn_fields printed '${line%%=*}', which is not a LEDGER_ field" ;;
    esac
  done <<<"$fields"
}

# Server connections each import service replica may hold, so none of its
# threads ever waits for one: up to 16 import threads (IST1_IMPORT_THREADS in the
# apps compose.yml), a serving lease keeper for each, the 10 threads of its
# request pool, its import lease heartbeat, and 2 spare. A heartbeat kept
# waiting would let running imports' leases lapse.
IMPORT_PGBOUNCER_POOL_PER_REPLICA=45

# Export PgBouncer's pool sizes for <replicas> replicas, which its template
# reads: IMPORT_PGBOUNCER_POOL server connections, and twice that in
# IMPORT_PGBOUNCER_CLIENTS.
import_pgbouncer_pool_export() { # import_pgbouncer_pool_export <replicas>
  export IMPORT_PGBOUNCER_POOL=$((IMPORT_PGBOUNCER_POOL_PER_REPLICA * $1))
  export IMPORT_PGBOUNCER_CLIENTS=$((2 * IMPORT_PGBOUNCER_POOL))
}

# The line of PgBouncer's auth file for <user> and <password>: both in double
# quotes, a double quote inside doubled, as the file's format asks.
import_pgbouncer_auth_line() { # import_pgbouncer_auth_line <user> <password>
  printf '"%s" "%s"\n' "${1//\"/\"\"}" "${2//\"/\"\"}"
}

# Whether the import service image at <reference> keeps its state in the
# ledger, so several replicas may run it: its label
# io.fil-one.import-service.stateless names schema version 5. An older image
# keeps imports in process memory and must never run as replicas. Read from
# the pulled image, with nothing run.
import_image_is_stateless() { # import_image_is_stateless <reference>
  [ "$(docker image inspect \
    -f '{{index .Config.Labels "io.fil-one.import-service.stateless"}}' "$1" 2>/dev/null)" = 5 ]
}

# Whether a ledger DSN carries a password, as a password keyword or parameter
# or as user:password@ in a URI. libpq would use it ahead of the password file.
ledger_dsn_has_password() { # ledger_dsn_has_password <dsn>
  case "$(tr '[:upper:]' '[:lower:]' <<<"$1")" in
    *password* | *://*:*@*) return 0 ;;
  esac
  return 1
}

# Create an app's Postgres database unless it exists: `ingot` for Ingot, and
# `piri_<n>` for `piri-<n>`, owned by the role postgres-init creates for that
# app. Done by the apps deploy rather than by postgres-init, so adding a Piri to
# compose.yml needs no platform change: a platform deploy stops every app.
#
# Needs POSTGRES_ADMIN_PASSWORD. It reaches psql through the environment, never
# as an argument.
ensure_app_database() {
  local database="${1//-/_}" owner=piri container
  # The name goes into SQL unquoted by psql, so only names of the apps.
  [[ "$database" =~ ^(ingot|piri(_[0-9]+)?)$ ]] || die "'$1' is not an app service name"
  [ "$database" != ingot ] || owner=ingot
  # By label rather than through compose_platform: after a reboot reconcile runs
  # the apps deploy alone, and the platform's env files on the tmpfs are gone.
  container="$(docker ps -q --filter label=com.docker.compose.project=filone-platform \
    --filter label=com.docker.compose.service=postgres)"
  [ -n "$container" ] || die "Postgres is not running; deploy the platform first"
  printf '%s\n' \
    "SELECT 'CREATE DATABASE \"$database\" OWNER \"$owner\"' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = '$database')" \
    '\gexec' |
    PGPASSWORD="$POSTGRES_ADMIN_PASSWORD" docker exec -i -e PGPASSWORD "$container" \
      psql -h 127.0.0.1 -U admin -d admin -v ON_ERROR_STOP=1 --quiet ||
    die "could not create the $database database"
}

# The URL a Piri service answers at and registers with sprue. A node that runs
# one Piri per storage volume names them piri-<n>.$PIRI_HOSTNAME_SUFFIX; a node
# with a single `piri` still has one PIRI_PUBLIC_URL.
piri_public_url() {
  local service="$1"
  if [ -n "${PIRI_HOSTNAME_SUFFIX:-}" ]; then
    printf 'https://%s.%s' "$service" "$PIRI_HOSTNAME_SUFFIX"
  else
    [ "$service" = piri ] ||
      die "nodes/$FILONE_NODE/node.env has no PIRI_HOSTNAME_SUFFIX to name $service by"
    [ -n "${PIRI_PUBLIC_URL:-}" ] || die "nodes/$FILONE_NODE/node.env has no PIRI_PUBLIC_URL"
    printf '%s' "$PIRI_PUBLIC_URL"
  fi
}

# The DID a Piri service is known by: the did:web of its public URL. Piri
# derives the same one from the URL it is started with, so this is what the
# registrar and sprue have to hold for it. The key in OpenBao is only what the
# DID's document publishes, and can be replaced without the DID changing.
#
# A did:web names a host, with the colon before a port percent-encoded, so the
# URL has to be an https URL with no path.
piri_did() {
  local service="$1" url host
  url="$(piri_public_url "$service")" || exit 1
  case "$url" in
  https://*) ;;
  *) die "$service has the public URL $url, which is not an https URL, so it names no did:web" ;;
  esac
  host="${url#https://}"
  host="${host%/}"
  case "$host" in
  '' | */* | *\?* | *#* | *@*)
    die "$service has the public URL $url, which is more than a host and a port, so it names no did:web"
    ;;
  esac
  host="$(printf '%s' "$host" | tr '[:upper:]' '[:lower:]')"
  case "$host" in
  *:443) host="${host%:443}" ;;
  *:*) host="${host%%:*}%3A${host#*:}" ;;
  esac
  printf 'did:web:%s' "$host"
}

# A Piri's failure domain path, which central's routing policy spreads each
# erasure coding stripe across: PIRI_<n>_FAILURE_DOMAIN in node.env for
# piri-<n>, as region,site,enclosure,disk, widest first. Prints nothing for a
# Piri whose node declares none.
piri_failure_domain() {
  local service="$1" name
  name="${service^^}"
  name="${name//-/_}_FAILURE_DOMAIN"
  [ -n "${!name:-}" ] || return 0
  [[ "${!name}" =~ ^[^,[:space:]]+(,[^,[:space:]]+){3}$ ]] ||
    die "$name in nodes/$FILONE_NODE/node.env is '${!name}', not region,site,enclosure,disk"
  printf '%s' "${!name}"
}

# The host directory a Piri service mounts at /data/piri, read from compose.yml
# because it differs per node: a directory on the machine's data disk on
# staging, one on the piri dataset on prod.
piri_data_dir() {
  local service="$1" definition dir
  definition="$(docker compose --project-directory "$FILONE_NODE_DIR/apps" -p filone-apps \
    config --no-interpolate --format json)" ||
    die "could not read nodes/$FILONE_NODE/apps/compose.yml"
  dir="$(python3 -c '
import json, sys
service = json.load(sys.stdin)["services"][sys.argv[1]]
for volume in service.get("volumes") or []:
    if isinstance(volume, dict) and volume.get("target") == "/data/piri":
        print(volume["source"])
' "$service" <<<"$definition")" || die "could not read $service's volumes from compose.yml"
  dir="$(expand_bind_sources apps <<<"$dir")" ||
    die "could not expand $service's data directory from compose.yml"
  [ -n "$dir" ] || die "$service in nodes/$FILONE_NODE/apps/compose.yml mounts nothing at /data/piri"
  printf '%s' "$dir"
}

# Allow the next `piri init` of each named Piri that has no config naming a
# proof set to create one, by writing allow-new-proof-set into its data
# directory. Every other start runs init with --require-existing-proof-set, so
# this marker is the only way a Piri creates a proof set, and provision-apps.sh
# the only caller. The entrypoint deletes the marker once a config names a proof
# set, and deletes and ignores one it finds next to such a config.
#
# A Piri that already has a config gets no marker: the test is the per-Piri form
# of provision-apps.sh's piri_needs_init. One whose data directory does not
# exist gets none either; deploy-apps.sh leaves an unmounted Piri stopped.
#
# Owned by root, mode 0644: the containers run as 0:0 (compose.yml's
# x-piri-base), so the entrypoint can delete it from the 0755 root-owned data
# directory.
write_new_proof_set_markers() {
  local service dir config
  for service in "$@"; do
    dir="$(piri_data_dir "$service")"
    config="$dir/piri-config.toml"
    if [ -f "$config" ] && grep -q proof_set "$config" 2>/dev/null; then
      continue
    fi
    if [ ! -d "$dir" ]; then
      echo "  $service: $dir does not exist, so no permission to create a proof set" >&2
      continue
    fi
    install -m 0644 /dev/null "$dir/allow-new-proof-set" ||
      die "could not write $dir/allow-new-proof-set"
    echo "  $service: allowed to create a proof set on its first init"
  done
}

# The Piri containers on this box, in index order. Read from Docker rather than
# from compose, for the reason given at container_exists below.
piri_containers() {
  local names
  names="$(docker ps -a --format '{{.Names}}')" || die "could not list containers"
  grep -E '^filone-piri(-[0-9]+)?$' <<<"$names" | sort -V || true
}

# --- Piri and Ingot ----------------------------------------------------------

# The containers a platform deploy has to take down before it touches anything
# underneath them, and bring back once it is done: Ingot and every Piri.
#
# By container name rather than through compose_apps, because the apps project
# takes an --env-file that does not exist until provision-apps.sh has run and
# compose refuses to start without it. A node that has never deployed apps still
# has to be able to deploy the platform.
#
# Returns 0 when the container exists, 1 when Docker says there is no such
# container, and 2 when Docker did not answer, so a caller that has to act on a
# container can tell a missing one from a daemon it could not reach. Typed, so
# an image or network of the same name does not count.
container_exists() {
  local err
  err="$(docker inspect --type container "$1" 2>&1 >/dev/null)" && return 0
  case "$err" in *"No such container"*) return 1 ;; esac
  return 2
}

container_running() {
  [ "$(docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null || echo false)" = true ]
}

# Ingot first: it writes through to Piri, so it should not outlive it. Returns
# non-zero when there was nothing to stop, so a caller can tell a node whose apps
# it took down from one that has never deployed them. Records what it stopped in
# FILONE_STOPPED_APPS, for start_apps.
FILONE_STOPPED_APPS=""
stop_apps() {
  local container stopped=1 piris
  piris="$(piri_containers)"
  # shellcheck disable=SC2086 # one container name per word
  for container in filone-ingot $piris; do
    if container_running "$container"; then
      echo "  stopping $container"
      docker stop "$container" >/dev/null || die "could not stop $container"
      FILONE_STOPPED_APPS+=" $container"
      stopped=0
    fi
  done
  return "$stopped"
}

# Piri first, the same order in reverse: Ingot started against a Piri that is
# still coming up produces a burst of failures for no reason. Only what
# stop_apps stopped: a Piri that was already down, such as one whose volume is
# not mounted, stays down, and is deploy-apps.sh's to report.
start_apps() {
  local container
  for container in ${FILONE_STOPPED_APPS/filone-ingot/} filone-ingot; do
    [[ " $FILONE_STOPPED_APPS " == *" $container "* ]] || continue
    echo "  starting $container"
    docker start "$container" >/dev/null || die "could not start $container"
  done
}

# --- Staging's move to PostgreSQL 18 ---------------------------------------

# Temporary. Remove this, its call in deploy-platform.sh and its tests when the
# Alpine cluster is deleted, as the runbook's last step of the move says;
# docs/decisions/2026-12-staging-postgres-18.md says why it is here.
#
# staging/eu-central-3's compose.yml binds Postgres to a new directory, where
# the image initialises an empty cluster. A platform deploy that started it
# under Piris and Ingot that still hold their data directories would bring them
# back on that empty cluster with their old state: each Piri with a config
# naming a proof set its database has no record of, Ingot with a catalog log its
# database knows nothing of. So until the new cluster exists, a platform deploy
# on staging is refused, before it stops or starts anything, while any app data
# directory holds data. reset-apps.sh empties them. The old cluster keeps
# running until then.
#
# It returns at once on every other node, and on staging once the new cluster
# exists and the Postgres container does not bind the Alpine cluster's
# directory. A new cluster left behind by a rollback does not count while the
# Alpine container is there; with no Postgres container at all it would, which
# is why the runbook's rollback deletes it.
# Neither path is taken from the environment, which could switch the check off;
# a test sets them after sourcing this file.
FILONE_POSTGRES_18_DIR=/var/lib/fil-one/postgresql
FILONE_POSTGRES_ALPINE_DIR=/var/lib/fil-one/postgres
require_reset_for_postgres_18() {
  [ "$FILONE_NODE" = staging/eu-central-3 ] || return 0
  # A machine of the node that runs no Postgres starts no cluster, and holds no
  # app data directories for the check to read.
  platform_includes_postgres || return 0
  if [ -s "$FILONE_POSTGRES_18_DIR/18/docker/PG_VERSION" ]; then
    local exists=0 mounts
    container_exists filone-platform-postgres-1 || exists=$?
    case "$exists" in
      0)
        mounts="$(docker inspect -f '{{range .Mounts}}{{println .Source}}{{end}}' \
          filone-platform-postgres-1)" || die "could not inspect filone-platform-postgres-1"
        grep -qxF "$FILONE_POSTGRES_ALPINE_DIR" <<<"$mounts" || return 0
        ;;
      1) return 0 ;;
      *) die "could not ask Docker whether filone-platform-postgres-1 exists" ;;
    esac
  fi

  # Every Piri's directory at /data/piri, and Ingot's at /data, from the
  # checkout's compose.yml, the same directories reset-apps.sh empties.
  local definition dirs dir leftover held=""
  definition="$(docker compose --project-directory "$FILONE_NODE_DIR/apps" -p filone-apps \
    config --no-interpolate --format json)" ||
    die "could not read nodes/$FILONE_NODE/apps/compose.yml"
  dirs="$(python3 -c '
import json, re, sys
for name, service in sorted(json.load(sys.stdin)["services"].items()):
    if re.fullmatch(r"piri(-[0-9]+)?", name):
        target = "/data/piri"
    elif name == "ingot":
        target = "/data"
    else:
        continue
    for volume in service.get("volumes") or []:
        if isinstance(volume, dict) and volume.get("target") == target:
            print(volume["source"])
' <<<"$definition")" || die "could not read the apps' data directories from compose.yml"
  dirs="$(expand_bind_sources apps <<<"$dirs")" ||
    die "could not expand the apps' data directories from compose.yml"
  [ -n "$dirs" ] || die "nodes/$FILONE_NODE/apps/compose.yml names no app data directory"

  # A missing directory counts as holding data: it may be a volume that is not
  # mounted, and reset-apps.sh empties directories but never removes them.
  while read -r dir; do
    if [ ! -d "$dir" ]; then
      held+=$'\n'"         $dir (missing)"
      continue
    fi
    leftover="$(find "$dir" -mindepth 1 -maxdepth 1 ! -name lost+found -print -quit)" ||
      die "could not look in $dir"
    [ -z "$leftover" ] || held+=$'\n'"         $dir"
  done <<<"$dirs"
  [ -z "$held" ] || die "Postgres moves to the PostgreSQL 18 cluster in $FILONE_POSTGRES_18_DIR, which holds
       none of the apps' data, and these app data directories still hold data or are missing:$held
       Nothing was changed, and the old cluster keeps running. Reset the apps
       first: docs/RUNBOOK.md, \"Move staging's Postgres to PostgreSQL 18\"."
}

# --- Health ----------------------------------------------------------------

# Wait until every container in a compose project is ready, or fail. Given
# service names, wait for those alone: a rolling restart waits for the service
# it just recreated, so one already unhealthy further down the line does not
# stop the rollout before it reaches it.
#
# Ported from smelt's staging deploy, including the two races it encodes. A
# crash-looping container oscillates faster than this polls, so a single
# `compose ps` snapshot can catch it mid-restart and read it as running:
# RestartCount from `docker inspect` is the non-racy signal, read together with
# StartedAt so an old restart is not mistaken for a crash loop now. And a
# service that comes up clean and dies two seconds later would pass a single
# poll, so the whole project has to read ready twice in a row, at least one
# sleep apart.
#
# Usage: wait_healthy <compose function name> [timeout seconds] [service...]
wait_healthy() {
  local compose_fn="$1" timeout="${2:-300}" deadline ready_streak=0
  shift "$(( $# < 2 ? $# : 2 ))"
  deadline=$(( $(date +%s) + timeout ))

  echo "==> waiting for health (timeout ${timeout}s)"
  while :; do
    local bad=0 pending=0 name status health restarts exitcode started_at started_epoch
    local ids inspected

    # Read both commands into variables before the loop. Feeding the loop from
    # a process substitution throws their exit status away, so a docker daemon
    # that went down after `up` would yield no rows, leave bad and pending at
    # zero, and be read as every service healthy.
    ids="$("$compose_fn" ps -aq "$@")" || die "could not list the project's containers"
    [ -n "$ids" ] || die "the project has no containers${*:+ for $*}"
    # shellcheck disable=SC2086
    inspected="$(docker inspect \
      -f '{{.Name}}|{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}|{{.RestartCount}}|{{.State.ExitCode}}|{{.State.StartedAt}}' \
      $ids)" || die "could not inspect the project's containers"

    # The unquoted command substitution feeding `docker inspect` below is
    # deliberate: the id list has to split into one argument per container.
    # shellcheck disable=SC2046
    while IFS='|' read -r name status health restarts exitcode started_at; do
      name="${name#/}"
      started_epoch="$(date -d "$started_at" +%s 2>/dev/null || echo 0)"
      case "$status" in
        running)
          # RestartCount is cumulative over a container's whole life, so one old
          # restart would otherwise fail every deploy from here on. Only a
          # restart since this run began says anything about what this run did.
          if [ "$restarts" -gt 0 ] && [ "$started_epoch" -ge "$FILONE_DEPLOY_START" ]; then
            echo "  crash-looping (restarts=$restarts): $name"; bad=$((bad + 1))
          else
            case "$health" in
              starting) pending=$((pending + 1)) ;;
              unhealthy) echo "  unhealthy: $name"; bad=$((bad + 1)) ;;
            esac
          fi
          ;;
        restarting)
          echo "  restarting (restarts=$restarts): $name"; bad=$((bad + 1)) ;;
        exited)
          # One-shot containers are fine once they exit 0.
          [ "$exitcode" = "0" ] || { echo "  exited ($exitcode): $name"; bad=$((bad + 1)); } ;;
        dead)
          echo "  dead: $name"; bad=$((bad + 1)) ;;
        *)
          pending=$((pending + 1)) ;;
      esac
    done <<<"$inspected"

    if [ "$bad" -gt 0 ]; then
      "$compose_fn" ps -a "$@"
      die "$bad service(s) crash-looping, dead or unhealthy"
    fi

    if [ "$pending" -eq 0 ]; then
      ready_streak=$((ready_streak + 1))
      [ "$ready_streak" -ge 2 ] && { echo "  all services healthy"; return 0; }
    else
      ready_streak=0
    fi

    if [ "$(date +%s)" -ge "$deadline" ]; then
      "$compose_fn" ps -a "$@"
      die "timed out waiting for health"
    fi
    sleep 5
  done
}

# --- Backups ---------------------------------------------------------------

FILONE_BACKUP_PATH=backup-target
FILONE_SNAPSHOT_SERVICE=filone-openbao-snapshot.service
FILONE_SNAPSHOT_TIMER=filone-openbao-snapshot.timer

# Read the backup target and the key that writes to it from
# filone/backup-target, where provision-backups.sh stored all five, into
# backup_bucket, backup_key_prefix, backup_aws_region, backup_access_key_id and
# backup_secret_access_key. Callers keep the secret in that variable and unset
# it once the upload is done.
load_backup_target() {
  bao_has "$FILONE_BACKUP_PATH" access_key_id ||
    die "OpenBao has no backup key at $FILONE_BAO_MOUNT/$FILONE_BACKUP_PATH; run
       scripts/host/provision-backups.sh"
  bao_has "$FILONE_BACKUP_PATH" bucket ||
    die "$FILONE_BAO_MOUNT/$FILONE_BACKUP_PATH holds the key pair but not the target it
       writes to, so it was stored before provision-backups.sh kept the target
       with it. Ask central to re-mint with MINT_ARGS=--reissue-backup-key, then
       run scripts/host/provision-backups.sh --replace."

  backup_bucket="$(bao_get "$FILONE_BACKUP_PATH" bucket)"
  backup_key_prefix="$(bao_get "$FILONE_BACKUP_PATH" key_prefix)"
  backup_aws_region="$(bao_get "$FILONE_BACKUP_PATH" aws_region)"
  backup_access_key_id="$(bao_get "$FILONE_BACKUP_PATH" access_key_id)"
  backup_secret_access_key="$(bao_get "$FILONE_BACKUP_PATH" secret_access_key)"

  [ "$backup_key_prefix" = "$REGION_LABEL/" ] ||
    die "the stored backup key writes under $backup_key_prefix, but this node is $REGION_LABEL
       and central's writer for it can write only under $REGION_LABEL/"
  # The key pair goes into a curl config line between double quotes, where a
  # quote or a backslash would change what curl reads. AWS keys contain neither.
  [[ "$backup_access_key_id" =~ ^[A-Z0-9]+$ ]] ||
    die "the stored access key ID is not in the form AWS issues"
  [[ "$backup_secret_access_key" =~ ^[A-Za-z0-9/+=]+$ ]] ||
    die "the stored secret access key is not in the form AWS issues"
}

# PUT one local file to s3://<backup_bucket>/<object_key> with the key
# load_backup_target read. Returns 0 on a 200. On any other answer it returns 1
# with the HTTP status in S3_PUT_STATUS and S3's error code and message in
# S3_PUT_ERROR, so each caller can say what the failure means for it. A request
# that never got an answer dies here: the backup jobs and the check share the
# route, and the fix is the same for all of them.
s3_put_file() {
  local file="$1" object_key="$2" content_type="$3"
  local url sha256 md5 curl_status=0 response
  url="https://$backup_bucket.s3.$backup_aws_region.amazonaws.com/$object_key"

  # S3 signs over the payload's SHA-256, and Object Lock refuses a put that
  # carries no Content-MD5 or other checksum. Hashed from the path, so a large
  # snapshot is read in chunks rather than held in memory.
  {
    read -r sha256
    read -r md5
  } < <(python3 - "$file" <<'PY'
import base64, hashlib, sys

sha, md = hashlib.sha256(), hashlib.md5()
with open(sys.argv[1], "rb") as f:
    for chunk in iter(lambda: f.read(1 << 20), b""):
        sha.update(chunk)
        md.update(chunk)
print(sha.hexdigest())
print(base64.b64encode(md.digest()).decode())
PY
  )
  [ -n "${sha256:-}" ] && [ -n "${md5:-}" ] || die "could not hash $file"

  # The key pair goes in on stdin as a curl config line. As a --user argument it
  # would sit in curl's argv, where anything on the host that can read /proc can
  # take it. printf is a shell builtin and never gets an argv of its own.
  response="$(printf 'user = "%s:%s"\n' "$backup_access_key_id" "$backup_secret_access_key" |
    curl -sS --max-time 300 --config - \
      --aws-sigv4 "aws:amz:$backup_aws_region:s3" \
      --upload-file "$file" \
      --header "Content-Type: $content_type" \
      --header "Content-MD5: $md5" \
      --header "x-amz-content-sha256: $sha256" \
      --write-out '\n%{http_code}' \
      "$url")" || curl_status=$?

  [ "$curl_status" -eq 0 ] ||
    die "could not reach $url (curl $curl_status). The backup jobs upload over the
       same route, so fix this node's HTTPS egress to S3 in $backup_aws_region."

  S3_PUT_STATUS="$(printf '%s' "$response" | tail -1)"
  # SC2034: read by the callers in check-backup-target.sh and snapshot-openbao.sh.
  # shellcheck disable=SC2034
  # Joined onto one line first: S3 puts Code and Message on one line, but an
  # S3-compatible target or a proxy may indent its XML across several.
  S3_PUT_ERROR="$(printf '%s' "$response" | sed '$d' | tr -d '\n' |
    sed -n 's|.*<Code>\(.*\)</Code>.*<Message>\(.*\)</Message>.*|\1: \2|p')"
  [ "$S3_PUT_STATUS" = 200 ]
}

# --- Metrics ---------------------------------------------------------------

# Stamp a successful deploy for Alloy's textfile collector to scrape. The metric
# a deadman alert watches: a node that stops deploying, stops reconciling or
# stops running at all goes stale here, which no per-deploy alert can see.
#
# Each project keeps a timestamp next door and the whole .prom file is rewritten
# from all of them. One family per file: the textfile collector concatenates
# what it finds, and the same metric name declared in two files is a parse error
# that takes every metric on the node down with it.
stamp_deploy_success() {
  local project="$1" tmp stamp
  mkdir -p "$FILONE_METRICS_DIR" "$FILONE_STATE_DIR/deploys" "$FILONE_REVISIONS_DIR"
  date +%s >"$FILONE_STATE_DIR/deploys/$project"

  # Which revision this project was deployed from. reconcile.sh diffs the new
  # checkout against it, so a deploy that failed is retried on the next pass:
  # the checkout HEAD has already moved to the failed commit by then, and
  # diffing against that would report nothing left to do.
  git -C "$FILONE_CHECKOUT" rev-parse HEAD >"$FILONE_REVISIONS_DIR/$project"

  tmp="$(mktemp "$FILONE_METRICS_DIR/.deploy.XXXXXX")"
  {
    echo "# HELP deploy_last_success_timestamp Unix time of the last successful deploy."
    echo "# TYPE deploy_last_success_timestamp gauge"
    for stamp in "$FILONE_STATE_DIR"/deploys/*; do
      [ -f "$stamp" ] || continue
      echo "deploy_last_success_timestamp{project=\"$(basename "$stamp")\"} $(cat "$stamp")"
    done
  } >"$tmp"
  chmod 0644 "$tmp"
  mv "$tmp" "$FILONE_METRICS_DIR/deploy.prom"

  publish_node_status
}

# How long each Docker call that reads Postgres waits, in seconds:
# stamp_postgres_wal's, and lib/walg.sh's through postgres_docker. Past psql's
# own ten, so psql's timeout ends a slow query first and the kill is left for a
# Docker daemon that has stopped answering. A test shortens it.
FILONE_POSTGRES_WAL_DOCKER_WAIT="${FILONE_POSTGRES_WAL_DOCKER_WAIT:-20}"

# Report the node's Postgres WAL position and the size of its databases to
# Alloy's textfile collector, in postgres.prom. They measure what archiving the
# WAL would cost before it is turned on:
#
#   postgres_wal_position_bytes    where Postgres is writing WAL, in bytes from
#                                  0/0. It only moves forward, so its rate() is
#                                  the WAL the node writes per second, and no
#                                  statistics reset touches it. On a standby,
#                                  the position it has replayed, so the
#                                  primary's value less the standby's is how
#                                  far the standby is behind.
#   postgres_databases_size_bytes  pg_database_size summed over every
#                                  database: about what a base backup copies,
#                                  less the WAL it carries.
#
# reconcile.sh calls it on every pass. It only reads, and it never fails or
# holds up the pass: psql gets ten seconds, its query eight, so a wedged
# Postgres is not left a backend per pass, and each Docker call gets
# FILONE_POSTGRES_WAL_DOCKER_WAIT, so a Docker daemon that has stopped
# answering does not hold the pass up ahead of its checkout update. Every
# failure is a warning.
# When Postgres is not running or gives no answer, it removes postgres.prom, so
# the series stop rather than stay at a value that no longer moves.
#
# Over the container's own socket, as admin, as reset-apps.sh queries it: the
# image trusts local connections, so no password is involved. The container is
# found by its Compose labels, as ensure_app_database finds it.
stamp_postgres_wal() {
  local container values tmp status=0 nl=$'\n' deadline="$FILONE_POSTGRES_WAL_DOCKER_WAIT"
  # A machine without Postgres has nothing to report, and no postgres.prom
  # left from one: the series stop rather than warn on every pass.
  if ! platform_includes_postgres; then
    rm -f "$FILONE_METRICS_DIR/postgres.prom"
    return 0
  fi
  # Killed, so a client that is stuck cannot outlive its deadline. GNU's timeout
  # then exits 137, but not every timeout does: CI's runner gives 124. Only the
  # client dies; inside the container, psql's timeout still ends the query.
  container="$(timeout -s KILL "$deadline" docker ps -q \
    --filter label=com.docker.compose.project=filone-platform \
    --filter label=com.docker.compose.service=postgres)" || status=$?
  if [ "$status" -eq 124 ] || [ "$status" -eq 137 ]; then
    postgres_wal_unreported "Docker did not list the Postgres container within ${deadline}s"
    return 0
  elif [ "$status" -ne 0 ]; then
    postgres_wal_unreported "Docker did not list the Postgres container"
    return 0
  fi
  container="${container%%"$nl"*}"
  if [ -z "$container" ]; then
    postgres_wal_unreported "Postgres is not running"
    return 0
  fi

  # One row, the two numbers separated by a space. Anything else, an error
  # included, is no answer.
  values="$(timeout -s KILL "$deadline" docker exec -e PGOPTIONS='-c statement_timeout=8s' \
    "$container" timeout 10 psql -X -U admin -d admin -v ON_ERROR_STOP=1 -At -F ' ' -c \
    "SELECT pg_wal_lsn_diff(CASE WHEN pg_is_in_recovery() THEN pg_last_wal_replay_lsn()
                                 ELSE pg_current_wal_lsn() END, '0/0'),
            (SELECT sum(pg_database_size(oid)) FROM pg_database)" 2>&1)" || status=$?
  # Either timeout stops its command silently: psql's with 124 from GNU's
  # (Debian) or 143 from BusyBox's (Alpine), the host's with 137 or 124. The
  # status cannot tell them apart, so the warning names both limits.
  case "$status" in
    124 | 137 | 143) values="no answer in time (psql has 10s, Docker ${deadline}s)" ;;
  esac
  if [ "$status" -ne 0 ] || [[ ! "$values" =~ ^[0-9]+\ [0-9]+$ ]]; then
    postgres_wal_unreported "Postgres gave no WAL position (status $status): $(printf '%s' "$values" | tr '\n' ' ')"
    return 0
  fi

  # Written aside and moved, as deploy.prom is, so a scrape never reads half a
  # file. Both families are declared here and in no other file.
  if ! tmp="$(mktemp "$FILONE_METRICS_DIR/.postgres.XXXXXX")"; then
    postgres_wal_unreported "could not create a file in $FILONE_METRICS_DIR"
    return 0
  fi
  if ! printf '%s\n' \
    "# HELP postgres_wal_position_bytes Where Postgres is writing WAL, or on a standby has replayed it, in bytes from 0/0. Its rate is the WAL written per second." \
    "# TYPE postgres_wal_position_bytes counter" \
    "postgres_wal_position_bytes ${values% *}" \
    "# HELP postgres_databases_size_bytes The size of every database in Postgres, summed." \
    "# TYPE postgres_databases_size_bytes gauge" \
    "postgres_databases_size_bytes ${values#* }" >"$tmp" ||
    ! chmod 0644 "$tmp" || ! mv "$tmp" "$FILONE_METRICS_DIR/postgres.prom"; then
    rm -f "$tmp" || true
    postgres_wal_unreported "could not write $FILONE_METRICS_DIR/postgres.prom"
  fi
}

# Warn that this pass reports no WAL position, and remove the last report.
postgres_wal_unreported() {
  echo "WARNING: $1; Postgres's WAL position goes unreported this pass" >&2
  rm -f "$FILONE_METRICS_DIR/postgres.prom" ||
    echo "WARNING: could not remove $FILONE_METRICS_DIR/postgres.prom, which keeps its last values" >&2
}

# --- The status document ---------------------------------------------------

# Write what this node is running to a file Caddy serves at
# https://<every piri hostname>/.well-known/filone-node-status.json.
#
# Nothing else on the node says which commit it reached, so nothing could tell a
# merged image bump from a broken one: the merge happens up to an hour before
# the node applies it. scripts/ci/smoke-test.sh reads both halves from here, and
# they answer different questions.
#
# `reconcile` is the commit the node has reached. Every pass stamps it, whether
# or not it deployed anything, so a merge that touches only CI or docs advances
# it too. That is the entry to wait on after a merge.
#
# `platform` and `apps` are the revision each project was last deployed from,
# which only moves when that project actually deploys. That is the entry the pin
# comparison has to be made against.
#
# The running digests are read off the containers rather than out of
# versions.env, which is the point. A pin the node never applied shows up as a
# mismatch instead of as agreement with itself.
#
# `machine` is the letter of the machine that wrote the document. Where a
# node's entry point can route to either of two machines, it is how
# route-to.sh tells which one answered.
#
# Public and unauthenticated, and it carries nothing else: a commit SHA from a
# public repository and digests of public images.
publish_node_status() {
  local tmp revision_file project revision stamped_at service image_id repo_digest piris
  local projects='{}' images='{}'

  # Everything stamp_deploy_success has recorded, rather than a list here that
  # would go stale the next time a project or a pass is added.
  for revision_file in "$FILONE_REVISIONS_DIR"/*; do
    [ -f "$revision_file" ] || continue
    project="$(basename "$revision_file")"
    # The compatibility server stays off this public document: its images are
    # private, and nothing outside the node needs to know it runs here.
    [ "$project" = compat ] && continue
    revision="$(cat "$revision_file")"
    [ -n "$revision" ] || continue
    stamped_at=''
    [ -f "$FILONE_STATE_DIR/deploys/$project" ] && stamped_at="$(cat "$FILONE_STATE_DIR/deploys/$project")"
    projects="$(jq -c \
      --arg project "$project" --arg revision "$revision" --arg stamped_at "$stamped_at" \
      '.[$project] = {revision: $revision,
                      stamped_at: ($stamped_at | if . == "" then null else tonumber end)}' \
      <<<"$projects")"
  done

  # Absent rather than fatal when a container is not there. A platform deploy
  # stamps too, and platform is provisioned before apps exist. Each Piri is
  # listed under its own service name, so a Piri left on an old image shows up
  # as one mismatch rather than hiding behind the others.
  piris="$(piri_containers)"
  # shellcheck disable=SC2086 # one container name per word
  for service in ${piris//filone-/} ingot; do
    # Two hops: the container carries an image ID, the image carries the
    # repository digest. Empty when the image was never pulled from a registry.
    image_id="$(docker container inspect --format '{{.Image}}' "filone-$service" 2>/dev/null || true)"
    repo_digest=''
    if [ -n "$image_id" ]; then
      repo_digest="$(docker image inspect \
        --format '{{if .RepoDigests}}{{index .RepoDigests 0}}{{end}}' "$image_id" 2>/dev/null || true)"
    fi
    images="$(jq -c --arg service "$service" --arg digest "$repo_digest" \
      '.[$service] = (if $digest == "" then null else $digest end)' <<<"$images")"
  done

  # Written aside and moved, as deploy.prom is: Caddy serves this file to the
  # public and must never see a half-written one.
  tmp="$(mktemp "$FILONE_STATE_DIR/.node-status.XXXXXX")"
  jq -n \
    --arg node "$FILONE_NODE" \
    --arg stage "$STAGE" \
    --arg machine "${FILONE_MACHINE:-}" \
    --arg published_at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    --argjson projects "$projects" \
    --argjson images "$images" \
    '{node: $node, stage: $stage, machine: $machine, published_at: $published_at,
      projects: $projects, images: $images}' >"$tmp"
  chmod 0644 "$tmp"
  mv "$tmp" "$FILONE_STATE_DIR/filone-node-status.json"
}
