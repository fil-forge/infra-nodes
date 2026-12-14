#!/usr/bin/env bash
# Tests for scripts/host/report-import-certs.sh, run from any machine:
#
#   scripts/host/tests/report-import-certs.test.sh
#
# The script runs as root, reads the import service's rendered certificates
# from the secrets tmpfs and the client certificates from OpenBao's import-pki
# engine through `docker exec ... bao`. Here a stub docker answers `compose
# config` with the services in a file, and `bao list` and `bao read` from a
# directory of certificate records in the case's state directory, and appends
# every call to a log. The certificates are real ones, made once for these
# tests with fixed dates and pasted below, so each expected value is a known
# Unix time. The script and lib.sh are copied into a temporary directory with
# /etc/fil-one, /run/fil-one and /mnt moved under the case's own root, and stub
# id, stat and install commands stand in for root, a mounted control volume and
# root ownership. Nothing outside the temporary directory changes.
#
# Plain bash 4.4 or later, plus jq and openssl, which the script needs itself.
set -euo pipefail

# Needs bash 4.4 or later, both to run this and on PATH, where the scripts
# under test find theirs. On macOS that means Homebrew's bash.
for bash_path in "$BASH" "$(command -v bash)"; do
  # shellcheck disable=SC2016 # expanded by the bash being checked
  "$bash_path" -c '((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 404))' && continue
  # shellcheck disable=SC2016
  echo "ERROR: needs bash 4.4 or later; $bash_path is bash $("$bash_path" -c 'echo "$BASH_VERSION"')" >&2
  exit 1
done

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPTS="$(cd "$HERE/.." && pwd)"
REAL_INSTALL="$(command -v install)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/report-import-certs-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

NODE=testnode

failures=0
current=""

pass() { printf '  ok   %s\n' "$current: $1"; }
flunk() {
  printf '  FAIL %s\n' "$current: $1"
  failures=$((failures + 1))
}
check() { # check <description> <command...>
  local description="$1"
  shift
  if "$@"; then pass "$description"; else flunk "$description"; fi
}

# --- Certificates --------------------------------------------------------------

# EC P-256, made with `openssl x509 -not_before ... -not_after ...`. The CN and
# validity of each, and notAfter as Unix time:
#
#   newca      import-ca-2026   2026-12-01 to 2028-12-01   1859241600
#   oldca      import-ca        2025-11-01 to 2027-06-01   1811808000
#   server     import-service   2026-12-01 to 2027-05-31   1811721600
#   c1old      capture-1        2026-06-01 to 2026-12-01   1796083200
#   c1new      capture-1        2026-12-05 to 2027-06-03   1811980800
#   c2         capture-2        2026-12-02 to 2027-05-31T12:00   1811764800
#   c2revoked  capture-2        2026-12-10 to 2027-06-08   (revoked in the store)
#   c9         capture-9        2026-12-02 to 2027-01-01   (not allow-listed)

pem_newca() {
  cat <<'PEM'
-----BEGIN CERTIFICATE-----
MIIBQzCB6aADAgECAgIBhDAKBggqhkjOPQQDAjAZMRcwFQYDVQQDDA5pbXBvcnQt
Y2EtMjAyNjAeFw0yNjEyMDEwMDAwMDBaFw0yODEyMDEwMDAwMDBaMBkxFzAVBgNV
BAMMDmltcG9ydC1jYS0yMDI2MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEBQek
EoUmqIL1fKm0LbgDV6SBrWApV6vWld+BaU4hPjO5ovn7qX71wHf8FYR/lPqkUq2U
Yq+lHoZKfFni1bNXaqMhMB8wHQYDVR0OBBYEFPepdNmGWapa5xB0XvlZyK7o0uNd
MAoGCCqGSM49BAMCA0kAMEYCIQDV7xfJjjlzeR+qfdEFyVUhf7qkyxvkcXXvsXNT
BMAG1QIhALvCf9kv3B/ToGEH+EKFcYXuK/nfEQ7LMtVpDm/VIFUR
-----END CERTIFICATE-----
PEM
}

