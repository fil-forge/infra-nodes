#!/usr/bin/env bash
# Tests for scripts/host/reconcile.sh on a node with machines, run from any
# machine:
#
#   scripts/host/tests/reconcile.machines.test.sh
#
# A machine without Postgres deploys no apps, a commit to one machine's own
# files deploys that machine alone, and a node with machines refuses a box that
# does not say which one it is. On a machine on the OpenBao peer link, every
# pass loads its firewall table and installs its peers' pins. A machine with a
# peer runs the standby check from its timer. reconcile.testlib.sh holds the
# stubs and helpers, and says how each case runs.
set -euo pipefail

# shellcheck source=reconcile.testlib.sh
. "$(dirname "$0")/reconcile.testlib.sh"

echo "==> the machines of a node"

# Commit <content> to <path> in the node's repository and push it to origin,
# where the next pass fetches it.
push_change() { # push_change <path> <content>
  mkdir -p "$(dirname "$ORIGIN_WORK/$1")"
  printf '%s\n' "$2" >"$ORIGIN_WORK/$1"
  git -C "$ORIGIN_WORK" add -A
  git -C "$ORIGIN_WORK" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false \
    commit --quiet -m "change $1"
  git -C "$ORIGIN_WORK" push --quiet "$ORIGIN" main
}

# The node gains machines a and b, and this box is <machine>, with Postgres or
# without it. Both machines keep their state where the case's root has it.
as_machine() { # as_machine <letter> <FILONE_POSTGRES>
  local letter
  for letter in a b; do
    push_change "nodes/$NODE/machines/$letter/machine.env" \
      "FILONE_CONTROL_DIR=$ROOT/mnt/fil-one/control"
  done
  git -C "$CHECKOUT" pull --quiet
  printf 'FILONE_MACHINE=%s\nFILONE_POSTGRES=%s\n' "$1" "$2" >>"$ROOT/etc/fil-one/node.conf"
}

new_case "machine b without Postgres, never deployed"
as_machine b false
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys the platform" deployed deploy-platform.sh
check "deploys no apps" not_deployed deploy-apps.sh
check "says it runs no apps" said "this machine runs without Postgres, so it runs no apps"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "machine a with Postgres, the active role on, without the role"
as_machine a true
echo FILONE_ACTIVE_ROLE=true >>"$ROOT/etc/fil-one/node.conf"
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys the platform" deployed deploy-platform.sh
check "deploys no apps" not_deployed deploy-apps.sh
check "says it does not hold the active role" said "this machine does not hold the active role, so it runs no apps"
check "enables and starts the unit that closes the gates at boot" \
  grep -qxF "systemctl enable --quiet --now filone-gates.service" "$STUB_STATE/calls"
check "releases the apps" \
  grep -qxF "docker ps -a --filter label=com.docker.compose.project=filone-apps --format {{.Names}}" "$STUB_STATE/calls"
check "publishes that it does not hold the role" \
  grep -qxF "filone_active_role 0" "$ROOT/mnt/fil-one/control/state/metrics/role.prom"
show_output_on_failure "$before"

new_case "an idle machine: without the role, its OpenBao stopped"
as_machine a true
echo FILONE_ACTIVE_ROLE=true >>"$ROOT/etc/fil-one/node.conf"
touch "$STUB_STATE/openbao-stopped"
before=$failures
run_reconcile
check "exits zero" succeeded
check "asks whether it may take the role back" deployed active-role.sh
check "says it is idle" said "this machine is idle"
check "deploys no platform, whose secrets OpenBao holds" not_deployed deploy-platform.sh
check "deploys no apps" not_deployed deploy-apps.sh
check "leaves OpenBao's gate closed" test ! -e "$ROOT/run/fil-one/gate/openbao"
check "stamps the pass" stamped reconcile
show_output_on_failure "$before"

