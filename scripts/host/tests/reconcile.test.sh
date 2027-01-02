#!/usr/bin/env bash
# Tests for scripts/host/reconcile.sh, run from any machine:
#
#   scripts/host/tests/reconcile.test.sh
#
# Covers what a pass deploys: the platform and the apps, the Bucket
# Intelligence and import service retries, the import service's firewall, the
# compatibility server's project, an
# unhealthy import replica restarted alone, and that a failed apps deploy or an
# unreachable OpenBao fails the pass. reconcile.postgres-wal.test.sh covers the
# Postgres WAL report every pass writes, and reconcile.machines.test.sh a node
# with machines.
#
# reconcile.testlib.sh holds the stubs and helpers, and says how each case runs.
set -euo pipefail

# shellcheck source=reconcile.testlib.sh
. "$(dirname "$0")/reconcile.testlib.sh"

new_case "onboarded"
bao_put ingot hilt_proof proof
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys the platform" deployed deploy-platform.sh
check "deploys the apps" deployed deploy-apps.sh
check "gives Postgres the directory of its socket" test -d "$ROOT/run/fil-one/postgres"
show_output_on_failure "$before"

new_case "not onboarded"
# No hilt proof, so the apps deploy refuses. The pass has to fail rather than
# go green with the apps down.
before=$failures
run_reconcile
check "exits non-zero" failed
check "attempts the apps deploy" deployed deploy-apps.sh
show_output_on_failure "$before"

new_case "OpenBao sealed or unreachable"
touch "$STUB_STATE/bao-down"
before=$failures
run_reconcile
check "exits non-zero" failed
check "deploys nothing" not_deployed deploy-platform.sh
check "does not stamp the reconcile pass" eval '! stamped reconcile'
show_output_on_failure "$before"

new_case "appliancectl cannot be updated"
bao_put ingot hilt_proof proof
touch "$STUB_STATE/fail-install-appliancectl.sh"
before=$failures
run_reconcile
check "exits zero" succeeded
check "tried before any deploy" test "$(cat "$STUB_STATE/appliancectl")" = 0
check "installs no blob sync keys on a node without machines" test -z "$(grep '^appliancectl' "$STUB_STATE/calls")"
check "warns" said "WARNING: appliancectl was not updated"
check "deploys the platform" deployed deploy-platform.sh
check "deploys the apps" deployed deploy-apps.sh
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "deployed, nothing to retry"
deployed_at_head
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys nothing" no_deploys
show_output_on_failure "$before"

new_case "a node that lost its machines directory after its blob sync was set up"
deployed_at_head
mkdir -p "$ROOT/root/.ssh"
grep -oE '# Written by appliancectl blob-sync install[^\\"]*' \
  "$SCRIPTS/../../appliancectl/internal/blobsync/keys.go" >"$ROOT/root/.ssh/authorized_keys2"
before=$failures
run_reconcile
check "exits zero" succeeded
check "lets the blob sync remove what it installed" grep -qxF "appliancectl blob-sync install" "$STUB_STATE/calls"
echo "ssh-ed25519 AAAAOPERATOR operator" >"$ROOT/root/.ssh/authorized_keys2"
: >"$STUB_STATE/calls"
run_reconcile
check "leaves an authorized_keys2 of an operator's alone" test -z "$(grep '^appliancectl' "$STUB_STATE/calls")"
show_output_on_failure "$before"

new_case "deployed, an import service deploy to retry"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/import-retry"
before=$failures
run_reconcile
check "exits zero" succeeded
check "retries the import service" deployed deploy-import.sh
check "and nothing else" only_deployed deploy-import.sh
check "says so" said "the import service has a deploy to retry"
show_output_on_failure "$before"

current="deployed, the import service retry fails"
touch "$STUB_STATE/fail-deploy-import.sh"
before=$failures
run_reconcile
check "exits zero" succeeded
check "retried it" deployed deploy-import.sh
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

