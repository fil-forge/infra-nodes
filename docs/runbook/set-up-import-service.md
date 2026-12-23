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
| `tls_cert`, `tls_key` | the service's certificate, with the capture CA after it, and its key, PEM. `import-ca.sh server` writes both |
| `client_ca` | the CAs the service accepts client certificates from, PEM. `import-ca.sh trust` writes it: the capture CA, and during a switch from an earlier CA that one too |
| `ledger_dsn` | the ledger's libpq DSN, without a password. `deploy-import.sh` refuses one that carries a password |
| `ledger_password` | the ledger role's password, which goes into a libpq password file |
| `s3_access_key_id`, `s3_secret_key` | the Ingot access key the service reads packs with |
| `site_secret` | the site secret every pack's keys derive from, as base64 of exactly 32 bytes. `deploy-import.sh` refuses any other value, as the service does: one that is not standard padded base64 on one line, or that decodes to another length, such as a secret written as hex, whose 64 characters decode to 48 bytes |
| `registry_username`, `registry_token` | a read-only pull credential for the image's private registry |
| `buckets` | optional: the buckets the service assigns accounts to, one `<bucket> <space DID>` line a bucket in fill order. `scripts/host/create-estate-buckets.sh` writes it; [Create the estate's buckets](set-up-estate-buckets.md) says how. Without it every account's packs go to `IMPORT_SERVICE_S3_BUCKET` |

The site secret lives in the node's OpenBao and on no persistent disk. Every deploy renders it, as
the base64 OpenBao holds followed by a newline, into a memory-backed file the service reads once at
start.
Every pack the service accepts is sealed under keys derived from it, so replacing it once packs
exist makes them unreadable. Write it once, before the first import, and never again.

The certificates and the CA come from [the capture CA](#capture-ca), whose `server` and `trust`
create the path, so on a new node run those two first: `kv patch` fails on a path that does not
exist. No other value may hold a quote or a line break, except `buckets`, which
`create-estate-buckets.sh` writes. Store them with the `bao_exec`
helper defined under
[the eu-central-3 staging appliance](../RUNBOOK.md#the-eu-central-3-staging-appliance-on-serverscom),
with `patch`, each from a root-only file or from a prompt so no value lands in the shell's history:

```sh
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

`deploy-import.sh` renders the files, the site secret's and the bucket list's included, into
`/run/fil-one/secrets/import-service/`, owned by the service's user (uid 10001) and read-only,
and the rest into `/run/fil-one/secrets/import-service.env`, root-only. It pulls the image only
when the host does not have it, logging in through a Docker configuration directory on the same
tmpfs that it removes after the pull, so no registry credential is left on the disk.

## Capture CA

The service's server certificate and the capture boxes' client certificates come from one CA in
the PKI engine of the node's OpenBao, at `import-pki`. Its key is generated there and never leaves.
It is EC P-256 and valid for two years; the certificates it issues are valid for 180 days, and
OpenBao refuses one that would outlive the CA. `scripts/host/import-ca.sh` does everything below.
Each subcommand checks what OpenBao returned with `openssl verify -x509_strict`, the check the
boxes' Python 3.13 client makes, prints each certificate's subject, issuer and expiry, and warns
about one that runs out within 30 days, or about the CA once it has less than 210 days left.

Three tokens reach it:

| Token | Kept | Can |
|---|---|---|
| the root token | 1Password | `init` and `server` |
| the issuer token | 1Password, never on the node | sign a box's CSR under the `client` role, and nothing else |
| the host token | `/etc/fil-one/bao-token` | read the CA and list and read the certificates it issued, and `trust`. It signs nothing |

A token goes in on stdin, asked for without echo at a terminal.

Nothing alerts on these certificates' expiry yet. The host token can read them for an exporter, but
none is built, so track the server certificate's 180 days and the CA's two years by hand.

### Set it up

```sh
scripts/host/import-ca.sh init
```

It enables the mount, raises its maximum lease to two years, generates the CA unless one exists,
writes the `server` and `client` roles and the `import-ca-issuer` policy, and adds the CA's read
lines to the `filone-host` policy. It then mints the issuer token and prints it once: store it in
1Password before closing the session. The token lapses 32 days after it was minted or last used,
since OpenBao caps a token's period at that; each `sign` renews it. A re-run of `init` keeps the
CA, mints a new issuer token and revokes the earlier one, so it is also how a lapsed or exposed
issuer token is replaced.

### A box's certificate

The box makes its own key and keeps it in a root-only 0600 file on its persistent disk, never on
tmpfs, and sends only a CSR:

```sh
install -m 0600 /dev/null box-key.pem
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout box-key.pem -subj /CN=capture-N -out box.csr
```

On the appliance, with the CSR copied over:

```sh
scripts/host/import-ca.sh sign capture-N box.csr >capture-N.pem
```

It asks for the issuer token and prints the certificate. The name must be in
`IMPORT_SERVICE_ALLOWED_CLIENTS` and match `capture-*`, the client role's pattern; the
certificate's common name is the name given here, whatever the CSR says. The box verifies the
service against the CA's certificate, which the host token reads:
`bao_exec read -field=certificate import-pki/cert/ca`.

### The service's certificate and trust

```sh
scripts/host/import-ca.sh server --ip <the appliance's public address>
scripts/host/import-ca.sh trust              # or trust --with-old during a switch
scripts/host/deploy-import.sh
```

`server` asks for the root token, issues a certificate with the common name `import-service` and
the address as its IP SAN, and writes it to `tls_cert` and `tls_key`. `trust` sets `client_ca` to
the capture CA, and with `--with-old` to the capture CA and the earlier CA in
`filone/import-ca#ca_cert`. Neither restarts anything: the next `deploy-import.sh` renders the
files and recreates the service, which drops connections for a few seconds while the boxes retry.

Before the server certificate's 180 days run out, run `server` again and deploy. A box's
certificate is reissued the same way, with a new CSR.

OpenBao refuses a certificate that would outlive the CA, so from the CA's last 180 days, 18 months
after `init`, `sign` and `server` fail. The scripts do not yet replace a CA: plan the replacement,
a new CA introduced with the switch below, before then.

### Switching from the earlier CA

The service moves to the capture CA with no outage, in this order, deploying after each step:

1. `init`.
2. `trust --with-old`. The service accepts boxes under either CA. It also checks the service's
   current certificate strictly against both CAs and warns if it fails, since a reinstalled box
   would then refuse the service. Reissue that certificate under the earlier CA so it passes
   before reinstalling any box; `server` cannot help yet, as boxes not yet reinstalled trust only
   the earlier CA.
3. Reinstall each box with a key and certificate from `sign`, and with both CAs as the CA it
   verifies the service against, since the service still presents its old certificate.
4. Once every box is reinstalled, `server --ip <address>`. The service now presents a certificate
   from the capture CA.
5. `trust`. The service accepts boxes under the capture CA alone.
6. Delete the earlier CA, its key included, with every version of it. This takes the root token,
   since the host token deletes nothing:

   ```sh
   read -rsp 'root token: ' BAO_TOKEN; echo; export BAO_TOKEN
   docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN filone-openbao \
     bao kv metadata delete -mount=filone import-ca
   unset BAO_TOKEN
   ```

   The OpenBao snapshots already uploaded still hold the old key until they age out.
7. Drop the earlier CA from each box's trust file at its next reinstall.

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

## Testing

The service runs on prod/us-east-2 as eight replicas. Its scripts have stub tests
(`scripts/host/tests/import-firewall.test.sh`, `deploy-import.test.sh`, `import-ca.test.sh` and
`report-import-certs.test.sh`, and the import service's cases in `lib.test.sh` and `reconcile.test.sh`).
CI also checks the load balancer's config with its pinned HAProxy, starts the pinned PgBouncer on a
rendered config, and runs `import-ca.sh` against the pinned OpenBao in dev mode, finishing with a
mutual-TLS handshake under Python 3.13 using the certificates it issued. The capture CA has not yet
been set up on the appliance.
