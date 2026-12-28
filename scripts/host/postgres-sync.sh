#!/usr/bin/env bash
# Keep this machine's Postgres in synchronous replication while its standby
# keeps up, and out of it while the standby is away.
#
# With synchronous_standby_names set, a commit waits until the standby has it,
# so losing this machine loses no acknowledged write. Postgres waits for a
# missing standby for ever, though, and every write on the node stops. So, on
# the machine whose Postgres is the primary:
#   - while it is synchronous and the standby has been silent for
#     FILONE_POSTGRES_SYNC_SILENCE seconds, it clears
#     synchronous_standby_names. Commits that were waiting go through, and
#     the primary commits alone until the standby is back.
#   - while it is asynchronous and the standby has been healthy for
#     FILONE_POSTGRES_SYNC_SETTLE seconds, it names the standby again. A
#     standby seeded a minute ago becomes synchronous this way too.
#   - a setting that is neither empty nor the node's standby is cleared at
#     once. A promoted machine inherits one that names itself, and commits
#     would wait for a name no standby uses.
#
# A healthy standby streams, reports a replay position, sent a report within
# FILONE_POSTGRES_SYNC_REPLY_AGE seconds and is at most
# FILONE_POSTGRES_SYNC_LAG_BYTES behind. A base backup streams under the
# standby's name and reports no replay position, so it does not count.
#
# Silence is how long the standby's last report has stood unchanged, by this
# machine's clock: Postgres stamps a report with the standby's clock, so its
# age is not compared with the time here. It is not read from the connection
# closing either, which after a cut link takes Postgres a minute to notice
# while commits already wait.
#
# On a standby it changes nothing: after a promotion the new primary's own
# copy takes over. It never promotes, stops or restarts anything.
#
# Before a standby is stopped on purpose, `hold <minutes>` on the primary
# switches it to asynchronous replication at once and keeps it there until the
# time is up, so that the stop stalls no write. `release` ends a hold early.
# After either, the primary waits for the standby again once it has been
# healthy for the usual time. A hold is forgotten at a reboot.
#
# It reports to Alloy's textfile collector, as postgres_replication.prom:
#
#   postgres_replication_primary                 1 on a primary, 0 on a standby
#   postgres_replication_synchronous             1 while the primary waits for
#                                                its standby, 0 while it
#                                                commits alone
#   postgres_replication_standby_healthy         1 while the standby is healthy
#   postgres_replication_standby_lag_bytes       how far the standby's disk is
#                                                behind, while it is connected
#   postgres_replication_slot_retained_bytes     the WAL the standby's slot
#                                                holds back
#   postgres_replication_slot_limit_bytes        max_slot_wal_keep_size, past
#                                                which the slot is lost
#   postgres_replication_last_switch_timestamp_seconds
#                                                when this machine last
#                                                switched, since its last boot
#   postgres_replication_hold_until_timestamp_seconds
#                                                when a hold ends, while one
#                                                lasts
#
# A standby reports the first alone. A machine that publishes no Postgres to
# its peers, or whose node.conf turns Postgres off, gets no file, and a
# Postgres still running on it has the setting cleared: reconcile gives the
# watcher one last run before it disables the timer. While Postgres is stopped
# or does not answer, the file keeps its last values and goes stale.
#
# Runs from filone-postgres-sync.timer every five seconds, which reconcile
# enables where it applies. It prints a line only when it switches. Run it by
# hand, as root, to act now.
#
# Usage:
#   scripts/host/postgres-sync.sh                   one run of the watcher
#   scripts/host/postgres-sync.sh hold <minutes>    asynchronous for that long
#   scripts/host/postgres-sync.sh release           end a hold
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

MAX_HOLD_MINUTES=1440
command="${1:-watch}" hold_minutes=""
case "$command" in
  watch) [ "$#" -le 1 ] || die "unknown argument: $2" ;;
  -h | --help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0
    ;;
  hold)
    [[ "${2:-}" =~ ^[1-9][0-9]*$ ]] && [ "$#" -eq 2 ] ||
      die "pass how many minutes to hold for, such as: $(basename "$0") hold 30"
    # A hold that outlives the work it was for leaves the node asynchronous
    # with nobody watching.
    [ "$2" -le "$MAX_HOLD_MINUTES" ] || die "a hold lasts a day at most; $2 minutes is longer"
    hold_minutes="$2"
    ;;
  release) [ "$#" -eq 1 ] || die "release takes no argument" ;;
  *) die "unknown argument: $1" ;;
