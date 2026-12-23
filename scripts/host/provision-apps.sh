#!/usr/bin/env bash
# Start Piri and Ingot on a new node for the first time, and check that the node
# actually works.
#
# The only script that lets a Piri create a proof set; see
# write_new_proof_set_markers in lib.sh.
#
# Runs after onboarding. Piri's first `piri init` calls the registrar for
# approval and gets a 403 for any DID that is not on the delegator's allow list,
# so running this before central has registered the node produces a crash loop
# that names nothing useful.
#
# Interactive: it asks for the secrets only the apps read, the ones OpenBao
# does not hold yet. Safe to re-run, because a stored secret is kept and not
# asked for again.
set -euo pipefail

# SC2154: INGOT_DID and INGOT_HOSTNAME come from the node's node.env,
# which filone_init sources at run time.
# shellcheck disable=SC2154

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"

filone_init
require_postgres_machine
require_active_machine

echo "=== provision apps ($FILONE_NODE) ==="

# Stop before anything is asked for or started if node.env lacks a value the
# apps need.
require_apps_inputs

# --- 1. What onboarding was supposed to leave behind ------------------------

echo "[1/4] Checking onboarding completed"
bao_is_unsealed || die "OpenBao is sealed; run provision-platform.sh first"

piri_services="$(piri_services)"
# shellcheck disable=SC2206 # one service name per word
piris=($piri_services)

for service in "${piris[@]}"; do
  bao_has "$service" did || die "no $service DID in OpenBao; run keygen.sh"
done
bao_has ingot hilt_proof ||
  die "OpenBao has no hilt-to-ingot delegation, so onboarding has not finished.
       onboarding-request.sh prints what Forge Central needs; store-hilt-proof.sh
       installs the delegation they send back."

for service in "${piris[@]}"; do
  echo "  $service: $(piri_did "$service") (key: $(bao_get "$service" did))"
done
# Ingot has two identities: the did:web it signs as, and the key that document
# publishes. The delegation's audience is the did:web, so that one leads.
echo "  Ingot: $INGOT_DID (key: $(bao_get ingot did))"

# A Piri's data directory sits one level below its volume's mount point, and no
# deploy creates it. Here, on a new volume only: one holding anything besides
# lost+found keeps its data at the root, from before the move into the
# directory, and a new empty directory there would start Piri without it.
for service in "${piris[@]}"; do
  dir="$(piri_data_dir "$service")"
  volume="$(dirname "$dir")"
  [ ! -e "$dir" ] && [ "$(stat -c %m "$volume")" = "$volume" ] || continue
  [ -z "$(find "$volume" -mindepth 1 -maxdepth 1 ! -name lost+found -print -quit)" ] ||
    die "$volume holds data outside $dir; move it into $dir first"
  install -d -m 0755 "$dir"
  echo "  created $dir"
done

# --- 2. Operator-supplied secrets -------------------------------------------

# deploy-apps.sh refuses to start the apps without them.
echo "[2/4] Operator-supplied secrets"
prompt_secret external chain_rpc_token "chain.love access token"
if piri_uses_s3; then
  prompt_secret external piri_s3_access_key_id "Piri object storage access key id"
  prompt_secret external piri_s3_secret_access_key "Piri object storage secret access key"
else
  echo "  node.env names no object storage, so no object storage credentials are needed"
fi

# --- 3. Start ---------------------------------------------------------------

# True on a node where some Piri has never finished `piri init`. Mirrors the
# first two conditions of the entrypoint's skip test, read from the host so this
# needs no container. A re-init triggered by a changed base config is not a
# first setup, and does not stream.
piri_needs_init() {
  local service config
  for service in "${piris[@]}"; do
    config="$(piri_data_dir "$service")/piri-config.toml"
    [ -f "$config" ] && grep -q proof_set "$config" 2>/dev/null && continue
    return 0
  done
  return 1
}

# Run the deploy and print the Piri container logs alongside it.
#
# `docker logs --since` by container name each pass, rather than one
# `docker logs -f`: the deploy runs `up -d --force-recreate <piri>`, which
# replaces the container, and a follower attached to the old container ID exits
# silently at that moment. A fresh call per pass resolves whatever container is
# current.
run_deploy_streaming_piri_log() {
  # Job control, so the deploy leads a process group of its own and the trap
  # below can signal everything it started. Ctrl+C reaches only the foreground
  # group, which is this script; unforwarded, the deploy runs on orphaned and
  # keeps the deploy lock that its children inherited.
  set -m
  # </dev/null because bao_get runs `docker exec -i`, and a background process
  # that reads the terminal takes SIGTTIN and stops.
  "$SCRIPT_DIR/deploy-apps.sh" </dev/null &
  local deploy_pid=$!
  set +m
  # SC2064: expanding the pid now is the point; the trap must not depend on a
  # local that is out of scope by the time a signal arrives.
  # shellcheck disable=SC2064
  trap "stop_deploy $deploy_pid" INT TERM

  local since next
  since="$(date +%s)"
  while kill -0 "$deploy_pid" 2>/dev/null; do
    # Read the clock before the log, then advance to it. A boundary line printed
    # twice is better than one lost between passes.
    next="$(date +%s)"
    drain_piri_log "$since"
    since="$next"
    sleep 2
  done

  trap - INT TERM
  drain_piri_log "$since"
  wait "$deploy_pid" || die "deploy-apps.sh failed"
}

