#!/usr/bin/env bash
# Run appliancectl's Postgres commands against two real Postgres servers, a
# primary and a standby that streams from it.
#
# Usage:
#   scripts/dev/test-appliancectl-postgres.sh
#
# Needs Docker and Go, and the images below, which it does not pull. The tests
# run in a Linux container that shares the servers' sockets through volumes, so
# this works on macOS too, where no program reaches a socket inside Docker's
# virtual machine. Removes every container, volume and network it creates.
set -euo pipefail

POSTGRES_IMAGE="${POSTGRES_IMAGE:-postgres:18}"
RUNNER_IMAGE="${RUNNER_IMAGE:-ubuntu:24.04}"

cd "$(dirname "$0")/../../appliancectl"
name="appliancectl-postgreslive-$$"
work="$(mktemp -d "${TMPDIR:-/tmp}/$name.XXXXXX")"
cleanup() {
  docker rm -fv "$name-runner" "$name-standby" "$name-primary" >/dev/null 2>&1 || true
  docker volume rm "$name-primary" "$name-standby" "$name-data" "$name-primary-data" "$name-tls" >/dev/null 2>&1 || true
  docker network rm "$name" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

arch="$(docker version --format '{{.Server.Arch}}')"
CGO_ENABLED=0 GOOS=linux GOARCH="$arch" GOWORK=off \
  go test -tags postgreslive -c -o "$work/live.test" ./internal/postgresrole

# Placeholders, for servers that nothing else reaches and that end with this.
# The quote, the space and the backslash are for the settings a standby gets.
export POSTGRES_PASSWORD=any-admin-password PGPASSWORD="any 're\\plication password"
export LIVE_REPLICATION_PASSWORD="$PGPASSWORD"

docker network create "$name" >/dev/null
for volume in primary standby data primary-data tls; do docker volume create "$name-$volume" >/dev/null; done

# As the node's machines have them: a key for Postgres alone, and the
# certificate its peers trust.
docker run --rm --pull never -v "$name-tls:/tls" "$POSTGRES_IMAGE" sh -c '
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -subj /CN=any \
    -keyout /tls/postgres.key -out /tls/peers.crt 2>/dev/null
  chown 999:999 /tls/* && chmod 0600 /tls/postgres.key'

server=(postgres -c unix_socket_permissions=0700 -c ssl=on
  -c ssl_cert_file=/etc/postgres-tls/peers.crt -c ssl_key_file=/etc/postgres-tls/postgres.key)
# start <primary|standby> [docker run argument...]
start() {
  local role="$1"
  shift
  docker run -d --pull never --name "$name-$role" --network "$name" --network-alias "$role" \
    -e POSTGRES_USER=admin -e POSTGRES_PASSWORD -v "$name-tls:/etc/postgres-tls:ro" \
    -v "$name-$role:/var/run/postgresql" "$@" "$POSTGRES_IMAGE" "${server[@]}" >/dev/null
  # Over TCP: while it initializes a cluster it listens on the socket alone.
  for _ in $(seq 60); do
    ! docker exec "$name-$role" pg_isready -q -h 127.0.0.1 -U admin || return 0
    sleep 0.5
  done
  docker logs "$name-$role" >&2
  return 1
}

start primary --label "com.docker.compose.project=$name" --label com.docker.compose.service=postgres \
  -v "$name-primary-data:/var/lib/postgresql/18/docker"
docker exec -i -e LIVE_REPLICATION_PASSWORD "$name-primary" psql -q -U admin -d admin -v ON_ERROR_STOP=1 <<'SQL'
\getenv password LIVE_REPLICATION_PASSWORD
CREATE ROLE replicator WITH REPLICATION LOGIN PASSWORD :'password';
SQL
docker exec "$name-primary" sh -c \
  'echo "hostssl replication replicator all scram-sha-256" >>"$PGDATA/pg_hba.conf"'
docker kill -s HUP "$name-primary" >/dev/null
docker run --rm --pull never --network "$name" --user 999:999 -e PGPASSWORD -v "$name-tls:/etc/postgres-tls:ro" \
  -v "$name-data:/var/lib/postgresql" "$POSTGRES_IMAGE" \
  pg_basebackup -R -D /var/lib/postgresql/18/docker \
  -d "host=primary user=replicator application_name=machine_a sslmode=verify-ca sslrootcert=/etc/postgres-tls/peers.crt"
start standby -v "$name-data:/var/lib/postgresql"

# Docker's socket, so that the commands stop, read and start the primary.
docker create --pull never --name "$name-runner" --network "$name" -e LIVE_REPLICATION_PASSWORD \
  -e LIVE_PROJECT="$name" -e LIVE_CLUSTER="$name-primary-data" -v /var/run/docker.sock:/var/run/docker.sock \
  -v "$name-primary:/live/primary/run/fil-one/postgres" \
  -v "$name-standby:/live/standby/run/fil-one/postgres" \
  -v "$name-tls:/live/postgres-tls:ro" \
  "$RUNNER_IMAGE" /live.test -test.run TestLive -test.v >/dev/null
docker cp -q "$work/live.test" "$name-runner:/live.test"
docker start -a "$name-runner"
