#!/usr/bin/env bash
# Prepare the Servers.com VM for machine b of the staging/eu-central-3 FilOne
# appliance, which runs OpenBao, Caddy and Alloy and no Postgres.
#
# One host, as with the other bootstrap scripts: the checkout path, the data
# disk and the checks below are this machine's.
#
# Run as root from the node's checkout, once before anything holds state and
# again whenever in doubt. A second run changes nothing:
#
#   git clone --branch main https://github.com/fil-forge/infra-nodes.git /opt/fil-one/infra-nodes
#   /opt/fil-one/infra-nodes/scripts/host/bootstrap-staging-eu-central-3-b.sh
#
# Section 1 checks everything the later sections would refuse, before anything
# changes, and a failed check stops the run and names itself. Among them: the
# data disk at /mnt/dbstorage is mounted and listed in /etc/fstab, and the VM
# runs the newest installed kernel, since a reboot pending from an earlier
# update would otherwise come at a worse time. Section 2 sets Docker's log
# rotation, as on prod/us-east-2, and installs Docker with Compose from Docker's
# apt repository, whose signing key is checked against its published
# fingerprint, plus jq and nftables, which the host scripts use. Section 3 does
# what the other bootstraps do for FilOne's own paths, network, node.conf and
# units, with FILONE_MACHINE=b and FILONE_POSTGRES=false in node.conf.
#
# It never changes a firewall rule or the SSH configuration: SSH is the only
# way into this VM. UFW does not filter the ports Docker publishes, so
# openbao-firewall.sh guards OpenBao's and Caddy's. It does not enable the timers either:
# docs/runbook/add-machine-to-node.md says when.
set -euo pipefail

# shellcheck source=lib.sh
. "$(dirname "$(readlink -f "$0")")/lib.sh"

CHECKOUT=/opt/fil-one/infra-nodes
# Where this script runs from, which section 1 checks is $CHECKOUT.
RUNNING_FROM="$(cd "$(dirname "$(readlink -f "$0")")/../.." && pwd)"
NODE=staging/eu-central-3
MACHINE=b
NODE_CONF=/etc/fil-one/node.conf
DATA_MOUNT=/mnt/dbstorage
OS_RELEASE=/etc/os-release
DAEMON_JSON=/etc/docker/daemon.json
DOCKER_KEYRING=/etc/apt/keyrings/docker.asc
DOCKER_SOURCES=/etc/apt/sources.list.d/docker.list
# Docker's release signing key, as https://docs.docker.com/engine/install/ubuntu/
# publishes it.
DOCKER_KEY_FINGERPRINT=9DC858229FC7DD38854AE2D88D81803C0EBFCD88
# The same fixed subnet as the node's other machines.
FILONE_SUBNET=172.18.0.0/16

fail() { die "check '$1' failed: $2"; }

# Docker's log rotation: json-file for every container this Docker creates, as
# on prod/us-east-2. Written before Docker first starts, so every container
# gets it.
daemon_json() {
  cat <<'JSON'
{
  "log-driver": "json-file",
  "log-opts": {
    "max-size": "50m",
    "max-file": "5"
  }
}
JSON
}

# Install stdin at a path, mode 0644, unless the path already holds exactly
# that. Says so when it writes.
install_if_changed() {
  local destination="$1" tmp
  tmp="$(mktemp)" || die "mktemp failed"
  cat >"$tmp"
  if ! cmp -s "$tmp" "$destination"; then
    install -m 0644 "$tmp" "$destination" || { rm -f "$tmp"; die "could not write $destination"; }
    echo "  wrote $destination"
  fi
  rm -f "$tmp"
}

# Compose 2.40 is the oldest verified to have `pull --policy missing`, which the
# deploy scripts run. Only the major and minor are compared.
check_compose_version() {
  local version
  version="$(docker compose version --short 2>/dev/null)" ||
    fail "compose version" "the docker compose plugin is not installed"
  [[ "$version" =~ ^v?([0-9]+)\.([0-9]+) ]] ||
    fail "compose version" "cannot read the Compose version from '$version'"
  if [ "${BASH_REMATCH[1]}" -lt 2 ] ||
    { [ "${BASH_REMATCH[1]}" -eq 2 ] && [ "${BASH_REMATCH[2]}" -lt 40 ]; }; then
    fail "compose version" "Docker Compose $version is installed; FilOne needs 2.40 or later"
  fi
}