export CASE_COMPAT=1 CASE_COMPAT_ENABLED=true
new_case "the compatibility server switched on, never deployed"
unset CASE_COMPAT CASE_COMPAT_ENABLED
deployed_at_head
rm "$ROOT/mnt/fil-one/control/state/revisions/compat"
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys the compatibility server" deployed deploy-compat.sh
check "and nothing else" only_deployed deploy-compat.sh
show_output_on_failure "$before"

current="the compatibility server deployed, its deploy fails on a retry"
git -C "$CHECKOUT" rev-parse HEAD >"$ROOT/mnt/fil-one/control/state/revisions/compat"
touch "$ROOT/mnt/fil-one/control/state/compat-retry" "$STUB_STATE/fail-deploy-compat.sh"
before=$failures
run_reconcile
check "exits zero, since Piri and Ingot are not involved" succeeded
check "retried it" deployed deploy-compat.sh
check "says so" said "the compatibility server has a deploy to retry"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

export CASE_COMPAT=1
new_case "the compatibility server switched off, nothing left"
unset CASE_COMPAT
deployed_at_head
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys nothing" no_deploys
show_output_on_failure "$before"

export CASE_COMPAT=1 CASE_COMPAT_ENABLED=true CASE_COMPAT_DC_NAME=PLACEHOLDER
new_case "the compatibility server switched on, a setting still a placeholder"
unset CASE_COMPAT CASE_COMPAT_ENABLED CASE_COMPAT_DC_NAME
deployed_at_head
rm "$ROOT/mnt/fil-one/control/state/revisions/compat"
before=$failures
run_reconcile
check "exits zero" succeeded
check "deploys nothing" no_deploys
show_output_on_failure "$before"

export CASE_COMPAT=1
new_case "the compatibility server switched off, containers left"
unset CASE_COMPAT
deployed_at_head
echo compat-server-id >"$STUB_STATE/compat-containers"
before=$failures
run_reconcile
check "exits zero" succeeded
check "runs the compat deploy, which removes them" deployed deploy-compat.sh
check "and nothing else" only_deployed deploy-compat.sh
show_output_on_failure "$before"

new_case "the compatibility server's directory removed, containers left"
deployed_at_head
echo compat-server-id >"$STUB_STATE/compat-containers"
before=$failures
run_reconcile
check "exits zero" succeeded
check "runs the compat deploy, which removes them" deployed deploy-compat.sh
check "says so" said "the compatibility server is switched off, unconfigured or removed but has containers left"
show_output_on_failure "$before"

new_case "deployed, the import service deployed before"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256"
touch "$STUB_STATE/import-container"
before=$failures
run_reconcile
check "exits zero" succeeded
check "applies the import service's firewall" deployed import-firewall.sh
check "and deploys nothing" only_deployed import-firewall.sh
show_output_on_failure "$before"

current="deployed, the import service deployed before, its firewall fails with the table loaded"
touch "$STUB_STATE/fail-import-firewall.sh" "$STUB_STATE/firewall-loaded"
before=$failures
run_reconcile
check "exits zero" succeeded
check "tried the firewall" deployed import-firewall.sh
check "warns" said "WARNING: the import service's firewall"
check "says the loaded table stays" said "the loaded table stays in force as it is"
check "leaves the service running" not_stopped
check "asks for no retry" test ! -e "$ROOT/mnt/fil-one/control/state/import-retry"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "deployed, with the legacy account database link"
deployed_at_head
touch "$ROOT/etc/fil-one/legacy-db-link.conf" "$STUB_STATE/fail-setup-legacy-db-link.sh"
before=$failures
run_reconcile
check "exits zero when its firewall fails" succeeded
check "tried the link's firewall alone" only_deployed setup-legacy-db-link.sh
check "warns" said "WARNING: the legacy account database link's firewall"
show_output_on_failure "$before"

new_case "deployed, the import service deployed before, its firewall fails with no table"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256" "$STUB_STATE/fail-import-firewall.sh"
touch "$STUB_STATE/import-container"
before=$failures
run_reconcile
check "exits zero" succeeded
check "asks whether the table is loaded" deployed "import-firewall.sh loaded"
check "warns" said "stopping the import service so its port is not open to every address"
check "stops the service" stopped filone-import-service
check "leaves a retry for the next pass" test -e "$ROOT/mnt/fil-one/control/state/import-retry"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

