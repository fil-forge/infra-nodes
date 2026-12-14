# shellcheck shell=bash
# Stubs and helpers shared by the tests for scripts/host/setup-vpn.sh, the
# setup-vpn.*.test.sh files next to this one. Each sources this file, runs
# its cases and ends with finish. Each runs from any machine:
#
#   scripts/host/tests/setup-vpn.inputs.test.sh
#
# The script runs as root against the host's network stack, so here it runs
# against stubs. Each case puts stub ip, nft, ufw, swanctl, systemctl, sysctl,
# ping, docker and id commands first on PATH. They answer from files in a
# temporary directory and append every call to a log the assertions read. Stub
# install, cat, cmp, stat, mv and rm commands absorb the file reads and writes:
# a path under /etc, /run, /mnt, /var/lib or /root is moved under the case's own
# root directory. The script reads and writes those paths only through these
# commands, so nothing outside the temporary directory changes.
#
# Nothing here reaches a real gateway: the stubs stand in for strongSwan's SA
# state and the pings through each tunnel.
#
# Plain bash 4.4 or later, with no dependencies beyond the ones the script
# itself has.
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
SCRIPT="$HERE/../setup-vpn.sh"
REAL_CAT="$(command -v cat)"
REAL_CMP="$(command -v cmp)"
REAL_RM="$(command -v rm)"
REAL_MKTEMP="$(command -v mktemp)"
REAL_MV="$(command -v mv)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/setup-vpn-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

# Documentation addresses (RFC 5737) for anything public, link-local /30s for
# the inside addresses, and private ranges no real configuration uses.
PUBLIC=192.0.2.10
TUNNEL1=198.51.100.1
TUNNEL2=198.51.100.2
TUNNEL3=198.51.100.3
TUNNEL4=198.51.100.4
INSIDE1_LOCAL=169.254.200.2/30
INSIDE1_REMOTE=169.254.200.1
INSIDE2_LOCAL=169.254.200.6/30
INSIDE2_REMOTE=169.254.200.5
# The VPC side central's VPN document states, which the script pins.
VPC=10.20.192.0/18
OTHER_VPC=10.99.0.0/18
SITE=10.98.0.7
CONTAINERS=172.31.0.0/16
# Two keys shaped like AWS's, made up for the test.
PSK1_VALUE=test_key.one_K9f2Lq7
PSK2_VALUE=test_key.two_X3m8Rv1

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

# --- Stubs -------------------------------------------------------------------

