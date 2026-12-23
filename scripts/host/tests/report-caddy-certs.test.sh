#!/usr/bin/env bash
# Tests for scripts/host/report-caddy-certs.sh, run from any machine:
#
#   scripts/host/tests/report-caddy-certs.test.sh
#
# The script runs as root, names a machine's sites from the checkout's Caddy
# configuration, and asks Caddy's listener for each site's certificate with
# `openssl s_client`. Here a stub openssl answers s_client with the PEM in a
# file per server name in the case's state directory, as Caddy would, or with
# nothing for a name it has no certificate for, and runs the real openssl for
# everything else, so the dates and the host name check are the real ones. A
# stub timeout runs its command directly. The certificates are real ones, made
# once for these tests with fixed dates and pasted below, so each expected
# value is a known Unix time. The script and lib.sh are copied into a temporary
# directory with /etc/fil-one, /run/fil-one and /mnt moved under the case's own
# root, and stub id, stat and install commands stand in for root, a mounted
# control volume and root ownership. Nothing outside the temporary directory
# changes.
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
REAL_OPENSSL="$(command -v openssl)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/report-caddy-certs-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

NODE=test/zone-1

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

# EC P-256, each with its host name as common name and only subject
# alternative name. The validity of each, and its notBefore and notAfter as
# Unix time:
#
#   piri    piri-0.test.example   2026-11-01 to 2027-01-30   1793491200 1801267200
#   s3      s3.test.example       2026-12-01 to 2027-03-01   1796083200 1803859200
#   other   other.test.example    2026-12-01 to 2027-03-01   (names another host)

pem_piri() {
  cat <<'PEM'
-----BEGIN CERTIFICATE-----
MIIBbDCCARKgAwIBAgIBAjAKBggqhkjOPQQDAjAeMRwwGgYDVQQDDBNwaXJpLTAu
dGVzdC5leGFtcGxlMB4XDTI2MTEwMTAwMDAwMFoXDTI3MDEzMDAwMDAwMFowHjEc
MBoGA1UEAwwTcGlyaS0wLnRlc3QuZXhhbXBsZTBZMBMGByqGSM49AgEGCCqGSM49
AwEHA0IABD5JtXdNeehFmKa0qiy+pagGUKwilWteMhznstNQAFNkU1jrmG3eO79L
JMTWl0IBJfP41LjfVQO3VUXt/V4Hh3ejQTA/MB4GA1UdEQQXMBWCE3BpcmktMC50
ZXN0LmV4YW1wbGUwHQYDVR0OBBYEFLRpt+bfjhoCohgzA49SonEh6tygMAoGCCqG
SM49BAMCA0gAMEUCIQC1/qqgJ6HM0wtofopzo8LLz7d8o2UP36rWtpHNOlPlugIg
K4mNQHNPRki2XF8XSjZr05uj3aUGpWpkDeIRftdLIQs=
-----END CERTIFICATE-----
PEM
}

pem_s3() {
  cat <<'PEM'
-----BEGIN CERTIFICATE-----
MIIBYTCCAQagAwIBAgIBAzAKBggqhkjOPQQDAjAaMRgwFgYDVQQDDA9zMy50ZXN0
LmV4YW1wbGUwHhcNMjYxMjAxMDAwMDAwWhcNMjcwMzAxMDAwMDAwWjAaMRgwFgYD
VQQDDA9zMy50ZXN0LmV4YW1wbGUwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAARY
VdSotJEl2OxguboYM8DQywWvivduEBChGc8WSk+s4pkLnNTd4Om7+RdPtBjPY39W
F+8Jw/+gqc/jAoZ7LaQooz0wOzAaBgNVHREEEzARgg9zMy50ZXN0LmV4YW1wbGUw
HQYDVR0OBBYEFHYkxjuhFw2xumHNbssdoP6pGee3MAoGCCqGSM49BAMCA0kAMEYC
IQC6O5bcekt7w8NiV7KZywON1NRNsLamJS4ODa5tudWKhgIhAJkLN/zkfxuJ2OUH
Cm4yWgQRNou93UXeNNwVUJqtSkAE
-----END CERTIFICATE-----
PEM
}

