#!/usr/bin/env bash
# Tests for the Postgres WAL archive, scripts/host/lib/walg.sh, and the
# archive_command wrapper of each node that pins WAL-G, run from any machine:
#
#   scripts/host/tests/walg.test.sh
#
# Covers a node that takes backups but pins no WAL-G, for which nothing runs
# at all; a node that pins it with archiving off in versions.env,
# which renders nothing, disables the base backup timer and forgets the
# archive's base backup; staging's versions.env, which turns it on; the
# config WAL-G gets, its archive under the cluster's system identifier, the
# stale configs it removes and the WAL-G version it hands archive_command; the
# optional encryption key, which starts an archive of its own, refuses
# anything but a public key block and never falls back to plaintext when
# OpenBao cannot be read; the archiver's metrics, the off switch's and a
# standby's, and a report that cannot be written, which does not end a
# reconcile pass; when a first base backup is started; the container the base
# backup runs in; backup-postgres.sh, which counts a base backup only when the
# off switch stayed clear while it ran; and the wrapper, which discards while
# the off switch is set and otherwise runs the pinned WAL-G with the cluster's
# own config, one upload at a time.
#
# lib.sh is sourced into this shell, and each case runs in a subshell against
# a directory of its own. backup-postgres.sh runs from a copy beside a lib.sh
# that sources the real one and loads the case's settings in place of
# filone_init. Stub docker, systemctl, chown, flock and install come first on
# PATH: docker answers pg_controldata, psql and `bao kv get` from files in the
# case's directory, and every docker, systemctl, chown and flock call is
# appended to its calls file. Nothing outside the temporary directory changes,
# even on a host with FilOne installed, and nothing needs root.
#
# Plain bash 4.4 or later, plus python3, which walg.sh needs itself.

# SC2034: the variables setup and the cases assign are lib.sh's, read by the
# functions each case calls.
# shellcheck disable=SC2034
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
NODES="$(cd "$HERE/../../../nodes" && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/walg-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

REAL_INSTALL="$(command -v install)"
# util-linux's flock, for the cases that take the real lock; macOS has none.
REAL_FLOCK="$(command -v flock || true)"
export REAL_INSTALL REAL_FLOCK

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
not() { ! "$@"; }

# --- Stubs -------------------------------------------------------------------

BIN="$WORK/bin"
mkdir -p "$BIN"

cat >"$BIN/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$STUB_STATE/calls"
# A Docker daemon that has stopped answering, for one kind of call.
[ ! -e "$STUB_STATE/docker-$1-hangs" ] || exec sleep 30
case "$1" in
  ps) cat "$STUB_STATE/container" 2>/dev/null || true ;;
  inspect) echo sha256:postgres-image ;;
  rm) ;;
  run)
    # Whether the client holds backup-postgres.sh's lock, which it must not.
    if (: >&7) 2>/dev/null; then echo "docker run holding fd 7" >>"$STUB_STATE/calls"; fi
    # What happens on the host while the base backup uploads.
    [ ! -e "$STUB_STATE/during-run" ] || bash "$STUB_STATE/during-run"
    exit "$(cat "$STUB_STATE/run-status" 2>/dev/null || echo 0)" ;;
  exec)
    # A Postgres that has stopped answering psql, while pg_controldata reads.
    case "$*" in *psql*) [ ! -e "$STUB_STATE/docker-psql-hangs" ] || exec sleep 30 ;; esac
    case "$*" in
      *pg_controldata*)
        [ -e "$STUB_STATE/sysid" ] || exit 1
        echo "pg_control version number:            1800"
        echo "Database system identifier:           $(cat "$STUB_STATE/sysid")" ;;
      *"printenv PGDATA"*) echo /var/lib/postgresql/18/docker ;;
      *pg_stat_archiver*) cat "$STUB_STATE/psql-archiver" 2>/dev/null || exit 2 ;;
      *psql*) cat "$STUB_STATE/psql-state" 2>/dev/null || exit 2 ;;
      *"kv get"*-format=json*)
        [ ! -e "$STUB_STATE/bao-down" ] || exit 2
        python3 - "$STUB_STATE/bao" <<'PY'
import json, os, sys

d = sys.argv[1]
print(json.dumps({"data": {"data": {f: open(os.path.join(d, f)).read() for f in os.listdir(d)}}}))
PY
        ;;
      *"kv get"*)
        [ ! -e "$STUB_STATE/bao-down" ] || exit 2
        field=""
        for arg in "$@"; do case "$arg" in -field=*) field="${arg#-field=}" ;; esac; done
        [ -e "$STUB_STATE/bao/$field" ] || exit 2
        cat "$STUB_STATE/bao/$field" ;;
      *) exit 2 ;;
    esac ;;
  *) exit 2 ;;
esac
STUB

cat >"$BIN/systemctl" <<'STUB'
#!/usr/bin/env bash
echo "systemctl $*" >>"$STUB_STATE/calls"
case "$1" in
  is-enabled) [ -e "$STUB_STATE/timer-enabled" ] ;;
  enable) touch "$STUB_STATE/timer-enabled" ;;
  disable) rm -f "$STUB_STATE/timer-enabled" ;;
  show) cat "$STUB_STATE/service-state" 2>/dev/null || echo inactive ;;
esac
STUB

cat >"$BIN/chown" <<'STUB'
#!/usr/bin/env bash
echo "chown $*" >>"$STUB_STATE/calls"
STUB

# Takes the lock unless the case says another run holds it, or runs the real
# flock when the case asks for it.
cat >"$BIN/flock" <<'STUB'
#!/usr/bin/env bash
echo "flock $*" >>"$STUB_STATE/calls"
[ ! -e "$STUB_STATE/real-flock" ] || exec "$REAL_FLOCK" "$@"
[ ! -e "$STUB_STATE/lock-held" ]
STUB

