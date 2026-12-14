#!/usr/bin/env bash
# Run scripts/host/import-ca.sh against the OpenBao prod/us-east-2 pins, in
# dev mode, and complete a mutual-TLS handshake with what it issued under
# Python 3.13, whose default context verifies strictly, as the capture boxes'
# client does.
#
# In order: init (and init again, which keeps the CA and revokes the first
# issuer token), server for 127.0.0.1, trust --with-old and then trust, and
# sign for a box CSR. Then the host token's reach (it lists and reads the CA's
# certificates and cannot sign), names the script refuses, and the handshake:
# a server context loaded with tls_cert, tls_key and client_ca as the service
# reads them, a client context with the box's certificate and the CA.
#
# import-ca.sh runs from a copy next to a lib.sh that sources the real one and
# replaces filone_init alone, so it runs as the runner's user against the dev
# container through the same bao helpers it uses on the node.
#
# Usage: scripts/ci/check-import-ca.sh (make check-import-ca). Needs a Docker
# daemon.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
OPENBAO_IMAGE="$(sed -n 's/^OPENBAO_IMAGE=//p' "$ROOT/nodes/prod/us-east-2/platform/versions.env")"
[ -n "$OPENBAO_IMAGE" ] || { echo "no OPENBAO_IMAGE in prod/us-east-2's versions.env" >&2; exit 1; }
# The boxes' client runs on Python 3.13, the first release whose default
# context sets VERIFY_X509_STRICT.
PYTHON_IMAGE=python:3.13-slim@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7

