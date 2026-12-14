#!/usr/bin/env bash
# Bring the import service to what the checkout says, on a node whose apps
# compose.yml defines it. It touches the import service's containers (the one
# process, or the replicas with their load balancer and PgBouncer) and nothing
# else: it never starts, stops or recreates a Piri, Ingot or Bucket
# Intelligence.
#
# deploy-apps.sh runs it last, after the Piris and Ingot are deployed and their
# hashes recorded. reconcile.sh runs it on its own while the retry marker is
# present and no commit has touched the apps project. Neither caller fails when
# this does: it logs a warning, exits non-zero and leaves the marker, and the
# next reconcile pass runs it again.
#
# Until every setting import_service_placeholders checks is filled in, it says
# which are left, removes a container an earlier deploy left running, and exits
# 0 without starting anything and without a marker:
# there is nothing to retry until a commit fills them, and that commit deploys
# the apps, which runs this.
#
# In order: the firewall table from the host's client list, so the published
# port is never open without it (with replicas, then the load balancer's
# bind, which keeps it from starting until then); the service's address on the filone network;
# its secrets from OpenBao; its image, pulled with a registry login that lives
# only in the secrets tmpfs for the length of the pull; then the container,
# recreated only when something it reads changed.
#
# IMPORT_SERVICE_REPLICAS in node.env picks how it runs. Empty, the service is
# one process with a fixed address that publishes the port, and no import-lb
# or import-pgbouncer container is left. Set, the service runs as that many
# replicas (apps/import-replicas.yml), each terminating its own mutual TLS,
# behind import-lb, which publishes the port, with import-pgbouncer in front of
# the ledger. That needs an image that keeps its state in the ledger, which
# this checks before it starts anything. PgBouncer is deployed and healthy
# first, then the replicas, then the load balancer, which takes the port the
# single process gives up.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"

filone_init
take_deploy_lock

SERVICE=import-service
CONTAINER=filone-import-service
LB=import-lb
LB_CONTAINER=filone-import-lb
PGBOUNCER=import-pgbouncer
PGBOUNCER_CONTAINER=filone-import-pgbouncer
# PgBouncer's image user and group, which compose.yml runs it as. It reads its
# config and auth file from the tmpfs, so they are its own.
PGBOUNCER_UID=998
PGBOUNCER_GID=996
PGBOUNCER_SECRETS="$FILONE_SECRETS_DIR/import-pgbouncer"
# An empty directory the load balancer binds with create_host_path: false. A
# reboot empties the tmpfs, so dockerd cannot start the load balancer at boot,
# and with it publish the port, until this script has loaded the firewall table
# and created the directory again.
LB_GATE="$FILONE_SECRETS_DIR/import-lb"
# The image's user, which compose.yml runs it as. Its files on the tmpfs are
# owned by it, since it cannot read root's.
SERVICE_UID=10001
SERVICE_SECRETS="$FILONE_SECRETS_DIR/import-service"
# The OpenBao path, under the node's mount, that holds every secret below.
BAO_PATH=import-service

# reconcile.sh reads this as a reason to run this script on its next pass.
import_retry="$FILONE_STATE_DIR/import-retry"

# Read without interpolation, as piri_services does, so a node without the
# service never asks OpenBao for its secrets.
apps_services="$(docker compose --project-directory "$FILONE_NODE_DIR/apps" -p filone-apps \
  config --no-interpolate --services)" ||
  die "could not read the services in nodes/$FILONE_NODE/apps/compose.yml"
if ! grep -qx "$SERVICE" <<<"$apps_services"; then
  rm -f "$import_retry"
  exit 0
fi

echo "=== deploy the import service ($FILONE_NODE) ==="

unset_settings="$(import_service_placeholders)"
if [ -n "$unset_settings" ]; then
  echo "  not configured, so not started. Still a placeholder:"
  while read -r name; do echo "    $name"; done <<<"$unset_settings"
  echo "  docs/runbook/set-up-import-service.md says where each comes from."
  import_service_remove "$LB_CONTAINER"
  import_service_remove "$PGBOUNCER_CONTAINER"
  import_service_remove "$CONTAINER"
  import_service_remove_replicas
  rm -rf "$PGBOUNCER_SECRETS" "$LB_GATE"
  rm -f "$import_retry"
  exit 0
fi

replicas="$(import_service_replicas "${IMPORT_SERVICE_REPLICAS:-}")" ||
  die "IMPORT_SERVICE_REPLICAS in nodes/$FILONE_NODE/node.env is '${IMPORT_SERVICE_REPLICAS:-}'; leave
       it empty for one process, or set a number from 2 to 16."

