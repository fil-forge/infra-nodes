#!/usr/bin/env bash
# Tests for scripts/host/postgres-sync.sh, run from any machine:
#
#   scripts/host/tests/postgres-sync.test.sh
#
# The script reads the local Postgres and switches it between synchronous and
# asynchronous replication, so here it runs against stubs. It is copied beside
# a stub lib.sh, whose functions answer from the case's settings;
# scripts/host/tests/replication.test.sh covers the real ones. A stub docker
# answers the script's one read from a file and logs every other statement,
# and a stub date gives each run the time the case sets. Nothing outside the
# temporary directory changes.
#
# Plain bash 4.4 or later.
set -euo pipefail

# Needs bash 4.4 or later, both to run this and on PATH, where the scripts
# under test find theirs. On macOS that means Homebrew's bash.
for bash_path in "$BASH" "$(command -v bash)"; do
  # shellcheck disable=SC2016 # expanded by the bash being checked
  "$bash_path" -c '((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 404))' && continue
  # shellcheck disable=SC2016
  echo "ERROR: needs bash 4.4 or later; $bash_path is bash $("$bash_path" -c 'echo "$BASH_VERSION"')" >&2
  exit 1
done

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPTS="$(cd "$HERE/.." && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/postgres-sync-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

failures=0
current=""

pass() { printf '  ok   %s\n' "$current: $1"; }
flunk() {
  printf '  FAIL %s\n' "$current: $1"
  failures=$((failures + 1))
}
check() { # check <description> <command...>
  local description="$1"
  shift
  if "$@"; then pass "$description"; else flunk "$description"; fi
}
not() { ! "$@"; }

# --- Stubs -------------------------------------------------------------------

BIN="$WORK/bin"
HOST="$WORK/host"
mkdir -p "$BIN" "$HOST"
cp "$SCRIPTS/postgres-sync.sh" "$HOST/"
printf '#!/usr/bin/env bash\necho 0\n' >"$BIN/id"
# `date +%s` is the case's clock.
# shellcheck disable=SC2016 # expanded by the stub, not here
printf '#!/usr/bin/env bash\ncat "$STUB_STATE/now"\n' >"$BIN/date"

# STUB_LINK and STUB_POSTGRES are 1 or 0: whether this machine publishes
# Postgres to its peers, and whether its node.conf lets it run Postgres.
# STUB_PEERS names the node's other machines that publish Postgres.
cat >"$HOST/lib.sh" <<'STUB'
die() { echo "ERROR: $*" >&2; exit 1; }
filone_init() {
  FILONE_NODE=test/zone-1 FILONE_MACHINE=a FILONE_NODE_DIR="$STUB_STATE/node"
  FILONE_METRICS_DIR="$STUB_STATE/metrics"
  FILONE_POSTGRES_SYNC_DIR="$STUB_STATE/run"
  FILONE_POSTGRES_SYNC_SILENCE=30 FILONE_POSTGRES_SYNC_SETTLE=30
  FILONE_POSTGRES_SYNC_REPLY_AGE=20 FILONE_POSTGRES_SYNC_LAG_BYTES=16777216
}
postgres_peer_link() { [ "$STUB_LINK" -eq 1 ]; }
machine_runs_postgres() { [ "$STUB_POSTGRES" -eq 1 ]; }
postgres_peer_names() { printf '%s' "$STUB_PEERS" | tr ' ' '\n'; }
postgres_container() { cat "$STUB_STATE/container" 2>/dev/null || true; }
postgres_docker() { docker "$@"; }
reload_postgres() {
  echo "reload postgres" >>"$STUB_STATE/calls"
  [ ! -e "$STUB_STATE/reload-fails" ]
}
STUB

