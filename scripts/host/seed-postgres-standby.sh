#!/usr/bin/env bash
# Make this machine's Postgres a standby of another machine's: copy that
# machine's cluster and start Postgres on the copy, streaming from it.
#
# For a machine of a node under the runtime role (FILONE_ACTIVE_ROLE=true) that
# does not hold the active role and has no Postgres cluster yet. Run as root on
# that machine, with the primary up. It reads from the primary and changes
# nothing there but a replication slot.
#
# It refuses, changing nothing, unless this machine is under the runtime role
# and without the active role, both machines publish Postgres on the peer link,
# and this machine's Postgres directory exists and holds either nothing, with
# no Postgres running, or a standby's cluster. The directory is the one the platform's compose.yml binds at
# /var/lib/postgresql; create it on the volume that is to hold the cluster. A
# cluster that is there already is never moved or deleted: bringing back a
# machine that was the primary is not this script's job. Then, in order:
#   1. Loads the peer firewall table and copies this machine's key and its
#      peers' pins for Postgres.
#   2. Takes a base backup of the primary's cluster with pg_basebackup, over
#      TLS, trusting only the certificate the primary committed. The backup
#      writes standby.signal and the connection back to the primary, and holds
#      the replication slot machine_<this machine's letter>, which it creates
#      unless the primary has it already. A slot that fell behind its cap is
#      dropped first.
#   3. Runs deploy-platform.sh, which starts Postgres now that its cluster is a
#      standby's, and waits until it streams from the primary.
#
# Safe to re-run. A base backup that failed by itself leaves no data behind, so
# the next run takes it again; one that was killed, or cut short by a power
# loss, leaves a partial copy under the seed-in-progress file this script
# keeps beside it meanwhile, and the next run refuses it until the directory is
# emptied. A machine that is seeded already goes straight to step 3, whether or
# not its Postgres runs.
#
# The replication role's password is written to postgresql.auto.conf in the
# cluster, which only Postgres's user can read.
#
# Usage:
#   scripts/host/seed-postgres-standby.sh <letter of the machine to replicate from>
#
# On staging/eu-central-3's machine b:
#   scripts/host/seed-postgres-standby.sh a
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

case "${1:-}" in
  -h | --help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 0
    ;;
esac
[ "$#" -eq 1 ] || die "pass the letter of the machine to replicate from, such as a"
[[ "$1" =~ ^[a-z]$ ]] || die "the machine to replicate from is '$1'; pass its letter, such as a"
primary="$1"
[ "$(id -u)" -eq 0 ] || die "must run as root"

filone_init

# The Postgres image this machine runs: the node's pin, or the machine's own
# during a rolling upgrade. Read from the env files, because the platform
# project leaves Postgres out on a machine that is not seeded yet.
postgres_image() {
  local file value image=""
  for file in "$FILONE_NODE_DIR/platform/versions.env" "$FILONE_MACHINE_DIR/platform-versions.env"; do
    [ -r "$file" ] || continue
    value="$(sed -n 's/^POSTGRES_IMAGE=//p' "$file" | tail -n 1)"
    [ -z "$value" ] || image="$value"
  done
  [ -n "$image" ] || die "nodes/$FILONE_NODE/platform/versions.env pins no POSTGRES_IMAGE"
  printf '%s' "$image"
}

# --- Refusals ----------------------------------------------------------------

is_active_role_enforced ||
  die "FILONE_ACTIVE_ROLE is not true in /etc/fil-one/node.conf. Without it a machine that runs
       Postgres runs the apps too, and a standby must not."
machine_runs_postgres ||
  die "FILONE_POSTGRES=false in /etc/fil-one/node.conf keeps Postgres off this machine. Remove the line."
[ "$primary" != "$FILONE_MACHINE" ] || die "this is machine $primary; name the machine to replicate from"
postgres_peer_link ||
  die "machines/$FILONE_MACHINE/machine.env sets no POSTGRES_ADDRESS, so this machine is not on the
       Postgres peer link"
primary_address="$(machine_setting "$FILONE_NODE_DIR" "$primary" POSTGRES_ADDRESS)"
[ -n "$primary_address" ] ||
  die "machines/$primary/machine.env sets no POSTGRES_ADDRESS, so machine $primary publishes no Postgres"
is_ipv4 "$primary_address" ||
  die "POSTGRES_ADDRESS in machines/$primary/machine.env is '$primary_address', not an IPv4 address"

host_dir="$(postgres_host_dir)"
[ -d "$host_dir" ] ||
  die "$host_dir does not exist. It is where the platform's compose.yml keeps Postgres's
       cluster; create it on the volume that is to hold the cluster."

echo "=== seed Postgres on machine $FILONE_MACHINE from machine $primary ($FILONE_NODE) ==="
# Held to the end, so no reconcile pass deploys the platform halfway. Taken
# before the machine's state is read: the wait can be long, and a deploy or
# another seed that ran meanwhile changes what the refusals below would find.
take_deploy_lock

! machine_is_active ||
  die "this machine holds the active role, so its Postgres is the node's primary"
container="$(postgres_container)" || die "could not ask Docker for the Postgres container"

marker="$(postgres_seed_marker)"
# What the directory holds besides the marker. -H: the directory may be a link
# to the volume that holds the cluster.
leftover="$(find -H "$host_dir" -mindepth 1 ! -type d ! -path "$marker" -print -quit)"

seeded=0
if postgres_cluster_is_standby; then
  seeded=1
elif [ -n "$container" ]; then
  die "Postgres is running on this machine, on a cluster that is not a standby's. A standby is
       seeded before its first start."
