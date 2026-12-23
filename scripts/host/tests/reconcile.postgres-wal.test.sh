#!/usr/bin/env bash
# Tests for the Postgres WAL report scripts/host/reconcile.sh writes on every
# pass, run from any machine:
#
#   scripts/host/tests/reconcile.postgres-wal.test.sh
#
# No failure of its own fails the pass, and a failed fetch, token renewal or
# deploy does not skip it. reconcile.testlib.sh holds the stubs and helpers, and
# says how each case runs.
set -euo pipefail

# shellcheck source=reconcile.testlib.sh
. "$(dirname "$0")/reconcile.testlib.sh"
postgres_running() { # postgres_running <psql answer>
  touch "$STUB_STATE/postgres-running"
  printf '%s\n' "$1" >"$STUB_STATE/psql-answer"
}

new_case "Postgres running"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "exits zero" succeeded
check "reports the WAL position" reports "postgres_wal_position_bytes 123456789"
check "as a counter" reports "# TYPE postgres_wal_position_bytes counter"
check "and the databases' size" reports "postgres_databases_size_bytes 987654"
check "as a gauge" reports "# TYPE postgres_databases_size_bytes gauge"
check "readable by Alloy" test "$(find "$(postgres_report)" -perm -0644 | wc -l)" -eq 1
check "leaves no file half-written" no_temp_report
check "asks a standby for the position it has replayed" \
  grep -qF "CASE WHEN pg_is_in_recovery() THEN pg_last_wal_replay_lsn()" "$STUB_STATE/calls"
check "gives psql a time limit" grep -qF " pg-container timeout 10 psql " "$STUB_STATE/calls"
check "and its query one on the server" \
  grep -qF "docker exec -e PGOPTIONS=-c statement_timeout=8s pg-container " "$STUB_STATE/calls"
check "warns of nothing" not_said "WARNING"
show_output_on_failure "$before"

current="Postgres running, then stopped"
rm "$STUB_STATE/postgres-running"
before=$failures
run_reconcile
check "exits zero" succeeded
check "warns" said "WARNING: Postgres is not running"
check "removes the last report" not_reported
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "Postgres not answering"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
echo 'psql: error: the database system is starting up' >"$STUB_STATE/psql-error"
run_reconcile
check "exits zero" succeeded
check "warns with psql's answer" said "the database system is starting up"
check "removes the last report" not_reported
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

# timeout stops psql without a word, with status 124 from GNU's on Debian and
# 143 from BusyBox's on Alpine.
new_case "Postgres not answering in time on Debian"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
: >"$STUB_STATE/psql-error"
echo 124 >"$STUB_STATE/psql-status"
run_reconcile
check "exits zero" succeeded
check "warns that it timed out" said "no WAL position (status 124): no answer in time (psql has 10s, Docker 20s)"
check "removes the last report" not_reported
show_output_on_failure "$before"

current="Postgres not answering in time on Alpine"
rm "$STUB_STATE/psql-error"
before=$failures
run_reconcile
check "reports on the pass before" reported
: >"$STUB_STATE/psql-error"
echo 143 >"$STUB_STATE/psql-status"
run_reconcile
check "exits zero" succeeded
check "warns that it timed out" said "no WAL position (status 143): no answer in time (psql has 10s, Docker 20s)"
check "removes the last report" not_reported
show_output_on_failure "$before"

new_case "Docker not listing the Postgres container"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
touch "$STUB_STATE/docker-ps-fails"
run_reconcile
check "exits zero" succeeded
check "warns" said "WARNING: Docker did not list the Postgres container"
check "removes the last report" not_reported
show_output_on_failure "$before"

# A Docker call that runs past its deadline is killed, so the pass goes on with
# the deploy lock rather than waiting out the unit's start timeout. Each case
# shortens the deadline to a second; the stub would hang for thirty.
quick() { [ $((SECONDS - started)) -lt 15 ]; }

new_case "Docker not listing the Postgres container in time"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
touch "$STUB_STATE/docker-ps-hangs"
export FILONE_POSTGRES_WAL_DOCKER_WAIT=1
started=$SECONDS
run_reconcile
unset FILONE_POSTGRES_WAL_DOCKER_WAIT
check "exits zero" succeeded
check "goes on at the deadline" quick
check "warns" said "WARNING: Docker did not list the Postgres container within 1s"
check "removes the last report" not_reported
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "Docker not answering the exec in time"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
touch "$STUB_STATE/docker-exec-hangs"
export FILONE_POSTGRES_WAL_DOCKER_WAIT=1
started=$SECONDS
run_reconcile
unset FILONE_POSTGRES_WAL_DOCKER_WAIT
check "exits zero" succeeded
check "goes on at the deadline" quick
check "warns" said "no answer in time (psql has 10s, Docker 1s)"
check "removes the last report" not_reported
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "Postgres answering with one number"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
postgres_running "123456789"
run_reconcile
check "exits zero" succeeded
check "warns" said "Postgres gave no WAL position (status 0): 123456789"
check "removes the last report" not_reported
show_output_on_failure "$before"

new_case "Postgres running, the report cannot be written"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
touch "$STUB_STATE/mktemp-fails"
run_reconcile
check "exits zero" succeeded
check "warns" said "could not create a file in"
check "removes the last report" not_reported
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "Postgres running, the report cannot be put in place"
deployed_at_head
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "reports on the pass before" reported
touch "$STUB_STATE/mv-fails"
run_reconcile
check "exits zero" succeeded
check "warns" said "could not write $ROOT/mnt/fil-one/control/state/metrics/postgres.prom"
check "removes the last report" not_reported
check "leaves no file half-written" no_temp_report
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "Postgres running, the fetch fails"
postgres_running "123456789 987654"
mv "$ORIGIN" "$ORIGIN.gone"
before=$failures
run_reconcile
check "exits non-zero" failed
check "deploys nothing" no_deploys
check "still reports the WAL position" reports "postgres_wal_position_bytes 123456789"
show_output_on_failure "$before"

new_case "Postgres running, the apps deploy fails"
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "exits non-zero" failed
check "still reports the WAL position" reports "postgres_wal_position_bytes 123456789"
show_output_on_failure "$before"

new_case "Postgres running, OpenBao sealed or unreachable"
touch "$STUB_STATE/bao-down"
postgres_running "123456789 987654"
before=$failures
run_reconcile
check "exits non-zero" failed
check "still reports the WAL position" reports "postgres_wal_position_bytes 123456789"
show_output_on_failure "$before"

finish
