#!/usr/bin/env bash
# Tests for scripts/host/setup-legacy-db-link.sh, run from any machine:
#
#   scripts/host/tests/setup-legacy-db-link.test.sh
#
# The script runs as root against the host's packages, units and nftables, so
# here it runs against stubs that log every call. The script and lib.sh are
# copied into a temporary directory with the paths they use moved under the
# case's own root, so nothing outside the temporary directory changes.
#
# Plain bash 4.4 or later.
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

SCRIPTS="$(cd "$(dirname "$0")/.." && pwd)"
REAL_INSTALL="$(command -v install)"
REAL_BASH="$(command -v bash)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/legacy-db-link-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

# Documentation addresses (RFC 5737).
DB=192.0.2.9
CLIENT=198.51.100.7

failures=0
current=""
check() { # check <description> <command...>
  local description="$1"
  shift
  if "$@"; then
    printf '  ok   %s\n' "$current: $description"
  else
    printf '  FAIL %s\n' "$current: $description"
    failures=$((failures + 1))
    sed 's/^/       | /' "$CASE/output"
  fi
}

# --- Stubs -------------------------------------------------------------------

BIN="$WORK/bin"
mkdir -p "$BIN"
printf '#!/usr/bin/env bash\necho 0\n' >"$BIN/id"
for tool in flock systemctl apt-get; do
  # shellcheck disable=SC2016 # expanded by the stub
  printf '#!/usr/bin/env bash\necho "%s $*" >>"$STUB_STATE/calls"\n' "$tool" >"$BIN/$tool"
done
# tailscale exists once apt-get has installed it.
cat >>"$BIN/apt-get" <<'STUB'
case " $* " in *" install "*) cp "$STUB_STATE/../tailscale" "$STUB_STATE/bin/tailscale" ;; esac
STUB
cat >"$BIN/nft" <<'STUB'
#!/usr/bin/env bash
echo "nft $*" >>"$STUB_STATE/calls"
case "$1" in
  list) cat "$STUB_STATE/nft-loaded" 2>/dev/null ;;
  delete) rm "$STUB_STATE/nft-loaded" ;;
  -f) [ ! -e "$STUB_STATE/nft-refuses" ] && cp "$2" "$STUB_STATE/nft-loaded" ;;
esac
STUB
cat >"$BIN/ip" <<'STUB'
#!/usr/bin/env bash
echo "ip $*" >>"$STUB_STATE/calls"
[ "$3" != get ] || echo "$4 dev $(cat "$STUB_STATE/route-dev") src 100.64.0.1 "
STUB
cat >"$BIN/curl" <<'STUB'
#!/usr/bin/env bash
while [ "$1" != -o ]; do shift; done
echo key >"$2"
STUB
cat >"$BIN/sha256sum" <<'STUB'
#!/usr/bin/env bash
[ ! -e "$STUB_STATE/wrong-key" ]
STUB
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
[ -e "$STUB_STATE/compat-running" ] && echo true
STUB
# The connection to the database.
cat >"$BIN/timeout" <<'STUB'
#!/usr/bin/env bash
echo "connect ${*: -1}" >>"$STUB_STATE/calls"
[ ! -e "$STUB_STATE/db-down" ]
STUB
# The real install, without the ownership a test run cannot set.
cat >"$BIN/install" <<STUB
#!$REAL_BASH
args=()
while [ "\$#" -gt 0 ]; do
  case "\$1" in
    -o | -g) shift 2 ;;
    *) args+=("\$1"); shift ;;
  esac