esac
[ "$(id -u)" -eq 0 ] || die "must run as root"

filone_init

# Wherever a Postgres may run on the peer link, whatever this machine's role:
# a machine that came back from a reboot without the active role still runs
# the Postgres Docker started, with the setting it had.
#
# A machine that publishes no Postgres to its peers, or whose node.conf turns
# Postgres off, should have no standby to wait for. A Postgres that still runs
# on one gets the same look with no standby to name, which clears a setting
# left from before: nothing watches it once reconcile has disabled the timer.
PROM="$FILONE_METRICS_DIR/postgres_replication.prom"
watching=1
{ postgres_peer_link && machine_runs_postgres; } || watching=0
if [ "$watching" -eq 0 ] && [ "$command" != watch ]; then
  rm -f "$PROM"
  die "this machine publishes no Postgres to the node's other machines"
fi

container="$(postgres_container)" || die "could not ask Docker for the Postgres container"
if [ -z "$container" ]; then
  [ "$watching" -eq 1 ] || rm -f "$PROM"
  [ "$command" = watch ] || die "Postgres is not running on this machine"
  exit 0
fi

# What synchronous_standby_names should say while the standby is healthy: one
# standby by its name, the first that is connected of several, and nothing on
# a node with no other machine. The same names as SQL string literals.
peers=""
[ "$watching" -eq 0 ] || peers="$(postgres_peer_names)"
wanted="" peer_list=""
for peer in $peers; do
  wanted+="${wanted:+, }$peer"
  peer_list+="${peer_list:+, }'$peer'"
done
[[ "$wanted" != *,* ]] || wanted="FIRST 1 ($wanted)"
[ -n "$peer_list" ] || peer_list="''"

# One run at a time, from the read below to the change: the timer's run and a
# hold each read the setting, decide and change it, and a run that decided
# before a hold must not restore synchronous mode after the hold has answered.
# The lock is beside the counts' directory, which a standby removes.
lock="$FILONE_POSTGRES_SYNC_DIR.lock"
install -d -m 0700 "$(dirname "$lock")"
exec 8>"$lock"
flock -w 10 8 ||
  die "another run has held $lock for 10s, so this one changed nothing.
       'fuser -v $lock' names the process holding it."

psql_admin() { # psql_admin <statement>
  postgres_docker exec -e PGOPTIONS='-c statement_timeout=5s' "$container" \
    timeout 10 psql -X -U admin -d admin -v ON_ERROR_STOP=1 -At -F '|' -c "$1"
}

# One row of eight fields. The standby's connection is the one under its name
# that reports a replay position, if any does. The WAL positions exist on a
# primary only: each CASE keeps a standby from asking for them, and the one
# for the slot sits inside max(), whose argument Postgres would otherwise
# evaluate first. A machine that was the primary still has its slot.
#
# What psql writes beside the row is kept apart from it and shown only when the
# read fails. A warning Postgres sends with every connection would otherwise be
# read as the row's first field and stop every run, the one that falls back to
# asynchronous among them.
errors="$(mktemp)" || die "could not create a temporary file"
trap 'rm -f "$errors"' EXIT
row="$(psql_admin "
SELECT pg_is_in_recovery(),
       current_setting('synchronous_standby_names'),
       s.state,
       s.reply_time,
       coalesce(s.replay_lsn IS NOT NULL, false),
       CASE WHEN pg_is_in_recovery() THEN NULL
            ELSE pg_wal_lsn_diff(pg_current_wal_lsn(), s.flush_lsn)::bigint END,
       (SELECT max(CASE WHEN pg_is_in_recovery() THEN NULL
                        ELSE pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn) END)::bigint
          FROM pg_replication_slots WHERE slot_name IN ($peer_list)),
       pg_size_bytes(current_setting('max_slot_wal_keep_size'))
  FROM (SELECT 1) one
  LEFT JOIN LATERAL (
       SELECT state, reply_time, replay_lsn, flush_lsn
         FROM pg_stat_replication
        WHERE application_name IN ($peer_list)
        ORDER BY (replay_lsn IS NOT NULL) DESC, reply_time DESC NULLS LAST
        LIMIT 1) s ON true" 2>"$errors")" ||
  die "Postgres did not say how it replicates: $(tr '\n' ' ' <"$errors")"
