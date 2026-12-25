# shellcheck shell=bash
# Postgres on the peer link: what a machine does so that the node's standby can
# replicate from its Postgres. Sourced by lib.sh.
#
# A machine whose machine.env sets POSTGRES_ADDRESS publishes Postgres on that
# address, port FILONE_POSTGRES_PORT. The standby connects there over TLS as the
# replication role, and trusts only the certificate its peer committed, the
# one OpenBao's peer link already pins. openbao-firewall.sh admits only the
# node's other machines to the port.

FILONE_POSTGRES_PORT=5432
FILONE_REPLICATION_ROLE=replicator

# Whether this machine publishes Postgres for the node's other machines.
postgres_peer_link() {
  [ -n "${FILONE_MACHINE_DIR:-}" ] && [ -n "${POSTGRES_ADDRESS:-}" ]
}

postgres_tls_dir() {
  echo "$FILONE_CONTROL_DIR/postgres-tls"
}

# The host directory this machine's Postgres keeps its clusters in: the one the
# platform's compose.yml binds at /var/lib/postgresql. Read from compose.yml
# alone and not through project_definition, which leaves Postgres out on a
# machine that does not run it, and asks platform_includes_postgres below which
# machine that is.
postgres_host_dir() {
  local definition source
  definition="$(docker compose --project-directory "$FILONE_NODE_DIR/platform" -p filone-platform \
    -f "$FILONE_NODE_DIR/platform/compose.yml" config --no-interpolate --format json)" ||
    die "could not read nodes/$FILONE_NODE/platform/compose.yml"
  source="$(python3 -c '
import json, sys

for volume in json.load(sys.stdin)["services"].get("postgres", {}).get("volumes", []):
    if volume.get("target") == "/var/lib/postgresql":
        print(volume["source"])
' <<<"$definition")"
  [ -n "$source" ] || die "Postgres binds no host directory at /var/lib/postgresql"
  printf '%s\n' "$source"
}