new_case "a non-voter whose OpenBao is stopped"
as_machine a true
echo FILONE_ACTIVE_ROLE=true >>"$ROOT/etc/fil-one/node.conf"
touch "$STUB_STATE/openbao-stopped" "$ROOT/mnt/fil-one/control/openbao-non-voter"
before=$failures
run_reconcile
check "opens OpenBao's gate" test -e "$ROOT/run/fil-one/gate/openbao"
check "deploys the platform, which starts it" deployed deploy-platform.sh
check "deploys no apps" not_deployed deploy-apps.sh
show_output_on_failure "$before"

new_case "a machine that takes the role back on this pass"
as_machine a true
echo FILONE_ACTIVE_ROLE=true >>"$ROOT/etc/fil-one/node.conf"
touch "$STUB_STATE/takes-role"
before=$failures
run_reconcile
check "deploys the apps on the same pass" deployed deploy-apps.sh
check "publishes that it holds the role" \
  grep -qxF "filone_active_role 1" "$ROOT/mnt/fil-one/control/state/metrics/role.prom"
show_output_on_failure "$before"

new_case "a machine that fails to take the role back"
as_machine a true
echo FILONE_ACTIVE_ROLE=true >>"$ROOT/etc/fil-one/node.conf"
touch "$STUB_STATE/fail-active-role.sh" "$STUB_STATE/openbao-stopped"
before=$failures
run_reconcile
check "fails the pass, so it is retried" failed
check "says why" said "could not take the active role back"
check "stamps no success" eval '! stamped reconcile'
show_output_on_failure "$before"

new_case "machine a holding the active role, its gates unit never run"
as_machine a true
echo FILONE_ACTIVE_ROLE=true >>"$ROOT/etc/fil-one/node.conf"
touch "$STUB_STATE/target-running"
mkdir -p "$ROOT/run/fil-one/gate"
touch "$ROOT/run/fil-one/gate/apps"
before=$failures
run_reconcile
check "leaves the apps gate open" test -e "$ROOT/run/fil-one/gate/apps"
check "has run the gates unit, so a Docker restart does not" test -e "$STUB_STATE/gates-unit-ran"
check "deploys the apps" deployed deploy-apps.sh
check "publishes that it holds the role" \
  grep -qxF "filone_active_role 1" "$ROOT/mnt/fil-one/control/state/metrics/role.prom"
show_output_on_failure "$before"

new_case "machine a holding the active role, its gate missing"
as_machine a true
echo FILONE_ACTIVE_ROLE=true >>"$ROOT/etc/fil-one/node.conf"
touch "$STUB_STATE/target-running" "$STUB_STATE/gates-unit-ran"
before=$failures
run_reconcile
check "reopens the apps gate" test -e "$ROOT/run/fil-one/gate/apps"
check "says so" said "reopened the apps gate"
show_output_on_failure "$before"

new_case "machine a with Postgres, the active role off"
as_machine a true
before=$failures
run_reconcile
check "deploys the apps" deployed deploy-apps.sh
check "asks nothing about the role" not_deployed active-role.sh
check "enables no gates unit" test -z "$(grep -F filone-gates.service "$STUB_STATE/calls")"
check "publishes no role" test ! -e "$ROOT/mnt/fil-one/control/state/metrics/role.prom"
show_output_on_failure "$before"

new_case "machine b without Postgres, deployed, with retries left from before"
as_machine b false
deployed_at_head
rm "$ROOT/run/fil-one/apps-deployed"
touch "$ROOT/mnt/fil-one/control/state/rag-retry" "$ROOT/mnt/fil-one/control/state/import-retry"
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys nothing, though no apps deploy ran since boot" no_deploys
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

# The renewal would go through machine a's OpenBao, and fail every pass on b
# while a is down. Without the token, a renewal would fail the pass here too.
new_case "machine b without Postgres, its OpenBao running"
as_machine b false
deployed_at_head
rm "$STUB_STATE/bao/ingot/regionkey_token"
before=$failures
run_reconcile
check "exits zero, renewing no region-key token" succeeded
show_output_on_failure "$before"