pem_oldca() {
  cat <<'PEM'
-----BEGIN CERTIFICATE-----
MIIBOjCB4KADAgECAgMCEWEwCgYIKoZIzj0EAwIwFDESMBAGA1UEAwwJaW1wb3J0
LWNhMB4XDTI1MTEwMTAwMDAwMFoXDTI3MDYwMTAwMDAwMFowFDESMBAGA1UEAwwJ
aW1wb3J0LWNhMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEjgmBu8016PoQ6NGV
oyfWymKHub09i8Nc/gBzEWF6ugBshyQIxnRfBtW3aAgnrAagL/YjbRcuaGITO+P5
YS10HKMhMB8wHQYDVR0OBBYEFDOArWImtxLCa6Fbs8yEU6Jq3q9nMAoGCCqGSM49
BAMCA0kAMEYCIQDRD+KYSX/thxTdH716Fryb4fN/zFvOqWEcz1zLea6+kAIhAPG7
ScQmT6EEBLiN1DY4Z9Y2DQXScp2m3S789fcCY0s7
-----END CERTIFICATE-----
PEM
}

pem_server() {
  cat <<'PEM'
-----BEGIN CERTIFICATE-----
MIIBYzCCAQqgAwIBAgICOZMwCgYIKoZIzj0EAwIwGTEXMBUGA1UEAwwOaW1wb3J0
LWNhLTIwMjYwHhcNMjYxMjAxMDAwMDAwWhcNMjcwNTMxMDAwMDAwWjAZMRcwFQYD
VQQDDA5pbXBvcnQtc2VydmljZTBZMBMGByqGSM49AgEGCCqGSM49AwEHA0IABC8a
GNfbXmNlx7DnW7Ib7AOuE+KjwURn9kJsDpfXbhRcbcyTkUzAPk4KCUgNnpBtTQ++
lYRfQ11GebqVZUdgkfejQjBAMB0GA1UdDgQWBBST26yR+8Sh3O4iNfikOEfIo6ZK
pzAfBgNVHSMEGDAWgBT3qXTZhlmqWucQdF75Wciu6NLjXTAKBggqhkjOPQQDAgNH
ADBEAiAOyakGfBZj1xGrTuWaVAhvnKiQbdCreduZV4CXE8vyIgIgYCESOVUU0Dlk
ztgSg1SfUO5QA+nHe6cxiKinVVHZflU=
-----END CERTIFICATE-----
PEM
}

pem_c1old() {
  cat <<'PEM'
-----BEGIN CERTIFICATE-----
MIIBYDCCAQagAwIBAgIDAWUmMAoGCCqGSM49BAMCMBkxFzAVBgNVBAMMDmltcG9y
dC1jYS0yMDI2MB4XDTI2MDYwMTAwMDAwMFoXDTI2MTIwMTAwMDAwMFowFDESMBAG
A1UEAwwJY2FwdHVyZS0xMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEYBInb6oT
ZIs+36GyThdGfBeVniUXme0ajtuX6MwyfjVZlErXlDxiocURmPWsOaZAMyQLs+U/
8YGUaZkF1kM446NCMEAwHQYDVR0OBBYEFFclh5Br1IUGUuk2jpBpwwfrCuLIMB8G
A1UdIwQYMBaAFPepdNmGWapa5xB0XvlZyK7o0uNdMAoGCCqGSM49BAMCA0gAMEUC
IBuYFH7sAXAS5l2ROIZYnZMegUjzfwvo8IOdmfcG7D9oAiEA9EBddWfoxMWUpock
c45xzAksIJNcR/+o5OLDO72wa/A=
-----END CERTIFICATE-----
PEM
}

