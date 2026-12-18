addr: "0.0.0.0:9000"
region: ${REGION_LABEL}
data_dir: /data
local_blob_max_bytes: ${INGOT_LOCAL_BLOB_MAX_BYTES}
log_level: info
# Idle connections Ingot keeps to each Piri for its blob PUTs and retrieval
# GETs (HTTP/1.1, one connection per transfer in flight), so a transfer reuses
# a connection instead of opening a new TCP connection and TLS session. Each
# Piri has its own hostname and so its own limit; sprue picks the Piri for
# each blob.
blob_max_idle_conns_per_host: 64
# The region's erasure coding scheme: Reed-Solomon 4 data and 2 parity pieces,
# one piece per Piri across staging's six, each its own failure domain. Bodies
# of 5 MiB or more are coded; smaller ones are stored as three full copies.
# Needs the region's routing policy to have a level and every Piri a path, or
# sprue refuses every /stripe/add (infra-central's appliance-onboarding.md,
# "Failure domains").
stripe_k: 4
stripe_m: 2
cors_allowed_origins:
  - "https://staging.fil.one"
  - "https://staging.filone.ai"
  - "https://*.dev.fil.one"
  # Fil One's console on a local stack (Vite on floci, a local AWS emulator),
  # which Fil One's E2E jobs drive.
  - "https://localhost:5173"
identity:
  key_file: /keys/ingot.pem
  service_id: ${INGOT_DID}
# Postgres allows 100 connections and the six Piris take up to 48 (8 each,
# compose.yml). Unset, pgx sizes the pool from the host's 128 CPUs.
postgres_dsn: "postgres://ingot:${INGOT_POSTGRES_PASSWORD}@postgres:5432/ingot?sslmode=disable&pool_max_conns=40"
# Two workers shipped 1.5 catalog segments/s while 150 buckets sealed ~16/s (sc-104).
task_workers:
  bucket: 32
# At the 5 s default 150 buckets sealed ~23 segments/s and Ingot shipped ~12, so the backlog only grew (sc-104).
seal_age: 60s
# Lands the commits queued on a busy bucket together, in one append to its
# catalog log, as prod does. A commit that finds its bucket idle still runs
# in its request.
batch_commits: true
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
