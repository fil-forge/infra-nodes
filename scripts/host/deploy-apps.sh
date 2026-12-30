#!/usr/bin/env bash
# Bring the Piris and Ingot to what the checkout says they should be, then hand
# Bucket Intelligence to deploy-rag.sh and the import service to
# deploy-import.sh on a node that runs them.
#
# Runs on the node, as root, from the reconcile timer or by hand. Nothing here
# restarts a Piri without first waiting for its proving window, because a
# restart in the wrong minute is a missed proof. The Piris restart one at a
# time, each behind its own gate, so the others keep serving meanwhile. A Piri
# removed from compose.yml is stopped behind its gate too. A platform deploy that
# has something to apply waits on the same gate and stops Ingot and every Piri
# while it works.
#
# A Piri that does not come up healthy keeps only itself down: the other Piris
# and Ingot are still started, and the deploy fails at the end without recording
# that Piri, so the next pass tries it again. A Piri that did come up healthy is
# recorded at once, so a pass that retries a failed deploy leaves it running.
#
# Idempotent. A run that changes nothing renders identical files, finds the
# running images already correct, restarts nothing and never touches the gate.
set -euo pipefail

# SC2154: PAYER_ADDRESS comes from the node's node.env, which filone_init
# sources at run time.
# shellcheck disable=SC2154

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

SCRIPT_DIR="$(dirname "$(readlink -f "$0")")"

filone_init
require_postgres_machine
require_active_machine

# Reconcile resets the checkout under whatever is running, so a hand-started
# deploy waits for it rather than reading half of one revision and half of the
# next. A deploy reconcile started itself already holds this.
take_deploy_lock

echo "=== deploy apps ($FILONE_NODE) ==="

bao_is_unsealed || die "OpenBao is sealed; run deploy-platform.sh first"

[ "$PAYER_ADDRESS" != "0x0000000000000000000000000000000000000000" ] ||
  die "PAYER_ADDRESS in nodes/$FILONE_NODE/node.env is still the placeholder.
       Read the real address from central's $STAGE stage (docs/RUNBOOK.md says how) and commit it."

require_apps_inputs

# Values a new node's node.env may still hold at a placeholder. Each reaches
# Piri's config or its on-chain registration, where a wrong one fails far from
# here. Every committed node carries real values, which pass.
require_configured PDP_VERIFIER_ADDRESS 0x0000000000000000000000000000000000000000
require_configured FWSS_VIEW_ADDRESS 0x0000000000000000000000000000000000000000
require_configured LOTUS_RPC_URL PLACEHOLDER
require_configured OPERATOR_EMAIL PLACEHOLDER

require_apps_secrets

piri_services="$(piri_services)"
# A Piri whose volume is not mounted is left out of this deploy, and the rest go
# ahead. Docker would refuse to start it anyway; the run fails at the end, so
# the next reconcile pass tries again.
piris=()
unmounted_piris=()
for service in $piri_services; do
  if is_mounted "$(piri_data_dir "$service")"; then
    piris+=("$service")
  else
    echo "WARNING: $service's volume is not mounted; leaving it stopped" >&2
    unmounted_piris+=("$service")
  fi
done
declare -A piri_changed
for service in "${piris[@]}"; do piri_changed[$service]=0; done
# A change every Piri sees: the base config and the env file they share.
piris_changed=0
ingot_changed=0

# Every service but Bucket Intelligence's two and the import service, which
# deploy-rag.sh and deploy-import.sh deploy once these are deployed and
# recorded, so nothing about them can fail this deploy.
core_services="$(apps_core_services)"
for service in "${unmounted_piris[@]}"; do
  core_services="$(grep -vxF "$service" <<<"$core_services" || true)"
done

# rag-embed's too, though deploy-rag.sh starts it: it runs after this script.
create_volume_dirs apps

# --- 1. Render --------------------------------------------------------------

echo "[1/5] Rendering configuration and keys"

# Every read lands in its own assignment before the value is used. bao_get dies
# on a missing or empty secret, and a die inside the command substitution of a
# `mark ... write_secret_file "$(bao_get ...)"` only kills that subshell: bash
# takes the status of the outer call, and the deploy carries on and overwrites a
# valid key with nothing.
#
# The trailing newline on the PEM is deliberate: OpenBao returns the value
# without one and a PEM whose END line runs into EOF is not reliably decodable.
#
# A changed file also forgets the recorded hash of each Piri that reads it. This
# run may end before it recreates that Piri, and the next one finds the file
# already written.
forget_every_piri=()
for service in $piri_services; do
  forget_every_piri+=(forget_hash_on_change "apps-$service")