pem_c1new() {
  cat <<'PEM'
-----BEGIN CERTIFICATE-----
MIIBYTCCAQagAwIBAgIDAVeYMAoGCCqGSM49BAMCMBkxFzAVBgNVBAMMDmltcG9y
dC1jYS0yMDI2MB4XDTI2MTIwNTAwMDAwMFoXDTI3MDYwMzAwMDAwMFowFDESMBAG
A1UEAwwJY2FwdHVyZS0xMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEigmAV0KX
CkbSin4tvMqwE4cc16/fNwSc+8lixMtmRJNXe+E7xH9aekeU5j77D+zPe3hKE83i
agW6VbBXiVBk9KNCMEAwHQYDVR0OBBYEFNRV+gpTxn6gMBTnTwppSorqUa23MB8G
A1UdIwQYMBaAFPepdNmGWapa5xB0XvlZyK7o0uNdMAoGCCqGSM49BAMCA0kAMEYC
IQDb6bHxjmh1atVbVDoCJe/Yt9XhJS/lGyFm7kZqhPtPswIhAOJdjGXOluAU8i8R
hqjZfghLfqgtifxTyslMNbUFFdfK
-----END CERTIFICATE-----
PEM
}

pem_c2() {
  cat <<'PEM'
-----BEGIN CERTIFICATE-----
MIIBXzCCAQWgAwIBAgICMAIwCgYIKoZIzj0EAwIwGTEXMBUGA1UEAwwOaW1wb3J0
LWNhLTIwMjYwHhcNMjYxMjAyMDAwMDAwWhcNMjcwNTMxMTIwMDAwWjAUMRIwEAYD
VQQDDAljYXB0dXJlLTIwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAASl+0/NgiBy
KJf822juyUwbNXSNEx8oFvUiCcAZW1NDisFLt0Ee5ixxOkmHZl4wEXSIdV5iPg9l
kk3SkIel2atfo0IwQDAdBgNVHQ4EFgQUTJQvHOA+nOCIW5nxmpsn6DFo4Y0wHwYD
VR0jBBgwFoAU96l02YZZqlrnEHRe+VnIrujS410wCgYIKoZIzj0EAwIDSAAwRQIh
AIMtU1sUTjx3M+mduQFWXt1LYrY37MW8/FzHvkvglK8gAiBlFT/FmMJ7rKnz60cc
VzJibqyocnArjL25ZRXuoiglgQ==
-----END CERTIFICATE-----
PEM
}

pem_c2revoked() {
  cat <<'PEM'
-----BEGIN CERTIFICATE-----
MIIBXzCCAQWgAwIBAgICRJkwCgYIKoZIzj0EAwIwGTEXMBUGA1UEAwwOaW1wb3J0
LWNhLTIwMjYwHhcNMjYxMjEwMDAwMDAwWhcNMjcwNjA4MDAwMDAwWjAUMRIwEAYD
VQQDDAljYXB0dXJlLTIwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAAQCn4kte3tE
UoW1lvAtCab0aOJiW+8R39NHTV1Kwa6U96S9MxCsxI3dRdUDRQJdTP+t88mIZrqV
a68zHuD/eT45o0IwQDAdBgNVHQ4EFgQUazNrzGRueAG97yuBtLSAwThUacYwHwYD
VR0jBBgwFoAU96l02YZZqlrnEHRe+VnIrujS410wCgYIKoZIzj0EAwIDSAAwRQIh
AMJ8FkEvEMTQDL4k0+B8xpEcUqCtNXxRY/SaJPsm4xKiAiBQUJr3p9ZtBTk8D0Ua
eU1er3jQJulr6Qa/8NAmtfz/OQ==
-----END CERTIFICATE-----
PEM
}

