#!/usr/bin/env bash
# Tests for scripts/host/install-appliancectl.sh, run from any machine:
#
#   scripts/host/tests/install-appliancectl.test.sh
#
# The script and lib.sh run from a copy in a temporary directory, with
# /etc/fil-one, /run/fil-one, /mnt/fil-one and /usr/local moved under it. A stub
# docker is the registry, the local images and cosign: the main tag was built
# from the commit in $STUB_STATE/main, and does not answer without that file. A
# pull copies it to $STUB_STATE/pulled. The binary in it is the text
# "binary of <commit>". $STUB_STATE/signer has the identity, repository and ref
# that signed it, one to a line; without that file it is not signed. Every
# docker call is appended to $STUB_STATE/calls.
# Nothing outside the temporary directory changes.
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
WORK="$(mktemp -d "${TMPDIR:-/tmp}/install-appliancectl-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

# A digest for the image built from a commit.
digest_of() { printf '%-64s' "$1" | tr -c 0-9a-f f; }
export -f digest_of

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
    sed 's/^/       | /' "$ROOT/output"
  fi
}

# --- Stubs -------------------------------------------------------------------

BIN="$WORK/bin"
mkdir -p "$BIN"
cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
image=ghcr.io/fil-forge/infra-nodes/appliancectl
commit="$(cat "$STUB_STATE/pulled" 2>/dev/null)"
digest="$(digest_of "$commit")"
# As cosign does: each claim a flag names has to match, and no other is checked.
cosign_verify() {
  local signer issuer="" identity=""
  mapfile -t signer <"$STUB_STATE/signer" || return 1
  while [ "$#" -gt 1 ]; do
    case "$1" in
      --timeout) ;;
      --certificate-oidc-issuer) issuer="$2" ;;
      --certificate-identity) identity="$2" ;;
      --certificate-github-workflow-repository) [ "$2" = "${signer[1]}" ] || return 1 ;;
      --certificate-github-workflow-ref) [ "$2" = "${signer[2]}" ] || return 1 ;;
      *) echo "unexpected cosign flag: $1" >&2; return 1 ;;
    esac
    shift 2
  done
  [ "$issuer" = https://token.actions.githubusercontent.com ] && [ "$identity" = "${signer[0]}" ] &&
    [ "$1" = "$image@sha256:$digest" ]
}
if [ "$1" = run ]; then
  while [ "$1" != verify ]; do
    [[ "$1" != *cosign* ]] || [[ "$1" =~ @sha256:[0-9a-f]{64}$ ]] || { echo "cosign is not pinned: $1" >&2; exit 1; }
    shift
  done
  shift
  cosign_verify "$@" || { echo "Error: no matching signatures" >&2; exit 1; }
  exit 0
fi
case "$*" in
  "pull $image:main")
    cp "$STUB_STATE/main" "$STUB_STATE/pulled" || exit 1
    printf 'main: Pulling from x\nDigest: sha256:%s\nStatus: ok\n' "$(digest_of "$(cat "$STUB_STATE/main")")" ;;
  "image inspect -f {{.Id}} $image:main") [ -n "$commit" ] && echo "id-$commit" ;;
  "image inspect -f {{index .Config.Labels \"org.opencontainers.image.revision\"}} $image@sha256:$digest") echo "$commit" ;;
  "create $image@sha256:$digest /appliancectl") echo container ;;
  "cp container:/appliancectl "*)
    [ ! -e "$STUB_STATE/copy-fails" ] || { echo partial >"$3"; exit 1; }
    echo "binary of $commit" >"$3" ;;
  "rm container" | "image rm id-"*) ;;
  *) echo "unexpected: docker $*" >&2; exit 1 ;;
