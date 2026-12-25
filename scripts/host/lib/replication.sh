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
