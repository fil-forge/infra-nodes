#!/usr/bin/env bash
# Bring the IST-1 compatibility server to what the checkout says, on a node
# whose checkout has a compat project. It touches the compat project's
# containers only: never a Piri, Ingot, the import service or the platform.
#
# reconcile.sh runs it when the compat project or node.env changed, while its
# retry marker is present, when one of its containers should be running and is
# not, and when the project is switched off but still has containers. A failure
# logs a warning, exits non-zero and leaves the marker, and the next pass runs
# it again. Piri and Ingot are not affected either way.
#
# With COMPAT_ENABLED anything but true in node.env, it drains and removes the
# project's containers, forgets its deploy, and exits 0. With a setting
# compat_placeholders checks still unset, it says which, does the same, and
# exits 0: there is nothing to retry until a commit fills them.
#
# Otherwise, in order: its secrets from OpenBao into the secrets tmpfs; its
# images, the private ones pulled with a registry login that lives only in the
# secrets tmpfs for the length of the pull; then each PgBouncer, the server and
# the two routers, each recreated only when something it reads changed. The
# routers run only once their image and public addresses are set; until then
# the server runs without them and any router left is removed. A running server is
# drained before it is recreated: the drain stops the daemons and waits for
# every queued commit, so no commit worker is killed mid-write. A drain that
# fails has already stopped the daemons, so the server is restarted to serve
# again, and the deploy stops; the next pass drains it again.
#
# It runs under reconcile's deploy lock, so a server recreate, its drain, stop
# and health wait, can keep every other deploy on the node waiting for about
# 45 minutes; the runbook says so.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

filone_init
take_deploy_lock

SERVER=compat-server
SERVER_CONTAINER=filone-compat-server
ACCOUNTS_PGBOUNCER=compat-pgbouncer
LEDGER_PGBOUNCER=compat-ledger-pgbouncer
# PgBouncer's image user and group, which compose.yml runs both as.
PGBOUNCER_UID=998
PGBOUNCER_GID=996
# The shards' user in the server image, which reads its files on the tmpfs.
SERVER_UID=10001
# The routers' user in their image, which reads the certificate, its key and
# the database password.
ROUTER_UID=10001
# The account database's read-only role the routers look shards up as, the
# user in their ROUTER_DB (compat/compose.yml).
ROUTER_DB_ROLE=ist1_router_reader
COMPAT_SECRETS="$FILONE_SECRETS_DIR/compat"
SERVER_SECRETS="$COMPAT_SECRETS/server"
ACCOUNTS_PGBOUNCER_SECRETS="$COMPAT_SECRETS/pgbouncer"
LEDGER_PGBOUNCER_SECRETS="$COMPAT_SECRETS/ledger-pgbouncer"
ROUTER_SECRETS="$COMPAT_SECRETS/router"
# The OpenBao paths, under the node's mount. The site secret and the bucket list
# are the import service's: one appliance is one site.
BAO_PATH=compat
IMPORT_BAO_PATH=import-service
# Longer than the image's COMPAT_STOP_GRACE_SECONDS default, 900, which the
# shards wait for running commits on a stop. compose.yml's stop_grace_period
# matches.
STOP_SECONDS=960
# The server's health check allows ten minutes to start 32 shards.
SERVER_HEALTH_SECONDS=900
# A router answers its health check within seconds; its start period is 30.
ROUTER_HEALTH_SECONDS=120

# reconcile.sh reads this as a reason to run this script on its next pass.
compat_retry="$FILONE_STATE_DIR/compat-retry"

# Drain the running server: stop its daemons and wait for every queued commit.
# Fails, naming the reason, when the drain does; the image's README lists its
# exit statuses.
drain_server() {
  echo "  draining $SERVER_CONTAINER: no new sessions, every queued commit finished"
  docker exec "$SERVER_CONTAINER" /opt/py3/bin/python3 /opt/fork-server/shards.py drain
}