new_case "machine b without Postgres, a Postgres report left from before"
as_machine b false
deployed_at_head
mkdir -p "$ROOT/mnt/fil-one/control/state/metrics"
echo "postgres_wal_position_bytes 1" >"$(postgres_report)"
before=$failures
run_reconcile
check "exits zero" succeeded
check "removes the report" not_reported
# shellcheck disable=SC2016 # expanded by eval
check "does not ask Docker for Postgres" \
  eval '! grep -q "label=com.docker.compose.service=postgres" "$STUB_STATE/calls"'
check "does not warn that Postgres is not running" not_said "Postgres is not running"
show_output_on_failure "$before"

new_case "machine b, a commit to b's own files"
as_machine b false
deployed_at_head
push_change "nodes/$NODE/machines/b/platform-versions.env" "OPENBAO_IMAGE=openbao/openbao:2.7.4"
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys b's platform" deployed deploy-platform.sh
show_output_on_failure "$before"

new_case "machine a, a commit to b's own files"
as_machine a true
deployed_at_head
push_change "nodes/$NODE/machines/b/platform-versions.env" "OPENBAO_IMAGE=openbao/openbao:2.7.4"
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys nothing" no_deploys
show_output_on_failure "$before"

new_case "machine a, a commit to a's own files"
as_machine a true
deployed_at_head
push_change "nodes/$NODE/machines/a/platform-versions.env" "OPENBAO_IMAGE=openbao/openbao:2.7.4"
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys a's platform" deployed deploy-platform.sh
check "and not the apps" not_deployed deploy-apps.sh
show_output_on_failure "$before"

new_case "machine a, a commit to a's machine.env"
as_machine a true
deployed_at_head
push_change "nodes/$NODE/machines/a/machine.env" \
  "FILONE_CONTROL_DIR=$ROOT/mnt/fil-one/control
PIRI_HOSTNAME_SUFFIX=a.example.invalid"
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys a's platform" deployed deploy-platform.sh
check "and its apps, which read machine.env too" deployed deploy-apps.sh
show_output_on_failure "$before"

# Machine a on the OpenBao peer link, at a documentation address (RFC 5737).
peer_link_env() {
  printf 'FILONE_CONTROL_DIR=%s\nOPENBAO_ADDRESS=192.0.2.10' "$ROOT/mnt/fil-one/control"
}

new_case "machine a, put on the peer link by the commit the pass fetches"
as_machine a true
deployed_at_head
push_change "nodes/$NODE/machines/a/machine.env" "$(peer_link_env)"
before=$failures
run_reconcile
check "exits zero" succeeded
check "loads the OpenBao firewall table, installs the pins, then deploys the platform and apps" \
  only_deployed "$(printf '%s\n' openbao-firewall.sh openbao-peer-cert.sh deploy-platform.sh deploy-apps.sh)"
show_output_on_failure "$before"

new_case "machine a on the peer link, nothing changed"
as_machine a true
push_change "nodes/$NODE/machines/a/machine.env" "$(peer_link_env)"
git -C "$CHECKOUT" pull --quiet
deployed_at_head
before=$failures
run_reconcile
check "exits zero" succeeded
check "loads the firewall table and installs the pins all the same" \
  only_deployed "$(printf '%s\n' openbao-firewall.sh openbao-peer-cert.sh)"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "machine a on the peer link, publishing Postgres to the node's other machines"
as_machine a true
push_change "nodes/$NODE/machines/a/machine.env" "$(peer_link_env)
POSTGRES_ADDRESS=10.0.0.1"
git -C "$CHECKOUT" pull --quiet
deployed_at_head
mkdir -p "$ROOT/mnt/fil-one/control/openbao-tls"
echo key >"$ROOT/mnt/fil-one/control/openbao-tls/openbao.key"
echo certificate >"$ROOT/mnt/fil-one/control/openbao-tls/openbao.crt"
echo pins >"$ROOT/mnt/fil-one/control/openbao-tls/peers.crt"
before=$failures
run_reconcile
check "exits zero" succeeded
check "enables the replication watcher's timer" \
  grep -qxF "systemctl enable --now filone-postgres-sync.timer" "$STUB_STATE/calls"
