#!/usr/bin/env bash
# Bring the platform project to what the checkout says it should be.
#
# Runs on the node, as root, from the reconcile timer or by hand. Idempotent: a
# run that changes nothing pulls, finds every rendered file identical and every
# container already correct, stamps success and leaves Piri and Ingot alone.
#
# A run that does have something to apply goes through Piri's proving gate first
# and stops both apps while it works. Postgres and Caddy are underneath them, so
# recreating either one under a running Piri is the same missed proof an apps
# deploy is careful to avoid.
#
# It does not initialise OpenBao and does not create any secret. Everything it
# renders has to be in OpenBao already, which is provision-platform.sh's job.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"

filone_init

# Reconcile resets the checkout under whatever is running, so a hand-started
# deploy waits for it rather than reading half of one revision and half of the
# next. A deploy reconcile started itself already holds this.
take_deploy_lock

echo "=== deploy platform ($FILONE_NODE) ==="

# Every platform secret is in OpenBao, and Docker refuses to start OpenBao while
# its gate is closed.
openbao_may_run ||
  die "this machine is idle: its OpenBao may not start without the active role.
       'active-role.sh status' says why."
ensure_openbao_gate

# Before anything is started or stopped. On staging until its move to
# PostgreSQL 18 is done, and nowhere else; lib.sh says why.
require_reset_for_postgres_18

if node_ships_telemetry; then
  require_configured GRAFANA_LOGS_URL PLACEHOLDER
  require_configured GRAFANA_METRICS_URL PLACEHOLDER
  require_configured GRAFANA_TRACES_URL PLACEHOLDER
  require_configured GRAFANA_LOGS_USER 000000
  require_configured GRAFANA_METRICS_USER 000000
  require_configured GRAFANA_TRACES_USER 000000
fi

create_volume_dirs platform

echo "[1/7] Reading secrets"
write_openbao_env

# Start OpenBao first and on its own. Everything below reads from it, and a
# naive `up -d` would start Postgres with an unrendered password.
#
# --no-recreate: this only has to make sure OpenBao is running. A new image, a
# rotated seal token or an edited bao.hcl is applied further down, inside the
# gate, like every other platform change. Without the flag a new image would
# recreate the root of trust here, under a running Ingot, and then once more in
# the gated pass because the recorded hash still differs.
#
# On a machine on the peer link, OpenBao needs its key, its certificate and the
# firewall table in front of its published ports, whether it starts here or is
# recreated further down. Checked here, before either, and before the gate
# stops anything.
require_openbao_peer_link_ready
# The same for a Postgres that the node's other machines replicate from: its
# firewall table and its copy of the key, before anything below starts it.
! machine_runs_postgres || prepare_postgres_peer_link
compose_platform up -d --no-recreate openbao

if ! bao_is_unsealed; then
  # Give the transit handshake a moment on a cold start before calling it.
  sleep 10
fi
bao_is_unsealed || die "OpenBao is sealed. Either the seal token is revoked or expired, or the transit key
       named in platform/config/openbao/bao.hcl does not exist on the central
       OpenBao yet. 'docker logs filone-openbao' says which."

# Also renewed on every reconcile pass, so this one is for the operator running
# this script by hand on a node that has been quiet.
renew_bao_token
# Only where Ingot runs. A machine without apps would renew it through the
# node's other OpenBao, and fail whenever that one is down.
! machine_is_active || renew_ingot_regionkey_token

# The template of a node whose machines differ names every secret any of them
# reads. A machine renders the ones it does not read empty, and no service it
# runs interpolates them.
if machine_runs_postgres; then
  POSTGRES_ADMIN_PASSWORD="$(bao_get postgres admin_password)"
  PIRI_POSTGRES_PASSWORD="$(bao_get postgres piri_password)"
  INGOT_POSTGRES_PASSWORD="$(bao_get postgres ingot_password)"
  # Empty on a machine that publishes no Postgres, whose template has no line
  # for it.
  REPLICATION_POSTGRES_PASSWORD="$(replication_password)"
else
  POSTGRES_ADMIN_PASSWORD="" PIRI_POSTGRES_PASSWORD="" INGOT_POSTGRES_PASSWORD=""
  REPLICATION_POSTGRES_PASSWORD=""
fi
export POSTGRES_ADMIN_PASSWORD PIRI_POSTGRES_PASSWORD INGOT_POSTGRES_PASSWORD
export REPLICATION_POSTGRES_PASSWORD

# Only where Alloy runs in this project. A node whose host ships its telemetry
# has no such secret.
if node_ships_telemetry; then
  GRAFANA_PUSH_TOKEN="$(bao_get external grafana_push_token)"