# After a failed drain the daemons stay down until the container restarts, so
# the server serves nobody. Restart it: the stop finishes the running commits
# and keeps the queue for the next start, as the image's README says.
restart_after_failed_drain() {
  echo "  restarting $SERVER_CONTAINER, whose daemons the failed drain stopped" >&2
  docker restart -t "$STOP_SECONDS" "$SERVER_CONTAINER" >/dev/null ||
    echo "  could not restart $SERVER_CONTAINER; it serves nobody until it restarts" >&2
}

# Drain the server if it runs, then stop and remove every container of the
# project, its network and its secrets, and forget its deploy so the deadman
# metric does not watch a project that is meant to be off. By label, so it
# works when the project's files are gone from the checkout.
teardown() {
  local ids
  ids="$(compat_containers)" || die "could not list the compat project's containers"
  if [ -n "$ids" ]; then
    if container_running "$SERVER_CONTAINER"; then
      if ! drain_server; then
        restart_after_failed_drain
        die "the drain failed, so $SERVER_CONTAINER is restarted and left running. Its output above says why."
      fi
      docker stop -t "$STOP_SECONDS" "$SERVER_CONTAINER" >/dev/null ||
        die "could not stop $SERVER_CONTAINER"
    fi
    echo "  removing the compat project's containers"
    # shellcheck disable=SC2086 # one id per word
    docker rm -f $ids >/dev/null || die "could not remove the compat project's containers"
  fi
  if docker network inspect filone-compat >/dev/null 2>&1; then
    docker network rm filone-compat >/dev/null || die "could not remove the filone-compat network"
  fi
  rm -rf "$COMPAT_SECRETS" "$FILONE_SECRETS_DIR/compat.env"
  rm -f "$FILONE_STATE_DIR"/compat-*.sha256 "$FILONE_STATE_DIR/deploys/compat" \
    "$FILONE_REVISIONS_DIR/compat" "$compat_retry"
}

# Every failure, a teardown's included, ends with a WARNING line, which
# docs/observability.md queries the reconcile journal for. failure_warning says
# what was left undone.
failure_warning="could not be switched off and may still be running"
docker_config=""
finish() {
  local status="$1"
  [ -z "$docker_config" ] || rm -rf "$docker_config"
  [ "$status" -eq 0 ] && return 0
  echo "WARNING: the compatibility server $failure_warning." >&2
  echo "         Piri and Ingot are not affected; the next reconcile pass retries it." >&2
}
trap 'finish $?' EXIT

if ! compat_defined; then
  teardown
  exit 0
fi

echo "=== deploy the compatibility server ($FILONE_NODE) ==="

if ! compat_enabled; then
  echo "  COMPAT_ENABLED is not true in nodes/$FILONE_NODE/node.env, so the project is off"
  teardown
  exit 0
fi

unset_settings="$(compat_placeholders)"
if [ -n "$unset_settings" ]; then
  echo "  not configured, so not started. Still a placeholder:"
  while read -r name; do echo "    $name"; done <<<"$unset_settings"
  echo "  docs/runbook/set-up-compat-server.md says where each comes from."
  teardown
  exit 0
fi

# Written first and removed only once every service passes its health wait, so
# any failure on the way, a die included, leaves it for the next pass.
touch "$compat_retry"
failure_warning="is not deployed and healthy"

bao_is_unsealed || die "OpenBao is sealed; run deploy-platform.sh first"

# The server's data directory, compose.yml's bind onto /var/pandora: a dataset
# of its own, since an upload lives only there until it commits. The image
# gives /var/pandora to the shards' user, and the bind hides that, so the
# mount's root is given to that user here; nothing below it is touched.
COMPAT_DATA_DIR="${COMPAT_DATA_DIR:-/mnt/data/fil-one/compat}"
{ [ -d "$COMPAT_DATA_DIR" ] && is_mount_root "$COMPAT_DATA_DIR"; } ||
  die "the server's data directory $COMPAT_DATA_DIR is not a mount point.
       docs/runbook/set-up-compat-server.md says how to create its dataset."
if [ "$(stat -c %u:%g "$COMPAT_DATA_DIR")" != "$SERVER_UID:$SERVER_UID" ]; then
  echo "  giving $COMPAT_DATA_DIR to the shards' user, uid $SERVER_UID"
  chown "$SERVER_UID:$SERVER_UID" "$COMPAT_DATA_DIR" ||
    die "could not give $COMPAT_DATA_DIR to uid $SERVER_UID"
  chmod 0750 "$COMPAT_DATA_DIR" || die "could not set $COMPAT_DATA_DIR's mode"
