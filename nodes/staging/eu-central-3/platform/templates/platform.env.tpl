# Rendered by scripts/host/deploy-platform.sh from the node's own OpenBao into
# /run/fil-one/secrets/platform.env, 0400 root, on a tmpfs.
#
# Every secret either machine of this node reads. Machine a renders the push
# token empty, since its host ships its telemetry. A machine whose node.conf
# turns Postgres off renders the four passwords empty.
POSTGRES_ADMIN_PASSWORD=${POSTGRES_ADMIN_PASSWORD}
PIRI_POSTGRES_PASSWORD=${PIRI_POSTGRES_PASSWORD}
INGOT_POSTGRES_PASSWORD=${INGOT_POSTGRES_PASSWORD}
REPLICATION_POSTGRES_PASSWORD=${REPLICATION_POSTGRES_PASSWORD}
GRAFANA_PUSH_TOKEN=${GRAFANA_PUSH_TOKEN}
