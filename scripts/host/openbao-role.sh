#!/usr/bin/env bash
# Move the Raft leadership of a node's OpenBao between its two machines.
#
#   openbao-role.sh promote              on the standby, after the leader is lost
#   openbao-role.sh switchover <letter>  on the leader, with both machines up
#   openbao-role.sh rejoin <letter>      on the machine that led before, after a promotion
#
# Run as root. It touches OpenBao alone, and starts or stops no app. Every
# subcommand is safe to re-run.
#
# --- promote -------------------------------------------------------------------
#
# Makes this machine's OpenBao the leader and only voter, after the machine that
# led it is lost.
#
# For a standby whose leader is gone: it still answers reads and transit
# operations from its own copy, and refuses every write until this has run. Run
# it on the standby, once the lost machine is known to be stopped. It cannot see
# a leader that is running and cut off from this machine, and promoting next to
# one gives the node two stores.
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
#      working, and switchover is how leadership moves from one.
#   3. Writes peers.json, owned as the Raft directory is, and restarts OpenBao.
#   4. Waits until this machine is active and the only voter.
#   5. Makes this machine a voter in autopilot's record too, which the recovery
#      leaves saying non-voter.
#
# It needs no root token: the host token reads the configuration and makes the
# change in step 5. It starts no timer.
#
# On a re-run, a machine that already leads as the only voter skips to step 5.
#
# --- switchover ----------------------------------------------------------------
#
# Hands the leadership from this machine's OpenBao to another machine's, which
# becomes the only Raft voter.
#
# For a planned move, with both machines up. Interactive, and run on the machine
# whose OpenBao leads. When the leader is lost, promote on the standby is the
# tool instead.
#
# What it does, in order:
#   1. Asks for the node's root token, which changing who votes and stepping
#      down both need.
#   2. Stops unless autopilot reports the other machine as a healthy
#      non-voter, then makes it a voter and waits until the Raft configuration
#      says so. With one voter, a leader that steps down gets its leadership
#      back.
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
# restart before the next run.
#
# Reads and transit operations go on throughout, on both machines. Writes fail
# for a second or two around the step-down. It starts or stops no timer.
#
# A re-run goes on from wherever an earlier run stopped: it reads who leads and
# who votes, and does only the steps still missing.
#
# --- rejoin --------------------------------------------------------------------
#
# Rejoins this machine's OpenBao to the node's store as a Raft non-voter, after
# another machine was promoted in its place.
#
# For the machine that led before a promotion. It still holds its old Raft
# store, in which it is the only voter: started on it, OpenBao takes leadership
# back within a minute and serves what it held when it stopped. Run it on that
# machine, once the leader is up.
#
# It refuses, changing nothing, unless this machine is on the peer link, its
# OPENBAO_NODE_ID ends in its letter, its own OpenBao does not lead, and the
# machine to join answers as the leader on its pinned certificate, so the store
# is emptied only with a leader to copy it back from. A rejoin is the one moment
# a node id can change, so an id that predates the letters has to be committed
# under the lettered one first. Then, in order:
#   1. Disables the reconcile, snapshot and seal-token-renew timers. It never
#      re-enables them: whether reconcile may run here depends on the
#      machine's role, which the operator decides.
#   2. Stops OpenBao, and moves its store to
#      openbao-before-rejoin-<UTC timestamp> in the control directory.
#      Nothing is deleted; openbao-restore-cleanup.sh deletes it later.
#   3. Runs join-openbao.sh, which claims a seal token if none is on disk,
#      starts OpenBao on the empty store, joins the leader as a non-voter and
#      checks that with the root token it asks for.
#
# On a re-run, an OpenBao that runs here and names the machine to join as its
# leader follows that leader already, since the old store lists no other
# machine to follow: the script then skips to step 3, whose membership check
# runs again. Any other state goes through every step, and moves the store
# aside again; a store that has joined and does not answer is not one to keep.
#
# Usage:
#   scripts/host/openbao-role.sh promote
#   scripts/host/openbao-role.sh switchover <letter of the machine to hand over to>
#   scripts/host/openbao-role.sh rejoin <letter of the machine to join>
#   scripts/host/openbao-role.sh --help
#
# On staging/eu-central-3's machine a, to hand over to machine b:
#   scripts/host/openbao-role.sh switchover b
# On the same machine, after machine b was promoted:
#   scripts/host/openbao-role.sh rejoin b
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

print_header() {
  awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
}

usage() {
  print_header | sed -n '/^Usage:/,$p' >&2
  exit 2
}

# --- promote -----------------------------------------------------------------

# How long a write may wait for a leader before this machine counts as having
# none. A leader that is frozen with its connections open holds a forwarded
# write for 20 to 30 seconds.
PROMOTE_LEADER_PROBE_TIMEOUT="${PROMOTE_LEADER_PROBE_TIMEOUT:-40s}"
# How long the restarted OpenBao may take to lead, in tries two seconds apart.
# The tests shorten them.
PROMOTE_TRIES="${PROMOTE_TRIES:-30}"
PROMOTE_RETRY_SECONDS="${PROMOTE_RETRY_SECONDS:-2}"

promote() {
  case "${1:-}" in
    "") ;;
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
       openbao-role.sh rejoin $letter."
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
       To move leadership away from a working leader, run 'openbao-role.sh switchover' there."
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
  echo "The machine that led before must not start OpenBao on its old store: it would take"
  echo "leadership back and serve what it held when it stopped. 'openbao-role.sh rejoin'"
  echo "brings it back as a non-voter."
}

# --- switchover --------------------------------------------------------------

# How long each wait may last, in tries two seconds apart: for autopilot to
# change who votes, which it does within ten seconds, and for the other machine
# to become active, which takes one or two. The tests shorten them.
SWITCHOVER_TRIES="${SWITCHOVER_TRIES:-30}"
SWITCHOVER_RETRY_SECONDS="${SWITCHOVER_RETRY_SECONDS:-2}"
SWITCHOVER_STEP_DOWNS=3

switchover() {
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

  # A reconcile pass may recreate the container; it waits on this lock.
  take_deploy_lock

  if [ "$(bao_leader_address)" = "$target_api" ]; then
    echo "[2/4] and [3/4] Skipped: machine $target is active already"
  elif ! bao_is_active; then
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
}

# --- rejoin ------------------------------------------------------------------

rejoin() {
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
  [ -z "${PAUSED_TIMERS:-}" ] ||
    echo "Still disabled: $PAUSED_TIMERS. Enable them once this machine's role allows it."
  [ -z "$aside_dir" ] ||
    echo "The old store is in $aside_dir; openbao-restore-cleanup.sh deletes it once the
machine checks out."
}

for argument in "${1:-}" "${2:-}"; do
  case "$argument" in
    -h | --help)
      print_header
      exit 0
      ;;
  esac
done

case "${1:-}" in
  promote | switchover | rejoin) "$@" ;;
  *) usage ;;
esac