write_stubs() {
  local bin="$1" tool

  cat >"$bin/id" <<'STUB'
#!/usr/bin/env bash
[ "$1" = -u ] && { cat "$STUB_STATE/uid"; exit 0; }
exit 1
STUB

  # Links are directories under $STUB_STATE/links holding type, if_id, mtu
  # and up files, and each link's addresses are lines in its addrs file. The
  # main routing table is $STUB_STATE/routes, one route per line. ip ends each
  # route line it prints with a space, and so does the stub. Every call that
  # changes something is logged.
  cat >"$bin/ip" <<'STUB'
#!/usr/bin/env bash
echo "ip $*" >>"$STUB_STATE/calls"
links="$STUB_STATE/links"
routes="$STUB_STATE/routes"
[ -e "$routes" ] || : >"$routes"
show_link() { # show_link <name> <details?>
  local dir="$links/$1" flags="NOARP" line
  [ -d "$dir" ] || { echo "Device \"$1\" does not exist." >&2; exit 1; }
  [ ! -e "$dir/up" ] || flags="$flags,UP,LOWER_UP"
  line="7: $1: <$flags> mtu $(<"$dir/mtu") qdisc noqueue state UNKNOWN"
  if [ -n "$2" ]; then
    read -r type <"$dir/type"
    case "$type" in
      xfrm) line="$line \\    link/none promiscuity 0 \\    xfrm if_id 0x$(<"$dir/if_id") addrgenmode none" ;;
      dummy) line="$line \\    link/ether promiscuity 0 \\    dummy addrgenmode eui64" ;;
    esac
  fi
  echo "$line"
}
show_addrs() { # show_addrs <name>
  local address
  [ -f "$links/$1/addrs" ] || return 0
  while read -r address; do
    echo "7: $1    inet $address scope global $1\\       valid_lft forever"
  done <"$links/$1/addrs"
}
details=""
[ "$1" != -d ] || { details=1; shift; }
[ "$1" != -4 ] || shift
[ "$1" != -o ] || shift
case "$1 $2" in
  "route show")
    if [ "$3" = default ]; then echo "default via 192.0.2.1 dev eth0 proto static "; exit 0; fi
    if [ -z "${3:-}" ]; then
      echo "default via 192.0.2.1 dev eth0 proto static "
      sed 's/$/ /' "$routes"
      exit 0
    fi
    case "$3" in
      exact) awk -v p="$4" '($1 == p) || ($1 == "unreachable" && $2 == p) { print $0 " " }' "$routes" ;;
      # Every route whose prefix is the one given or a longer one inside it.
      root)
        to_int() { local IFS=. a b c d; read -r a b c d <<<"$1"; echo $(((a << 24) + (b << 16) + (c << 8) + d)); }
        base="$(to_int "${4%/*}")"
        bits="${4#*/}"
        while read -r line; do
          [ -n "$line" ] || continue
          destination="${line%% *}"
          [ "$destination" != unreachable ] || { destination="${line#unreachable }"; destination="${destination%% *}"; }
          case "$destination" in */*) ;; *) destination="$destination/32" ;; esac
          [ "${destination#*/}" -ge "$bits" ] || continue
          size=$((1 << (32 - bits)))
          address="$(to_int "${destination%/*}")"
          [ "$address" -ge "$base" ] && [ "$address" -lt $((base + size)) ] && echo "$line "
        done <"$routes"
        ;;
      *) exit 2 ;;
    esac
    ;;
  "route replace")
    if [ "$3" = unreachable ]; then
      grep -v "^unreachable $4 " "$routes" >"$routes.new" || true
      echo "unreachable $4 metric $6" >>"$routes.new"
    else
      grep -v "^$3 dev " "$routes" >"$routes.new" || true
      echo "$3 dev $5 scope link src $7" >>"$routes.new"
    fi
    mv "$routes.new" "$routes"
    ;;
  "route del")
    if [ "$3" = unreachable ]; then pattern="^unreachable $4 "; else pattern="^$3 dev $5 "; fi
    grep -q "$pattern" "$routes" || { echo "RTNETLINK answers: No such process" >&2; exit 2; }
    grep -v "$pattern" "$routes" >"$routes.new" || true
    mv "$routes.new" "$routes"
    ;;
  "link show") show_link "$4" "$details" ;;
  "link add")
    mkdir -p "$links/$3"
    echo 1500 >"$links/$3/mtu"
    echo "$5" >"$links/$3/type"
    [ "$5" != xfrm ] || echo "$9" >"$links/$3/if_id"
    ;;
  "link set")
    name="$4"
    shift 4
    while [ $# -gt 0 ]; do
      case "$1" in
        mtu) echo "$2" >"$links/$name/mtu"; shift ;;
        up) : >>"$links/$name/up" ;;
      esac
      shift
    done
    ;;
  "link del") [ -d "$links/$4" ] || exit 1; rm -r "$links/$4" ;;
  "addr show")
    if [ "${3:-}" = dev ]; then show_addrs "$4"; exit 0; fi
    echo "2: eth0    inet $(<"$STUB_STATE/eth0-address") brd + scope global eth0"
    for dir in "$links"/*; do [ -d "$dir" ] && show_addrs "${dir##*/}"; done
    ;;
  "addr flush") : >"$links/$4/addrs" ;;
  "addr add") echo "$3" >>"$links/$5/addrs" ;;
  *) echo "ip stub: unexpected $*" >&2; exit 2 ;;
esac
exit 0
STUB

  cat >"$bin/nft" <<'STUB'
#!/usr/bin/env bash
echo "nft $*" >>"$STUB_STATE/calls"
case "$1" in
  list) [ -e "$STUB_STATE/nft-loaded" ] ;;
  delete) [ -e "$STUB_STATE/nft-loaded" ] && rm "$STUB_STATE/nft-loaded" ;;
  # Like nft, refuses a ruleset file that is not there, and any ruleset while
  # nft-refuses exists.
  -f)
    [ -f "$STUB_ROOT$2" ] && [ ! -e "$STUB_STATE/nft-refuses" ] || exit 1
    : >>"$STUB_STATE/nft-loaded"
    ;;
  *) exit 2 ;;
