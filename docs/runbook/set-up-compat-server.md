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

Clients reach it through two TLS routers, `compat-router-storage` and `compat-router-fetch`, each on
443 of a public address of its own, since clients send no SNI. A router reads the login's account,
looks up its shard through compat-pgbouncer, and relays the session to that shard. The routers start
only once their image, both addresses and Caddy's bind address are set; until then the server runs
without them, and a deploy removes any router left from before.

## Before switching it on

- **The tunnel and the database VPN are up.** compat-pgbouncer reaches the legacy account database over the
  WireGuard tunnel, and compat-ledger-pgbouncer reaches the pack ledger in Aurora over
  [the database VPN](set-up-database-vpn.md).
- **The legacy account database has the shards' topology rows**: the data center, 32 one-node clusters and nodes,
  and their `service_workers` rows.
- **The data volume.** `/mnt/data/fil-one/compat` is a dataset on drives mirrored across two
  devices: an upload exists only there until it commits. The bind has `create_host_path: false`,
  so the server does not start until the dataset is mounted. `deploy-compat.sh` stops while it
  is not a mount point, and gives its root to the shards' user, uid 10001, the first time.
  `bootstrap-prod-us-east-2.sh` creates it, 200 GiB on the state pool, when it is missing, so run
  the bootstrap again before the first deploy.
- **The lab check.** A commit killed halfway, and an Ingot upload that fails, both still land.
- **For the routers, their read-only role.** The account database has `ist1_router_reader`, a login
  role with `default_transaction_read_only` on, `USAGE` on the `public` schema, and `SELECT` on only
  the columns the lookup reads: `avatar (username, storage_node_id)` and
  `service_workers (storage_node_id, ip_addr, port, service_name, enabled)`. Its password goes in
  OpenBao below.

## Settings

In `nodes/prod/us-east-2/node.env`:

| Setting | What it is |
|---|---|
| `COMPAT_ENABLED` | `true` to run the project |
| `COMPAT_DATA_CENTER_NAME` | the shards' data center name in the account database's topology rows; each shard is the cluster `<name>-NN` |
| `COMPAT_PACK_S3_BUCKET` | the bucket new packs go to when there is no bucket list |
| `COMPAT_STORAGE_PUBLIC_ADDRESS`, `COMPAT_FETCH_PUBLIC_ADDRESS` | the IPv4 addresses on the host that the storage and fetch routers publish 443 on, one per client name: each public address itself, or, behind the provider's NAT, the local address it forwards 443 to. Empty until the host has them |
| `CADDY_BIND_ADDRESS` | the host's address for the primary public address, which Caddy then publishes 80 and 443 on alone. The routers need it set, and different from both of theirs, since Caddy otherwise holds 443 on every address |
| `COMPAT_SUBNET` | the compat network's subnet, a private IPv4 range free on the host and apart from the VPC's and the tunnel's. The server takes its last usable address and compat-pgbouncer the one below, so neither moves on a recreate: the account database's routing rows name the server's address, and the tunnel's rules match compat-pgbouncer's. `deploy-compat.sh` prints both. Changing it means switching the project off for one pass first, since Compose does not change a network's subnet in place |

The recovery public key and the serving lease name are the import service's,
`IMPORT_SERVICE_RECOVERY_PUBLIC_KEY` and `IMPORT_SERVICE_LEASE_HOLDER`: one appliance is one site.
With two lease names, a login is refused for up to 90 seconds after the import service touches the
account. The server's and the routers' images are pinned in `compat/versions.env`.

Set `CADDY_BIND_ADDRESS` in a commit of its own, before the routers' addresses: the platform deploy
recreates Caddy for it, which drops the node's public HTTPS for the few seconds Caddy takes to start.
To take the routers off, clear their addresses first and `CADDY_BIND_ADDRESS` in a later commit, so
the routers are gone before Caddy takes 443 on every address again.

In the node's OpenBao, path `compat`:

