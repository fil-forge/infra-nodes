#!/usr/bin/env bash
# Report the TLS certificate this machine's Caddy serves for each of its sites
# to Alloy's textfile collector, as caddy_certs.prom:
#
#   caddy_site_tls_probe_success{host}                    1 when Caddy answered
#                                                         with a certificate
#                                                         that names the host,
#                                                         else 0
#   caddy_site_tls_not_before_timestamp_seconds{host}     when that certificate
#   caddy_site_tls_not_after_timestamp_seconds{host}      became valid and when
#                                                         it expires, Unix time
#
# The values are read from what Caddy serves, by a TLS handshake with the host
# as the server name against Caddy's own listener on this machine's loopback.
# They are what a client of this machine would receive, whichever way Caddy came
# by the certificate, and they move only when Caddy has renewed. A machine whose
# public ports are firewalled to a peer is read the same way: nothing here
# leaves the machine. Only the leaf is read; the chain is not verified, so a
# probe from outside is what says a client would trust it.
#
# The hosts are the site addresses of the checkout's Caddy configuration for
# this machine, `https://<host> {` at the top level of the file, with {$VAR}
# placeholders filled from node.env as Caddy fills them: the host Caddy's file
# where node.conf sets FILONE_HOST_CADDY=true, the platform's Caddyfile
# otherwise. A machine with neither file, or a file that names no host, gets no
# report. A site address that is not a plain host name, such as a wildcard, one
# with a port or the metrics listener's, is not probed.
#
# A host whose probe fails has probe_success 0 and no dates, so the series
# never holds a date Caddy is not serving. The run still succeeds: the handshake
# failing is the answer. It fails only when it cannot read the configuration or
# write its file, and the last report then stays in place and
# node_textfile_mtime_seconds for the file stops moving.
#
# Runs from filone-caddy-certs.timer every fifteen minutes; the runbook enables
# the timer. Run it by hand, as root, to report now. It changes nothing but its
# own file, so it takes no lock.
#
# Usage:
#   scripts/host/report-caddy-certs.sh
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

case "${1:-}" in
  "") ;;
  -h|--help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0 ;;
  *) die "unknown option: $1" ;;
esac

filone_init

PROM="$FILONE_METRICS_DIR/caddy_certs.prom"
# Caddy's HTTPS listener as seen from this machine. Both layouts publish 443 on
# every address, loopback included.
PROBE_ADDRESS=127.0.0.1:443
# A handshake that has not finished by then is a failed probe.
PROBE_TIMEOUT=10

if [ "${FILONE_HOST_CADDY:-false}" = true ]; then
  caddyfile="$FILONE_NODE_DIR/platform/config/caddy/host-caddy.caddy"
else
  caddyfile="$FILONE_NODE_DIR/platform/config/caddy/Caddyfile"
fi
if [ ! -f "$caddyfile" ]; then
  rm -f "$PROM"
  exit 0
fi

work="$(mktemp -d "${TMPDIR:-/tmp}/caddy-certs.XXXXXX")"
tmp=""
trap 'rm -rf "$work"; [ -z "$tmp" ] || rm -f "$tmp"' EXIT

# The host names of the file's top-level `https://<host> {` blocks, one per
# line and each once. Snippets and nested blocks are indented, or open with
# something else, and are not matched; neither is a site without the
# `https://` scheme, a comma-separated list, or a brace on the next line.
site_hosts() { # site_hosts <caddyfile>
  local address rest out var
  while IFS= read -r address; do
    # Caddy's {$VAR} placeholder, read from the environment when the file
    # loads. One pass, so a value is never itself read for placeholders.
    rest="$address"
    out=""
    while [[ "$rest" =~ ^([^{]*)\{\$([A-Za-z_][A-Za-z0-9_]*)\}(.*)$ ]]; do
      var="${BASH_REMATCH[2]}"
      out+="${BASH_REMATCH[1]}"
      rest="${BASH_REMATCH[3]}"
      [ -n "${!var:-}" ] ||
        die "$1 names a site by {\$$var}, which node.env leaves unset or empty"
      out+="${!var}"
    done
    address="$out$rest"
    if [[ "$address" =~ ^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$ ]]; then
      printf '%s\n' "$address"
    else
      echo "not probing the site address $address; only plain host names are" >&2
    fi
  done < <(sed -n -E 's#^https://(([^[:space:]{,]|\{\$[A-Za-z_][A-Za-z0-9_]*\})+)[[:space:]]*\{[[:space:]]*$#\1#p' "$1") |
    awk '!seen[$0]++'
}

hosts="$(site_hosts "$caddyfile")"
if [ -z "$hosts" ]; then
  rm -f "$PROM"
  exit 0
fi

# One line per host, tab-separated: the host, then notBefore and notAfter as
# openssl prints them, empty for a probe that failed.
: >"$work/probes"
while IFS= read -r host; do
  # s_client's own exit status is not read: it can fail after the certificate
  # arrived, as when the server closes first. What matters is whether a
  # certificate arrived and names the host. x509 reads the first one in the
  # output, which is the leaf, and says whether it matches.
  dates=""
  pem="$(timeout "$PROBE_TIMEOUT" openssl s_client -connect "$PROBE_ADDRESS" \
    -servername "$host" </dev/null 2>/dev/null || true)"
  if answer="$(openssl x509 -noout -startdate -enddate -checkhost "$host" <<<"$pem" 2>/dev/null)" &&
    grep -qx "Hostname $host does match certificate" <<<"$answer"; then
    dates="$(sed -n -e 's/^notBefore=//p' -e 's/^notAfter=//p' <<<"$answer" | paste -sd '\t' -)"
  else
    echo "no certificate for $host from $PROBE_ADDRESS" >&2
  fi
  printf '%s\t%s\n' "$host" "${dates:-$'\t'}" >>"$work/probes"
done <<<"$hosts"

# Written aside and moved, so a scrape never reads half a file. Each family is
# declared once, here, and in no other file. openssl prints "Jun  3 00:00:00
# 2027 GMT", which jq reads as UTC; jq reads month names in the locale's
# language, so pin it to C.
tmp="$(mktemp "$FILONE_METRICS_DIR/.caddy-certs.XXXXXX")"
LC_ALL=C jq -nRr '
  def unix: strptime("%b %d %H:%M:%S %Y GMT") | mktime;
  [inputs | split("\t") | {host: .[0], from: .[1], to: .[2]}] as $sites
  | "# HELP caddy_site_tls_probe_success Whether Caddy answered a handshake for the host with a certificate that names it.",
    "# TYPE caddy_site_tls_probe_success gauge",
    ($sites[] | "caddy_site_tls_probe_success{host=\"\(.host)\"} \(if .to != "" then 1 else 0 end)"),
    "# HELP caddy_site_tls_not_before_timestamp_seconds Unix time the certificate Caddy serves for the host became valid.",
    "# TYPE caddy_site_tls_not_before_timestamp_seconds gauge",
    ($sites[] | select(.to != "") | "caddy_site_tls_not_before_timestamp_seconds{host=\"\(.host)\"} \(.from | unix)"),
    "# HELP caddy_site_tls_not_after_timestamp_seconds Unix time the certificate Caddy serves for the host expires.",
    "# TYPE caddy_site_tls_not_after_timestamp_seconds gauge",
    ($sites[] | select(.to != "") | "caddy_site_tls_not_after_timestamp_seconds{host=\"\(.host)\"} \(.to | unix)")
' <"$work/probes" >"$tmp" ||
  die "could not read the certificate dates openssl printed"

chmod 0644 "$tmp"
mv "$tmp" "$PROM"
tmp=""