pem_other() {
  cat <<'PEM'
-----BEGIN CERTIFICATE-----
MIIBaTCCAQ+gAwIBAgIBBDAKBggqhkjOPQQDAjAdMRswGQYDVQQDDBJvdGhlci50
ZXN0LmV4YW1wbGUwHhcNMjYxMjAxMDAwMDAwWhcNMjcwMzAxMDAwMDAwWjAdMRsw
GQYDVQQDDBJvdGhlci50ZXN0LmV4YW1wbGUwWTATBgcqhkjOPQIBBggqhkjOPQMB
BwNCAAQlVUOUv2JVJQNEhf/pCFwHigdp5ZHd1zLeZJTPvTi8fmSS7s81tM359N+i
DvTu2FZHw1o4HldxtqHPda5iD934o0AwPjAdBgNVHREEFjAUghJvdGhlci50ZXN0
LmV4YW1wbGUwHQYDVR0OBBYEFCF4tJ5ZzSWs7m/zgWgZ4c75RkUSMAoGCCqGSM49
BAMCA0gAMEUCIQCHx1mIO8Iuts+2p27aPksFZVu/hIvA54TpMc055k8mLQIgF7ah
rAM6s+kYvzWvuYX9XB30EzjJwPMyHQ66v1vKeJ8=
-----END CERTIFICATE-----
PEM
}

# --- Stubs -------------------------------------------------------------------

BIN="$WORK/bin"
mkdir -p "$BIN"
printf '#!/usr/bin/env bash\necho 0\n' >"$BIN/id"
cat >"$BIN/stat" <<'STUB'
#!/usr/bin/env bash
[ "${*: -1}" = / ] && echo 1 || echo 2
STUB
cat >"$BIN/install" <<STUB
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
# The duration is dropped; the command runs as it is.
cat >"$BIN/timeout" <<'STUB'
#!/usr/bin/env bash
shift
exec "$@"
STUB
# s_client answers with sni-<server name> in the state directory, which holds
# the PEM Caddy would serve for that name, or with nothing and a failure for a
# name it has none for. Every other openssl command is the real one.
cat >"$BIN/openssl" <<STUB
#!/usr/bin/env bash
[ "\$1" = s_client ] || exec "$REAL_OPENSSL" "\$@"
echo "openssl \$*" >>"\$STUB_STATE/calls"
while [ "\$#" -gt 0 ] && [ "\$1" != -servername ]; do shift; done
[ -f "\$STUB_STATE/sni-\$2" ] || { echo "error:0A000438:SSL routines::tlsv1 alert internal error" >&2; exit 1; }
printf 'CONNECTED(00000003)\n---\nCertificate chain\n'
cat "\$STUB_STATE/sni-\$2"
printf -- '---\nServer certificate\n'
[ ! -f "\$STUB_STATE/exit1-\$2" ] || exit 1
STUB
chmod +x "$BIN"/*

# --- Fixtures ----------------------------------------------------------------

HOST_PIRI=piri-0.test.example
HOST_S3=s3.test.example

new_case() {
  current="$1"
  CASE="$WORK/case-$(printf '%s' "$1" | tr -c 'a-zA-Z0-9' -)"
  ROOT="$CASE/root"
  SRC="$CASE/src"
  STUB_STATE="$CASE/state"
  CHECKOUT="$ROOT/opt/fil-one"
  NODE_DIR="$CHECKOUT/nodes/$NODE"
  CADDY_DIR="$NODE_DIR/platform/config/caddy"
  CONTROL="$ROOT/mnt/control"
  METRICS="$CONTROL/state/metrics"
  PROM="$METRICS/caddy_certs.prom"
  mkdir -p "$ROOT/etc/fil-one" "$CONTROL" "$SRC" "$STUB_STATE" "$CADDY_DIR"
  : >"$STUB_STATE/calls"
  cat >"$NODE_DIR/node.env" <<ENV
FILONE_NODE=$NODE
STAGE=test
REGION_LABEL=test-1
FILONE_CONTROL_DIR=/mnt/control
PIRI_HOSTNAME_SUFFIX=test.example
INGOT_HOSTNAME=$HOST_S3
ENV
  # The platform's Caddyfile, as prod's: placeholders in the site addresses,
  # a snippet, nested blocks, and a listener that is not a site.
  cat >"$CADDY_DIR/Caddyfile" <<'CADDYFILE'
{
	admin 127.0.0.1:2019
}

(piri) {
	handle {
		reverse_proxy {args[0]}:3000
	}
}

https://piri-0.{$PIRI_HOSTNAME_SUFFIX} {
	import piri piri-0
}

https://{$INGOT_HOSTNAME} {
	reverse_proxy ingot:9000
}

http://:2020 {
	metrics
}
CADDYFILE
  pem_piri >"$STUB_STATE/sni-$HOST_PIRI"
  pem_s3 >"$STUB_STATE/sni-$HOST_S3"
  cat >"$ROOT/etc/fil-one/node.conf" <<CONF
FILONE_NODE=$NODE
FILONE_CHECKOUT=$CHECKOUT
CONF
  cp -R "$SCRIPTS/report-caddy-certs.sh" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/report-caddy-certs.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh "$NODE_DIR/node.env"; do
    sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" \
      -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
      -e "s#/mnt/#$ROOT/mnt/#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

# The host Caddy's file, as staging's: indented, with a wildcard, a site with a
# port and a repeated site that are not probed or probed once.
host_caddy() {
  echo "FILONE_HOST_CADDY=true" >>"$ROOT/etc/fil-one/node.conf"
  cat >"$CADDY_DIR/host-caddy.caddy" <<'CADDYFILE'
# Imported by the host-operated Caddy configuration.
(filone-piri) {
  handle {
    reverse_proxy 127.0.0.1:{args[0]}
  }
}

https://piri-0.test.example {
  import filone-piri 15100
}

https://s3.test.example {
  handle {
    reverse_proxy 127.0.0.1:15200
  }
}

https://piri-0.test.example {
  import filone-piri 15100
}

https://*.wild.test.example {
  respond 200
}

https://port.test.example:8443 {
  respond 200
}
CADDYFILE
}

run_report() {
  status=0
  PATH="$BIN:$PATH" STUB_STATE="$STUB_STATE" \
    bash "$SRC/report-caddy-certs.sh" "$@" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
has_line() { [ -f "$PROM" ] && grep -qxF -- "$1" "$PROM"; }
lacks() { [ -f "$PROM" ] && ! grep -qF -- "$1" "$PROM"; }
samples() { [ "$(grep -vc '^#' "$PROM")" -eq "$1" ]; }
called() { grep -qF -- "$1" "$STUB_STATE/calls"; }
asked_count() { [ "$(grep -c "s_client" "$STUB_STATE/calls")" -eq "$1" ]; }
mode_is() { [ -n "$(find "$1" -perm "$2")" ]; }
no_temp_files() { [ -z "$(find "$METRICS" -name '.*' -type f 2>/dev/null)" ]; }

# Each family in the file has one HELP and one TYPE line, before its samples,
# which is what the textfile collector needs to parse it. A family declared
# twice would take every textfile metric on the node down with it.
well_formed() {
  [ -f "$PROM" ] || return 1
  awk '
    /^# HELP / { help[$3]++; next }
    /^# TYPE / { if ($4 != "gauge" || !help[$3]) bad = 1; type[$3]++; next }
    {
      name = $1
      sub(/\{.*/, "", name)
      if (!type[name] || $2 !~ /^[0-9]+$/) bad = 1
    }
    END {
      for (n in help) if (help[n] != 1 || type[n] != 1) bad = 1
      exit bad
    }' "$PROM"
}