esac
STUB
# The deadline is not what these cases test, and macOS has no timeout.
cat >"$BIN/timeout" <<'STUB'
#!/usr/bin/env bash
[ "$1 $2" = "-k 5" ] || { echo "timeout without -k: $*" >&2; exit 1; }
shift 3
exec "$@"
STUB
printf '#!/usr/bin/env bash\necho 0\n' >"$BIN/id"
printf '#!/usr/bin/env bash\nexit 0\n' >"$BIN/flock"
# is_mounted compares a directory's device with the root's.
cat >"$BIN/stat" <<'STUB'
#!/usr/bin/env bash
[ "${*: -1}" = / ] && echo 1 || echo 2
STUB
# The real install, without the root ownership a test run cannot set.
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
chmod +x "$BIN"/*

# --- One machine ---------------------------------------------------------------

ROOT="$WORK/root"
CHECKOUT="$ROOT/opt/fil-one"
VERSIONS="$ROOT/usr/local/lib/fil-one/appliancectl"
export STUB_STATE="$WORK/state"
mkdir -p "$ROOT/etc/fil-one" "$ROOT/run/fil-one" "$ROOT/mnt/fil-one/control" "$ROOT/usr/local/bin" \
  "$CHECKOUT/nodes/testnode" "$ROOT/src" "$STUB_STATE"
printf 'FILONE_NODE=testnode\nFILONE_CHECKOUT=%s\n' "$CHECKOUT" >"$ROOT/etc/fil-one/node.conf"
printf 'FILONE_NODE=testnode\nSTAGE=test\nREGION_LABEL=test-1\n' >"$CHECKOUT/nodes/testnode/node.env"

cp -R "$SCRIPTS/install-appliancectl.sh" "$SCRIPTS/cosign.env" "$SCRIPTS/lib.sh" "$SCRIPTS/lib" "$ROOT/src/"
for file in "$ROOT/src"/*.sh "$ROOT/src/lib"/*.sh; do
  sed -e "s#/etc/fil-one#$ROOT/etc/fil-one#g" -e "s#/run/fil-one#$ROOT/run/fil-one#g" \
    -e "s#/mnt/fil-one#$ROOT/mnt/fil-one#g" -e "s#/usr/local/#$ROOT/usr/local/#g" "$file" >"$file.new"
  mv "$file.new" "$file"
done

publish() { echo "$1" >"$STUB_STATE/main"; } # publish <commit>
WORKFLOW=https://github.com/fil-forge/infra-nodes/.github/workflows/publish-appliancectl.yml
sign() { # sign <identity> <repository> <ref>
  printf '%s\n' "$@" >"$STUB_STATE/signer"
}
sign_on_main() { sign "$WORKFLOW@refs/heads/main" fil-forge/infra-nodes refs/heads/main; }
sign_on_main

run() {
  status=0
  : >"$STUB_STATE/calls"
  PATH="$BIN:$PATH" bash "$ROOT/src/install-appliancectl.sh" >"$ROOT/output" 2>&1 || status=$?
}

succeeded() { [ "$status" -eq 0 ]; }
failed() { [ "$status" -ne 0 ]; }
said() { grep -qF -- "$1" "$ROOT/output"; }
called() { grep -qx -- "$1" "$STUB_STATE/calls"; }
not_called() { ! grep -q -- "^$1" "$STUB_STATE/calls"; }
runs() { [ "$(cat "$ROOT/usr/local/bin/appliancectl" 2>/dev/null)" = "binary of $1" ]; }
PROM="$ROOT/mnt/fil-one/control/state/metrics/appliancectl.prom"
reports() { grep -qx "filone_appliancectl_info{commit=\"$1\"} 1" "$PROM"; }
refused() { grep -qx "filone_appliancectl_refused $1" "$PROM"; } # refused <1 or 0>
last_check() { awk '$1 == "filone_appliancectl_last_check_timestamp" { print $2 }' "$PROM"; }
# Move the reported time back, so that a check that succeeds shows.
age_last_check() {
  sed 's/^\(filone_appliancectl_last_check_timestamp\) .*/\1 1000/' "$PROM" >"$PROM.new"
  mv "$PROM.new" "$PROM"
}
versions() { # versions <commit...>: exactly these are kept, and nothing half-written
  local commit digests=()
  for commit in "$@"; do digests+=("$(digest_of "$commit")"); done
  [ "$(find "$VERSIONS" -mindepth 1 -maxdepth 1 -exec basename {} \; | sort)" = "$(printf '%s\n' "${digests[@]}" | sort)" ]
}

