#!/usr/bin/env bash
# Hand the leadership of the node's OpenBao from this machine to another one,
# which becomes the only Raft voter.
#
# For a planned move, with both machines up. Interactive and run as root on the
# machine whose OpenBao leads. When the leader is lost, promote-openbao.sh on
# the standby is the tool instead.
#
# What it does, in order:
#   1. Asks for the node's root token, which changing who votes and stepping
#      down both need.
#   2. Stops when the Raft configuration lists a member at another address than
#      its machine's, or when autopilot does not report the other machine as a
#      healthy non-voter. Then makes it a voter and waits until the Raft
#      configuration says so. With one voter, a leader that steps down gets its
#      leadership back.
#   3. Steps down and waits until the other machine is active. Should this
#      machine take the leadership back, it steps down again, three times at
#      most, and then makes the other machine a non-voter again and stops.
#   4. Makes this machine a non-voter and waits until the other machine is the
#      only voter.
#
# Between steps 2 and 4 the node has two voters, and its OpenBao needs both
# machines: losing either one stops every write. So when the leadership does
# not move, the script makes the other machine a non-voter again. It stops with
# two voters only when OpenBao refuses a change or does not apply it, and the
# message then says so and what to run. Rarely, no machine becomes active after
# the step-down; nothing can be changed then, so it stops and says what to
# restart before the next run. When the other machine votes and does not answer,
# no restart helps: the script says so and names promote-openbao.sh.
#
# Reads and transit operations go on throughout, on both machines. Writes fail
# for a second or two around the step-down. It touches OpenBao alone, and
# starts or stops no app and no timer.
#
# Safe to re-run from wherever an earlier run stopped: it reads who leads and
# who votes, and does only the steps still missing.
#
# Usage:
#   scripts/host/switchover-openbao.sh <letter of the machine to hand over to>
#
# On staging/eu-central-3's machine a, to hand over to machine b:
#   scripts/host/switchover-openbao.sh b
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

# How long each wait may last, in tries two seconds apart: for autopilot to
# change who votes, which it does within ten seconds, and for the other machine
# to become active, which takes one or two. The tests shorten them.
SWITCHOVER_TRIES="${SWITCHOVER_TRIES:-30}"
SWITCHOVER_RETRY_SECONDS="${SWITCHOVER_RETRY_SECONDS:-2}"
SWITCHOVER_STEP_DOWNS=3

case "${1:-}" in
  -h | --help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0
    ;;
esac
[ "$#" -eq 1 ] || die "pass the letter of the machine to hand over to, such as b"
[[ "$1" =~ ^[a-z]$ ]] || die "the machine to hand over to is '$1'; pass its letter, such as b"
target="$1"

filone_init

openbao_peer_link ||
  die "this machine is not on the OpenBao peer link: its machine.env sets no OPENBAO_ADDRESS"
[ "$target" != "$FILONE_MACHINE" ] || die "this is machine $target; name the machine to hand over to"
target_id="$(machine_setting "$FILONE_NODE_DIR" "$target" OPENBAO_NODE_ID)"
target_address="$(machine_setting "$FILONE_NODE_DIR" "$target" OPENBAO_ADDRESS)"
[ -n "$target_id" ] && [ -n "$target_address" ] ||
  die "nodes/$FILONE_NODE/machines/$target/machine.env sets no OPENBAO_NODE_ID and
       OPENBAO_ADDRESS, so machine $target is not on the peer link"
# What sys/leader names once machine $target is active: its BAO_API_ADDR.
target_api="https://$target_address:$FILONE_OPENBAO_API_PORT"

