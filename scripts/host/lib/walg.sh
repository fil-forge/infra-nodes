#!/usr/bin/env bash
# The Postgres WAL archive: WAL-G sends every WAL segment, from Postgres's
# archive_command, and a daily base backup, from a container of its own, to the
# backup bucket.
#
# Sourced by lib.sh, never on its own. The functions here use lib.sh's
# variables and helpers, such as die, node_takes_backups, load_backup_target,
# write_secret_file and sync_systemd_units, which are all defined by the time
# any of them is called.
#
# Two settings turn it on, and a node with neither gets nothing from this
# file: no file, no timer, no query.
#
#   WALG_VERSION and WALG_SHA256 in node.env  pin WAL-G; install-tools.sh
#                                             installs it. node_has_walg.
#   POSTGRES_ARCHIVE_MODE=on in               starts Postgres with archiving
#   platform/versions.env                     on. node_archives_wal.
#
# docs/decisions/2026-12-postgres-wal-archive.md says why it is built this way.

# shellcheck shell=bash
# SC2154: filone_init reads the node's node.env, which sets WALG_VERSION, and
# load_backup_target assigns the backup_* variables.
# shellcheck disable=SC2154

# The postgres user of the Postgres image, which archive_command and the base
# backup run as, and so the owner of WAL-G's config.
FILONE_POSTGRES_UID=999

# A directory on tmpfs that compose.yml binds into the Postgres container
# whole, as /etc/wal-g. It holds:
#
#   <system identifier>.json  WAL-G's config for the cluster with that
#                             identifier, with the backup key in it
#   wal-g-version             the WAL-G version archive_command runs
#   discard-wal               the off switch, set by hand; see below
#   basebackup-archive        the archive the last good base backup went to,
#                             and basebackup-running, a run's claim on it;
#                             see postgres_backup_record
#   ca-certificates.crt       a copy of the host's CA bundle, which WAL-G
#                             verifies the bucket's certificate against: the
#                             Postgres image ships no CA certificates
#
# A directory rather than a file, and one Docker may create: tmpfs is empty
# after a reboot and Postgres has to start before a reconcile pass renders the
# config again. A missing config only fails archive_command, which Postgres
# retries, keeping the segment in pg_wal.
FILONE_WALG_DIR=/run/fil-one/walg

# The off switch. While this file exists, archive_command reports every
# segment archived without uploading it, so pg_wal stops growing and the
# archive gains a gap. For an archive that is failing faster than it can be
# fixed and a control volume that would fill first; docs/RUNBOOK.md says when
# to use it. On tmpfs, so a reboot clears it.
FILONE_WALG_DISCARD="$FILONE_WALG_DIR/discard-wal"

# install-tools.sh installs each pinned WAL-G as <version>/wal-g under this
# directory, which compose.yml binds into the Postgres container as /opt/wal-g.
FILONE_WALG_LIB=/usr/local/lib/fil-one/wal-g

# The host's CA bundle, copied into FILONE_WALG_DIR for WAL-G. The Postgres
# image has no ca-certificates package, so without it every upload fails with
# "x509: certificate signed by unknown authority".
FILONE_HOST_CA_BUNDLE=${FILONE_HOST_CA_BUNDLE:-/etc/ssl/certs/ca-certificates.crt}

FILONE_POSTGRES_BACKUP_SERVICE=filone-postgres-backup.service
FILONE_POSTGRES_BACKUP_TIMER=filone-postgres-backup.timer

# Every base backup run holds this lock while it runs, whether the timer, a
# reconcile pass or a person started it. The unit's ExecStopPost names it too.
FILONE_POSTGRES_BACKUP_LOCK=/run/fil-one/postgres-backup.lock

# The base backup runs in a container of its own, so that its memory and CPU
# are bounded apart from Postgres's. In the Docker test of WAL-G v3.0.10 on a
# 4.9 GB cluster, its peak resident memory was 170 to 230 MiB at an upload
# concurrency of 1 or 2 and 310 MiB at 16, and 2 took 18 to 22 seconds against
# 25 to 26 at 1. The cgroup limit counts page cache too, which the kernel
# reclaims under it.
FILONE_POSTGRES_BACKUP_CONTAINER=filone-postgres-backup
FILONE_POSTGRES_BACKUP_CONCURRENCY=2
FILONE_POSTGRES_BACKUP_MEMORY=1g
FILONE_POSTGRES_BACKUP_CPUS=2

