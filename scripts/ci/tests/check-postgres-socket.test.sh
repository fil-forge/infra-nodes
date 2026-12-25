#!/usr/bin/env bash
# Tests for scripts/ci/check-postgres-socket.sh, run from any machine:
#
#   scripts/ci/tests/check-postgres-socket.test.sh
#
# Each case changes one thing in a rendering that passes, as `docker compose
# config --format json` prints it, and reads the check's exit status and what it
# says.
#
# Plain bash and jq, written for the bash 3.2 macOS ships as well as for a
# current one.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
CHECK="$HERE/../check-postgres-socket.sh"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/check-postgres-socket-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

failures=0

PLATFORM='{name: "filone-platform", services: {
  postgres: {
    command: ["postgres", "-c", "shared_buffers=8GB", "-c", "unix_socket_permissions=0700"],
    volumes: [{type: "bind", source: "/run/fil-one/postgres", target: "/var/run/postgresql"}]},
  other: {volumes: [{type: "bind", source: "/any", target: "/any"}]}}}'

cases=(
  "a Postgres that binds the socket and keeps it to its own user|.|0|"
  "a platform without Postgres|del(.services.postgres)|0|"
  "Alloy's bind of the whole host|.services.other.volumes[0].source = \"/\"|0|"
  "another directory beside the socket's|.services.other.volumes[0].source = \"/run/fil-one/postgres-other\"|0|"
  "another service that binds the socket's directory|.services.other.volumes[0].source = \"/run/fil-one/postgres\"|1|other: "
  "another service that binds the socket itself|.services.other.volumes[0].source = \"/run/fil-one/postgres/.s.PGSQL.5432\"|1|other: "
  "another service that binds a directory above it|.services.other.volumes[0].source = \"/run/fil-one\"|1|other: "
  "another service that binds /run by its other name|.services.other.volumes[0].source = \"/var/run\"|1|other: "
  "another service that binds a directory above it by that name|.services.other.volumes[0].source = \"/var/run/fil-one\"|1|other: "
  "another service that binds the directory by that name|.services.other.volumes[0].source = \"/var/run/fil-one/postgres\"|1|other: "
  "another service that binds it with a slash at the end|.services.other.volumes[0].source = \"/run/fil-one/\"|1|other: "
  "Docker's own socket by its usual name|.services.other.volumes[0].source = \"/var/run/docker.sock\"|0|"
  "a volume that is the socket's directory|.volumes.any = {driver_opts: {type: \"none\", o: \"bind\", device: \"/run/fil-one/postgres\"}}|1|volume any: "
  "a volume that is a directory above it|.volumes.any = {driver_opts: {type: \"none\", o: \"bind\", device: \"/var/run/fil-one\"}}|1|volume any: "
  "a volume that is the whole host|.volumes.any = {driver_opts: {type: \"none\", o: \"bind\", device: \"/\"}}|1|volume any: "
  "a volume that is another directory|.volumes.any = {driver_opts: {type: \"none\", o: \"bind\", device: \"/any\"}}|0|"
  "a volume of Docker's own|.volumes.any = {name: \"any\"}|0|"
  "another service that takes a container's mounts|.services.other.volumes_from = [\"container:filone-platform-postgres-1:ro\"]|1|other: "
  "another service that takes Postgres's mounts|.services.other.volumes_from = [\"postgres:ro\"]|1|other: "
  "a service named postgres of another project|.name = \"filone-apps\"|1|postgres: "
  "a Postgres without the setting|.services.postgres.command = [\"postgres\"]|1|unix_socket_permissions=0700"
  "a Postgres without a command|del(.services.postgres.command)|1|unix_socket_permissions=0700"
  "a Postgres that opens the socket to every user|.services.postgres.command[4] = \"unix_socket_permissions=0777\"|1|unix_socket_permissions=0700"
  "a Postgres that sets it again to something else|.services.postgres.command += [\"-c\", \"unix_socket_permissions=0777\"]|1|unix_socket_permissions=0700"
  "a Postgres that does not bind the socket's directory|.services.postgres.volumes = []|1|/var/run/postgresql"
  "a Postgres that binds it somewhere else|.services.postgres.volumes[0].target = \"/any\"|1|/var/run/postgresql"
)
for entry in "${cases[@]}"; do
  IFS='|' read -r description change expected message <<<"$entry"
  status=0
  jq -n "$PLATFORM | $change" | "$CHECK" 2>"$WORK/stderr" || status=$?
  if [ "$status" -eq "$expected" ] && { [ -z "$message" ] || grep -qF -- "$message" "$WORK/stderr"; }; then
    printf '  ok   %s\n' "$description exits $expected${message:+, saying: $message}"
  else
    printf '  FAIL %s\n' "$description: exit $status, said: $(cat "$WORK/stderr")"
    failures=$((failures + 1))
  fi
done

[ "$failures" -eq 0 ] || { echo "$failures failed" >&2; exit 1; }
echo "all passed"
