#!/usr/bin/env bash
# The import service's capture CA: the CA its mutual TLS trusts for the capture
# boxes' client certificates, and that signs its own server certificate. It
# lives in the PKI engine of this node's OpenBao, so its key is generated there
# and never leaves.
#
# Run by an operator in an SSM session. Every subcommand checks what OpenBao
# returned with `openssl verify -x509_strict` and prints the subject, issuer
# and expiry of each certificate, never a key or a token but the one init mints.
# A certificate that runs out within 30 days gets a warning, and so does a CA
# with less than 210 days left, since from then on it can no longer issue a
# 180-day certificate.
#
#   init            Root token on stdin. Enables the PKI mount, generates the
#                   CA (EC P-256, two years) unless it exists, writes the server
#                   and client roles, the issuer policy and the host policy's
#                   read lines, and mints the issuer token, printed once for
#                   1Password and never stored here. Earlier issuer tokens are
#                   revoked. Safe to re-run, which is also how the issuer token
#                   is replaced.
#   sign <name> [csr-file]
#                   Issuer token on stdin, then the box's CSR on stdin unless a
#                   file is named. <name> must be in
#                   IMPORT_SERVICE_ALLOWED_CLIENTS. Prints the box's
#                   certificate, valid 180 days.
#   server --ip <address>
#                   Root token on stdin. Issues the service's certificate for
#                   the appliance's address, valid 180 days, and writes it and
#                   its key to filone/import-service tls_cert and tls_key.
#   trust [--with-old]
#                   Under the host token. Sets filone/import-service client_ca
#                   to this CA, or with --with-old to this CA and the one in
#                   filone/import-ca ca_cert, for the switch from that CA.
#
# A token on stdin is its first line, or is asked for without echo when stdin
# is a terminal. Every subcommand reads stdin before it runs anything through
# `docker exec -i`, which would otherwise swallow it. The next deploy-import.sh
# renders what server and trust wrote.
#
# Usage:
#   scripts/host/import-ca.sh init
#   scripts/host/import-ca.sh sign <name> [csr-file]
#   scripts/host/import-ca.sh server --ip <address>
#   scripts/host/import-ca.sh trust [--with-old]
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

PKI="$FILONE_IMPORT_PKI_MOUNT"
CA_COMMON_NAME="import-service capture CA"
# Two years. The mount's max-lease-ttl is raised to match, since a mount caps
# what it issues at its own maximum.
CA_TTL=17520h
# 180 days, for the box certificates and the service's.
LEAF_TTL=4320h
# The issuer token's period. OpenBao caps a period at the token store's maximum
# TTL, 32 days unless raised, so the token lapses 32 days after it was minted or
# last used: every sign renews it, and init mints a replacement.
ISSUER_PERIOD=768h
SERVER_COMMON_NAME=import-service
# In the node's KV mount.
SERVICE_PATH=import-service
OLD_CA_PATH=import-ca
# 30 days, in seconds, for openssl x509 -checkend.
WARN_SECONDS=2592000
# 210 days: a CA with less left than a leaf's 180 days and the 30-day warning
# refuses to issue one, since leaf_not_after_behavior is err.
CA_WARN_SECONDS=18144000

usage() {
  awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
}

# Read a token: the first line of stdin, or a prompt without echo on a
# terminal. Prints it, so callers keep it in a variable and never echo it.
read_token() { # read_token <label>
  local token=""
  if [ -t 0 ]; then
    read -rsp "$1: " token
    echo >&2
  else
    IFS= read -r token || true
  fi
  [ -n "$token" ] || die "no $1 given"
  printf '%s' "$token"
}

# One field of the JSON object on stdin's "data", printed with no newline.
json_data_field() { # json_data_field <field>
  python3 -c '
import json, sys

value = (json.load(sys.stdin).get("data") or {}).get(sys.argv[1])
if not value:
    sys.exit("the response carries no data." + sys.argv[1])
sys.stdout.write(value)
' "$1"
}