esac
STUB

  # Rules are lines in $STUB_STATE/ufw-rules. Like ufw, an existing rule is
  # skipped and a missing one cannot be deleted. While ufw-delete-fails exists,
  # every delete fails as ufw does on an error of its own.
  cat >"$bin/ufw" <<'STUB'
#!/usr/bin/env bash
echo "ufw $*" >>"$STUB_STATE/calls"
rules="$STUB_STATE/ufw-rules"
[ -e "$rules" ] || : >"$rules"
case "$1" in
  # The settings, then a line per rule as ufw lists it, its comment after a #.
  status)
    cat "$STUB_STATE/ufw-status"
    while read -r rule; do
      [ -n "$rule" ] || continue
      from="$(printf '%s\n' "$rule" | sed 's/.* from \([^ ]*\) .*/\1/')"
      comment="$(grep -F "$rule|" "$STUB_STATE/ufw-comments" 2>/dev/null | sed 's/.*|//' | head -1)"
      echo "Anywhere ALLOW IN $from${comment:+ # $comment}"
    done <"$rules"
    ;;
  allow)
    shift
    rule="$(printf '%s\n' "$*" | sed 's/ comment .*//')"
    if grep -qxF "$rule" "$rules"; then echo "Skipping adding existing rule"; exit 0; fi
    echo "$rule" >>"$rules"
    words="$*"
    case "$words" in *" comment "*) echo "$rule|${words##* comment }" >>"$STUB_STATE/ufw-comments" ;; esac
    echo "ufw-change allow $rule" >>"$STUB_STATE/calls"
    echo "Rule added"
    ;;
  delete)
    shift 2
    if [ -e "$STUB_STATE/ufw-delete-fails" ]; then echo "ERROR: problem running iptables" >&2; exit 1; fi
    if grep -qxF "$*" "$rules"; then
      grep -vxF "$*" "$rules" >"$rules.new" || true
      mv "$rules.new" "$rules"
      echo "ufw-change delete $*" >>"$STUB_STATE/calls"
      echo "Rule deleted"
    else
      echo "Could not delete non-existent rule"
    fi
    ;;
esac
STUB

  # A file sa-up-<n> makes tunnel n's SAs established and installed.
  cat >"$bin/swanctl" <<'STUB'
#!/usr/bin/env bash
echo "swanctl $*" >>"$STUB_STATE/calls"
case "$1" in
  --list-sas)
    name="$3"
    n="${name#tunnel}"
    [ -e "$STUB_STATE/sa-up-$n" ] || exit 0
    echo "$name: #$n, ESTABLISHED, IKEv2, 0123456789abcdef_i* fedcba9876543210_r"
    echo "  AES_GCM_16-256/PRF_HMAC_SHA2_384/ECP_384"
    echo "  $name: #$n, reqid $n, INSTALLED, TUNNEL, ESP:AES_GCM_16-256/ECP_384"
    ;;
  --list-algs) cat "$STUB_STATE/algs" ;;
  # The connections charon loaded, one name per line in conns.
  --list-conns) sed 's/$/: IKEv2, no reauthentication/' "$STUB_STATE/conns" ;;
esac
STUB

  cat >"$bin/ping" <<'STUB'
#!/usr/bin/env bash
echo "ping $*" >>"$STUB_STATE/calls"
while [ $# -gt 1 ]; do
  [ "$1" = -I ] && dev="$2"
  shift
done
[ -e "$STUB_STATE/ping-$dev" ]
STUB

  # Values are files under $STUB_STATE/sysctl; rp_filter reads 1 until set.
  cat >"$bin/sysctl" <<'STUB'
#!/usr/bin/env bash
echo "sysctl $*" >>"$STUB_STATE/calls"
dir="$STUB_STATE/sysctl"
[ -d "$dir" ] || mkdir -p "$dir"
case "$1" in
  -n) if [ -f "$dir/$2" ]; then echo "$(<"$dir/$2")"; else echo 1; fi ;;
  -q) setting="$3"; echo "${setting#*=}" >"$dir/${setting%%=*}" ;;