[ "$(printf '%s' "$row" | tr -cd '|' | wc -c)" -eq 7 ] ||
  die "Postgres gave an answer that is not eight fields: $(printf '%s' "$row" | tr '\n' ' ')"
IFS='|' read -r in_recovery names state reply replays lag retained limit <<<"$row"

write_report() { # write_report <line>...
  local tmp
  mkdir -p "$FILONE_METRICS_DIR"
  tmp="$(mktemp "$FILONE_METRICS_DIR/.postgres_replication.XXXXXX")" ||
    die "could not create a file in $FILONE_METRICS_DIR"
  if ! printf '%s\n' "$@" >"$tmp" || ! chmod 0644 "$tmp" || ! mv "$tmp" "$PROM"; then
    rm -f "$tmp"
    die "could not write $PROM"
  fi
}
gauge() { # gauge <name> <value> <help>
  printf '# HELP %s %s\n# TYPE %s gauge\n%s %s' "$1" "$3" "$1" "$1" "$2"
}

primary_help="Whether this machine's Postgres is the primary, 1, or a standby, 0."
if [ "$in_recovery" = t ]; then
  # The counts are a primary's. One left from before this machine was
  # replaced must not count once it is promoted.
  rm -rf "$FILONE_POSTGRES_SYNC_DIR"
  if [ "$watching" -eq 1 ]; then
    write_report "$(gauge postgres_replication_primary 0 "$primary_help")"
  else
    rm -f "$PROM"
  fi
  [ "$command" = watch ] ||
    die "this machine's Postgres is a standby, which waits for no one. Run it on the machine whose Postgres is the primary."
  exit 0
fi
[ "$in_recovery" = f ] || die "Postgres did not say whether it is in recovery: '$in_recovery'"

# --- The counts --------------------------------------------------------------

# Each is a time by this machine's clock, kept in a file of its own on tmpfs
# between runs. A file that is missing, empty or not a number reads as no
# count, so one that a killed run left half-written starts again. A count
# that cannot be stored only warns: this run still decides on what it holds.
now="$(date +%s)"
mkdir -p "$FILONE_POSTGRES_SYNC_DIR" 2>/dev/null ||
  echo "WARNING: could not create $FILONE_POSTGRES_SYNC_DIR, so this run's counts start again on the next" >&2
read_count() { # read_count <name>
  local value=""
  { read -r value <"$FILONE_POSTGRES_SYNC_DIR/$1"; } 2>/dev/null || true
  [[ "$value" =~ ^[0-9]+$ ]] || value=""
  printf '%s' "$value"
}
write_count() { # write_count <name> <value>...
  local file="$FILONE_POSTGRES_SYNC_DIR/$1"
  shift
  { printf '%s\n' "$@" >"$file.new" && mv "$file.new" "$file"; } 2>/dev/null ||
    echo "WARNING: could not write $file" >&2
}
forget_count() { rm -f "$FILONE_POSTGRES_SYNC_DIR/$1"; }
# A count that says since when something has held. One later than now was
# stored before the clock was set back: it reads as no count and starts again,
# or a silent standby would count as fresh for as long as the step was.
read_since() { # read_since <name>
  local since
  since="$(read_count "$1")"
  [ -z "$since" ] || [ "$since" -le "$now" ] || since=""
  printf '%s' "$since"
}

# Since when the standby's last report has stood: the time of the first run
# that saw this report. The file's second line is the report itself.
reply_since=""
if [ -n "$reply" ]; then
  seen=""
  { seen="$(sed -n 2p "$FILONE_POSTGRES_SYNC_DIR/reply")"; } 2>/dev/null || true
  [ "$seen" != "$reply" ] || reply_since="$(read_since reply)"
  if [ -z "$reply_since" ]; then
    reply_since="$now"
    write_count reply "$now" "$reply"
  fi
else
  forget_count reply
fi