current="deployed, the import service's firewall fails with no table, the next pass"
rm -f "$STUB_STATE/fail-import-firewall.sh"
: >"$STUB_STATE/calls"
before=$failures
run_reconcile
check "exits zero" succeeded
check "runs the service's deploy, which loads the table and starts it" deployed deploy-import.sh
check "stops nothing" not_stopped
show_output_on_failure "$before"

# A deploy that rendered a changed file forgot the hash, then failed before it
# recreated the service, so the old container still runs with no hash.
new_case "deployed, an old import service container left without the recorded hash"
deployed_at_head
touch "$STUB_STATE/import-container"
before=$failures
run_reconcile
check "exits zero" succeeded
check "applies the import service's firewall" deployed import-firewall.sh
check "and deploys nothing" only_deployed import-firewall.sh
show_output_on_failure "$before"

current="deployed, an old import service container left without the recorded hash, its firewall fails with no table"
touch "$STUB_STATE/fail-import-firewall.sh"
: >"$STUB_STATE/calls"
before=$failures
run_reconcile
check "exits zero" succeeded
check "warns" said "stopping the import service so its port is not open to every address"
check "stops the service" stopped filone-import-service
check "leaves a retry for the next pass" test -e "$ROOT/mnt/fil-one/control/state/import-retry"
show_output_on_failure "$before"

# With IMPORT_SERVICE_REPLICAS set, the load balancer publishes the port, and
# the replicas, which Compose names itself, publish nothing.
new_case "deployed with replicas, the import service's firewall fails with no table"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256" "$STUB_STATE/fail-import-firewall.sh"
touch "$STUB_STATE/import-lb-container"
before=$failures
run_reconcile
check "exits zero" succeeded
check "stops the load balancer" stopped filone-import-lb
check "says there is no single process to stop" said "filone-import-service does not exist"
check "leaves a retry for the next pass" test -e "$ROOT/mnt/fil-one/control/state/import-retry"
show_output_on_failure "$before"

new_case "deployed with replicas, a load balancer left without the recorded hash"
deployed_at_head
touch "$STUB_STATE/import-lb-container"
before=$failures
run_reconcile
check "exits zero" succeeded
check "applies the import service's firewall" deployed import-firewall.sh
check "and deploys nothing" only_deployed import-firewall.sh
show_output_on_failure "$before"

current="deployed with replicas, a load balancer left without the recorded hash, its firewall fails with no table"
touch "$STUB_STATE/fail-import-firewall.sh"
: >"$STUB_STATE/calls"
before=$failures
run_reconcile
check "exits zero" succeeded
check "stops the load balancer" stopped filone-import-lb
show_output_on_failure "$before"

new_case "deployed, no import service container, no recorded hash and Docker does not answer"
deployed_at_head
touch "$STUB_STATE/docker-not-answering"
before=$failures
run_reconcile
check "exits zero" succeeded
check "leaves the import service's firewall alone" not_deployed import-firewall.sh
show_output_on_failure "$before"

new_case "deployed, the import service's firewall fails with no table and it cannot be stopped"
deployed_at_head
touch "$STUB_STATE/import-container"
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256" \
  "$STUB_STATE/fail-import-firewall.sh" "$STUB_STATE/docker-stop-fails"
before=$failures
run_reconcile
check "exits non-zero" failed
check "says why" said "could not stop filone-import-service"
check "does not stamp the reconcile pass" eval '! stamped reconcile'
show_output_on_failure "$before"

# What a node set back to placeholders leaves: deploy-import.sh removed the
# container and kept the configuration hash.
new_case "deployed, the import service's firewall fails with no table and no container"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256" \
  "$STUB_STATE/fail-import-firewall.sh" "$STUB_STATE/docker-no-container"
