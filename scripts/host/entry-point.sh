#!/usr/bin/env bash
# Choose which machine the node's entry point routes clients to, on the machine
# whose host Caddy is the entry point: staging/eu-central-3's machine a.
#
#   entry-point.sh b        route clients to machine b
#   entry-point.sh a        route clients to machine a
#   entry-point.sh status   say which machine the entry point routes to
#
# The target is a flag file, /etc/fil-one/entry-point/b. The host Caddy looks
# for it on every request (filone-entry-point in host-caddy.caddy): while it
# exists a request goes to machine b's Caddy, otherwise machine a serves it.
# Nothing is reloaded, and the file outlives a reboot.
#
# Before it routes to b, it connects to b's Caddy by address and checks that b
# serves a certificate clients accept for every hostname of the node. One
# hostname without one leaves the target where it was.
#
# After a change, and for status, it reads the node's status document through
# the entry point and compares the machine that wrote it with the target. A
# Caddy that cannot read the flag file serves machine a without a word, and
# this is what says so. A switch to b that machine b does not answer is undone,
# and so is one cut short before that check, by Ctrl-C or a dropped session.
# A run that found b the target already leaves the flag file as it is.
#
# Every run writes the target to Alloy's textfile collector, as
# entry_point.prom:
#
#   filone_entry_point_target{target}   1 for the machine the flag file names,
#                                       0 for the other
#
# It moves no data and stops nothing: Postgres, OpenBao, the Piris and Ingot
# stay as they are on both machines. Run as root.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

case "${1:-}" in
  a | b | status) command="$1" ;;
  -h | --help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0 ;;
  *) die "usage: entry-point.sh a|b|status" ;;
esac

filone_init

[ "${FILONE_HOST_CADDY:-false}" = true ] ||
  die "this machine's host Caddy is not the node's entry point (FILONE_HOST_CADDY in
       /etc/fil-one/node.conf). Run this on the machine whose host Caddy is."

FLAG_DIR=/etc/fil-one/entry-point
FLAG="$FLAG_DIR/b"
PROM="$FILONE_METRICS_DIR/entry_point.prom"

hostnames=()
for service in $(piri_services); do
  hostnames+=("$service.$PIRI_HOSTNAME_SUFFIX")
done
hostnames+=("$INGOT_HOSTNAME")
STATUS_URL="https://${hostnames[0]}/.well-known/filone-node-status.json"

target() {
  if [ -e "$FLAG" ]; then echo b; else echo a; fi
}

# Written aside and moved, so a scrape never reads half a file.
report_target() {
  local now tmp
  now="$(target)"
  tmp="$(mktemp "$FILONE_METRICS_DIR/.entry-point.XXXXXX")"
  {
    echo "# HELP filone_entry_point_target Whether the node's entry point routes clients to this machine."
    echo "# TYPE filone_entry_point_target gauge"
    echo "filone_entry_point_target{target=\"a\"} $([ "$now" = a ] && echo 1 || echo 0)"
    echo "filone_entry_point_target{target=\"b\"} $([ "$now" = b ] && echo 1 || echo 0)"
  } >"$tmp"
  chmod 0644 "$tmp"
  mv "$tmp" "$PROM"
}

# The machine that answers through the entry point, into ANSWERED: empty when
# the status document cannot be read or names no machine.
read_answering_machine() {
  local document
  ANSWERED=""
  document="$(curl -fsS --max-time 15 "$STATUS_URL")" || return 0
  ANSWERED="$(jq -r '.machine // empty' <<<"$document" 2>/dev/null || true)"
}

# Whether the machine that answers through the entry point is the target.
# Says what it found either way.
confirm_target() {
  local want
  want="$(target)"
  read_answering_machine
  if [ "$ANSWERED" = "$want" ]; then
    echo "the entry point routes clients to machine $want"
  elif [ -z "$ANSWERED" ]; then
    echo "ERROR: the flag file names machine $want, but could not read the status document at
       $STATUS_URL, or it names no machine." >&2
    return 1
  else
    echo "ERROR: the flag file names machine $want, but machine $ANSWERED answered at
       $STATUS_URL. Check that the host Caddy can read $FLAG_DIR and has loaded
       host-caddy.caddy (scripts/host/reload-staging-host-caddy.sh)." >&2
    return 1
  fi
}

# Any HTTP answer will do: this checks the certificate, and machine b's apps
# may be stopped.
check_certificates() {
  local address host bad=()
  address="$(machine_setting "$FILONE_NODE_DIR" b OPENBAO_ADDRESS)"
  [ -n "$address" ] || die "machines/b/machine.env sets no OPENBAO_ADDRESS, so machine b's address is unknown"
  for host in "${hostnames[@]}"; do
    curl -sS -o /dev/null --max-time 15 --resolve "$host:443:$address" "https://$host/" ||
      bad+=("$host")
  done
  [ "${#bad[@]}" -eq 0 ] ||
    die "machine b at $address serves no valid certificate for: ${bad[*]}
       the entry point still routes clients to machine $(target). 'docker logs' of machine b's
       Caddy says why a certificate was not issued."
}

# Runs on exit while a switch to b is unconfirmed.
switching=false
undo_switch() {
  [ "$switching" = true ] || return 0
  switching=false
  rm -f "$FLAG"
  report_target
}

case "$command" in
  status)
    report_target
    confirm_target
    ;;
  a)
    rm -f "$FLAG"
    report_target
    confirm_target
    ;;
  b)
    check_certificates
    was="$(target)"
    install -d -m 0755 "$FLAG_DIR"
    if [ "$was" = a ]; then
      switching=true
      trap undo_switch EXIT
      trap 'exit 1' INT TERM HUP
    fi
    install -m 0644 /dev/null "$FLAG"
    if ! confirm_target; then
      if [ "$was" = b ]; then
        report_target
        die "machine b was the target before this run: left the flag file in place"
      fi
      undo_switch
      die "undid the switch: the entry point routes clients to machine a again"
    fi
    switching=false
    report_target
    ;;
esac