done
for service in "${piris[@]}"; do
  changed=0
  identity_pem="$(bao_get "$service" identity_pem)"
  mark changed forget_hash_on_change "apps-$service" \
    write_secret_file "$FILONE_SECRETS_DIR/$service.pem" "$identity_pem
"

  owner_wallet_key="$(bao_get "$service" owner_wallet_key)"
  owner_wallet_hex="$(piri_wallet_hex "$owner_wallet_key")"
  mark changed forget_hash_on_change "apps-$service" \
    write_secret_file "$FILONE_SECRETS_DIR/$service-owner-wallet.hex" "$owner_wallet_hex"
  piri_changed[$service]="$changed"
done
unset identity_pem owner_wallet_key owner_wallet_hex

# Piri's base config carries addresses and URLs from node.env, and on a node
# whose Piris use object storage its credentials too. Every Piri on the node
# reads the same one.
if piri_uses_s3; then
  PIRI_S3_ACCESS_KEY_ID="$(bao_get external piri_s3_access_key_id)"
  PIRI_S3_SECRET_ACCESS_KEY="$(bao_get external piri_s3_secret_access_key)"
  export PIRI_S3_ACCESS_KEY_ID PIRI_S3_SECRET_ACCESS_KEY
fi
mark piris_changed "${forget_every_piri[@]}" render_template \
  "$FILONE_NODE_DIR/apps/config/piri/piri-base-config.toml.tpl" \
  "$FILONE_SECRETS_DIR/piri-base-config.toml"

PIRI_POSTGRES_PASSWORD="$(bao_get postgres piri_password)"
export PIRI_POSTGRES_PASSWORD
CHAIN_RPC_TOKEN="$(bao_get external chain_rpc_token)"
export CHAIN_RPC_TOKEN
mark piris_changed "${forget_every_piri[@]}" render_template \
  "$FILONE_NODE_DIR/apps/templates/apps.env.tpl" \
  "$FILONE_SECRETS_DIR/apps.env"

# Ingot's identity, its config (which embeds the DSN and the region-key token)
# and hilt's delegation to it.
INGOT_IDENTITY_PEM="$(bao_get ingot identity_pem)"
mark ingot_changed write_secret_file "$FILONE_SECRETS_DIR/ingot.pem" "$INGOT_IDENTITY_PEM
"

INGOT_POSTGRES_PASSWORD="$(bao_get postgres ingot_password)"
# The token Ingot wraps object keys with, minted by provision-regionkey.sh.
# bao_get dies when it is absent, which is the right answer: Ingot rendered
# without it starts, answers /health and fails on the first object write.
INGOT_REGIONKEY_TOKEN="$(bao_get ingot regionkey_token)"
export INGOT_POSTGRES_PASSWORD INGOT_REGIONKEY_TOKEN FILONE_REGIONKEY_NAME
mark ingot_changed render_template \
  "$FILONE_NODE_DIR/apps/config/ingot/config.yaml.tpl" \
  "$FILONE_SECRETS_DIR/ingot-config.yaml"

# Issued by hilt during onboarding, because it names an Ingot DID that does not
# exist until this node is provisioned.
bao_has ingot hilt_proof ||
  die "OpenBao has no hilt-to-ingot delegation. Run store-hilt-proof.sh with the
       delegation central returned; without it every S3 request Ingot makes to
       hilt is refused."
INGOT_HILT_PROOF="$(bao_get ingot hilt_proof)"
mark ingot_changed write_secret_file "$FILONE_SECRETS_DIR/hilt-ingot-proof.txt" "$INGOT_HILT_PROOF
"

# --- 2. Pull ----------------------------------------------------------------

echo "[2/5] Pulling images"
# Only the images the host does not have yet. Each one is pinned by digest, so
# an image present under that reference is exactly the one wanted, and a pull
# could only confirm it. The Piris and Ingot then come back after a reboot
# without the registry. A pin bump changes the digest, and the new image is
# pulled as before.
#
# A moving tag would break that: present would no longer mean current. Refuse
# one rather than run a stale image.
# shellcheck disable=SC2086 # one service name per word
unpinned="$(compose_apps config --format json | python3 -c '
import json, sys
services = json.load(sys.stdin)["services"]
for name in sys.argv[1:]:
    image = services[name].get("image", "")
    if "@sha256:" not in image:
        print("       " + name + ": " + (image or "(no image)"))
