#!/usr/bin/env bash
# Tests for scripts/host/bootstrap-prod-us-east-2.sh: the SSH rules it accepts.
# Run from any machine:
#
#   scripts/host/tests/bootstrap-prod-us-east-2.ssh-rules.test.sh
#
# bootstrap-prod-us-east-2.testlib.sh holds the stubs and helpers, and says how
# each case runs.
set -euo pipefail

# shellcheck source=bootstrap-prod-us-east-2.testlib.sh
. "$(dirname "$0")/bootstrap-prod-us-east-2.testlib.sh"

echo "bootstrap-prod-us-east-2.sh"

# --- Accepted SSH rules ------------------------------------------------------

new_case "denials for other ports, protocols and addresses before the SSH rule"
write_ufw_status "80,443/tcp                 DENY        $JUMP" "53/udp                     DENY        Anywhere" \
  "22/tcp                     DENY        $OTHER" "Anywhere                   DENY OUT    $JUMP" \
  "22/tcp                     ALLOW       $JUMP"
expect_success

new_case "a denial after the SSH rule"
write_ufw_status "22/tcp                     ALLOW       $JUMP" "Anywhere                   DENY        Anywhere"
expect_success

new_case "SSH rule with LIMIT"
write_ufw_status "22/tcp                     LIMIT IN    $JUMP"
expect_success

new_case "SSH rule for a network holding the jump host"
write_ufw_status "22                         ALLOW IN    192.0.2.0/24"
expect_success

new_case "SSH rule by profile"
write_ufw_status "OpenSSH                    ALLOW       $JUMP/32"
expect_success

new_case "SSH rule with a comment"
write_ufw_status "22/tcp                     ALLOW       $JUMP                       # jump host DENY nothing"
expect_success

finish
