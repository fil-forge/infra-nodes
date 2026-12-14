#!/usr/bin/env bash
# Check the import service's load balancer and PgBouncer configs against their
# pinned images, since `compose config` validates neither file. HAProxy checks
# config/import-lb/haproxy.cfg with warnings fatal. PgBouncer starts on an ini
# rendered from a sample DSN through the helpers deploy-import.sh renders it
# with, and has to listen with no warning or error in its log: a database
# line it cannot parse, such as a misquoted connect_query, fails here rather
# than on the appliance.
#
# Usage: scripts/ci/check-import-replicas.sh (make check-import-replicas). Needs
# a Docker daemon. Every node with an apps/import-replicas.yml is checked.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"

die() {
  echo "ERROR: $*" >&2
  exit 1
}

# The image a node's apps/versions.env pins under a name, the last
# assignment winning, as deploy-import.py reads it.
apps_pin() {
  sed -n "s/^$2=//p" "$1/apps/versions.env" | tail -n 1
}

# Render pgbouncer.ini and userlist.txt for a node into a directory through
# the helpers deploy-import.py renders them with, from a sample DSN.
render_pgbouncer() {
  python3 -I - "$ROOT/scripts/host" "$1" "$2" "$SAMPLE_DSN" <<'PY'
import os
import sys

sys.dont_write_bytecode = True
host_dir, node, secrets, dsn = sys.argv[1:]
sys.path.insert(0, host_dir)

from filone import import_service, lib  # noqa: E402
from filone.system import Files, Host, SubprocessRunner, entrypoint  # noqa: E402


def main(h, argv):
    import_service.import_ledger_fields_export(h, "the sample ledger DSN", dsn)
    import_service.import_pgbouncer_pool_export(h, 2)
    lib.render_template(
        h, f"{node}/apps/templates/import-pgbouncer.ini.tpl", f"{secrets}/pgbouncer.ini"
    )
    line = import_service.import_pgbouncer_auth_line(h.env["LEDGER_USER"], "sample-password")
    h.files.write(f"{secrets}/userlist.txt", line + "\n", 0o600)
    return 0


def system():
    # Files the runner's user owns, where a node's root owns them.
    owner = (os.getuid(), os.getgid())
    return Host(runner=SubprocessRunner(), files=Files(owner=owner), env=dict(os.environ))


Host.system = staticmethod(system)
entrypoint(main)
PY
}

WORK="$(mktemp -d "${TMPDIR:-/tmp}/check-import-replicas.XXXXXX")"
container=""
cleanup() {
  [ -z "$container" ] || docker rm -f "$container" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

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
    "$(apps_pin "$node" IMPORT_LB_IMAGE)" -c -dW -f /usr/local/etc/haproxy/haproxy.cfg

  echo "==> $name: PgBouncer on a rendered pgbouncer.ini"
  secrets="$WORK/${name//\//-}"
  mkdir -p "$secrets"
  render_pgbouncer "$node" "$secrets"
  # As this runner's user, which owns the rendered files, where the node gives
  # them to the image's own user.
  container="$(docker run -d --read-only --user "$(id -u):$(id -g)" \
    -v "$secrets:/run/pgbouncer:ro" \
    -v "$node/apps/config/import-service/rds-us-east-2-bundle.pem:/etc/pgbouncer/rds-us-east-2-bundle.pem:ro" \
    "$(apps_pin "$node" IMPORT_PGBOUNCER_IMAGE)" /run/pgbouncer/pgbouncer.ini)"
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
