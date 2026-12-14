#!/usr/bin/env bash
# Tests for scripts/host/bootstrap-prod-us-east-2.sh: refusing the SSH rules
# and Docker state it finds.
# Run from any machine:
#
#   scripts/host/tests/bootstrap-prod-us-east-2.ssh-and-docker-checks.test.sh
#
# bootstrap-prod-us-east-2.testlib.sh holds the stubs and helpers, and says how
# each case runs.
set -euo pipefail

# shellcheck source=bootstrap-prod-us-east-2.testlib.sh
. "$(dirname "$0")/bootstrap-prod-us-east-2.testlib.sh"

echo "bootstrap-prod-us-east-2.sh"

# --- Verify failures: SSH rules and Docker -----------------------------------

new_case "jump host address unset"
JUMP_HOST_ADDRESS_UNSET=1 expect_check_failure "jump host address"

new_case "jump host address out of range"
JUMP_ADDRESS=192.0.2.300 expect_check_failure "jump host address"

new_case "no SSH rule for the jump host"
write_ufw_status "22/tcp                     ALLOW       $OTHER"
expect_check_failure "ssh rule"

new_case "SSH rule for a network without the jump host"
write_ufw_status "22/tcp                     ALLOW       198.51.100.0/24"
expect_check_failure "ssh rule"

new_case "SSH denied from the jump host"
write_ufw_status "22/tcp                     DENY        $JUMP"
expect_check_failure "ssh rule"

new_case "SSH denied from the jump host before the rule admitting it"
write_ufw_status "Anywhere                   DENY IN     $JUMP" "22/tcp                     ALLOW       $JUMP"
expect_check_failure "ssh rule"
check "names the rule that comes first" said "Anywhere                   DENY IN     $JUMP"

new_case "SSH rejected from everywhere before the rule admitting it"
write_ufw_status "22/tcp                     REJECT      Anywhere" "22/tcp                     ALLOW       $JUMP"
expect_check_failure "ssh rule"

new_case "SSH denied on a port range before the rule admitting it"
write_ufw_status "20:30/tcp                  DENY        192.0.2.0/24" "22/tcp                     ALLOW       $JUMP"
expect_check_failure "ssh rule"

new_case "SSH denied by a rule whose comment holds an action word"
write_ufw_status "22/tcp                     DENY        $JUMP                       # was ALLOW 22" \
  "22/tcp                     ALLOW       $JUMP"
expect_check_failure "ssh rule"

new_case "rule for another port"
write_ufw_status "2222/tcp                   ALLOW       $JUMP"
expect_check_failure "ssh rule"

new_case "SSH rule admitting the jump host on one interface only"
write_ufw_status "OpenSSH on eth0            ALLOW       $JUMP/32"
expect_check_failure "ssh rule"

new_case "SSH rule admitting the jump host to one address only"
write_ufw_status "203.0.113.5 22/tcp         ALLOW       $JUMP"
expect_check_failure "ssh rule"

new_case "UFW inactive"
printf 'Status: inactive\n' >"$STATE/ufw-status"
expect_check_failure "ufw active"

new_case "filone network on another subnet"
echo 10.99.0.0/16 >"$STATE/network-subnet"
expect_check_failure "filone network"

new_case "container list unreadable"
touch "$STATE/ps-fails"
expect_check_failure "docker idle"

new_case "no daemon.json while containers run"
echo 0123456789ab >"$STATE/containers"
expect_check_failure "docker idle"

new_case "no daemon.json while stopped containers exist"
echo 0123456789ab >"$STATE/stopped-containers"
expect_check_failure "docker idle"

new_case "Docker daemon down"
touch "$STATE/daemon-down"
expect_check_failure "docker daemon"

new_case "Docker daemon down while daemon.json matches"
mkdir -p "$ROOT/etc/docker"
printf '{\n  "log-driver": "json-file",\n  "log-opts": {\n    "max-size": "50m",\n    "max-file": "5"\n  }\n}\n' \
  >"$ROOT/etc/docker/daemon.json"
ROOT_BEFORE="$(root_tree)"
touch "$STATE/daemon-down"
expect_check_failure "docker daemon"

finish