esac
STUB

  # A file enabled-<unit> or active-<unit> holds that state.
  cat >"$bin/systemctl" <<'STUB'
#!/usr/bin/env bash
echo "systemctl $*" >>"$STUB_STATE/calls"
quiet=""
case "$1" in
  show) [ -e "$STUB_STATE/no-strongswan" ] || echo loaded ;;
  is-active)
    [ "$2" != --quiet ] || { quiet=1; shift; }
    if [ -e "$STUB_STATE/active-$2" ]; then [ -n "$quiet" ] || echo active; exit 0; fi
    [ -n "$quiet" ] || echo inactive
    exit 3
    ;;
  is-enabled) [ -e "$STUB_STATE/enabled-$3" ]; exit ;;
  enable)
    if [ "$2" = --now ]; then : >>"$STUB_STATE/enabled-$3"; : >>"$STUB_STATE/active-$3"
    else : >>"$STUB_STATE/enabled-$2"; fi
    ;;
  disable)
    if [ "$2" = --now ]; then rm -f "$STUB_STATE/enabled-$3" "$STUB_STATE/active-$3"
    else rm -f "$STUB_STATE/enabled-$2"; fi
    ;;
  stop) rm -f "$STUB_STATE/active-$2" ;;
  # While restart-fails exists, a restart fails and leaves the unit as it was.
  restart) [ ! -e "$STUB_STATE/restart-fails" ] || exit 1; : >>"$STUB_STATE/active-$2" ;;
esac
exit 0
STUB

  cat >"$bin/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
if [ "$1" = exec ]; then
  # bao kv get -mount=filone -field=<field> <path>: answers from bao-<path>-<field>.
  for arg in "$@"; do
    case "$arg" in -field=*) field="${arg#-field=}" ;; esac
  done
  [ -f "$STUB_STATE/bao-${*: -1}-$field" ] || exit 2
  cat "$STUB_STATE/bao-${*: -1}-$field"
  exit 0
fi
# Networks are files docker-network-<name> holding the subnets, and a name
# stands in for its ID. ls -q lists them; inspect with a format that starts with
# the name prints a line per network, the name then the subnets.
if [ "$1 $2" = "network ls" ]; then
  for file in "$STUB_STATE"/docker-network-*; do
    [ ! -f "$file" ] || echo "${file##*/docker-network-}"
  done
  exit 0
fi
case "$4" in
  "{{.Name}} "*)
    shift 4
    for network in "$@"; do
      [ -f "$STUB_STATE/docker-network-$network" ] || exit 1
      echo "$network $(cat "$STUB_STATE/docker-network-$network")"
    done
    exit 0
    ;;
esac
network="${*: -1}"
[ -f "$STUB_STATE/docker-network-$network" ] || exit 1
cat "$STUB_STATE/docker-network-$network"
STUB

  cat >"$bin/sleep" <<'STUB'
#!/usr/bin/env bash
exit 0
STUB

  # A file flock-busy-<fd> makes the lock on that descriptor held elsewhere.
  cat >"$bin/flock" <<'STUB'
#!/usr/bin/env bash
echo "flock $*" >>"$STUB_STATE/calls"
[ ! -e "$STUB_STATE/flock-busy-${*: -1}" ]
STUB

  # Installed packages are lines in $STUB_STATE/packages. While apt-fails
  # exists, apt-get install fails and installs nothing.
  cat >"$bin/dpkg-query" <<'STUB'
#!/usr/bin/env bash
grep -qxF "${*: -1}" "$STUB_STATE/packages" || { echo "dpkg-query: no packages found matching ${*: -1}" >&2; exit 1; }
echo "install ok installed"
STUB
  cat >"$bin/apt-get" <<'STUB'
#!/usr/bin/env bash
echo "DEBIAN_FRONTEND=${DEBIAN_FRONTEND:-} apt-get $*" >>"$STUB_STATE/calls"
[ "$1" != update ] || exit 0
[ ! -e "$STUB_STATE/apt-fails" ] || { echo "E: Unable to locate package" >&2; exit 100; }
for arg in "$@"; do
  case "$arg" in -*|install) ;; *) echo "$arg" >>"$STUB_STATE/packages" ;; esac
