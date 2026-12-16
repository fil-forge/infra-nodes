# Staging runs as a bare-metal appliance

Staging runs on the Servers.com host at `23.83.66.244` in `eu-central-3`. The appliance serves
Piri at `piri-0.staging.fil-forge.com` and Ingot at
`s3.eu-central-3.staging.filonecontent.com`.

The host owns Caddy, Lotus, Grafana Alloy and its unrelated workloads. FilOne imports one Caddy
snippet directly from `/root/fil-one/infra-nodes`, validates the combined configuration and reloads
`caddy-guppy`. The host publishes Piri and Ingot only on loopback, at `127.0.0.1:15100` and
`127.0.0.1:15200`.
Forge services on this host keep to ports 15000-15999, the range the Smelt deployment used. The
host's other workloads sit on common defaults, and Guppy already listens on 3000.

UPDATE: Staging now runs three Piris, at `piri-<n>.eu-central-3.staging.fil-forge.com` and
`127.0.0.1:15100` to `15102`; see
[An appliance runs one Piri per storage volume](2026-10-multiple-piri-per-appliance.md).

UPDATE (2026-12): Staging runs six Piris, `piri-0` to `piri-5` on `127.0.0.1:15100` to `15105`,
so the region can store Reed-Solomon 4+2 stripes (sc-1589).

UPDATE: The Bucket Intelligence engine (FIL-1708) listens on `127.0.0.1:15300`. The host Caddy
proxies it under `/_rag/` on Ingot's hostname, so it needs no DNS record of its own.

Their Docker network uses the fixed `172.18.0.0/16` subnet. Source-subnet UFW rules permit that
network to reach the host's TCP 443 Caddy listener and TCP 1234 Lotus RPC listener without depending
on Docker's generated bridge name.
The rules do not permit public access. The host firewall permits public TCP 80 and 443 for Caddy and
ACME. The host Alloy service collects host and container telemetry, including the deploy stamps
under `/mnt/data/fil-one/control/state/metrics`.

The OpenTofu staging root owns only the two Route53 A records. It creates no server, volume, IAM
role or other AWS host resource. Appliance control state and data live in separate directories:
`/mnt/data/fil-one/control` and `/mnt/data/fil-one/data`.

Piri reaches the host's Lotus RPC through `host.docker.internal:1234` without an authorization
token.

UPDATE (2026-10): Staging no longer uses the host's Lotus. Its Piris dial Chain.Love at
`wss://calibration.filecoin.chain.love/ws/rpc/v1` with a staging token of their own, the same way
dev does, so the appliance stops depending on a host workload FilOne does not own. The host keeps
its Lotus for its own workloads, and the TCP 1234 UFW rule is gone.

Staging has no Indexer/IPNI configuration. Indexer and Swarf identities remain registered
centrally and are not appliance dependencies.

UPDATE (2026-10): Ingot now streams Swarf's revocation firehose, so a bucket policy change or
key deletion reaches its per-key authorization caches. Ingot reconnects with backoff when Swarf is
unreachable and keeps serving from its caches, so Swarf is still not needed to start or serve.
