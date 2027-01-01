#!/usr/bin/env bash
# Rejoin this machine's OpenBao to the node's store as a Raft non-voter, after
# another machine was promoted in its place.
#
# For the machine that led before a promotion. It still holds its old Raft
# store, in which it is the only voter: started on it, OpenBao takes leadership
# back within a minute and serves what it held when it stopped. Run as root on
# that machine, once the leader is up. It touches OpenBao alone, and starts and
# stops no app.
#
# It refuses, changing nothing, unless this machine is on the peer link, its
# OPENBAO_NODE_ID ends in its letter, its own OpenBao does not lead, and the
# machine to join answers as the leader on its pinned certificate, so the store
# is emptied only with a leader to copy it back from. A rejoin is the one moment
# a node id can change, so an id that predates the letters has to be committed
# under the lettered one first. Then, in order:
#   1. Disables the reconcile, snapshot and seal-token-renew timers. It never
#      re-enables them: whether reconcile may run here depends on the
#      machine's role, which the operator decides. The script ends by naming
#      the reconcile and seal-token-renew timers that are off, also when an
#      earlier run disabled them. Reconcile then sets the snapshot timer, which
#      is on only where OpenBao leads.
#   2. Stops OpenBao, and moves its store to
#      openbao-before-rejoin-<UTC timestamp> in the control directory.
#      Nothing is deleted; openbao-restore-cleanup.sh deletes it later.
#   3. Runs join-openbao.sh, which claims a seal token if none is on disk,
#      starts OpenBao on the empty store, joins the leader as a non-voter and
#      checks that with the root token it asks for.
#
# Safe to re-run. An OpenBao that runs here and names the machine to join as
# its leader follows that leader already, since the old store lists no other
# machine to follow: the script then skips to step 3, whose membership check
# runs again. Any other state goes through every step, and moves the store
# aside again; a store that has joined and does not answer is not one to keep.
#
# Usage:
#   scripts/host/rejoin-openbao.sh <letter of the machine to join>
#
# On staging/eu-central-3's machine a, after machine b was promoted:
#   scripts/host/rejoin-openbao.sh b
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

case "${1:-}" in
  -h | --help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0
    ;;
esac
[ "$#" -eq 1 ] || die "pass the letter of the machine to join, such as b"
[[ "$1" =~ ^[a-z]$ ]] || die "the machine to join is '$1'; pass its letter, such as b"
leader="$1"

filone_init

openbao_peer_link ||
  die "this machine is not on the OpenBao peer link: its machine.env sets no OPENBAO_ADDRESS"
[ "$leader" != "$FILONE_MACHINE" ] || die "this is machine $leader; name the machine to join"
[[ "$OPENBAO_NODE_ID" == *"-$FILONE_MACHINE" ]] ||
  die "this machine's OpenBao node id is $OPENBAO_NODE_ID, which does not end in -$FILONE_MACHINE.
       A rejoin is the one moment the id can change: commit the lettered id as OPENBAO_NODE_ID
       in machines/$FILONE_MACHINE/machine.env, bring this machine's checkout to that commit by
       hand, and run this again. A reconcile pass would start OpenBao on the old store."
! bao_is_active ||
  die "this machine's OpenBao is active. If machine $leader was promoted, this one has started
       on its old store and taken the leadership back: stop filone-reconcile.timer, then
       OpenBao with 'docker stop $FILONE_BAO_CONTAINER', and run this again once machine
       $leader leads. Otherwise this machine leads, and is not the one to rejoin."
leader_address="$(openbao_peers "$FILONE_NODE_DIR" "$FILONE_MACHINE" |
  sed -n "s/^$leader //p")"
[ -n "$leader_address" ] ||
  die "nodes/$FILONE_NODE/machines/$leader/machine.env sets no OPENBAO_ADDRESS, so machine $leader is not on the peer link"
leader_pin="$FILONE_NODE_DIR/machines/$leader/openbao.crt"
[ -r "$leader_pin" ] ||
  die "machine $leader has no committed certificate at $leader_pin"
leader_url="https://$leader_address:$FILONE_OPENBAO_API_PORT"
# sys/leader needs no token, and only is_self says the machine leads.
[ "$(curl -sS --max-time 10 --cacert "$leader_pin" "$leader_url/v1/sys/leader" |
  jq -r .is_self 2>/dev/null)" = true ] ||
  die "machine $leader's OpenBao at $leader_url does not answer as the leader. A rejoin empties
       this machine's store and copies the leader's, so it needs a leader: promote one first."

raft_dir="$FILONE_CONTROL_DIR/openbao"
aside_dir=""

echo "=== rejoin OpenBao ($FILONE_NODE, machine $FILONE_MACHINE to machine $leader) ==="

if [ "$(bao_leader_address)" = "$leader_url" ]; then
  echo "[1/3] and [2/3] Skipped: this machine's OpenBao follows machine $leader already"
else
  echo "[1/3] Pausing the timers"
  pause_node_timers
  [ -n "$PAUSED_TIMERS" ] || echo "  none was enabled"

  echo "[2/3] Stopping OpenBao and moving its store aside"
  if container_running "$FILONE_BAO_CONTAINER"; then
    echo "  stopping $FILONE_BAO_CONTAINER"
    docker stop "$FILONE_BAO_CONTAINER" >/dev/null || die "could not stop $FILONE_BAO_CONTAINER"
  fi
  # Before the store changes: from here until the join has been read back,
  # nothing says that what is on this disk is a non-voter's.
  remove_openbao_permit
  if [ -d "$raft_dir" ] && grep -q . < <(find "$raft_dir" -mindepth 1 -print -quit); then
    aside_dir="$FILONE_CONTROL_DIR/openbao-before-rejoin-$(date -u +%Y%m%dT%H%M%SZ)"
    move_bao_store_aside "$aside_dir"
    echo "  moved the old store to $aside_dir"
  else
    echo "  the store is empty"
  fi
fi

echo "[3/3] Joining machine $leader"
"$(dirname "$(readlink -f "$0")")/join-openbao.sh" "$leader" ||
  die "the join failed.${aside_dir:+ The old store is in $aside_dir.} Running this again
       is safe."

echo
echo "That Next line is for a new machine. A rejoined one has its platform already, and needs"
echo "provision-host-token.sh only if its host token lapsed: one lasts 72 hours without renewal."
disabled="$(disabled_node_timers)"
if [ -n "$disabled" ]; then
  echo
  echo "Not enabled on this machine: $disabled."
  echo "A rejoin disables the reconcile, snapshot and seal-token-renew timers and never enables"
  echo "them, and one may have been off before it. Once this machine's role allows it:"
  for timer in $disabled; do
    echo "  systemctl enable --now $timer"
  done
  echo "Reconcile enables $FILONE_SNAPSHOT_TIMER on the machine that leads; leave it off here."
fi
[ -z "$aside_dir" ] ||
  echo "The old store is in $aside_dir; openbao-restore-cleanup.sh deletes it once the
machine checks out."