before=$failures
run_reconcile
check "exits zero" succeeded
check "says there is nothing to stop" said "filone-import-service does not exist"
check "stops nothing" not_stopped
check "leaves a retry for the next pass" test -e "$ROOT/mnt/fil-one/control/state/import-retry"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "deployed, the import service's firewall fails with no table and Docker does not answer"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256" \
  "$STUB_STATE/fail-import-firewall.sh" "$STUB_STATE/docker-not-answering"
before=$failures
run_reconcile
check "exits non-zero" failed
check "says why" said "could not ask Docker whether filone-import-service exists"
check "does not stamp the reconcile pass" eval '! stamped reconcile'
show_output_on_failure "$before"

# The marker is a link into a directory that does not exist, so it cannot be
# written.
new_case "deployed, the import service's firewall fails with no table and the retry cannot be written"
deployed_at_head
touch "$STUB_STATE/import-container"
touch "$ROOT/mnt/fil-one/control/state/apps-import-service.sha256" "$STUB_STATE/fail-import-firewall.sh"
ln -s "$CASE/nowhere/import-retry" "$ROOT/mnt/fil-one/control/state/import-retry"
before=$failures
run_reconcile
check "stops the service first" stopped filone-import-service
check "exits non-zero" failed
check "says why" said "could not write $ROOT/mnt/fil-one/control/state/import-retry"
check "does not stamp the reconcile pass" eval '! stamped reconcile'
show_output_on_failure "$before"

# A replica whose healthcheck fails keeps running, and Docker's restart policy
# acts only on one that exits, so each pass restarts it, alone.
CASE_REPLICAS=2
new_case "deployed with replicas, one replica unhealthy"
deployed_at_head
printf 'id-1\nid-2\n' >"$STUB_STATE/import-replicas"
echo id-2 >"$STUB_STATE/unhealthy"
before=$failures
run_reconcile
check "exits zero" succeeded
check "restarts the unhealthy replica" restarted id-2
check "leaves the healthy one" eval '! restarted id-1'
check "says so" said "import-service: container id-2 is unhealthy; restarting it alone"
check "deploys nothing" no_deploys
show_output_on_failure "$before"

current="deployed with replicas, one replica unhealthy, the restart fails"
touch "$STUB_STATE/docker-restart-fails"
: >"$STUB_STATE/calls"
before=$failures
run_reconcile
check "exits zero" succeeded
check "warns" said "WARNING: could not restart the import service's unhealthy replicas"
check "stamps the reconcile pass" stamped reconcile
show_output_on_failure "$before"

new_case "deployed with replicas, every replica healthy"
deployed_at_head
printf 'id-1\nid-2\n' >"$STUB_STATE/import-replicas"
before=$failures
run_reconcile
check "exits zero" succeeded
check "restarts nothing" restarted_none
show_output_on_failure "$before"
CASE_REPLICAS=

# One process carries the same compose label. Its deploy recreates it when it
# is unhealthy; a pass leaves it alone.
new_case "deployed as one process, unhealthy"
deployed_at_head
echo id-1 >"$STUB_STATE/import-replicas"
echo id-1 >"$STUB_STATE/unhealthy"
before=$failures
run_reconcile
check "exits zero" succeeded
check "restarts nothing" restarted_none
check "deploys nothing" no_deploys
show_output_on_failure "$before"

new_case "deployed, both retries"
deployed_at_head
touch "$ROOT/mnt/fil-one/control/state/import-retry" "$ROOT/mnt/fil-one/control/state/rag-retry"
before=$failures
run_reconcile
check "exits zero" succeeded
check "retries Bucket Intelligence" deployed deploy-rag.sh
check "retries the import service" deployed deploy-import.sh
check "deploys no app" not_deployed deploy-apps.sh
show_output_on_failure "$before"

new_case "an apps deploy with an import retry pending"
bao_put ingot hilt_proof proof
touch_state="$ROOT/mnt/fil-one/control/state"
mkdir -p "$touch_state"
touch "$touch_state/import-retry"
before=$failures
run_reconcile
check "deploys the apps" deployed deploy-apps.sh
check "leaves the import service to the apps deploy" not_deployed deploy-import.sh
show_output_on_failure "$before"

finish