# --- 1. Verify, changing nothing ---------------------------------------------

[ "$(id -u)" -eq 0 ] || fail root "must run as root"
[ "$#" -eq 0 ] || fail arguments "takes no arguments"
# git prints the real path, so a symlink at $CHECKOUT is refused as well. Its
# own message stays visible: it also refuses a checkout another user owns.
toplevel="$(git -C "$RUNNING_FROM" rev-parse --show-toplevel)" ||
  fail checkout "expected a git checkout at $RUNNING_FROM"
[ "$toplevel" = "$CHECKOUT" ] ||
  fail checkout "this script runs from the checkout at $toplevel; machine b's checkout belongs at $CHECKOUT. Clone the repository there and run it from there"

# shellcheck disable=SC1090 # the host's own file
os="$(. "$OS_RELEASE" && echo "${ID:-} ${VERSION_CODENAME:-}")" ||
  fail "operating system" "cannot read $OS_RELEASE"
[ "$os" = "ubuntu noble" ] ||
  fail "operating system" "this VM runs '$os'; the Docker repository below is Ubuntu 24.04's (noble)"

mountpoint -q "$DATA_MOUNT" ||
  fail "data disk" "$DATA_MOUNT is not a mount point, so FilOne's state would land on the OS disk"
findmnt --fstab --target "$DATA_MOUNT" >/dev/null ||
  fail "data disk" "$DATA_MOUNT is not in /etc/fstab, so it would not mount at boot"

running_kernel="$(uname -r)"
newest_kernel="$(find /boot/ -maxdepth 1 -name 'vmlinuz-*' | sed 's|.*/vmlinuz-||' | sort -V | tail -n 1)"
[ -z "$newest_kernel" ] || [ "$newest_kernel" = "$running_kernel" ] ||
  fail kernel "the VM runs kernel $running_kernel and has $newest_kernel installed. Reboot into it, then run this again"

if [ -e "$NODE_CONF" ]; then
  recorded="$(sed -n 's/^FILONE_MACHINE=//p' "$NODE_CONF" | tail -n 1)"
  [ -z "$recorded" ] || [ "$recorded" = "$MACHINE" ] ||
    fail machine "$NODE_CONF records this host as machine $recorded, not $MACHINE. This script is machine $MACHINE's alone"
fi

if [ -e "$DAEMON_JSON" ]; then
  daemon_json | cmp -s - "$DAEMON_JSON" ||
    fail "docker daemon config" "$DAEMON_JSON differs from the log rotation this script writes. Merge the two by hand"
fi

if command -v docker >/dev/null; then
  docker info >/dev/null 2>&1 || fail "docker daemon" "the Docker daemon is not answering"
  check_compose_version
  if docker network inspect filone >/dev/null 2>&1; then
    actual_subnet="$(docker network inspect -f '{{(index .IPAM.Config 0).Subnet}}' filone)"
    [ "$actual_subnet" = "$FILONE_SUBNET" ] ||
      fail "filone network" "the filone network uses $actual_subnet, expected $FILONE_SUBNET"
  fi
fi

# --- 2. Docker ----------------------------------------------------------------

if [ ! -e "$DAEMON_JSON" ]; then
  install -d -m 0755 "$(dirname "$DAEMON_JSON")"
  daemon_json | install_if_changed "$DAEMON_JSON"
  if command -v docker >/dev/null; then
    echo "  restarting Docker"
    systemctl restart docker.service ||
      fail "docker restart" "Docker did not restart with the new $DAEMON_JSON"
  fi
fi