# Stop when a member of a Raft configuration is not recorded at its machine's
# address. Once the other machine votes, it sends this one's votes and log
# entries to the recorded address, and when they do not arrive the node has two
# voters and no leader. This machine's own entry comes last, because the
# promotion that corrects it needs the other machine's to be right.
require_recorded_addresses() { # require_recorded_addresses <configuration JSON>
  local members id address letter machine_address found own="" fix
  local stop="stop filone-reconcile.timer, then
       OpenBao with 'docker stop $FILONE_BAO_CONTAINER'"
  local -A letters=() addresses=()
  while read -r letter machine_address; do
    [ -n "$letter" ] || continue
    id="$(machine_setting "$FILONE_NODE_DIR" "$letter" OPENBAO_NODE_ID)"
    [ -n "$id" ] || continue
    letters[$id]="$letter" addresses[$id]="$machine_address:$FILONE_OPENBAO_CLUSTER_PORT"
  done <<<"$(openbao_peers "$FILONE_NODE_DIR" "$FILONE_MACHINE")"
  letters[$OPENBAO_NODE_ID]="$FILONE_MACHINE"
  addresses[$OPENBAO_NODE_ID]="$OPENBAO_ADDRESS:$FILONE_OPENBAO_CLUSTER_PORT"

  members="$(jq -r '.data.config.servers[] | "\(.node_id) \(.address)"' <<<"$1")" ||
    die "cannot read the Raft configuration OpenBao returned"
  while read -r id address; do
    [ "$address" != "${addresses[$id]:-}" ] || continue
    letter="${letters[$id]:-}"
    found="the Raft configuration lists $id at $address, and"
    if [ -z "$letter" ]; then
      found+=" no
       machine.env gives that id"
      fix="If a machine still runs under that id, it has to rejoin under its
       own. Otherwise 'bao operator raft remove-peer $id' under the root token removes it."
    else
      found+="
       machines/$letter/machine.env puts it at ${addresses[$id]}"
      fix="Only a rejoin on an empty store corrects that. On
       machine $letter, $stop, and
       run 'rejoin-openbao.sh $FILONE_MACHINE' there."
    fi
    if [ "$letter" = "$FILONE_MACHINE" ]; then
      own="$found"
      continue
    fi
    die "$found, so a switchover could leave
       the node with two voters and no leader. Nothing was changed.
       $fix"
  done <<<"$members"
  [ -z "$own" ] ||
    die "$own, so a switchover could leave
       the node with two voters and no leader. Nothing was changed.
       Only a rejoin on an empty store corrects that, and it needs machine $target to
       lead. Here, $stop.
       Then promote machine $target with promote-openbao.sh unless it leads already, and run
       'rejoin-openbao.sh $target' here."
}

# Whether a member votes, in the Raft configuration as it is now: true, false,
# or nothing for a member the configuration does not list.
votes() { # votes <node id>
  local configuration
  configuration="$(raft_configuration 2>/dev/null)" || return 0
  jq -r --arg id "$1" '.data.config.servers[] | select(.node_id == $id) | .voter' <<<"$configuration"
}

# Wait until a member votes, or no longer does.
wait_for_vote() { # wait_for_vote <node id> <true|false>
  for _ in $(seq 1 "$SWITCHOVER_TRIES"); do
    [ "$(votes "$1")" != "$2" ] || return 0
    sleep "$SWITCHOVER_RETRY_SECONDS"
  done
  return 1
}

# Change whether a member votes, and wait until the configuration shows it.
# OpenBao answers at once and autopilot applies the change seconds later, so a
# second request in between is refused as done already; that refusal counts as
# accepted.
set_vote() { # set_vote <promote|demote> <node id>
  local output expected=true
  [ "$1" = promote ] || expected=false
  output="$(bao operator raft "$1" "$2" 2>&1)" ||
    [[ "$output" == *"is not a non-voter"* || "$output" == *"is already a non-voter"* ]] ||
    die "OpenBao refused to $1 $2: $output"
  wait_for_vote "$2" "$expected"
}

echo "=== switch over OpenBao ($FILONE_NODE, machine $FILONE_MACHINE to machine $target) ==="

echo "[1/4] The root token"
echo "  paste the node's root token from 1Password (not echoed):"
read -rsp "root token: " root_token
echo
[ -n "$root_token" ] || die "no root token given"
BAO_TOKEN="$root_token"
export BAO_TOKEN
unset root_token

configuration="$(raft_configuration)" ||
  die "could not read the Raft configuration with that token"
[ -n "$(votes "$target_id")" ] ||
  die "the Raft configuration does not list $target_id. join-openbao.sh on machine $target
       joins it."
require_recorded_addresses "$configuration"

# A reconcile pass may recreate the container; it waits on this lock.
take_deploy_lock

if [ "$(bao_leader_address)" = "$target_api" ]; then
  echo "[2/4] and [3/4] Skipped: machine $target is active already"