else
  GRAFANA_PUSH_TOKEN=""
fi
export GRAFANA_PUSH_TOKEN

echo "[2/7] Rendering secrets"
# Its changed/unchanged answer is not needed here. Everything in platform.env
# reaches a container through that service's environment, so a re-rendered
# value shows up in the per-service hashes below.
render_template \
  "$FILONE_NODE_DIR/platform/templates/platform.env.tpl" \
  "$FILONE_SECRETS_DIR/platform.env" || true

# The WAL archive's config and the WAL-G version archive_command runs, rendered
# before anything below restarts Postgres, so that a Postgres started with
# archiving on finds them. Only on a node that archives, and never stops the
# deploy: without them Postgres runs and archiving fails, which alerts.
refresh_walg_config

echo "[3/7] Pulling images"
# Before the gate, not after. Pulling can take minutes, and doing it inside the
# safe window would spend the window on a download.
compose_platform pull --quiet

echo "[4/7] Deciding what changed"
# Per service, as deploy-apps.sh does, so that an edit to the Caddyfile
# recreates Caddy and leaves OpenBao and Postgres running. One hash for the
# whole project would have to recreate the whole project to be sure the edit
# applied.
changed_services=()
declare -A platform_service_hash=()

# Take a service reloaded in place off the list of services to recreate.
drop_changed_service() {
  local i
  for i in "${!changed_services[@]}"; do
    [ "${changed_services[$i]}" != "$1" ] || unset 'changed_services[i]'
  done
  changed_services=("${changed_services[@]}")
}
for service in $(compose_platform config --services); do
  service_changed=0
  mark service_changed image_differs compose_platform "$service"
  platform_service_hash[$service]="$(compose_config_hash compose_platform "$service")"
  mark service_changed config_changed "platform-$service" "${platform_service_hash[$service]}"
  if [ "$service_changed" -eq 1 ]; then changed_services+=("$service"); fi
done

if [ "${#changed_services[@]}" -gt 0 ]; then
  echo "  changed: ${changed_services[*]}"
else
  echo "  nothing changed"
fi

# A change to the Caddyfile alone, such as the site block for a new Piri, is
# reloaded into the running Caddy: no restart, so no gate and no stopped apps.
# Any other Caddy change still recreates it below, behind the gate.
if [[ " ${changed_services[*]} " == *" caddy "* ]] && caddy_only_caddyfile_changed; then
  echo "  caddy: only the Caddyfile changed; reloading it in place"
  reload_caddy
  drop_changed_service caddy
fi

# The same for a change to Alloy's config file alone, such as a new relabel
# rule. A config Alloy refuses fails this deploy rather than falling back to the
# recreate: a recreate would stop the apps only to start an Alloy that refuses
# the same file and restarts in a loop with no telemetry at all, while the
# refused reload leaves the old config running and shipping. The rest of the
# platform still deploys; the failure is reported after it, with Alloy's hash
# left unrecorded so the next pass tries the reload again.
alloy_reload_failed=0
if [[ " ${changed_services[*]} " == *" alloy "* ]] && alloy_only_config_changed; then
  echo "  alloy: only its config file changed; reloading it in place"
  if ! reload_alloy; then
    alloy_reload_failed=1
    unset 'platform_service_hash[alloy]'
  fi
  drop_changed_service alloy
fi

# --- Applying ----------------------------------------------------------------

# Anything below that exits non-zero leaves Piri and Ingot down, so bring them
# back rather than waiting for the next reconcile pass to notice. Cleared before
# the restart so a failure inside the handler cannot loop.
apps_stopped=0
restore_apps() {
  local status=$?
  if [ "$status" -eq 0 ] || [ "$apps_stopped" -eq 0 ]; then
    return 0
  fi
  apps_stopped=0
  echo "platform deploy failed; bringing Piri and Ingot back up" >&2
  start_apps || true
}
trap restore_apps EXIT

echo "[5/7] Applying"
if [ "${#changed_services[@]}" -gt 0 ] && ! machine_is_active; then
  # No Piri or Ingot runs here, so there is no proving window to wait for and
  # nothing to stop.
  compose_platform up -d --force-recreate "${changed_services[@]}"