# The subject, issuer and expiry of each certificate in a PEM file, and a
# warning for any that runs out within 30 days, or for a CA within 210 days.
summarise() { # summarise <pem file>
  local dir="$WORK/summary" cert
  rm -rf "$dir"
  mkdir "$dir"
  awk -v dir="$dir" '
    /-----BEGIN CERTIFICATE-----/ { n++ }
    n { print > (dir "/" n ".pem") }
  ' "$1"
  for cert in "$dir"/*.pem; do
    openssl x509 -in "$cert" -noout -subject -issuer -enddate | sed 's/^/  /' >&2
    if ! openssl x509 -in "$cert" -noout -checkend "$WARN_SECONDS" >/dev/null; then
      echo "  WARNING: this certificate expires within 30 days" >&2
    elif grep -q 'CA:TRUE' < <(openssl x509 -in "$cert" -noout -ext basicConstraints 2>/dev/null) &&
      ! openssl x509 -in "$cert" -noout -checkend "$CA_WARN_SECONDS" >/dev/null; then
      echo "  WARNING: this CA expires within 210 days; it can no longer issue 180-day certificates, so replace it" >&2
    fi
  done
}

# The CA's certificate, read under the host token (or whatever BAO_TOKEN the
# caller exported), into $WORK/ca.pem, and checked as a strict self-signed CA.
fetch_ca() {
  local ca
  ca="$(bao read -field=certificate "$PKI/cert/ca")" ||
    die "could not read the capture CA from $PKI/cert/ca; run '$0 init' first"
  printf '%s\n' "$ca" >"$WORK/ca.pem"
  openssl verify -x509_strict -CAfile "$WORK/ca.pem" "$WORK/ca.pem" >/dev/null ||
    die "the capture CA in $PKI fails strict verification"
}

# Check a leaf the CA issued: strict verification for the purpose given, and
# the extended key usage the purpose names, which Python's TLS checks.
verify_leaf() { # verify_leaf <sslserver|sslclient> <pem file>
  local purpose="$1" cert="$2" usage
  case "$purpose" in
    sslserver) usage="TLS Web Server Authentication" ;;
    sslclient) usage="TLS Web Client Authentication" ;;
  esac
  openssl verify -x509_strict -purpose "$purpose" -CAfile "$WORK/ca.pem" "$cert" >/dev/null ||
    die "the certificate OpenBao returned fails strict verification against the capture CA"
  grep -q "$usage" < <(openssl x509 -in "$cert" -noout -ext extendedKeyUsage 2>/dev/null) ||
    die "the certificate OpenBao returned lacks the extended key usage '$usage'"
}

require_unsealed() {
  bao_is_unsealed || die "OpenBao is sealed; run provision-platform.sh first"
}

# --- init ----------------------------------------------------------------------

cmd_init() {
  [ "$#" -eq 0 ] || die "init takes no arguments"
  echo "=== import capture CA: init ($FILONE_NODE) ===" >&2
  [ -t 0 ] && echo "  Paste this node's root token from 1Password. It is not echoed here." >&2
  BAO_TOKEN="$(read_token "root token")" || exit 1
  export BAO_TOKEN
  require_unsealed

  if bao read "sys/mounts/$PKI" >/dev/null 2>&1; then
    echo "  PKI mount $PKI already enabled" >&2
  else
    bao secrets enable -path="$PKI" pki >/dev/null || die "could not enable the PKI mount $PKI"
    echo "  PKI mount $PKI enabled" >&2
  fi
  bao secrets tune -max-lease-ttl="$CA_TTL" "$PKI" >/dev/null ||
    die "could not raise $PKI's max-lease-ttl to $CA_TTL"

  # Generated only where there is none, since a second root would orphan every
  # certificate the first one signed. OpenBao answers a mount without a CA with
  # "no default issuer"; anything else is a failure to stop on.
  local output
  if output="$(bao read -field=certificate "$PKI/cert/ca" 2>&1)"; then
    echo "  CA already exists; keeping it" >&2
  elif [[ "$output" == *"no default issuer"* ]]; then
    # Its output is kept for a failure: on success OpenBao adds a warning about
    # AIA URLs, which nothing here publishes.
    output="$(bao write "$PKI/root/generate/internal" common_name="$CA_COMMON_NAME" \
      key_type=ec key_bits=256 ttl="$CA_TTL" issuer_name=capture-ca 2>&1)" ||
      die "could not generate the capture CA in $PKI: $output"
    echo "  CA generated inside OpenBao" >&2
  else
    die "could not read $PKI/cert/ca: $output"
  fi

  # A leaf that would outlive the CA is refused rather than cut short. patch,
  # because a write to an issuer resets every field it does not name.
  bao patch "$PKI/issuer/default" leaf_not_after_behavior=err >/dev/null ||
    die "could not set leaf_not_after_behavior on $PKI's issuer"

  # The service's certificate: server auth only, its fixed common name and the
  # appliance's IP addresses.
  bao write "$PKI/roles/server" key_type=ec key_bits=256 ttl="$LEAF_TTL" max_ttl="$LEAF_TTL" \
    allowed_domains="$SERVER_COMMON_NAME" allow_bare_domains=true allow_subdomains=false \
    allow_glob_domains=false allow_localhost=false allow_ip_sans=true \
    server_flag=true client_flag=false key_usage=DigitalSignature >/dev/null ||
    die "could not write the server role"

  # A box's certificate: client auth only, a capture-* common name taken from
  # the request rather than the CSR, and no names from the CSR at all.
  bao write "$PKI/roles/client" key_type=ec key_bits=256 ttl="$LEAF_TTL" max_ttl="$LEAF_TTL" \
    'allowed_domains=capture-*' allow_glob_domains=true allow_bare_domains=true \
    allow_subdomains=false allow_localhost=false allow_ip_sans=false enforce_hostnames=false \
    use_csr_common_name=false use_csr_sans=false \
    server_flag=false client_flag=true key_usage=DigitalSignature >/dev/null ||
    die "could not write the client role"

  write_import_ca_issuer_policy
  write_host_policy
  echo "  roles, $FILONE_IMPORT_CA_ISSUER_POLICY policy and filone-host read lines written" >&2

  local created token accessor
  created="$(bao token create -policy="$FILONE_IMPORT_CA_ISSUER_POLICY" -orphan \
    -period="$ISSUER_PERIOD" -display-name=import-ca-issuer -format=json)" ||
    die "could not mint the issuer token"
  token="$(printf '%s' "$created" | python3 -c 'import json,sys; print(json.load(sys.stdin)["auth"]["client_token"])')" ||
    die "the token response carries no client_token"
  accessor="$(printf '%s' "$created" | python3 -c 'import json,sys; print(json.load(sys.stdin)["auth"]["accessor"])')" ||
    die "the token response carries no accessor"
  unset created
  # Printed as soon as it is the only one, so a failure below cannot lose it.
  revoke_other_issuer_tokens "$accessor"
  echo >&2
  echo "Issuer token (accessor $accessor). Store it in 1Password now; it is not shown again:" >&2
  printf '%s\n' "$token"
  unset token
  echo >&2

  fetch_ca
  echo "  capture CA:" >&2
  summarise "$WORK/ca.pem"
  mark_openbao_written
  unset BAO_TOKEN
  request_openbao_snapshot >&2
}

# Revoke every issuer token but the one just minted, so a re-run of init
# replaces the token rather than adding one. By accessor, so no other token's
# value is ever read.
revoke_other_issuer_tokens() { # revoke_other_issuer_tokens <keep accessor>
  local keep="$1" accessors accessor policies
  accessors="$(bao list -format=json auth/token/accessors |
    python3 -c 'import json,sys; print("\n".join(json.load(sys.stdin)))')" ||
    die "could not list token accessors"
  # On fd 3: each bao call is a `docker exec -i`, which would swallow the rest
  # of the list from stdin.
  while IFS= read -r accessor <&3; do
    [ -n "$accessor" ] && [ "$accessor" != "$keep" ] || continue
    policies="$(bao token lookup -accessor -format=json "$accessor" 2>/dev/null |
      python3 -c 'import json,sys; print(" ".join(json.load(sys.stdin)["data"].get("policies") or []))' 2>/dev/null)" ||
      continue
    [[ " $policies " == *" $FILONE_IMPORT_CA_ISSUER_POLICY "* ]] || continue
    bao token revoke -accessor "$accessor" >/dev/null ||
      die "could not revoke the earlier issuer token $accessor"
    echo "  earlier issuer token $accessor revoked" >&2
  done 3<<<"$accessors"
}

# --- sign ----------------------------------------------------------------------

cmd_sign() {
  local name="${1:-}" csr_file="${2:-}"
  [ -n "$name" ] && [ "$#" -le 2 ] || die "usage: $0 sign <name> [csr-file]"
  # Before the list lookup, so a name holding a comma cannot match two entries.
  [[ "$name" =~ ^capture-[A-Za-z0-9-]+$ ]] ||
    die "$name does not match capture-[A-Za-z0-9-]+, the names the client role signs"
  case ",${IMPORT_SERVICE_ALLOWED_CLIENTS:-}," in
    *",$name,"*) ;;
    *) die "$name is not in IMPORT_SERVICE_ALLOWED_CLIENTS (${IMPORT_SERVICE_ALLOWED_CLIENTS:-empty});
       add it to node.env first, since the service refuses any other name" ;;
  esac
  [ -z "$csr_file" ] || [ -r "$csr_file" ] || die "cannot read $csr_file"

  local issuer csr response cert
  issuer="$(read_token "issuer token")" || exit 1
  if [ -n "$csr_file" ]; then
    csr="$(cat "$csr_file")"
  else
    [ -t 0 ] && echo "  Paste the CSR, then Ctrl-D." >&2
    csr="$(cat)"
  fi
  printf '%s\n' "$csr" | openssl req -noout -verify >/dev/null 2>&1 ||
    die "that is not a CSR openssl can verify"
  require_unsealed

  # The CA under the host token: the issuer token can sign and nothing else.
  fetch_ca

  # The name goes in the request: the role ignores the CSR's subject and names.
  response="$(BAO_TOKEN="$issuer" bao write -format=json "$PKI/sign/client" \
    common_name="$name" ttl="$LEAF_TTL" csr=- <<<"$csr")" ||
    die "OpenBao refused to sign the CSR for $name"
  cert="$(printf '%s' "$response" | json_data_field certificate)" ||
    die "OpenBao's answer carries no certificate"
  printf '%s\n' "$cert" >"$WORK/box.pem"
  verify_leaf sslclient "$WORK/box.pem"
  [ "$(openssl x509 -in "$WORK/box.pem" -noout -subject -nameopt multiline |
    sed -n 's/^ *commonName *= *//p')" = "$name" ] ||
    die "the certificate OpenBao returned does not name $name"

  # Each use keeps the token alive for another period.
  BAO_TOKEN="$issuer" bao token renew >/dev/null 2>&1 ||
    echo "  WARNING: could not renew the issuer token" >&2
  unset issuer

  mark_openbao_written
  request_openbao_snapshot >&2
  echo "  certificate for $name:" >&2
  summarise "$WORK/box.pem"
  cat "$WORK/box.pem"
}