' $core_services)"
[ -z "$unpinned" ] ||
  die "these images are not pinned by digest:
$unpinned
       Pin each one as name:tag@sha256:<digest> in nodes/$FILONE_NODE/apps/versions.env."

# Before the gate, not after. Pulling can take minutes, and doing it inside the
# safe window would spend the window on a download. --policy needs Compose 2.40
# or later, the oldest version verified to have it.
# shellcheck disable=SC2086 # one service name per word
compose_apps pull --quiet --policy missing $core_services

mark ingot_changed image_differs compose_apps ingot

# And the definition itself: an edit to node.env changes a service's environment
# or its command without changing any rendered file, and compose would recreate
# the container for it. That has to go through the gate like everything else, so
# it is detected here rather than discovered by `up -d`.
declare -A piri_config_hash
for service in "${piris[@]}"; do
  changed="${piri_changed[$service]}"
  [ "$piris_changed" -eq 0 ] || changed=1
  mark changed image_differs compose_apps "$service"
  piri_config_hash[$service]="$(compose_config_hash compose_apps "$service")"
  mark changed config_changed "apps-$service" "${piri_config_hash[$service]}"
  piri_changed[$service]="$changed"
done
ingot_config_hash="$(compose_config_hash compose_apps ingot)"
mark ingot_changed config_changed apps-ingot "$ingot_config_hash"

# --- 3. Piri ----------------------------------------------------------------

echo "[3/5] Piri"
# Every app's database, before any app starts. A new Piri gets its own here.
POSTGRES_ADMIN_PASSWORD="$(bao_get postgres admin_password)"
for service in "${piris[@]}" ingot; do
  ensure_app_database "$service"
done
unset POSTGRES_ADMIN_PASSWORD

# A Piri gone from compose.yml first, behind its own gate. The --remove-orphans
# below would otherwise remove it in whatever minute it reaches it. Stopped here
# rather than left to that call, so the gate's answer is still true when the
# container goes down, and before any new Piri starts: a node that renames
# `piri` to `piri-0` hands the new service the old one's identity, and the two
# must not run at once.
piri_containers="$(piri_containers)"
for container in $piri_containers; do
  service="${container#filone-}"
  grep -qxF "$service" <<<"$piri_services" && continue
  container_running "$container" || continue
  echo "  $service: gone from compose.yml; waiting for a safe window to stop it"
  "$SCRIPT_DIR/pdp-gate.sh" "$service"
  docker stop "$container" >/dev/null || die "could not stop $container"
done

# A Piri that does not come up keeps only itself down. One can be broken until
# someone steps in, by a bad config or a wallet out of funds, and the other
# Piris and Ingot are still started. It is reported at the end, where the deploy
# fails without recording it, so the next pass tries it again.
failed_piris=()
# The first Piri recreated for a change that then failed its health check, or
# whose proving gate never opened. The rest of the rollout leaves every running
# Piri as it is, so a bad image takes out one Piri instead of all of them, and a
# second gate that never opens cannot add its 45 minutes to the first and push
# the reconcile pass past its systemd timeout. A Piri that is not running is
# still started: there is nothing serving there to lose, and no gate to wait on.
halted_by=""
for service in "${piris[@]}"; do
  if [ "${piri_changed[$service]}" -eq 1 ]; then
    if [ -n "$halted_by" ] && container_running "filone-$service"; then
      echo "WARNING: $service: something changed; left running as it is because the rollout halted at $halted_by" >&2
      failed_piris+=("$service")
      continue
    fi
    echo "  $service: something changed; waiting for a safe restart window"
    if ! "$SCRIPT_DIR/pdp-gate.sh" "$service"; then
      echo "WARNING: $service: no safe restart window; left running as it is" >&2
      failed_piris+=("$service")
      halted_by="$service"
      continue
    fi
    # --force-recreate because most of what changes here is the *content* of a
    # bind-mounted file — a re-rendered config, a rotated password, a new proof.
    # Compose decides recreation from the service definition, which those leave
    # untouched, so a plain `up -d` would report success and leave the old
    # process running with the old secret.
    #
    # --no-deps because --force-recreate reaches the services this one depends
    # on, and each Piri depends on the one before it: recreating piri-2 would
    # recreate piri-0 and piri-1 too, past their own gates. It also drops the
    # wait compose.yml asks for, a Piri starting only once the one before it is
    # healthy, so the loop keeps the order instead. A Piri with no container yet
    # counts as changed and starts here, after every Piri before it has been
    # started and every recreated one has passed its health check.
    #
    # Healthy before the next one goes down, so a bad image stops the rollout at
    # the first Piri instead of taking all of them out. wait_healthy dies on a
    # failure, hence the subshell.
    if ! compose_apps up -d --force-recreate --no-deps "$service" ||
      ! (wait_healthy compose_apps 420 "$service"); then
      echo "WARNING: $service did not come up healthy; recreating no other running Piri" >&2
      failed_piris+=("$service")
      halted_by="$service"
    fi
  else
    echo "  $service: nothing changed"
    # An existing Piri with nothing to apply. --no-recreate leaves it running,
    # or starts it again if it was stopped. --no-deps so a Piri before it whose
    # volume is missing, or that is broken, is not started as its dependency,
    # and the health wait keeps the one-at-a-time order compose.yml's depends_on
    # would have.
    if ! compose_apps up -d --no-recreate --no-deps "$service" ||
      ! (wait_healthy compose_apps 420 "$service"); then
      echo "WARNING: $service did not come up healthy" >&2
      failed_piris+=("$service")
    fi
  fi
  # As soon as it is healthy, so that a later step that fails, such as Ingot's,
  # does not have every retry restart a Piri that has nothing left to apply. Not
  # for one that failed: the next pass has to see its change as still to apply.
  [[ " ${failed_piris[*]} " == *" $service "* ]] ||
    config_hash_record "apps-$service" "${piri_config_hash[$service]}"
