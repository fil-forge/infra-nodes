#!/usr/bin/env bash
# Tests for scripts/host/bootstrap-prod-us-east-2.sh: the machine argument and
# the FILONE_MACHINE it records in node.conf. Run from any machine:
#
#   scripts/host/tests/bootstrap-prod-us-east-2.machine.test.sh
#
# bootstrap-prod-us-east-2.testlib.sh holds the stubs and helpers, and says how
# each case runs.
set -euo pipefail

# shellcheck source=bootstrap-prod-us-east-2.testlib.sh
. "$(dirname "$0")/bootstrap-prod-us-east-2.testlib.sh"

echo "bootstrap-prod-us-east-2.sh"

# --- Refused machines --------------------------------------------------------

new_case "no machine"
NO_ARGUMENTS=1 expect_check_failure machine

new_case "two machines"
expect_check_failure machine a b

for machine in c A ab ''; do
  new_case "machine '$machine'"
  expect_check_failure machine "$machine"
done

for pair in a:b b:a; do
  new_case "node.conf recording machine ${pair%%:*}, run with ${pair#*:}"
  write_node_conf "${pair%%:*}"
  expect_check_failure machine "${pair#*:}"
  check "says which machine node.conf records" \
    said "records this host as machine ${pair%%:*}, not ${pair#*:}"
done

# --- Machine b ---------------------------------------------------------------

new_case "clean first run on machine b"
run_bootstrap b
check "succeeds" succeeded
check "node.conf names machine b" grep -qx 'FILONE_MACHINE=b' "$ROOT/etc/fil-one/node.conf"

current="second run on machine b"
: >"$STATE/calls"
before="$(root_files)"
run_bootstrap b
check "succeeds" succeeded
check "changes nothing" not_called "$CHANGES"
check "leaves every file as it was" test "$(root_files)" = "$before"

# A host bootstrapped before node.conf recorded the machine takes the one it
# is given.
new_case "node.conf recording no machine"
write_node_conf ""
run_bootstrap b
check "succeeds" succeeded
check "node.conf names machine b" grep -qx 'FILONE_MACHINE=b' "$ROOT/etc/fil-one/node.conf"

finish