fi

# The routers, only once their image, both public addresses and Caddy's bind
# address are set. Each address takes 443 on its own.
router_unset="$(compat_router_placeholders)"
if [ -n "$router_unset" ]; then
  routers=0
  echo "  the routers are not configured, so the server runs without them. Still unset:"
  while read -r name; do echo "    $name"; done <<<"$router_unset"
else
  routers=1
  why="$(compat_public_addresses_valid "$COMPAT_STORAGE_PUBLIC_ADDRESS" \
    "$COMPAT_FETCH_PUBLIC_ADDRESS" "$CADDY_BIND_ADDRESS" 2>&1)" ||
    die "the routers' addresses in nodes/$FILONE_NODE/node.env: $why"
fi

pinned() { [[ "$1" =~ ^[^@[:space:]]+:[^@[:space:]]+@sha256:[0-9a-f]{64}$ ]]; }
pins=(COMPAT_SERVER_IMAGE COMPAT_PGBOUNCER_IMAGE)
[ "$routers" -eq 0 ] || pins+=(COMPAT_ROUTER_IMAGE)
for pin in "${pins[@]}"; do
  pinned "$(compat_pin "$pin")" ||
    die "$pin in nodes/$FILONE_NODE/compat/versions.env is not pinned as
       <image>:<tag>@sha256:<digest>."
done
COMPAT_SERVER_IMAGE="$(compat_pin COMPAT_SERVER_IMAGE)"
COMPAT_ROUTER_IMAGE="$(compat_pin COMPAT_ROUTER_IMAGE)"
import_recovery_key_is_hex "$IMPORT_SERVICE_RECOVERY_PUBLIC_KEY" ||
  die "IMPORT_SERVICE_RECOVERY_PUBLIC_KEY in nodes/$FILONE_NODE/node.env is not hex, two
       digits a byte."

# The server's and compat-pgbouncer's fixed addresses on the compat network,
# from COMPAT_SUBNET. The routing rows in the legacy account database name the
# server's, so it must not move when the container is recreated. A network left
# from another subnet stops the deploy: Compose will not change a network's
# subnet in place, and recreating it means taking the project down first.
addresses="$(compat_addresses "$COMPAT_SUBNET")" ||
  die "COMPAT_SUBNET in nodes/$FILONE_NODE/node.env is $COMPAT_SUBNET, not an IPv4 network
       with room for the server and PgBouncer."
COMPAT_SERVER_ADDRESS="$(sed -n 1p <<<"$addresses")"
COMPAT_PGBOUNCER_ADDRESS="$(sed -n 2p <<<"$addresses")"
export COMPAT_SUBNET COMPAT_SERVER_ADDRESS COMPAT_PGBOUNCER_ADDRESS
if current="$(docker network inspect -f '{{(index .IPAM.Config 0).Subnet}}' filone-compat 2>/dev/null)" &&
  [ "$current" != "$COMPAT_SUBNET" ]; then
  die "the filone-compat network has the subnet $current, and node.env says $COMPAT_SUBNET.
       Set COMPAT_ENABLED to empty for one pass to remove the project and its network, then
       set it back."
fi
echo "  server $COMPAT_SERVER_ADDRESS, compat-pgbouncer $COMPAT_PGBOUNCER_ADDRESS on $COMPAT_SUBNET"

# --- 1. Render --------------------------------------------------------------

echo "[1/3] Rendering the project's secrets"

# A value written into the single-quoted env file or the password file: one
# line, no quote. Named in the message, never printed.
plain_value() { # plain_value <path#field> <value>
  case "$2" in
    *"'"* | *$'\n'* | *$'\r'*)
      die "OpenBao's $FILONE_BAO_MOUNT/$1 holds a quote or a line break, which the
       server's env file cannot carry. Store it again without one." ;;
  esac
}