# Whether this machine is set up to archive: it runs Postgres, its node takes
# backups and pins WAL-G. Everything in this file returns straight away on a
# machine that is not: refresh_walg_config, sync_postgres_backups,
# request_postgres_backup and stamp_postgres_archive among them.
node_has_walg() {
  platform_includes_postgres && node_takes_backups && [ -n "${WALG_VERSION:-}" ]
}

# The archive_mode the node's platform/versions.env starts Postgres with, which
# compose.yml interpolates from the same line. Unquoted, as the file writes it.
postgres_archive_mode_wanted() {
  sed -n 's/^POSTGRES_ARCHIVE_MODE=//p' "$FILONE_NODE_DIR/platform/versions.env" 2>/dev/null |
    tail -n 1
}

# Whether this node archives: it is set up to, and versions.env turns archiving
# on. What the running Postgres does can lag behind until the deploy that
# applies the change has restarted it.
node_archives_wal() {
  node_has_walg && [ "$(postgres_archive_mode_wanted)" = on ]
}

# The host's path to the WAL-G of the node's pin.
walg_binary() {
  printf '%s/%s/wal-g\n' "$FILONE_WALG_LIB" "${WALG_VERSION:-}"
}

# Whether the WAL-G of the node's pin is installed. The deploys only warn when
# it is not: archive_command then fails, keeping every segment in pg_wal, and
# the archive alert fires, while the platform and the apps carry on.
# install-tools.sh installs it; the deploys never download anything.
walg_installed() {
  [ -n "${WALG_VERSION:-}" ] && [ -x "$(walg_binary)" ]
}

warn_unless_walg_installed() {
  walg_installed && return 0
  echo "  WARNING: WAL-G ${WALG_VERSION:-(no pin in node.env)} is not installed at $(walg_binary)," \
    "so Postgres cannot archive WAL. Run scripts/host/install-tools.sh."
}

# docker, killed after FILONE_POSTGRES_WAL_DOCKER_WAIT seconds, for the short
# reads of Postgres below. Reconcile makes some of them before it fetches, so a
# Docker daemon that has stopped answering must not hold the pass up ahead of
# its checkout update. Elsewhere, a deploy or a base backup, a read that runs
# out fails as any other failed read does.
postgres_docker() {
  timeout -s KILL "$FILONE_POSTGRES_WAL_DOCKER_WAIT" docker "$@"
}

# The ID of the platform project's running Postgres container, found by its
# Compose labels as stamp_postgres_wal finds it. Empty when none runs; a
# failure when Docker cannot be asked or does not answer in time.
postgres_container() {
  local ids nl=$'\n'
  ids="$(postgres_docker ps -q --filter label=com.docker.compose.project=filone-platform \
    --filter label=com.docker.compose.service=postgres)" || return 1
  printf '%s\n' "${ids%%"$nl"*}"
}

# The system identifier of the cluster in the given Postgres container: initdb
# picks it, and it stays with the cluster for life, through restarts, restores
# and a standby's promotion. Read with pg_controldata, from the data directory
# the image names in PGDATA, so it answers while the server is starting too,
# as archive_command's wrapper reads it.
postgres_system_identifier() {
  local sysid
  # $PGDATA is the container's, expanded by its shell.
  # shellcheck disable=SC2016
  sysid="$(postgres_docker exec -e LC_ALL=C "$1" sh -c 'pg_controldata -D "$PGDATA"' 2>/dev/null |
    sed -n 's/^Database system identifier: *//p')" || return 1
  [[ "$sysid" =~ ^[1-9][0-9]*$ ]] || return 1
  printf '%s\n' "$sysid"
}