done
# Out of the steps below, which would otherwise try them again or fail on them.
for service in "${failed_piris[@]}"; do
  core_services="$(grep -vxF "$service" <<<"$core_services" || true)"
done

# --- 4. Ingot ---------------------------------------------------------------

# After the Piris: Ingot writes through to them, and starting against a Piri that is
# still coming up produces a burst of failures for no reason.
echo "[4/5] Ingot"
if [ "$ingot_changed" -eq 1 ]; then
  compose_apps up -d --force-recreate ingot
else
  echo "  nothing changed"
  compose_apps up -d --no-recreate ingot
fi

# Catch a service added to compose.yml and remove one deleted from it, without
# recreating any of the services above: whether they restart was decided, and
# gated, further up. Bucket Intelligence's two and the import service are left
# out, since their own scripts deploy them below; a container whose
# service is gone from compose.yml is still removed. --no-deps keeps a Piri
# left out above from being started as a dependency.
# shellcheck disable=SC2086 # one service name per word
compose_apps up -d --no-recreate --no-deps --remove-orphans $core_services

# --- 5. Health --------------------------------------------------------------

echo "[5/5] Health"
# shellcheck disable=SC2086 # one service name per word
wait_healthy compose_apps 420 $core_services

# Only now that Ingot is known healthy. Recorded earlier, a failed deploy would
# look like an up-to-date one on the next pass.
config_hash_record apps-ingot "$ingot_config_hash"

# Neither the stamp nor the marker while a Piri is left out or failed, so the
# next reconcile pass deploys again and the reconcile deadman fires until it is
# back.
if [ "${#unmounted_piris[@]}" -eq 0 ] && [ "${#failed_piris[@]}" -eq 0 ]; then
  stamp_deploy_success apps
  touch "$FILONE_APPS_DEPLOYED_MARKER"
fi
request_openbao_snapshot

# Last, and outside this deploy's success: deploy-rag.sh and deploy-import.sh
# each log their own warning and leave a marker that makes the next reconcile
# pass retry them alone. Each exits at once on a node without its service, and
# deploy-import.sh also while the import service's settings are placeholders.
"$SCRIPT_DIR/deploy-rag.sh" || true
"$SCRIPT_DIR/deploy-import.sh" || true

[ "${#unmounted_piris[@]}" -eq 0 ] ||
  die "deployed every app but ${unmounted_piris[*]}, whose volume is not mounted.
       Mount it and the next reconcile pass starts it."
[ "${#failed_piris[@]}" -eq 0 ] ||
  die "deployed every app but ${failed_piris[*]}, which did not come up healthy.
       Its logs say why ('docker logs filone-<service>'); the next reconcile pass
       tries it again."
echo "=== apps deploy complete ==="