# The service with the file that turns it into replicas, when there are any.
# Every compose call below goes through this, so the hash, the image check and
# the health wait see the definition that runs.
compose_import() {
  if [ -n "$replicas" ]; then
    compose_apps -f "$FILONE_NODE_DIR/apps/compose.yml" \
      -f "$FILONE_NODE_DIR/apps/import-replicas.yml" "$@"
  else
    compose_apps "$@"
  fi
}

# Written first and removed only once the service passes its health wait, so
# any failure on the way, a die included, leaves it for the next pass.
touch "$import_retry"
docker_config=""
finish() {
  local status="$1"
  [ -z "$docker_config" ] || rm -rf "$docker_config"
  [ "$status" -eq 0 ] && return 0
  echo "WARNING: the import service is not deployed and healthy." >&2
  echo "         Piri and Ingot are not affected; the next reconcile pass retries it." >&2
}
trap 'finish $?' EXIT

bao_is_unsealed || die "OpenBao is sealed; run deploy-platform.sh first"

# compose_apps reads apps.env, which deploy-apps.sh renders into the tmpfs. A
# reboot empties it, and the first reconcile pass after boot runs the apps
# deploy that renders it again.
[ -f "$FILONE_SECRETS_DIR/apps.env" ] ||
  die "$FILONE_SECRETS_DIR/apps.env is missing; run deploy-apps.sh"

pinned() { [[ "$1" =~ ^[^@[:space:]]+:[^@[:space:]]+@sha256:[0-9a-f]{64}$ ]]; }
IMPORT_SERVICE_IMAGE="$(import_service_image)"
pinned "$IMPORT_SERVICE_IMAGE" ||
  die "IMPORT_SERVICE_IMAGE in nodes/$FILONE_NODE/apps/versions.env is not pinned as
       <image>:<tag>@sha256:<digest>."
if [ -n "$replicas" ]; then
  for pin in IMPORT_LB_IMAGE IMPORT_PGBOUNCER_IMAGE; do
    pinned "$(apps_pin "$pin")" ||
      die "$pin in nodes/$FILONE_NODE/apps/versions.env is not pinned as
       <image>:<tag>@sha256:<digest>."
  done
fi
[[ "$IMPORT_SERVICE_PORT" =~ ^[1-9][0-9]{0,4}$ ]] && [ "$IMPORT_SERVICE_PORT" -le 65535 ] ||
  die "IMPORT_SERVICE_PORT in nodes/$FILONE_NODE/node.env is '$IMPORT_SERVICE_PORT', not a port."
import_recovery_key_is_hex "$IMPORT_SERVICE_RECOVERY_PUBLIC_KEY" ||
  die "IMPORT_SERVICE_RECOVERY_PUBLIC_KEY in nodes/$FILONE_NODE/node.env is not hex, two
       digits a byte."

# --- 1. Firewall ------------------------------------------------------------

echo "[1/5] Firewall"
"$SCRIPT_DIR/import-firewall.sh"
if [ -n "$replicas" ]; then
  install -d -m 0555 "$LB_GATE" || die "could not create $LB_GATE"
fi

# --- 2. Address -------------------------------------------------------------

# The service refuses the wildcard address, and its healthcheck dials the same
# address, so the container gets a fixed one, import_service_address's.
# Derived here rather than committed. A container that already holds it stops
# the deploy rather than sharing it.
echo "[2/5] Address on the filone network"
if [ -n "$replicas" ]; then
  # Each replica listens on the address its own host name resolves to.
  echo "  none fixed: $replicas replicas"
else
  subnet="$(docker network inspect -f '{{(index .IPAM.Config 0).Subnet}}' filone)" ||
    die "could not read the subnet of the filone network"
  IMPORT_SERVICE_CONTAINER_ADDRESS="$(import_service_address "$subnet")" ||
    die "could not derive the service's address from the filone network's $subnet"
  holders="$(docker network inspect \
    -f '{{range .Containers}}{{.Name}} {{.IPv4Address}}{{"\n"}}{{end}}' filone)" ||
    die "could not list the containers on the filone network"
  holder="$(awk -v address="$IMPORT_SERVICE_CONTAINER_ADDRESS" -v self="$CONTAINER" \
    '{ split($2, a, "/") } a[1] == address && $1 != self { print $1 }' <<<"$holders")"
  [ -z "$holder" ] ||
    die "$holder holds $IMPORT_SERVICE_CONTAINER_ADDRESS on the filone network, the address the
       import service listens on. Recreate $holder so Docker gives it another."
  export IMPORT_SERVICE_CONTAINER_ADDRESS
  echo "  $IMPORT_SERVICE_CONTAINER_ADDRESS"
