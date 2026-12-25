#!/usr/bin/env bash
# Take, give up or show the active role on a machine whose node.conf sets
# FILONE_ACTIVE_ROLE=true. docs/decisions/2026-12-active-role.md says what the
# role is.
#
#   active-role.sh status      say whether this machine holds the role, and why not
#   active-role.sh stand-down  give the role up, and keep it given up
#   active-role.sh resume      take the role, also after stand-down
#
# The units and reconcile run the others; not for operators:
#
#   active-role.sh boot        filone-gates.service: open a non-voter's gate
#   active-role.sh reclaim     reconcile: resume, once the peer says it was not promoted
#   active-role.sh claim       filone-claim.service's ExecStart
#   active-role.sh release     filone-claim.service's ExecStop
#
# A machine never takes the role while the OpenBao of the node's other machine
# leads: that machine was promoted. When it gives no answer, only resume goes
# on, so run resume only once you know the other machine is not running the
# apps.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

usage() {
  sed -n '2,19s/^# \{0,1\}//p' "$0" >&2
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

# Written by stand-down and removed by resume. While it exists the machine does
# not take the role, whatever its peer says.
stand_down_record() {
  printf '%s' "$FILONE_CONTROL_DIR/active-role-stood-down"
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
  [ ! -e "$(stand_down_record)" ] || {
    echo "an operator stood this machine down; 'active-role.sh resume' takes the role again"
    return
  }
  ! has_openbao_permit || {
    echo "this machine's OpenBao is a non-voter, so this machine is a standby; promote-openbao.sh is the first step of making it active"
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
  local letter address
  while read -r letter address; do
    [ -n "$letter" ] || continue
    case "$(peer_state "$letter" "$address")" in
      promoted)
        echo "machine $letter's OpenBao leads the node, so machine $letter was promoted"
        return
        ;;
      not-promoted) ;;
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

# A running OpenBao is left alone, unless its container has no gate: that one
# would start at every boot, so it is recreated with the gate.
start_gated_openbao() {
  open_gate "$FILONE_OPENBAO_GATE"
  if ! container_running "$FILONE_BAO_CONTAINER" ||
    ! binds_gate "$FILONE_BAO_CONTAINER" "$FILONE_OPENBAO_GATE"; then
    start_openbao
  fi
  # A restarted OpenBao takes 15 to 30 seconds to elect its leader, and the
  # apps cannot be deployed without one.
  wait_for_bao_active ||
    die "this machine's OpenBao has no leader, so the apps could not be deployed.
       'docker logs $FILONE_BAO_CONTAINER' says why."
}

claim() {
  filone_init
  # A switchover makes this machine's OpenBao the leader from the other one, so
  # its permit may be out of date.
  sync_openbao_permit
  require_claimable
  start_gated_openbao
  fence_blob_sync
  record_claim
  open_gate "$FILONE_APPS_GATE"
  echo "opened the apps gate; reconcile starts the apps"
  # The value is named: the target is still activating.
  stamp_active_role 1 || echo "WARNING: could not write the role gauge" >&2
  # --no-block: reconcile asks machine_is_active, which is true only once this
  # unit has finished starting.
  systemctl start --no-block filone-reconcile.service
}

# Runs at every clean shutdown too, when the control volume may be gone: the
# apps need none of it, and OpenBao stops unless the permit can be read.
release() {
  echo "closing the apps gate"
  release_apps
  # The value is named: the target is still deactivating. A shutdown may leave no
  # configuration to read, which must not fail the release.
  (filone_init && stamp_active_role 0) 2>/dev/null ||
    echo "WARNING: could not write the role gauge" >&2
  if (filone_init && has_openbao_permit) 2>/dev/null; then
    echo "OpenBao is a non-voter and goes on running"
    return
  fi
  echo "closing OpenBao's gate"
  rm -f "$FILONE_OPENBAO_GATE"
  if container_running "$FILONE_BAO_CONTAINER"; then
    echo "  stopping $FILONE_BAO_CONTAINER"
    docker stop "$FILONE_BAO_CONTAINER" >/dev/null || die "could not stop $FILONE_BAO_CONTAINER"
  fi
}

# filone-gates.service runs this after it has emptied the gate directory. A
# non-voter's OpenBao may start with Docker; every other gate stays closed.
boot() {
  filone_init
  if is_active_role_enforced && has_openbao_permit; then
    open_gate "$FILONE_OPENBAO_GATE"
    echo "opened OpenBao's gate: this machine's member is a non-voter"
  else
    echo "every gate stays closed"
  fi
}

resume() {
  filone_init
  is_active_role_enforced || die "FILONE_ACTIVE_ROLE is not true in /etc/fil-one/node.conf"
  if machine_is_active; then
    echo "this machine already holds the active role"
    return
  fi
  rm -f "$(stand_down_record)"
  sync_openbao_permit
  require_claimable
  systemctl start "$FILONE_ACTIVE_TARGET"
  echo "this machine holds the active role"
}

# The record first, so that a crash in between leaves a machine that does not
# take the role back.
stand_down() {
  filone_init
  is_active_role_enforced || die "FILONE_ACTIVE_ROLE is not true in /etc/fil-one/node.conf"
  date -u +%Y-%m-%dT%H:%M:%SZ >"$(stand_down_record)"
  sync "$(stand_down_record)" "$FILONE_CONTROL_DIR"
  # The claim is named too: stopping the target alone returns while the claim's
  # release is still stopping the apps and OpenBao.
  systemctl stop "$FILONE_ACTIVE_TARGET" filone-claim.service
  echo "this machine stood down; 'active-role.sh resume' takes the role again"
}

# What reconcile does on every pass of a machine without the role: take it back
# when this machine was active last and every other machine says it does not
# lead. A machine that gives no answer may be the one that leads, so silence is
# a reason to wait, not to go on as resume does.
reclaim() {
  filone_init
  if ! is_active_role_enforced || machine_is_active; then return 0; fi
  local refusal letter address
  refusal="$(claim_refusal 2>/dev/null)" || die "could not check whether this machine may take the active role"
  if [ -n "$refusal" ]; then
    echo "  not taking the active role: $refusal"
    return 0
  fi
  while read -r letter address; do
    [ -n "$letter" ] || continue
    if [ "$(peer_state "$letter" "$address")" != not-promoted ]; then
      echo "  not taking the active role back: machine $letter's OpenBao does not say whether it was promoted"
      return 0
    fi
  done <<<"$(openbao_peers "$FILONE_NODE_DIR" "${FILONE_MACHINE:-}")"
  echo "  no other machine leads, so this machine takes the active role back"
  systemctl start "$FILONE_ACTIVE_TARGET" ||
    die "could not take the active role back; 'journalctl -u filone-claim.service' says why"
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
  if [ -e "$FILONE_OPENBAO_GATE" ]; then echo "OpenBao gate: open"; else echo "OpenBao gate: closed"; fi
}

case "${1:-}" in
  claim) claim ;;
  release) release ;;
  resume) resume ;;
  stand-down) stand_down ;;
  reclaim) reclaim ;;
  boot) boot ;;
  status) status ;;
  *) usage ;;
esac