missing_packages=()
command -v jq >/dev/null || missing_packages+=(jq)
command -v nft >/dev/null || missing_packages+=(nftables)
command -v curl >/dev/null || missing_packages+=(curl)
command -v gpg >/dev/null || missing_packages+=(gnupg)
if [ "${#missing_packages[@]}" -gt 0 ]; then
  echo "  installing ${missing_packages[*]}"
  apt-get update -qq
  apt-get install -y -qq "${missing_packages[@]}"
fi

if ! command -v docker >/dev/null; then
  echo "  installing Docker from Docker's apt repository"
  key="$(mktemp)" || die "mktemp failed"
  curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o "$key" ||
    fail "docker key" "could not download Docker's signing key"
  fingerprint="$(gpg --show-keys --with-colons "$key" | awk -F: '$1 == "fpr" { print $10; exit }')"
  [ "$fingerprint" = "$DOCKER_KEY_FINGERPRINT" ] ||
    fail "docker key" "Docker's signing key has fingerprint '$fingerprint', expected $DOCKER_KEY_FINGERPRINT"
  install -d -m 0755 "$(dirname "$DOCKER_KEYRING")"
  install -m 0644 "$key" "$DOCKER_KEYRING"
  rm -f "$key"
  echo "deb [arch=$(dpkg --print-architecture) signed-by=$DOCKER_KEYRING] https://download.docker.com/linux/ubuntu noble stable" |
    install_if_changed "$DOCKER_SOURCES"
  apt-get update -qq
  apt-get install -y -qq docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
  docker info >/dev/null || fail "docker daemon" "Docker did not start after the install"
  check_compose_version
fi

# --- 3. FilOne's paths, network, node.conf and units -------------------------

# The platform's compose file binds these with create_host_path: false, so a
# deploy fails if one is missing. openbao-peer-cert.sh creates openbao-tls,
# and deploy-platform.sh Caddy's two.
install -d -m 0755 \
  "$DATA_MOUNT/fil-one/control/openbao" \
  "$DATA_MOUNT/fil-one/control/alloy" \
  "$DATA_MOUNT/fil-one/control/state/metrics" \
  "$DATA_MOUNT/fil-one/data"
# Ingot's data, which the apps' compose file binds from /var/lib/fil-one/ingot
# with create_host_path: false and no deploy creates. Empty until this machine
# takes the active role: Ingot then rebuilds its catalog from its journal in
# Postgres. On the data disk behind a link, because Ingot's cache outgrows this
# VM's root disk.
install -d -m 0755 "$DATA_MOUNT/fil-one/data/ingot" /var/lib/fil-one
[ -e /var/lib/fil-one/ingot ] || ln -s "$DATA_MOUNT/fil-one/data/ingot" /var/lib/fil-one/ingot
install -d -m 0700 /run/fil-one /run/fil-one/secrets /run/fil-one/bao
# 999 is Postgres's user in its image.
install -d -m 0700 -o 999 -g 999 /run/fil-one/postgres
install -d -m 0755 /etc/fil-one /etc/tmpfiles.d
install_if_changed /etc/tmpfiles.d/filone.conf <<'TMPFILES'
d /run/fil-one 0700 root root -
d /run/fil-one/secrets 0700 root root -
d /run/fil-one/bao 0700 root root -
d /run/fil-one/postgres 0700 999 999 -
TMPFILES

# Section 1 checked the subnet of one that exists.
docker network inspect filone >/dev/null 2>&1 ||
  docker network create --subnet "$FILONE_SUBNET" filone >/dev/null ||
  fail "filone network" "could not create the filone network"

# filone_init reads this, then nodes/$NODE/node.env and machine b's machine.env.
install_if_changed "$NODE_CONF" <<CONF
FILONE_NODE=$NODE
FILONE_MACHINE=$MACHINE
FILONE_CHECKOUT=$CHECKOUT
FILONE_GIT_REF=main
FILONE_POSTGRES=false
CONF

FILONE_CHECKOUT="$RUNNING_FROM"
sync_systemd_units

echo "staging/eu-central-3 machine b bootstrap complete"
echo "Next: docs/runbook/add-machine-to-node.md, from the OpenBao certificate on."