install -d -m 0711 "$COMPAT_SECRETS"
install -d -m 0500 -o "$SERVER_UID" -g "$SERVER_UID" "$SERVER_SECRETS"
install -d -m 0500 -o "$PGBOUNCER_UID" -g "$PGBOUNCER_GID" "$ACCOUNTS_PGBOUNCER_SECRETS"
install -d -m 0500 -o "$PGBOUNCER_UID" -g "$PGBOUNCER_GID" "$LEDGER_PGBOUNCER_SECRETS"

# Remove a rendered file that is no longer wanted, answering "changed" as
# write_secret_file does: 0 when there was one to remove.
remove_if_present() { # remove_if_present <file>
  [ -e "$1" ] || return 1
  rm -f "$1" || die "could not remove $1"
}

# Each read in its own assignment before it is used, so a missing secret ends
# the run instead of rendering an empty one. Each changed file forgets its
# service's recorded hash at once, so a run that dies part way through still
# leaves the service marked changed for the next pass.
server_rendered=0
accounts_rendered=0
ledger_rendered=0
render_server() { mark server_rendered forget_hash_on_change "compat-$SERVER" "$@"; }
render_accounts() { mark accounts_rendered forget_hash_on_change "compat-$ACCOUNTS_PGBOUNCER" "$@"; }
render_ledger() { mark ledger_rendered forget_hash_on_change "compat-$LEDGER_PGBOUNCER" "$@"; }
# Both routers read the same files, so a change forgets both their hashes.
routers_rendered=0
render_routers() {
  mark routers_rendered forget_hash_on_change "compat-${COMPAT_ROUTERS[0]}" \
    forget_hash_on_change "compat-${COMPAT_ROUTERS[1]}" "$@"
}

# The site secret every pack's keys derive from: the import service's, so the
# server opens the packs the import service recorded.
site_secret="$(bao_get "$IMPORT_BAO_PATH" site_secret)"
render_server import_site_secret_file "$FILONE_BAO_MOUNT/$IMPORT_BAO_PATH#site_secret" \
  "$SERVER_SECRETS/site-secret" "$site_secret"
unset site_secret

s3_secret_key="$(bao_get "$BAO_PATH" s3_secret_key)"
render_server write_secret_file "$SERVER_SECRETS/s3-secret-key" "$s3_secret_key"
unset s3_secret_key

# The import service's bucket list, when it has one, which the server writes new
# packs across. Without one every new pack goes to COMPAT_PACK_S3_BUCKET.
if bao_has "$IMPORT_BAO_PATH" "$ESTATE_BUCKETS_BAO_FIELD"; then
  buckets="$(bao_get "$IMPORT_BAO_PATH" "$ESTATE_BUCKETS_BAO_FIELD")"
  if ! why="$(bucket_list_valid "$buckets")"; then
    die "OpenBao's $FILONE_BAO_MOUNT/$IMPORT_BAO_PATH#$ESTATE_BUCKETS_BAO_FIELD is not a list the
       server would read: $why"
  fi
  render_server write_secret_file "$SERVER_SECRETS/buckets" "$buckets
"
  COMPAT_BUCKETS_FILE_LINE="COMPAT_PACK_S3_BUCKETS_FILE='/run/compat/buckets'"
  echo "  $(grep -c . <<<"$buckets") buckets to write packs across"
  unset buckets
else
  render_server remove_if_present "$SERVER_SECRETS/buckets"
  COMPAT_BUCKETS_FILE_LINE="# No bucket list: every new pack goes to COMPAT_PACK_S3_BUCKET."
fi
export COMPAT_BUCKETS_FILE_LINE

# The pack ledger, behind compat-ledger-pgbouncer. Its database line, timeouts
# and keepalives come from the DSN; the server gets a DSN that names the
# PgBouncer instead, and the password in a password file, which libpq reads
# when the DSN carries none.
ledger_dsn="$(bao_get "$BAO_PATH" ledger_dsn)"
plain_value "$BAO_PATH#ledger_dsn" "$ledger_dsn"
if ledger_dsn_has_password "$ledger_dsn"; then
  die "OpenBao's $FILONE_BAO_MOUNT/$BAO_PATH#ledger_dsn carries a password. Store the DSN
       without it; the password goes in #ledger_password."