# install as the real one, without the owner and group only root may set.
cat >"$BIN/install" <<'STUB'
#!/usr/bin/env bash
args=()
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o | -g) shift 2 ;;
    *) args+=("$1"); shift ;;
  esac
done
exec "$REAL_INSTALL" "${args[@]}"
STUB
chmod +x "$BIN"/*
export PATH="$BIN:$PATH"

# What these cases replace in lib.sh, for this shell and for the copy of
# backup-postgres.sh alike.
cat >"$WORK/overrides.sh" <<'STUB'
# Every unit already on the box, as far as these cases go.
sync_systemd_units() { echo "sync units" >>"$STUB_STATE/calls"; }

# lib.sh's write_secret_file makes its file 0400 before writing to it, which
# only root can then do, and CI runs these tests as an ordinary user. The same
# contract: the content, mode 0400, and status 1 when nothing changed.
write_secret_file() {
  if [ -f "$1" ] && printf '%s' "$2" | cmp -s - "$1"; then
    return 1
  fi
  rm -f "$1"
  printf '%s' "$2" >"$1"
  chmod 0400 "$1"
}
STUB

# shellcheck source=../lib.sh
. "$SCRIPTS/lib.sh"
# shellcheck source=/dev/null
. "$WORK/overrides.sh"

# backup-postgres.sh, beside a lib.sh that loads the settings the case wrote
# (write_settings) in place of filone_init.
HOST="$WORK/host"
mkdir -p "$HOST"
cp "$SCRIPTS/backup-postgres.sh" "$HOST/"
cat >"$HOST/lib.sh" <<STUB
. "$SCRIPTS/lib.sh"
. "$WORK/overrides.sh"
filone_init() { . "\$STUB_STATE/settings"; }
STUB

SYSID=7300000000000000001
PUBLIC_KEY="-----BEGIN PGP PUBLIC KEY BLOCK-----

mQENBGNotARealKeyJustTheArmourTheChecksRead
=AbCd
-----END PGP PUBLIC KEY BLOCK-----"
# The private block's armour is built from parts, so that no secret scanner
# takes the fixture for a key.
private=PRIVATE
PRIVATE_KEY="-----BEGIN PGP $private KEY BLOCK-----

lQNotARealKeyJustTheArmourTheChecksRead
-----END PGP $private KEY BLOCK-----"

# --- Cases -------------------------------------------------------------------

case_count=0
# setup <description> <WALG_VERSION or ""> <POSTGRES_ARCHIVE_MODE or "">: a
# node that takes backups, with Postgres running cluster $SYSID as a primary
# with archiving on, an installed WAL-G of the pin, and a backup target in
# OpenBao.
setup() {
  current="$1"
  case_count=$((case_count + 1))
  STUB_STATE="$WORK/case$case_count"
  export STUB_STATE
  mkdir -p "$STUB_STATE/node/platform" "$STUB_STATE/state/metrics" "$STUB_STATE/secrets" \
    "$STUB_STATE/bao" "$STUB_STATE/lib"
  : >"$STUB_STATE/calls"
  echo "# pinned images" >"$STUB_STATE/node/platform/versions.env"
  [ -z "$3" ] || echo "POSTGRES_ARCHIVE_MODE=$3" >>"$STUB_STATE/node/platform/versions.env"
  echo cid-postgres >"$STUB_STATE/container"
  echo "$SYSID" >"$STUB_STATE/sysid"
  echo "on f" >"$STUB_STATE/psql-state"
  printf '%s' backups-bucket >"$STUB_STATE/bao/bucket"
  printf '%s' us-east-2/ >"$STUB_STATE/bao/key_prefix"
  printf '%s' us-east-2 >"$STUB_STATE/bao/aws_region"
  printf '%s' AKIDEXAMPLE >"$STUB_STATE/bao/access_key_id"
  printf '%s' EXAMPLESECRET/NOTAKEY+0= >"$STUB_STATE/bao/secret_access_key"
  echo test-token >"$STUB_STATE/token"
  if [ -n "$2" ]; then
    mkdir -p "$STUB_STATE/lib/$2"
    printf '#!/bin/sh\n' >"$STUB_STATE/lib/$2/wal-g"
    chmod +x "$STUB_STATE/lib/$2/wal-g"
  fi

  FILONE_TAKES_BACKUPS=true
  WALG_VERSION="$2"
  REGION_LABEL=us-east-2
  FILONE_NODE_DIR="$STUB_STATE/node"
  FILONE_STATE_DIR="$STUB_STATE/state"
  FILONE_METRICS_DIR="$STUB_STATE/state/metrics"
  FILONE_SECRETS_DIR="$STUB_STATE/secrets"
  FILONE_BAO_TOKEN_FILE="$STUB_STATE/token"
  FILONE_WALG_DIR="$STUB_STATE/walg"
  FILONE_HOST_CA_BUNDLE="$STUB_STATE/host-ca.crt"
  printf -- "-----BEGIN CERTIFICATE-----\ntest\n-----END CERTIFICATE-----\n" >"$FILONE_HOST_CA_BUNDLE"
  FILONE_WALG_DISCARD="$FILONE_WALG_DIR/discard-wal"
  FILONE_WALG_LIB="$STUB_STATE/lib"
  FILONE_POSTGRES_BACKUP_LOCK="$STUB_STATE/run/postgres-backup.lock"
}
# write_settings: the case's settings, as the copy of backup-postgres.sh loads
# them. After any change a case makes to them.
write_settings() {
  local name
  for name in FILONE_TAKES_BACKUPS WALG_VERSION REGION_LABEL FILONE_NODE_DIR FILONE_STATE_DIR \
    FILONE_METRICS_DIR FILONE_SECRETS_DIR FILONE_BAO_TOKEN_FILE FILONE_WALG_DIR \
    FILONE_WALG_DISCARD FILONE_WALG_LIB FILONE_POSTGRES_BACKUP_LOCK FILONE_HOST_CA_BUNDLE; do
    printf '%s=%q\n' "$name" "${!name}"
  done >"$STUB_STATE/settings"
  echo "FILONE_NODE=test/node" >>"$STUB_STATE/settings"
}
# backup: run the copy of backup-postgres.sh as the timer would.
backup() {
  write_settings
  status=0
  bash "$HOST/backup-postgres.sh" >"$STUB_STATE/output" 2>&1 || status=$?
}
# A reconcile pass, run from inside the stub WAL-G while the backup uploads:
# the off switch is set, a pass finds it, and it is cleared again.
pass_sees_switch_during_run() {
  cat >"$STUB_STATE/during-run" <<RUN
touch "$FILONE_WALG_DISCARD"
bash -c '. "\$1"; filone_init; stamp_postgres_archive' _ "$HOST/lib.sh"
rm -f "$FILONE_WALG_DISCARD"
RUN
}
# run <function> <args...>: in a subshell, as the scripts call it, keeping its
# status. The subshell sits on the left of ||, where bash ignores set -e, so a
# command that fails does not end it there; in_a_pass is for that.
run() {
  status=0
  ("$@") >"$STUB_STATE/output" 2>&1 || status=$?
}
# in_a_pass <commands>: in a shell of its own under set -euo pipefail, as
# reconcile.sh runs, which then says it went on.
in_a_pass() {
  write_settings
  status=0
  bash -c 'set -euo pipefail; . "$1"; filone_init; eval "$2"; echo "the pass went on"' \
    _ "$HOST/lib.sh" "$1" >"$STUB_STATE/output" 2>&1 || status=$?
}
called() { grep -qE "$1" "$STUB_STATE/calls"; }
not_called() { ! called "$1"; }
said() { grep -qF -- "$1" "$STUB_STATE/output"; }
config() { cat "$FILONE_WALG_DIR/$SYSID.json"; }
config_field() {
  python3 -c 'import json, sys; print(json.load(open(sys.argv[1])).get(sys.argv[2], ""))' \
    "$FILONE_WALG_DIR/$SYSID.json" "$1"
}
metric() { grep -q "^$1\$" "$FILONE_METRICS_DIR/postgres-archive.prom"; }
stamped() { grep -q '^postgres_basebackup_last_success_timestamp [0-9]' "$FILONE_METRICS_DIR/postgres-backup.prom"; }
recorded() { test "$(cat "$(postgres_backup_record)" 2>/dev/null)" = "$1"; }
no_metric() { ! grep -q "^$1 " "$FILONE_METRICS_DIR/postgres-archive.prom"; }

setup "a node that takes backups and pins no WAL-G" "" ""
touch "$FILONE_METRICS_DIR/postgres-archive.prom"
run refresh_walg_config
run stamp_postgres_archive
run sync_postgres_backups
run request_postgres_backup
check "is not set up to archive" not node_has_walg
check "asks Docker nothing" not_called "^docker "
check "asks systemd nothing" not_called "^systemctl "
check "renders nothing" test ! -e "$FILONE_WALG_DIR"
check "leaves the metrics directory as it was" test -e "$FILONE_METRICS_DIR/postgres-archive.prom"

setup "a machine without Postgres, an archive report left from before" v3.0.10 on
touch "$FILONE_METRICS_DIR/postgres-archive.prom"
FILONE_POSTGRES=false run stamp_postgres_archive
check "removes the archive report" test ! -e "$FILONE_METRICS_DIR/postgres-archive.prom"
check "asks Docker nothing" not_called "^docker "

setup "WAL-G pinned, archiving off in versions.env" v3.0.10 off
touch "$STUB_STATE/timer-enabled" "$FILONE_METRICS_DIR/postgres-archive.prom"
run refresh_walg_config
check "renders no config" test ! -e "$FILONE_WALG_DIR"
mkdir -p "$FILONE_WALG_DIR"
echo "$SYSID" >"$(postgres_backup_record)"
run stamp_postgres_archive
check "removes an earlier archive report" test ! -e "$FILONE_METRICS_DIR/postgres-archive.prom"
check "forgets the archive's base backup, so turning it on again starts one" \
  test ! -e "$(postgres_backup_record)"
# A deploy that turns archiving off and on again between two passes leaves no
# pass to see the gap, so the deploy forgets the base backup itself.
echo "$SYSID" >"$(postgres_backup_record)"
claim_postgres_backup
run sync_postgres_backups
check "disables the base backup timer" called "^systemctl disable --now filone-postgres-backup.timer"
check "forgets the archive's base backup and a running one's claim" \
  test ! -e "$(postgres_backup_record)" -a ! -e "$(postgres_backup_claim)"
echo "$SYSID" >"$(postgres_backup_record)"
run sync_postgres_backups
check "forgets it with the timer already disabled" test ! -e "$(postgres_backup_record)"
check "starts no base backup" not_called "^systemctl start"
check "asks Postgres nothing" not_called "^docker "

setup "prod's versions.env" v3.0.10 ""
FILONE_NODE_DIR="$NODES/prod/us-east-2"
check "turns archiving on" test "$(postgres_archive_mode_wanted)" = on
check "and archive_timeout 60 with it" grep -qx 'POSTGRES_ARCHIVE_TIMEOUT=60' \
  "$NODES/prod/us-east-2/platform/versions.env"
check "prod's node.env pins WAL-G with its checksum" \
  grep -qE '^WALG_SHA256=[0-9a-f]{64}$' "$NODES/prod/us-east-2/node.env"

# Both nodes archive (docs/decisions/2026-12-postgres-wal-archive.md).
setup "staging's versions.env" v3.0.10 ""
FILONE_NODE_DIR="$NODES/staging/eu-central-3"
check "turns archiving on" test "$(postgres_archive_mode_wanted)" = on
check "and archive_timeout 60 with it" grep -qx 'POSTGRES_ARCHIVE_TIMEOUT=60' \
  "$NODES/staging/eu-central-3/platform/versions.env"
check "staging's node.env pins WAL-G with its checksum" \
  grep -qE '^WALG_SHA256=[0-9a-f]{64}$' "$NODES/staging/eu-central-3/node.env"

setup "rendering the config" v3.0.10 on
echo '{}' >"$STUB_STATE/stale.json"
mkdir -p "$FILONE_WALG_DIR"
mv "$STUB_STATE/stale.json" "$FILONE_WALG_DIR/1234.json"
run write_walg_config
check "succeeds" test "$status" -eq 0
check "archives under the cluster's system identifier" \
  test "$(config_field WALG_S3_PREFIX)" = "s3://backups-bucket/us-east-2/postgres/$SYSID"
check "sends a checksum with every upload" test "$(config_field AWS_REQUEST_CHECKSUM_CALCULATION)" = WHEN_SUPPORTED
check "never asks for the bucket's versioning" test "$(config_field S3_ENABLE_VERSIONING)" = disabled
check "verifies the bucket against the host's CA bundle" \
  test "$(config_field WALG_S3_CA_CERT_FILE)" = /etc/wal-g/ca-certificates.crt
check "copies the host's CA bundle beside the config" cmp -s "$FILONE_HOST_CA_BUNDLE" "$FILONE_WALG_DIR/ca-certificates.crt"
check "sets no upload concurrency, which each command sets" test -z "$(config_field WALG_UPLOAD_CONCURRENCY)"
check "has no encryption key" test -z "$(config_field WALG_PGP_KEY)"
check "is readable by its owner alone" test "$(python3 -c 'import os, sys; print(oct(os.stat(sys.argv[1]).st_mode & 0o777))' "$FILONE_WALG_DIR/$SYSID.json")" = 0o400
check "hands it to the container's postgres user" called "^chown 999:999 $FILONE_WALG_DIR/$SYSID.json"
check "removes another cluster's config" test ! -e "$FILONE_WALG_DIR/1234.json"
check "hands archive_command the pinned WAL-G" test "$(cat "$FILONE_WALG_DIR/wal-g-version")" = v3.0.10
check "names the archive" test "$(walg_config_archive "$SYSID")" = "$SYSID"
check "keeps the secret out of every argv" not_called "EXAMPLESECRET"

setup "a host without a CA bundle" v3.0.10 on
rm -f "$FILONE_HOST_CA_BUNDLE"
run write_walg_config
check "fails" test "$status" -ne 0
check "writes no config" test ! -e "$FILONE_WALG_DIR/$SYSID.json"

setup "a new pin not installed yet" v3.0.10 on
run write_walg_config
WALG_VERSION=v3.0.11
run write_walg_config
check "still renders the config" test -e "$FILONE_WALG_DIR/$SYSID.json"
check "keeps archive_command on the installed WAL-G" test "$(cat "$FILONE_WALG_DIR/wal-g-version")" = v3.0.10
check "says to install it" said "Run scripts/host/install-tools.sh"

setup "Postgres not running" v3.0.10 on
: >"$STUB_STATE/container"
run write_walg_config
check "fails" test "$status" -ne 0
run refresh_walg_config
check "a refresh only warns" test "$status" -eq 0
check "and says so" said "could not render WAL-G's config"

setup "an encryption key" v3.0.10 on
printf '%s' "$PUBLIC_KEY" >"$STUB_STATE/bao/pgp_public_key"
run write_walg_config
check "succeeds" test "$status" -eq 0
check "encrypts to it" test "$(config_field WALG_PGP_KEY)" = "$PUBLIC_KEY"
check "starts an archive of its own" \
  test "$(config_field WALG_S3_PREFIX)" = "s3://backups-bucket/us-east-2/postgres/$SYSID-pgp-$(printf '%s\n' "$PUBLIC_KEY" | sha256sum | cut -c1-16)"

setup "a private key in pgp_public_key" v3.0.10 on
run write_walg_config
printf '%s' "$PRIVATE_KEY" >"$STUB_STATE/bao/pgp_public_key"
run write_walg_config
check "is refused" test "$status" -ne 0
check "says why" said "is not one ASCII-armoured PGP public key block"
check "leaves the plaintext config as it was" test -z "$(config_field WALG_PGP_KEY)"
check "and writes no private key anywhere" bash -c "! grep -rq PRIVATE '$FILONE_WALG_DIR'"

setup "OpenBao answers the key fields, then not the document" v3.0.10 on
printf '%s' "$PUBLIC_KEY" >"$STUB_STATE/bao/pgp_public_key"
run write_walg_config
# Only the JSON read fails: the stub's field reads go on answering.
sed -i.bak 's/\*"kv get"\*-format=json\*)/*"kv get"*-format=json*) exit 2 ;; never)/' "$BIN/docker"
run write_walg_config
mv "$BIN/docker.bak" "$BIN/docker"
check "fails" test "$status" -ne 0
check "says why" said "could not read the archive's encryption key"
check "keeps the encrypted config, not a plaintext one" test -n "$(config_field WALG_PGP_KEY)"

setup "the archiver's state" v3.0.10 on
echo "on f 120 3 1700000100 1700000050 2 1700000000" >"$STUB_STATE/psql-archiver"
run stamp_postgres_archive
check "reports the segments archived" metric "postgres_wal_archived_total 120"
check "reports the failures" metric "postgres_wal_archive_failed_total 3"
check "reports the segments waiting" metric "postgres_wal_archive_pending 2"
check "reports when the oldest became ready" metric "postgres_wal_archive_oldest_pending_timestamp 1700000000"
check "reports no off switch" no_metric postgres_wal_archive_discarding_since_timestamp

setup "nothing waiting" v3.0.10 on
echo "on f 120 0 1700000100 0 0 0" >"$STUB_STATE/psql-archiver"
run stamp_postgres_archive
check "reports no oldest segment" no_metric postgres_wal_archive_oldest_pending_timestamp

setup "the off switch" v3.0.10 on
echo "on f 120 0 1700000100 0 0 0" >"$STUB_STATE/psql-archiver"
mkdir -p "$FILONE_WALG_DIR"
echo "$SYSID" >"$(postgres_backup_record)"
claim_postgres_backup
touch "$FILONE_WALG_DISCARD"
run stamp_postgres_archive
check "reports since when it is set" grep -q '^postgres_wal_archive_discarding_since_timestamp [0-9]' \
  "$FILONE_METRICS_DIR/postgres-archive.prom"
check "forgets the archive's base backup, so a new one follows" test ! -e "$(postgres_backup_record)"
check "and drops a running backup's claim" test ! -e "$(postgres_backup_claim)"
run claim_postgres_backup
check "a backup's claim fails while it is set" test "$status" -ne 0
touch "$STUB_STATE/timer-enabled"
run write_walg_config
run request_postgres_backup
check "starts no base backup while it is set" not_called "^systemctl start"

setup "a standby" v3.0.10 on
echo "on t 0 0 0 0 0 0" >"$STUB_STATE/psql-archiver"
touch "$FILONE_METRICS_DIR/postgres-archive.prom"
mkdir -p "$FILONE_WALG_DIR"
echo "$SYSID" >"$(postgres_backup_record)"
run stamp_postgres_archive
check "reports no archive" test ! -e "$FILONE_METRICS_DIR/postgres-archive.prom"
check "forgets the archive's base backup, so a promotion starts one" test ! -e "$(postgres_backup_record)"

setup "the running server has archiving off" v3.0.10 on
echo "off f 0 0 0 0 0 0" >"$STUB_STATE/psql-archiver"
touch "$FILONE_METRICS_DIR/postgres-archive.prom"
mkdir -p "$FILONE_WALG_DIR"
echo "$SYSID" >"$(postgres_backup_record)"
run stamp_postgres_archive
check "reports no archive" test ! -e "$FILONE_METRICS_DIR/postgres-archive.prom"
check "forgets the archive's base backup" test ! -e "$(postgres_backup_record)"

setup "Postgres does not answer" v3.0.10 on
echo "stale" >"$FILONE_METRICS_DIR/postgres-archive.prom"
mkdir -p "$FILONE_WALG_DIR"
echo "$SYSID" >"$(postgres_backup_record)"
run stamp_postgres_archive
check "only warns" test "$status" -eq 0
check "leaves the last report, whose age goes on growing" grep -qx stale \
  "$FILONE_METRICS_DIR/postgres-archive.prom"
check "keeps the record of the base backup" recorded "$SYSID"

# Reconcile reads Postgres under the deploy lock, so a Docker daemon that has
# stopped answering must not hold those reads past their deadline. Each case
# shortens it to a second; the stub would hang for thirty.
quick() { [ $((SECONDS - started)) -lt 15 ]; }

setup "Docker not listing containers in time" v3.0.10 on
echo "stale" >"$FILONE_METRICS_DIR/postgres-archive.prom"
touch "$STUB_STATE/timer-enabled" "$STUB_STATE/docker-ps-hangs"
# Every Docker call hangs, so each waits out the whole deadline.
FILONE_POSTGRES_WAL_DOCKER_WAIT=0.2
started=$SECONDS
run stamp_postgres_archive
check "the archiver's state only warns" test "$status" -eq 0
check "and says why" said "could not ask Docker whether Postgres is running"
check "and leaves the last report" grep -qx stale "$FILONE_METRICS_DIR/postgres-archive.prom"
run refresh_walg_config
check "a config refresh only warns" said "could not render WAL-G's config"
run request_postgres_backup
check "a backup request gives up" test "$status" -eq 0
check "and starts none" not_called "^systemctl start"
check "each at the deadline" quick
FILONE_POSTGRES_WAL_DOCKER_WAIT=20

setup "Docker not answering an exec in time" v3.0.10 on
echo "stale" >"$FILONE_METRICS_DIR/postgres-archive.prom"
touch "$STUB_STATE/timer-enabled" "$STUB_STATE/docker-exec-hangs"
# docker ps has to answer within the deadline, even on a busy CI runner.
FILONE_POSTGRES_WAL_DOCKER_WAIT=0.5
started=$SECONDS
run stamp_postgres_archive
check "the archiver's state only warns" test "$status" -eq 0
check "and says why" said "could not read the WAL archiver's state"
check "and leaves the last report" grep -qx stale "$FILONE_METRICS_DIR/postgres-archive.prom"
run refresh_walg_config
check "a config refresh only warns" said "could not render WAL-G's config"
run request_postgres_backup
check "a backup request starts none" not_called "^systemctl start"
check "each at the deadline" quick
FILONE_POSTGRES_WAL_DOCKER_WAIT=20

setup "psql not answering in time" v3.0.10 on
echo "stale" >"$FILONE_METRICS_DIR/postgres-archive.prom"
touch "$STUB_STATE/timer-enabled"
run write_walg_config
touch "$STUB_STATE/docker-psql-hangs"
# docker ps has to answer within the deadline, even on a busy CI runner.
FILONE_POSTGRES_WAL_DOCKER_WAIT=0.5
started=$SECONDS
run stamp_postgres_archive
check "the archiver's state only warns" test "$status" -eq 0
check "and says why, with the status" said "could not read the WAL archiver's state from Postgres (status "
run request_postgres_backup
check "a backup request, past the system identifier, starts none" not_called "^systemctl start"
check "each at the deadline" quick
FILONE_POSTGRES_WAL_DOCKER_WAIT=20

# reconcile.sh writes the report before it fetches, so a report it cannot
# write must not end the pass.
setup "a report that cannot be written" v3.0.10 on
echo "on f 120 0 1700000100 0 0 0" >"$STUB_STATE/psql-archiver"
: >"$STUB_STATE/state/not-a-directory"
FILONE_METRICS_DIR="$STUB_STATE/state/not-a-directory/metrics"
in_a_pass stamp_postgres_archive
check "a directory that cannot be made does not end the pass" said "the pass went on"
check "and says why" said "could not create a file in $FILONE_METRICS_DIR"
FILONE_METRICS_DIR="$STUB_STATE/state/metrics"
echo "stale" >"$FILONE_METRICS_DIR/postgres-archive.prom"
in_a_pass 'mv() { return 1; }; stamp_postgres_archive'
check "a file that cannot be moved into place does not end the pass" said "the pass went on"
check "and says why" said "could not write $FILONE_METRICS_DIR/postgres-archive.prom"
check "leaves the last report" grep -qx stale "$FILONE_METRICS_DIR/postgres-archive.prom"
check "and no file aside" test -z "$(find "$FILONE_METRICS_DIR" -name '.postgres-archive.*')"

setup "the record of the last base backup" v3.0.10 on
check "is on tmpfs beside the off switch, so a reboot clears it with the switch" \
  test "$(bash -c '. "$1"; postgres_backup_record' _ "$SCRIPTS/lib.sh")" = /run/fil-one/walg/basebackup-archive

setup "stamping a base backup" v3.0.10 on
run write_walg_config
claim_postgres_backup
run stamp_postgres_backup_success "$SYSID"
check "succeeds with the run's claim in place" test "$status" -eq 0
check "records the archive" recorded "$SYSID"
check "stamps its time" stamped
check "and drops the claim" test ! -e "$(postgres_backup_claim)"
rm -f "$FILONE_METRICS_DIR/postgres-backup.prom"
run stamp_postgres_backup_success "$SYSID"
check "fails once a pass has dropped the claim" test "$status" -ne 0
check "forgetting the record" test ! -e "$(postgres_backup_record)"
check "and stamping nothing" test ! -e "$FILONE_METRICS_DIR/postgres-backup.prom"
echo "$SYSID" >"$(postgres_backup_record)"
claim_postgres_backup
touch "$FILONE_WALG_DISCARD"
run stamp_postgres_backup_success "$SYSID"
check "fails while the off switch is set" test "$status" -ne 0
check "forgetting the record and the claim" \
  test ! -e "$(postgres_backup_record)" -a ! -e "$(postgres_backup_claim)"
check "and stamping nothing" test ! -e "$FILONE_METRICS_DIR/postgres-backup.prom"

setup "archiving turned on, no base backup yet" v3.0.10 on
run write_walg_config
run sync_postgres_backups
check "enables the timer" called "^systemctl enable --now filone-postgres-backup.timer"
check "starts a first base backup" called "^systemctl start --no-block filone-postgres-backup.service"
: >"$STUB_STATE/calls"
echo "$SYSID" >"$(postgres_backup_record)"
run sync_postgres_backups
check "starts none once the archive has one" not_called "^systemctl start"
printf '%s' "$PUBLIC_KEY" >"$STUB_STATE/bao/pgp_public_key"
run write_walg_config
run sync_postgres_backups
check "starts one for a new archive" called "^systemctl start --no-block filone-postgres-backup.service"

setup "a base backup already running" v3.0.10 on
touch "$STUB_STATE/timer-enabled"
echo activating >"$STUB_STATE/service-state"
run write_walg_config
run request_postgres_backup
check "starts no second one" not_called "^systemctl start"

setup "a base backup run by hand" v3.0.10 on
touch "$STUB_STATE/timer-enabled" "$STUB_STATE/lock-held"
mkdir -p "$(dirname "$FILONE_POSTGRES_BACKUP_LOCK")"
touch "$FILONE_POSTGRES_BACKUP_LOCK"
run write_walg_config
run request_postgres_backup
check "makes a pass start none, which would wait and take a second" not_called "^systemctl start"
check "found from its lock" called "^flock -n $FILONE_POSTGRES_BACKUP_LOCK true"
rm -f "$STUB_STATE/lock-held"
run request_postgres_backup
check "once it is over and recorded none, a pass starts one" \
  called "^systemctl start --no-block filone-postgres-backup.service"

setup "a base backup run by hand, with the real lock" v3.0.10 on
if [ -n "$REAL_FLOCK" ]; then
  touch "$STUB_STATE/timer-enabled" "$STUB_STATE/real-flock"
  mkdir -p "$(dirname "$FILONE_POSTGRES_BACKUP_LOCK")"
  # The unit's ExecStopPost, with the lock and the binaries moved to the case's.
  stop_post="$(sed -n 's/^ExecStopPost=-//p' "$SCRIPTS/../../systemd/filone-postgres-backup.service")"
  stop_post="${stop_post//\/run\/fil-one\/postgres-backup.lock/$FILONE_POSTGRES_BACKUP_LOCK}"
  stop_post="${stop_post/\/usr\/bin\/flock/$REAL_FLOCK}"
  stop_post="${stop_post/\/usr\/bin\/docker/docker}"
  read -r -a stop_post_command <<<"$stop_post"
  run write_walg_config
  # This shell holds the lock, as the hand run's bash does.
  exec 9>"$FILONE_POSTGRES_BACKUP_LOCK"
  "$REAL_FLOCK" -n 9
  run request_postgres_backup
  check "makes a pass start none" not_called "^systemctl start"
  run "${stop_post_command[@]}"
  check "and keeps a stopped unit from removing its container" not_called "^docker rm"
  exec 9>&-
  run "${stop_post_command[@]}"
  check "a stopped unit removes a container left behind once the lock is free" \
    called "^docker rm -f filone-postgres-backup"
  run request_postgres_backup
  check "and a pass then starts a base backup" \
    called "^systemctl start --no-block filone-postgres-backup.service"
else
  echo "  skip $current: no flock here"
fi

setup "the base backup unit" v3.0.10 on
check "removes a container left behind only while no run holds the lock" grep -qx \
  "ExecStopPost=-/usr/bin/flock -n $(bash -c '. "$1"; echo "$FILONE_POSTGRES_BACKUP_LOCK"' _ "$SCRIPTS/lib.sh") /usr/bin/docker rm -f filone-postgres-backup" \
  "$SCRIPTS/../../systemd/filone-postgres-backup.service"
check "and names the container the script runs" grep -q \
  "docker rm -f $(bash -c '. "$1"; echo "$FILONE_POSTGRES_BACKUP_CONTAINER"' _ "$SCRIPTS/lib.sh")\$" \
  "$SCRIPTS/../../systemd/filone-postgres-backup.service"

setup "a standby's timer pass" v3.0.10 on
touch "$STUB_STATE/timer-enabled"
echo "on t" >"$STUB_STATE/psql-state"
run write_walg_config
run request_postgres_backup
check "starts no base backup" not_called "^systemctl start"

setup "the base backup's container" v3.0.10 on
run postgres_base_backup cid-postgres "$SYSID"
check "succeeds" test "$status" -eq 0
check "removes one a killed run left" called "^docker rm -f filone-postgres-backup"
check "runs the Postgres container's own image" called "^docker run .* sha256:postgres-image "
check "mounts what Postgres mounts, read-only" called "^docker run .* --volumes-from cid-postgres:ro "
check "reaches Postgres on its loopback" called "^docker run .* --network container:cid-postgres .* -e PGHOST=127.0.0.1 "
check "as the postgres user" called "^docker run .* --user 999:999 "
check "bounded in memory, swap included" called "^docker run .* --memory 1g --memory-swap 1g "
check "and in CPU" called "^docker run .* --cpus 2 "
check "uploads two at a time" called "^docker run .* -e WALG_UPLOAD_CONCURRENCY=2 "
check "gives up inside the container" called "^docker run .* --entrypoint timeout sha256:postgres-image -k 300 41400 "
check "pushes the data directory with the cluster's config" \
  called "^docker run .* /opt/wal-g/v3.0.10/wal-g --config /etc/wal-g/$SYSID.json backup-push /var/lib/postgresql/18/docker\$"
echo 1 >"$STUB_STATE/run-status"
run postgres_base_backup cid-postgres "$SYSID"
check "passes on WAL-G's failure" test "$status" -ne 0

# --- backup-postgres.sh ------------------------------------------------------

setup "backup-postgres.sh" v3.0.10 on
backup
check "succeeds" test "$status" -eq 0
check "waits up to ten minutes for another run's lock" called "^flock -w 600 7"
check "renders the config first" test -e "$FILONE_WALG_DIR/$SYSID.json"
check "pushes a base backup" called "^docker run .* backup-push "
check "records the archive" recorded "$SYSID"
check "stamps its time" stamped
check "leaves no claim behind" test ! -e "$(postgres_backup_claim)"
check "holds the lock in the run directory" test -e "$FILONE_POSTGRES_BACKUP_LOCK"
check "and keeps it from the docker client" not_called "^docker run holding fd 7"

setup "backup-postgres.sh after a failed run" v3.0.10 on
echo 1 >"$STUB_STATE/run-status"
backup
check "the failed run fails" test "$status" -ne 0
check "leaving its claim" test -e "$(postgres_backup_claim)"
echo 0 >"$STUB_STATE/run-status"
backup
check "the next run succeeds" test "$status" -eq 0
check "and records the archive" recorded "$SYSID"

setup "backup-postgres.sh on a node that does not archive" v3.0.10 off
backup
check "succeeds" test "$status" -eq 0
check "says why it took none" said "does not archive"
check "asks Docker nothing" not_called "^docker "

setup "backup-postgres.sh while another run holds the lock" v3.0.10 on
touch "$STUB_STATE/lock-held"
backup
check "fails" test "$status" -ne 0
check "and says what to look at" said "fuser -v"
check "pushes nothing" not_called "^docker run"

setup "backup-postgres.sh with the off switch set" v3.0.10 on
mkdir -p "$FILONE_WALG_DIR"
touch "$FILONE_WALG_DISCARD"
backup
check "fails" test "$status" -ne 0
check "says why" said "discard-wal is set"
check "pushes nothing" not_called "^docker run"

setup "backup-postgres.sh on a standby" v3.0.10 on
echo "on t" >"$STUB_STATE/psql-state"
backup
check "succeeds" test "$status" -eq 0
check "says the primary takes them" said "Postgres is a standby"
check "pushes nothing" not_called "^docker run"
check "stamps nothing" test ! -e "$FILONE_METRICS_DIR/postgres-backup.prom"

setup "backup-postgres.sh with the server's archiving still off" v3.0.10 on
echo "off f" >"$STUB_STATE/psql-state"
backup
check "fails" test "$status" -ne 0
check "says so" said "archive_mode=off"
check "pushes nothing" not_called "^docker run"

setup "backup-postgres.sh when WAL-G fails" v3.0.10 on
echo 1 >"$STUB_STATE/run-status"
backup
check "fails" test "$status" -ne 0
check "records nothing" test ! -e "$(postgres_backup_record)"
check "stamps nothing" test ! -e "$FILONE_METRICS_DIR/postgres-backup.prom"

setup "backup-postgres.sh with the off switch set while it runs" v3.0.10 on
# Rendered first, so the case can name the switch's path inside the directory.
run write_walg_config
echo "$SYSID" >"$(postgres_backup_record)"
echo "touch '$FILONE_WALG_DISCARD'" >"$STUB_STATE/during-run"
backup
check "fails" test "$status" -ne 0
check "says the backup does not count" said "the archive gained a gap while it ran"
check "forgets the earlier base backup" test ! -e "$(postgres_backup_record)"
check "stamps nothing" test ! -e "$FILONE_METRICS_DIR/postgres-backup.prom"

setup "backup-postgres.sh when a pass finds the switch set and it is cleared again" v3.0.10 on
echo "on f 120 0 1700000100 0 0 0" >"$STUB_STATE/psql-archiver"
pass_sees_switch_during_run
backup
check "fails" test "$status" -ne 0
check "with the switch clear again" test ! -e "$FILONE_WALG_DISCARD"
check "records nothing" test ! -e "$(postgres_backup_record)"
check "stamps nothing" test ! -e "$FILONE_METRICS_DIR/postgres-backup.prom"
touch "$STUB_STATE/timer-enabled"
: >"$STUB_STATE/calls"
run request_postgres_backup
check "and the next pass starts another" called "^systemctl start --no-block filone-postgres-backup.service"

# --- The wrapper -------------------------------------------------------------

# Each node that pins WAL-G, from a copy pointed at the case's directory in
# place of /etc/wal-g and /opt/wal-g, with pg_controldata stubbed. The fake
# WAL-G records its concurrency and arguments.
for node_env in "$NODES"/*/*/node.env; do
  node_dir="$(dirname "$node_env")"
  node="${node_dir#"$NODES"/}"
  grep -q '^WALG_VERSION=' "$node_env" || continue
  wrapper="$node_dir/platform/config/postgres/wal-push.sh"

  setup "$node's archive_command" v3.0.10 on
  check "has a wrapper" test -x "$wrapper"
  check "compose.yml runs it" grep -q 'archive_command=/usr/local/bin/filone-wal-push %p' \
    "$node_dir/platform/compose.yml"
  check "compose.yml binds the installed WAL-G into Postgres" \
    grep -qE '^ +source: /usr/local/lib/fil-one/wal-g$' "$node_dir/platform/compose.yml"
  check "and the directory its config is rendered in" \
    grep -qE '^ +source: /run/fil-one/walg$' "$node_dir/platform/compose.yml"
  # archive_timeout moves with the mode: 0 while it is off, so the segments it
  # would cut do not count as WAL the node wrote.
  mode_and_timeout="$(sed -n -e 's/^POSTGRES_ARCHIVE_MODE=//p' -e 's/^POSTGRES_ARCHIVE_TIMEOUT=//p' \
    "$node_dir/platform/versions.env" | tr '\n' ' ')"
  check "versions.env sets the mode and the timeout together" \
    test "$mode_and_timeout" = "on 60 " -o "$mode_and_timeout" = "off 0 "
  W="$STUB_STATE/wrapper"
  mkdir -p "$W/etc" "$W/opt/v3.0.10" "$W/bin" "$W/data"
  sed -e "s#/etc/wal-g#$W/etc#g" -e "s#/opt/wal-g#$W/opt#g" "$wrapper" >"$W/wal-push.sh"
  printf '#!/bin/sh\necho "Database system identifier:           %s"\n' "$SYSID" >"$W/bin/pg_controldata"
  # shellcheck disable=SC2016 # expanded by the fake WAL-G
  printf '#!/bin/sh\necho "$WALG_UPLOAD_CONCURRENCY $*" >"%s/pushed"\n' "$W" >"$W/opt/v3.0.10/wal-g"
  chmod +x "$W/bin/pg_controldata" "$W/opt/v3.0.10/wal-g"
  push() {
    status=0
    rm -f "$W/pushed"
    (cd "$W/data" && PATH="$W/bin:$PATH" sh "$W/wal-push.sh" pg_wal/000000010000000000000001) \
      >"$STUB_STATE/output" 2>&1 || status=$?
  }

  push
  check "fails, counted, with no WAL-G version yet" test "$status" -eq 1
  check "and says so" said "no WAL-G version"
  echo v3.0.11 >"$W/etc/wal-g-version"
  push
  check "fails, counted, when that version is not installed" test "$status" -eq 1
  echo v3.0.10 >"$W/etc/wal-g-version"
  push
  check "fails, counted, with no config for this cluster" test "$status" -eq 1
  check "and names the cluster" said "no WAL-G config for cluster $SYSID"
  echo '{}' >"$W/etc/$SYSID.json"
  push
  check "pushes with the cluster's config" test "$status" -eq 0
  check "runs the pinned WAL-G on the segment, one upload at a time" \
    test "$(cat "$W/pushed")" = "1 --config $W/etc/$SYSID.json wal-push pg_wal/000000010000000000000001"
  touch "$W/etc/discard-wal"
  push
  check "the off switch reports the segment archived" test "$status" -eq 0
  check "without running WAL-G" test ! -e "$W/pushed"
  check "and says it was discarded" said "is discarded, not archived"
done

echo
if [ "$failures" -gt 0 ]; then
  echo "$failures failure(s)"
  exit 1
fi
echo "all checks passed"
