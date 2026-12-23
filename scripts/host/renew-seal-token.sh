#!/usr/bin/env bash
# Renew the token this node's OpenBao unseals with.
#
# Runs daily from filone-seal-token-renew.timer. OpenBao renews this token itself
# while it is running, through the lifetime watcher on its transit seal, so this
# covers the window where the box is up and that watcher is not: a container
# stopped for debugging, or one crash-looping after a bad deploy, for longer than
# the token's period. Let the period lapse and the node cannot unseal, which
# needs an operator and a new token from central.
#
# Renewing needs no local OpenBao: the token is central's, so this is one HTTPS
# call from the host to central. Unsealing is the operation that needs the local
# server, which is why a stopped one cannot keep its own token alive.
#
# A box that is off renews nothing either way. It comes back to a live token for
# as long as it was off for less than the period, and to a dead one after that.
#
# The daily run also finds a revoked token on the day it is revoked, rather than
# at the next restart, when the node would already be unable to unseal.
#
# Each run reports its outcome to Alloy's textfile collector, as
# seal_token_renew.prom, so that a renewal that fails is seen the day it fails
# and not at the restart that cannot unseal:
#
#   openbao_seal_token_renew_success                      1 when the last run
#                                                         renewed the token,
#                                                         else 0
#   openbao_seal_token_renew_last_success_timestamp_seconds
#                                                         when a run last
#                                                         renewed it, Unix time;
#                                                         left out until one has
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

filone_init

PROM="$FILONE_METRICS_DIR/seal_token_renew.prom"
LAST_SUCCESS_METRIC=openbao_seal_token_renew_last_success_timestamp_seconds

# Written when the script ends, whichever way it ends, so every exit past this
# point is reported. A failed run keeps the time of the last good one. Written
# aside and moved, so a scrape never reads half a file, and a failure to write
# it never replaces the script's own exit status.
report() { # report <exit status>
  local success=0 last_success tmp
  if [ "$1" -eq 0 ]; then
    success=1
    last_success="$(date +%s)"
  else
    last_success="$(sed -n "s/^$LAST_SUCCESS_METRIC //p" "$PROM" 2>/dev/null || true)"
  fi
  tmp="$(mktemp "$FILONE_METRICS_DIR/.seal-token-renew.XXXXXX")" || return 0
  if ! {
    echo "# HELP openbao_seal_token_renew_success Whether the last run renewed the OpenBao seal token at central."
    echo "# TYPE openbao_seal_token_renew_success gauge"
    echo "openbao_seal_token_renew_success $success"
    if [ -n "$last_success" ]; then
      echo "# HELP $LAST_SUCCESS_METRIC Unix time a run last renewed the OpenBao seal token."
      echo "# TYPE $LAST_SUCCESS_METRIC gauge"
      echo "$LAST_SUCCESS_METRIC $last_success"
    fi
  } >"$tmp" || ! chmod 0644 "$tmp" || ! mv "$tmp" "$PROM"; then
    rm -f "$tmp"
  fi
}
trap 'status=$?; report "$status"; exit "$status"' EXIT

[ -r "$FILONE_SEAL_TOKEN_FILE" ] || die "no seal token at $FILONE_SEAL_TOKEN_FILE"

central_addr="$(central_seal_addr)"

# curl puts --header values in its own argv, where anything on the host that can
# read /proc can take the token while the request is in flight, so the header
# goes in on stdin. printf is a shell builtin and never gets an argv of its own.
response="$(printf 'X-Vault-Token: %s\n' "$(cat "$FILONE_SEAL_TOKEN_FILE")" |
  curl -sS --max-time 30 -w '\n%{http_code}' --header @- \
    --request POST "$central_addr/v1/auth/token/renew-self")"

status="$(printf '%s' "$response" | tail -1)"
body="$(printf '%s' "$response" | sed '$d')"

case "$status" in
  200)
    ttl="$(printf '%s' "$body" | python3 -c \
      'import json,sys; print(json.load(sys.stdin)["auth"]["lease_duration"])' 2>/dev/null || echo unknown)"
    echo "seal token renewed at $central_addr, ${ttl}s remaining"
    ;;
  403)
    # The kill lever, seen from this end. A revoked token is a deliberate act at
    # central, and the node keeps running until something restarts OpenBao.
    die "central refused to renew the seal token (403). It has been revoked or has expired.
       This node cannot unseal after its next restart until an operator mints a new token."
    ;;
  *)
    die "renewing the seal token failed with HTTP $status: $body"
    ;;
esac