| Field | What it is |
|---|---|
| `accounts_dsn` | the account database's DSN in keyword form, without a password and without TLS: `host`, `port`, `dbname`, optionally `connect_timeout` |
| `db_password_storage_server`, `db_password_locker` | the passwords of the account database's roles `pandora_storage_server` and `locker` |
| `ledger_dsn` | the pack ledger's DSN in keyword form, without a password, with `sslmode=verify-full` |
| `ledger_password` | the ledger role's password |
| `s3_access_key_id`, `s3_secret_key` | the server's own Ingot service key on the estate tenant, with the estate key's permissions. The capture boxes hold the estate key, which is revoked when capture ends, so the server does not share it |
| `registry_username`, `registry_token` | a read-only pull credential for the server's and the routers' private images |
| `router_certificate`, `router_key` | the routers' client-facing certificate chain and its private key, in PEM. Both routers serve the same pair. Needed only once the routers are configured |
| `db_password_router` | the password of the routers' role `ist1_router_reader`. Once it is set, compat-pgbouncer's auth file has the role whether or not the routers are configured, so turning them on or off leaves PgBouncer running; adding it recreates compat-pgbouncer once. The routers need it |

The site secret and the bucket list are the import service's, `import-service#site_secret` and
`import-service#buckets`, so the server opens the packs the import service recorded and writes new
ones across the same buckets.

The database passwords are minted in central's secret store, which has no path into the node's
OpenBao yet; they are copied in by hand.

### The routers' certificate

For the first prod test the routers serve a self-signed pair, made on the appliance and written
straight into OpenBao, so the key never leaves the host or touches its disk. The test client runs
with certificate checking off. A SpiderOak-signed pair replaces it before any customer account
moves, written to the same two fields.

The key is RSA: every cipher suite the routers offer for the 7.5.x client's TLS 1.0 signs or
exchanges keys with RSA, so an ECDSA key fails the handshake. Run this as the operator on the
appliance; the key stays in a shell variable, and `openssl` reads it through a pipe:

```sh
bao_exec() {
  BAO_TOKEN="$(cat /etc/fil-one/bao-token)" docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 \
    -e BAO_TOKEN filone-openbao bao "$@"
}
key="$(openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048)"
cert="$(openssl req -x509 -new -sha256 -days 365 -key <(printf '%s\n' "$key") \
  -subj /CN=ist1-router-test)"
bao_exec kv patch -mount=filone compat router_certificate=- <<<"$cert"
bao_exec kv patch -mount=filone compat router_key=- <<<"$key"
unset key cert
```

`kv patch` keeps the entry's other fields; `kv put` would delete them. Check what OpenBao holds:
the certificate's subject and expiry, and that the key matches it, comparing hashes of the two
public keys so neither key is printed. Each read takes `</dev/null`, because `docker exec -i`
otherwise waits on the terminal:

```sh
bao_exec kv get -mount=filone -field=router_certificate compat </dev/null |
  openssl x509 -noout -subject -enddate
c=$(bao_exec kv get -mount=filone -field=router_certificate compat </dev/null |
  openssl x509 -noout -pubkey | sha256sum)
k=$(bao_exec kv get -mount=filone -field=router_key compat </dev/null |
  openssl pkey -pubout | sha256sum)
[ -n "$c" ] && [ "$c" = "$k" ] && echo "key matches" || echo "MISMATCH"
unset c k
```

Plain `kv get` of the entry prints the key, so list its fields from the JSON names only:
`bao_exec kv get -format=json -mount=filone compat </dev/null | grep -o '"[a-z_]*":' | sort -u`.

Replacing the pair leaves the old key in the entry's earlier versions. Destroying them takes a token
whose policy allows `filone/destroy/compat`; the host token's does not.

The next `deploy-compat.sh` renders both files and recreates the routers. Nothing alerts on this
certificate's expiry: it runs a year, past the first prod test, and the SpiderOak-signed pair
replaces it.

## Deploys

`deploy-compat.sh` renders the secrets into `/run/fil-one/secrets/compat/` and `compat.env`, pulls
the server's and the routers' images with a registry login that lives on the secrets tmpfs only for
the pull, then deploys compat-pgbouncer, compat-ledger-pgbouncer, the server and the two routers,
each healthy before the next. It recreates a service only when its image, its definition or a file
it reads changed. A new certificate recreates both routers, and a router recreate drops only its
own clients' sessions. A server recreate leaves the routers running: a client that logs in while its
shard is down is held unread for a minute (`ROUTER_HOLD`) and then closed, so clients do not
reconnect in a tight loop while the shards start.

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
