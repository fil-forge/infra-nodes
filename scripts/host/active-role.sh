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
# resume and the claim refuse while the OpenBao of the node's other machine
# leads: that machine was promoted. When it gives no answer they go on, so run
# resume only once you know the other machine is not running the apps.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

usage() {
  sed -n '2,13s/^# \{0,1\}//p' "$0" >&2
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

# Whether the OpenBao of the node's other machine leads: true, false, or nothing
# when it gives no answer that says. sys/leader needs no token, and the
# connection is trusted on the peer's committed certificate alone. Only is_self
# counts: a follower goes on naming a leader that has died.
peer_leads() { # peer_leads <letter> <address>
  local pin="$FILONE_NODE_DIR/machines/$1/openbao.crt" answer
  answer="$(curl -sS --connect-timeout 2 --max-time 5 --cacert "$pin" \
    "https://$2:$FILONE_OPENBAO_API_PORT/v1/sys/leader" 2>/dev/null)" || return 0
  python3 -c '
import json, sys

try:
    leads = json.load(sys.stdin)["is_self"]
except (ValueError, KeyError, TypeError):
    leads = None
if isinstance(leads, bool):
    print(str(leads).lower())
' <<<"$answer"
}

# Why this machine may not take the active role, or nothing when it may. The
# disk has to show a primary's cluster: one that exists and holds no
# standby.signal, which a replica has until it is promoted. A machine that comes
# back after a failover still has such a cluster, so the node's other machine is
# asked as well: a promotion makes its OpenBao the leader before anything else.
# A peer that does not answer is no refusal, since it may be the machine that was
# lost; a note on stderr says so. A check that fails is a refusal too. Call it through require_claimable or capture its status:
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
  [ ! -e "$cluster/standby.signal" ] || {
    echo "the Postgres cluster in $cluster holds standby.signal, so it is a replica"
    return
  }
  local letter address leads
  while read -r letter address; do
    [ -n "$letter" ] || continue
    leads="$(peer_leads "$letter" "$address")"
    case "$leads" in
      true)
        echo "machine $letter's OpenBao leads the node, so machine $letter was promoted"
        return
        ;;
      false) ;;
      *)
        echo "NOTE: machine $letter's OpenBao does not say whether it leads. Make sure machine $letter is not running the apps." >&2
        ;;
    esac
  done <<<"$(openbao_peers "$FILONE_NODE_DIR" "${FILONE_MACHINE:-}")"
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
  open_apps_gate
  echo "opened the apps gate; reconcile starts the apps"
  # --no-block: reconcile asks machine_is_active, which is true only once this
  # unit has finished starting.
  systemctl start --no-block filone-reconcile.service
}

release() {
  release_apps
  echo "closed the apps gate"
}

resume() {
  filone_init
  is_active_role_enforced || die "FILONE_ACTIVE_ROLE is not true in /etc/fil-one/node.conf"
  if machine_is_active; then
    echo "this machine already holds the active role"
    return
  fi
  require_claimable
  # A restarted OpenBao takes 15 to 30 seconds to elect its leader, and the pass
  # that the claim starts fails without one, to be retried only after a minute.
  # An OpenBao that is not running is that pass's to start.
  if container_running "$FILONE_BAO_CONTAINER"; then
    wait_for_bao_active ||
      die "this machine's OpenBao has no leader, so the apps could not be deployed.
       'docker logs $FILONE_BAO_CONTAINER' says why."
  fi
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
