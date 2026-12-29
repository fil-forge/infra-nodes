# Set up the IST-1 compatibility server on the prod/us-east-2 appliance

The compatibility server is the `compat` Compose project in `nodes/prod/us-east-2/compat/`: the
fork server image, running 32 shards in one container, behind two PgBouncers. Reconcile runs
`scripts/host/deploy-compat.sh` when the project or `node.env` changes, while its retry marker is
present, when one of its services should be running and is not, and when the project is switched
off but containers are left. Its failures are warnings: Piri, Ingot and the import service are
never touched.

It stays off until `COMPAT_ENABLED=true` in `node.env`, and even then starts nothing while a
setting is a placeholder. Clearing the flag drains the server, stops it, removes the project's
containers and network, and forgets its deploy.

No route reaches it from clients yet: the routers and their public addresses come in a later
change.

## Before switching it on

- **The account database's link and the database VPN are up.** compat-pgbouncer reaches the legacy
  account database over Tailscale, as [Set up the link to the legacy account
  database](set-up-legacy-db-link.md) describes, and compat-ledger-pgbouncer reaches the pack ledger
  in Aurora over [the database VPN](set-up-database-vpn.md). The link admits one container address,
  compat-pgbouncer's: the one below the last usable address of `COMPAT_SUBNET`, which
  `deploy-compat.sh` also prints. Give it to `setup-legacy-db-link.sh` as
  `LEGACY_DB_CLIENT_ADDRESS`, and again whenever the subnet changes. The link carries only the
  node's connections to the database. The admin relay on 2240-2241 and `setup_server`'s key reads
  over SSH need the database's site to connect to the node, which it cannot yet: an account on the
  node logs in, uploads and downloads from devices already set up, but new devices and reinstalls
  fail, and quota changes, disconnects and email verifications from the site do not reach its shard.
- **The legacy account database has the shards' topology rows**: the data center, 32 one-node clusters and nodes,
  and their `service_workers` rows.
- **The data volume.** `/mnt/data/fil-one/compat` is a dataset on drives mirrored across two
  devices: an upload exists only there until it commits. The bind has `create_host_path: false`,
  so the server does not start until the dataset is mounted. `deploy-compat.sh` stops while it
  is not a mount point, and gives its root to the shards' user, uid 10001, the first time.
  `bootstrap-prod-us-east-2.sh` creates it, 200 GiB on the state pool, when it is missing, so run
  the bootstrap again before the first deploy.
- **The lab check.** A commit killed halfway, and an Ingot upload that fails, both still land.

## Settings

In `nodes/prod/us-east-2/node.env`:

| Setting | What it is |
|---|---|
| `COMPAT_ENABLED` | `true` to run the project |
| `COMPAT_DATA_CENTER_NAME` | the shards' data center name in the account database's topology rows; each shard is the cluster `<name>-NN` |
| `COMPAT_PACK_S3_BUCKET` | the bucket new packs go to when there is no bucket list |
| `COMPAT_SUBNET` | the compat network's subnet, a private IPv4 range free on the host and apart from the VPC's and the tunnel's. The server takes its last usable address and compat-pgbouncer the one below, so neither moves on a recreate: the account database's routing rows name the server's address, and the tunnel's rules match compat-pgbouncer's. `deploy-compat.sh` prints both. Changing it means switching the project off for one pass first, since Compose does not change a network's subnet in place |

The recovery public key and the serving lease name are the import service's,
`IMPORT_SERVICE_RECOVERY_PUBLIC_KEY` and `IMPORT_SERVICE_LEASE_HOLDER`: one appliance is one site.
With two lease names, a login is refused for up to 90 seconds after the import service touches the
account. The server's image is pinned in `compat/versions.env`.

In the node's OpenBao, path `compat`:

| Field | What it is |
|---|---|
| `accounts_dsn` | the account database's DSN in keyword form, without a password and without TLS: `host`, `port`, `dbname`, optionally `connect_timeout`. `host` is the address `setup-legacy-db-link.sh` has as `LEGACY_DB_ADDRESS`, `port` is 5432 and `dbname` is `pandora`, the only port and database the link allows |
| `db_password_storage_server`, `db_password_locker` | the passwords of the account database's roles `pandora_storage_server` and `locker` |
| `ledger_dsn` | the pack ledger's DSN in keyword form, without a password, with `sslmode=verify-full` |
| `ledger_password` | the ledger role's password |
| `s3_access_key_id`, `s3_secret_key` | the server's own Ingot service key on the estate tenant, with the estate key's permissions. The capture boxes hold the estate key, which is revoked when capture ends, so the server does not share it |
| `registry_username`, `registry_token` | a read-only pull credential for the server's private image |

The site secret and the bucket list are the import service's, `import-service#site_secret` and
`import-service#buckets`, so the server opens the packs the import service recorded and writes new
ones across the same buckets.

The ledger's password is minted in central's secret store, which has no path into the node's
OpenBao yet, and the account database's role passwords come from that database's operators. All
are copied in by hand.

## Deploys

`deploy-compat.sh` renders the secrets into `/run/fil-one/secrets/compat/` and `compat.env`, pulls
the server's image with a registry login that lives on the secrets tmpfs only for the pull, then
deploys compat-pgbouncer, compat-ledger-pgbouncer and the server, each healthy before the next. It
recreates a service only when its image, its definition or a file it reads changed.

Before it recreates a running server it drains it: the drain stops the daemons, so clients
disconnect and no new commit is queued, and waits until every queued commit has run. A drain that
fails has already stopped the daemons, so the deploy restarts the server, which finishes its running
commits and keeps the queue, and stops there; the next reconcile pass drains it again and
recreates it. Every recreate drops every client's session.

Switched on, the server serves no account until one is placed on its clusters, but it is not idle
against the legacy account database: the pools hold connections, and every shard's stats server
dumps its stats there every 15 minutes. Each takes a dump lock of its own
(`COMPAT_STATS_DUMP_LOCK_PER_NODE` in `compose.yml`), so none of them waits on, or holds up, the
legacy fleet's stats servers, which share one lock.

A server recreate holds the node's deploy lock while it runs: up to 15 minutes for the drain, 16
for the stop and 15 for the health wait, about 45 at worst. Every other deploy on the node waits
for it, Piri's and Ingot's included, and gives up after an hour. Merge a new server pin when no
other deploy is due; a window that limits server recreates to set hours comes in a later change.

## The ledger over the VPN

compat-ledger-pgbouncer reaches the ledger through the site-to-site VPN, which admits only the
Docker networks in `VPN_DOCKER_NETWORKS`. The first compat deploy creates `filone-compat`, and
`setup-vpn.sh` refuses a network that does not exist yet, so the order is: deploy, then run
`setup-vpn.sh` again with `VPN_DOCKER_NETWORKS="filone filone-compat"`. Reconcile never changes the
VPN. Leave `VPN_PSK_SOURCE` unset: the script reuses the keys already installed, which survive a
reboot. Its other inputs are as [Set up the database VPN](set-up-database-vpn.md) lists them.