elif [ "${#changed_services[@]}" -gt 0 ]; then
  echo "  waiting for a safe restart window"
  # Every Piri at once: stop_apps takes all of them down together, so all of
  # them have to be clear of a challenge window in the same moment.
  piri_containers="$(piri_containers)"
  if [ -n "$piri_containers" ]; then
    # shellcheck disable=SC2086 # one service name per word
    "$SCRIPT_DIR/pdp-gate.sh" ${piri_containers//filone-/}
  fi
  if stop_apps; then apps_stopped=1; fi
  # --force-recreate because most of what changes here is the *content* of a
  # bind-mounted file: the Caddyfile, the Alloy config, bao.hcl. Compose decides
  # recreation from the service definition, which those leave untouched, so a
  # plain `up -d` would report success and leave the old process serving the
  # old file. Only the listed services are forced; a dependency such as
  # Postgres under postgres-init is recreated only if its own definition
  # differs. OpenBao is in the list like any other service: the early start
  # above never recreates it, so this is where its changes land. Never run
  # this without service names: that recreates everything.
  compose_platform up -d --force-recreate "${changed_services[@]}"
fi
# Create a service added to compose.yml and remove one deleted from it, without
# recreating anything else: whether a service restarts was decided, and gated,
# further up. --no-recreate is the guarantee that goes with skipping the gate:
# having decided nothing changed, this must not recreate Postgres out from under
# a Piri that is mid-proof on the strength of something the checks above missed.
# Removing a deleted service is not gated. The only platform service one would
# delete under running apps is Alloy, which they do not depend on.
compose_platform up -d --no-recreate --remove-orphans

echo "[6/7] Health"
wait_healthy compose_platform 300
# Healthy means unsealed. A recreated OpenBao next to a peer is active only once
# it has won its election, and Ingot cannot read from it until then.
if openbao_peer_link && [[ " ${changed_services[*]} " == *" openbao "* ]]; then
  wait_for_bao_active || die "OpenBao is unsealed and has not become active within 90 seconds.
       'docker logs filone-openbao' and 'bao operator raft list-peers' say why."
fi

echo "[7/7] Piri and Ingot"
if [ "$apps_stopped" -eq 1 ]; then
  start_apps
  apps_stopped=0
  # What they should be running is deploy-apps.sh's business. This only has to
  # know that the two it took down came back on the platform it rebuilt.
  # Bucket Intelligence is left out: an unhealthy engine must not fail this
  # deploy, which would leave the platform unrecorded and take the gate again
  # on every pass.
  # Only the ones it stopped and started again: a Piri that was already down
  # stays down, and must not fail this deploy.
  # shellcheck disable=SC2086 # one service name per word
  wait_healthy compose_apps 420 ${FILONE_STOPPED_APPS//filone-/}
else
  echo "  left running"
fi

trap - EXIT

# Only now, with the apps back up. Recording the hashes any earlier would make a
# run that left them down look like an up-to-date one on the next pass, and the
# next pass would then skip the gate, skip the restart and print "left running"
# over two stopped containers.
for service in "${!platform_service_hash[@]}"; do
  config_hash_record "platform-$service" "${platform_service_hash[$service]}"
done
# What caddy_only_caddyfile_changed compares the next run's definition against.
if [ -n "${platform_service_hash[caddy]:-}" ]; then
  config_hash_record platform-caddy-definition \
    "$(compose_config_hash compose_platform caddy definition)"
fi
# And what alloy_only_config_changed compares against.
if [ -n "${platform_service_hash[alloy]:-}" ]; then
  config_hash_record platform-alloy-definition \
    "$(compose_config_hash compose_platform alloy definition)"
fi
# The project-wide record the per-service ones replaced.
rm -f "$FILONE_STATE_DIR/platform.sha256"

# After everything else has deployed and recorded, so a config Alloy refuses
# holds back no other platform change. No success stamp: the platform and
# reconcile stamps go stale, which is what pages for it.
[ "$alloy_reload_failed" -eq 0 ] ||
  die "Alloy refused its new config and keeps running the old one; its answer is above"

# The pg_hba.conf lines that let the node's machines replicate from this
# Postgres, and a reload to put them in force. With the apps back and the
# hashes recorded, so a failure here stops no app and recreates nothing on the
# next pass, which adds what is missing and reloads again. No success stamp
# then, as above.
! machine_runs_postgres || ensure_postgres_replication_access

stamp_deploy_success platform
request_openbao_snapshot
# WAL-G's config again, now that Postgres is up: a cluster this deploy
# initialised, as in a reset, has a system identifier the render before the
# restart could not know, and archives nothing until it has a config of its own.
# Here rather than before the apps start, to keep its OpenBao reads out of the
# time they are stopped; a deploy that fails first leaves it to the next
# reconcile pass.
refresh_walg_config
sync_postgres_backups
sync_postgres_sync_timer
echo "=== platform deploy complete ==="
