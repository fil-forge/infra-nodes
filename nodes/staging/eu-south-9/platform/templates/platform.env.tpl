# Rendered by scripts/host/deploy-platform.sh from the node's own OpenBao into
# /run/fil-one/secrets/platform.env, 0400 root, on a tmpfs.
#
# Every secret either machine of this node reads. Both run Alloy; the machine
# without Postgres renders the three passwords empty.
POSTGRES_ADMIN_PASSWORD=${POSTGRES_ADMIN_PASSWORD}
PIRI_POSTGRES_PASSWORD=${PIRI_POSTGRES_PASSWORD}
INGOT_POSTGRES_PASSWORD=${INGOT_POSTGRES_PASSWORD}

# Push-only credential for Grafana Cloud, shared by the logs, metrics and
# traces endpoints, each of which has its own user id in node.env.
GRAFANA_PUSH_TOKEN=${GRAFANA_PUSH_TOKEN}
