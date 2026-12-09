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
  every record it writes, so it terminates TLS itself and the platform's Caddy stays out of its
  path. Its port is published on IPv4 alone, on `IMPORT_SERVICE_PORT` (8080, the port the
  provider's firewall passes from the clients), which Docker translates to 8443, the port it
  listens on in its container. With `IMPORT_SERVICE_WORKERS` set, a proxy of its own takes the
  TLS, the port and the address ([Running several workers](#running-several-workers)).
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
  deploy renders its certificates. Once the service has a container, or has once come up healthy,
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
| `IMPORT_SERVICE_WORKERS` | `node.env` | empty for one process, or 1 to 64 workers behind the proxy ([Running several workers](#running-several-workers)) |
| `IMPORT_SERVICE_THREADS` | `node.env` | imports each process runs at once, 16 by default |
| `IMPORT_PROXY_IMAGE` | `apps/versions.env` | the proxy's Caddy, the same pin as the platform's |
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

## Running several workers

One process imports one round at a time per thread, on one CPU's worth of Python. With
`IMPORT_SERVICE_WORKERS` set to a number, `deploy-import.sh` adds `apps/import-workers.yml` to the
compose file, and the service runs that many worker processes instead:

- **The workers** listen on Unix sockets in `/run/fil-one/import-sockets`, which the deploy creates
  for the service's user and which only the service and the proxy mount. The service publishes no
  port and gives up its fixed address. Each worker runs `IMPORT_SERVICE_THREADS` imports at once
  and opens its own ledger connections, up to workers × (threads + 10) in all.
- **The proxy**, `import-proxy`, is a Caddy of its own
  (`apps/config/import-proxy/Caddyfile`), not the platform's. It takes the published port and the
  fixed address, listens on 8443, and terminates the mutual TLS with the service's certificate,
  key and client CA, so `import-firewall.sh` filters it unchanged. It sends the verified client
  certificate to the worker in `X-Ist1-Client-Cert`, overwriting any value the client sent, and a
  worker reads that header on its socket alone. The allow-list stays in the workers.
- **Affinity.** A worker holds its imports' states in memory and a box polls the worker that took
  its import, so the proxy sends every request for one account to one worker, and each box's
  events and node summaries to one worker. The key is hashed over the healthy workers, so a worker
  that fails moves only its own accounts. The ledger keeps an account's rounds in order without
  this: a commit locks the account and checks the head's sequence, and the serving lease belongs
  to the site, which every worker shares.
- **Health.** The service's container is healthy when every worker answers `GET /healthz` on its
  socket. The proxy checks the same path every 5 seconds and takes a worker out after three misses
  in a row, and its own container is healthy when its admin endpoint answers. The service's
  supervisor checks it every 10 seconds, from a minute after a worker starts, and kills a worker
  that misses three in a row, so a frozen worker restarts as one that exits does. The deploy
  starts the service and waits for it before it starts the proxy.

Worker mode needs an image that has it. `deploy-import.sh` asks the pinned image for its
supervisor before it starts anything, and stops with a message when it has none, so leave
`IMPORT_SERVICE_WORKERS` empty until `IMPORT_SERVICE_IMAGE` pins such a release. Empty, the deploy
runs the service as one process, exactly as before, and removes a proxy an earlier deploy left.
That is also the rollback: empty the setting and deploy. Running imports are dropped on either
switch, and the boxes send their manifests again, as after any restart.

Switching on, start with one worker, then check through the proxy, from a client:

- a client whose certificate the CA signed and whose name is on the list gets its answers, and
  one whose name is not gets 403;
- an address off the client list is still dropped;
- the proxy serves the service's certificate to a client that sends no server name, which is how
  a box dials an address. The deploy gives it the first subject alternative name in the
  certificate for that.

Then raise the count. Each worker's metrics carry `instance="<node>/import-service/<i>"`, so
dashboards that read the service's metrics sum over `instance`.

## Take it off the node

To take the service off the node, remove it from `compose.yml` and its settings from `node.env` and
`versions.env`, and once that is deployed:

```sh
docker rm -f filone-import-proxy filone-import-service
# First, so no reconcile pass loads the table again.
rm -f /mnt/data/fil-one/control/state/import-retry /mnt/data/fil-one/control/state/apps-import-service.sha256 \
  /mnt/data/fil-one/control/state/apps-import-proxy.sha256
nft delete table ip filone_import
rm -rf /run/fil-one/secrets/import-service /run/fil-one/secrets/import-service.env /etc/fil-one/import-clients \
  /run/fil-one/import-sockets
```

## Not yet run on a host

The scripts are tested only against stubs
(`scripts/host/tests/import-firewall.test.sh`, and the import service's cases in `lib.test.sh` and
`reconcile.test.sh`). Not yet exercised: `deploy-import.sh` itself on a host, the `filone_import`
table as `nft` parses it, the drop on real translated traffic, the fixed address on the filone
network, the image and its healthcheck under this compose file, the ledger over the VPN, reads from
Ingot over the filone network, the password file, certificate files and site secret file as the
service reads them, the registry login and pull, and the workers behind the proxy. The proxy's
Caddyfile has run only against stand-in workers, outside a container. No image has been released, so the service
has never started on this node.
