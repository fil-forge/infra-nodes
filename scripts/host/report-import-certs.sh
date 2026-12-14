#!/usr/bin/env bash
# Report when the import service's mutual-TLS certificates expire to Alloy's
# textfile collector, as import_certs.prom:
#
#   import_tls_not_after_timestamp{cert="ca", name}      each CA in the client
#                                                        CA bundle the service
#                                                        trusts
#   import_tls_not_after_timestamp{cert="server", name}  the service's own
#                                                        certificate
#   import_tls_not_after_timestamp{cert="client", name}  the newest unrevoked
#                                                        certificate the PKI
#                                                        store holds for each
#                                                        allow-listed client
#
# The value is the certificate's notAfter as Unix time, and name is its common
# name. The CA and server values come from client-ca.pem and server.pem, the
# files deploy-import.sh renders for the service, so they say what the service
# runs with. While the bundle holds two CAs, during a CA switch, each has its
# own series; two certificates with the same name report the earlier expiry.
#
# The client values come from the node's OpenBao PKI engine at import-pki,
# read with the host token: the newest certificate, by notBefore, for each name
# in IMPORT_SERVICE_ALLOWED_CLIENTS. A client whose certificate was not signed
# there, such as one from the CA it replaced, has no series. Until the engine
# is mounted, the client series are left out and the run still succeeds. Once
# it is mounted, a list the host token is refused fails the run.
#
# A node whose apps compose.yml has no import-service gets no file. A rendered
# file that is missing, as on a reboot before the import service is deployed
# again, leaves its series out of the report.
#
# Runs from filone-import-certs.timer every fifteen minutes; the import
# service's runbook enables the timer. Run it by hand, as root, to report now.
# It reads and changes nothing but its own file, so it takes no lock. When
# OpenBao cannot be read, the last report stays in place and the run fails:
# node_textfile_mtime_seconds for the file then stops moving.
#
# Usage:
#   scripts/host/report-import-certs.sh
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

PROM="$FILONE_METRICS_DIR/import_certs.prom"
SERVICE_SECRETS="$FILONE_SECRETS_DIR/import-service"
PKI_MOUNT=import-pki

# Read without interpolation, as deploy-import.sh does, so a node whose
# settings are still placeholders is read the same as one that runs.
apps_services="$(docker compose --project-directory "$FILONE_NODE_DIR/apps" -p filone-apps \
  config --no-interpolate --services)" ||
  die "could not read the services in nodes/$FILONE_NODE/apps/compose.yml"
if ! grep -qx import-service <<<"$apps_services"; then
  rm -f "$PROM"
  exit 0
fi

work="$(mktemp -d "${TMPDIR:-/tmp}/import-certs.XXXXXX")"
tmp=""
trap 'rm -rf "$work"; [ -z "$tmp" ] || rm -f "$tmp"' EXIT

# One line per certificate in a PEM file: notBefore and notAfter as Unix time,
# then the common name, tab-separated. Anything in the file that is not a
# certificate is skipped.
cert_lines() { # cert_lines <pem file>
  local line block="" in_cert=0 dates subject cn
  while IFS= read -r line || [ -n "$line" ]; do
    case "$line" in
      "-----BEGIN CERTIFICATE-----") in_cert=1; block="$line"$'\n' ;;
      "-----END CERTIFICATE-----")
        [ "$in_cert" -eq 1 ] || continue
        in_cert=0
        block+="$line"$'\n'
        dates="$(openssl x509 -noout -startdate -enddate <<<"$block")" ||
          die "could not read a certificate in $1"
        subject="$(openssl x509 -noout -subject -nameopt RFC2253 <<<"$block")" ||
          die "could not read a certificate's subject in $1"
        cn="$(sed -n -E -e 's/^subject= ?//' -e 's/^(.*,)?CN=([^,]*).*/\2/p' <<<"$subject")"
        [ -n "$cn" ] || cn="$subject"
        # openssl prints "Jun  3 00:00:00 2027 GMT", which jq reads as UTC. jq's
        # strptime reads month names in the locale's language, so pin it to C.
        LC_ALL=C jq -nRr --arg cn "$cn" '
          [inputs] | map(sub("^not(Before|After)="; "") | strptime("%b %d %H:%M:%S %Y GMT") | mktime)
          | "\(.[0])\t\(.[1])\t\($cn)"
        ' <<<"$dates" ||
          die "could not read a certificate's dates in $1"
        ;;
      *) [ "$in_cert" -eq 0 ] || block+="$line"$'\n' ;;
    esac
  done <"$1"
}

# The series, one per line as "<cert>\t<name>\t<not after>", in $work/series.
: >"$work/series"

ca_file="$SERVICE_SECRETS/client-ca.pem"
if [ -f "$ca_file" ]; then
  cert_lines "$ca_file" >"$work/ca"
  awk -F '\t' '{ print "ca\t" $3 "\t" $2 }' "$work/ca" >>"$work/series"
else
  echo "no $ca_file; the CA series are left out until deploy-import.sh renders it"
fi