# The data directory of this machine's Postgres cluster, which the image keeps
# under <major>/docker in that directory.
postgres_cluster_dir() {
  local source
  source="$(postgres_host_dir)" || exit 1
  shopt -s nullglob
  local versions=("$source"/*/docker/PG_VERSION)
  shopt -u nullglob
  [ "${#versions[@]}" -eq 1 ] ||
    die "expected one Postgres cluster under $source, found ${#versions[@]}"
  dirname "${versions[0]}"
}

# The file seed-postgres-standby.sh keeps beside the cluster while its base
# backup runs. pg_basebackup writes standby.signal before it has flushed the
# copy to disk, so the signal alone does not say that the copy is whole: a
# machine that lost power meanwhile holds the signal over files cut short.
postgres_seed_marker() {
  local source
  source="$(postgres_host_dir)" || exit 1
  printf '%s/seed-in-progress\n' "$source"
}

# Whether this machine's Postgres cluster is a standby's: it holds
# standby.signal, which a base backup taken for a standby writes and a
# promotion removes, and no base backup into it was cut short. False without a
# cluster.
postgres_cluster_is_standby() {
  local cluster marker
  cluster="$(postgres_cluster_dir 2>/dev/null)" || return 1
  [ -e "$cluster/standby.signal" ] || return 1
  marker="$(postgres_seed_marker 2>/dev/null)" || return 1
  [ ! -e "$marker" ]
}

# Whether the platform project on this machine includes Postgres. Without the
# runtime role, every machine that runs Postgres, as before. With it, the
# machine that holds the active role, and a machine whose cluster is a
# standby's. Any other machine has an empty directory, where the image would
# initialise a second, unrelated primary, or the cluster of a primary that was
# replaced, and a deploy starts neither.
#
# This decides what a deploy starts. Docker still starts a container that ran
# before a reboot; a gate for that comes with promotion (sc-1545).
platform_includes_postgres() {
  machine_runs_postgres || return 1
  ! is_active_role_enforced || machine_is_active || postgres_cluster_is_standby
}

# Have the running Postgres read its configuration files again: pg_hba.conf,
# and the key and certificate. By signal, which needs no connection, so it
# works while Postgres is starting or has none to spare. Sent from inside the
# container, to the postmaster postmaster.pid names: Docker takes any
# `docker kill` for a stop by hand, and restart: unless-stopped then leaves a
# Postgres that crashes down. Fails when the signal cannot be sent; a file
# Postgres then refuses is in Postgres's own log. Does nothing when Postgres is
# not running, since it reads them all when it starts.
reload_postgres() {
  local container
  container="$(postgres_container)" || return 1
  [ -n "$container" ] || return 0
  # shellcheck disable=SC2016 # expanded in the container, where PGDATA is set
  postgres_docker exec "$container" sh -c 'kill -HUP "$(head -n 1 "$PGDATA/postmaster.pid")"' >/dev/null
}

# Copy this machine's key and certificate, and its peers' pins, from OpenBao's
# TLS directory into one of Postgres's own. Postgres refuses a key that its own
# user does not own, and OpenBao's is readable by OpenBao's group alone. A
# copy that changed is followed by a reload, so a rotated certificate is served
# without a restart. A marker beside the copies stays until a reload has
# succeeded, so a reload that failed is made on the next call, which finds
# nothing to copy.
install_postgres_tls() {
  postgres_peer_link || return 0
  local source target changed=0 pending
  source="$(openbao_tls_dir)"
  target="$(postgres_tls_dir)"
  pending="$target/.reload-pending"
  [ -s "$source/openbao.key" ] && [ -s "$source/openbao.crt" ] ||
    die "machines/$FILONE_MACHINE/machine.env publishes Postgres to the node's other machines,
       which serves the key and certificate of the OpenBao peer link, and $source
       holds none. Run openbao-peer-cert.sh init."
  [ -f "$source/peers.crt" ] ||
    die "$source/peers.crt is missing. Run openbao-peer-cert.sh install."

  install -d -m 0755 -o root -g root "$target"
  copy_postgres_tls_file "$source/openbao.key" "$target/server.key" 0600
  copy_postgres_tls_file "$source/openbao.crt" "$target/server.crt" 0644
  copy_postgres_tls_file "$source/peers.crt" "$target/peers.crt" 0644
  [ "$changed" -eq 0 ] || echo "  Postgres's key, certificate and peer pins copied to $target"
  [ -e "$pending" ] || return 0
  reload_postgres || die "Postgres did not reload, so it still serves the key and certificate it started with"
  rm -f "$pending"
}

# Sets the caller's `changed` when the copy differs from its source, and
# leaves the caller's `pending` marker before it copies, so a run killed after
# a copy still has its reload made by the next.
copy_postgres_tls_file() { # copy_postgres_tls_file <source> <target> <mode>
  ! cmp -s "$1" "$2" || return 0
  : >"$pending" || die "could not write $pending"
  if ! install -m "$3" -o "$FILONE_POSTGRES_UID" -g "$FILONE_POSTGRES_UID" "$1" "$2.new" ||
    ! mv "$2.new" "$2"; then
    die "could not copy $1 to $2"
  fi
  changed=1
}

# Everything Postgres needs before it is started or recreated on a machine that
# publishes it. The firewall table first: the one loaded so far may predate
# Postgres's port, which the next `up` publishes.
prepare_postgres_peer_link() {
  postgres_peer_link || return 0
  "$FILONE_CHECKOUT/scripts/host/openbao-firewall.sh" ||
    die "the nftables table that limits Postgres's published port to the node's other machines
       did not load, so the port would be open to every address"
  install_postgres_tls
}

# The replication role's password, from OpenBao, generated on the first call.
# Hex, as postgres-init needs of every password it puts in a SQL literal.
# Prints nothing on a machine that publishes no Postgres.
replication_password() {
  postgres_peer_link || return 0
  bao_has postgres replication_password ||
    bao_put_if_absent postgres replication_password "$(openssl rand -hex 32)" >&2
  bao_get postgres replication_password
}

# Admit the node's machines to replicate from this one: a pg_hba.conf line for
# each machine's POSTGRES_ADDRESS, over TLS and as the replication role only.
# This machine's own address is among them, because the standby's cluster is a
# copy of this one, pg_hba.conf included, and after a failover this machine
# replicates from it.
#
# Only on the machine that holds the active role, and after Postgres is up.
# Postgres reloads on every call, also when no line was missing, so a reload
# that failed is made by the next deploy.
#
# shortcut: a line for an address a machine no longer has is left behind; the
# firewall admits no one from it. Remove such lines here once an address
# changes.
ensure_postgres_replication_access() {
  postgres_peer_link && machine_is_active || return 0
  local env letter address lines="" container
  for env in "$FILONE_NODE_DIR"/machines/*/machine.env; do
    [ -r "$env" ] || continue
    letter="${env%/machine.env}"
    letter="${letter##*/}"
    address="$(machine_setting "$FILONE_NODE_DIR" "$letter" POSTGRES_ADDRESS)"
    [ -n "$address" ] || continue
    is_ipv4 "$address" ||
      die "POSTGRES_ADDRESS in machines/$letter/machine.env is '$address', not an IPv4 address"
    lines+="hostssl replication $FILONE_REPLICATION_ROLE $address/32 scram-sha-256"$'\n'
  done

  container="$(postgres_container)" || die "could not ask Docker for the Postgres container"
  [ -n "$container" ] || die "Postgres is not running, so its pg_hba.conf cannot be read"
  # shellcheck disable=SC2016 # expanded in the container, where PGDATA is set
  docker exec -i "$container" sh -c '
    while IFS= read -r line; do
      grep -qxF -- "$line" "$PGDATA/pg_hba.conf" ||
        printf "%s\n" "$line" >>"$PGDATA/pg_hba.conf" || exit 1
    done' <<<"${lines%$'\n'}" || die "could not edit Postgres's pg_hba.conf"
  reload_postgres ||
    die "Postgres did not reload, so the pg_hba.conf lines that admit the node's machines are not in force"
}

# --- Synchronous replication -----------------------------------------------

# postgres-sync.sh keeps the primary synchronous while its standby keeps up
# and asynchronous while it is away; its header says how. Seconds, and bytes
# of WAL:
#   SILENCE    how long the standby may be silent before the primary commits
#              without it. Commits stall for that long, plus up to two runs
#              of the five-second timer: one to see the standby's last
#              report, one to act.
#   SETTLE     how long the standby has to stay healthy before the primary
#              waits for it again, so that one that wavers does not switch the
#              primary back and forth.
#   REPLY_AGE  how long the standby's last report may stand unchanged. An idle
#              standby reports every ten seconds, so this is two missed
#              reports.
#   LAG_BYTES  how far behind a standby still counts as caught up: one WAL
#              segment.
FILONE_POSTGRES_SYNC_TIMER=filone-postgres-sync.timer
FILONE_POSTGRES_SYNC_SERVICE=filone-postgres-sync.service
FILONE_POSTGRES_SYNC_DIR=/run/fil-one/postgres-sync
FILONE_POSTGRES_SYNC_SILENCE=30
FILONE_POSTGRES_SYNC_SETTLE=30
FILONE_POSTGRES_SYNC_REPLY_AGE=20
FILONE_POSTGRES_SYNC_LAG_BYTES=$((16 * 1024 * 1024))

# The names the node's other machines replicate under, one a line:
# machine_<letter> for every machine but this one that publishes Postgres,
# which is both the application_name and the slot seed-postgres-standby.sh
# gives a standby.
postgres_peer_names() {
  local env letter
  for env in "$FILONE_NODE_DIR"/machines/*/machine.env; do
    [ -r "$env" ] || continue
    letter="${env%/machine.env}"
    letter="${letter##*/}"
    [ "$letter" != "${FILONE_MACHINE:-}" ] || continue
    [ -z "$(machine_setting "$FILONE_NODE_DIR" "$letter" POSTGRES_ADDRESS)" ] || echo "machine_$letter"
  done
}