done
exec "$REAL_INSTALL" "\${args[@]}"
STUB
chmod +x "$BIN"/*

# --- Fixtures ----------------------------------------------------------------

new_case() {
  current="$1"
  CASE="$WORK/case-${1//[^a-zA-Z0-9]/-}"
  ROOT="$CASE/root"
  SRC="$CASE/checkout/scripts/host"
  STUB_STATE="$CASE/state"
  mkdir -p "$ROOT"/{etc/fil-one,etc/systemd/system,etc/apt/sources.list.d,run,usr/share/keyrings} \
    "$SRC" "$CASE/checkout/systemd" "$STUB_STATE/bin"
  : >"$STUB_STATE/calls"
  echo tailscale0 >"$STUB_STATE/route-dev"
  printf 'ID=ubuntu\nVERSION_CODENAME=test\n' >"$ROOT/etc/os-release"
  cat >"$CASE/tailscale" <<'STUB'
#!/usr/bin/env bash
echo "tailscale $*" >>"$STUB_STATE/calls"
if [ "$1" = up ]; then
  [ -z "${FILONE_DEPLOY_LOCK_HELD:-}" ] && ! { : >&9; } 2>/dev/null || echo "lock held" >>"$STUB_STATE/calls"
fi
case "$1" in
  up) [ ! -e "$STUB_STATE/no-approval" ] ;;
  status) echo '{"BackendState": "'"$(cat "$STUB_STATE/backend" 2>/dev/null || echo Running)"'"}' ;;
esac
STUB
  chmod +x "$CASE/tailscale"
  cp -R "$SCRIPTS/setup-legacy-db-link.sh" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$SRC/"
  local file
  for file in "$SRC/setup-legacy-db-link.sh" "$SRC/lib.sh" "$SRC"/lib/*.sh; do
    sed -e "s#/etc/#$ROOT/etc/#g" -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
      -e "s#/usr/share/keyrings#$ROOT/usr/share/keyrings#g" "$file" >"$file.new"
    mv "$file.new" "$file"
  done
}

run_link() { # run_link [NAME=value...] [command]
  local inputs=()
  while [[ "${1:-}" == *=* ]]; do
    inputs+=("$1")
    shift
  done
  status=0
  env "${inputs[@]}" PATH="$STUB_STATE/bin:$BIN:$PATH" STUB_STATE="$STUB_STATE" \
    bash "$SRC/setup-legacy-db-link.sh" "$@" >"$CASE/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$CASE/output"; }
called() { grep -qE -- "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }
loaded_has() { grep -qF -- "$1" "$STUB_STATE/nft-loaded"; }
loaded_lacks() { ! loaded_has "$1"; }
call_line() { grep -nE -- "$1" "$STUB_STATE/calls" | head -1 | cut -d: -f1; }
before() { [ "$(call_line "$1")" -lt "$(call_line "$2")" ]; }

# --- Cases -------------------------------------------------------------------

echo "setup-legacy-db-link.sh"

new_case "first run"
run_link LEGACY_DB_ADDRESS=$DB LEGACY_DB_CLIENT_ADDRESS=$CLIENT
check "succeeds" succeeded
check "loads the table before joining" before '^nft -f' '^tailscale up'
check "blocks every other route to the database before the table" \
  before "^ip route replace unreachable $DB/32 metric 4294967295\$" '^nft -f'
check "admits the client alone" loaded_has "elements = { $CLIENT }"
check "keeps database traffic off every other interface" loaded_has "ip daddr $DB oifname != \"tailscale0\" drop"
check "joins under the tag, with Tailscale's firewall and DNS off" \
  called '^tailscale up .*--advertise-tags=tag:appliance .*--accept-dns=false --netfilter-mode=off --shields-up'
check "waits for the sign-in without the deploy lock" not_called '^lock held'
check "enables the boot unit" called '^systemctl enable filone-legacy-db-link.service'
check "connects to the database" called "^connect $DB\$"
check "says so" said "answers over the tailnet"
: >"$STUB_STATE/calls"
run_link
check "a second run without inputs succeeds" succeeded
check "and keeps the client" loaded_has "elements = { $CLIENT }"
check "and installs nothing" not_called '^apt-get'
run_link LEGACY_DB_CLIENT_ADDRESS=198.51.100.8 status
check "status fails when the table admits another client" said "admits another client"
run_link LEGACY_DB_CLIENT_ADDRESS=
check "an empty client succeeds" succeeded
check "and takes the client off" loaded_lacks elements

new_case "no client yet"
run_link LEGACY_DB_ADDRESS=$DB
check "succeeds" succeeded
check "admits no container" loaded_lacks elements
check "still drops the rest" loaded_has "ip saddr != @clients drop"
check "says so" said "No container is admitted"

new_case "bad inputs"
run_link
check "no address fails" failed
run_link LEGACY_DB_ADDRESS=192.0.2.09
check "a leading zero fails" failed
run_link LEGACY_DB_ADDRESS=$DB LEGACY_DB_CLIENT_ADDRESS=198.51.100.0/24
check "a whole subnet as the client fails" failed
check "nothing changed" test ! -s "$STUB_STATE/calls"

new_case "another signing key"
touch "$STUB_STATE/wrong-key"
run_link LEGACY_DB_ADDRESS=$DB
check "fails" failed
check "installs nothing" not_called '^apt-get'

new_case "nft refuses"
touch "$STUB_STATE/nft-refuses"
run_link LEGACY_DB_ADDRESS=$DB
check "fails" failed
check "does not join" not_called '^tailscale'

new_case "sign-in not approved"
touch "$STUB_STATE/no-approval"
run_link LEGACY_DB_ADDRESS=$DB
check "fails" failed
check "says to run it again" said "run this again for a new sign-in link"

new_case "status"
run_link LEGACY_DB_ADDRESS=$DB
echo NeedsLogin >"$STUB_STATE/backend"
run_link status
check "fails when logged out" failed
rm "$STUB_STATE/backend"
echo eth0 >"$STUB_STATE/route-dev"
run_link status
check "fails without the tailnet's route" said "the tailnet does not offer the database's address"
echo tailscale0 >"$STUB_STATE/route-dev"
touch "$STUB_STATE/db-down"
run_link status
check "fails when the database does not answer" said "does not accept a connection"
rm "$STUB_STATE/db-down" "$STUB_STATE/nft-loaded"
run_link status
check "fails without the table" failed
run_link firewall
run_link status
check "firewall loads it again" succeeded

new_case "down"
run_link LEGACY_DB_ADDRESS=$DB
touch "$STUB_STATE/compat-running"
run_link down
check "refuses while the client runs" failed
check "and keeps the table" test -e "$STUB_STATE/nft-loaded"
rm "$STUB_STATE/compat-running"
run_link down
check "succeeds" succeeded
check "logs out" called '^tailscale logout'
check "stops tailscaled before the table goes" before 'disable --now tailscaled' '^nft delete table'
check "removes the unreachable route" called "^ip route del unreachable $DB/32 "
check "removes the settings" test ! -e "$ROOT/etc/fil-one/legacy-db-link.conf"
run_link down
check "a second down succeeds" succeeded

[ "$failures" -eq 0 ] || { echo "$failures failed" >&2; exit 1; }
echo "all passed"
