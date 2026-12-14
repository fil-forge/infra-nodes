# Set up the import service on the prod/us-east-2 appliance

This follows the host's bootstrap in
[the prod/us-east-2 appliance's setup](../RUNBOOK.md#the-produs-east-2-appliance-on-ist-1).

The import service is the `import-service` service in `nodes/prod/us-east-2/apps/compose.yml`.
`scripts/host/deploy-import.sh` deploys it, run last by every apps deploy and retried on its own by
reconcile while it is failing. Until every one of its settings is filled in, that script names the
ones left, starts nothing, removes a container an earlier deploy left, and lets the rest of the
apps deploy as usual. Removing that container fires central's "Appliance container is not running"
alert for `import-service`, which stays on until it is silenced or the service is deployed again,
so silence it before setting a value back to `PLACEHOLDER` on purpose. Bring the service up after
[the database VPN](set-up-database-vpn.md) and after
[the apps](../RUNBOOK.md#6-onboarding-then-the-apps), since it needs both: its ledger is in
central's VPC, and it reads packs back from Ingot.

How it is wired:

- **Its own mutual TLS.** The client certificate's common name is the key of its allow-list and of
  every record it writes, so it terminates TLS itself and Caddy stays out of its path. Its port is
  published on IPv4 alone, on `IMPORT_SERVICE_PORT` (8080, the port the provider's firewall passes
  from the clients), which Docker translates to 8443, the port it listens on in its container.
- **No second port for Ingot.** Caddy already publishes Ingot on 443 at every host address, under
  `INGOT_HOSTNAME` with a certificate it obtains itself, and nothing on the host filters that
  port. Clients upload their packs there like any S3 client, path-style.
- **The filone network.** The VPN's table source-NATs the filone network's traffic
  into the tunnels, so the service reaches the ledger from there, and it reaches Ingot at
  `http://ingot:9000` as rag-engine does on staging. The service refuses to listen on the wildcard
  address, so `deploy-import.sh` gives it the last usable address of the network's subnet and stops
  if another container holds that address.
- **The firewall.** UFW does not filter a port Docker publishes. `scripts/host/import-firewall.sh`
  loads the nftables table `filone_import`, which drops every connection Docker translated to the
  service's container port, 8443, unless it comes from an address in `/etc/fil-one/import-clients`.
  An empty or missing list closes the port to everyone. `deploy-import.sh` applies the list on
  every run, before it starts the service. After a reboot the service cannot start until that
  deploy renders its certificates, and with replicas the load balancer cannot start until that
  deploy creates its empty directory on the secrets tmpfs, which it does only after loading the
  table. Once the service has a container, or has once come up healthy,
  every reconcile pass applies the list as well, so a table flushed or deleted by hand, or a client
  set changed by hand, is back within five minutes. When a pass finds the table gone and cannot
  load it, it stops the service, which fires the container alert, and the next pass's deploy loads
  the table before it starts the service again.

## Settings and secrets

Its settings:

| Setting | Where | Value |
|---|---|---|
| `IMPORT_SERVICE_IMAGE` | `apps/versions.env` | `<image>:<release tag>@sha256:<digest>`, from the release notes of the repository that publishes it |
| `IMPORT_SERVICE_ALLOWED_CLIENTS` | `node.env` | the client certificates' common names, comma-separated. This repository is public, so the names must say nothing about a client but which one it is |
| `IMPORT_SERVICE_LEASE_HOLDER` | `node.env` | the site's name in its serving leases |
| `IMPORT_SERVICE_S3_BUCKET`, `IMPORT_SERVICE_S3_PREFIX` | `node.env` | the Ingot bucket the clients upload packs to, and its key prefix if any |
| `IMPORT_SERVICE_RECOVERY_PUBLIC_KEY` | `node.env` | the estate recovery public key, hex |
| the client addresses | `/etc/fil-one/import-clients` on the host | the source IPv4 addresses or networks of the clients, one per line |

Its secrets, in the node's OpenBao at `filone/import-service`:

| Field | What |
|---|---|
| `tls_cert`, `tls_key` | the service's certificate, with its chain, and its key, PEM |
| `client_ca` | the CA that signs the clients' certificates, PEM |
| `ledger_dsn` | the ledger's libpq DSN, without a password. `deploy-import.sh` refuses one that carries a password |
| `ledger_password` | the ledger role's password, which goes into a libpq password file |
| `s3_access_key_id`, `s3_secret_key` | the Ingot access key the service reads packs with |
| `site_secret` | the site secret every pack's keys derive from, as base64 of exactly 32 bytes. `deploy-import.sh` refuses any other value, as the service does: one that is not standard padded base64 on one line, or that decodes to another length, such as a secret written as hex, whose 64 characters decode to 48 bytes |
| `registry_username`, `registry_token` | a read-only pull credential for the image's private registry |

The site secret lives in the node's OpenBao and on no persistent disk. Every deploy renders it, as
the base64 OpenBao holds followed by a newline, into a memory-backed file the service reads once at
start.
Every pack the service accepts is sealed under keys derived from it, so replacing it once packs
exist makes them unreadable. Write it once, before the first import, and never again.

No value may hold a quote or a line break, except the PEMs. Store them with the `bao_exec` helper
defined under
[the eu-central-3 staging appliance](../RUNBOOK.md#the-eu-central-3-staging-appliance-on-serverscom),
`put` for the first field and `patch` for the rest, each from a root-only file or from a prompt so
no value lands in the shell's history:

```sh
bao_exec kv put -mount=filone import-service tls_cert=- <server.pem
bao_exec kv patch -mount=filone import-service tls_key=- <server-key.pem
bao_exec kv patch -mount=filone import-service client_ca=- <client-ca.pem
read -rsp 'ledger password: ' value; echo
bao_exec kv patch -mount=filone import-service ledger_password=- <<<"$value"
# ... and the same for each remaining field but site_secret
unset value
```

Store the site secret the clients seal their packs under. Its file, the one the capture tools
read with `--site-secret-file`, already holds it as base64 of exactly 32 bytes, so it is stored as
it is, without its surrounding whitespace. Copy the file to the host's `/run` tmpfs through the
jump host, readable by root only, then write it only if the field is still empty, and remove the
copy:

```sh
if bao_exec kv get -mount=filone -field=site_secret import-service >/dev/null 2>&1; then
  echo 'site_secret is already stored; leave it'
else
  tr -d '[:space:]' </run/site-secret | bao_exec kv patch -mount=filone import-service site_secret=-
fi
rm /run/site-secret
```

A stored value the service would refuse stops `deploy-import.sh` while it renders the files, before
it starts the service, with a message naming the field.

`deploy-import.sh` renders the files, the site secret's included, into
`/run/fil-one/secrets/import-service/`, owned by the service's user (uid 10001) and read-only,
and the rest into `/run/fil-one/secrets/import-service.env`, root-only. It pulls the image only
when the host does not have it, logging in through a Docker configuration directory on the same
tmpfs that it removes after the pull, so no registry credential is left on the disk.

## The client list

Write the client list, then load it and check it:

```sh
install -m 0600 /dev/null /etc/fil-one/import-clients   # once
"${EDITOR:-vi}" /etc/fil-one/import-clients             # one address or network per line
scripts/host/import-firewall.sh
scripts/host/import-firewall.sh status
```

The script refuses a line that is not an IPv4 address or a network with no host bits set, an entry
that overlaps another, and `0.0.0.0/0`, and a refused list changes nothing. It replaces the whole
table in one load, so an address taken off the list loses its access, open connections included.
It touches no other table and no UFW rule. A second run with the same list loads nothing.
`status` reports the addresses the loaded table's client set holds, and fails when they differ
from the list.

The table filters only what reaches the host. When the provider runs a firewall or translates the
host's address in front of it, as `VPN_BEHIND_NAT` allows for the VPN, that firewall must also
pass TCP to `IMPORT_SERVICE_PORT` from the clients' addresses, and the translation must forward
the port to the host.

## Deploy and check

Commit the settings, then deploy and check the service:

```sh
scripts/host/deploy-import.sh
docker ps --filter name=filone-import-service   # healthy
```

The healthcheck opens a TLS handshake with no client certificate, which the service refuses; that
refusal is the healthy answer. A client with a certificate the CA signed, whose common name is in
`IMPORT_SERVICE_ALLOWED_CLIENTS` and whose address is on the list, then reaches it at
`https://<host's public address>:<IMPORT_SERVICE_PORT>`.

Then enable the certificate expiry report, which writes when the CA, the server certificate and
each allow-listed client's certificate expire for Alloy, every fifteen minutes
([the series](../observability.md#the-import-services-certificates)):

```sh
systemctl enable --now filone-import-certs.timer
```

## Running replicas

The service can run as several identical replicas instead of one process. The ledger holds every
import's state, so any replica answers any request: a box's poll may land on another replica than
the one running its import, and a replica that stops or crashes hands its imports to the others
once their leases run out, within 90 seconds. Each replica terminates its own mutual TLS, as the
single process does. `IMPORT_SERVICE_REPLICAS` in `node.env` sets the count: empty is the one
process, and a number from 2 to 16 runs that many, with two more containers from
`apps/import-replicas.yml`:

- **`filone-import-lb`**, HAProxy in plain TCP mode. It publishes `IMPORT_SERVICE_PORT` in place of
  the service, listens on 8443 in its container, so `import-firewall.sh`'s table guards it
  unchanged, and passes each connection to the replica with the fewest, with no stickiness. It
  finds the replicas through Docker's DNS and sends a replica traffic once its plain-HTTP
  `/healthz` on port 8081 has answered twice, a new replica included, and stops after three
  missed checks, about 15 seconds. A connection a replica refuses goes, on its last retry, to
  another replica. `/healthz` calls no ledger, so a ledger outage leaves every replica up and the
  boxes get 503s, which they retry. `config/import-lb/haproxy.cfg` holds its settings.
- **`filone-import-pgbouncer`**, PgBouncer in transaction mode, between the replicas and the
  ledger. The replicas reach it over the filone network with SCRAM and no TLS; it reaches the
  ledger with TLS verify-full against the RDS roots, over the database VPN. `deploy-import.sh`
  renders its `pgbouncer.ini` and auth file into `/run/fil-one/secrets/import-pgbouncer/` from
  `ledger_dsn` and `ledger_password`, and gives the replicas a DSN that names PgBouncer. The
  DSN's `connect_timeout` becomes PgBouncer's connect and queue timeouts, its `keepalives*`
  PgBouncer's, and an `options=-cname=value` a `SET` on each server connection. Its
  `tcp_user_timeout` of 30 seconds drops a server connection whose sent data goes unacknowledged
  that long, so a query on a dead VPN path fails instead of hanging; that is well inside the
  90-second import lease, with room for the next 30-second renewal. A DSN in URI form,
  with an `sslmode` other than `verify-full`, or with any keyword it cannot map stops the deploy,
  naming the keyword. The pool holds 45 server connections a replica, enough that no replica
  thread waits for one; raise `IMPORT_PGBOUNCER_POOL_PER_REPLICA` in `scripts/host/lib.sh` with
  `IST1_IMPORT_THREADS` in `compose.yml`.

To turn replicas on:

1. Apply the ledger's schema version 5 and its runtime grants to the ledger, as the import service's
   release notes say. An image that keeps its state in the ledger refuses to start without them,
   one process included, so this comes before the pin of such an image too: with the schema
   missing, `deploy-import.sh` leaves the retry marker and the old container gone.
2. Pin an image that keeps its state in the ledger. Such an image carries the label
   `io.fil-one.import-service.stateless=5`; `deploy-import.sh` refuses replicas of an image without
   it before it starts anything, since an older image keeps its imports in process memory.
3. Set `IMPORT_SERVICE_REPLICAS` in `node.env` and merge.

The deploy brings up PgBouncer, then the replicas, then the load balancer, each healthy before the
next, so the load balancer takes the port only once the single process has given it up. Check it:

```sh
docker compose -p filone-apps ps import-service import-lb import-pgbouncer   # every one running
docker logs filone-import-lb 2>&1 | grep -i 'replicas/'                      # backend up and down
```

and, on the ledger, which replica holds each running import and whether its lease is live:

```sql
SELECT account_id, holder, lease_expires > now() AS live
FROM pack_ledger.imports WHERE state = 'running';
```

A replica whose `/healthz` stops answering leaves the load balancer's rotation within about 15
seconds, and its imports pass to the other replicas once their leases run out. Every
reconcile pass restarts a replica Docker reports unhealthy on its own, leaving the others serving,
and logs `import-service: container <id> is unhealthy; restarting it alone`; an apps deploy or a
retry of `deploy-import.sh` does the same. A restart that fails is a warning, and the next pass
tries again. The single process is not restarted this way: its deploy recreates it. Changing the count recreates every replica at once, which drops connections for a few
seconds; the boxes retry a refused connection for about a minute.

To go back to one process, empty `IMPORT_SERVICE_REPLICAS` and merge. The deploy removes
`filone-import-lb` and `filone-import-pgbouncer` and its rendered files, then recreates the single
container with its fixed address and published port. The ledger's tables stay.

## Take it off the node

To take the service off the node, remove it from `compose.yml` and its settings from `node.env` and
`versions.env`, and once that is deployed:

```sh
systemctl disable --now filone-import-certs.timer
docker rm -f filone-import-service filone-import-lb filone-import-pgbouncer
docker ps -aq --filter label=com.docker.compose.service=import-service | xargs -r docker rm -f
# First, so no reconcile pass loads the table again.
rm -f /mnt/data/fil-one/control/state/import-retry /mnt/data/fil-one/control/state/apps-import-*.sha256
nft delete table ip filone_import
rm -rf /run/fil-one/secrets/import-service /run/fil-one/secrets/import-service.env \
  /run/fil-one/secrets/import-pgbouncer /run/fil-one/secrets/import-lb /etc/fil-one/import-clients
```

## Not yet run on a host

The scripts are tested only against stubs
(`scripts/host/tests/import-firewall.test.sh`, `deploy-import.test.sh` and
`report-import-certs.test.sh`, and the import service's
cases in `lib.test.sh` and `reconcile.test.sh`); CI also checks the load balancer's config with
its pinned HAProxy and starts the pinned PgBouncer on a rendered config. Not yet exercised: `deploy-import.sh` itself on a host, the `filone_import`
table as `nft` parses it, the drop on real translated traffic, the fixed address on the filone
network, the image and its healthcheck under this compose file, the ledger over the VPN, reads from
Ingot over the filone network, the password file, certificate files and site secret file as the
service reads them, and the registry login and pull. No image has been released, so the service
has never started on this node. Replicas have never run anywhere: the load balancer's DNS
discovery and health checks, PgBouncer's connection to the ledger over the VPN, the switch from
one process and back, and a replica stopped mid-import with its import taken over by another.