# The public key WAL-G encrypts to, from the optional pgp_public_key field of
# filone/backup-target, into walg_pgp_key: empty when the field is absent.
# Fails when OpenBao cannot be read, so that a failed read is never taken for
# an absent key and the archive never falls back to plaintext. Refuses
# anything but one ASCII-armoured public key block: WAL-G would take a private
# key just as well, and the node must never hold one.
#
# Not set anywhere yet. Encryption waits on the overwrite check WAL-G makes on
# a timeline history file, which reads the existing file back and so needs the
# private key; the decision record says what breaks.
load_walg_pgp_key() {
  local json first last
  walg_pgp_key=""
  json="$(bao kv get -mount="$FILONE_BAO_MOUNT" -format=json "$FILONE_BACKUP_PATH")" || return 1
  # On stdin: the document holds the backup key too.
  walg_pgp_key="$(printf '%s' "$json" | python3 -c '
import json, sys

print(json.load(sys.stdin)["data"]["data"].get("pgp_public_key", ""), end="")
')" || return 1
  unset json
  [ -n "$walg_pgp_key" ] || return 0

  first="$(printf '%s\n' "$walg_pgp_key" | sed -n '/./{p;q;}')"
  last="$(printf '%s\n' "$walg_pgp_key" | sed -n '/./h;${x;p;}')"
  if [ "$first" != "-----BEGIN PGP PUBLIC KEY BLOCK-----" ] ||
    [ "$last" != "-----END PGP PUBLIC KEY BLOCK-----" ] ||
    [ "$(printf '%s\n' "$walg_pgp_key" | grep -c -- '-----BEGIN ')" -ne 1 ] ||
    printf '%s\n' "$walg_pgp_key" | grep -q 'PRIVATE'; then
    walg_pgp_key=""
    echo "  $FILONE_BAO_MOUNT/$FILONE_BACKUP_PATH#pgp_public_key is not one ASCII-armoured PGP public key block" >&2
    return 1
  fi
}

# The archive a cluster's WAL and base backups go to, under the key prefix's
# postgres/: its system identifier, and with encryption also the first 16 hex
# digits of the public key's SHA-256. A new key or a switch to encryption
# starts a new archive, with a base backup of its own, rather than mixing
# segments a restore would need two keys, or none, to read.
walg_archive_name() {
  local sysid="$1" key="${2:-}"
  if [ -z "$key" ]; then
    printf '%s\n' "$sysid"
  else
    printf '%s-pgp-%s\n' "$sysid" "$(printf '%s\n' "$key" | sha256sum | cut -c1-16)"
  fi
}

# The archive the rendered config for a cluster writes to, from its
# WALG_S3_PREFIX; a failure when there is none.
walg_config_archive() {
  local config="$FILONE_WALG_DIR/$1.json"
  [ -r "$config" ] || return 1
  python3 -c '
import json, sys

print(json.load(open(sys.argv[1]))["WALG_S3_PREFIX"].rstrip("/").rsplit("/", 1)[1])
' "$config"
}