fi

# --- 3. Render --------------------------------------------------------------

echo "[3/5] Rendering the service's secrets"

# A value written into the single-quoted env file or the password file: one
# line, no quote. Named in the message, never printed.
plain_value() { # plain_value <field> <value>
  case "$2" in
    *"'"* | *$'\n'* | *$'\r'*)
      die "OpenBao's $FILONE_BAO_MOUNT/$BAO_PATH#$1 holds a quote or a line break, which the
       service's env file cannot carry. Store it again without one." ;;
  esac
}

install -d -m 0500 -o "$SERVICE_UID" -g "$SERVICE_UID" "$SERVICE_SECRETS"

# Remove a rendered file that is no longer wanted, answering "changed" as
# write_secret_file does: 0 when there was one to remove.
remove_if_present() { # remove_if_present <file>
  [ -e "$1" ] || return 1
  rm -f "$1" || die "could not remove $1"
}

# Each read in its own assignment before it is used, as in deploy-apps.sh, so a
# missing secret ends the run instead of rendering an empty one. The PEMs get
# back the trailing newline OpenBao drops. Each changed file forgets the
# recorded hash at once, so a run that dies part way through still leaves the
# service marked changed for the next pass.
rendered=0
hash_name="apps-$SERVICE"
render() { mark rendered forget_hash_on_change "$hash_name" "$@"; }
tls_cert="$(bao_get "$BAO_PATH" tls_cert)"
render write_secret_file "$SERVICE_SECRETS/server.pem" "$tls_cert
"
tls_key="$(bao_get "$BAO_PATH" tls_key)"
render write_secret_file "$SERVICE_SECRETS/server-key.pem" "$tls_key
"
client_ca="$(bao_get "$BAO_PATH" client_ca)"
render write_secret_file "$SERVICE_SECRETS/client-ca.pem" "$client_ca
"
unset tls_cert tls_key client_ca

# libpq's password file, matching any host, port, database and user, since the
# DSN names them.
ledger_password="$(bao_get "$BAO_PATH" ledger_password)"
plain_value ledger_password "$ledger_password"
pgpass="$(import_pgpass_line "$ledger_password")"
render write_secret_file "$SERVICE_SECRETS/pgpass" "$pgpass
"
unset ledger_password pgpass

s3_secret_key="$(bao_get "$BAO_PATH" s3_secret_key)"
render write_secret_file "$SERVICE_SECRETS/s3-secret-key" "$s3_secret_key"
unset s3_secret_key

# The site secret every pack's keys derive from. OpenBao holds it as base64 of
# exactly 32 bytes and the file holds the same text, which the service decodes
# itself. import_site_secret_file refuses a value the service would refuse.
site_secret="$(bao_get "$BAO_PATH" site_secret)"
render import_site_secret_file "$FILONE_BAO_MOUNT/$BAO_PATH#site_secret" \
  "$SERVICE_SECRETS/site-secret" "$site_secret"
unset site_secret

# The buckets the service assigns accounts to, in fill order, which
# create-estate-buckets.sh writes. Without a list the service assigns none and
# every account's packs go to IMPORT_SERVICE_S3_BUCKET, and a list rendered
# before is removed. A list the service would refuse stops the deploy here.
if bao_has "$BAO_PATH" "$ESTATE_BUCKETS_BAO_FIELD"; then
  buckets="$(bao_get "$BAO_PATH" "$ESTATE_BUCKETS_BAO_FIELD")"
  if ! why="$(bucket_list_valid "$buckets")"; then
    die "OpenBao's $FILONE_BAO_MOUNT/$BAO_PATH#$ESTATE_BUCKETS_BAO_FIELD is not a list the service
       would read: $why"
  fi
  render write_secret_file "$SERVICE_SECRETS/buckets" "$buckets
"
  IMPORT_SERVICE_S3_BUCKETS_FILE=/run/import/buckets
  echo "  $(grep -c . <<<"$buckets") buckets to assign accounts from"
  unset buckets
else
  render remove_if_present "$SERVICE_SECRETS/buckets"
  IMPORT_SERVICE_S3_BUCKETS_FILE=""
fi
export IMPORT_SERVICE_S3_BUCKETS_FILE