elif ! bao_is_active; then
  if [ "$(votes "$target_id")" = true ] && [ -z "$(peer_state "$target" "$target_address")" ]; then
    die "neither this machine nor machine $target is the active OpenBao, and machine $target, which
       votes, gives no answer this machine can use. While its OpenBao is down there is no
       quorum, and no restart here brings a leader back. Once you know that machine $target's
       OpenBao is stopped and stays stopped, run 'scripts/host/promote-openbao.sh' on this
       machine, which makes it the leader and only voter. Machine $target then needs a rejoin."
  fi
  die "neither this machine nor machine $target is the active OpenBao, so nothing can be
       changed. 'docker logs $FILONE_BAO_CONTAINER' on each machine says which one is the
       Raft leader: restart OpenBao on that one with 'docker restart $FILONE_BAO_CONTAINER',
       and run this again here."
else
  if [ "$(votes "$target_id")" = true ]; then
    echo "[2/4] Machine $target votes already"
  else
    echo "[2/4] Making machine $target a voter"
    healthy="$(bao read -format=json sys/storage/raft/autopilot/state </dev/null |
      jq -r --arg id "$target_id" '.data.servers[$id].healthy')" ||
      die "could not read autopilot's state"
    [ "$healthy" = true ] ||
      die "autopilot does not report $target_id as healthy, so machine $target may be behind
       or unreachable. 'bao operator raft autopilot state' on this machine says more."
    set_vote promote "$target_id" ||
      die "machine $target is still a non-voter. Nothing else was changed: this machine leads
       as the only voter. Run this again."
  fi

  echo "[3/4] Stepping down"
  attempt=0
  while :; do
    attempt=$((attempt + 1))
    bao operator step-down >/dev/null ||
      die "OpenBao refused the step-down, and machine $target votes already:
       the node has two voters. Run this again."
    outcome=nobody
    for _ in $(seq 1 "$SWITCHOVER_TRIES"); do
      # Before the first look as well: this machine gives up at once, and the
      # other needs a second or two.
      sleep "$SWITCHOVER_RETRY_SECONDS"
      if [ "$(bao_leader_address)" = "$target_api" ]; then
        outcome=handed-over
        break
      elif bao_is_active; then
        outcome=kept
        break
      fi
    done
    case "$outcome" in
      handed-over) break ;;
      kept)
        [ "$attempt" -ge "$SWITCHOVER_STEP_DOWNS" ] || {
          echo "  this machine took the leadership back; stepping down again"
          continue
        }
        set_vote demote "$target_id" ||
          die "this machine kept the leadership after $attempt step-downs, and machine $target
       is still a voter: the node has two voters. Run
       'bao operator raft demote $target_id' on this machine under the root token."
        die "this machine kept the leadership after $attempt step-downs. Machine $target is a
       non-voter again, so the node is as it was."
        ;;
      nobody)
        die "no machine became active after the step-down, and the node has two voters, so
       every write fails and nothing can be changed. 'docker logs $FILONE_BAO_CONTAINER'
       on each machine says which one is the Raft leader: restart OpenBao on that one
       with 'docker restart $FILONE_BAO_CONTAINER', and run this again here. It goes on
       from whichever machine is active by then."
        ;;
    esac
  done
  echo "  machine $target is active"
fi

if [ "$(votes "$OPENBAO_NODE_ID")" = true ]; then
  echo "[4/4] Making this machine a non-voter"
  set_vote demote "$OPENBAO_NODE_ID" ||
    die "this machine is still a voter, so the node has two voters. Run this again."
else
  echo "[4/4] This machine is a non-voter already"
fi

configuration="$(raft_configuration)" || die "could not read the Raft configuration"
voters="$(raft_voters "$configuration")"
# This machine is a non-voter now. The other one drops its permit when it takes
# the active role, or on its next reconcile pass.
sync_openbao_permit
unset BAO_TOKEN
[ "$voters" = "$target_id" ] ||
  die "the Raft voters are '$voters', and only $target_id should vote. 'bao operator raft
       list-peers' shows the configuration."

echo
echo "=== machine $target leads the node's OpenBao as its only voter ==="
echo "This machine replicates the store as a non-voter. It needs no rejoin."