fi
import_ledger_fields_export "$FILONE_BAO_MOUNT/$BAO_PATH#ledger_dsn" "$ledger_dsn"
unset ledger_dsn
ledger_password="$(bao_get "$BAO_PATH" ledger_password)"
plain_value "$BAO_PATH#ledger_password" "$ledger_password"
render_server write_secret_file "$SERVER_SECRETS/pgpass" "$(import_pgpass_line "$ledger_password")
"
render_ledger render_template \
  "$FILONE_NODE_DIR/compat/templates/ledger-pgbouncer.ini.tpl" "$LEDGER_PGBOUNCER_SECRETS/pgbouncer.ini"
render_ledger write_secret_file "$LEDGER_PGBOUNCER_SECRETS/userlist.txt" \
  "$(import_pgbouncer_auth_line "$LEDGER_USER" "$ledger_password")"
unset ledger_password
COMPAT_LEDGER_DSN="host=$LEDGER_PGBOUNCER port=6432 dbname=$LEDGER_DBNAME user=$LEDGER_USER"
COMPAT_LEDGER_DSN+=" sslmode=disable connect_timeout=$LEDGER_CONNECT_TIMEOUT"
COMPAT_LEDGER_DSN+="${LEDGER_APPLICATION_NAME:+ application_name=$LEDGER_APPLICATION_NAME}"
unset LEDGER_HOST LEDGER_PORT LEDGER_DBNAME LEDGER_USER LEDGER_CONNECT_TIMEOUT \
  LEDGER_APPLICATION_NAME LEDGER_CONNECT_QUERY LEDGER_TCP_KEEPALIVE LEDGER_TCP_KEEPIDLE \
  LEDGER_TCP_KEEPINTVL LEDGER_TCP_KEEPCNT

# The legacy account database, behind compat-pgbouncer. The server names its
# two roles itself and sends their passwords, which PgBouncer checks against
# its auth file and passes on to the database.
accounts_dsn="$(bao_get "$BAO_PATH" accounts_dsn)"
plain_value "$BAO_PATH#accounts_dsn" "$accounts_dsn"
accounts_fields_export "$FILONE_BAO_MOUNT/$BAO_PATH#accounts_dsn" "$accounts_dsn"
unset accounts_dsn
render_accounts render_template \
  "$FILONE_NODE_DIR/compat/templates/pgbouncer.ini.tpl" "$ACCOUNTS_PGBOUNCER_SECRETS/pgbouncer.ini"
unset ACCOUNTS_HOST ACCOUNTS_PORT ACCOUNTS_DBNAME ACCOUNTS_CONNECT_TIMEOUT
COMPAT_DB_PASSWORD_STORAGE_SERVER="$(bao_get "$BAO_PATH" db_password_storage_server)"
COMPAT_DB_PASSWORD_LOCKER="$(bao_get "$BAO_PATH" db_password_locker)"
plain_value "$BAO_PATH#db_password_storage_server" "$COMPAT_DB_PASSWORD_STORAGE_SERVER"
plain_value "$BAO_PATH#db_password_locker" "$COMPAT_DB_PASSWORD_LOCKER"
# The routers' read-only role joins the auth file once its password is in
# OpenBao, whether or not the routers are configured, so turning them on or off
# leaves PgBouncer as it is.
router_db_password=
if bao_has "$BAO_PATH" db_password_router; then
  router_db_password="$(bao_get "$BAO_PATH" db_password_router)"
  plain_value "$BAO_PATH#db_password_router" "$router_db_password"
fi
[ "$routers" -eq 0 ] || [ -n "$router_db_password" ] ||
  die "the routers are configured but OpenBao has no $FILONE_BAO_MOUNT/$BAO_PATH#db_password_router," \
    "the password of their read-only role $ROUTER_DB_ROLE (docs/runbook/set-up-compat-server.md)"
userlist="$(import_pgbouncer_auth_line pandora_storage_server "$COMPAT_DB_PASSWORD_STORAGE_SERVER")
$(import_pgbouncer_auth_line locker "$COMPAT_DB_PASSWORD_LOCKER")"
[ -z "$router_db_password" ] ||
  userlist="$userlist