# --- server --------------------------------------------------------------------

cmd_server() {
  local ip=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --ip) [ "$#" -ge 2 ] || die "--ip needs an address"; ip="$2"; shift 2 ;;
      *) die "usage: $0 server --ip <address>" ;;
    esac
  done
  [ -n "$ip" ] || die "usage: $0 server --ip <address>"
  python3 -c 'import ipaddress, sys; ipaddress.ip_address(sys.argv[1])' "$ip" 2>/dev/null ||
    die "$ip is not an IP address"

  [ -t 0 ] && echo "  Paste this node's root token from 1Password. It is not echoed here." >&2
  BAO_TOKEN="$(read_token "root token")" || exit 1
  export BAO_TOKEN
  require_unsealed
  fetch_ca

  local response cert key issuing_ca
  response="$(bao write -format=json "$PKI/issue/server" common_name="$SERVER_COMMON_NAME" \
    ip_sans="$ip" ttl="$LEAF_TTL")" || die "OpenBao refused to issue the server certificate"
  cert="$(printf '%s' "$response" | json_data_field certificate)" || die "no certificate in the answer"
  issuing_ca="$(printf '%s' "$response" | json_data_field issuing_ca)" || die "no issuing_ca in the answer"
  key="$(printf '%s' "$response" | json_data_field private_key)" || die "no private_key in the answer"
  unset response

  printf '%s\n' "$cert" >"$WORK/server.pem"
  verify_leaf sslserver "$WORK/server.pem"
  # By the output rather than the exit code, which older openssl leaves 0 on a
  # mismatch.
  grep -q 'does match' < <(openssl x509 -in "$WORK/server.pem" -noout -checkip "$ip" 2>/dev/null) ||
    die "the server certificate does not carry $ip"

  # The certificate with its chain, as the service reads it.
  bao_write_fields "$SERVICE_PATH" tls_cert "$cert
