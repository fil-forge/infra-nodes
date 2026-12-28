#!/usr/bin/env bash
# Promote this machine's OpenBao to leader and only voter, after the machine
# that led it is lost.
#
# For a standby whose leader is gone: it still answers reads and transit
# operations from its own copy, and refuses every write until this has run. Run
# as root, on the standby, once the lost machine is known to be stopped. This
# script cannot see a leader that is running and cut off from this machine, and
# promoting next to one gives the node two stores. It also recovers either
# machine of a node with two voters, the state a switchover that stopped can
# leave, once the other one is stopped.
#
# The promotion is OpenBao's peers.json recovery: a file in the Raft directory
# names this machine as the only voter, and OpenBao rewrites its Raft
# configuration from it at the next start. A write the lost leader acknowledged
# and had not replicated yet is gone.
#
# What it does, in order:
#   1. Reads this machine's entry from the Raft configuration its own OpenBao
#      holds, and stops unless the entry is at the address machine.env gives.
#      The id and address in peers.json are that entry's, because OpenBao
#      accepts a file that quotes either wrongly and then never leads.
#   2. Renews the host token, a write, and stops when it succeeds: a leader is
#      working, and switchover-openbao.sh is how leadership moves from one.
#   3. Writes peers.json, owned as the Raft directory is, and restarts OpenBao.
#   4. Waits until this machine is active and the only voter.
#   5. Makes this machine a voter in autopilot's record too, which the recovery
#      leaves saying non-voter.
#
# It needs no root token: the host token reads the configuration and makes the
# change in step 5. It touches OpenBao alone, and starts no app and no timer.
#
# Safe to re-run. A machine that already leads as the only voter skips to
# step 5.
#
# Usage:
#   scripts/host/promote-openbao.sh
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

# How long a write may wait for a leader before this machine counts as having
# none. A leader that is frozen with its connections open holds a forwarded
# write for 20 to 30 seconds.
PROMOTE_LEADER_PROBE_TIMEOUT="${PROMOTE_LEADER_PROBE_TIMEOUT:-40s}"
# How long the restarted OpenBao may take to lead, in tries two seconds apart.
# The tests shorten them.
PROMOTE_TRIES="${PROMOTE_TRIES:-30}"
PROMOTE_RETRY_SECONDS="${PROMOTE_RETRY_SECONDS:-2}"

case "${1:-}" in
  "") ;;
  -h | --help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0
    ;;
  *) die "unknown option: $1" ;;
esac

filone_init
# bao() prefers BAO_TOKEN over the host token file, and every call here is the
# host token's.
unset BAO_TOKEN

openbao_peer_link ||
  die "this machine is not on the OpenBao peer link: its machine.env sets no OPENBAO_ADDRESS"
# A machine that went down between the steps below has neither the permit nor
# the active role, so its OpenBao stayed stopped. This run finishes the
# promotion, unless it is this machine that was replaced: its old store would
# take the leadership back.
if is_active_role_enforced && ! openbao_may_run; then
  while read -r letter address; do
    [ -z "$letter" ] || [ "$(peer_state "$letter" "$address")" != promoted ] ||
      die "machine $letter's OpenBao leads the node, so this machine was replaced. Bring it back with
       rejoin-openbao.sh $letter."
  done <<<"$(openbao_peers "$FILONE_NODE_DIR" "$FILONE_MACHINE")"
  echo "OpenBao is stopped, and this machine has neither the permit nor the active role: starting it"
  open_gate "$FILONE_OPENBAO_GATE"
  start_openbao
fi

bao_is_unsealed ||
  die "OpenBao is not running unsealed on this machine. A promotion rewrites the Raft
       configuration of a store OpenBao can open: 'docker logs $FILONE_BAO_CONTAINER' says
       why it is sealed or stopped."

own_address="$OPENBAO_ADDRESS:$FILONE_OPENBAO_CLUSTER_PORT"
raft_dir="$FILONE_CONTROL_DIR/openbao/raft"
peers_file="$raft_dir/peers.json"

echo "=== promote OpenBao ($FILONE_NODE, machine $FILONE_MACHINE) ==="

echo "[1/5] Reading this machine's entry in the Raft configuration"
configuration="$(raft_configuration)" ||
  die "could not read the Raft configuration with the host token. A token that lapsed
       cannot be renewed without a leader; the promotion then needs a new host token,
       which needs a leader."
recorded_address="$(jq -r --arg id "$OPENBAO_NODE_ID" \
  '.data.config.servers[] | select(.node_id == $id) | .address' <<<"$configuration")" ||
  die "cannot read the Raft configuration OpenBao returned"
