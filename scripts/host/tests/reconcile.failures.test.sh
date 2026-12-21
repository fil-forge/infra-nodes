#!/usr/bin/env bash
# Tests for the failure report of scripts/host/reconcile.sh, run from any
# machine:
#
#   scripts/host/tests/reconcile.failures.test.sh
#
# Covers deploy-failure.prom: which phase a failed pass names, that a pass
# which succeeds removes the file, and that a pass that deploys nothing and
# succeeds leaves none. The peer link's phase is in reconcile.machines.test.sh.
#
# reconcile.testlib.sh holds the stubs and helpers, and says how each case runs.

# shellcheck source=reconcile.testlib.sh
. "$(dirname "$0")/reconcile.testlib.sh"

new_case "a platform deploy fails and the apps deploy succeeds"
bao_put ingot hilt_proof proof
touch "$STUB_STATE/fail-deploy-platform.sh"
before=$failures
run_reconcile
check "exits non-zero" failed
check "still deploys the apps" deployed deploy-apps.sh
check "reports the platform" failed_in platform
check "and nothing else" failure_phases 1
check "says so in the log" said "the reconcile pass failed in: platform"
check "leaves no temporary file" no_failure_temp
show_output_on_failure "$before"

new_case "an apps deploy fails and the platform deploy succeeds"
bao_put ingot hilt_proof proof
touch "$STUB_STATE/fail-deploy-apps.sh"
before=$failures
run_reconcile
check "exits non-zero" failed
check "reports the apps" failed_in apps
check "and nothing else" failure_phases 1
show_output_on_failure "$before"

new_case "both deploys fail"
touch "$STUB_STATE/fail-deploy-platform.sh" "$STUB_STATE/fail-deploy-apps.sh"
before=$failures
run_reconcile
check "exits non-zero" failed
check "reports the platform" failed_in platform
check "and the apps" failed_in apps
show_output_on_failure "$before"

new_case "OpenBao sealed or unreachable"
touch "$STUB_STATE/bao-down"
before=$failures
run_reconcile
check "exits non-zero" failed
check "reports the phase that was running, which is the token's" failed_in token
show_output_on_failure "$before"

new_case "a pass that failed is followed by one that succeeds"
bao_put ingot hilt_proof proof
touch "$STUB_STATE/fail-deploy-platform.sh"
run_reconcile
rm "$STUB_STATE/fail-deploy-platform.sh"
before=$failures
run_reconcile
check "exits zero" succeeded
check "removes the failure report" no_failure_report
show_output_on_failure "$before"

new_case "a pass that succeeds"
deployed_at_head
before=$failures
run_reconcile
check "exits zero" succeeded
check "writes no failure report" no_failure_report
show_output_on_failure "$before"

finish