show_output_on_failure() {
  [ "$failures" -eq "$1" ] && return 0
  sed 's/^/       | /' "$CASE/output"
  [ ! -f "$PROM" ] || sed 's/^/       > /' "$PROM"
}

# --- Cases -------------------------------------------------------------------

before=$failures
new_case "the platform's Caddyfile"
run_report
check "succeeds" succeeded
check "writes caddy_certs.prom readable by Alloy" mode_is "$PROM" 644
check "the file parses" well_formed
check "reports the first site as probed" has_line "caddy_site_tls_probe_success{host=\"$HOST_PIRI\"} 1"
check "reports its start" has_line "caddy_site_tls_not_before_timestamp_seconds{host=\"$HOST_PIRI\"} 1793491200"
check "reports its expiry" has_line "caddy_site_tls_not_after_timestamp_seconds{host=\"$HOST_PIRI\"} 1801267200"
check "reports the second site as probed, its name from node.env" \
  has_line "caddy_site_tls_probe_success{host=\"$HOST_S3\"} 1"
check "reports its start" has_line "caddy_site_tls_not_before_timestamp_seconds{host=\"$HOST_S3\"} 1796083200"
check "reports its expiry" has_line "caddy_site_tls_not_after_timestamp_seconds{host=\"$HOST_S3\"} 1803859200"
check "reports nothing else" samples 6
check "asks Caddy's listener on loopback, with the host as the server name" \
  called "openssl s_client -connect 127.0.0.1:443 -servername $HOST_PIRI"