check "copies the peers' pins for Postgres, with no deploy" \
  test "$(cat "$ROOT/mnt/fil-one/control/postgres-tls/peers.crt" 2>/dev/null)" = pins
check "deploys nothing" only_deployed "$(printf '%s\n' openbao-firewall.sh openbao-peer-cert.sh)"
echo pins-after-a-rotation >"$ROOT/mnt/fil-one/control/openbao-tls/peers.crt"
run_reconcile
check "copies a peer's new pin on the next pass" \
  test "$(cat "$ROOT/mnt/fil-one/control/postgres-tls/peers.crt" 2>/dev/null)" = pins-after-a-rotation
rm "$ROOT/mnt/fil-one/control/openbao-tls/openbao.key"
run_reconcile
check "fails the pass when the key is gone" failed
check "says why" said "Postgres's copy of the peer link's key, certificate and pins could not be refreshed"
show_output_on_failure "$before"

new_case "the replication watcher's timer"
check "is enabled before the pass deploys anything, so a deploy that hangs on commits cannot keep it off" \
  test "$(grep -nx 'sync_postgres_sync_timer' "$SCRIPTS/reconcile.sh" | cut -d: -f1)" \
  -lt "$(grep -n 'scripts/host/deploy-platform.sh"' "$SCRIPTS/reconcile.sh" | head -n 1 | cut -d: -f1)"

new_case "machine a leads the node's OpenBao, its snapshot timer off"
as_machine a true
push_change "nodes/$NODE/node.env" "$(sed 's/FILONE_TAKES_BACKUPS=false/FILONE_TAKES_BACKUPS=true/' "$ORIGIN_WORK/nodes/$NODE/node.env")"
push_change "nodes/$NODE/machines/a/machine.env" "$(peer_link_env)
OPENBAO_NODE_ID=id-a"
git -C "$CHECKOUT" pull --quiet
deployed_at_head
echo '{"data":{"config":{"servers":[{"node_id":"id-a","voter":true},{"node_id":"id-b","voter":false}]}}}' >"$STUB_STATE/raft"
bao_put backup-target access_key_id AKIAEXAMPLE
bao_put backup-target secret_access_key placeholder
bao_put backup-target bucket any-bucket
bao_put backup-target key_prefix test-1/
bao_put backup-target aws_region us-east-1
before=$failures
run_reconcile
check "exits zero" succeeded
check "enables the snapshot timer" \
  grep -qxF "systemctl enable --now filone-openbao-snapshot.timer" "$STUB_STATE/calls"
show_output_on_failure "$before"

new_case "machine a on the peer link, its firewall table fails to load"
as_machine a true
push_change "nodes/$NODE/machines/a/machine.env" "$(peer_link_env)"
git -C "$CHECKOUT" pull --quiet
deployed_at_head
touch "$STUB_STATE/fail-openbao-firewall.sh"
before=$failures
run_reconcile
check "exits non-zero" failed
check "still installs the pins" deployed openbao-peer-cert.sh
check "says why" said "the OpenBao peer firewall table could not be loaded"
check "stamps no reconcile pass" eval '! stamped reconcile'
show_output_on_failure "$before"

new_case "a machine of a node with machines"
as_machine a true
deployed_at_head
before=$failures
run_reconcile
check "exits zero" succeeded
check "installs the blob sync's keys" grep -qxF "appliancectl blob-sync install" "$STUB_STATE/calls"
show_output_on_failure "$before"

new_case "a machine whose blob sync keys cannot be installed"
as_machine a true
deployed_at_head
touch "$STUB_STATE/fail-appliancectl"
before=$failures
run_reconcile
check "exits zero" succeeded
check "warns" said "WARNING: the blob sync's keys could not be installed"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