# The script's read is the statement that names pg_stat_replication: it is
# answered from the case's answer file. Every other statement is logged.
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
case "$*" in
  *pg_stat_replication*)
    echo "docker read" >>"$STUB_STATE/calls"
    [ ! -e "$STUB_STATE/read-fails" ] || { echo "psql: error: the database system is shutting down" >&2; exit 2; }
    # What Postgres sends with every connection after its C library changed.
    [ ! -e "$STUB_STATE/warns" ] || echo 'WARNING:  database "admin" has a collation version mismatch' >&2
    cat "$STUB_STATE/answer" ;;
  # What a new session sees the setting as: the case's seen-setting file, or
  # nothing, as once Postgres has read a cleared setting.
  *"SHOW synchronous_standby_names"*)
    echo "docker ${*: -1}" >>"$STUB_STATE/calls"
    cat "$STUB_STATE/seen-setting" 2>/dev/null || true ;;
  # The checkpoint a hold asks for, which checkpoint-fails keeps from finishing.
  # A case's during-checkpoint file is what happens while the checkpoint runs.
  *CHECKPOINT)
    echo "docker ${*: -1}" >>"$STUB_STATE/calls"
    # shellcheck disable=SC1091 # written by the case
    [ ! -e "$STUB_STATE/during-checkpoint" ] || . "$STUB_STATE/during-checkpoint"
    [ ! -e "$STUB_STATE/checkpoint-fails" ] ;;
  *)
    echo "docker ${*: -1}" >>"$STUB_STATE/calls"
    [ ! -e "$STUB_STATE/statement-fails" ] ;;