[ -n "$recorded_address" ] ||
  die "the Raft configuration does not list $OPENBAO_NODE_ID, so this machine never joined
       under that id and cannot be promoted under it"
[ "$recorded_address" = "$own_address" ] ||
  die "the Raft configuration lists $OPENBAO_NODE_ID at $recorded_address, and
       machines/$FILONE_MACHINE/machine.env puts it at $own_address"
echo "  $OPENBAO_NODE_ID at $own_address"

if [ "$(raft_voters "$configuration")" = "$OPENBAO_NODE_ID" ] && bao_is_active; then
  echo "[2/5] to [4/5] Skipped: this machine already leads as the only voter"
else
  echo "[2/5] Checking that no leader answers a write"
  if BAO_CLIENT_TIMEOUT="$PROMOTE_LEADER_PROBE_TIMEOUT" BAO_MAX_RETRIES=0 \
    bao token renew >/dev/null 2>&1; then
    die "OpenBao accepted a write, so a leader is working and there is nothing to promote.
       To move leadership away from a working leader, run switchover-openbao.sh there."
  fi
  echo "  none within $PROMOTE_LEADER_PROBE_TIMEOUT"

  echo "[3/5] Writing $peers_file and restarting OpenBao"
  [ -d "$raft_dir" ] || die "$raft_dir is not a directory"
  # A reconcile pass may recreate the container; it waits on this lock.
  take_deploy_lock
  # Before the store makes this machine a voter: a crash from here on must not
  # bring up an OpenBao that leads on a machine without the active role.
  remove_openbao_permit
  # Owned as the Raft directory is. The image's entrypoint changes ownership
  # only on a store's first start, and OpenBao stays sealed on a file it cannot
  # read.
  read -r uid gid < <(stat -c '%u %g' "$raft_dir")
  jq -n --arg id "$OPENBAO_NODE_ID" --arg address "$own_address" \
    '[{id: $id, address: $address, non_voter: false}]' |
    install -o "$uid" -g "$gid" -m 0600 /dev/stdin "$peers_file" ||
    die "could not write $peers_file"
  docker restart "$FILONE_BAO_CONTAINER" >/dev/null ||
    die "could not restart $FILONE_BAO_CONTAINER; $peers_file is in place for its next start"

  echo "[4/5] Waiting for this machine to lead as the only voter"
  promoted=false
  for _ in $(seq 1 "$PROMOTE_TRIES"); do
    if bao_is_active && configuration="$(raft_configuration 2>/dev/null)" &&
      [ "$(raft_voters "$configuration")" = "$OPENBAO_NODE_ID" ]; then
      promoted=true
      break
    fi
    sleep "$PROMOTE_RETRY_SECONDS"
  done
  if [ "$promoted" != true ]; then
    # OpenBao deletes the file once it has rewritten the configuration from it.
    [ ! -e "$peers_file" ] ||
      die "OpenBao has not taken $peers_file: it is sealed or did not start.
       'docker logs $FILONE_BAO_CONTAINER' says which; a file it cannot read keeps it
       sealed until the file's owner or mode is fixed."
    die "OpenBao took $peers_file and this machine does not lead as the only voter.
       'docker logs $FILONE_BAO_CONTAINER' says why; 'not part of stable configuration'
       means the file named another id than the one OpenBao runs under."
  fi
  echo "  it does"
fi

echo "[5/5] Making this machine a voter in autopilot's record"
if output="$(bao operator raft promote "$OPENBAO_NODE_ID" 2>&1)"; then
  echo "  done"
elif [[ "$output" == *"is not a non-voter"* ]]; then
  echo "  it is one already"
elif [[ "$output" == *"Code: 403"* ]]; then
  die "this machine leads, and the host token may not correct autopilot's record: the
       filone-host policy in this store predates promotions. Run
       provision-host-token.sh, which writes the policy, and run this again."
else
  die "this machine leads, and autopilot's record could not be corrected: $output"
fi

# A run that skipped to step 5 leaves an earlier run's work to check.
sync_openbao_permit

echo
echo "=== machine $FILONE_MACHINE leads the node's OpenBao as its only voter ==="
while read -r letter _; do
  [ -n "$letter" ] || continue
  echo "Machine $letter must not start OpenBao on its old store. If it led before, it would take"
  echo "leadership back and serve what it held when it stopped. 'scripts/host/rejoin-openbao.sh $FILONE_MACHINE'"
  echo "on machine $letter brings it back as a non-voter."
done <<<"$(openbao_peers "$FILONE_NODE_DIR" "$FILONE_MACHINE")"