echo "install-appliancectl.sh"

one=1111111111111111111111111111111111111111
two=2222222222222222222222222222222222222222
three=3333333333333333333333333333333333333333

current="no binary yet and no registry"
run
check "fails" failed
check "says so" said "the installed appliancectl stays: none"
check "installs nothing" test ! -e "$ROOT/usr/local/bin/appliancectl"
check "reports none installed" reports none
check "reports no successful check" test "$(last_check)" = 0
check "reports nothing refused" refused 0

current="the first build"
publish "$one"
run
check "succeeds" succeeded
check "installs it" runs "$one"
check "makes it executable" test -x "$ROOT/usr/local/bin/appliancectl"
check "removes the container" called "docker rm container"
check "reports its commit" reports "$one"
check "reports the check" test "$(last_check)" -gt 1000

current="the next pass"
age_last_check
run
check "succeeds" succeeded
check "installs nothing" not_called "docker create"
check "keeps the image" not_called "docker image rm"
check "reports the check" test "$(last_check)" -gt 1000

current="the registry does not answer"
age_last_check
rm "$STUB_STATE/main"
run
check "fails" failed
check "keeps the installed build" runs "$one"
check "reports its commit" reports "$one"
check "keeps the time of the last successful check" test "$(last_check)" = 1000

current="an image that names no commit"
publish ../../bin
run
check "fails" failed
check "keeps the installed build" runs "$one"
check "keeps the time of the last successful check" test "$(last_check)" = 1000

# Every image below carries the main tag.
publish "$two"
refuses() {
  run
  check "fails" failed
  check "says so" said "ERROR: refused ghcr.io/fil-forge/infra-nodes/appliancectl@sha256:$(digest_of "$two")"
  check "takes nothing out of it" not_called "docker create"
  check "keeps the installed build" runs "$one"
  check "reports the installed commit" reports "$one"
  check "reports it refused" refused 1
  check "keeps the time of the last successful check" test "$(last_check)" = 1000
}

current="an image that is not signed, or a signing service that does not answer"
rm "$STUB_STATE/signer"
refuses

current="the registry stops answering after a refusal"
rm "$STUB_STATE/main"
run
check "still reports it refused" refused 1
publish "$two"

current="an image the workflow signed on another branch"
sign "$WORKFLOW@refs/heads/feature" fil-forge/infra-nodes refs/heads/feature
refuses

current="an image another workflow on main signed"
sign "${WORKFLOW%/*}/other.yml@refs/heads/main" fil-forge/infra-nodes refs/heads/main
refuses

current="an image a fork's workflow signed"
sign "${WORKFLOW/fil-forge/someone}@refs/heads/main" someone/infra-nodes refs/heads/main
refuses

current="the workflow on main called by another repository"
sign "$WORKFLOW@refs/heads/main" someone/other refs/heads/main
refuses

current="the workflow on main called from another branch"
sign "$WORKFLOW@refs/heads/main" fil-forge/infra-nodes refs/heads/feature
refuses

current="the tag back on the installed build after a refusal"
publish "$one"
run
check "succeeds" succeeded
check "reports nothing refused" refused 0
age_last_check

current="a copy that fails part-way"
sign_on_main
publish "$two"
touch "$STUB_STATE/copy-fails"
run
rm "$STUB_STATE/copy-fails"
check "fails" failed
check "keeps the installed build" runs "$one"
check "leaves nothing half-written" versions "$one"
check "removes the container" called "docker rm container"
check "keeps the time of the last successful check" test "$(last_check)" = 1000

current="a new build"
echo "$one" >"$STUB_STATE/pulled"
run
check "succeeds" succeeded
check "installs it" runs "$two"
check "keeps the build it replaced" versions "$one" "$two"
check "removes the old image" called "docker image rm id-$one"
check "reports nothing refused" refused 0

current="the pass after an update"
run
check "still keeps the build it replaced" versions "$one" "$two"

current="a third build"
publish "$three"
run
check "installs it" runs "$three"
check "deletes the oldest" versions "$two" "$three"

echo
if [ "$failures" -gt 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