# Machine a deployed at HEAD, with machine b as its peer.
with_peer() {
  as_machine a true
  push_change "nodes/$NODE/machines/b/machine.env" \
    "$(printf 'FILONE_CONTROL_DIR=%s\nOPENBAO_ADDRESS=192.0.2.20' "$ROOT/mnt/fil-one/control")"
  git -C "$CHECKOUT" pull --quiet
  deployed_at_head
}
standby_timer_calls() { grep -E 'able --now filone-standby-check.timer' "$STUB_STATE/calls" || true; }
standby_timer() { [ "$(standby_timer_calls)" = "${1:+systemctl $1 --now filone-standby-check.timer}" ]; }
STANDBY_REPORT=mnt/fil-one/control/state/metrics/standby_readiness.prom

new_case "a machine with a peer"
with_peer
mkdir -p "$ROOT/${STANDBY_REPORT%/*}"
touch "$ROOT/$STANDBY_REPORT"
before=$failures
run_reconcile
check "exits zero" succeeded
check "enables the standby check" standby_timer enable
# shellcheck disable=SC2016 # expanded by eval
check "does not run it" eval '! grep -q "^appliancectl standby" "$STUB_STATE/calls"'
check "keeps the report" test -e "$ROOT/$STANDBY_REPORT"
show_output_on_failure "$before"

new_case "a machine with a peer, the standby check enabled and running"
with_peer
touch "$STUB_STATE/standby-check-enabled" "$STUB_STATE/standby-check-running"
before=$failures
run_reconcile
check "exits zero" succeeded
check "leaves the standby check's timer alone" standby_timer ""
show_output_on_failure "$before"

new_case "a machine with a peer, a later appliancectl with more standby commands"
with_peer
sed 's/appliancectl standby check$/appliancectl standby status | check | another/' "$STUB_STATE/help" >"$STUB_STATE/help.new"
mv "$STUB_STATE/help.new" "$STUB_STATE/help"
before=$failures
run_reconcile
check "enables the standby check" standby_timer enable
show_output_on_failure "$before"

new_case "a machine with a peer, an appliancectl without the standby check"
with_peer
sed '/standby/d' "$STUB_STATE/help" >"$STUB_STATE/help.new"
mv "$STUB_STATE/help.new" "$STUB_STATE/help"
before=$failures
run_reconcile
check "exits zero" succeeded
check "enables no standby check" standby_timer ""
check "says why" said "the installed appliancectl has no 'standby check'"
show_output_on_failure "$before"

new_case "a machine with a peer, the standby check enabled, an appliancectl without it"
with_peer
sed '/standby/d' "$STUB_STATE/help" >"$STUB_STATE/help.new"
mv "$STUB_STATE/help.new" "$STUB_STATE/help"
touch "$STUB_STATE/standby-check-enabled"
before=$failures
run_reconcile
check "disables the standby check" standby_timer disable
show_output_on_failure "$before"

new_case "a machine with a peer, the standby check's timer cannot be enabled"
with_peer
touch "$STUB_STATE/standby-check-fails"
before=$failures
run_reconcile
check "exits zero" succeeded
check "warns" said "WARNING: could not enable filone-standby-check.timer"
check "stamps the reconcile pass" stamped reconcile
rm "$STUB_STATE/standby-check-fails"
: >"$STUB_STATE/calls"
run_reconcile
check "starts it on the next pass, though it is enabled" standby_timer enable
show_output_on_failure "$before"

new_case "a machine without a peer, the standby check and its report left from before"
as_machine a true
deployed_at_head
touch "$STUB_STATE/standby-check-enabled"
mkdir -p "$ROOT/${STANDBY_REPORT%/*}"
touch "$ROOT/$STANDBY_REPORT"
before=$failures
run_reconcile
check "exits zero" succeeded
check "disables the standby check" standby_timer disable
check "removes the report" test ! -e "$ROOT/$STANDBY_REPORT"
show_output_on_failure "$before"

new_case "a node with machines, FILONE_MACHINE left out"
as_machine "" true
before=$failures
run_reconcile
check "exits non-zero" failed
check "says which setting is missing" said "does not say which one this box is"
check "deploys nothing" no_deploys
show_output_on_failure "$before"

finish