# Whether this machine's Postgres is stopped with a synchronous standby still
# named in postgresql.auto.conf, where ALTER SYSTEM keeps it. Such a Postgres
# waits for that standby from its next start.
stopped_postgres_names_standby() {
  local container cluster
  container="$(postgres_container)" || return 1
  [ -z "$container" ] || return 1
  cluster="$(postgres_cluster_dir 2>/dev/null)" || return 1
  grep -Eq "^synchronous_standby_names *= *'[^']" "$cluster/postgresql.auto.conf" 2>/dev/null
}

# On every reconcile pass, before it deploys anything, and at the end of every
# platform deploy: enable the timer that runs postgres-sync.sh on a machine
# that publishes Postgres to its peers, and disable it on any other. Whatever
# the machine's role, and whether or not its deploys run Postgres now: a
# machine that rebooted without the active role still runs the Postgres Docker
# started, and its commits wait on a standby that is away until the watcher
# clears the setting. Before the deploys, because an apps deploy that hangs on
# such commits would otherwise keep the pass from ever reaching it. Failures
# only warn.
sync_postgres_sync_timer() {
  if ! postgres_peer_link || ! machine_runs_postgres; then
    if systemctl is-enabled --quiet "$FILONE_POSTGRES_SYNC_TIMER" 2>/dev/null; then
      # The last run below clears nothing while Postgres is stopped, and
      # succeeds. The timer stays until a run has found Postgres up.
      if stopped_postgres_names_standby; then
        echo "  $FILONE_POSTGRES_SYNC_TIMER stays enabled: Postgres is stopped and still names a standby in
           postgresql.auto.conf, which the watcher clears once Postgres is up"
        return 0
      fi
      # One last run first. On such a machine the watcher clears a setting that
      # names a standby, and nothing would clear it once the timer is gone:
      # its commits would wait for good.
      if ! systemctl start "$FILONE_POSTGRES_SYNC_SERVICE" >/dev/null; then
        echo "  WARNING: the watcher's last run failed, so synchronous_standby_names may still name a
           standby; $FILONE_POSTGRES_SYNC_TIMER stays enabled and the next pass tries again"
        return 0
      fi
      if systemctl disable --now "$FILONE_POSTGRES_SYNC_TIMER" >/dev/null; then
        echo "  $FILONE_POSTGRES_SYNC_TIMER disabled: this machine publishes no Postgres to a peer"
      else
        echo "  WARNING: could not disable $FILONE_POSTGRES_SYNC_TIMER"
      fi
    fi
    return 0
  fi
  # Enabled and running. One stopped by hand is started again: with it stopped,
  # commits wait for good on a standby that goes away.
  if systemctl is-enabled --quiet "$FILONE_POSTGRES_SYNC_TIMER" 2>/dev/null &&
    systemctl is-active --quiet "$FILONE_POSTGRES_SYNC_TIMER" 2>/dev/null; then
    return 0
  fi
  # The unit may not be on the box yet when this runs by hand, before a
  # reconcile pass has installed the checkout's units.
  sync_systemd_units
  if ! systemctl enable --now "$FILONE_POSTGRES_SYNC_TIMER" >/dev/null; then
    echo "  WARNING: could not enable $FILONE_POSTGRES_SYNC_TIMER; the next pass retries"
    return 0
  fi
  echo "  $FILONE_POSTGRES_SYNC_TIMER enabled"
}
