#!/usr/bin/env bash
# Tests for the lib.sh helpers that reload the platform Alloy's config without
# a restart, run from any machine:
#
#   scripts/host/tests/alloy-reload.test.sh
#
# Covers alloy_only_config_changed, which tells a config-only change from one
# that needs the recreate, reload_alloy's reading of Alloy's answer, and
# compose_config_hash on Alloy's bind-mounted config directory.
#
# Each case sources lib.sh in a subshell with a stub docker first on PATH and
# compose_platform replaced by a function that answers from files. The docker
# stub appends every call to a log, answers `docker exec ... cat` with the
# config file the container sees and `docker exec ... timeout` with Alloy's
# answer to the reload. Nothing outside the temporary directory changes.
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
LIB="$(cd "$HERE/.." && pwd)/lib.sh"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/alloy-reload-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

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
refute() { # refute <description> <command...>
  local description="$1"
  shift
  if "$@"; then flunk "$description"; else pass "$description"; fi
}

# shellcheck source=../lib.sh
. "$LIB"

# --- Fixture ---------------------------------------------------------------

# The stubs below replace lib.sh's own definitions, so they come after it.

# A fresh node directory, state directory and stub docker for one case.
# Sets STUB_STATE, FILONE_NODE_DIR, FILONE_STATE_DIR and CONFIG.
new_case() {
  current="$1"
  failures=0
  local root="$WORK/$1"
  mkdir -p "$root/bin" "$root/stub" "$root/node/platform/config/alloy" "$root/state"
  STUB_STATE="$root/stub"
  FILONE_NODE_DIR="$root/node"
  FILONE_STATE_DIR="$root/state"
  CONFIG="$FILONE_NODE_DIR/$ALLOY_CONFIG_PATH"
  export STUB_STATE

  cat >"$root/bin/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
case "$1" in
  inspect) cat "$STUB_STATE/running-image" ;;
  image) cat "$STUB_STATE/desired-image" ;;
  exec)
    case "$3" in
      cat) cat "$STUB_STATE/container-config" ;;
      timeout)
        cat "$STUB_STATE/reload-response"
        exit "$(cat "$STUB_STATE/reload-status")"
        ;;
    esac
    ;;
esac
STUB
  chmod +x "$root/bin/docker"
  PATH="$root/bin:$PATH"

  printf 'any-image-id\n' >"$STUB_STATE/running-image"
  printf 'any-image-id\n' >"$STUB_STATE/desired-image"
  printf 'any-container\n' >"$STUB_STATE/container"
  printf 'any-container\n' >"$STUB_STATE/running-container"
  printf 'logging { level = "info" }\n' >"$CONFIG"
  cp "$CONFIG" "$STUB_STATE/container-config"
  printf 'HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\nconfig reloaded\n' >"$STUB_STATE/reload-response"
  printf '0\n' >"$STUB_STATE/reload-status"
  write_alloy_definition 'FILONE_NODE=any-node'
}

# The platform project's resolved definition: one alloy service with the given
# environment entry and its config directory bind-mounted from the node
# directory, as compose.yml has it.
write_alloy_definition() {
  cat >"$STUB_STATE/config.json" <<JSON
{"services": {"alloy": {
  "image": "grafana/alloy@sha256:any",
  "environment": ["$1"],
  "volumes": [{"type": "bind",
               "source": "$FILONE_NODE_DIR/platform/config/alloy",
               "target": "/etc/alloy"}]
}}}
JSON
}

# Replaces lib.sh's compose_platform, which needs a node's env files.
compose_platform() {
  echo "compose $*" >>"$STUB_STATE/calls"
  case "$1" in
    config) cat "$STUB_STATE/config.json" ;;
    # `ps -aq` lists a stopped container too; `ps -q` only a running one.
    ps) if [ "$2" = -aq ]; then cat "$STUB_STATE/container"; else cat "$STUB_STATE/running-container"; fi ;;
  esac
}

# Record the Alloy definition as the last deploy would have.
record_alloy_definition() {
  config_hash_record platform-alloy-definition \
    "$(compose_config_hash compose_platform alloy definition)"
}