# Available: able to confirm commits now. Healthy: available and caught up.
available=0 healthy=0
if [ "$state" = streaming ] && [ "$replays" = t ] && [ -n "$reply_since" ] &&
  [ $((now - reply_since)) -lt "$FILONE_POSTGRES_SYNC_REPLY_AGE" ]; then
  available=1
  [ "${lag:-$FILONE_POSTGRES_SYNC_LAG_BYTES}" -ge "$FILONE_POSTGRES_SYNC_LAG_BYTES" ] || healthy=1
fi

# Since when the standby has been unavailable. A connection that still streams
# dates it from its last report; anything else, from this run.
unavailable_since=""
if [ "$available" -eq 1 ]; then
  forget_count unavailable-since
else
  unavailable_since="$(read_since unavailable-since)"
  if [ -z "$unavailable_since" ]; then
    unavailable_since="$now"
    [ "$state" != streaming ] || [ "$replays" != t ] || [ -z "$reply_since" ] ||
      unavailable_since="$reply_since"
    write_count unavailable-since "$unavailable_since"
  fi
fi
healthy_since=""
if [ "$healthy" -eq 0 ]; then
  forget_count healthy-since
else
  healthy_since="$(read_since healthy-since)"
  if [ -z "$healthy_since" ]; then
    healthy_since="$now"
    write_count healthy-since "$now"
  fi
fi

# A hold: until when the primary stays asynchronous whatever the standby does.
case "$command" in
  hold)
    write_count hold-until $((now + hold_minutes * 60))
    # A count that is not stored only costs the watcher a run. This one is
    # what the answer below promises.
    [ "$(read_count hold-until)" = "$((now + hold_minutes * 60))" ] ||
      die "could not store the hold in $FILONE_POSTGRES_SYNC_DIR, so synchronous replication is not on hold: do not stop the standby"
    ;;
  release)
    forget_count hold-until
    echo "The hold is released: the primary waits for its standby again once it has been healthy for $FILONE_POSTGRES_SYNC_SETTLE seconds."
    ;;
esac
hold_until="$(read_count hold-until)"
if [ -n "$hold_until" ] && [ "$hold_until" -gt $((now + MAX_HOLD_MINUTES * 60)) ]; then
  # No hold ends that far ahead, so the clock was set back since it was
  # stored. Kept, it would hold for as long as the step.
  echo "The hold is forgotten: it ends further ahead than a hold can last, so the clock was set back since it was set."
  hold_until="$now"
fi
if [ -n "$hold_until" ] && [ "$now" -ge "$hold_until" ]; then
  forget_count hold-until
  hold_until=""
fi

# --- The switch --------------------------------------------------------------

# set_names <value, or "" to clear> <what stays true if it fails>
set_names() {
  local statement="ALTER SYSTEM RESET synchronous_standby_names"
  [ -z "$1" ] || statement="ALTER SYSTEM SET synchronous_standby_names = '$1'"
  psql_admin "$statement" >/dev/null ||
    die "could not change synchronous_standby_names, so $2"
  reload_postgres ||
    die "Postgres did not reload after synchronous_standby_names was changed, so $2"
  write_count last-switch "$now"
}

synchronous=1
if [ -z "$names" ]; then
  synchronous=0
  if [ -z "$hold_until" ] && [ -n "$wanted" ] && [ "$healthy" -eq 1 ] &&
    [ $((now - healthy_since)) -ge "$FILONE_POSTGRES_SYNC_SETTLE" ]; then
    set_names "$wanted" "the primary still commits alone"
    synchronous=1
    echo "the standby is healthy again: synchronous replication to $wanted restored"
  fi
elif [ "$names" != "$wanted" ]; then
  set_names "" "commits still wait for a standby that '$names' does not name"
  synchronous=0
  echo "synchronous_standby_names was '$names', which names no standby of this node: cleared, and the primary now commits alone (asynchronous replication)"
elif [ -n "$hold_until" ]; then
  set_names "" "commits still wait for the standby"
  synchronous=0
  [ "$command" = hold ] ||
    echo "synchronous replication is on hold: cleared synchronous_standby_names again, and the primary commits alone (asynchronous replication)"
elif [ "$available" -eq 0 ]; then
  silent=$((now - unavailable_since))
  if [ "$silent" -ge "$FILONE_POSTGRES_SYNC_SILENCE" ]; then
    set_names "" "commits still wait for the standby"
    synchronous=0
    echo "the standby has been silent for $silent seconds: the primary now commits without it (asynchronous replication)"
  fi