pem_c9() {
  cat <<'PEM'
-----BEGIN CERTIFICATE-----
MIIBYDCCAQagAwIBAgIDAjUTMAoGCCqGSM49BAMCMBkxFzAVBgNVBAMMDmltcG9y
dC1jYS0yMDI2MB4XDTI2MTIwMjAwMDAwMFoXDTI3MDEwMTAwMDAwMFowFDESMBAG
A1UEAwwJY2FwdHVyZS05MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEoVBgzt4r
QfhHebahWae1ddLs1nY34A+zq5hQpfLFBRvwdC7T0FtluJr2U7+olUViS/rtbXXc
rV7/52wg6s3zAKNCMEAwHQYDVR0OBBYEFOA2Npno4Ez45HJhohvjRyf9Eg2HMB8G
A1UdIwQYMBaAFPepdNmGWapa5xB0XvlZyK7o0uNdMAoGCCqGSM49BAMCA0gAMEUC
IFy5UYlV4i2OyUkOvt5/C4wh6RjGZLFGDQSvLpqlU52LAiEAyCT/DIloCKzfOX6Q
Uye7yGx8T4ZoKFrhHtINxzWK7T0=
-----END CERTIFICATE-----
PEM
}

# --- Stubs -------------------------------------------------------------------

write_stubs() {
  local bin="$1"

  # compose answers with the services in the file services. exec answers the
  # bao CLI from the directory pki: one <serial>.json per certificate, as
  # `bao read -format=json import-pki/cert/<serial>` prints it. A file
  # bao-down fails every exec as Docker does when the container is gone. A file
  # no-mount stands for a node with no import-pki engine, and list-403 for a
  # host token whose policy does not cover it. They answer as OpenBao 2.6 does
  # with -format=json: a LIST with nothing under it, mount or no mount, prints
  # {} and exits 2, and a refused one is a 403. Reading cert/ca needs no token,
  # so a mounted engine answers it whatever the policy; with no mount it is
  # "No value found", or a 403 to a token with no policy for the path.
  cat >"$bin/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
case "$1" in
  compose) cat "$STUB_STATE/services"; exit 0 ;;
  exec) ;;
  *) echo "unexpected docker $*" >&2; exit 2 ;;
esac
# docker exec -i hands the caller's input to the container, as here, so a call
# made inside a loop over a file would swallow the rest of it.
[ -t 0 ] || cat >/dev/null
[ -e "$STUB_STATE/bao-down" ] && { echo "Error response from daemon: container is not running" >&2; exit 1; }
while [ "$#" -gt 0 ] && [ "$1" != bao ]; do shift; done
shift
echo "$*" >>"$STUB_STATE/bao-calls"
path="${*: -1}"
case "$1 $path" in
  "list import-pki/certs")
    if [ -e "$STUB_STATE/list-403" ]; then
      printf 'Error listing import-pki/certs: Error making API request.\n\nURL: GET http://127.0.0.1:8200/v1/import-pki/certs?list=true\nCode: 403. Errors:\n\n* permission denied\n' >&2
      exit 2
    fi
    if [ -e "$STUB_STATE/no-mount" ] || [ -z "$(ls "$STUB_STATE/pki")" ]; then
      echo "{}"
      exit 2
    fi
    ls "$STUB_STATE/pki" | sed 's/\.json$//' | jq -R . | jq -s . ;;
  "read import-pki/cert/ca")
    if [ -e "$STUB_STATE/no-mount" ]; then
      if [ -e "$STUB_STATE/list-403" ]; then
        printf 'Error reading import-pki/cert/ca: Error making API request.\n\nURL: GET http://127.0.0.1:8200/v1/import-pki/cert/ca\nCode: 403. Errors:\n\n* permission denied\n' >&2
      else
        echo "No value found at import-pki/cert/ca" >&2
      fi
      exit 2
    fi
    echo '{"data": {"certificate": "", "revocation_time": 0}}' ;;
  "read import-pki/cert/"*)
    file="$STUB_STATE/pki/${path##*/}.json"
    [ -f "$file" ] || { echo "No value found at $path" >&2; exit 2; }
    cat "$file" ;;
  *) echo "unexpected bao $*" >&2; exit 2 ;;
