#!/usr/bin/env bash
# Tests for scripts/ci/check-bind-mounts.sh, run from any machine:
#
#   scripts/ci/tests/check-bind-mounts.test.sh
#
# Each case feeds the check one service's bind mount, as `docker compose config
# --format json` renders it, and reads its exit status and what it says.
#
# Plain bash and jq, written for the bash 3.2 macOS ships as well as for a
# current one.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
CHECK="$HERE/../check-bind-mounts.sh"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/check-bind-mounts-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

failures=0

# run_check <source> <create_host_path: true|false|unset>
run_check() {
  local bind='{}'
  [ "$2" = unset ] || bind="{\"create_host_path\": $2}"
  status=0
  jq -n --arg source "$1" --argjson bind "$bind" \
    '{services: {openbao: {volumes: [{type: "bind", source: $source, target: "/data", bind: $bind}]}}}' |
    "$CHECK" 2>"$WORK/stderr" || status=$?
}

cases=(
  "a resolved control-volume source with create_host_path false|/mnt/data/fil-one/control/openbao|false|0|"
  "a resolved control-volume source Docker may create|/mnt/data/fil-one/control/openbao|unset|1|needs the long syntax"
  "a source under /var/lib/fil-one Docker may create|/var/lib/fil-one/postgresql|true|1|needs the long syntax"
  "a source outside the data paths|/run/fil-one/bao|unset|0|"
  "a source that still holds a variable|\${FILONE_CONTROL_DIR}/openbao|false|1|holds a variable"
  "a source that holds a bare variable|\$FILONE_CONTROL_DIR/openbao|unset|1|holds a variable"
)
for entry in "${cases[@]}"; do
  IFS='|' read -r description source create_host_path expected message <<<"$entry"
  run_check "$source" "$create_host_path"
  if [ "$status" -eq "$expected" ] && { [ -z "$message" ] || grep -qF -- "$message" "$WORK/stderr"; }; then
    printf '  ok   %s\n' "$description exits $expected${message:+, saying: $message}"
  else
    printf '  FAIL %s\n' "$description: exit $status, said: $(cat "$WORK/stderr")"
    failures=$((failures + 1))
  fi
done

[ "$failures" -eq 0 ] || { echo "$failures failed" >&2; exit 1; }
echo "all passed"