$issuing_ca" tls_key "$key" >&2
  unset key cert issuing_ca BAO_TOKEN
  request_openbao_snapshot >&2

  echo "  server certificate:" >&2
  summarise "$WORK/server.pem"
  echo "Next: scripts/host/deploy-import.sh renders it and recreates the service." >&2
}

# --- trust ---------------------------------------------------------------------

cmd_trust() {
  local with_old=0
  case "${1:-}" in
    "") ;;
    --with-old) with_old=1 ;;
    *) die "usage: $0 trust [--with-old]" ;;
  esac
  require_unsealed
  fetch_ca
  cp "$WORK/ca.pem" "$WORK/client-ca.pem"

  if [ "$with_old" = 1 ]; then
    local old
    old="$(bao_get "$OLD_CA_PATH" ca_cert)" || exit 1
    printf '%s\n' "$old" >"$WORK/old-ca.pem"
    cmp -s <(openssl x509 -in "$WORK/old-ca.pem" -noout -fingerprint -sha256) \
      <(openssl x509 -in "$WORK/ca.pem" -noout -fingerprint -sha256) &&
      die "$FILONE_BAO_MOUNT/$OLD_CA_PATH#ca_cert is this CA already"
    # The boxes already hold certificates under it, so a CA that fails the
    # strict check is still trusted; the warning says to replace it soon.
    openssl verify -x509_strict -CAfile "$WORK/old-ca.pem" "$WORK/old-ca.pem" >/dev/null 2>&1 ||
      echo "  WARNING: the old CA fails strict verification" >&2
    cat "$WORK/old-ca.pem" >>"$WORK/client-ca.pem"

    # Boxes reinstalled during the switch verify the service, strictly, against
    # both CAs while it still presents its current certificate, so that
    # certificate must pass that check before any box is reinstalled.
    local live
    if live="$(bao kv get -mount="$FILONE_BAO_MOUNT" -field=tls_cert "$SERVICE_PATH" 2>/dev/null)" &&
      [ -n "$live" ]; then
      printf '%s\n' "$live" | awk '/-----BEGIN CERTIFICATE-----/ { n++ } n == 1' >"$WORK/live-server.pem"
      openssl verify -x509_strict -purpose sslserver -CAfile "$WORK/client-ca.pem" \
        "$WORK/live-server.pem" >/dev/null 2>&1 ||
        echo "  WARNING: the service's current certificate fails strict verification against these CAs; a reinstalled box on Python 3.13 will refuse it, so reissue it under the old CA before reinstalling any box" >&2
    fi
  fi

  bao_replace_fields "$SERVICE_PATH" client_ca "$(cat "$WORK/client-ca.pem")" >&2
  request_openbao_snapshot >&2
  echo "  client_ca now trusts:" >&2
  summarise "$WORK/client-ca.pem"
  echo "Next: scripts/host/deploy-import.sh renders it and recreates the service." >&2
}

# --- main ----------------------------------------------------------------------

command="${1:-}"
[ "$#" -eq 0 ] || shift
case "$command" in
  -h | --help) usage; exit 0 ;;
  init | sign | server | trust) ;;
  *) usage >&2; exit 2 ;;
esac

filone_init

WORK="$(mktemp -d "${TMPDIR:-/tmp}/import-ca.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

"cmd_$command" "$@"