check "asks once for each of the two sites" asked_count 2
check "leaves no temporary file behind" no_temp_files
show_output_on_failure "$before"

before=$failures
new_case "the host Caddy's file"
host_caddy
run_report
check "succeeds" succeeded
check "reports the first site" has_line "caddy_site_tls_not_after_timestamp_seconds{host=\"$HOST_PIRI\"} 1801267200"
check "and the second" has_line "caddy_site_tls_not_after_timestamp_seconds{host=\"$HOST_S3\"} 1803859200"
check "reports nothing else, a site named twice once" samples 6
check "asks only for those" asked_count 2
check "names the wildcard as not probed" said "not probing the site address *.wild.test.example"
check "and the site with a port" said "not probing the site address port.test.example:8443"
check "the file parses" well_formed
show_output_on_failure "$before"

before=$failures
new_case "a site Caddy has no certificate for yet"
rm "$STUB_STATE/sni-$HOST_S3"
run_report
check "succeeds" succeeded
check "reports it as not probed" has_line "caddy_site_tls_probe_success{host=\"$HOST_S3\"} 0"
check "with no dates" lacks "host=\"$HOST_S3\"} 18"
check "says so" said "no certificate for $HOST_S3"
check "still reports the other site's expiry" has_line "caddy_site_tls_not_after_timestamp_seconds{host=\"$HOST_PIRI\"} 1801267200"
check "reports nothing else" samples 4
check "the file parses" well_formed
show_output_on_failure "$before"

before=$failures
new_case "a certificate that names another host"
pem_other >"$STUB_STATE/sni-$HOST_S3"
run_report
check "succeeds" succeeded
check "reports the site as not probed" has_line "caddy_site_tls_probe_success{host=\"$HOST_S3\"} 0"
check "and no dates for it" samples 4
show_output_on_failure "$before"

before=$failures
new_case "every site failing"
rm "$STUB_STATE"/sni-*
run_report
check "succeeds" succeeded
check "reports each as not probed" samples 2
check "the file parses" well_formed
show_output_on_failure "$before"

before=$failures
new_case "a probe that fails after the certificate arrived"
: >"$STUB_STATE/exit1-$HOST_S3"
run_report
check "succeeds" succeeded
check "still reports the certificate it read" \
  has_line "caddy_site_tls_not_after_timestamp_seconds{host=\"$HOST_S3\"} 1803859200"
check "as probed" has_line "caddy_site_tls_probe_success{host=\"$HOST_S3\"} 1"
show_output_on_failure "$before"

before=$failures
new_case "a placeholder value that is not a plain host name"
sed -i "s/^INGOT_HOSTNAME=.*/INGOT_HOSTNAME='a\\&b.{\$INGOT_HOSTNAME}'/" "$NODE_DIR/node.env"
run_report
check "succeeds" succeeded
check "names the site as not probed, its value taken as written" \
  said "not probing the site address a&b.{\$INGOT_HOSTNAME}"
show_output_on_failure "$before"

before=$failures
new_case "a placeholder node.env does not set"
sed -i '/^INGOT_HOSTNAME=/d' "$NODE_DIR/node.env"
mkdir -p "$METRICS"
echo stale >"$PROM"
run_report
check "fails" failed
check "names the placeholder" said 'INGOT_HOSTNAME'
check "leaves the last report in place" has_line stale
show_output_on_failure "$before"

before=$failures
new_case "no Caddy configuration for the machine"
rm "$CADDY_DIR/Caddyfile"
mkdir -p "$METRICS"
echo stale >"$PROM"
run_report
check "succeeds" succeeded
check "removes the file" test ! -e "$PROM"
check "asks nothing" asked_count 0
show_output_on_failure "$before"

before=$failures
new_case "a file that names no site"
printf '{\n\tadmin 127.0.0.1:2019\n}\n' >"$CADDY_DIR/Caddyfile"
mkdir -p "$METRICS"
echo stale >"$PROM"
run_report
check "succeeds" succeeded
check "removes the file" test ! -e "$PROM"
show_output_on_failure "$before"

# A hand run over SSH brings the caller's locale. This only tests anything on a
# machine with de_DE.UTF-8 installed; elsewhere the C locale stands in for it.
before=$failures
new_case "a German locale"
LC_ALL=de_DE.UTF-8 run_report
check "reads the dates all the same" has_line "caddy_site_tls_not_after_timestamp_seconds{host=\"$HOST_S3\"} 1803859200"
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