WORK="$(mktemp -d "${TMPDIR:-/tmp}/check-import-ca.XXXXXX")"
CONTAINER="filone-ci-import-ca-$$"
cleanup() {
  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

ROOT_TOKEN="$(python3 -c 'import secrets; print(secrets.token_hex(16))')"
docker run -d --name "$CONTAINER" --cap-add=IPC_LOCK \
  -e BAO_DEV_ROOT_TOKEN_ID="$ROOT_TOKEN" \
  "$OPENBAO_IMAGE" server -dev -dev-listen-address=127.0.0.1:8200 >/dev/null

as_root() {
  docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN="$ROOT_TOKEN" "$CONTAINER" bao "$@"
}
for _ in $(seq 1 30); do
  as_root status >/dev/null 2>&1 && break
  sleep 1
done
as_root status >/dev/null || fail "the dev OpenBao did not start"
# provision_host_token makes this mount on a node.
as_root secrets enable -path=filone -version=2 kv >/dev/null

HOST="$WORK/host"
mkdir -p "$HOST" "$WORK/state" "$WORK/node" "$WORK/tls"
cp "$ROOT/scripts/host/import-ca.sh" "$HOST/"
cat >"$HOST/lib.sh" <<STUB
# shellcheck disable=SC1091
. "$ROOT/scripts/host/lib.sh"
FILONE_BAO_CONTAINER="$CONTAINER"
FILONE_BAO_TOKEN_FILE="$WORK/bao-token"
filone_init() {
  FILONE_NODE=ci FILONE_NODE_DIR="$WORK/node" FILONE_STATE_DIR="$WORK/state"
  FILONE_TAKES_BACKUPS=false
  IMPORT_SERVICE_ALLOWED_CLIENTS=capture-ci,box-other
}
STUB

import_ca() { bash "$HOST/import-ca.sh" "$@"; }
ca_fingerprint() { as_root read -field=certificate import-pki/cert/ca | openssl x509 -noout -fingerprint -sha256; }

echo "==> init"
printf '%s\n' "$ROOT_TOKEN" | import_ca init >"$WORK/issuer-1"
[ -s "$WORK/issuer-1" ] || fail "init printed no issuer token"
first_ca="$(ca_fingerprint)"
as_root read -field=leaf_not_after_behavior import-pki/issuer/default | grep -qx err ||
  fail "the issuer does not refuse leaves that outlive it"

# The host token as provision_host_token mints it, under the policy init wrote.
as_root token create -policy=filone-host -orphan -period=72h -field=token >"$WORK/bao-token"

echo "==> init again"
printf '%s\n' "$ROOT_TOKEN" | import_ca init >"$WORK/issuer"
[ "$(ca_fingerprint)" = "$first_ca" ] || fail "a second init replaced the CA"

echo "==> server --ip 127.0.0.1"
printf '%s\n' "$ROOT_TOKEN" | import_ca server --ip 127.0.0.1

echo "==> trust --with-old, then trust"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout /dev/null \
  -subj /CN=old-ca -addext keyUsage=critical,keyCertSign,cRLSign -days 365 \
  -out "$WORK/old-ca.pem" 2>/dev/null
as_root kv put -mount=filone import-ca ca_cert=- <"$WORK/old-ca.pem" >/dev/null
import_ca trust --with-old
[ "$(as_root kv get -mount=filone -field=client_ca import-service | grep -c 'BEGIN CERTIFICATE')" = 2 ] ||
  fail "trust --with-old did not leave both CAs in client_ca"
import_ca trust
[ "$(as_root kv get -mount=filone -field=client_ca import-service | grep -c 'BEGIN CERTIFICATE')" = 1 ] ||
  fail "trust did not leave the new CA alone in client_ca"

echo "==> sign capture-ci"
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout "$WORK/tls/box-key.pem" -subj /CN=ignored -out "$WORK/box.csr" 2>/dev/null
{ cat "$WORK/issuer"; cat "$WORK/box.csr"; } | import_ca sign capture-ci >"$WORK/tls/box.pem"

echo "==> refusals"
if { cat "$WORK/issuer"; cat "$WORK/box.csr"; } | import_ca sign capture-nope >/dev/null 2>&1; then
  fail "sign accepted a name outside IMPORT_SERVICE_ALLOWED_CLIENTS"
fi
# In the allow-list but outside the client role's capture-* names.
if { cat "$WORK/issuer"; cat "$WORK/box.csr"; } | import_ca sign box-other >/dev/null 2>&1; then
  fail "sign accepted a name the client role does not allow"
fi
if { cat "$WORK/issuer-1"; cat "$WORK/box.csr"; } | import_ca sign capture-ci >/dev/null 2>&1; then
  fail "the first issuer token still signs after init minted another"
fi
if { cat "$WORK/bao-token"; cat "$WORK/box.csr"; } | import_ca sign capture-ci >/dev/null 2>&1; then
  fail "the host token signs"
fi

echo "==> the host token's reach"
host() {
  docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN="$(cat "$WORK/bao-token")" \
    "$CONTAINER" bao "$@"
}
host list import-pki/certs >/dev/null || fail "the host token cannot list the issued certificates"
host read -field=certificate import-pki/cert/ca >/dev/null || fail "the host token cannot read the CA"
if host write import-pki/issue/server common_name=import-service >/dev/null 2>&1; then
  fail "the host token issues server certificates"
fi

echo "==> TLS handshake under Python 3.13"
as_root kv get -mount=filone -field=tls_cert import-service >"$WORK/tls/server.pem"
as_root kv get -mount=filone -field=tls_key import-service >"$WORK/tls/server-key.pem"
as_root kv get -mount=filone -field=client_ca import-service >"$WORK/tls/client-ca.pem"
# What the boxes verify the service against: the CA alone.
as_root read -field=certificate import-pki/cert/ca >"$WORK/tls/ca.pem"
chmod 0644 "$WORK/tls/"*

docker run --rm -i --network none -v "$WORK/tls:/tls:ro" "$PYTHON_IMAGE" python3 - <<'PY'
import socket
import ssl
import sys
import threading

assert sys.version_info[:2] == (3, 13), sys.version

server = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH, cafile="/tls/client-ca.pem")
server.verify_mode = ssl.CERT_REQUIRED
server.load_cert_chain("/tls/server.pem", "/tls/server-key.pem")
client = ssl.create_default_context(cafile="/tls/ca.pem")
client.load_cert_chain("/tls/box.pem", "/tls/box-key.pem")
for context in (server, client):
    assert context.verify_flags & ssl.VERIFY_X509_STRICT, "strict verification is off"

listener = socket.create_server(("127.0.0.1", 0))
port = listener.getsockname()[1]
peer = {}


def serve():
    conn, _ = listener.accept()
    with server.wrap_socket(conn, server_side=True) as tls:
        subject = dict(item[0] for item in tls.getpeercert()["subject"])
        peer["cn"] = subject["commonName"]
        tls.sendall(b"ok")


thread = threading.Thread(target=serve)
thread.start()
with socket.create_connection(("127.0.0.1", port)) as raw:
    with client.wrap_socket(raw, server_hostname="127.0.0.1") as tls:
        assert tls.recv(2) == b"ok"
thread.join()
assert peer["cn"] == "capture-ci", peer
print("  handshake ok: the service saw", peer["cn"])
PY

echo "import-ca: ok"