# Render WAL-G's config from filone/backup-target, where provision-backups.sh
# stored the key and its target, into the tmpfs directory compose.yml binds,
# and the WAL-G version archive_command runs beside it. The archive goes under
# the key prefix's postgres/, the place central's writer policy gives it, in a
# directory walg_archive_name names. A cluster initialised again, on a node
# rebuilt after losing its control volume, starts its WAL at the same segment
# names as the one before it; under one prefix its uploads would become the
# current versions of the old cluster's segments, and a restore of the old
# cluster would read them. The file is named for the identifier too, and
# archive_command (config/postgres/wal-push.sh in the node's platform) reads
# the one named for the cluster it runs, so a config left from an earlier
# cluster is never used for a later one. Configs of other clusters are removed.
# Readable by the container's postgres user alone.
#
# The config holds the storage settings only. Each command's upload
# concurrency is set where it runs: 1 for archive_command, so that WAL-G
# uploads no segments in the background, which it would check for an earlier
# copy by reading them back while it pushes a timeline history file, and the
# key may not read them; FILONE_POSTGRES_BACKUP_CONCURRENCY for the base
# backup.
write_walg_config() {
  local container content sysid archive config stale
  container="$(postgres_container)" || die "could not ask Docker for the Postgres container"
  [ -n "$container" ] || die "Postgres is not running, so its cluster's system identifier,
       which names its archive, cannot be read"
  sysid="$(postgres_system_identifier "$container")" ||
    die "could not read the Postgres cluster's system identifier, which names its archive"
  load_backup_target
  load_walg_pgp_key || die "could not read the archive's encryption key from OpenBao"
  archive="$(walg_archive_name "$sysid" "$walg_pgp_key")"

  install -d -m 0755 -o root -g root "$FILONE_WALG_DIR"
  [ -s "$FILONE_HOST_CA_BUNDLE" ] ||
    die "the host has no CA bundle at $FILONE_HOST_CA_BUNDLE, which WAL-G needs to verify the bucket"
  if ! cmp -s "$FILONE_HOST_CA_BUNDLE" "$FILONE_WALG_DIR/ca-certificates.crt"; then
    install -m 0444 "$FILONE_HOST_CA_BUNDLE" "$FILONE_WALG_DIR/.ca-certificates.crt.tmp" ||
      die "could not copy the host's CA bundle for WAL-G"
    mv -f "$FILONE_WALG_DIR/.ca-certificates.crt.tmp" "$FILONE_WALG_DIR/ca-certificates.crt"
  fi
  # On stdin, so the secret is never in an argv.
  content="$(printf '%s\n' "$backup_bucket" "$backup_key_prefix" "$archive" "$backup_aws_region" \
    "$backup_access_key_id" "$backup_secret_access_key" "$walg_pgp_key" | python3 -c '
import json, sys

lines = sys.stdin.read().split("\n")
bucket, prefix, archive, region, key_id, secret = lines[:6]
key = "\n".join(lines[6:]).strip()
config = {
    "WALG_S3_PREFIX": "s3://%s/%spostgres/%s" % (bucket, prefix, archive),
    "AWS_REGION": region,
    "AWS_ACCESS_KEY_ID": key_id,
    "AWS_SECRET_ACCESS_KEY": secret,
    # A CRC32 checksum on every PUT and part, which Object Lock on the bucket
    # requires in place of Content-MD5. The SDK default today, pinned so a
    # later default cannot drop it.
    "AWS_REQUEST_CHECKSUM_CALCULATION": "WHEN_SUPPORTED",
    # List current versions only. Left unset, WAL-G first asks whether the
    # bucket keeps versions, which the key may not ask, and a refusal has the
    # same effect.
    "S3_ENABLE_VERSIONING": "disabled",
    # The CA bundle of the host, copied beside this config: the image has none.
    "WALG_S3_CA_CERT_FILE": "/etc/wal-g/ca-certificates.crt",
}
if key:
    config["WALG_PGP_KEY"] = key + "\n"
json.dump(config, sys.stdout, indent=2, sort_keys=True)
print()
')" || die "could not build WAL-G's config"
  unset backup_secret_access_key

  config="$FILONE_WALG_DIR/$sysid.json"
  write_secret_file "$config" "$content" || true
  unset content
  chown "$FILONE_POSTGRES_UID:$FILONE_POSTGRES_UID" "$config" ||
    die "could not hand $config to the Postgres container's user"
  for stale in "$FILONE_WALG_DIR"/*.json; do
    [ "$stale" = "$config" ] || rm -f -- "$stale"
  done

  # The version archive_command runs, so a new pin applies without restarting
  # Postgres. Only once it is installed: until then the one before goes on
  # archiving.
  if walg_installed; then
    if [ "$(cat "$FILONE_WALG_DIR/wal-g-version" 2>/dev/null)" != "$WALG_VERSION" ]; then
      printf '%s\n' "$WALG_VERSION" >"$FILONE_WALG_DIR/.wal-g-version.tmp"
      chmod 0444 "$FILONE_WALG_DIR/.wal-g-version.tmp"
      mv -f "$FILONE_WALG_DIR/.wal-g-version.tmp" "$FILONE_WALG_DIR/wal-g-version"
      echo "  archive_command now runs WAL-G $WALG_VERSION"
    fi
  else
    warn_unless_walg_installed
  fi
}

# Render WAL-G's config as write_walg_config does, warning instead of failing.
# For the reconcile pass and the platform deploy: Postgres runs without the
# config, archiving fails and alerts, and a problem with filone/backup-target
# must not keep the platform or the apps from deploying.
#
# The subshell sets errexit itself: run as the left side of || or &&, it would
# run with errexit ignored, and a failed read in it would render an empty field
# over a good config. Every caller runs under set -e, which this puts back.
refresh_walg_config() {
  local status
  node_archives_wal || return 0
  set +e
  (
    set -e
    write_walg_config
  )
  status=$?
  set -e
  [ "$status" -ne 0 ] || return 0
  echo "  WARNING: could not render WAL-G's config this pass. Postgres archives with the" \
    "one an earlier pass rendered for its cluster, and cannot archive without one." \
    "scripts/host/check-backup-target.sh tests the key."
}

# archive_mode and whether the cluster is a standby, from the running server,
# as "<archive_mode> <t|f>"; a failure when it cannot be asked.
postgres_archive_state() {
  postgres_docker exec -e PGOPTIONS='-c statement_timeout=8s' "$1" timeout 10 \
    psql -X -U admin -d admin -v ON_ERROR_STOP=1 -At -F ' ' \
    -c "SELECT current_setting('archive_mode'), pg_is_in_recovery()" 2>/dev/null
}

# Where backup-postgres.sh records the archive its last good base backup went
# to, which request_postgres_backup compares with the current archive. On
# tmpfs beside the off switch, so that whatever clears the switch before a
# reconcile pass has seen it, a reboot, clears the record too, and the first
# pass after a boot starts a base backup. Whatever else leaves a gap in the
# archive drops it (forget_postgres_base_backup).
postgres_backup_record() {
  printf '%s/basebackup-archive\n' "$FILONE_WALG_DIR"
}

# A base backup's claim on the record, made before it starts. Whatever drops
# the record drops the claim with it, and a run whose claim has gone records
# nothing (stamp_postgres_backup_success).
postgres_backup_claim() {
  printf '%s/basebackup-running\n' "$FILONE_WALG_DIR"
}

# Place the claim, then fail if the off switch is set. Checked after the claim
# rather than before, so that a switch set at any point once this returns is
# either still set when the backup finishes or was seen by a pass, which drops
# the claim; but for one set and cleared between two passes.
claim_postgres_backup() {
  : >"$(postgres_backup_claim)"
  [ ! -e "$FILONE_WALG_DISCARD" ]
}

# Drop the record of the archive's last base backup, and the claim of one
# running, when the archive gains a gap: the off switch is set, or the node or
# the running server stops archiving. A restore cannot replay WAL across the
# gap, so restores after it need a base backup taken after it, and
# request_postgres_backup starts one once the node archives again.
forget_postgres_base_backup() {
  rm -f "$(postgres_backup_record)" "$(postgres_backup_claim)"
}

# At the end of every platform deploy and every reconcile pass: enable the
# daily base backup while the node archives, and ask for a first one into the
# current archive; disable it while the node does not, and forget the archive's
# base backup, as stamp_postgres_archive does on the next pass. A deploy that
# turns archiving off and on again before that pass would otherwise leave the
# archive's record standing across the gap. Failures only warn, since they come
# after the work the caller is there for.
sync_postgres_backups() {
  node_has_walg || return 0
  if ! node_archives_wal; then
    forget_postgres_base_backup
    if systemctl is-enabled --quiet "$FILONE_POSTGRES_BACKUP_TIMER" 2>/dev/null; then
      if systemctl disable --now "$FILONE_POSTGRES_BACKUP_TIMER" >/dev/null; then
        echo "  versions.env turns archiving off, so $FILONE_POSTGRES_BACKUP_TIMER is disabled"
      else
        echo "  WARNING: could not disable $FILONE_POSTGRES_BACKUP_TIMER"
      fi
    fi
    return 0
  fi
  if ! systemctl is-enabled --quiet "$FILONE_POSTGRES_BACKUP_TIMER" 2>/dev/null; then
    # The unit may not be on the box yet when this runs by hand, before a
    # reconcile pass has installed the checkout's units.
    sync_systemd_units
    if ! systemctl enable --now "$FILONE_POSTGRES_BACKUP_TIMER" >/dev/null; then
      echo "  WARNING: could not enable $FILONE_POSTGRES_BACKUP_TIMER; the next pass retries"
      return 0
    fi
    echo "  $FILONE_POSTGRES_BACKUP_TIMER enabled"
  fi
  request_postgres_backup
}

# Start a base backup in the background while the current archive has none:
# WAL is no use for a restore without a base backup in the same archive to
# replay it onto, so the first one does not wait for the timer. Every reconcile
# pass asks, so a first backup that fails is retried within a pass rather than
# a day; one that keeps failing shows in the unit's journal. Only on a primary
# that archives, and not while the off switch is set, when the WAL a backup
# needs would be thrown away.
request_postgres_backup() {
  local container sysid archive state
  node_archives_wal || return 0
  systemctl is-enabled --quiet "$FILONE_POSTGRES_BACKUP_TIMER" 2>/dev/null || return 0
  [ ! -e "$FILONE_WALG_DISCARD" ] || return 0
  container="$(postgres_container)" || return 0
  [ -n "$container" ] || return 0
  sysid="$(postgres_system_identifier "$container")" || return 0
  archive="$(walg_config_archive "$sysid")" || return 0
  [ "$(cat "$(postgres_backup_record)" 2>/dev/null)" != "$archive" ] || return 0
  state="$(postgres_archive_state "$container")" || return 0
  [ "$state" = "on f" ] || return 0
  # A oneshot unit is activating, not active, for as long as it runs.
  case "$(systemctl show -P ActiveState "$FILONE_POSTGRES_BACKUP_SERVICE" 2>/dev/null)" in
    active | activating | deactivating | reloading) return 0 ;;
  esac
  # A run by hand holds the lock without the unit being active. Started now,
  # the unit would wait behind it and then take a second backup.
  [ ! -e "$FILONE_POSTGRES_BACKUP_LOCK" ] || flock -n "$FILONE_POSTGRES_BACKUP_LOCK" true || return 0

  echo "  archive $archive has no base backup yet; starting one"
  systemctl start --no-block "$FILONE_POSTGRES_BACKUP_SERVICE" ||
    echo "  WARNING: could not start $FILONE_POSTGRES_BACKUP_SERVICE; the next reconcile pass retries"
}

# Take a base backup of the cluster in the given Postgres container into the
# archive its rendered config names. WAL-G runs from the Postgres container's
# own image, in a container of its own:
#
#   --volumes-from <postgres>:ro  every mount of the Postgres container, at the
#                                 same paths and read-only: the data
#                                 directory, WAL-G, its config and
#                                 Postgres's socket
#   --network container:<postgres>  Postgres's network namespace, so WAL-G
#                                 reaches it on 127.0.0.1, which the image's
#                                 pg_hba.conf trusts; no password is involved
#   --memory, --cpus              its own bounds, apart from Postgres's
#   timeout                       inside the container, under the unit's
#                                 TimeoutStartSec, so a run systemd gives up on
#                                 does not go on uploading past the lock; the
#                                 unit removes the container when it stops
#   7>&-                          the docker client does not hold
#                                 backup-postgres.sh's lock, so the lock goes
#                                 when the script does, and the unit's cleanup
#                                 still runs while a client outlives a stopped
#                                 script
#
# Leaves WAL-G's exit status as its own.
postgres_base_backup() {
  local container="$1" sysid="$2" image pgdata
  image="$(docker inspect -f '{{.Image}}' "$container")" ||
    die "could not read the Postgres container's image"
  pgdata="$(docker exec "$container" printenv PGDATA)" ||
    die "could not read PGDATA from the Postgres container"
  # Left behind only by a run killed with the host; the lock rules out a live one.
  docker rm -f "$FILONE_POSTGRES_BACKUP_CONTAINER" >/dev/null 2>&1 || true
  docker run --rm --name "$FILONE_POSTGRES_BACKUP_CONTAINER" \
    --volumes-from "$container:ro" \
    --network "container:$container" \
    --user "$FILONE_POSTGRES_UID:$FILONE_POSTGRES_UID" \
    --read-only --tmpfs /tmp \
    --memory "$FILONE_POSTGRES_BACKUP_MEMORY" --memory-swap "$FILONE_POSTGRES_BACKUP_MEMORY" \
    --cpus "$FILONE_POSTGRES_BACKUP_CPUS" \
    -e PGHOST=127.0.0.1 -e PGUSER=admin -e PGDATABASE=admin \
    -e WALG_UPLOAD_CONCURRENCY="$FILONE_POSTGRES_BACKUP_CONCURRENCY" \
    --entrypoint timeout "$image" -k 300 41400 \
    "/opt/wal-g/$WALG_VERSION/wal-g" --config "/etc/wal-g/$sysid.json" backup-push "$pgdata" 7>&-
}

# Stamp a base backup into the given archive that reached the backup bucket.
# The deadman for the base backups, in the shape of the OpenBao snapshot stamp.
#
# Records nothing, and fails, when the off switch is set, or when the run's
# claim has gone because a reconcile pass, or a platform deploy that turns
# archiving off, found the archive gaining a gap while the backup ran
# (forget_postgres_base_backup): segments the backup needs may not have been
# archived, so it may not restore. The record goes too, so a pass starts a base
# backup once the node archives again.
stamp_postgres_backup_success() {
  local archive="$1" record tmp
  if [ -e "$FILONE_WALG_DISCARD" ] || [ ! -e "$(postgres_backup_claim)" ]; then
    forget_postgres_base_backup
    return 1
  fi
  record="$(postgres_backup_record)"
  printf '%s\n' "$archive" >"$record.tmp"
  mv -f "$record.tmp" "$record"
  rm -f "$(postgres_backup_claim)"
  mkdir -p "$FILONE_METRICS_DIR"
  tmp="$(mktemp "$FILONE_METRICS_DIR/.postgres-backup.XXXXXX")"
  {
    echo "# HELP postgres_basebackup_last_success_timestamp Unix time of the last Postgres base backup uploaded to the backup target."
    echo "# TYPE postgres_basebackup_last_success_timestamp gauge"
    echo "postgres_basebackup_last_success_timestamp $(date +%s)"
  } >"$tmp"
  chmod 0644 "$tmp"
  mv "$tmp" "$FILONE_METRICS_DIR/postgres-backup.prom"
}

# Write the WAL archiver's state for the textfile collector, from
# pg_stat_archiver and the segments waiting in pg_wal/archive_status. Every
# reconcile pass calls it, before anything that could fail the pass, so the
# figures are at most five minutes old.
#
# The archive alert reads the oldest waiting segment's age, computed in Grafana
# from when it became ready, so the age goes on growing even if these figures
# stop being refreshed. It does not read the failure count: Postgres counts
# only an archive_command that exits 1 to 125, and an archiver that a missing
# binary (126, 127) or a signal kills leaves the count alone while the
# segments pile up.
#
# While the off switch is set, postgres_wal_archive_discarding_since_timestamp
# says since when, from the file's modification time, so touching it again
# restarts the alert's clock. The record of the last base backup is dropped,
# so a new one starts once the switch is cleared: the archive cannot be
# replayed across the gap.
#
# Nothing is written while the node does not archive, or while the running
# server has archiving off or is a standby, so a node never reports an archive
# it does not have; a file an earlier pass wrote is removed, so the alert does
# not read it. The record of the last base backup is dropped then too, since
# WAL written meanwhile is not archived. Only reads, and only warns.
stamp_postgres_archive() {
  local container row on recovery archived failed last_archived last_failed pending oldest since body tmp
  local prom="$FILONE_METRICS_DIR/postgres-archive.prom"
  # A machine that stopped running Postgres keeps no report of an archive it
  # no longer has, which would otherwise go on ageing.
  if ! platform_includes_postgres; then
    rm -f "$prom" || echo "  WARNING: could not remove $prom, which keeps its last values" >&2
    return 0
  fi
  node_has_walg || return 0
  if ! node_archives_wal; then
    rm -f "$prom" || echo "  WARNING: could not remove $prom, which keeps its last values" >&2
    forget_postgres_base_backup
    return 0
  fi
  if ! container="$(postgres_container)"; then
    echo "  WARNING: could not ask Docker whether Postgres is running; the WAL archiver's state" \
      "goes unreported this pass" >&2
    return 0
  fi
  if [ -z "$container" ]; then
    echo "  WARNING: Postgres is not running; the WAL archiver's state goes unreported this pass" >&2
    return 0
  fi

  row="$(postgres_docker exec -e PGOPTIONS='-c statement_timeout=8s' "$container" timeout 10 \
    psql -X -U admin -d admin -v ON_ERROR_STOP=1 -At -F ' ' -c "
    SELECT current_setting('archive_mode'), pg_is_in_recovery(),
           a.archived_count, a.failed_count,
           coalesce(extract(epoch FROM a.last_archived_time)::bigint, 0),
           coalesce(extract(epoch FROM a.last_failed_time)::bigint, 0),
           r.pending, coalesce(extract(epoch FROM r.oldest)::bigint, 0)
    FROM pg_stat_archiver a,
         (SELECT count(*) AS pending, min(modification) AS oldest
          FROM pg_ls_archive_statusdir() WHERE name LIKE '%.ready') r" 2>/dev/null)" || {
    echo "  WARNING: could not read the WAL archiver's state from Postgres (status $?)" >&2
    return 0
  }
  read -r on recovery archived failed last_archived last_failed pending oldest <<<"$row"
  # A standby archives nothing with archive_mode=on, and its primary reports.
  if [ "$on" != on ] || [ "$recovery" != f ]; then
    rm -f "$prom" || echo "  WARNING: could not remove $prom, which keeps its last values" >&2
    forget_postgres_base_backup
    return 0
  fi

  since=""
  if [ -e "$FILONE_WALG_DISCARD" ]; then
    since="$(python3 -c 'import os, sys; print(int(os.stat(sys.argv[1]).st_mtime))' \
      "$FILONE_WALG_DISCARD")" || since="$(date +%s)"
    forget_postgres_base_backup
  fi

  body="$(
    echo "# HELP postgres_wal_archived_total WAL segments archived since the archiver's statistics were last reset, discarded ones included."
    echo "# TYPE postgres_wal_archived_total counter"
    echo "postgres_wal_archived_total $archived"
    echo "# HELP postgres_wal_archive_failed_total Failed attempts to archive a WAL segment since the statistics were last reset. Attempts that killed the archiver are not counted."
    echo "# TYPE postgres_wal_archive_failed_total counter"
    echo "postgres_wal_archive_failed_total $failed"
    echo "# HELP postgres_wal_last_archived_timestamp Unix time of the last WAL segment archived, 0 if none."
    echo "# TYPE postgres_wal_last_archived_timestamp gauge"
    echo "postgres_wal_last_archived_timestamp $last_archived"
    echo "# HELP postgres_wal_last_failed_timestamp Unix time of the last failed archive attempt, 0 if none."
    echo "# TYPE postgres_wal_last_failed_timestamp gauge"
    echo "postgres_wal_last_failed_timestamp $last_failed"
    echo "# HELP postgres_wal_archive_pending WAL segments waiting in pg_wal to be archived."
    echo "# TYPE postgres_wal_archive_pending gauge"
    echo "postgres_wal_archive_pending $pending"
    # Absent while nothing waits, so the alert has no age to read.
    if [ "$pending" -gt 0 ]; then
      echo "# HELP postgres_wal_archive_oldest_pending_timestamp Unix time the oldest WAL segment waiting to be archived became ready."
      echo "# TYPE postgres_wal_archive_oldest_pending_timestamp gauge"
      echo "postgres_wal_archive_oldest_pending_timestamp $oldest"
    fi
    # Absent while the off switch is clear.
    if [ -n "$since" ]; then
      echo "# HELP postgres_wal_archive_discarding_since_timestamp Unix time the off switch was set: WAL segments are discarded, not archived."
      echo "# TYPE postgres_wal_archive_discarding_since_timestamp gauge"
      echo "postgres_wal_archive_discarding_since_timestamp $since"
    fi
  )"

  # Written aside and moved, as postgres.prom is, so a scrape never reads half
  # a file. reconcile.sh calls this before it fetches, so a write that fails (a
  # full disk, say) warns and leaves the last report rather than ending the pass.
  if ! mkdir -p "$FILONE_METRICS_DIR" ||
    ! tmp="$(mktemp "$FILONE_METRICS_DIR/.postgres-archive.XXXXXX")"; then
    echo "  WARNING: could not create a file in $FILONE_METRICS_DIR; the WAL archiver's state goes unreported this pass" >&2
    return 0
  fi
  if ! printf '%s\n' "$body" >"$tmp" || ! chmod 0644 "$tmp" || ! mv "$tmp" "$prom"; then
    rm -f "$tmp" || true
    echo "  WARNING: could not write $prom; the WAL archiver's state goes unreported this pass" >&2
  fi
}