# The service reads its files as its own user; compose reads the env file as
# root.
chown "$SERVICE_UID:$SERVICE_UID" "$SERVICE_SECRETS"/* ||
  die "could not give $SERVICE_SECRETS to the service's user"

IMPORT_SERVICE_LEDGER_DSN="$(bao_get "$BAO_PATH" ledger_dsn)"
IMPORT_SERVICE_S3_ACCESS_KEY_ID="$(bao_get "$BAO_PATH" s3_access_key_id)"
plain_value ledger_dsn "$IMPORT_SERVICE_LEDGER_DSN"
plain_value s3_access_key_id "$IMPORT_SERVICE_S3_ACCESS_KEY_ID"
# The password lives in the password file; libpq would use one in the DSN
# first, and the DSN is the less guarded of the two.
if ledger_dsn_has_password "$IMPORT_SERVICE_LEDGER_DSN"; then
  die "OpenBao's $FILONE_BAO_MOUNT/$BAO_PATH#ledger_dsn carries a password. Store the DSN
       without it; the password goes in #ledger_password."
fi

# With replicas, PgBouncer holds the connection to the ledger: its database
# line, timeouts and keepalives come from the DSN, its pool from the replica
# count, and its auth file from the same password the replicas' password file
# carries, which they send it over SCRAM. The replicas get a DSN that names
# PgBouncer instead. Each changed file forgets PgBouncer's recorded hash, as
# the service's do.
pgbouncer_rendered=0
if [ -n "$replicas" ]; then
  import_ledger_fields_export "$FILONE_BAO_MOUNT/$BAO_PATH#ledger_dsn" "$IMPORT_SERVICE_LEDGER_DSN"
  import_pgbouncer_pool_export "$replicas"
  install -d -m 0500 -o "$PGBOUNCER_UID" -g "$PGBOUNCER_GID" "$PGBOUNCER_SECRETS"
  render_pgbouncer() { mark pgbouncer_rendered forget_hash_on_change "apps-$PGBOUNCER" "$@"; }
  render_pgbouncer render_template \
    "$FILONE_NODE_DIR/apps/templates/import-pgbouncer.ini.tpl" "$PGBOUNCER_SECRETS/pgbouncer.ini"
  ledger_password="$(bao_get "$BAO_PATH" ledger_password)"
  auth_line="$(import_pgbouncer_auth_line "$LEDGER_USER" "$ledger_password")"
  render_pgbouncer write_secret_file "$PGBOUNCER_SECRETS/userlist.txt" "$auth_line
"
  unset ledger_password auth_line
  chown "$PGBOUNCER_UID:$PGBOUNCER_GID" "$PGBOUNCER_SECRETS"/* ||
    die "could not give $PGBOUNCER_SECRETS to PgBouncer's user"
  IMPORT_SERVICE_LEDGER_DSN="host=$PGBOUNCER port=6432 dbname=$LEDGER_DBNAME user=$LEDGER_USER"
  IMPORT_SERVICE_LEDGER_DSN+=" sslmode=disable connect_timeout=$LEDGER_CONNECT_TIMEOUT"
  IMPORT_SERVICE_LEDGER_DSN+="${LEDGER_APPLICATION_NAME:+ application_name=$LEDGER_APPLICATION_NAME}"
  unset IMPORT_PGBOUNCER_POOL IMPORT_PGBOUNCER_CLIENTS LEDGER_HOST LEDGER_PORT \
    LEDGER_DBNAME LEDGER_USER LEDGER_CONNECT_TIMEOUT LEDGER_APPLICATION_NAME \
    LEDGER_CONNECT_QUERY LEDGER_TCP_KEEPALIVE LEDGER_TCP_KEEPIDLE LEDGER_TCP_KEEPINTVL \
    LEDGER_TCP_KEEPCNT
fi
export IMPORT_SERVICE_LEDGER_DSN IMPORT_SERVICE_S3_ACCESS_KEY_ID
render render_template \
  "$FILONE_NODE_DIR/apps/templates/import-service.env.tpl" \
  "$FILONE_SECRETS_DIR/import-service.env"
unset IMPORT_SERVICE_LEDGER_DSN IMPORT_SERVICE_S3_ACCESS_KEY_ID IMPORT_SERVICE_S3_BUCKETS_FILE

# --- 4. Pull ----------------------------------------------------------------

# Only when the host lacks the pinned image, as deploy-apps.sh pulls. The image
# is private: the login goes into a Docker config directory on the secrets
# tmpfs, used for this one pull and removed with it, so no registry credential
# is left on the disk.
echo "[4/5] Image"
if docker image inspect "$IMPORT_SERVICE_IMAGE" >/dev/null 2>&1; then
  echo "  present"
else
  registry="${IMPORT_SERVICE_IMAGE%%/*}"
  registry_username="$(bao_get "$BAO_PATH" registry_username)"
  registry_token="$(bao_get "$BAO_PATH" registry_token)"
  docker_config="$(mktemp -d "$FILONE_SECRETS_DIR/.docker.XXXXXX")" ||
    die "mktemp failed in $FILONE_SECRETS_DIR"
  DOCKER_CONFIG="$docker_config" docker login "$registry" \
    --username "$registry_username" --password-stdin <<<"$registry_token" >/dev/null ||
    die "could not log in to $registry with $FILONE_BAO_MOUNT/$BAO_PATH#registry_username"
  unset registry_token
  DOCKER_CONFIG="$docker_config" docker pull --quiet "$IMPORT_SERVICE_IMAGE" >/dev/null ||
    die "could not pull $IMPORT_SERVICE_IMAGE"
  rm -rf "$docker_config"
  docker_config=""
  echo "  pulled"
fi

if [ -n "$replicas" ]; then
  # An image from before the ledger held the imports keeps them in process
  # memory, so replicas of it would answer for each other wrongly. Read from
  # the image's label, with nothing run.
  import_image_is_stateless "$IMPORT_SERVICE_IMAGE" ||
    die "IMPORT_SERVICE_REPLICAS is set in nodes/$FILONE_NODE/node.env, but $IMPORT_SERVICE_IMAGE
       keeps its imports in process memory: it has no io.fil-one.import-service.stateless=5
       label. Pin an image that has, or leave IMPORT_SERVICE_REPLICAS empty."
  # Both are public images.
  compose_import pull --quiet --policy missing "$PGBOUNCER" "$LB"
  echo "  the load balancer's and PgBouncer's images are present"
fi

# --- 5. Deploy --------------------------------------------------------------

# Same change detection as deploy-rag.sh's: --no-recreate alone would never
# apply a new digest or a re-rendered file to a running container.
echo "[5/5] The service"

# As deploy-rag.sh's: start a service whose image and definition match what
# was recorded, and bring back a container that went unhealthy after it was.
# One process is recreated, as always. A replica is restarted on its own, by
# restart_unhealthy, which reconcile.sh also runs on every pass; the up after
# it restores the replica count.
start_unchanged() { # start_unchanged <service>
  local service="$1" ids unhealthy
  ids="$(compose_import ps -aq "$service")" || die "could not list $service's containers"
  # shellcheck disable=SC2086 # one id per word
  unhealthy="$(unhealthy_containers $ids)" || die "could not inspect $service's containers"
  if [ -z "$unhealthy" ]; then
    echo "  $service: nothing changed"
  elif [ -z "$replicas" ]; then
    echo "  $service: nothing changed, but it is unhealthy; recreating it"
    compose_import up -d --force-recreate --no-deps "$service"
    return
  else
    # shellcheck disable=SC2086 # one id per word
    restart_unhealthy "$service" $unhealthy || die "could not restart $service's unhealthy container"
  fi
  compose_import up -d --no-recreate --no-deps "$service"
}

# Deploy one service, recreated when <changed> is 1 or its image or
# definition differs from what was recorded under <hash name>, and wait for it.
deploy_one() { # deploy_one <service> <hash name> <changed>
  local service="$1" name="$2" changed="$3" hash
  mark changed image_differs compose_import "$service"
  hash="$(compose_config_hash compose_import "$service")"
  mark changed config_changed "$name" "$hash"
  if [ "$changed" -eq 1 ]; then
    compose_import up -d --force-recreate --no-deps "$service"
  else
    start_unchanged "$service"
  fi
  wait_healthy compose_import 180 "$service"
  config_hash_record "$name" "$hash"
}

if [ -n "$replicas" ]; then
  # One at a time, each healthy before the next: replicas that start before
  # PgBouncer listens fail their start check, and the load balancer can only
  # take the port once the single process, recreated as replicas, gives it up.
  echo "  $replicas replicas behind $LB, with $PGBOUNCER in front of the ledger"
  deploy_one "$PGBOUNCER" "apps-$PGBOUNCER" "$pgbouncer_rendered"
  deploy_one "$SERVICE" "$hash_name" "$rendered"
  deploy_one "$LB" "apps-$LB" 0
else
  # The load balancer, when replicas ran before, holds the port.
  import_service_remove "$LB_CONTAINER"
  import_service_remove "$PGBOUNCER_CONTAINER"
  rm -rf "$PGBOUNCER_SECRETS" "$LB_GATE"
  rm -f "$FILONE_STATE_DIR/apps-$LB.sha256" "$FILONE_STATE_DIR/apps-$PGBOUNCER.sha256"
  deploy_one "$SERVICE" "$hash_name" "$rendered"
fi

rm -f "$import_retry"
echo "=== import service deploy complete ==="