esac
STUB
# flock is logged. A case's lock-busy file makes it fail, as when another run
# holds the lock for longer than this one waits.
cat >"$BIN/flock" <<'STUB'
#!/usr/bin/env bash
echo "flock $*" >>"$STUB_STATE/calls"
[ ! -e "$STUB_STATE/lock-busy" ]
STUB
chmod +x "$BIN"/*

# --- Cases -------------------------------------------------------------------

case_count=0
T0=1800000000
CAP=161061273600
# setup <description>: machine a, the primary of a node whose machine b is its
# standby, in synchronous mode, with the standby streaming and caught up. The
# slot retains 1 MB of a 150 GB cap.
setup() {
  current="$1"
  case_count=$((case_count + 1))
  STUB_STATE="$WORK/case$case_count"
  export STUB_STATE STUB_LINK=1 STUB_POSTGRES=1 STUB_PEERS=machine_b
  mkdir -p "$STUB_STATE/metrics" "$STUB_STATE/node"
  : >"$STUB_STATE/calls"
  echo cid-postgres >"$STUB_STATE/container"
  at 0
  standby machine_b streaming report-1
}
# at <seconds>: the time of the next run, counted from the case's start.
at() { echo $((T0 + $1)) >"$STUB_STATE/now"; }
# answer <in recovery> <synchronous_standby_names> <state> <the standby's last
# report> <reports a replay position> <bytes behind> <bytes the slot retains>
# <the slot's cap>: what Postgres says, with "" for a field it has no value
# for, as when no standby is connected. The report is Postgres's reply_time,
# which the script only compares with the one it saw before.
answer() { (IFS='|'; echo "$*") >"$STUB_STATE/answer"; }
# standby <synchronous_standby_names> <state> <report> [<bytes behind>]: a
# primary with its standby connected.
standby() { answer f "$1" "$2" "$3" t "${4:-0}" 1048576 "$CAP"; }
# no_standby <synchronous_standby_names>: a primary with no standby connected.
no_standby() { answer f "$1" "" "" f "" 1048576 "$CAP"; }
watch() {
  status=0
  PATH="$BIN:$PATH" bash "$HOST/postgres-sync.sh" "$@" >"$STUB_STATE/output" 2>&1 || status=$?
}
# watch_at <seconds> <report>: a run at that time, the standby having sent
# that report, with everything else as the last answer had it.
watch_at() {
  at "$1"
  local fields
  IFS='|' read -ra fields <"$STUB_STATE/answer"
  fields[3]="$2"
  (IFS='|'; echo "${fields[*]}") >"$STUB_STATE/answer"
  watch
}
succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$STUB_STATE/output"; }
quiet() { [ ! -s "$STUB_STATE/output" ]; }
called() { grep -qE -- "$1" "$STUB_STATE/calls"; }
prom="metrics/postgres_replication.prom"
reports() { grep -qxF -- "$1" "$STUB_STATE/$prom"; }
changed_nothing() { ! called "ALTER SYSTEM|reload postgres"; }
cleared() { called "^docker ALTER SYSTEM RESET synchronous_standby_names$" && called "^reload postgres$"; }
restored() { called "^docker ALTER SYSTEM SET synchronous_standby_names = 'machine_b'$" && called "^reload postgres$"; }
forget_calls() { : >"$STUB_STATE/calls"; }
show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$STUB_STATE/output" "$STUB_STATE/calls"
}

before=$failures
setup "a primary in sync with a healthy standby"
watch
check "succeeds" succeeded
check "changes nothing" changed_nothing
check "says nothing" quiet
check "reports a primary" reports "postgres_replication_primary 1"
check "in synchronous mode" reports "postgres_replication_synchronous 1"
check "with a healthy standby" reports "postgres_replication_standby_healthy 1"
check "and its lag" reports "postgres_replication_standby_lag_bytes 0"
check "the WAL its slot retains" reports "postgres_replication_slot_retained_bytes 1048576"
check "and the slot's cap" reports "postgres_replication_slot_limit_bytes $CAP"
check "declares each family once" test "$(grep -c '^# TYPE ' "$STUB_STATE/$prom")" \
  -eq "$(grep -c '^postgres_' "$STUB_STATE/$prom")"
check "readable by Alloy" test "$(find "$STUB_STATE/$prom" -perm -0644 | wc -l)" -eq 1
check "leaves no file half-written" test "$(find "$STUB_STATE/metrics" -name '.*' -type f | wc -l)" -eq 0
watch_at 10 report-2
watch_at 20 report-3
watch_at 600 report-4
check "stays in sync for as long as the standby keeps reporting" changed_nothing
show_output_on_failure "$before"

before=$failures
setup "a standby whose reports stop, its connection still open"
watch
watch_at 10 report-1
check "an idle standby's ten seconds between reports change nothing" changed_nothing
check "and it still counts as healthy" reports "postgres_replication_standby_healthy 1"
watch_at 20 report-1
check "after 20 seconds without a new report it is not healthy" reports "postgres_replication_standby_healthy 0"
check "and the primary still waits for it" changed_nothing
watch_at 25 report-1
check "nor does it fall back before the set time" changed_nothing
watch_at 30 report-1
check "after 30 seconds it falls back to asynchronous" cleared
check "says so, with how long the standby was silent" said "silent for 30 seconds"
check "reports asynchronous mode" reports "postgres_replication_synchronous 0"
check "and when it switched" reports "postgres_replication_last_switch_timestamp_seconds $((T0 + 30))"
show_output_on_failure "$before"

before=$failures
setup "a standby that disconnected"
watch
at 5
no_standby machine_b
watch
check "the run that finds it gone changes nothing" changed_nothing
check "and reports no lag for a standby that is not there" \
  not grep -q '^postgres_replication_standby_lag_bytes' "$STUB_STATE/$prom"
at 30
watch
check "nor does a run 25 seconds later" changed_nothing
at 35
watch
check "a run 30 seconds after the first falls back" cleared
show_output_on_failure "$before"

before=$failures
setup "a standby that is catching up, which cannot confirm commits"
standby machine_b catchup report-1 900000000
watch
watch_at 30 report-2
check "falls back after the set time, though it keeps reporting" cleared
show_output_on_failure "$before"

before=$failures
setup "a standby that returns within the set time"
no_standby machine_b
watch
at 20
standby machine_b streaming report-2
watch
at 40
no_standby machine_b
watch
check "starts the count again when it is next away" changed_nothing
show_output_on_failure "$before"

before=$failures
setup "an asynchronous primary whose standby is healthy"
standby "" streaming report-1
watch
check "the first run changes nothing" changed_nothing
check "and reports asynchronous mode" reports "postgres_replication_synchronous 0"
watch_at 20 report-2
check "nor does a run 20 seconds later" changed_nothing
watch_at 30 report-3
check "a run 30 seconds after the first restores synchronous mode" restored
check "says so" said "synchronous replication to machine_b restored"
check "reports synchronous mode" reports "postgres_replication_synchronous 1"
show_output_on_failure "$before"

before=$failures
setup "an asynchronous primary whose standby streams but is far behind"
standby "" streaming report-1 104857600
watch
watch_at 30 report-2
check "stays asynchronous" changed_nothing
check "reports the standby as not healthy" reports "postgres_replication_standby_healthy 0"
check "and its lag" reports "postgres_replication_standby_lag_bytes 104857600"
show_output_on_failure "$before"

before=$failures
setup "an asynchronous primary whose standby wavers"
standby "" streaming report-1
watch
at 20
standby "" streaming report-2 104857600
watch
at 40
standby "" streaming report-3
watch
check "counts from when the standby was last healthy again" changed_nothing
watch_at 70 report-4
check "and restores once it has stayed healthy for the set time" restored
show_output_on_failure "$before"

before=$failures
setup "a base backup streaming under the standby's name, with no replay position"
answer f "" streaming report-1 f 0 1048576 "$CAP"
watch
watch_at 30 report-2
check "does not count as the standby" changed_nothing
show_output_on_failure "$before"

before=$failures
setup "a new primary that inherited a setting naming itself"
no_standby machine_a
watch
check "clears it at once, since no standby of this node answers to that name" cleared
check "says what it found" said "synchronous_standby_names was 'machine_a'"
check "reports asynchronous mode" reports "postgres_replication_synchronous 0"
show_output_on_failure "$before"

before=$failures
setup "a setting that names another machine while this node's standby is healthy"
standby machine_a streaming report-1
watch
check "clears it at once: commits wait for a name the standby does not use" cleared
forget_calls
standby "" streaming report-2
at 10
watch
watch_at 40 report-3
check "and then restores it to the standby's own name" restored
show_output_on_failure "$before"

before=$failures
setup "a setting an operator left as *"
standby "*" streaming report-1
watch
check "is cleared, to be set to the standby's name once it has stayed healthy" cleared
show_output_on_failure "$before"

before=$failures
setup "a node whose other machine was taken out of git, the setting still naming it"
STUB_PEERS=""
no_standby machine_b
watch
check "succeeds" succeeded
check "clears the setting, which nothing could answer to" cleared
forget_calls
no_standby ""
at 10
watch
check "after which it changes nothing" changed_nothing
check "and reports asynchronous mode" reports "postgres_replication_synchronous 0"
show_output_on_failure "$before"

before=$failures
setup "a slot that fell behind its cap and is lost"
answer f "" "" "" f "" "" "$CAP"
watch
check "succeeds" succeeded
check "reports no retained WAL" not grep -q '^postgres_replication_slot_retained_bytes' "$STUB_STATE/$prom"
check "reports the cap all the same" reports "postgres_replication_slot_limit_bytes $CAP"
show_output_on_failure "$before"

before=$failures
setup "a standby"
no_standby machine_b
watch
answer t machine_b "" "" f "" "" "$CAP"
forget_calls
at 10
watch
check "succeeds" succeeded
check "changes nothing" changed_nothing
check "reports that it is no primary" reports "postgres_replication_primary 0"
check "and nothing about a mode that is the primary's" \
  not grep -q '^postgres_replication_synchronous' "$STUB_STATE/$prom"
check "forgets the counts it kept as a primary" test ! -e "$STUB_STATE/run/unavailable-since"
show_output_on_failure "$before"

before=$failures
setup "a fallback whose reload fails"
no_standby machine_b
watch
touch "$STUB_STATE/reload-fails"
at 30
watch
check "fails" failed
check "says commits still wait" said "commits still wait for the standby"
rm "$STUB_STATE/reload-fails"
forget_calls
at 35
watch
check "the next run falls back again, since Postgres still names the standby" cleared
show_output_on_failure "$before"

before=$failures
setup "a fallback Postgres refuses"
no_standby machine_b
watch
touch "$STUB_STATE/statement-fails"
at 30
watch
check "fails" failed
check "reloads nothing" not called "^reload postgres$"
show_output_on_failure "$before"

before=$failures
setup "a restore whose reload fails"
standby "" streaming report-1
watch
touch "$STUB_STATE/reload-fails"
watch_at 30 report-2
check "fails" failed
check "says the primary still commits alone" said "the primary still commits alone"
show_output_on_failure "$before"

before=$failures
setup "a count left half-written by a run that was killed"
no_standby machine_b
watch
: >"$STUB_STATE/run/unavailable-since"
at 10
watch
check "succeeds" succeeded
check "starts the count again" test "$(cat "$STUB_STATE/run/unavailable-since")" = "$((T0 + 10))"
at 40
watch
check "and still falls back after the set time" cleared
show_output_on_failure "$before"

before=$failures
setup "a Postgres that does not answer"
watch
touch "$STUB_STATE/read-fails"
cp "$STUB_STATE/$prom" "$STUB_STATE/prom.before"
watch
check "fails" failed
check "passes on why" said "the database system is shutting down"
check "keeps the report it had, which goes stale" cmp -s "$STUB_STATE/$prom" "$STUB_STATE/prom.before"
show_output_on_failure "$before"

before=$failures
setup "a Postgres that warns with every connection"
touch "$STUB_STATE/warns"
watch
check "succeeds" succeeded
check "reads the answer past the warning" reports "postgres_replication_synchronous 1"
check "and says nothing of it while the read succeeds" quiet
no_standby machine_b
at 10
watch
at 40
watch
check "still falls back when the standby is gone" cleared
show_output_on_failure "$before"

before=$failures
setup "an answer that is not what the script asked for"
echo "f|machine_b" >"$STUB_STATE/answer" # two fields where eight are expected
watch
check "fails" failed
check "changes nothing" changed_nothing
show_output_on_failure "$before"

before=$failures
setup "a machine whose Postgres is stopped"
watch
rm "$STUB_STATE/container"
forget_calls
watch
check "succeeds" succeeded
check "asks nothing" not called "docker"
check "keeps the report it had, which goes stale" test -s "$STUB_STATE/$prom"
show_output_on_failure "$before"

# A machine that should have no standby: nothing watches its Postgres from the
# next pass on, so a setting left behind would keep its commits waiting for good.
# description | what the case changes
while IFS='|' read -r description change; do
  before=$failures
  setup "$description, its primary still waiting for a standby"
  watch
  eval "$change"
  no_standby machine_b
  forget_calls
  watch
  check "succeeds" succeeded
  check "clears the setting, so no commit waits for a standby nobody watches" cleared
  check "says so" said "cleared, and the primary now commits alone"
  check "removes its report" test ! -e "$STUB_STATE/$prom"
  show_output_on_failure "$before"

  before=$failures
  setup "$description, its primary asynchronous"
  watch
  eval "$change"
  standby "" streaming report-1
  forget_calls
  watch_at 60 report-2
  check "succeeds" succeeded
  check "changes nothing, though a standby is healthy" changed_nothing
  check "removes its report" test ! -e "$STUB_STATE/$prom"
  show_output_on_failure "$before"

  before=$failures
  setup "$description, its Postgres a standby"
  eval "$change"
  answer t machine_b "" "" f "" "" "$CAP"
  watch
  check "succeeds" succeeded
  check "changes nothing" changed_nothing
  check "writes no report" test ! -e "$STUB_STATE/$prom"
  show_output_on_failure "$before"

  before=$failures
  setup "$description, with no Postgres running"
  eval "$change"
  rm "$STUB_STATE/container"
  watch
  check "succeeds" succeeded
  check "asks nothing" not called "docker"
  show_output_on_failure "$before"
done <<'CASES'
a machine that publishes no Postgres to its peers|STUB_LINK=0
a machine whose node.conf turns Postgres off|STUB_POSTGRES=0
CASES

held_until() { cat "$STUB_STATE/run/hold-until" 2>/dev/null; }

before=$failures
setup "a clock set back while the standby is silent"
watch
forget_calls
# The same report as before, at a time before the one it was first seen at.
watch_at -600 report-1
check "does not fall back at once" changed_nothing
watch_at -590 report-1
watch_at -565 report-1
check "falls back once the standby has been silent for the set time since the step" cleared
show_output_on_failure "$before"

before=$failures
setup "a clock set back while the primary waits for its standby to settle"
standby "" streaming report-1
watch
forget_calls
watch_at -600 report-2
watch_at -580 report-3
check "does not restore early" changed_nothing
watch_at -569 report-4
check "restores once the standby has been healthy for the set time since the step" restored
show_output_on_failure "$before"

two="FIRST 1 (machine_b, machine_c)"
before=$failures
setup "a node with two standbys, in sync"
STUB_PEERS="machine_b machine_c"
standby "$two" streaming report-1
forget_calls
watch
check "leaves the setting, which names the first of them that is connected" changed_nothing
show_output_on_failure "$before"

before=$failures
setup "a node with two standbys, asynchronous, one of them healthy for the set time"
STUB_PEERS="machine_b machine_c"
standby "" streaming report-1
watch
forget_calls
watch_at 31 report-2
check "waits for the first of them that is connected" \
  called "^docker ALTER SYSTEM SET synchronous_standby_names = 'FIRST 1 \(machine_b, machine_c\)'$"
show_output_on_failure "$before"

before=$failures
setup "a hold, on a primary in sync with a healthy standby"
watch
forget_calls
watch_at 10 report-2
watch hold 20
check "succeeds" succeeded
check "switches to asynchronous at once, so the standby can be stopped" cleared
check "says until when" said "on hold for 20 minutes"
check "records when the hold ends" test "$(held_until)" = "$((T0 + 10 + 1200))"
check "reports asynchronous mode" reports "postgres_replication_synchronous 0"
check "and the hold's end" reports "postgres_replication_hold_until_timestamp_seconds $((T0 + 10 + 1200))"
forget_calls
standby "" streaming report-3
at 20
watch
watch_at 60 report-4
watch_at 600 report-5
check "the watcher leaves it asynchronous while the hold lasts, though the standby is healthy" changed_nothing
watch_at 1211 report-6
check "and restores synchronous mode once the hold has run out" restored
check "forgetting the hold" test -z "$(held_until)"
check "and no longer reporting it" not grep -q '^postgres_replication_hold_until' "$STUB_STATE/$prom"
show_output_on_failure "$before"

before=$failures
setup "a hold, when the clock is then set back by more than a hold can last"
watch hold 30
forget_calls
standby "" streaming report-2
at -604800
watch
check "is forgotten: kept, it would last as long as the step" test -z "$(held_until)"
check "says so" said "the clock was set back"
watch_at -604780 report-3
watch_at -604769 report-4
check "and the watcher restores synchronous mode once the standby has been healthy for the set time" restored
show_output_on_failure "$before"

before=$failures
setup "a hold, when the clock is then set back by less than a hold can last"
watch hold 30
forget_calls
standby "" streaming report-2
at -3600
watch
watch_at -3500 report-3
check "is kept, since a hold may end that far ahead" test "$(held_until)" = "$((T0 + 1800))"
check "and the primary stays asynchronous" changed_nothing
show_output_on_failure "$before"

before=$failures
setup "a hold that is released early"
watch hold 60
forget_calls
standby "" streaming report-2
at 10
watch
watch_at 45 report-3
check "the watcher changes nothing while it holds" changed_nothing
at 50
watch release
check "the release succeeds" succeeded
check "says the watcher takes over" said "The hold is released"
check "and restores at once, the standby having stayed healthy for the set time" restored
show_output_on_failure "$before"

before=$failures
setup "a hold on a primary that is asynchronous already"
standby "" streaming report-1
watch hold 5
check "succeeds" succeeded
check "changes no setting" changed_nothing
check "holds all the same" test "$(held_until)" = "$((T0 + 300))"
show_output_on_failure "$before"

before=$failures
setup "a setting someone turned on during a hold"
watch hold 30
forget_calls
standby machine_b streaming report-2
at 10
watch
check "is cleared again by the watcher's next run" cleared
show_output_on_failure "$before"

before=$failures
setup "a hold whose switch fails"
watch
touch "$STUB_STATE/reload-fails"
watch hold 20
check "fails" failed
check "says commits still wait" said "commits still wait for the standby"
check "and never that the standby can be stopped" not said "its standby can be stopped"
show_output_on_failure "$before"

before=$failures
setup "a hold, which Postgres applies only when its checkpointer next looks"
watch
forget_calls
watch hold 20
check "succeeds" succeeded
check "asks for a checkpoint, which ends only after the checkpointer has applied the switch" \
  called "^docker CHECKPOINT$"
check "after the reload, never before" test "$(grep -n '^reload postgres$' "$STUB_STATE/calls" | tail -1 | cut -d: -f1)" \
  -lt "$(grep -n '^docker CHECKPOINT$' "$STUB_STATE/calls" | cut -d: -f1)"
check "and only then says the standby can be stopped" said "its standby can be stopped"
show_output_on_failure "$before"

before=$failures
setup "a hold whose checkpoint does not finish"
watch
touch "$STUB_STATE/checkpoint-fails"
watch hold 20
check "fails" failed
check "says the switch is not confirmed" said "could not confirm that Postgres has applied the switch"
check "and never that the standby can be stopped" not said "its standby can be stopped"
check "keeps the hold, so the watcher does not switch back meanwhile" test -n "$(held_until)"
rm "$STUB_STATE/checkpoint-fails"
watch hold 20
check "a second run, once a checkpoint finishes, succeeds" succeeded
check "and says the standby can be stopped" said "its standby can be stopped"
show_output_on_failure "$before"

before=$failures
setup "a hold that runs out while its checkpoint is awaited"
watch
# The checkpoint takes 90 seconds; the hold lasts 60.
echo "echo $((T0 + 90)) >\"\$STUB_STATE/now\"" >"$STUB_STATE/during-checkpoint"
watch hold 1
check "fails" failed
check "says the hold ended meanwhile" said "the hold ended while its switch was being confirmed"
check "and never that the standby can be stopped" not said "its standby can be stopped"
show_output_on_failure "$before"

before=$failures
setup "a hold that the watcher's run ended while its checkpoint was awaited"
watch
# What the timer's run does once a hold has run out: it forgets the hold and
# restores synchronous mode.
echo "rm -f \"\$STUB_STATE/run/hold-until\"; echo machine_b >\"\$STUB_STATE/seen-setting\"" \
  >"$STUB_STATE/during-checkpoint"
watch hold 20
check "fails" failed
check "says the hold ended meanwhile" said "the hold ended while its switch was being confirmed"
check "and never that the standby can be stopped" not said "its standby can be stopped"
show_output_on_failure "$before"

before=$failures
setup "a hold whose setting someone turned back on while its checkpoint was awaited"
watch
echo "echo machine_b >\"\$STUB_STATE/seen-setting\"" >"$STUB_STATE/during-checkpoint"
watch hold 20
check "fails" failed
check "says synchronous replication is back" said "synchronous replication is back"
check "and never that the standby can be stopped" not said "its standby can be stopped"
show_output_on_failure "$before"

before=$failures
setup "a hold, which gives up the lock while it waits for the checkpoint"
watch
forget_calls
watch hold 20
check "takes it again before it answers, so no run of the timer changes anything in between" \
  test "$(grep -c '^flock -w 10 8$' "$STUB_STATE/calls")" -eq 2
check "after the checkpoint" test "$(grep -n '^docker CHECKPOINT$' "$STUB_STATE/calls" | cut -d: -f1)" \
  -lt "$(grep -n '^flock -w 10 8$' "$STUB_STATE/calls" | tail -1 | cut -d: -f1)"
show_output_on_failure "$before"

before=$failures
setup "a hold, while a new session still sees the old setting"
watch
echo machine_b >"$STUB_STATE/seen-setting"
watch hold 20
check "fails" failed
check "says Postgres has not read the cleared setting" said "has not read the cleared setting"
check "asks for no checkpoint, which would prove nothing yet" not called "^docker CHECKPOINT$"
check "and never says the standby can be stopped" not said "its standby can be stopped"
show_output_on_failure "$before"

before=$failures
setup "a hold on a primary that is asynchronous already, whose last switch may not be applied yet"
standby "" streaming report-1
watch
forget_calls
watch hold 5
check "confirms with a checkpoint all the same" called "^docker CHECKPOINT$"
show_output_on_failure "$before"

before=$failures
setup "a hold whose end cannot be stored"
watch
forget_calls
# A directory where the count's file is written, so the write fails.
mkdir -p "$STUB_STATE/run/hold-until.new"
watch hold 20
check "fails" failed
check "says the standby must not be stopped" said "is not on hold: do not stop the standby"
check "does not say the hold is on" not said "on hold for 20 minutes"
check "leaves synchronous mode as it was" changed_nothing
show_output_on_failure "$before"

before=$failures
setup "a hold whose end cannot be stored, over an earlier hold"
watch hold 5
mkdir -p "$STUB_STATE/run/hold-until.new"
at 10
watch hold 60
check "fails, though a hold is stored: it ends sooner than was asked for" failed
check "says the standby must not be stopped" said "is not on hold: do not stop the standby"
show_output_on_failure "$before"

before=$failures
setup "a run, which no other run may overlap"
forget_calls
watch
check "takes the lock" called '^flock -w 10 8$'
check "before it reads what Postgres says" test "$(grep -n '^flock' "$STUB_STATE/calls" | head -1 | cut -d: -f1)" \
  -lt "$(grep -n '^docker read' "$STUB_STATE/calls" | head -1 | cut -d: -f1)"
show_output_on_failure "$before"

# description | the arguments
while IFS='|' read -r description arguments; do
  before=$failures
  setup "$description, while another run holds the lock"
  touch "$STUB_STATE/lock-busy"
  # shellcheck disable=SC2086 # the arguments, one a word
  watch $arguments
  check "fails" failed
  check "says it changed nothing" said "so this one changed nothing"
  check "asks Postgres nothing" not called "docker"
  check "holds nothing" test -z "$(held_until)"
  show_output_on_failure "$before"
done <<'CASES'
a hold|hold 20
a release|release
the watcher's run|
CASES

before=$failures
setup "a hold on a standby"
answer t machine_b "" "" f "" "" "$CAP"
watch hold 20
check "fails" failed
check "says where to run it" said "Run it on the machine whose Postgres is the primary"
check "holds nothing" test -z "$(held_until)"
show_output_on_failure "$before"

# description | the arguments | what the refusal says
while IFS='|' read -r description arguments refusal; do
  before=$failures
  setup "$description"
  # shellcheck disable=SC2086 # the arguments, one a word
  watch $arguments
  check "fails" failed
  check "says why" said "$refusal"
  check "asks Postgres nothing" not called "docker"
  show_output_on_failure "$before"
done <<'CASES'
a hold with no length|hold|pass how many minutes to hold for
a hold whose length is not a number|hold soon|pass how many minutes to hold for
a hold of no minutes|hold 0|pass how many minutes to hold for
a hold longer than a day|hold 1441|a hold lasts a day at most
a release with an argument|release now|release takes no argument
an argument that is no command|now|unknown argument: now
CASES

before=$failures
setup "--help"
watch --help
check "succeeds" succeeded
check "prints what the script does" said "Keep this machine's Postgres in synchronous replication"
check "runs nothing" test ! -s "$STUB_STATE/calls"
show_output_on_failure "$before"

echo
if [ "$failures" -gt 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
