#!/usr/bin/env bash
# Take, give up or show the active role on a machine whose node.conf sets
# FILONE_ACTIVE_ROLE=true. docs/decisions/2026-12-active-role.md says what the
# role is.
#
#   active-role.sh resume    start filone-active.target, which runs the claim
#   active-role.sh status    say whether this machine holds the role, and why not
#   active-role.sh claim     filone-claim.service's ExecStart; not for operators
#   active-role.sh release   filone-claim.service's ExecStop; not for operators
#
# Run resume only on the machine that was active last, once you know the other
# machine is not running the apps: nothing here asks it yet.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

usage() {
  sed -n '2,12s/^# \{0,1\}//p' "$0" >&2
  exit 2
}

# The data directory of this machine's Postgres cluster: the host path the
# platform's compose.yml binds at /var/lib/postgresql, where the image keeps
# its cluster under <major>/docker.
postgres_cluster_dir() {
  local definition source
  definition="$(project_definition platform)" ||
    die "could not read nodes/$FILONE_NODE/platform/compose.yml"
  source="$(python3 -c '
import json, sys

for volume in json.load(sys.stdin)["services"].get("postgres", {}).get("volumes", []):
    if volume.get("target") == "/var/lib/postgresql":
        print(volume["source"])
' <<<"$definition")"
  [ -n "$source" ] || die "Postgres binds no host directory at /var/lib/postgresql"
  shopt -s nullglob
  local versions=("$source"/*/docker/PG_VERSION)
  shopt -u nullglob
  [ "${#versions[@]}" -eq 1 ] ||
    die "expected one Postgres cluster under $source, found ${#versions[@]}"
  dirname "${versions[0]}"
}

# Why this machine may not take the active role, or nothing when it may. The
# disk has to show a primary's cluster: one that exists and holds no
# standby.signal, which a replica has until it is promoted. A check that fails
# is a refusal too. Call it through require_claimable or capture its status:
# set -e does not reach into a command substitution, so a die in there would
# otherwise leave the refusal empty.
claim_refusal() {
  is_active_role_enforced || {
    echo "FILONE_ACTIVE_ROLE is not true in /etc/fil-one/node.conf"
    return
  }
  machine_runs_postgres || {
    echo "this machine runs without Postgres (FILONE_POSTGRES=false)"
    return
  }
  local cluster
  cluster="$(postgres_cluster_dir 2>&1)" || {
    echo "${cluster#ERROR: }"
    return
  }
  [ ! -e "$cluster/standby.signal" ] ||
    echo "the Postgres cluster in $cluster holds standby.signal, so it is a replica"
}

# Stop unless this machine may take the active role.
require_claimable() {
  local refusal
  refusal="$(claim_refusal)" || die "could not check whether this machine may take the active role"
  [ -z "$refusal" ] || die "refusing the active role: $refusal"
}

claim() {
  filone_init
  require_claimable
  install -d -m 0700 -o root -g root "$FILONE_GATE_DIR"
  : >"$FILONE_APPS_GATE"
  echo "opened the apps gate; reconcile starts the apps"
  # --no-block: reconcile asks machine_is_active, which is true only once this
  # unit has finished starting.
  systemctl start --no-block filone-reconcile.service
}

# The gate first, so nothing can start an app again while they are stopped.
# Every container of the apps project, Ingot first, since it writes through to
# the Piris.
release() {
  rm -f "$FILONE_APPS_GATE"
  echo "closed the apps gate"
  local containers container
  containers="$(docker ps --filter label=com.docker.compose.project=filone-apps \
    --format '{{.Names}}')" || die "could not list the filone-apps containers"
  for container in $(grep -x filone-ingot <<<"$containers" || true) \
    $(grep -vx filone-ingot <<<"$containers" || true); do
    echo "  stopping $container"
    docker stop "$container" >/dev/null || die "could not stop $container"
  done
}

resume() {
  filone_init
  is_active_role_enforced || die "FILONE_ACTIVE_ROLE is not true in /etc/fil-one/node.conf"
  if machine_is_active; then
    echo "this machine already holds the active role"
    return
  fi
  require_claimable
  systemctl start "$FILONE_ACTIVE_TARGET"
  echo "this machine holds the active role"
}

status() {
  filone_init
  if ! is_active_role_enforced; then
    echo "the active role is off on this machine: FILONE_ACTIVE_ROLE is not true in /etc/fil-one/node.conf"
    return
  fi
  if machine_is_active; then
    echo "this machine holds the active role"
  else
    echo "this machine does not hold the active role"
    local refusal
    refusal="$(claim_refusal)" || refusal="the check failed"
    if [ -n "$refusal" ]; then
      echo "and may not take it: $refusal"
    else
      echo "and may take it with 'active-role.sh resume'"
    fi
  fi
  if [ -e "$FILONE_APPS_GATE" ]; then echo "apps gate: open"; else echo "apps gate: closed"; fi
}

case "${1:-}" in
  claim) claim ;;
  release) release ;;
  resume) resume ;;
  status) status ;;
  *) usage ;;
esac
