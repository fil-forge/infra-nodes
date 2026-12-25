#!/usr/bin/env bash
# Prepare the Servers.com host for the staging/eu-central-3 FilOne appliance.
#
# One host, not every staging node: the checkout path, the host Caddyfile and
# the data directories below are this machine's. Another bare-metal node gets a
# script of its own rather than a flag on this one.
#
# This script owns only FilOne paths, units, Docker networking and the one Caddy
# import below. Lotus, Caddy's other sites and unrelated host workloads remain
# under their existing owner.
set -euo pipefail

[ "$(id -u)" -eq 0 ] || { echo "ERROR: must run as root" >&2; exit 1; }

CHECKOUT=/root/fil-one/infra-nodes
CADDYFILE=/root/storacha/caddy/Caddyfile
SNIPPET="$CHECKOUT/nodes/staging/eu-central-3/platform/config/caddy/host-caddy.caddy"
IMPORT="import $SNIPPET"
FILONE_SUBNET=172.18.0.0/16

[ -d "$CHECKOUT/.git" ] || { echo "ERROR: expected checkout at $CHECKOUT" >&2; exit 1; }
[ -r "$SNIPPET" ] || { echo "ERROR: staging Caddy snippet is missing: $SNIPPET" >&2; exit 1; }
[ -r "$CADDYFILE" ] || { echo "ERROR: host Caddyfile is missing: $CADDYFILE" >&2; exit 1; }
command -v docker >/dev/null || { echo "ERROR: docker is not installed" >&2; exit 1; }
# This host brings its own Docker, so it is the one place an old Compose can
# appear. deploy-apps.sh runs `pull --policy missing`, and 2.40 is the oldest
# Compose verified to have it. The version reads like 2.40.3+ds1-0ubuntu1 or
# 5.7.0; only the major and minor are compared.
compose_version="$(docker compose version --short 2>/dev/null)" ||
  { echo "ERROR: the docker compose plugin is not installed" >&2; exit 1; }
[[ "$compose_version" =~ ^v?([0-9]+)\.([0-9]+) ]] ||
  { echo "ERROR: cannot read the Compose version from '$compose_version'" >&2; exit 1; }
if [ "${BASH_REMATCH[1]}" -lt 2 ] ||
  { [ "${BASH_REMATCH[1]}" -eq 2 ] && [ "${BASH_REMATCH[2]}" -lt 40 ]; }; then
  echo "ERROR: Docker Compose $compose_version is installed; FilOne needs 2.40 or later" >&2
  exit 1
fi
command -v ufw >/dev/null || { echo "ERROR: ufw is not installed" >&2; exit 1; }

# Postgres's directory too: the image keeps the cluster 0700 in 18/docker below
# it, and its postgres user has to pass through to reach that.
install -d -m 0755 \
  /mnt/data/fil-one/control/openbao \
  /mnt/data/fil-one/control/state/metrics \
  /mnt/data/fil-one/data/piri-0 \
  /mnt/data/fil-one/data/piri-1 \
  /mnt/data/fil-one/data/piri-2 \
  /mnt/data/fil-one/data/piri-3 \
  /mnt/data/fil-one/data/piri-4 \
  /mnt/data/fil-one/data/piri-5 \
  /var/lib/fil-one/ingot \
  /var/lib/fil-one/postgresql
install -d -m 0700 /run/fil-one /run/fil-one/secrets /run/fil-one/bao
# 999 is Postgres's user in its image.
install -d -m 0700 -o 999 -g 999 /run/fil-one/postgres
install -d -m 0755 /etc/fil-one
cat >/etc/tmpfiles.d/filone.conf <<'TMPFILES'
d /run/fil-one 0700 root root -
d /run/fil-one/secrets 0700 root root -
d /run/fil-one/bao 0700 root root -
d /run/fil-one/postgres 0700 999 999 -
TMPFILES

if docker network inspect filone >/dev/null 2>&1; then
  actual_subnet="$(docker network inspect -f '{{(index .IPAM.Config 0).Subnet}}' filone)"
  [ "$actual_subnet" = "$FILONE_SUBNET" ] || {
    echo "ERROR: filone network uses $actual_subnet, expected $FILONE_SUBNET" >&2
    exit 1
  }
else
  docker network create --subnet "$FILONE_SUBNET" filone
fi

cat >/etc/fil-one/node.conf <<'CONF'
FILONE_NODE=staging/eu-central-3
FILONE_CHECKOUT=/root/fil-one/infra-nodes
FILONE_GIT_REF=main
FILONE_HOST_CADDY=true
CONF

install -m 0644 "$CHECKOUT"/systemd/filone-*.service "$CHECKOUT"/systemd/filone-*.timer /etc/systemd/system/
systemctl daemon-reload

if ! grep -qxF "$IMPORT" "$CADDYFILE"; then
  printf '\n# FilOne staging appliance. The snippet stays in the checked-out repository.\n%s\n' "$IMPORT" >>"$CADDYFILE"
fi

ufw allow from "$FILONE_SUBNET" to any port 443 proto tcp comment 'FilOne Docker to host Caddy'
ufw allow from "$FILONE_SUBNET" to any port 4318 proto tcp comment 'FilOne Docker to host Alloy OTLP'

"$CHECKOUT/scripts/host/reload-staging-host-caddy.sh"
date -Is >/etc/fil-one/bootstrap-complete
echo "staging bootstrap complete"