fi

report=(
  "$(gauge postgres_replication_primary 1 "$primary_help")"
  "$(gauge postgres_replication_synchronous "$synchronous" \
    "Whether the primary waits for its standby before a commit returns, 1, or commits alone, 0.")"
  "$(gauge postgres_replication_standby_healthy "$healthy" \
    "Whether the standby streams, replays, reported lately and has caught up.")"
)
[ -z "$state" ] || [ -z "$lag" ] || report+=("$(gauge postgres_replication_standby_lag_bytes "$lag" \
  "How far the standby's disk is behind the primary, in bytes of WAL.")")
[ -z "$retained" ] || report+=("$(gauge postgres_replication_slot_retained_bytes "$retained" \
  "The WAL the standby's replication slot holds back on the primary, in bytes.")")
[ "${limit:--1}" -lt 0 ] || report+=("$(gauge postgres_replication_slot_limit_bytes "$limit" \
  "max_slot_wal_keep_size in bytes: a slot that retains more is lost, and its standby is seeded again.")")
switched="$(read_count last-switch)"
[ -z "$switched" ] || report+=("$(gauge postgres_replication_last_switch_timestamp_seconds "$switched" \
  "When this machine last switched between synchronous and asynchronous replication, Unix time.")")
[ -z "$hold_until" ] || report+=("$(gauge postgres_replication_hold_until_timestamp_seconds "$hold_until" \
  "When the hold that keeps the primary asynchronous ends, Unix time.")")
if [ "$watching" -eq 1 ]; then
  write_report "${report[@]}"
else
  rm -f "$PROM"
fi

# A hold answers only once it holds. Postgres applies a changed setting when
# its checkpointer next looks, which a checkpoint in progress delays, and until
# then a new commit waits for the standby, though none may be waiting now. So
# two things are checked. A new session sees the setting cleared: Postgres has
# read it and told the checkpointer. Then a checkpoint asked for now ends only
# once the checkpointer has been round its loop, where it applies the setting
# before anything else. The lock is given up first: from here this only waits,
# and the timer's runs should not queue behind a long checkpoint. Docker is
# called without postgres_docker's limit, which is shorter than a checkpoint.
if [ "$command" = hold ]; then
  exec 8>&-
  seen="$(psql_admin "SHOW synchronous_standby_names")" ||
    die "could not ask Postgres which setting it has read, so the switch is not confirmed: do not
       stop the standby yet. The hold is stored; run this again."
  [ -z "$seen" ] ||
    die "Postgres has not read the cleared setting yet, it still says '$seen': do not stop the
       standby. The hold is stored; run this again."
  docker exec -e PGOPTIONS='-c statement_timeout=120s' "$container" \
    timeout 130 psql -X -U admin -d admin -v ON_ERROR_STOP=1 -qAt -c CHECKPOINT >/dev/null ||
    die "could not confirm that Postgres has applied the switch: the checkpoint that shows it did not
       finish within two minutes. Do not stop the standby yet. The hold is stored; run this again."
  # The wait can outlast a short hold, and the lock was given up for it: a run
  # of the timer may have ended the hold and restored synchronous mode
  # meanwhile. Under the lock again, so that none does between this look and
  # the answer.
  exec 8>"$lock"
  flock -w 10 8 ||
    die "another run has held $lock for 10s, so the hold could not be checked again: do not stop the
       standby. Run this again."
  held_until=$((now + hold_minutes * 60))
  { [ "$(read_count hold-until)" = "$held_until" ] && [ "$(date +%s)" -lt "$held_until" ]; } ||
    die "the hold ended while its switch was being confirmed, so synchronous replication may be back:
       do not stop the standby. Run this again, with a hold longer than a checkpoint takes."
  seen="$(psql_admin "SHOW synchronous_standby_names")" ||
    die "could not ask Postgres which setting it has now: do not stop the standby. Run this again."
  [ -z "$seen" ] ||
    die "synchronous replication is back, the setting says '$seen': do not stop the standby. The
       watcher clears it again within seconds; run this again."
  echo "Synchronous replication is on hold for $hold_minutes minutes: the primary commits alone, so its standby can be stopped. '$(basename "$0") release' ends the hold sooner."
fi