# Take the deploy down on Ctrl+C. Signals the group rather than the pid: the
# deploy lock lives on an open file description that every child inherited, and
# one surviving `sleep` holds it for the full hour the next run will wait.
stop_deploy() {
  local deploy_pid="$1"
  echo
  echo "  interrupted; stopping the deploy"
  kill -TERM -- "-$deploy_pid" 2>/dev/null || true
  wait "$deploy_pid" 2>/dev/null || true
  kill -KILL -- "-$deploy_pid" 2>/dev/null || true
  die "interrupted while deploying. Piri may be mid-restart; rerun this script."
}

# Guarded on the container existing: on a first provision the poll starts before
# compose has created it, and `docker logs` on a missing container is an error
# per pass.
#
# Best-effort past that guard. The deploy runs `up -d --force-recreate <piri>`,
# so the container can go away between the check and the read, and under
# `set -euo pipefail` that one expected error would abort provisioning while the
# deploy keeps running and keeps the deploy lock. The next pass reads whatever
# container is current.
drain_piri_log() {
  local service
  for service in "${piris[@]}"; do
    container_exists "filone-$service" || continue
    docker logs --since "$1" "filone-$service" 2>&1 | sed "s/^/  $service | /" || true
  done
}

echo "[3/4] Starting"
# The one step provisioning adds to the ordinary deploy path: permission for a
# Piri with no config to create its proof set. Every other start, from
# deploy-apps.sh, reconcile or a standby after a failover, runs init with
# --require-existing-proof-set and cannot. A first init that fails keeps its
# marker, so rerunning this script retries.
write_new_proof_set_markers "${piris[@]}"
if piri_needs_init; then
  # `piri init` registers the provider and creates the proof set, waiting on both
  # transactions. That wait is minutes long and every sign of it living or being
  # stuck is in Piri's log, which nothing else here would show.
  echo "  first Piri start; the Piri logs follow, each prefixed with its service name"
  run_deploy_streaming_piri_log
else
  "$SCRIPT_DIR/deploy-apps.sh"
fi

# --- 4. Acceptance ----------------------------------------------------------

echo "[4/4] Acceptance checks"

check() {
  local description="$1"
  shift
  if "$@" >/dev/null 2>&1; then
    echo "  ok    $description"
  else
    echo "  FAIL  $description"
    return 1
  fi
}

failures=0

# "Unsealed" on its own proves nothing about now: OpenBao unseals at startup and
# stays unsealed even after central becomes unreachable. Restarting it is the
# only check that exercises the transit path, and it is the same path a reboot
# or an image bump will take.
seal_roundtrip() {
  docker restart "$FILONE_BAO_CONTAINER" >/dev/null
  for _ in $(seq 1 30); do
    bao_is_unsealed && return 0
    sleep 2
  done
  return 1
}

check "OpenBao restarts and unseals against central" seal_roundtrip ||
  failures=$((failures + 1))

for service in "${piris[@]}"; do
  check "$service answers /readyz" \
    docker exec "filone-$service" wget -q -O - http://localhost:3000/readyz ||
    failures=$((failures + 1))
done

check "Ingot answers /health" \
  docker exec filone-ingot curl -sf http://localhost:9000/health ||
  failures=$((failures + 1))

for service in "${piris[@]}"; do
  url="$(piri_public_url "$service")"
  check "Caddy serves $url with an issued certificate" \
    curl -sf --max-time 20 "$url/readyz" ||
    failures=$((failures + 1))
  check "Caddy serves the node status document at $url" \
    curl -sf --max-time 20 "$url/.well-known/filone-node-status.json" ||
    failures=$((failures + 1))
done

check "Caddy serves $INGOT_HOSTNAME with an issued certificate" \
  curl -sf --max-time 20 "https://$INGOT_HOSTNAME/health" ||
  failures=$((failures + 1))

if [ "$failures" -gt 0 ]; then
  die "$failures acceptance check(s) failed. The node is running but not finished;
       docs/RUNBOOK.md has what each check means when it fails."
fi

# Bootstrap installs the units too, but a node bootstrapped from a revision that
# did not have them yet, or one whose checkout has moved since, reaches this
# point with nothing in /etc/systemd/system for the operator to enable. Only the
# reconcile timer would install them, and it cannot run until it exists.
echo
echo "Installing the systemd units"
sync_systemd_units

echo
echo "=== node provisioned ==="
echo "Last step, the timers:"
echo "  systemctl enable --now filone-reconcile.timer"
echo "  systemctl enable --now filone-seal-token-renew.timer"
# The same test as the unit's ConditionPathExists: a node with a ZFS pool.
if [ -d /proc/spl/kstat/zfs ]; then
  echo "  systemctl enable --now filone-pool-health.timer"
fi