server_file="$SERVICE_SECRETS/server.pem"
if [ -f "$server_file" ]; then
  # The first certificate is the service's own; any after it is a chain.
  cert_lines "$server_file" >"$work/server"
  awk -F '\t' 'NR == 1 { print "server\t" $3 "\t" $2 }' "$work/server" >>"$work/series"
else
  echo "no $server_file; the server series is left out until deploy-import.sh renders it"
fi

# bao dies when there is no token, and its message would go to the error
# files below, which the run deletes; say it here instead.
[ -n "${BAO_TOKEN:-}" ] || [ -s "$FILONE_BAO_TOKEN_FILE" ] ||
  die "no OpenBao token at $FILONE_BAO_TOKEN_FILE; run provision-platform.sh first"

# With -format=json the CLI answers a LIST with nothing under the path, mount
# or no mount, by printing {} and exiting 2: there is no client to report
# either way. A token whose policy does not cover the path is refused with a
# 403 whether or not the mount exists, so reading the CA, which needs no token,
# tells those apart: a missing mount answers "No value found", or a 403 to a
# token with no policy for it, and a mounted engine answers. A missing mount is
# skipped; a mounted engine the host token may not list fails the run, as does
# anything else, such as a sealed or unreachable OpenBao.
if bao list -format=json "$PKI_MOUNT/certs" </dev/null >"$work/serials" 2>"$work/list-error"; then
  jq -r '.[]' "$work/serials" >"$work/serial-lines" ||
    die "could not read the list of $PKI_MOUNT certificates as JSON"
elif [ "$(jq -c . "$work/serials" 2>/dev/null)" = "{}" ]; then
  echo "OpenBao's $PKI_MOUNT holds no certificates, or is not mounted yet; the client series are left out"
  : >"$work/serial-lines"
elif ! grep -q "Code: 403" "$work/list-error"; then
  cat "$work/list-error" >&2
  die "could not list the certificates in OpenBao's $PKI_MOUNT"
elif bao read -format=json "$PKI_MOUNT/cert/ca" </dev/null >/dev/null 2>"$work/ca-error"; then
  cat "$work/list-error" >&2
  die "OpenBao's $PKI_MOUNT is mounted but the host token may not list its certificates; does the host policy cover $PKI_MOUNT/certs?"
elif grep -q -e "No value found" -e "Code: 403" "$work/ca-error"; then
  echo "OpenBao has no $PKI_MOUNT engine yet; the client series are left out"
  : >"$work/serial-lines"
else
  cat "$work/list-error" "$work/ca-error" >&2
  die "could not tell whether OpenBao's $PKI_MOUNT is mounted"
fi

allowed=",${IMPORT_SERVICE_ALLOWED_CLIENTS:-},"
: >"$work/clients"
while IFS= read -r serial; do
  [ -n "$serial" ] || continue
  # Not from the loop's input: docker exec -i would read the rest of the list.
  bao read -format=json "$PKI_MOUNT/cert/$serial" </dev/null >"$work/cert.json" ||
    die "could not read certificate $serial from OpenBao's $PKI_MOUNT"
  revoked="$(jq -r '.data.revocation_time // 0' "$work/cert.json")" ||
    die "could not read certificate $serial from OpenBao's $PKI_MOUNT as JSON"
  [ "$revoked" = 0 ] || continue
  jq -r '.data.certificate' "$work/cert.json" >"$work/cert.pem"
  cert_lines "$work/cert.pem" >"$work/cert.lines"
  while IFS=$'\t' read -r not_before not_after cn; do
    case "$allowed" in
      *",$cn,"*) printf '%s\t%s\t%s\n' "$cn" "$not_before" "$not_after" >>"$work/clients" ;;
    esac
  done <"$work/cert.lines"
done <"$work/serial-lines"

# The newest certificate per name: the latest notBefore, then the latest
# notAfter.
sort -t $'\t' -k1,1 -k2,2nr -k3,3nr "$work/clients" |
  awk -F '\t' '!seen[$1]++ { print "client\t" $1 "\t" $3 }' >>"$work/series"

# Written aside and moved, as deploy.prom is, so a scrape never reads half a
# file. The family is declared once, here, and in no other file.
tmp="$(mktemp "$FILONE_METRICS_DIR/.import-certs.XXXXXX")"
{
  echo "# HELP import_tls_not_after_timestamp Unix time a certificate of the import service's mutual TLS expires."
  echo "# TYPE import_tls_not_after_timestamp gauge"
  # The earliest expiry for a cert and name that appear twice.
  sort -t $'\t' -k1,1 -k2,2 -k3,3n "$work/series" |
    awk -F '\t' '
      !seen[$1 FS $2]++ {
        name = $2
        gsub(/\\/, "\\\\", name)
        gsub(/"/, "\\\"", name)
        printf "import_tls_not_after_timestamp{cert=\"%s\",name=\"%s\"} %s\n", $1, name, $3
      }'
} >"$tmp"

chmod 0644 "$tmp"
mv "$tmp" "$PROM"
tmp=""
