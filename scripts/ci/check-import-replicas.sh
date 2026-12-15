#!/usr/bin/env bash
# Check the import service's load balancer and PgBouncer configs against their
# pinned images, since `compose config` validates neither file. HAProxy checks
# config/import-lb/haproxy.cfg with warnings fatal. PgBouncer starts on an ini
# rendered from a sample DSN through the helpers deploy-import renders it
# with, and has to listen with no warning or error in its log: a database
# line it cannot parse, such as a misquoted connect_query, fails here rather
# than on the appliance.
#
# The helpers are lib-helper's, in the filone-host program built here: it
# renders under a root of its own in the work directory, whose
# /run/fil-one/secrets stands for the node's tmpfs.
#
# Usage: scripts/ci/check-import-replicas.sh (make check-import-replicas). Needs
# Go and a Docker daemon. Every node with an apps/import-replicas.yml is
# checked.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"

die() {
  echo "ERROR: $*" >&2
  exit 1
}

WORK="$(mktemp -d "${TMPDIR:-/tmp}/check-import-replicas.XXXXXX")"
container=""
cleanup() {
  [ -z "$container" ] || docker rm -f "$container" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

FILONE_HOST="$WORK/filone-host"
(cd "$ROOT" && go build -o "$FILONE_HOST" ./scripts/host/cmd/filone-host)
# The root lib-helper renders under, and the node's secrets tmpfs in it.
HOST_ROOT="$WORK/root"
SECRETS="$HOST_ROOT/run/fil-one/secrets"
mkdir -p "$SECRETS"
lib_helper() { "$FILONE_HOST" lib-helper "$@"; }
# apps_pin, on the checkout's own files rather than under the root.
apps_pin() { lib_helper apps-pin "$node" "$1"; }

# Every keyword ledger_dsn_fields maps, with a made-up host and password.
SAMPLE_DSN='host=ledger.example port=5432 dbname=ledger user=import sslmode=verify-full
  connect_timeout=10 options=-cstatement_timeout=15s keepalives=1 keepalives_idle=60
  keepalives_interval=15 keepalives_count=4'
SAMPLE_DSN="${SAMPLE_DSN//$'\n'/ }"

# How long PgBouncer has to start listening.
START_SECONDS=30

for env in "$ROOT"/nodes/*/node.env "$ROOT"/nodes/*/*/node.env; do
  [ -f "$env" ] || continue
  node="$(dirname "$env")"
  [ -f "$node/apps/import-replicas.yml" ] || continue
  name="${node#"$ROOT"/}"

  echo "==> $name: haproxy -c on config/import-lb/haproxy.cfg"
  docker run --rm --entrypoint haproxy \
    -v "$node/apps/config/import-lb/haproxy.cfg:/usr/local/etc/haproxy/haproxy.cfg:ro" \
    "$(apps_pin IMPORT_LB_IMAGE)" -c -dW -f /usr/local/etc/haproxy/haproxy.cfg

  echo "==> $name: PgBouncer on a rendered pgbouncer.ini"
  # Rendered as deploy-import renders it, under the work root; the template
  # is copied there, since every path lib-helper renders with is under it.
  secrets_name="${name//\//-}"
  secrets="$SECRETS/$secrets_name"
  mkdir -p "$secrets" "$HOST_ROOT/templates/$secrets_name"
  cp "$node/apps/templates/import-pgbouncer.ini.tpl" "$HOST_ROOT/templates/$secrets_name/"
  ledger_user="$(lib_helper ledger-dsn-fields "$SAMPLE_DSN" | sed -n 's/^LEDGER_USER=//p')"
  [ -n "$ledger_user" ] || die "the sample DSN gave no LEDGER_USER"
  FILONE_HOST_ROOT="$HOST_ROOT" lib_helper render-pgbouncer-ini "the sample ledger DSN" "$SAMPLE_DSN" 2 \
    "/templates/$secrets_name/import-pgbouncer.ini.tpl" "/run/fil-one/secrets/$secrets_name/pgbouncer.ini"
  lib_helper pgbouncer-auth-line "$ledger_user" sample-password >"$secrets/userlist.txt"
  # As this runner's user, which owns the rendered files, where the node gives
  # them to the image's own user.
  container="$(docker run -d --read-only --user "$(id -u):$(id -g)" \
    -v "$secrets:/run/pgbouncer:ro" \
    -v "$node/apps/config/import-service/rds-us-east-2-bundle.pem:/etc/pgbouncer/rds-us-east-2-bundle.pem:ro" \
    "$(apps_pin IMPORT_PGBOUNCER_IMAGE)" /run/pgbouncer/pgbouncer.ini)"
  deadline=$(($(date +%s) + START_SECONDS))
  # The compose healthcheck's own test: listening on 6432 (0x1920).
  until docker exec "$container" grep -q ':1920 00000000:0000 0A' /proc/net/tcp 2>/dev/null; do
    if [ "$(docker inspect -f '{{.State.Running}}' "$container")" != true ] ||
      [ "$(date +%s)" -ge "$deadline" ]; then
      docker logs "$container" >&2
      die "PgBouncer did not start listening on the rendered pgbouncer.ini"
    fi
    sleep 1
  done
  logs="$(docker logs "$container" 2>&1)"
  if grep -E ' (WARNING|ERROR|FATAL) ' <<<"$logs" >&2; then
    die "PgBouncer logged the warnings or errors above on the rendered pgbouncer.ini"
  fi
  docker rm -f "$container" >/dev/null
  container=""
  echo "  listening, nothing logged above LOG"
done
