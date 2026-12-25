# Ingot's config for the prod/us-east-2 node. A secret: it embeds the Postgres
# DSN and the region-key token, so it is rendered into the root-only tmpfs.
#
# Caddy terminates TLS and forwards here over the filone network. Path-style
# only: there is no wildcard certificate for bucket hostnames.
addr: "0.0.0.0:9000"
region: ${REGION_LABEL}
data_dir: /data
# Byte budget for the cache under data_dir, which is the cache pool's
# blobcache/blobs dataset; node.env says how it is sized.
local_blob_max_bytes: ${INGOT_LOCAL_BLOB_MAX_BYTES}
# Bytes a second Ingot may copy into that cache. A PUT writes its local copy as
# it streams the body to Piri, so without a limit every PUT slows to the cache
# drives' rate. A blob over the limit keeps no copy, and its reads go to Piri.
# Without one, on 2026-12-22, copies averaged about 1.4 GB/s and the drives'
# write delay was over 5 ms a third of the time. At 1 GB/s on 2026-12-23 it
# stayed under 3 ms almost all day. At 1.25 GB/s it was fine for most of a
# day, then on 2026-12-25 it was 9 to 15 ms for hours at a time and uploads
# slowed with it. Later that day, back at 1 GB/s, a burst of import reads slowed
# the drives again and uploads fell to 0.6 GB/s for ten minutes. At 0.5 GB/s
# about three quarters of import reads go to Piri. The burst is Ingot's default,
# 1 GiB, under the 40% of zfs_dirty_data_max it must stay below.
cache_write_rate: 500000000
log_level: info
# Idle connections Ingot keeps to the Piri for its blob PUTs and retrieval
# GETs (HTTP/1.1, one connection per transfer in flight), so a transfer reuses
# a connection instead of opening a new TCP connection and TLS session. Sized
# for the IST-1 capture load, about 100 concurrent PUTs, all to this node's
# one Piri.
blob_max_idle_conns_per_host: 128
# Blob PUTs and retrieval GETs for this node's Piri go straight to its container
# over the filone network, where they otherwise go out to Piri's public name and
# back through Caddy. Caddy forwards to the same port in plain HTTP already. On
# 2026-12-23 at 1.85 GB/s of uploads, that detour was over half of Caddy's
# traffic, on a host with about 15% of its CPU idle.
blob_routes:
  - origin: "https://piri-0.${PIRI_HOSTNAME_SUFFIX}"
    target: "http://piri-0:3000"
# Browser origins the S3 listener answers CORS for.
cors_allowed_origins:
  - "https://app.filone.com"
  - "https://app.filone.ai"
  - "https://app.fil.one"
identity:
  key_file: /keys/ingot.pem
  service_id: ${INGOT_DID}
# Postgres allows 100 connections, 3 of them reserved for superusers, and
# piri-0 takes up to 16 (its DSN, compose.yml). 60 leaves about 21 for admin
# sessions. Ingot's migrations run on its own pool, and a deploy stops the old
# Ingot before starting the new one. Unset, pgx sizes the pool from the host's
# CPUs, and Ingot took every free connection until PutObject failed with "too
# many clients".
postgres_dsn: "postgres://ingot:${INGOT_POSTGRES_PASSWORD}@postgres:5432/ingot?sslmode=disable&pool_max_conns=60"
# Two workers shipped 1.5 catalog segments/s while 150 buckets sealed ~16/s on
# staging, and a bucket's commits queue behind its pending ship (sc-104). With
# two, prod's PUTs waited ~50 s for their commit.
task_workers:
  bucket: 32
# At the 5 s default, staging's 150 buckets sealed ~23 catalog segments/s and
# Ingot shipped ~12 even with 32 workers, so the backlog grew (sc-104). Each
# bucket's commits wait behind its pending ship, and prod's writes land on
# few buckets, so fewer, larger segments help them most.
seal_age: 60s
upload_service_url: "${SPRUE_URL}"
upload_service_did: "${SPRUE_DID}"
upload_receipts_url: "${SPRUE_URL}/receipt"
auth_service_url: "${HILT_URL}"
auth_service_did: "${HILT_DID}"
auth_service_proofs: "/proofs/hilt-ingot-proof.txt"

# Swarf's revocation firehose. Hilt publishes a UCAN revocation for every key a
# bucket policy change or key deletion affects; Ingot drops those keys from its
# per-key authorization caches. Without it, a cached key keeps its old
# permissions until the cache entry expires.
revocation_service_url: "${SWARF_URL}"
revocation_service_did: "${SWARF_DID}"
regionkey:
  provider: openbao
  openbao:
    address: "unix:///run/openbao/api.sock"
    token: "${INGOT_REGIONKEY_TOKEN}"
    mount: transit
    key: "${FILONE_REGIONKEY_NAME}"
tenantkey:
  plc_directory_url: "${PLC_DIRECTORY_URL}"
# Lets a tenant whose data arrives already encrypted set a bucket's default
# encryption to "none", so Ingot stores its objects as received, with no
# envelope. Ingot consults it only when PutBucketEncryption asks for "none";
# a bucket keeps the setting it was given.
encryption:
  allow_none: true
