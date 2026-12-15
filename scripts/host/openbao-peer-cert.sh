#!/usr/bin/env bash
# The key and certificate of this machine's OpenBao on the node's peer link, and
# the pins of its peers. scripts/host/lib/openbao.sh describes the link.
#
#   openbao-peer-cert.sh init [--replace] [--checkout DIR]
#       Generate the machine's key and a self-signed certificate for its
#       OPENBAO_ADDRESS, valid for two years, and print the certificate to
#       commit as nodes/<node>/machines/<letter>/openbao.crt. Refuses to
#       replace a key that is already there unless given --replace;
#       docs/runbook/rotate-openbao-peer-certificate.md says when to.
#       --checkout reads the node's directory from another checkout of this
#       repository, for a machine whose own checkout does not yet have the
#       commit that puts it on the peer link.
#
#   openbao-peer-cert.sh install
#       Check each peer's committed certificate and write them, together, to
#       peers.crt beside the key, which a join inside the container trusts. A
#       peer with no committed certificate yet is named and left out. Run by
#       reconcile.sh on every pass.
#
# The files are in $FILONE_CONTROL_DIR/openbao-tls, which compose mounts
# read-only into the OpenBao container at /etc/openbao/tls. OpenBao reads its
# certificate when it starts: a new one takes effect when the container is
# recreated.
#
# The key is EC P-256, readable by root and the image's openbao group only. The
# certificate is its own CA, so a peer can pin it as the only CA it trusts, and
# names the machine's address as its one subject alternative name.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

VALID_DAYS=730

usage() {
  die "usage: $(basename "$0") init [--replace] [--checkout DIR] | install"
}

main() {
  local command="${1:-}" replace=0 checkout=""
  [ -n "$command" ] || usage
  shift
  while [ "$#" -gt 0 ]; do
    case "$command $1" in
      "init --replace") replace=1 ;;
      "init --checkout")
        [ -n "${2:-}" ] || usage
        checkout="$2"
        shift
        ;;
      *) usage ;;
    esac
    shift
  done

  filone_init
  if [ -n "$checkout" ]; then
    [ -d "$checkout/nodes/$FILONE_NODE" ] || die "no directory for node '$FILONE_NODE' in $checkout"
    FILONE_CHECKOUT="$(cd "$checkout" && pwd)"
    FILONE_NODE_DIR="$FILONE_CHECKOUT/nodes/$FILONE_NODE"
    load_machine_env
  fi
  openbao_peer_link ||
    die "this machine is not on the OpenBao peer link: nodes/$FILONE_NODE has no
       machines/<letter>/machine.env with OPENBAO_ADDRESS for it"

  TLS_DIR="$(openbao_tls_dir)"
  case "$command" in
    init) init "$replace" ;;
    install) install_pins ;;
    *) usage ;;
  esac
}

init() { # init <replace>
  local name work
  if [ -e "$TLS_DIR/openbao.key" ] && [ "$1" != 1 ]; then
    die "$TLS_DIR/openbao.key already exists. Its certificate is the pin the peers trust;
       run with --replace only to rotate it, as docs/runbook/rotate-openbao-peer-certificate.md says."
  fi
  name="filone-${FILONE_NODE//\//-}-$FILONE_MACHINE"
  make_tls_dir
  work="$(mktemp -d "$TLS_DIR/.init.XXXXXX")"
  # shellcheck disable=SC2064 # expand now: $work is local
  trap "rm -rf '$work'" EXIT

  (umask 077 && openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
    -keyout "$work/openbao.key" -out "$work/openbao.crt" -days "$VALID_DAYS" \
    -subj "/CN=$name" \
    -addext "subjectAltName=IP:$OPENBAO_ADDRESS" \
    -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,digitalSignature,keyCertSign" \
    -addext "extendedKeyUsage=serverAuth" 2>"$work/openssl.err") || {
    cat "$work/openssl.err" >&2
    die "openssl could not make the key and certificate"
  }
  check_pin "$work/openbao.crt" "$OPENBAO_ADDRESS" ||
    die "the new certificate fails strict verification for $OPENBAO_ADDRESS"

  install -m 0640 -o root -g "$FILONE_OPENBAO_GID" "$work/openbao.key" "$TLS_DIR/openbao.key.new"
  install -m 0644 -o root -g root "$work/openbao.crt" "$TLS_DIR/openbao.crt.new"
  mv "$TLS_DIR/openbao.key.new" "$TLS_DIR/openbao.key"
  mv "$TLS_DIR/openbao.crt.new" "$TLS_DIR/openbao.crt"

  echo "Key and certificate written to $TLS_DIR:" >&2
  openssl x509 -in "$TLS_DIR/openbao.crt" -noout -subject -enddate -ext subjectAltName |
    sed 's/^/  /' >&2
  echo >&2
  echo "Commit this as nodes/$FILONE_NODE/machines/$FILONE_MACHINE/openbao.crt:" >&2
  cat "$TLS_DIR/openbao.crt"
}

# Strict verification of a pinned certificate as its own CA, for a TLS server
# at the address.
check_pin() { # check_pin <pem file> <address>
  openssl verify -x509_strict -purpose sslserver -verify_ip "$2" -CAfile "$1" "$1" >/dev/null 2>&1
}

install_pins() {
  local letter address pin pins="" missing=""
  make_tls_dir
  while read -r letter address; do
    [ -n "$letter" ] || continue
    pin="$FILONE_NODE_DIR/machines/$letter/openbao.crt"
    if [ ! -f "$pin" ]; then
      missing+=" $letter"
      continue
    fi
    check_pin "$pin" "$address" ||
      die "$pin fails strict verification as the certificate of $address; peers.crt is left as it was"
    pins+="$(cat "$pin")"$'\n'
  done <<<"$(openbao_peers "$FILONE_NODE_DIR" "$FILONE_MACHINE")"

  if [ -n "$missing" ]; then
    echo "  OpenBao peers with no committed certificate yet, left out of peers.crt:$missing"
  fi
  if printf '%s' "$pins" | cmp -s - "$TLS_DIR/peers.crt"; then
    echo "  OpenBao peer pins unchanged"
    return 0
  fi
  printf '%s' "$pins" >"$TLS_DIR/peers.crt.new"
  chmod 0644 "$TLS_DIR/peers.crt.new"
  mv "$TLS_DIR/peers.crt.new" "$TLS_DIR/peers.crt"
  echo "  OpenBao peer pins written to $TLS_DIR/peers.crt"
}

# Traversable by the openbao group, which reads the key through it.
make_tls_dir() {
  install -d -m 0750 -o root -g "$FILONE_OPENBAO_GID" "$TLS_DIR"
}

main "$@"