esac
STUB

  printf '#!/usr/bin/env bash\necho 0\n' >"$bin/id"

  # is_mounted compares a directory's device with the root's. A file
  # control-unmounted puts the control volume on the root's device.
  cat >"$bin/stat" <<'STUB'
#!/usr/bin/env bash
[ "${*: -1}" = / ] && { echo 1; exit 0; }
[ -e "$STUB_STATE/control-unmounted" ] && echo 1 || echo 2
STUB

  # The real install, without the root ownership a test run cannot set.
  cat >"$bin/install" <<STUB
#!/usr/bin/env bash
args=()
while [ "\$#" -gt 0 ]; do
  case "\$1" in
    -o | -g) shift 2 ;;
    *) args+=("\$1"); shift ;;
  esac
done
exec "$REAL_INSTALL" "\${args[@]}"
STUB

  chmod +x "$bin"/*
}

# Every case runs the same stubs, so the file writes them once. On macOS a
# newly written executable takes about 30 ms longer to start the first time.
BIN="$WORK/bin"
mkdir -p "$BIN"
write_stubs "$BIN"

# --- Fixtures ----------------------------------------------------------------

# Put a certificate in the PKI store under a serial, revoked at the given time
# when one is given.
store_cert() { # store_cert <serial> <pem function> [revocation time]
  "$2" | jq -Rs --argjson revoked "${3:-0}" \
    '{data: {certificate: ., revocation_time: $revoked, revocation_time_rfc3339: ""}}' \
    >"$STUB_STATE/pki/$1.json"
}

render_ca() { # render_ca <pem function>...
  local f
  for f in "$@"; do "$f"; done >"$SECRETS/client-ca.pem"
}

render_server() { "$1" >"$SECRETS/server.pem"; }

# --- Cases -------------------------------------------------------------------

new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  ROOT="$CASE/root"
  STUB_STATE="$CASE/state"
  SRC="$CASE/src"
  CHECKOUT="$ROOT/opt/fil-one"
  CONTROL="$ROOT/mnt/data/fil-one/control"
  METRICS="$CONTROL/state/metrics"
  PROM="$METRICS/import_certs.prom"
  SECRETS="$ROOT/run/fil-one/secrets/import-service"
  mkdir -p "$ROOT/etc/fil-one" "$CONTROL" "$STUB_STATE/pki" "$SRC" "$SECRETS" \
    "$CHECKOUT/nodes/$NODE/apps"
  : >"$STUB_STATE/calls"
  : >"$STUB_STATE/bao-calls"
  printf '%s\n' ingot import-service >"$STUB_STATE/services"

  cat >"$CHECKOUT/nodes/$NODE/node.env" <<ENV
FILONE_NODE=$NODE
STAGE=test
REGION_LABEL=test-1
FILONE_CONTROL_DIR=/mnt/data/fil-one/control
IMPORT_SERVICE_ALLOWED_CLIENTS=capture-1,capture-2
ENV
  cat >"$ROOT/etc/fil-one/node.conf" <<CONF
FILONE_NODE=$NODE
FILONE_CHECKOUT=$CHECKOUT
FILONE_GIT_REF=main
CONF
  echo host-token >"$ROOT/etc/fil-one/bao-token"

  # The code under test, with its absolute paths moved under the case root.
  # node.env is read from the checkout, so its control path moves too.
  cp -R "$SCRIPTS/report-import-certs.sh" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/report-import-certs.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh "$CHECKOUT/nodes/$NODE/node.env"; do
    sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" \
      -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
      -e "s#/mnt/#$ROOT/mnt/#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

# The store of a node whose engine has signed its CA, the server certificate
# and a few clients, one of them twice and one revoked.
full_store() {
  store_cert 01 pem_newca
  store_cert 02 pem_server
  store_cert 03 pem_c1old
  store_cert 04 pem_c1new
  store_cert 05 pem_c2
  store_cert 06 pem_c2revoked 1765400000
  store_cert 07 pem_c9
}

run_report() {
  status=0
  PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" \
    bash "$SRC/report-import-certs.sh" "$@" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
has_line() { [ -f "$PROM" ] && grep -qxF -- "$1" "$PROM"; }
lacks() { [ -f "$PROM" ] && ! grep -qF -- "$1" "$PROM"; }
samples() { [ "$(grep -vc '^#' "$PROM")" -eq "$1" ]; }
bao_called() { grep -qxF -- "$1" "$STUB_STATE/bao-calls"; }
no_bao_calls() { [ ! -s "$STUB_STATE/bao-calls" ]; }
no_temp_files() { [ -z "$(find "$METRICS" -name '.*' -type f 2>/dev/null)" ]; }
mode_is() { [ -n "$(find "$1" -perm "$2")" ]; }

# The family has exactly one HELP and one TYPE line, which is what the textfile
# collector needs to parse the file, and every sample is a gauge with labels.
well_formed() {
  [ -f "$PROM" ] || return 1
  [ "$(grep -c '^# HELP import_tls_not_after_timestamp ' "$PROM")" -eq 1 ] || return 1
  [ "$(grep -c '^# TYPE import_tls_not_after_timestamp gauge$' "$PROM")" -eq 1 ] || return 1
  awk '!/^#/ && !/^import_tls_not_after_timestamp\{cert="(ca|server|client)",name="[^"]*"\} [0-9]+$/ { bad = 1 } END { exit bad }' "$PROM"
}

show_output_on_failure() {
  local before="$1"
  [ "$failures" -eq "$before" ] && return 0
  sed 's/^/       | /' "$CASE/output"
  [ ! -f "$PROM" ] || sed 's/^/       > /' "$PROM"
}

before=$failures
new_case "both CAs trusted, every client signed"
render_ca pem_newca pem_oldca
render_server pem_server
full_store
run_report
check "succeeds" succeeded
check "writes import_certs.prom readable by Alloy" mode_is "$PROM" 644
check "the file parses as one family" well_formed
check "reports the new CA" has_line 'import_tls_not_after_timestamp{cert="ca",name="import-ca-2026"} 1859241600'
check "reports the old CA alongside it" has_line 'import_tls_not_after_timestamp{cert="ca",name="import-ca"} 1811808000'
check "reports the server certificate" has_line 'import_tls_not_after_timestamp{cert="server",name="import-service"} 1811721600'
check "reports a client's newest certificate" has_line 'import_tls_not_after_timestamp{cert="client",name="capture-1"} 1811980800'
check "skips a revoked certificate" has_line 'import_tls_not_after_timestamp{cert="client",name="capture-2"} 1811764800'
check "leaves out a name the service does not allow" lacks capture-9
check "leaves out the store's CA and server certificates as clients" lacks 'cert="client",name="import'
check "reports nothing else" samples 5
check "lists the certificates in the store" bao_called "list -format=json import-pki/certs"
check "reads each certificate" bao_called "read -format=json import-pki/cert/04"
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

before=$failures
new_case "two certificates with one name in the bundle"
render_ca pem_c1old pem_c1new
render_server pem_server
run_report
check "succeeds" succeeded
check "reports the earlier expiry" has_line 'import_tls_not_after_timestamp{cert="ca",name="capture-1"} 1796083200'
check "and only that" samples 2
show_output_on_failure "$before"

# A hand run over SSH brings the caller's locale. This only tests anything on a
# machine with de_DE.UTF-8 installed; elsewhere the C locale stands in for it.
before=$failures
new_case "a German locale"
render_ca pem_newca
render_server pem_server
full_store
LC_ALL=de_DE.UTF-8 run_report
check "succeeds" succeeded
check "reads the dates all the same" has_line 'import_tls_not_after_timestamp{cert="server",name="import-service"} 1811721600'
show_output_on_failure "$before"

before=$failures
new_case "host policy covers the engine, which is not mounted yet"
render_ca pem_oldca
render_server pem_server
touch "$STUB_STATE/no-mount"
run_report
check "succeeds" succeeded
check "says the client series are left out" said "holds no certificates, or is not mounted yet; the client series are left out"
check "still reports the CA" has_line 'import_tls_not_after_timestamp{cert="ca",name="import-ca"} 1811808000'
check "still reports the server" has_line 'import_tls_not_after_timestamp{cert="server",name="import-service"} 1811721600'
check "reports no client" lacks 'cert="client"'
check "the file parses as one family" well_formed
show_output_on_failure "$before"

before=$failures
new_case "neither the engine nor the host policy for it yet"
render_ca pem_oldca
render_server pem_server
touch "$STUB_STATE/no-mount" "$STUB_STATE/list-403"
run_report
check "succeeds" succeeded
check "says the client series are left out" said "no import-pki engine yet; the client series are left out"
check "asks for the engine's CA to tell" bao_called "read -format=json import-pki/cert/ca"
check "reports no client" lacks 'cert="client"'
check "still reports the server" has_line 'import_tls_not_after_timestamp{cert="server",name="import-service"} 1811721600'
show_output_on_failure "$before"

before=$failures
new_case "engine mounted, host token may not list it"
render_ca pem_newca
render_server pem_server
full_store
run_report
cp "$PROM" "$CASE/previous.prom" 2>/dev/null || echo "no first report" >"$CASE/previous.prom"
touch "$STUB_STATE/list-403"
run_report
check "exits non-zero" failed
check "says the host token could not list it" said "mounted but the host token may not list its certificates"
check "passes on OpenBao's answer" said "Code: 403"
check "leaves the last report in place" cmp -s "$PROM" "$CASE/previous.prom"
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

before=$failures
new_case "OpenBao unreachable"
render_ca pem_newca
render_server pem_server
full_store
run_report
cp "$PROM" "$CASE/previous.prom" 2>/dev/null || echo "no first report" >"$CASE/previous.prom"
touch "$STUB_STATE/bao-down"
run_report
check "exits non-zero" failed
check "says it could not list the store" said "could not list the certificates in OpenBao's import-pki"
check "passes on Docker's answer" said "container is not running"
check "leaves the last report in place" cmp -s "$PROM" "$CASE/previous.prom"
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

before=$failures
new_case "secrets not rendered yet"
full_store
run_report
check "succeeds" succeeded
check "says the CA bundle is missing" said "client-ca.pem; the CA series are left out"
check "says the server certificate is missing" said "server.pem; the server series is left out"
check "still reports the clients" has_line 'import_tls_not_after_timestamp{cert="client",name="capture-1"} 1811980800'
check "reports no CA or server" samples 2
show_output_on_failure "$before"

before=$failures
new_case "node without the import service"
render_ca pem_newca
render_server pem_server
full_store
run_report
printf '%s\n' ingot piri-0 >"$STUB_STATE/services"
: >"$STUB_STATE/bao-calls"
run_report
check "succeeds" succeeded
check "removes the report an earlier run wrote" test ! -e "$PROM"
check "never asks OpenBao" no_bao_calls
show_output_on_failure "$before"

before=$failures
new_case "no host token"
render_ca pem_newca
render_server pem_server
full_store
rm "$ROOT/etc/fil-one/bao-token"
run_report
check "exits non-zero" failed
check "says there is no token" said "no OpenBao token"
check "writes nothing" test ! -e "$PROM"
show_output_on_failure "$before"

before=$failures
new_case "control volume not mounted"
render_server pem_server
touch "$STUB_STATE/control-unmounted"
run_report
check "exits non-zero" failed
check "says the control volume is not mounted" said "control volume is not mounted"
check "writes nothing" test ! -e "$PROM"
show_output_on_failure "$before"

before=$failures
new_case "help and unknown options"
run_report --help
check "help succeeds" succeeded
check "help prints the header" said "Usage:"
run_report --bogus
check "an unknown option fails" failed
check "and names it" said "unknown option: --bogus"
show_output_on_failure "$before"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