done
STUB

  # Writes land under $STUB_ROOT instead of on this machine. A file's mode and
  # owner go under $STUB_STATE/meta, where the stat stub reads them. A write to
  # the path named in install-fails, or to that path with a suffix, fails.
  cat >"$bin/install" <<'STUB'
#!/usr/bin/env bash
echo "install $*" >>"$STUB_STATE/calls"
mode=755
owner=0
prev=""; for arg in "$@"; do [ "$prev" != -m ] || mode="$arg"; prev="$arg"; done
case " $* " in *" -o root "*) ;; *" -o "*) owner=1000 ;; esac
destination="${*: -1}"
# The path itself, or the path with a suffix, as the copy written beside it.
if [ -f "$STUB_STATE/install-fails" ] && case "$destination" in "$(cat "$STUB_STATE/install-fails")"*) true ;; *) false ;; esac; then
  echo "install: cannot create regular file '$destination': No space left on device" >&2
  exit 1
fi
map() {
  case "$1" in
    /etc/*|/run/*|/mnt/*|/var/lib/*|/root/*) mapped="$STUB_ROOT$1" ;;
    *) mapped="$1" ;;
  esac
}
dirs=0
args=()
while [ $# -gt 0 ]; do
  case "$1" in
    -d) dirs=1 ;;
    -m|-o|-g) shift ;;
    *) map "$1"; args+=("$mapped") ;;
  esac
  shift
done
if [ "$dirs" = 1 ]; then mkdir -p "${args[@]}"; exit; fi
mkdir -p "${args[1]%/*}"
cp "${args[0]}" "${args[1]}"
meta="$STUB_STATE/meta$destination"; mkdir -p "${meta%/*}"
echo "${mode#0} $owner $owner" >"$STUB_STATE/meta$destination"
STUB

  # stat -c '%a %u %g' <path>, from what the install stub recorded.
  cat >"$bin/stat" <<'STUB'
#!/usr/bin/env bash
[ -f "$STUB_STATE/meta${*: -1}" ] || exit 1
cat "$STUB_STATE/meta${*: -1}"
STUB

  # mv renames on the moved paths, and moves the recorded mode and owner with
  # the file. A rename onto the path named in mv-fails fails.
  cat >"$bin/mv" <<'STUB'
#!/usr/bin/env bash
echo "mv $*" >>"$STUB_STATE/calls"
[ "$1" != -f ] || shift
if [ -f "$STUB_STATE/mv-fails" ] && [ "$2" = "$(cat "$STUB_STATE/mv-fails")" ]; then
  echo "mv: cannot move '$1' to '$2': Input/output error" >&2
  exit 1
fi
map() {
  case "$1" in
    /etc/*|/run/*|/mnt/*|/var/lib/*|/root/*) mapped="$STUB_ROOT$1" ;;
    *) mapped="$1" ;;
  esac
}
map "$1"; from="$mapped"; map "$2"; "$REAL_MV" -f "$from" "$mapped" || exit
if [ -f "$STUB_STATE/meta$1" ]; then
  meta="$STUB_STATE/meta$2"; mkdir -p "${meta%/*}"
  "$REAL_MV" -f "$STUB_STATE/meta$1" "$STUB_STATE/meta$2"
fi
STUB

  # cat, cmp, rm and mktemp run the real command on the moved paths.
  for tool in cat cmp rm mktemp; do
    cat >"$bin/$tool" <<STUB
#!/usr/bin/env bash
[ "$tool" != rm ] || echo "rm \$*" >>"\$STUB_STATE/calls"
args=()
for arg in "\$@"; do
  case "\$arg" in
    /etc/*|/run/*|/mnt/*|/var/lib/*|/root/*) args+=("\$STUB_ROOT\$arg") ;;
    *) args+=("\$arg") ;;
  esac
done
exec "\$REAL_$(printf '%s' "$tool" | tr '[:lower:]' '[:upper:]')" \${args[@]+"\${args[@]}"}
STUB
  done

  chmod +x "$bin"/*
}

# Every case runs the same stubs, so the file writes them once. On macOS a
# newly written executable takes about 30 ms longer to start the first time.
BIN="$WORK/bin"
mkdir -p "$BIN"
write_stubs "$BIN"

# Each stub then starts bash without going through env, and takes its own
# directory off PATH. The cat, mv and rm the stubs run on their state files
# are the real ones: only the script's calls need the logging stubs, and every
# check that reads the log matches the stub call that would have made them.
BASH_PATH="$(command -v bash)"
for stub in "$BIN"/*; do
  body="$(tail -n +2 "$stub")"
  printf '#!%s\nPATH="${PATH#%s:}"\n%s\n' "$BASH_PATH" "$(printf %q "$BIN")" "$body" >"$stub"
done

# --- A healthy host ----------------------------------------------------------

new_case() {
  current="$1"
  case_count=$((case_count + 1))
  CASE="$WORK/case-$case_count"
  STATE="$CASE/state"
  ROOT="$CASE/root"
  mkdir -p "$STATE/links" "$ROOT" "$CASE/tmp" "$CASE/keys"
  : >"$STATE/calls"

  echo 0 >"$STATE/uid"
  echo "$PUBLIC/24" >"$STATE/eth0-address"
  echo "$CONTAINERS " >"$STATE/docker-network-filone"
  # Docker's default bridge, a network the script does not route.
  echo "172.17.0.0/16 " >"$STATE/docker-network-bridge"
  printf 'Status: active\nLogging: on (low)\nDefault: deny (incoming), allow (outgoing), deny (routed)\n' \
    >"$STATE/ufw-status"
  printf 'aead:\n  AES_GCM_16[gcm]\nprf:\n  PRF_HMAC_SHA2_384[openssl]\nke:\n  ECP_384[openssl]\n  ECP_521[openssl]\n' \
    >"$STATE/algs"
  printf 'tunnel1\ntunnel2\n' >"$STATE/conns"
  printf '%s\n' charon-systemd strongswan-swanctl libstrongswan-standard-plugins nftables >"$STATE/packages"
  printf '%s\n' "$PSK1_VALUE" >"$CASE/keys/psk1"
  printf '%s\n' "$PSK2_VALUE" >"$CASE/keys/psk2"

  INPUTS=(
    VPN_SITE_PUBLIC_ADDRESS="$PUBLIC"
    VPN_BEHIND_NAT=false
    VPN_SITE_PRIVATE_ADDRESS="$SITE/32"
    VPN_TUNNEL1_OUTSIDE_ADDRESS="$TUNNEL1"
    VPN_TUNNEL1_INSIDE_LOCAL="$INSIDE1_LOCAL"
    VPN_TUNNEL1_INSIDE_REMOTE="$INSIDE1_REMOTE"
    VPN_TUNNEL2_OUTSIDE_ADDRESS="$TUNNEL2"
    VPN_TUNNEL2_INSIDE_LOCAL="$INSIDE2_LOCAL"
    VPN_TUNNEL2_INSIDE_REMOTE="$INSIDE2_REMOTE"
    VPN_PSK_SOURCE=files
    VPN_TUNNEL1_PSK_FILE="$CASE/keys/psk1"
    VPN_TUNNEL2_PSK_FILE="$CASE/keys/psk2"
  )
}
case_count=0

# Replace one input, or with no value drop it.
set_input() { # set_input <name> [value]
  local kept=() entry
  for entry in "${INPUTS[@]}"; do
    [ "${entry%%=*}" = "$1" ] || kept+=("$entry")
  done
  [ $# -lt 2 ] || kept+=("$1=$2")
  INPUTS=("${kept[@]}")
}

# Runs the script with only the inputs in INPUTS, plus any arguments. TMPDIR
# points at the case's own directory unless NO_TMPDIR is set, as it is under
# systemd.
run_vpn() {
  local tmpdir=(TMPDIR="$CASE/tmp")
  [ -z "${NO_TMPDIR:-}" ] || tmpdir=()
  set +e
  env -i HOME="$CASE" PATH="$BIN:$PATH" \
    STUB_STATE="$STATE" STUB_ROOT="$ROOT" ${tmpdir[@]+"${tmpdir[@]}"} \
    FILONE_DEPLOY_LOCK_FILE="$CASE/deploy.lock" VPN_LOCK_FILE="$CASE/vpn.lock" \
    REAL_CAT="$REAL_CAT" REAL_CMP="$REAL_CMP" REAL_RM="$REAL_RM" REAL_MKTEMP="$REAL_MKTEMP" REAL_MV="$REAL_MV" \
    "${INPUTS[@]}" bash "$SCRIPT" "$@" >"$CASE/stdout" 2>"$CASE/stderr"
  status=$?
  set -e
  cat "$CASE/stdout" "$CASE/stderr" >>"$CASE/all-output"
}

# --- Assertions --------------------------------------------------------------

called() { grep -qE "$1" "$STATE/calls"; }
not_called() { ! called "$1"; }
failed() { [ "$status" -ne 0 ]; }
succeeded() {
  [ "$status" -eq 0 ] || { sed 's/^/       /' "$CASE/stderr"; return 1; }
}
said() { grep -qF -- "$1" "$CASE/stderr"; }
printed() { grep -qF -- "$1" "$CASE/stdout"; }
not_printed() { ! printed "$1"; }
in_file() { grep -qF -- "$2" "$ROOT$1"; }
not_in_file() { ! in_file "$@"; }
never_output() { ! grep -qF -- "$1" "$CASE/all-output"; }
# Every UFW rule added names one of the two tunnel addresses.
ufw_rules_only_for_tunnels() {
  ! grep '^ufw-change' "$STATE/calls" | grep -vqE "from ($TUNNEL1|$TUNNEL2) "
}
# No file under the moved paths. Directories may exist: the locks' directory
# is created before the checks run.
root_empty() { [ -z "$(find "$ROOT" -type f)" ]; }
tmp_empty() { [ -z "$(ls -A "$CASE/tmp")" ]; }
root_files() { (cd "$ROOT" && find . -type f -exec cksum {} + | sort); }
route_is() { grep -qx "$VPC dev filone-tun$1 scope link src $SITE" "$STATE/routes"; }
fallback_present() { grep -qx "unreachable $VPC metric 4294967295" "$STATE/routes"; }
# One chain of the rendered nftables table.
nft_chain() { awk -v name="$1" '$1 == "chain" && $2 == name { on = 1 } on { print } on && $1 == "}" { exit }' "$ROOT/run/fil-one/vpn-nftables.conf"; }
chain_has() { nft_chain "$1" | grep -qxF -- "    $2"; }
TUNNELS='{ "filone-tun1", "filone-tun2" }'

# Anything that would change the host.
CHANGES='^(.*apt-get install|install -m|ip (link (add|set|del)|addr (add|flush)|route replace)|nft -f|sysctl -q|ufw-change|systemctl (restart|start|stop|enable|disable|daemon-reload)|rm .*/etc/)'
changed_nothing() { not_called "$CHANGES" && root_empty; }

# Neither key, nor its base64, in anything printed or in any command's argv.
key_never_shown() {
  local key
  for key in "$PSK1_VALUE" "$PSK2_VALUE" "$(printf '%s' "$PSK1_VALUE" | base64)" \
    "$(printf '%s' "$PSK2_VALUE" | base64)"; do
    ! grep -qF -- "$key" "$CASE/all-output" "$STATE/calls" || return 1
  done
}

expect_input_failure() { # expect_input_failure <check> <text in the message>
  run_vpn
  check "exits non-zero" failed
  check "names the check '$1'" said "check '$1' failed"
  check "says '$2'" said "$2"
  check "changes nothing" changed_nothing
  check "never shows a key" key_never_shown
}

SWAN=/etc/swanctl/conf.d/filone-vpn.conf
SECRETS=/etc/swanctl/conf.d/filone-vpn-secrets.conf
NFT=/run/fil-one/vpn-nftables.conf

# Ends a test file: exits non-zero if any check failed.
finish() {
  echo
  if [ "$failures" -ne 0 ]; then
    echo "$failures check(s) failed"
    exit 1
  fi
  echo "all checks passed"
}