elif [ -n "$leftover" ] && [ -e "$marker" ]; then
  die "$host_dir holds a base backup that did not finish: $marker is still there, so
       the copy may be cut short and Postgres must not start on it. Nothing was changed. This script
       never moves or deletes a cluster: empty the directory and run this again."
elif [ -n "$leftover" ]; then
  die "$host_dir holds data that is not a standby's cluster. Nothing was changed.
       This script never moves or deletes a cluster. If the data is what a base backup
       that was killed left behind, empty the directory and run this again."
fi

echo "[1/3] The peer link"
prepare_postgres_peer_link

echo "[2/3] The base backup"
if [ "$seeded" -eq 1 ]; then
  echo "  $host_dir holds a standby's cluster already"
else
  image="$(postgres_image)"
  slot="machine_$FILONE_MACHINE"
  conninfo="host=$primary_address port=$FILONE_POSTGRES_PORT user=$FILONE_REPLICATION_ROLE"
  conninfo+=" sslmode=verify-ca sslrootcert=/etc/postgres-tls/peers.crt"
  # In the environment and never an argument, which every user on the box can
  # read.
  PGPASSWORD="$(bao_get postgres replication_password)"
  export PGPASSWORD
  # --network host: the connection has to come from this machine's own
  # address, which the primary's firewall and pg_hba.conf admit.
  seed_run=(docker run --rm --network host -e PGPASSWORD
    -v "$(postgres_tls_dir):/etc/postgres-tls:ro")

  # A slot left by an earlier seed is used again: Postgres refuses to create
  # one that exists. The answer is the slot's type and its position, both
  # empty when there is none. A slot whose standby stayed away past
  # max_slot_wal_keep_size keeps its type and loses its position: no standby
  # can use it again, so it is dropped and created anew.
  replication_psql=("${seed_run[@]}" --user "$FILONE_POSTGRES_UID:$FILONE_POSTGRES_UID" "$image"
    psql -X -qAt "$conninfo replication=1")
  slot_state="$("${replication_psql[@]}" -c "READ_REPLICATION_SLOT $slot")" ||
    die "could not ask machine $primary for the replication slot $slot. Is its Postgres up, with
       the replication role and this machine's pg_hba.conf line? Its last platform deploy adds both."
  create_slot=(-C)
  case "$slot_state" in
    "physical||"*)
      echo "  the primary's slot $slot fell behind its cap and is lost; dropping it"
      "${replication_psql[@]}" -c "DROP_REPLICATION_SLOT $slot" >/dev/null ||
        die "could not drop the lost replication slot $slot on machine $primary"
      ;;
    physical\|*)
      echo "  the primary has the slot $slot already"
      create_slot=()
      ;;
  esac

  # pg_basebackup writes standby.signal before it has flushed its copy to disk.
  # The marker is on disk first and stays until pg_basebackup has returned, so
  # a copy cut short is never taken for a standby's cluster, by the next run of
  # this script or by a deploy.
  { : >"$marker" && sync -f "$marker"; } || die "could not write $marker"

  # As root, to create the cluster's parent directory, which the image's own
  # entrypoint would; then as Postgres's user. PGDATA is the image's. The
  # image's sh is dash, so the script keeps to POSIX. --init, because
  # pg_basebackup would be the container's first process, which ignores an
  # interrupt.
  # shellcheck disable=SC2016 # expanded in the container
  "${seed_run[@]}" --init -v "$host_dir:/var/lib/postgresql" "$image" sh -c '
    set -eu
    install -d -m 0755 -o postgres -g postgres "$(dirname "$PGDATA")"
    umask 077
    conninfo="$1"
    shift
    exec gosu postgres pg_basebackup -d "$conninfo" -D "$PGDATA" -R -X stream -c fast "$@"
  ' seed "$conninfo application_name=$slot" ${create_slot[@]+"${create_slot[@]}"} -S "$slot" || {
    # With nothing copied there is nothing the marker has to guard.
    [ -n "$(find -H "$host_dir" -mindepth 1 ! -type d ! -path "$marker" -print -quit)" ] || rm -f "$marker"
    die "the base backup from machine $primary failed. pg_basebackup removes what it copied when it
       fails by itself, so this script can run again. One that was killed leaves its copy in
       $host_dir, which the next run refuses until the directory is emptied."
  }
  unset PGPASSWORD
  { rm -f "$marker" && sync -f "$host_dir"; } || die "could not remove $marker"
  postgres_cluster_is_standby ||
    die "the base backup left no standby.signal under $host_dir, so Postgres would start as a second
       primary on it. Nothing was started. Remove the copy before the next run."
  echo "  copied machine $primary's cluster to $host_dir"
fi

echo "[3/3] The platform"
"$FILONE_CHECKOUT/scripts/host/deploy-platform.sh" ||
  die "the platform deploy failed. The copy is in place: run this script again once the deploy
       passes, and it starts from here."

receiver=""
for _ in $(seq 30); do
  container="$(postgres_container)" || container=""
  if [ -n "$container" ]; then
    receiver="$(docker exec "$container" psql -X -U admin -d admin -qAt \
      -c 'SELECT status FROM pg_stat_wal_receiver' 2>/dev/null || true)"
  fi
  [ "$receiver" != streaming ] || break
  sleep 2
done
[ "$receiver" = streaming ] ||
  die "Postgres on this machine is not streaming from machine $primary after a minute
       (receiver: ${receiver:-none}). 'docker logs ${container:-filone-platform-postgres-1}' says why."
echo "=== machine $FILONE_MACHINE's Postgres is a standby, streaming from machine $primary ==="