$(import_pgbouncer_auth_line "$ROUTER_DB_ROLE" "$router_db_password")"
render_accounts write_secret_file "$ACCOUNTS_PGBOUNCER_SECRETS/userlist.txt" "$userlist"
unset userlist

# The routers' client-facing certificate and its key, and the password of the
# read-only role their lookups use. Each PEM
# gets a trailing newline, as deploy-apps.sh's do. Without the routers the
# directory goes once they are removed, below.
if [ "$routers" -eq 1 ]; then
  install -d -m 0500 -o "$ROUTER_UID" -g "$ROUTER_UID" "$ROUTER_SECRETS"
  router_certificate="$(bao_get "$BAO_PATH" router_certificate)"
  render_routers write_secret_file "$ROUTER_SECRETS/cert.pem" "$router_certificate
"
  unset router_certificate
  router_key="$(bao_get "$BAO_PATH" router_key)"
  render_routers write_secret_file "$ROUTER_SECRETS/key.pem" "$router_key
"
  unset router_key
  render_routers write_secret_file "$ROUTER_SECRETS/db-password" "$router_db_password"
  chown "$ROUTER_UID:$ROUTER_UID" "$ROUTER_SECRETS"/* ||
    die "could not give $ROUTER_SECRETS to the routers' user"
fi

COMPAT_S3_ACCESS_KEY_ID="$(bao_get "$BAO_PATH" s3_access_key_id)"
plain_value "$BAO_PATH#s3_access_key_id" "$COMPAT_S3_ACCESS_KEY_ID"
export COMPAT_LEDGER_DSN COMPAT_DB_PASSWORD_STORAGE_SERVER COMPAT_DB_PASSWORD_LOCKER \
  COMPAT_S3_ACCESS_KEY_ID
render_server render_template \
  "$FILONE_NODE_DIR/compat/templates/compat.env.tpl" "$FILONE_SECRETS_DIR/compat.env"
unset COMPAT_LEDGER_DSN COMPAT_DB_PASSWORD_STORAGE_SERVER COMPAT_DB_PASSWORD_LOCKER \
  COMPAT_S3_ACCESS_KEY_ID COMPAT_BUCKETS_FILE_LINE router_db_password

# Each container reads its files as its own user; compose reads the env file as
# root.
chown "$SERVER_UID:$SERVER_UID" "$SERVER_SECRETS"/* ||
  die "could not give $SERVER_SECRETS to the server's user"
chown "$PGBOUNCER_UID:$PGBOUNCER_GID" "$ACCOUNTS_PGBOUNCER_SECRETS"/* "$LEDGER_PGBOUNCER_SECRETS"/* ||
  die "could not give the PgBouncer files to PgBouncer's user"

# --- 2. Pull ----------------------------------------------------------------

# Only when the host lacks the pinned image. The server's and the routers'
# images are private: the login goes into a Docker config directory on the
# secrets tmpfs, used for these pulls and removed with them, so no registry
# credential is left on the disk.
echo "[2/3] Images"
# Pull <image> when the host lacks it, logging in to its registry first, once a
# run. Both private images take the same read-only pull credential.
logged_in=""
pull_private() { # pull_private <what> <image>
  local what="$1" image="$2" registry="${2%%/*}" registry_username registry_token
  if docker image inspect "$image" >/dev/null 2>&1; then
    echo "  the $what's image is present"
    return 0
  fi
  if [ -z "$docker_config" ]; then
    docker_config="$(mktemp -d "$FILONE_SECRETS_DIR/.docker.XXXXXX")" ||
      die "mktemp failed in $FILONE_SECRETS_DIR"
  fi
  if [ "$logged_in" != "$registry" ]; then
    registry_username="$(bao_get "$BAO_PATH" registry_username)"
    registry_token="$(bao_get "$BAO_PATH" registry_token)"
    DOCKER_CONFIG="$docker_config" docker login "$registry" \
      --username "$registry_username" --password-stdin <<<"$registry_token" >/dev/null ||
      die "could not log in to $registry with $FILONE_BAO_MOUNT/$BAO_PATH#registry_username"
    unset registry_token
    logged_in="$registry"
  fi
  DOCKER_CONFIG="$docker_config" docker pull --quiet "$image" >/dev/null ||
    die "could not pull $image"
  echo "  the $what's image pulled"
}
pull_private server "$COMPAT_SERVER_IMAGE"
[ "$routers" -eq 0 ] || pull_private router "$COMPAT_ROUTER_IMAGE"
if [ -n "$docker_config" ]; then
  rm -rf "$docker_config"
  docker_config=""
fi
# PgBouncer's is public.
compose_compat pull --quiet --policy missing "$ACCOUNTS_PGBOUNCER" "$LEDGER_PGBOUNCER"

# --- 3. Deploy --------------------------------------------------------------

# Same change detection as deploy-import.sh's: --no-recreate alone would never
# apply a new digest or a re-rendered file to a running container.
echo "[3/3] The services"

# Deploy one service, recreated when <changed> is 1 or its image or definition
# differs from what was recorded, and wait for it. A running server is drained
# first. A service whose image and definition match what was recorded is
# started if it is not running, and recreated if it went unhealthy.
deploy_one() { # deploy_one <service> <changed> <health timeout>
  local service="$1" changed="$2" timeout="$3" hash ids unhealthy
  mark changed image_differs compose_compat "$service"
  hash="$(compose_config_hash compose_compat "$service")"
  mark changed config_changed "compat-$service" "$hash"
  if [ "$changed" -eq 0 ]; then
    ids="$(compose_compat ps -aq "$service")" || die "could not list $service's containers"
    # shellcheck disable=SC2086 # one id per word
    unhealthy="$(unhealthy_containers $ids)" || die "could not inspect $service's containers"
    if [ -n "$unhealthy" ]; then
      echo "  $service: nothing changed, but it is unhealthy; recreating it"
      changed=1
    fi
  fi
  if [ "$changed" -eq 1 ]; then
    if [ "$service" = "$SERVER" ] && container_running "$SERVER_CONTAINER"; then
      if ! drain_server; then
        restart_after_failed_drain
        die "the drain failed, so $SERVER_CONTAINER is restarted, not recreated. Its output above says why."
      fi
    fi
    compose_compat up -d --force-recreate --no-deps "$service"
  else
    echo "  $service: nothing changed"
    compose_compat up -d --no-recreate --no-deps "$service"
  fi
  wait_healthy compose_compat "$timeout" "$service"
  config_hash_record "compat-$service" "$hash"
}

# The PgBouncers first and healthy: a shard that starts before its database
# answers fails its start.
deploy_one "$ACCOUNTS_PGBOUNCER" "$accounts_rendered" 180
deploy_one "$LEDGER_PGBOUNCER" "$ledger_rendered" 180
deploy_one "$SERVER" "$server_rendered" "$SERVER_HEALTH_SECONDS"

# The routers last, each on its own address, so a router never answers a
# client before the shards it routes to are up. Unconfigured, any router left
# from before is stopped and removed, then its secrets, so no key is left on
# the tmpfs, and its deploy is forgotten, since nothing would bring it back to
# its settings.
if [ "$routers" -eq 1 ]; then
  for router in "${COMPAT_ROUTERS[@]}"; do
    deploy_one "$router" "$routers_rendered" "$ROUTER_HEALTH_SECONDS"
  done
else
  left="$(compose_compat ps -aq "${COMPAT_ROUTERS[@]}")" || die "could not list the routers' containers"
  if [ -n "$left" ]; then
    echo "  removing the routers, which are no longer configured"
    compose_compat rm --stop --force "${COMPAT_ROUTERS[@]}" ||
      die "could not remove the routers' containers"
  fi
  rm -rf "$ROUTER_SECRETS" || die "could not remove $ROUTER_SECRETS"
  for router in "${COMPAT_ROUTERS[@]}"; do
    rm -f "$FILONE_STATE_DIR/compat-$router.sha256"
  done
fi

rm -f "$compat_retry"
stamp_deploy_success compat
echo "=== compatibility server deploy complete ==="