# Edit the checkout's config, and let the container see the edit as it does
# through the directory mount.
edit_config() {
  printf 'logging { level = "debug" }\n' >"$CONFIG"
  cp "$CONFIG" "$STUB_STATE/container-config"
}

stopped_early() {
  failures=$((failures + 1))
  echo "  FAIL the case above stopped early; the ERROR line before it says why"
}

# --- alloy_only_config_changed -----------------------------------------------

(
  new_case "reloads when only the config file changed"
  record_alloy_definition
  edit_config
  check "reports a config-only change" alloy_only_config_changed
  [ "$failures" -eq 0 ]
) || stopped_early

(
  new_case "recreates when Alloy's environment changed"
  record_alloy_definition
  write_alloy_definition 'FILONE_NODE=other-node'
  refute "does not report a config-only change" alloy_only_config_changed
  [ "$failures" -eq 0 ]
) || stopped_early

(
  new_case "recreates when Alloy's image changed"
  record_alloy_definition
  printf 'other-image-id\n' >"$STUB_STATE/desired-image"
  refute "does not report a config-only change" alloy_only_config_changed
  [ "$failures" -eq 0 ]
) || stopped_early

(
  # The container exists but is stopped, so there is no Alloy to reload into.
  new_case "recreates when Alloy is stopped"
  record_alloy_definition
  edit_config
  : >"$STUB_STATE/running-container"
  refute "does not report a config-only change" alloy_only_config_changed
  [ "$failures" -eq 0 ]
) || stopped_early

(
  new_case "recreates when no Alloy definition was recorded"
  edit_config
  refute "does not report a config-only change" alloy_only_config_changed
  [ "$failures" -eq 0 ]
) || stopped_early

(
  # A container started from a single-file mount keeps the file it started
  # with, so a reload would load the old config.
  new_case "recreates when the container sees an older config"
  record_alloy_definition
  printf 'logging { level = "debug" }\n' >"$CONFIG"
  refute "does not report a config-only change" alloy_only_config_changed
  [ "$failures" -eq 0 ]
) || stopped_early

# --- reload_alloy --------------------------------------------------------------

(
  new_case "reload accepted"
  check "succeeds" reload_alloy
  check "posts to /-/reload inside the Alloy container" \
    grep -qF "docker exec any-container timeout 60 bash -c" "$STUB_STATE/calls"
  [ "$failures" -eq 0 ]
) || stopped_early

(
  new_case "reload refused"
  printf 'HTTP/1.1 400 Bad Request\r\n\r\nloading config: 1:1: unrecognized block name "bogus"\n' \
    >"$STUB_STATE/reload-response"
  refute "fails" reload_alloy 2>"$STUB_STATE/stderr"
  check "prints Alloy's error" grep -qF 'unrecognized block name "bogus"' "$STUB_STATE/stderr"
  [ "$failures" -eq 0 ]
) || stopped_early

(
  new_case "reload unanswered"
  printf 'bash: connect: Connection refused\n' >"$STUB_STATE/reload-response"
  printf '1\n' >"$STUB_STATE/reload-status"
  refute "fails" reload_alloy 2>"$STUB_STATE/stderr"
  check "prints why" grep -qF "Connection refused" "$STUB_STATE/stderr"
  [ "$failures" -eq 0 ]
) || stopped_early

(
  new_case "reload of a stopped Alloy"
  : >"$STUB_STATE/running-container"
  refute "fails" reload_alloy 2>/dev/null
  [ "$failures" -eq 0 ]
) || stopped_early

# --- compose_config_hash on a mounted directory ------------------------------

(
  new_case "a file edited in a mounted directory changes the hash"
  before="$(compose_config_hash compose_platform alloy)"
  edit_config
  refute "changes the full hash" [ "$(compose_config_hash compose_platform alloy)" = "$before" ]
  [ "$failures" -eq 0 ]
) || stopped_early

(
  new_case "a file edited in a mounted directory keeps the definition hash"
  before="$(compose_config_hash compose_platform alloy definition)"
  edit_config
  check "keeps the definition hash" [ "$(compose_config_hash compose_platform alloy definition)" = "$before" ]
  [ "$failures" -eq 0 ]
) || stopped_early

echo
if [ "$failures" -gt 0 ]; then
  echo "$failures failure(s)"
  exit 1
fi
echo "all passed"
