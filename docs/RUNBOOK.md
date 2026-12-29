# Runbook

Bringing up a FilOne Appliance node, and what to do when one misbehaves.

- [Prerequisites in other repositories](#prerequisites-in-other-repositories)
- [Bringing up a node](#bringing-up-a-node)
- [Day-to-day operations](#day-to-day-operations)
- [Re-onboarding after identity loss](#re-onboarding-after-identity-loss)
- [When something is wrong](#when-something-is-wrong)

## Prerequisites in other repositories

**The transit key at central**, in infra-central, on the existing `transit/` mount. Without it the
node's OpenBao starts and stays sealed, and nothing else on the node can run. It is created by
adding this node's region label to `appliance_regions` in the stage's `terraform.tfvars` and
applying, which infra-central's
[appliance onboarding guide](https://github.com/fil-forge/infra-central/blob/main/docs/appliance-onboarding.md)
covers.

That guide is the other half of steps 4 and 6 below. Whoever runs infra-central mints the unseal
token, supplies the payer address and registers the node; nothing in this repository can do any of
that, and nothing in that one can read this node's keys.

## Bringing up a node

A node's host decides how it is built. The eu-central-3 appliance is bare metal that already runs
Lotus, Caddy and Alloy; Terraform only points DNS at it. The prod/us-east-2 appliance is bare metal
on the IST-1 host, with its state on a ZFS pool and Caddy and Alloy in its platform project. Each
stage has one node, so step 3 names both. The differences between them come from hosting.

Steps 1 and 2 are the same for any node. Step 3 is where they differ. Steps 4 to 7 are one
procedure run with the values step 3 establishes.

### 1. The state bucket, once per account

```sh
cd terraform/envs/bootstrap/nonprod
```

Every node's root keeps its state in a bucket this root creates, one per AWS account. The
`bootstrap/nonprod` root keeps its own state there too, so its first apply cannot use the S3 backend. Comment out the `backend "s3"` block in
`versions.tofu`, apply against the local backend, restore the block, and migrate:

```sh
tofu init
tofu apply
# restore the backend block, then:
tofu init -migrate-state
```

Every node's root after this one is ordinary: `tofu init` and go.

### 2. The node.env values

A node's `node.env` describes the node and the accounts it talks to, and the values below name
those accounts rather than anything in this repository. A new node needs its own copy of them, and
the deploys in steps 5 and 6 refuse to run while any is still the
placeholder it was committed with. Set them in the checkout, commit and merge: the node resets to
`origin/main` on every reconcile pass, so an edit made on the box is gone within five minutes.

`GRAFANA_LOGS_USER` and `GRAFANA_METRICS_USER` are the Loki and Prometheus instance ids of the
Grafana Cloud stack the node ships to. Both are on the stack's details page in the Grafana Cloud
portal, on the Loki tile and the Prometheus tile, and they differ from each other. Those same two
tiles carry the push URLs, which belong in `GRAFANA_LOGS_URL` and `GRAFANA_METRICS_URL`: each names
the cluster its stack sits on, so another stack pushes elsewhere.

Traces go to the stack's Tempo, which accepts OTLP over gRPC on its own host. Its user id is
Tempo's instance id, which differs from the two above and belongs in `GRAFANA_TRACES_USER`. Without
portal access it can be read from Grafana itself: the stack's traces data source, under
**Connections -> Data sources**, shows it as the basic authentication user, and its URL names the
Tempo host. `GRAFANA_TRACES_URL` is that host and port 443, with no scheme and no path, as in
`tempo-us-central1.grafana.net:443`. OTLP over HTTP to the same host answers 404 at every path
tried, `/v1/traces`, `/tempo/v1/traces` and `/otlp/v1/traces` alike, and the exporter drops each
batch as `Unimplemented`.

Those six lines are per node, and a node whose host already runs Alloy leaves all six out. The
staging appliance is such a node: `nodes/staging/eu-central-3/node.env` has no telemetry block,
and the host
scripts then neither ask for a Grafana push token nor render an Alloy config. It is all six or
none. A node.env that sets some of them stops the deploy, because a node missing one id would
otherwise deploy green and ship nothing.

`PAYER_ADDRESS` is the payer of the stage the node joins. Storage is paid from its Filecoin Pay
deposit, and the central signing service signs each data set and piece addition on its behalf.
It is set in the node's `node.env`. Ask whoever runs infra-central for the address; it is a
public address, so any channel will do.

The payer is a wallet of its own, not the signing service's key: on staging a Safe multisig, and on
prod a mainnet payer wallet. The signing service holds only a session key the payer
grants, and `PAYER_ADDRESS` must name the payer. A data set naming the session key as its payer has
no funds behind it.

`INGOT_LOCAL_BLOB_MAX_BYTES` becomes Ingot's `local_blob_max_bytes`: the byte budget for its cache,
which holds copies of bodies Piri already holds. Bodies still being written count towards it as
their bytes land. Every 30 seconds a sweeper evicts cached bodies, oldest first, down to 90% of it.
Ingot reads 0 as no budget, and its cache then keeps every body until the disk fills, so `provision-apps.sh`
and `deploy-apps.sh` refuse anything but a positive byte count. Where Ingot has a filesystem to
itself, size the budget from that filesystem:

1. Start from 90% of the filesystem's size, the most it can hold before infra-central's "Ingot
   volume free space below 10%" alert fires. The cache stays near the budget, so a budget above
   that line keeps the alert firing. The 40% free-space alert leaves this volume out.
2. Subtract the filesystem's root reserve (5% on ext4), which the alert counts as used.
3. Subtract the ingest rate × 30 seconds, by which usage can exceed the budget between sweeps. With
   no measured rate, use the disk's write throughput: every body is teed there as it streams.
4. Subtract room for the catalog log, `/data/segments`, which the budget does not cover. With
   Ingot's defaults it holds up to 6 shipped segments of 64 MiB per bucket, plus the open and
   unshipped ones.

What is left is the budget. It should also exceed the ingest rate × 10 minutes; below that, the
sweeper evicts bodies written within that window. Ingot's README, "Local disk", has the full sizing
list.

A node where Ingot shares its filesystem is sized from ingest instead, so the budget does not crowd
out what else lives there. Take at least twice the peak ingest rate × 10 minutes, using the highest
median of recent valid runs on [forge-perf](https://fil-forge.github.io/forge-perf/) where the node
has not measured its own, and check it against the largest local blob usage the node has
shown (`max_over_time(sum(ingot_local_blobs_usage_bytes{appliance="<appliance>"})[30d:5m])`). With
everything else on the filesystem and its root reserve, it should leave the filesystem below 60%
used, so the 40% free-space alert stays quiet.

Staging: Ingot's data directory is `/var/lib/fil-one/ingot`, on the host's root filesystem: 15.2 TB
(13.8 TiB) of ext4 on SSD, shared with the OS and Docker, about 1 TB of it in use on 2026-11-04. Postgres is there too, at
`/var/lib/fil-one/postgresql`. The Piris and OpenBao stay on the ZFS pool at `/mnt/data`. forge-perf's highest median from
its valid runs of 19 and 20 October 2026 is 3.96 GB/s, on one m9gd.16xlarge running every service;
ten minutes of that is 2.38 TB, or 2.16 TiB. Twice that is 4.33 TiB, rounded up to 5 TiB, or
5497558138880 bytes. That is over 18 times the 298 GB (278 GiB) local blob usage peak of the 30 days
to 2026-10-26. With the 5% root reserve
and what was already there, it leaves the root filesystem about half used. The staging host is not
the forge-perf box, so its own rate may be lower; the budget errs on the large side.

Prod/us-east-2: Ingot's cache has the `blobcache` pool to itself, and its catalog log has
`ingot/segments` on the state pool. Bootstrap prints the budget, 80% of the cache pool's size,
which leaves room for bodies in flight and keeps at least 17% of the dataset free. infra-central's
10%-free alert does not cover `/mnt/data/fil-one/ingot/blobs` yet: it matches the cloud nodes'
`/mnt/fil-one/data` only. On the
record's 11.97 TiB stripe that is 10527823835955 bytes (9.57 TiB), which `node.env` commits, well
above the 2.16 TiB ten-minute peak. A second host needs its own printed value committed before
step 6. `provision-apps.sh` and `deploy-apps.sh` refuse anything but a positive byte count.

Central's prod files name no PDP verifier or FWSS view address, so the node's two come from the
FWSS contract itself, whose `pdpVerifierAddress()` and `viewContractAddress()` return them.

Prod/us-east-2's Piri keeps its blobs in S3-compatible object storage, through the `[repo.s3]`
section of its base config, because the piri dataset's 50 GiB quota is sized for its config and
state. `node.env` commits `PIRI_S3_ENDPOINT` and `PIRI_S3_PATH` from the storage provider's details.
The path is the provider's bucket followed by this Piri's folder in it, ending with a slash: with
`fil-one/piri-0-mainnet/`, blobs go under `piri-0-mainnet/pdp/` and IPNI adverts under
`piri-0-mainnet/ipni/` in the bucket `fil-one`. The Calibration Piri used `fil-one/piri-0/`. `provision-apps.sh` refuses to start while either is empty, and asks for the access
key id and secret key, which it stores as `filone/external`'s `piri_s3_access_key_id` and
`piri_s3_secret_access_key`. `deploy-apps.sh` refuses to start a Piri without all four.
`piri init` copies the credentials into the config it writes on the piri dataset.

Add `FILONE_TESTED=false` to a new node's node.env. `test-nodes.yml` tests every node under
`nodes/` of a tested stage from the moment its node.env merges, and a node that is not serving yet
would fail every hour. Step 7 removes the line once the node is up.

### 3. The node's host

Everything before this step is the same for any node; everything after it is the same procedure run
with this node's own values:

| | eu-central-3 | prod/us-east-2 |
|---|---|---|
| `STAGE` | `staging` | `prod` |
| `REGION` | `eu-central-3` | `us-east-2` |
| `NODE_IP` | `23.83.66.244` | the host's egress address, recorded at provisioning |
| Shell on the node | `ssh root@23.83.66.244` | SSH through the jump host |
| Checkout | `/root/fil-one/infra-nodes` | `/opt/fil-one/infra-nodes`, on the OS disk |
| Platform services | Postgres 18; the host owns Caddy and Alloy | Postgres 18, Caddy, Alloy |
| Piris | `piri-0` to `piri-5`, in `/mnt/data/fil-one/data/piri-<n>`, on loopback ports 15100 to 15105 | `piri-0`, in `piri-0/` on the `piri` dataset at `/mnt/data/fil-one/piri` |
| Piri hostnames | `piri-<n>.eu-central-3.staging.fil-forge.com` | `piri-0.us-east-2.fil-forge.com` |
| `provision-platform.sh` also asks for | nothing; Alloy is the host's | the Grafana Cloud token |
| `provision-apps.sh` asks for | the chain.love token | the chain.love token and the object storage credentials |

#### The eu-central-3 staging appliance on Servers.com

The staging appliance's host owns Lotus, Caddy and Alloy, and FilOne must leave
them intact. Its checkout is `/root/fil-one/infra-nodes`; its
control and data directories are `/mnt/data/fil-one/control` and
`/mnt/data/fil-one/data`. The host's Docker must include Compose 2.40 or later;
bootstrap stops on an older one.

Apply the DNS-only root and confirm every name resolves to `23.83.66.244`:

```sh
tofu -chdir=terraform/envs/staging/eu-central-3 init
tofu -chdir=terraform/envs/staging/eu-central-3 apply
for n in 0 1 2 3 4 5; do dig +short "piri-$n.eu-central-3.staging.fil-forge.com"; done
dig +short s3.eu-central-3.staging.filonecontent.com
```

The host-owned Caddy service needs public TCP 80 for ACME challenges and TCP
443 for HTTPS. Check the existing UFW policy and add these rules only if an
equivalent public rule is absent:

```sh
ufw status numbered
ufw allow 80/tcp comment 'Host Caddy HTTP and ACME'
ufw allow 443/tcp comment 'Host Caddy HTTPS'
```

Check out this repository at `/root/fil-one/infra-nodes`, then run:

```sh
cd /root/fil-one/infra-nodes
scripts/host/bootstrap-staging-eu-central-3.sh
```

Bootstrap creates only FilOne directories, tmpfs paths, the shared Docker
network, node config, systemd units, the Caddy import and the two FilOne UFW
rules. The `filone` network uses the fixed `172.18.0.0/16` subnet. Bootstrap
stops if an existing network with that name uses another subnet. It validates
the combined host Caddy configuration before reloading `caddy-guppy`.

The import it appends to `/root/storacha/caddy/Caddyfile` is an absolute path
into the checkout, so it names this node's directory under `nodes/`. A node
directory that moves has to be followed there in the same window:

```sh
grep -n 'infra-nodes/nodes' /root/storacha/caddy/Caddyfile
caddy validate --config /root/storacha/caddy/Caddyfile --adapter caddyfile
```

Caddy holds its running configuration in memory, so an import pointing at a
path that no longer exists costs nothing until something reloads. The next
`caddy validate` fails, and a `caddy-guppy` restart fails outright, which takes
down every site on the host rather than the appliance's two.

Confirm both source-subnet rules are present after bootstrap:

```sh
ufw allow from 172.18.0.0/16 to any port 443 proto tcp \
  comment 'FilOne Docker to host Caddy'
ufw allow from 172.18.0.0/16 to any port 4318 proto tcp \
  comment 'FilOne Docker to host Alloy OTLP'
ufw status numbered
```

The two rules let Piri call its public Ingot URL and send telemetry to the host's Alloy. Remove old
FilOne rules tied to `docker0` or another Docker bridge after confirming these source-subnet rules.

Piri dials Chain.Love for chain RPC. Staging has its own chain.love token, in
OpenBao at `external#chain_rpc_token`. The token is the bare API key, not
the endpoint URL the Chain.Love dashboard shows with it. The key accepts WebSocket connections only,
so check it with a WebSocket upgrade request against the node's `LOTUS_RPC_URL`, which works the
same on a Calibration and a mainnet node. The host token goes to `docker exec` through its
environment and the chain.love token through a file descriptor, so neither appears in a command
line. Run it in `bash`:

```sh
. /etc/fil-one/node.conf
rpc_url="$(sed -n 's/^LOTUS_RPC_URL=//p' "$FILONE_CHECKOUT/nodes/$FILONE_NODE/node.env")"
token="$(BAO_TOKEN="$(cat /etc/fil-one/bao-token)" docker exec -e BAO_ADDR=http://127.0.0.1:8200 \
  -e BAO_TOKEN filone-openbao bao kv get -mount=filone -field=chain_rpc_token external)"
curl --http1.1 -sS -i --max-time 5 \
  -H @<(printf 'Authorization: Bearer %s\n' "$token") \
  -H 'Connection: Upgrade' -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' \
  -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' \
  "https://${rpc_url#wss://}" | head -1
unset token
```

A working key prints `HTTP/1.1 101 Switching Protocols`, followed by curl's timeout error, because
the WebSocket stays open until `--max-time` closes it. A rejected key gets a 403. A plain JSON-RPC
request over HTTPS proves nothing here: Chain.Love answers it with 403 for this key and with 200
for no key at all, since it also serves anonymous, rate-limited traffic. To put a new token in
place of the stored one, follow "Replace a node's chain.love token" under [Day-to-day
operations](#day-to-day-operations).

Confirm the same network can reach the host-owned Caddy listener:

```sh
docker run --rm --network filone \
  --add-host host.docker.internal:host-gateway curlimages/curl \
  --fail --show-error --max-time 10 \
  --connect-to s3.eu-central-3.staging.filonecontent.com:443:host.docker.internal:443 \
  https://s3.eu-central-3.staging.filonecontent.com/health
```

A host bootstrapped while staging still used its Lotus carries a third rule, for TCP 1234, and no
chain.love token. Move it over in this order, because `deploy-apps.sh` stops when the token is
missing:

1. Store the token. This is the entry's first write, and `kv patch` fails on an entry that does
   not exist, so it uses `put`. `put` replaces the whole entry, which is safe only while it holds
   nothing; check that first:

   ```sh
   bao_exec() {
     BAO_TOKEN="$(cat /etc/fil-one/bao-token)" docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 \
       -e BAO_TOKEN filone-openbao bao "$@"
   }
   bao_exec kv get -mount=filone external   # expect "No value found"
   read -rsp 'chain.love token: ' token; echo
   bao_exec kv put -mount=filone external chain_rpc_token=- <<<"$token"
   unset token
   ```

2. Deploy the commit that moved staging to Chain.Love with `scripts/host/deploy-apps.sh`. The same
   commit changed a comment in the base config, so each Piri re-runs `piri init` against Chain.Love
   as it restarts. They restart one at a time.
3. Confirm each Piri is healthy, that none still holds a connection to the host's Lotus, and that
   no token is left on the data disk:

   ```sh
   docker ps --filter name=filone-piri                                       # all three healthy
   ss -tn state established '( sport = :1234 )' | grep 172.18.             # expect no output
   grep -l lotus_auth_token /mnt/data/fil-one/data/piri-*/piri-config.toml   # expect no output
   ```

4. Delete the TCP 1234 rule: `ufw status numbered`, then `ufw delete <n>` for the rule commented
   `FilOne Docker to host Lotus RPC`.

The host-owned Alloy ships the FilOne container logs and the host's metrics, and
its configuration is maintained outside this repository. The appliance's output
needs the same labels prod/us-east-2's Alloy attaches, so that one Grafana query
selects a service across nodes: `node="staging/eu-central-3"`, `region="eu-central-3"`,
`appliance="staging-eu-central-3"`, and a `service_name` of the form
`appliance-staging-eu-central-3-<service>`.

The same Alloy also ships telemetry for unrelated workloads on that host and for
remote scrape targets. The `appliance` label goes on the `prometheus.remote_write`
component as `external_labels`, so every series from that machine carries it.
The other labels belong on the FilOne components, and every rule below matches
the Compose project, so those other workloads keep their own service names.
The `filone_machine` label goes on both writers as `external_labels`; [Add a
machine to a node](runbook/add-machine-to-node.md#a-machine-whose-host-owns-alloy)
says how.

Add the following rules to the existing Docker log relabel rules, after any
generic `service_name` rule, and pass those rules to the existing
`loki.source.docker` component's `relabel_rules` argument. Rules applied only to
discovery targets do not reach log entries:

```alloy
rule {
    source_labels = ["__meta_docker_container_label_com_docker_compose_project", "__meta_docker_container_label_com_docker_compose_service"]
    separator     = ";"
    regex         = "filone-(?:apps|platform);(.+)"
    replacement   = "appliance-staging-eu-central-3-$1"
    target_label  = "service_name"
}

// The Piris are one service with one instance each: piri-0 to piri-5
// share service_name ...-piri, the name their metrics carry, and are told
// apart by instance, the service.instance.id each one reports.
rule {
    source_labels = ["__meta_docker_container_label_com_docker_compose_project", "__meta_docker_container_label_com_docker_compose_service"]
    separator     = ";"
    regex         = "filone-apps;(piri)-[0-9]+"
    replacement   = "appliance-staging-eu-central-3-$1"
    target_label  = "service_name"
}

rule {
    source_labels = ["__meta_docker_container_label_com_docker_compose_project", "__meta_docker_container_label_com_docker_compose_service"]
    separator     = ";"
    regex         = "filone-apps;(piri-[0-9]+)"
    replacement   = "staging/eu-central-3/$1"
    target_label  = "instance"
}

rule {
    source_labels = ["__meta_docker_container_label_com_docker_compose_project"]
    regex         = "filone-(?:apps|platform)"
    replacement   = "staging/eu-central-3"
    target_label  = "node"
}

rule {
    source_labels = ["__meta_docker_container_label_com_docker_compose_project"]
    regex         = "filone-(?:apps|platform)"
    replacement   = "eu-central-3"
    target_label  = "region"
}

rule {
    source_labels = ["__meta_docker_container_label_com_docker_compose_project"]
    regex         = "filone-(?:apps|platform)"
    replacement   = "staging-eu-central-3"
    target_label  = "appliance"
}
```

The FilOne host metrics come from their own `prometheus.exporter.unix` scrape.
Route that scrape through a `prometheus.relabel` component that sets
`service_name="appliance-staging-eu-central-3-host"`, `node`, `region` and
`instance="staging/eu-central-3"` on every series, as
`nodes/prod/us-east-2/platform/config/alloy/config.alloy` does for prod/us-east-2. Route the cAdvisor scrape through a `prometheus.relabel` component
with the rules above, the Piri ones included, so every Piri's container metrics
carry the `service_name` and `instance` its logs and OTLP metrics carry:
`appliance-staging-eu-central-3-piri` and `staging/eu-central-3/piri-<n>`.
Add the Piri rules only once infra-central's container alerts ("Appliance
container is not running" and the container CPU and memory alerts) group by
`instance` as well as `service_name`. While they group by `service_name` alone,
the Piris share one group, and one Piri down while another runs stays
quiet.
On cAdvisor series the Compose labels arrive as
`container_label_com_docker_compose_project` and
`container_label_com_docker_compose_service`, so the Piri rules read:

```alloy
rule {
    source_labels = ["container_label_com_docker_compose_project", "container_label_com_docker_compose_service"]
    separator     = ";"
    regex         = "filone-apps;(piri)-[0-9]+"
    replacement   = "appliance-staging-eu-central-3-$1"
    target_label  = "service_name"
}

rule {
    source_labels = ["container_label_com_docker_compose_project", "container_label_com_docker_compose_service"]
    separator     = ";"
    regex         = "filone-apps;(piri-[0-9]+)"
    replacement   = "staging/eu-central-3/$1"
    target_label  = "instance"
}
```

The Piri `instance` rule goes last in the component, after the static
`instance` rule below, which would otherwise overwrite it.

**The cAdvisor component needs `node`, `region` and `instance` as static rules
as well**, alongside the Compose-label rules. Those rules read labels that
belong to a container, and `up` is one series per *scrape target*, not per
container, so none of them matches it. Without the static rules `up` for that
scrape arrives carrying only `appliance`, `job` and a raw `instance`:

```
up{appliance="staging-eu-central-3", instance="ff", job="cadvisor"}
```

That matters because `appliance` is `<stage>-<region>` and so cannot tell two
boxes in one region apart — `node` is the fleet's per-box identity, and anything
that cannot see it can only work per region. Normalising `instance` to
`staging/eu-central-3` matters for the same reason: the host scrape already
reports it that way, so until both agree nothing can join across the two.

```alloy
rule {
    replacement  = "staging/eu-central-3"
    target_label = "node"
}

rule {
    replacement  = "eu-central-3"
    target_label = "region"
}

rule {
    replacement  = "staging/eu-central-3"
    target_label = "instance"
}
```

A rule with a `replacement` and no `source_labels` sets the label on every
series the component sees, which is the point: the Compose-label rules above
still give each container its `service_name`, and these give the scrape's own
series — `up` included — the identity of the box they came from. The host's
other containers on that machine pick up `node` and `region` too, which is
accurate: they are on that node. They still carry no `service_name`, which is
what keeps them out of the appliance rules.

`Appliance telemetry is missing its node label`, in `infra-central`'s
`terraform/envs/grafana/alerts.tf`, fires while this is not done and goes quiet
once it is — so this does not depend on anyone remembering to check.

Give the reconcile journal source the same `service_name`, `node`, `region` and `appliance` as
static labels, plus the shared journal relabel rules so the unit lands on its own label. The OpenBao
snapshot unit gets a second source of the same shape, so a failed snapshot is found by the same
`service_name` and `unit` labels as on prod/us-east-2:

```alloy
loki.source.journal "filone_openbao_snapshot" {
  matches       = "_SYSTEMD_UNIT=filone-openbao-snapshot.service"
  forward_to    = [loki.write.grafanacloud.receiver]
  relabel_rules = loki.relabel.journal.rules

  labels = {
    hostname     = "curio",
    service      = "filone-openbao-snapshot",
    service_name = "appliance-staging-eu-central-3-host",
    node         = "staging/eu-central-3",
    region       = "eu-central-3",
    appliance    = "staging-eu-central-3",
  }
}
```

The Postgres base backup unit gets a third, `loki.source.journal "filone_postgres_backup"`, the
same as the snapshot's but for `matches = "_SYSTEMD_UNIT=filone-postgres-backup.service"` and
`service = "filone-postgres-backup"`. Staging archives its Postgres WAL, and every base backup logs
its result to that unit's journal, which the host's other sources do not ship with the appliance's
labels.

The OpenBao peer link's two units, on staging's machine a, get two more of the same shape:
`loki.source.journal "filone_openbao_peer"` for `filone-openbao-peer.service` and
`loki.source.journal "filone_openbao_firewall"` for `filone-openbao-firewall.service`, each with
the unit's name less `.service` as `service`. The first logs why a report left a series out, the
second why the firewall table did not load at boot.

The Postgres replication watcher, on staging's machine a, gets one more of the same shape:
`loki.source.journal "filone_postgres_sync"` for `filone-postgres-sync.service`, with
`service = "filone-postgres-sync"`. It logs each switch between synchronous and asynchronous
replication, and nothing on a run that changes nothing.

The host Caddy's runtime log is `/root/storacha/logs/caddy/caddy.log`. Caddy writes and rolls
that file itself, through a `log` block in the global options of `/root/storacha/caddy/Caddyfile`,
the same way the host's access logs roll:

```caddyfile
log {
    output file /root/storacha/logs/caddy/caddy.log {
        roll_size 100mb
        roll_keep 5
    }
}
```

The `caddy-guppy` unit sends stdout and stderr to the journal, through a drop-in at
`/etc/systemd/system/caddy-guppy.service.d/output.conf` with `StandardOutput=journal` and
`StandardError=journal`, so the only lines that land there are the ones Caddy prints before its
logger exists, such as a Caddyfile that fails to parse. The whole-journal source the host Alloy
already runs ships those under `unit="caddy-guppy.service"`. The same drop-in sets
`Environment=HOME=/root`: the unit runs as root without `User=`, so systemd gives it no `HOME`,
and Caddy then warns on every start and keeps its autosave and instance id under `./caddy` in the
working directory, which is `/`. A unit change needs `systemctl daemon-reload` and a restart of
`caddy-guppy`, which interrupts every site on the host for a second or two.

Tail the file with a source carrying the four labels every appliance stream shares, `service_name`,
`node`, `region` and `appliance`, so `{service_name=~"appliance-.*-caddy"}` selects Caddy on every
node. The host's own `hostname` and `service` labels go on too; `stream` and `container` do not
apply to a file. Runtime entries name no site,
so this stream is every site the host Caddy serves:

```alloy
local.file_match "host_caddy" {
  path_targets = [{
    __path__     = "/root/storacha/logs/caddy/caddy.log",
    hostname     = "curio",
    service      = "caddy",
    service_name = "appliance-staging-eu-central-3-caddy",
    node         = "staging/eu-central-3",
    region       = "eu-central-3",
    appliance    = "staging-eu-central-3",
  }]
}

loki.source.file "host_caddy" {
  targets    = local.file_match.host_caddy.targets
  forward_to = [loki.write.grafanacloud.receiver]
}
```

The file source follows Caddy's roll, and it stamps each line with the time it read it, which is
within a second of the line's own `ts` field except for whatever backlog exists when Alloy starts.

The host Caddy answers the appliance's public requests, so its request metrics are the
appliance's error rate, and they ship through the same Alloy. Caddy records per-request metrics
only when the global `metrics` option is on, and the `host` label that tells the appliance's two
sites apart from the host's other sites needs `per_host`, which arrived in Caddy 2.9. The host runs
2.9.1; `caddy build-info` says so, since this build answers `caddy version` with `unknown`. Add to
the global options block of `/root/storacha/caddy/Caddyfile`, next to the `log` block above, then
run `reload-staging-host-caddy.sh`. A reload is enough; both options live in the HTTP app config.

```caddyfile
metrics {
    per_host
}
servers :443 {
    name public
}
```

Caddy 2.9.1 records every Host header it sees as its own label value, and port 80 answers any
name a scanner sends, so the set Caddy holds grows over time. Newer releases fold unknown names
into `_other`. The scrape below keeps only the appliance's two hostnames, plus the series that
carry no host at all, so nothing from the host's other sites or from scanners reaches Grafana. On
the host, `curl -s localhost:2019/metrics | grep -o 'host="[^"]*"' | sort -u | wc -l` counts the
names Caddy is holding; thousands is the point to upgrade it.

Caddy serves `/metrics` on its admin API at `localhost:2019`, the address the reload script already
uses. `appliance` is on the writer's `external_labels` and needs no rule.

```alloy
prometheus.scrape "host_caddy" {
  targets         = [{__address__ = "127.0.0.1:2019"}]
  job_name        = "caddy"
  scrape_interval = "60s"
  forward_to      = [prometheus.relabel.host_caddy.receiver]
}

prometheus.relabel "host_caddy" {
  forward_to = [prometheus.remote_write.grafanacloud.receiver]

  // The host Caddy records every Host header it sees. Only the appliance's
  // sites ship, plus the series with no host label at all.
  rule {
    source_labels = ["host"]
    regex         = "|piri-[0-9]+\\.eu-central-3\\.staging\\.fil-forge\\.com|s3\\.eu-central-3\\.staging\\.filonecontent\\.com"
    action        = "keep"
  }
  rule {
    target_label = "service_name"
    replacement  = "appliance-staging-eu-central-3-caddy"
  }
  rule {
    target_label = "node"
    replacement  = "staging/eu-central-3"
  }
  rule {
    target_label = "region"
    replacement  = "eu-central-3"
  }
  rule {
    target_label = "instance"
    replacement  = "staging/eu-central-3"
  }
}
```

Piri's own metrics and traces also go through this Alloy, with checks of their own: [Piri's metrics
and traces in eu-central-3](#piris-metrics-and-traces-in-eu-central-3), at the end of this subsection.

Validate the configuration, then restart Alloy with `systemctl restart alloy`. A
reload is not enough for the log labels: on Alloy v1.17 the Docker log source
keeps its running tailers, and their label sets, across a configuration reload,
so entries keep arriving with the old labels. After the restart each tailer
starts without a saved position and re-ships the container's retained Docker log
once under the new labels. Once the FilOne containers run, `{service_name="appliance-staging-eu-central-3-piri"}`
in Loki shows Piri's entries.

At infra-central, confirm `eu-central-3` is in `appliance_regions`. This node's `PAYER_ADDRESS` is
staging's payer Safe, which grants staging's signing service its session key.

##### Piri's metrics and traces in eu-central-3

Forge's services push their metrics and traces over OTLP/HTTP to `host.docker.internal:4318`, which
is the host's own Alloy: Piri from the `[telemetry]` section of
`nodes/staging/eu-central-3/apps/config/piri/piri-base-config.toml.tpl`, and Ingot from the
`OTEL_EXPORTER_OTLP_ENDPOINT` that `nodes/staging/eu-central-3/apps/compose.yml` sets for it. Each
reports `service.namespace="forge"`, which is what the configuration below selects them by, so a
Forge service added later needs no change here. It needs Piri at or after fil-forge/piri#146 and
Ingot at or after fil-forge/ingot#195, the first to report the namespace.

The Alloy service is configured by hand, outside this repository, so it has to be given a receiver
for Forge's services once. On a new host that is part of bring-up; on a host that is already up and
only lacks it, these steps stand on their own and nothing else in this section needs repeating.
Until it is done, Piri's pushes fail and it logs them at `WARN` from the `telemetry` logger, backing
off.

Everything below runs as root on the host, over `ssh root@23.83.66.244`. The login shell is Fish;
run `bash` first so the commands paste as written.

**1. Find the configuration Alloy runs.** The unit names it:

```sh
systemctl cat alloy
```

Look for the config path on the `ExecStart` line, or in the file an `EnvironmentFile=` line points
to (`CONFIG_FILE=` there, on a package install). A package install uses `/etc/alloy/config.alloy`,
and the commands below assume it; substitute the real path if it differs. If it is a directory
rather than a file, run each `grep` below with `-r` against the directory.

**2. Check what is already there.** Three checks, each of which normally prints nothing:

```sh
grep -n 'otelcol.receiver.otlp' /etc/alloy/config.alloy
grep -nE 'otelcol\.exporter\.otlp' /etc/alloy/config.alloy
ss -ltnp | grep -E ':431[78]\b'
```

No output from a `grep` means no match, and it exits 1; no output from `ss` means nothing listens
on 4317 or 4318. All three empty is the usual case: add the whole snippet in step 5. Otherwise:

- **A receiver is already there.** Keep it rather than adding a second. Leave the snippet's
  `otelcol.receiver.otlp` block out, send the existing receiver's metrics output to
  `otelcol.processor.batch.filone.input` as well as wherever it goes now, and route its traces
  output to `otelcol.processor.transform.filone_traces.input` instead of wherever it goes now. The
  relabel keeps only the `forge/` jobs and the transform only labels traces whose
  `service.namespace` is `forge`, so the host's other senders pass through untouched; sending traces both ways would export them twice.
- **A traces exporter to Grafana Cloud is already there.** Leave the snippet's
  `otelcol.exporter.otlp` and `otelcol.auth.basic` blocks out, point the batch processor's
  `traces` output at the existing exporter, and skip step 4.
- **Something other than Alloy holds 4318.** Stop: the receiver cannot bind, and whatever that is
  needs moving first.

**3. Confirm the firewall denies by default.** The receiver binds every interface because Forge's
services reach it through the Docker host gateway, and it takes no authentication. UFW, not the bind
address, is what keeps it off the public internet:

```sh
ufw status verbose
```

The `Default:` line has to start `deny (incoming)`. If it does not, stop and fix that first.

**4. Check the host pushes to the stack the snippet's Tempo values belong to.** The snippet writes
in one Grafana Cloud stack's Tempo endpoint and user, and authenticates with the token the host's
Alloy already pushes metrics with, which it reads from `GRAFANA_PROM_PASSWORD`. Tempo accepts it
only from an access policy on that stack with `traces:write`, so the host's metrics have to go to
the same stack. See how the host's metrics writer authenticates, without printing the password:

```sh
grep -nA12 'prometheus.remote_write "grafanacloud"' /etc/alloy/config.alloy \
  | grep -E 'username|password' | sed -E 's/(password *= *)"[^"]*"/\1"<literal>"/'
```

On this host it reads `sys.env("GRAFANA_PROM_USER")` and `sys.env("GRAFANA_PROM_PASSWORD")`. The
username is the stack's Prometheus instance id, and it is in the unit's environment file; print
only that line, since the file also holds the password:

```sh
systemctl show alloy -p EnvironmentFiles
grep -h '^GRAFANA_PROM_USER=' <each file listed above>
```

`GRAFANA_PROM_USER=475506` is that stack (it's the `GRAFANA_METRICS_USER` in `nodes/prod/us-east-2/node.env`),
and the snippet as written is right. If the password comes from somewhere other than
`GRAFANA_PROM_PASSWORD`, change the snippet's `password` to match. Any other username is a different
stack: the snippet's Tempo endpoint and user are wrong for it, so leave out the two
`grafanacloud_traces` blocks and the batch processor's `traces` output until that stack's Tempo
details are known.

Until that token's access policy has `traces:write`, Tempo rejects the traces with a 401 and Alloy
logs one `Exporting failed. Dropping data.` line per rejected batch; metrics are unaffected. Adding
the scope turns traces on with no second visit here.

**5. Add the snippet** to the configuration file, below what is there:

```alloy
otelcol.receiver.otlp "filone" {
  http {
    endpoint = "0.0.0.0:4318"
  }

  output {
    metrics = [otelcol.processor.batch.filone.input]
    traces  = [otelcol.processor.transform.filone_traces.input]
  }
}

// Traces stay OTLP to Grafana Cloud, so the appliance labels go on as
// resource attributes rather than through a Prometheus relabel.
otelcol.processor.transform "filone_traces" {
  error_mode = "ignore"

  trace_statements {
    context    = "resource"
    statements = [
      `set(resource.attributes["node"], "staging/eu-central-3") where resource.attributes["service.namespace"] == "forge"`,
      `set(resource.attributes["region"], "eu-central-3") where resource.attributes["service.namespace"] == "forge"`,
      `set(resource.attributes["appliance"], "staging-eu-central-3") where resource.attributes["service.namespace"] == "forge"`,
    ]
  }

  output {
    traces = [otelcol.processor.batch.filone.input]
  }
}

otelcol.processor.batch "filone" {
  output {
    metrics = [otelcol.exporter.prometheus.filone.input]
    traces  = [otelcol.exporter.otlp.grafanacloud_traces.input]
  }
}

// The stack's Tempo, over gRPC: OTLP over HTTP to this host gets a 404. Values
// from GRAFANA_TRACES_URL and GRAFANA_TRACES_USER in nodes/prod/us-east-2/node.env. The
// password is the host's own push token, step 4.
otelcol.exporter.otlp "grafanacloud_traces" {
  client {
    endpoint = "tempo-us-central1.grafana.net:443"
    auth     = otelcol.auth.basic.grafanacloud_traces.handler
  }
}

otelcol.auth.basic "grafanacloud_traces" {
  username = "233235"
  password = sys.env("GRAFANA_PROM_PASSWORD")
}

otelcol.exporter.prometheus "filone" {
  forward_to = [prometheus.relabel.filone_forge.receiver]
}

prometheus.relabel "filone_forge" {
  forward_to = [prometheus.remote_write.grafanacloud.receiver]

  // Only Forge's series. The conversion builds job as namespace/name, so every
  // Forge service's job starts forge/. Anything else reaching this relabel
  // through a shared receiver has its own path and must not be labelled as
  // Forge's.
  rule {
    source_labels = ["job"]
    regex         = "forge/.+"
    action        = "keep"
  }
  // Named for the service, as the log labels are: forge/piri becomes
  // appliance-staging-eu-central-3-piri.
  rule {
    source_labels = ["job"]
    regex         = "forge/(.+)"
    replacement   = "appliance-staging-eu-central-3-$1"
    target_label  = "service_name"
  }
  rule {
    target_label = "node"
    replacement  = "staging/eu-central-3"
  }
  rule {
    target_label = "region"
    replacement  = "eu-central-3"
  }
  // Every Forge sender is named by the node, as every other appliance series
  // is, except Piri. The node runs several Piris, and each sets
  // service.instance.id to staging/eu-central-3/piri-<n>, so its instance is
  // kept: set aside before the overwrite and put back after it.
  rule {
    source_labels = ["job", "instance"]
    separator     = ";"
    regex         = "forge/piri;(.+)"
    replacement   = "$1"
    target_label  = "__tmp_piri_instance"
  }
  rule {
    target_label = "instance"
    replacement  = "staging/eu-central-3"
  }
  rule {
    source_labels = ["__tmp_piri_instance"]
    regex         = "(.+)"
    target_label  = "instance"
  }
  rule {
    action = "labeldrop"
    regex  = "__tmp_piri_instance"
  }
}
```

The relabel writes to `prometheus.remote_write.grafanacloud`, the name the host's existing metrics
writer has; check the file for `prometheus.remote_write` and change the name if it differs.

**6. Open 4318 to the Docker subnet.** Bootstrap adds this rule on a new host; this one was
bootstrapped before the rule existed:

```sh
ufw allow from 172.18.0.0/16 to any port 4318 proto tcp comment 'FilOne Docker to host Alloy OTLP'
```

**7. Validate, then restart.** A reload is not enough on this Alloy; the restart paragraph above
says why.

```sh
alloy validate /etc/alloy/config.alloy
systemctl restart alloy
```

`alloy validate` prints nothing when the file is valid. It does not read the environment, so it
passes even when a variable the file reads with `sys.env` is unset in the service's. Alloy then
fails its initial load, with `no password provided` for an empty password, and restarts in a loop
that takes the host's logs and metrics down too; undo the snippet to recover. After the restart, `ss -ltnp | grep 4318`
shows `alloy` listening, and `journalctl -u alloy --since '-5 min' | grep -iE 'error|filone'` shows
nothing from the new components.

**8. Check the Piris can reach it**, from inside a Piri container, through the host gateway and UFW:

```sh
docker exec filone-piri-0 wget -q -O - --header 'Content-Type: application/json' \
  --post-data '{}' http://host.docker.internal:4318/v1/metrics
```

It prints `{"partialSuccess":{}}`: an empty export, accepted. A timeout means the UFW rule is
missing; `connection refused` means Alloy is not listening on 4318.

Each service's series then arrive in Grafana under `job="forge/<service>"` (Piri's as
`job="forge/piri"`), and each service's traces under `service.name="<service>"` with
`service.namespace="forge"`; `docs/observability.md` has the queries. Ingot's series arrive under
`job="forge/ingot"`, among them the `ingot_local_blobs_*` budget metrics that infra-central alerts on.

A host set up from an earlier version of this snippet selects Forge's services by name instead: its
`where` clauses match `service.name="piri"` (and `"ingot"`), and its relabel is `filone_piri`,
keeping `job="piri"` with a fixed `service_name`. Neither configuration works across the image
change: the old one drops Piri's series once Piri reports the namespace, and the new one drops them
until it does. Traces keep arriving either way; only their `node`, `region` and `appliance` depend
on the match. So switch in two steps, validating and restarting after each as in step 7:

1. **Before promoting** Piri and Ingot images that report the namespace to this host, make the old
   configuration accept both forms. Each `where` clause becomes
   `where resource.attributes["service.namespace"] == "forge" or resource.attributes["service.name"] == "piri" or resource.attributes["service.name"] == "ingot"`,
   and in `filone_piri` the `keep` rule and the fixed `service_name` rule become:

   ```alloy
   rule {
     source_labels = ["job"]
     regex         = "piri|forge/.+"
     action        = "keep"
   }
   rule {
     source_labels = ["job"]
     regex         = "(?:forge/)?(.+)"
     replacement   = "appliance-staging-eu-central-3-$1"
     target_label  = "service_name"
   }
   ```

2. **Once both services on this host report the namespace**, replace the transform's statements and
   the relabel with the snippet in step 5, and point every `forward_to` that names
   `prometheus.relabel.filone_piri` at `prometheus.relabel.filone_forge`. On a host that reuses an
   existing receiver, that may be the host's own exporter as well as this snippet's.

Saved queries, dashboards and alerts that select `job="piri"` stop matching once Piri reports the
namespace. Change them to `job="forge/piri"`, or to `job=~"forge/.+"` for every Forge service.

#### The prod/us-east-2 appliance on IST-1

The host arrives with its two ZFS pools, the cache dataset, the key unit and the Docker drop-in
built as [the storage record](decisions/2026-11-prod-us-east-2.md#setting-up-the-pools) describes,
and with SSH
admitted only from the jump host. The host has no out-of-band console, so keep a session open
through every step here.

Clone this repository to `/opt/fil-one/infra-nodes`, on the OS disk, then run bootstrap from
there, as root:

```sh
git clone --branch main https://github.com/fil-forge/infra-nodes.git /opt/fil-one/infra-nodes
cd /opt/fil-one/infra-nodes
JUMP_HOST_ADDRESS=<jump host address> scripts/host/bootstrap-prod-us-east-2.sh <machine>
```

`<machine>` is the host's letter within the node, `a` or `b`. Bootstrap writes it to
`/etc/fil-one/node.conf` as `FILONE_MACHINE`. It refuses any other value, a missing one, and a
letter other than the one `node.conf` already records, so a rerun with the wrong letter cannot
relabel a live machine. To rerun bootstrap, pass the letter the host already has:
`grep FILONE_MACHINE /etc/fil-one/node.conf` shows it.

Bootstrap refuses to run from a checkout anywhere else.
[The storage record](decisions/2026-11-prod-us-east-2.md#the-checkout) says why the
checkout is not on the pool.

Bootstrap first checks both pools: the state pool a mirror and the cache pool a stripe of
partitions on the same two drives, their encryption, that the key file unlocks each, and the cache
dataset. It then checks the key unit, that the Docker drop-in holds exactly what the storage record
gives, Compose 2.40 or later, the
UFW rule admitting port 22 from `JUMP_HOST_ADDRESS`, the `filone` network's subnet if it exists,
`/etc/docker/daemon.json`, `/etc/modprobe.d/zfs.conf`, any datasets already under
`data/fil-one`, and the cache dataset's properties. It stops on the first check that fails, names
it, and changes nothing. It never
changes a firewall rule. The SSH rule counts only when it names no interface and no destination
address, since a scoped rule may not admit the address SSH arrives on. Existing
datasets with other quotas, reservations or mount points, that are unmounted, that have `canmount`
set to anything but `on`, or that have an encryption root other than the pool are all reported
before it stops, and are left for you to change by hand. So is a quota or reservation on `data`,
`blobcache`, `data/fil-one`, `data/fil-one/control` or `data/fil-one/ingot`, which must set
neither, and a `data/fil-one/ingot/blobs` dataset, which would put Ingot's cache back on the state
pool.

SSH depends on the UFW rule admitting port 22 from the jump host's address, the one passed as
`JUMP_HOST_ADDRESS`. Keep that rule through every firewall change. Before any change to UFW or
sshd, keep a session open, and close it only after a second login through the jump host succeeds.
A broken jump host is repaired through AWS Session Manager, as
[infra-central's jump host guide](https://github.com/fil-forge/infra-central/blob/main/docs/jump-host.md)
describes. A lost rule or a broken sshd leaves a ticket with the provider as the only way back in.
While nobody can log in, the containers keep running, and once step 7 enables the timers,
reconcile still deploys merged changes every five minutes and the seal token still renews daily.
On a node that takes backups, the OpenBao snapshot still uploads daily.

It then creates the datasets under `data/fil-one` with their quotas and reservations and checks
each, and the cache dataset, is mounted where it belongs. It writes `/etc/docker/daemon.json` only when there is none, and
restarts Docker for it only when no container runs; an existing file that differs is shown as a
diff for you to merge. It writes the ZFS ARC cap to `/etc/modprobe.d/zfs.conf` the same way,
only when there is none, and builds the initramfs again when it holds the `zfs` module. The cap
applies from the next boot; [the storage
record](decisions/2026-11-prod-us-east-2.md#the-arc-is-capped-at-256-gib) gives the commands for
a running host. It creates the FilOne tmpfs paths, the `filone` network, `node.conf` and the
systemd units. A second run changes nothing. It prints the `INGOT_LOCAL_BLOB_MAX_BYTES` value;
commit it in `nodes/prod/us-east-2/node.env` before step 6. The file already holds the value the
2026-11-20 run printed, and the object storage endpoint and path.

`nodes/prod/us-east-2` binds those datasets: Postgres, OpenBao, the state directory, Caddy's
state and Alloy's write-ahead log to their `control/` datasets (Caddy's to `data/` and `config/`
on `control/caddy`), Piri to `piri-0/` on `piri`, Ingot's data directory to the cache dataset,
mounted at `/mnt/data/fil-one/ingot/blobs`, with `ingot/segments` over its `segments`, and, when
its project is on, the compatibility server's shards to `compat` (200 GiB) at
`/mnt/data/fil-one/compat`.

The cache dataset has 1 MiB records, and bootstrap stops with a report if it has another record
size; [the storage record](decisions/2026-11-prod-us-east-2.md#ingots-cache-uses-1-mib-records)
says why. `stat -c %o <file>` under `/mnt/data/fil-one/ingot/blobs` prints a file's block size,
1048576.

Caddy publishes 80 and 443 on every host address. The host has one public address, so that is the
address it serves. If the host gains a second address, publish the two ports on the public one
alone, as `"<address>:80:80"` and `"<address>:443:443"` in
`nodes/prod/us-east-2/platform/compose.yml`, and open them only there.

The provider's NAT does not route the host's own traffic back to its public address: a connection
from the host, or from a container, to `162.43.174.98` times out. Ingot uploads blobs to Piri by
Piri's public URL, so Caddy carries the node's public hostnames as aliases on the `filone`
network, and the containers reach Caddy there directly. A public hostname added to the node needs
an alias too.

Reboot before anything holds state, and confirm the key loads, every dataset mounts and Docker
starts:

```sh
zfs list -o name,quota,reservation,recordsize,mounted -r data blobcache
systemctl is-active docker.service
```

##### The database VPN

The node reaches its database in central's VPC over a site-to-site VPN, which
`scripts/host/setup-vpn.sh` sets up. [Set up the database VPN](runbook/set-up-database-vpn.md)
gives its inputs, how to run it, check it and take it off the node.

##### The import service

The node runs the import service, which `scripts/host/deploy-import.sh` deploys.
[Set up the import service](runbook/set-up-import-service.md) gives its settings and secrets, how
to deploy and check it and how to take it off the node.
[Create the estate's buckets](runbook/set-up-estate-buckets.md) creates the buckets it assigns
accounts to, and the keys they need, before the first wave of imports.

### 4. The unseal token

Central mints it, and only now: the token is bound to the node's address, its host's fixed address
(`NODE_IP` in step 3). Send that address to whoever runs infra-central, and they run

```sh
make mint-appliance-credentials STAGE=<stage> REGION=<region> NODE_IP=<the address>
```

What comes back to you is a **wrapping token**, not the unseal token itself. The credential stays
inside the central OpenBao until the node claims it in step 5. A node whose `node.env` sets
`FILONE_TAKES_BACKUPS=true`, as staging's does, also gets a second wrapping token, for the access
key it writes its Postgres and OpenBao backups with. Central wraps the bucket, key prefix and AWS
region with the key, so `node.env` names none of them. Each wrapping token can be spent once and
expires in 24 hours, so chat is an acceptable channel for them; a view-once 1Password link is
better.

### 5. The platform

Open a shell on the node as root, in its checkout; step 3 gives both for each node. The rest of
the bring-up runs in this shell.

```sh
scripts/host/provision-platform.sh
```

It asks for the unseal-token wrapping token, exchanges it at central for the unseal token,
initialises OpenBao, and prints **one recovery key and one root token**.
Both are printed once and stored nowhere on the node. With neither of them, nobody can administer
this OpenBao again, and a rebuild is no way back: it starts an empty OpenBao, without the region key
that every stored object is encrypted under. Put both in 1Password before continuing, then store
the second copy at central, from infra-central:

```sh
make store-appliance-root-credentials STAGE=<stage> REGION=<region>
```

It asks for both values without echoing them. Reading them back from central is break-glass; see
[Reading them back](https://github.com/fil-forge/infra-central/blob/main/docs/appliance-onboarding.md#reading-them-back).

It then asks for the root token back twice, to create the host token and the KV mount and then the
region key Ingot encrypts objects under. The host token is what every later deploy, reconcile pass
and OpenBao snapshot runs as. Between the two, on a node that takes backups, it runs
`provision-backups.sh`, which asks for the backup-key wrapping token, exchanges it at central,
stores the key and its target at `filone/backup-target`, and writes a small object with the key to
prove it can write there. It then uploads the first OpenBao snapshot and enables the daily snapshot
timer. A failed write stops the run with S3's reason; fix it and re-run, which skips what is already
stored. It then installs the identity tooling (ucantool and cast, pinned in the node's `node.env`);
generates the node's keys; asks for whichever operator-supplied tokens
that node needs; and starts its platform services. Step 3 says which, for each node.

A lapsed or revoked Ingot region-key token is replaced by a separate run of the same steps:

```sh
scripts/host/provision-regionkey.sh
```

It asks for the root token, enables the transit engine, creates the node's transit key (`region-eu-central-3` on staging), writes the
`ingot-regionkey` policy and mints the token Ingot holds. Whatever already exists is left alone, so
on a provisioned node only the token is new, and it overwrites the old one.

The Grafana Cloud token is an access policy token scoped to the stack with `logs:write`,
`metrics:write` and `traces:write`, created under **Security -> Access Policies** in the Grafana Cloud portal. That page
needs Admin on the org, so ask whoever holds it if the page tells you to.

Certificates are issued on Caddy's first start. If the DNS records have not propagated yet, Caddy
retries and the deploy's health gate may time out; re-running `deploy-platform.sh` is safe.

### 6. Onboarding, then the apps

On the node:

```sh
scripts/host/onboarding-request.sh
```

It prints, for each Piri, its DID (the did:web of its public URL), that URL and the delegation it
signed with its own key, as one `make onboard-appliance` command per Piri. Send that to whoever runs infra-central: central
runs the command once per Piri, and records each Piri DID under the region, so hilt offers all of
them to sprue. The
Ingot identity is not in it: central derives the same did:web from the stage's domain, so there is
nothing to mistype. The script prints it anyway, because the node has to be configured with the
matching string — `INGOT_DID` in `nodes/<node>/node.env`, which `deploy-apps.sh` renders into
Ingot's `identity.service_id`. Central's delegation is addressed to that DID, and a mismatch shows
up only when Ingot's first S3 call is refused.

While central works on that, fund each Piri's owner wallet. Every Piri has its own, because the
provider registry allows one provider per address. A Piri registers itself in the registry on its
first start, and that transaction sends 5 FIL from its wallet, so send each one at least 6. On
Calibration these are tFIL from a faucet. The addresses are printed by `onboarding-request.sh`,
and also readable directly, for the Piris the node's apps compose file defines:

```sh
. /etc/fil-one/node.conf
for piri in $(docker compose --project-directory "$FILONE_CHECKOUT/nodes/$FILONE_NODE/apps" \
    config --no-interpolate --services | grep -E '^piri-[0-9]+$' | sort -V); do
  address="$(BAO_TOKEN="$(cat /etc/fil-one/bao-token)" docker exec \
    -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN filone-openbao \
    bao kv get -mount=filone -field=owner_wallet_address "$piri")"
  echo "$piri $address"
done
```

Keep each owner wallet funded after registration. Piri sends every PDP transaction from it:
creating the proof set, which carries a 0.1 FIL fee, adding pieces, scheduling proving periods,
proving and draining piece deletions. The wallet pays the gas of each, and the proof fee of each
proof. [Piri's owner wallet is low on FIL](#piris-owner-wallet-is-low-on-fil) fires when one holds
under 20 FIL, so a wallet funded only for registration sets it off.
Storage itself is paid from the Filecoin Pay deposit of `PAYER_ADDRESS`, the payer that central's
signing service signs for.

Central sends back ingot-proof.txt, hilt's delegation to this node's Ingot and the one piece of
onboarding only central can sign. Every `make onboard-appliance` command in the request writes the
same file name, and that is intended: the region has one Ingot, so central issues one delegation
and returns it byte for byte on every Piri's run. Store it once. When OpenBao already holds one,
after an app reset or when adding a Piri, `onboarding-request.sh` says so. If the Ingot DID is
unchanged, a central run that reports "returning the delegation issued earlier" leaves nothing to
store. If the Ingot DID changed, the same message means a stale delegation; see "When the Ingot
DID changes too" under [Re-onboarding after identity loss](#re-onboarding-after-identity-loss).

The file lands on your machine, and there is no SSH on the node to copy it across, so pass it to
`store-hilt-proof.sh` over stdin:

```sh
scripts/host/store-hilt-proof.sh -
```

Paste the delegation, press Enter, then Ctrl-D. It is a single line short enough to paste, and the
script strips whitespace, so the extra newline does no harm. Then start the apps:

```sh
scripts/host/provision-apps.sh
```

It first checks that `node.env` holds what the apps need from step 2, Ingot's byte budget and, on
a node whose Piris keep their blobs in object storage, its endpoint and path, and stops
before it asks for anything if one is missing. It then asks for the chain.love token and, on such a
node, the object storage access key id and secret key, skipping any OpenBao holds already.
`deploy-apps.sh` refuses to start the apps while OpenBao lacks one of them, and names it.

A second onboarding run at central is safe. It performs only what is missing and returns the same
delegation byte for byte, so a node that lost its copy can ask for it again.

Each Piri's first start runs `piri init`, which calls the registrar for approval. A 403 there means
that Piri's DID is not on the delegator's allow list, which means its onboarding did not complete.

That first start also registers the provider and creates the proof set, and waits for both
transactions to land, which takes minutes. The Piris start one after another, each once the one
before it is healthy, because concurrent gas estimation makes the later `createDataSet` revert.
The first `provision-apps.sh` prints every Piri's log while it waits, prefixed with its service
name (`piri-0 |`), so a registration or a proof-set transaction that never confirms is visible as
it happens. Later runs skip init and print nothing extra.

`provision-apps.sh` is the only thing that creates proof sets. Each costs a 0.1 FIL fee, and a
Piri needs exactly one. Before its deploy, the script writes `allow-new-proof-set` into the data
directory of each Piri whose `piri-config.toml` names no proof set, and that Piri's entrypoint lets
init create one. The entrypoint deletes the file once the config names the proof set. Every other
start runs `piri init --require-existing-proof-set`, which uses the proof set the Piri's database
already names and refuses to create one. A plain `deploy-apps.sh` or a reconcile pass on a Piri with
no config therefore fails before it sends any transaction. The Piri's log shows `No
/data/piri/allow-new-proof-set, so init may only use a proof set this Piri's database already
names`, then init's `no proof set found in Postgres database "piri_<n>" on host postgres:5432, so
this node was never initialised against this database`, and the container restarts into the same
refusal until `provision-apps.sh` runs. Only the active machine's
`provision-apps.sh` writes the file; a mode that only prepares a standby's data directories comes
with the standby work (story sc-1548).

`provision-apps.sh` finishes with acceptance checks: OpenBao restarts and unseals, each Piri answers
`/readyz`, Ingot answers `/health`, every hostname serves over HTTPS with an issued certificate, and
each Piri hostname serves the node status document.

It then installs the systemd units from the checkout, so the timers below exist whatever revision
the box was bootstrapped from.

#### When a first init fails during provisioning

The Piri's log, which `provision-apps.sh` prints, shows init's own error followed by
`ERROR: init failed`, and the script does not finish. The Piri keeps its `allow-new-proof-set`, so
the next attempt may still create its proof set.

1. Read the Piri's log (`docker logs filone-piri-<n>`) for init's own error. The usual causes are a
   403 from the registrar (the Piri's onboarding did not complete), an owner wallet without the
   funds for registration and the proof set fee, and an unreachable chain RPC.
2. Fix the cause and rerun `provision-apps.sh`.

A rerun adopts a proof set creation that is still pending, so an init that died after sending its
transaction does not pay twice; Piri releases with `--require-existing-proof-set` do this. The log
then says `Found an unresolved proof set creation (tx <hash>); waiting for it instead of creating
another`, followed by the transaction's status. If reruns keep waiting on the same transaction for
more than 30 minutes, look the hash up on a Filecoin explorer, and ask in `#filone-eng` if it never
landed.

If the machine died during provisioning, the node was never provisioned and there is nothing to
fail over to. Bring the machine back and rerun `provision-apps.sh`.

### 7. The timers

```sh
systemctl enable --now filone-reconcile.timer
systemctl enable --now filone-seal-token-renew.timer
systemctl list-timers | grep filone
```

On a node whose state is on a ZFS pool, `prod/us-east-2` and staging's machine A today, enable the
pool report as well. It writes what the last scrub found and the pool's error counters for Alloy,
every five minutes:

```sh
systemctl enable --now filone-pool-health.timer
```

On every machine that runs Caddy, `prod/us-east-2` and staging's machines a and b today, enable the
certificate report as well. It reads the certificate Caddy serves for each of its sites and writes
when it expires for Alloy, every fifteen minutes, so that a certificate Caddy cannot renew is
noticed weeks before it expires. A machine whose checkout has no Caddy configuration for it writes
nothing:

```sh
systemctl enable --now filone-caddy-certs.timer
```

infra-central's "Caddy certificate report is missing" fires for a machine listed in its
`caddy_cert_machines` that reconciles and sends no report, so a machine that skipped this is found
once it is listed there too. See [Caddy's
certificates](observability.md#caddys-certificates).

`filone-openbao-snapshot.timer` is not on that list on purpose. `provision-backups.sh` enables it
on a node that takes backups, once the stored key has written to the bucket, and a node without a
working key has nothing to upload with.

From here, changes reach the node by being merged. The node tracks whatever `FILONE_GIT_REF` in
`/etc/fil-one/node.conf` names, which bootstrap writes as `main`.

On prod/us-east-2, `node.conf` also holds `FILONE_MACHINE`, the machine within the node, which
bootstrap writes from its argument. Alloy ships it as the `filone_machine` label, and the platform's
`compose.yml` refuses to start without it. Machine a, bootstrapped before the key existed, needs it
added by hand, before a deploy that reads it:

```sh
grep -q '^FILONE_MACHINE=' /etc/fil-one/node.conf || echo FILONE_MACHINE=a >>/etc/fil-one/node.conf
```

A node can run on more than one machine. [Add a machine to a node](runbook/add-machine-to-node.md)
brings up a machine whose OpenBao joins the node's store, as staging's machine b does.
[Upgrade a platform image one machine at a time](runbook/rolling-upgrade-platform-images.md) pins a
new image on one machine before the other, and
[Rotate a machine's OpenBao peer certificate](runbook/rotate-openbao-peer-certificate.md) replaces
the certificate the machines pin, and says what the pin alert means.
[Switch staging's entry point between its machines](runbook/switch-staging-entry-point.md) routes
staging's clients to machine b and back.

[Seed a machine's Postgres as a standby](runbook/seed-postgres-standby.md) copies the active
machine's Postgres cluster to the standby and starts it streaming.

When the active machine is lost, [Promote a standby's OpenBao](runbook/promote-openbao.md) makes
the standby's OpenBao the leader.
[Rejoin the machine that led before](runbook/rejoin-openbao.md) then brings that machine back as a
non-voter.

[Switch over OpenBao](runbook/switch-over-openbao.md) hands the leadership to the standby while both
machines are up.

Finish with the node's smoke test:

```sh
scripts/ci/smoke-test.sh <node>          # such as `staging/eu-central-3`
```

Once it passes, delete the `FILONE_TESTED=false` line from step 2 and merge, so `test-nodes.yml`
starts testing the node after every merge and every hour.

## Day-to-day operations

Commands in this section run from the infra-nodes checkout: `/opt/fil-one/infra-nodes` on
prod/us-east-2 and `/root/fil-one/infra-nodes` on staging, the `FILONE_CHECKOUT` value in
`/etc/fil-one/node.conf`.

### Open a shell on a node.

Each node is reached differently; the table in step 3 says how. The rest of this section uses
staging as its example.

#### staging

Staging is a bare-metal host and takes SSH as root. Your public key has to be in root's
`authorized_keys` on the host, which someone who already has access adds:

```sh
ssh root@23.83.66.244
cd /root/fil-one/infra-nodes
```

The host owns the Lotus, Caddy and Alloy running there. FilOne leaves them alone.

**Deploy a new image.** Nothing to do on staging. Piri and Ingot dispatch their new digest here when
they publish a `:main` image, `bump-deployed-image.yml` opens the pull request "Bump piri on staging:
<subject of the Piri commit>" on `bot/bump-piri-image-staging` that rewrites
`nodes/staging/eu-central-3/apps/versions.env`, and auto-merge lands it once `tofu`, `shell` and
`compose` pass. Every `#N` in that subject is written as `fil-forge/piri#N`, so it cannot link to
or close an issue here, and an `@` that would mention someone is dropped. A manual run, or a commit
the workflow cannot read, gives the title "Bump piri on staging to sha256:…" instead;
`scripts/ci/bump-deployed-image/compose-bump-title.sh` builds the title. `refresh-bump-prs.yml`
rebuilds any other open bump on the new `main`, so two services publishing at once both land.
Within five minutes of the merge the node pulls, then
restarts the Piris one at a time, each after waiting for its own safe proving window and
health-gated before the next goes down, and then Ingot. A Piri taken out of `compose.yml` is
stopped before any of that, also behind its own gate, and then removed.

Two ways in by hand. Run the same workflow with a digest you read off the registry:

```sh
gh workflow run bump-deployed-image.yml -f service=piri \
  -f digest="$(crane digest ghcr.io/fil-forge/piri:main)"
```

Or write the pin in a branch of your own and open the pull request yourself:

```sh
scripts/ci/set-node-pin.sh piri "$(crane digest ghcr.io/fil-forge/piri:main)"
```

`set-node-pin.sh` is the only thing that knows how a pin is written, so both routes and the workflow
produce the same line. It prints `changed=true` or `changed=false` and fails on an unknown service, a
malformed digest or a pin somebody moved to another tag. It pins `staging/eu-central-3` unless
`--node` names another node, as in `--node prod/us-east-2`.

**Promote to prod.** Each prod node has a pull request of its own, such as "Promote staging's
images to prod/us-east-2" on `bot/promote-prod-us-east-2`, so each region is upgraded when you
merge its pull request and not before. It sets each of the node's pins to what
`nodes/staging/eu-central-3/apps/versions.env` pins, lists what each service brings over the
node's current pin, and closes itself once the two match. After every push to `main`, Test nodes
waits for staging to reach the commit and pass its smoke and end-to-end tests, then calls
`promote-prod.yml`, which rebuilds each prod pull request on that commit. A staging failure leaves the prod pull requests as they were, and the `main`
ruleset keeps them from merging until a later push passes. Running `promote-prod.yml` by hand
rebuilds every prod pull request on current `main` without waiting for staging, and the pull
request says so. That is also the way to bring a prod pull request that is behind `main` up to
date; "Update branch" works too, but it makes a person the committer, so the bot then leaves the
branch alone.

The pull request never enables auto-merge, and disables one enabled for an earlier head, since a
new head is a new set of images. To hold one service back, push to the node's branch yourself:
while its pull request is open, the workflow neither rebuilds nor closes a branch whose head the bot
did not both author and commit, so an amended bot commit counts as a push. A prod pin by hand is
`set-node-pin.sh --node prod/us-east-2` in a branch of your own.

The workflow runs `scripts/ci/promote.sh`, which takes a prod node and prints the commit it would
push with `--dry-run`:

```sh
APP_SLUG=fil-forge-bot scripts/ci/promote.sh prod/us-east-2 --dry-run
```

A deploy that fails is retried on the next pass. Each project records the revision it was last
deployed from, so reconcile compares against that rather than against the previous HEAD; the failed
commit stays outstanding until a deploy of it succeeds.

**Check a node by hand.** The smoke test needs no credentials and checks the node the way the world
sees it:

```sh
scripts/ci/smoke-test.sh staging/eu-central-3
curl -s https://piri-0.eu-central-3.staging.fil-forge.com/.well-known/filone-node-status.json | jq
```

The document carries a revision per stamp. `reconcile` is the commit the node has reached, advanced
on every pass; `apps` and `platform` move only when that project deploys. The smoke test waits on
`reconcile` and compares the running digests against the pins at `apps`, which is what proves a bump
took. The Piris it checks are the ones `compose.yml` defined at `apps`, so a merged Piri the node has
not deployed yet is not probed. `test-nodes.yml` runs the same test after every merge, after every
infra-central deploy, and hourly.

**Run the end-to-end test by hand.** `scripts/ci/e2e-test.sh` creates a tenant through Hilt and a
bucket on the node's Ingot, uploads a 4 KiB object with PutObject and a 16 MiB one with a multipart
upload, downloads both and compares them. It then creates a second bucket, `<bucket>-none`, sets
its default encryption to `none`, reads that back, and uploads a 4 KiB object there. Ingot must
report AES256 on the first bucket's object and no encryption on this one, which it stores as
received, and must serve it back unchanged. `--cleanup` then deletes the objects and both buckets,
disables the tenant and deletes it. `test-nodes.yml` runs it right after the smoke test, on every
staging node that passed. Prod nodes get the smoke test alone until
[FIL-1491](https://linear.app/filecoin-foundation/issue/FIL-1491). A push to main tests every node once it has reached the commit, an infra-central
deploy tests every node of the stages it deployed, and the hourly run tests every node. To start the
workflow on some stages or nodes, pass comma-separated lists:

```sh
gh workflow run test-nodes.yml --repo fil-forge/infra-nodes --ref main -f stages=staging
gh workflow run test-nodes.yml --repo fil-forge/infra-nodes --ref main -f nodes=staging/eu-central-3
gh workflow run test-nodes.yml --repo fil-forge/infra-nodes --ref main -f stages=staging,prod
```

Leave both empty to test every node. Only `main` can run the workflow, because the end-to-end test
reads its key from a GitHub Environment that admits `main` alone. To smoke-test a branch, run
`scripts/ci/smoke-test.sh` from your machine as above.

The workflow tests every node under `nodes/` whose stage is staging or prod, unless its
node.env sets `FILONE_TESTED=false`; steps 2 and 7 of bringing up a node set and remove that line.
The stages are listed in `TESTED_STAGES` in `scripts/ci/test-nodes/select.sh`, and the run titles
in `.github/workflows/test-nodes.yml` name them too. `E2E_STAGES` beside it lists the stages that
also get the end-to-end test: staging. A failed prod smoke test posts to `filone-alerts`
like any other.

Running `scripts/ci/e2e-test.sh` from your machine needs Hilt's partner key, the one FilOne uses, which central
keeps in SSM and the workflow reads from the `HILT_PARTNER_KEY` secret of the GitHub Environment
named after the stage:

```sh
export HILT_PARTNER_KEY="$(aws ssm get-parameter --name /forge-central/staging/hilt/partner-key --with-decryption --query Parameter.Value --output text)"
E2E_RUN_ID=manual-1 scripts/ci/e2e-test.sh staging/eu-central-3
E2E_RUN_ID=manual-1 scripts/ci/e2e-test.sh staging/eu-central-3 --cleanup
```

`E2E_RUN_ID` names the tenant and both buckets (`infra-nodes-e2e-staging-eu-central-3-manual-1` and
that name with `-none` added), so use a new one for each run. The partner key can manage every tenant on that Hilt, FilOne's customers included; keep it
out of shell history and logs.

To check a bucket's encryption by hand, with an S3 key for its tenant, read its setting and an
object's headers. A bucket set to `none` answers `none`, and its objects written since carry no
`ServerSideEncryption`; every other object reports `AES256`. A bucket never configured answers
`ServerSideEncryptionConfigurationNotFoundError`, and its objects are encrypted.

```sh
aws s3api get-bucket-encryption --bucket <bucket>
aws s3api head-object --bucket <bucket> --key <key> --query ServerSideEncryption --output text
```

**Deploy by hand**, without waiting for the timer:

```sh
sudo scripts/host/reconcile.sh
```

**Reconcile restarts a container that is not running.** Every pass checks that each long-running
service of both compose projects has a running container: OpenBao, Postgres, Caddy and Alloy, then
the Piris and Ingot. Bucket Intelligence is left to its own retry, and a one-shot such as
`postgres-init` is expected to exit. A container that is stopped, created and never started, or
removed, makes the pass deploy its project even when no commit changed. The journal names it:

```text
  apps: piri-0 is not running (exited); deploying apps to start it
  platform: alloy has no container; deploying platform to start it
```

The deploy starts it the way it starts one on any pass. A Piri or Ingot gets its keys and config
rendered first, and a container that is merely stopped starts without the proving gate, since
nothing is serving there. One that was removed counts as changed, so a missing platform container
takes the gate and stops the apps while it is recreated. A container Docker is restarting counts as
running: starting it again would change nothing, and its own alerts cover a crash loop.

One broken service does not keep the others down. A Piri that never comes up healthy, from a bad
config or a wallet out of funds, is reported and skipped: the other Piris and Ingot still start, and
the apps deploy fails at the end without recording that Piri. A Piri recreated for a change that then
fails, or whose proving gate never opens, halts the rollout for the Piris still running, which stay
as they are, while any Piri that is down is still started. A failed platform deploy no longer skips
the apps deploy in the same pass, which then also applies any apps change the commit carries; if
what failed is OpenBao or Postgres, the apps deploy fails too. A pass with any of these failures
exits non-zero and stamps no success, and systemd retries it.

What happens to the broken Piri after that depends on why the deploy ran. While its change is
unrecorded, every pass deploys the apps again and retries it, so the `reconcile` deploy stamp goes
stale and its alert fires. A Piri that was only started, and that Docker keeps restarting or that
runs unhealthy, counts as running: the next pass logs `nothing to deploy` and succeeds, and Docker's
restart policy goes on trying. Piri's own alerts cover that case, the [proving
alerts](#piris-proving-alerts) and infra-central's alert on the site failing most requests.

**Keep a container down.** Stop reconcile first, or the next pass starts the container again within
five minutes. Stopping the timer leaves a pass already running, and a retry systemd queued after a
failed one, so wait for the running pass on the deploy lock and then cancel the retry:

```sh
sudo systemctl stop filone-reconcile.timer
sudo flock /run/fil-one/deploy.lock systemctl stop filone-reconcile.service
sudo docker stop filone-piri-0
```

Start the timer again when you are done. Its next pass starts whatever is still stopped, and logs
which:

```sh
sudo systemctl start filone-reconcile.timer
```

A stopped timer starts again on boot. To keep the container down across a reboot, use
`systemctl disable --now filone-reconcile.timer` instead, and `enable --now` afterwards. A deploy
script run by hand, `deploy-apps.sh` or `deploy-platform.sh`, also starts every container of its
project, as it always has.

**Test a branch before it merges.** Point the node at it and let the next pass pick it up:

```sh
sed -i 's|^FILONE_GIT_REF=.*|FILONE_GIT_REF=my-branch|' /etc/fil-one/node.conf
```

Set it back to `main` before the branch is deleted. A node tracking a ref that no longer exists
fails the reset, so reconcile stops and the deploy deadman goes stale.

`/etc/fil-one/node.conf` is the only statement of the ref. Reconcile reads it on every pass, so an
environment variable passed to a single run would be undone five minutes later. The timer units read
`FILONE_CHECKOUT` from the same file, which is how one unit file serves a node whose checkout is
under `/opt` and one whose checkout is under `/root`.

**Upgrade ucantool or cast.** Edit the `UCANTOOL_*` or `FOUNDRY_*` pins in the node's `node.env`,
merge, then run `sudo scripts/host/install-tools.sh` on the node. Reconcile does not run the
install, because only key generation uses these tools, so the new binary lands when the script
runs.

**Change a platform config file.** The platform deploy recreates a changed platform service only
after `pdp-gate.sh` finds a safe window for every Piri, and it stops Piri and Ingot until the
platform is back. Two changes skip both and stop nothing:

- A change to Caddy's `Caddyfile` alone is loaded into the running Caddy with `caddy reload`.
- A change to Alloy's `config.alloy` alone is loaded into the running Alloy through its
  `/-/reload` endpoint. Alloy reads the file from its bind-mounted `config/alloy` directory, which
  shows it the checkout's new file.

Any other change to either service, such as an image, an environment variable, a mount or a flag,
recreates it like any other platform service.

Alloy checks a config before it loads it. A config it refuses leaves the old one running and fails
the platform deploy with Alloy's error, after the rest of the platform has deployed. The deploy
records no hash for Alloy, so every reconcile pass tries the reload again until a fixed config
merges. Until then the `reconcile` deploy stamp goes stale and its alert fires. Alloy also logs `failed to reload config`. Check a config before merging it:

```sh
docker run --rm -v "$PWD/nodes/prod/us-east-2/platform/config/alloy:/etc/alloy:ro" \
  grafana/alloy:v1.18.1 validate /etc/alloy/config.alloy
```

A reload does not relabel the container logs Alloy is already tailing: on Alloy v1.17
`loki.source.docker` kept each tailer, and its labels, across a reload, and the changelog up to the
v1.18.1 these nodes run lists no fix. After a change to the labels on Docker log streams,
restart Alloy once the reload has landed. Piri and Ingot do not depend on Alloy, so nothing else
needs to stop:

```sh
sudo docker restart filone-platform-alloy-1
```

**Rotate a secret.** Write the new value into OpenBao with `bao kv patch`, then run
`deploy-platform.sh` or `deploy-apps.sh`. `bao kv put` replaces the whole entry and deletes the
fields stored beside the one you meant to change. Rendering compares by content, so only the services whose files changed restart.

The unseal token is not in OpenBao. A new one written to `/etc/fil-one/seal-token` applies on the
next platform deploy, which recreates OpenBao inside the proving-window gate with the apps stopped.
That works while the old token still unseals. A node whose OpenBao is already sealed fails the
deploy before it reaches the gate; the way back is `provision-platform.sh` with a fresh wrapping
token.

The Postgres **admin** password is the exception. The image reads `POSTGRES_PASSWORD` only when it
initialises an empty data directory, so writing a new one into OpenBao leaves the cluster on the old
one and `postgres-init` starts failing authentication. Change it in the database first, then in
OpenBao:

```sh
docker exec -it filone-platform-postgres-1 psql -U admin -d admin \
  -c "ALTER ROLE admin WITH PASSWORD '<new>'"
```

The per-service roles have no such problem: `postgres-init` runs `ALTER ROLE` on every deploy, so
rotating those is a write to OpenBao and a deploy.

**Rotate Ingot's region-key token.** Run `provision-regionkey.sh` and then `deploy-apps.sh`. It
asks for the root token, which is in 1Password; if that copy is lost, read the one at central
([Reading them back](https://github.com/fil-forge/infra-central/blob/main/docs/appliance-onboarding.md#reading-them-back)). The old
token is left valid until it lapses; revoke it at `bao token revoke -accessor <accessor>` if it was
taken rather than merely aged.

The region KEK itself is a different matter. Rotating a region's key, such as
`transit/keys/region-eu-central-3`, leaves every stored wrap on the old version, which transit still
decrypts, so a rotation is safe and a
`min_decryption_version` bump is not: it makes every object written before it unreadable. There is
no rewrap campaign in this repository yet, and Ingot's token cannot run one.

**Replace a node's chain.love token.** `provision-apps.sh` keeps a token that is already stored and
never asks again, so a new token is written by hand. The token is `chain_rpc_token` in OpenBao's
`external` entry. On a node whose Piris keep their blobs in object storage, such as prod/us-east-2,
the same entry also holds `piri_s3_access_key_id` and `piri_s3_secret_access_key`. Write the token
with `kv patch`, which changes one field. `kv put` would delete the object storage credentials,
and the next apps deploy would stop because they are missing.

A token for a different network than the node's `LOTUS_RPC_URL` must reach the node in the same
deploy as the URL change, or that deploy restarts every Piri against one network with a key for the
other. Test such a token any time, but store it only while no apps deploy can run, and merge the
`node.env` change that sets the matching `LOTUS_RPC_URL` before the apps start again. On
prod/us-east-2 that window is after `scripts/host/reset-apps.sh --production` has stopped the apps
and the reconcile timer (see "Reset the apps on production" below) and before the `node.env` change
merges. The reset leaves `external` in place.

Run `bash` first: root's shell is fish, which rejects the syntax below.

1. Test the new token. `rpc_url` is the node's `LOTUS_RPC_URL`. For a token meant for a network the
   node is moving to, use the commented line instead, with the URL the `node.env` change sets:

   ```sh
   . /etc/fil-one/node.conf
   rpc_url="$(sed -n 's/^LOTUS_RPC_URL=//p' "$FILONE_CHECKOUT/nodes/$FILONE_NODE/node.env")"
   # rpc_url=wss://filecoin.chain.love/ws/rpc/v1   # mainnet
   read -rsp 'chain.love token: ' token; echo
   curl --http1.1 -sS -i --max-time 5 \
     -H @<(printf 'Authorization: Bearer %s\n' "$token") \
     -H 'Connection: Upgrade' -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' \
     -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' \
     "https://${rpc_url#wss://}" | head -1
   ```

   A working key prints `HTTP/1.1 101 Switching Protocols`, then curl's timeout error, because the
   WebSocket stays open. A rejected key gets a 403: run `unset token`, stop, and fix the key in the
   Chain.Love dashboard.

2. For a token meant for another network, continue only inside the window above. In the shell from
   step 1, or in a new `bash` after running its `read` line again, store the token and list the
   entry's field names. The value goes in over stdin, and the check prints names only:

   ```sh
   bao_exec() {
     BAO_TOKEN="$(cat /etc/fil-one/bao-token)" docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 \
       -e BAO_TOKEN filone-openbao bao "$@"
   }
   bao_exec kv patch -mount=filone external chain_rpc_token=- <<<"$token"
   unset token
   bao_exec kv get -mount=filone -format=json external | jq -r '.data.data | keys[]'
   ```

   Expect `chain_rpc_token`, and on prod/us-east-2 also the two `piri_s3_` fields. `kv patch` fails
   on a node that has no `external` entry yet; `provision-apps.sh` stores the first token there.

Nothing restarts when the token is written. Every apps deploy reads the field and renders it into
`apps.env`, so the next `deploy-apps.sh` recreates each Piri with the new token, one at a time. That
deploy may be one you run by hand, or one a reconcile pass runs because it pulled a commit that
changes the apps, `node.env` or `scripts/host/`, found an app container stopped, or has seen no
successful apps deploy since boot.

**Add the backup key to a node provisioned before it existed.** Ask central for a plain re-run of
`make mint-appliance-credentials` for the region. The node's unseal token is live, so central skips
it and mints only the backup key. Then, on the node:

```sh
scripts/host/provision-backups.sh
```

It asks for the backup-key wrapping token, stores the key and its target at `filone/backup-target`,
and checks that the key can write there. A second run reports the key it holds, changes nothing,
and checks it again.

**Check the backup key.** To confirm at any time that the stored key can still write to its
target:

```sh
scripts/host/check-backup-target.sh
```

It puts a small object at `<region>/provisioning-check/<UTC timestamp>` in the backup bucket. The
key can neither read nor delete it; the bucket's lifecycle removes it, as it does every backup,
after 36 days on prod and 8 on staging, or 36 for one staging wrote before
fil-forge/infra-central#588 applied on 2026-12-09. An `InvalidAccessKeyId` means central deleted the
key, usually by reissuing it, and the fix is `provision-backups.sh --replace` with the new wrapping
token.

**Reissue the backup key.** When the key leaked, or `provision-backups.sh` could not exchange its
wrapping token, ask central to run the mint with `MINT_ARGS=--reissue-backup-key`. That deletes the
old key in IAM before minting the new one, so the node's uploads fail until it stores the new key:

```sh
scripts/host/provision-backups.sh --replace
```

The unseal token is left alone; the two credentials are reissued independently.

**OpenBao snapshots.** On a node that takes backups, `filone-openbao-snapshot.timer` uploads a raft
snapshot of the node's OpenBao once a day, to `<region>/openbao/<UTC timestamp>.snap` in the backup
bucket. Anything that writes to OpenBao (provisioning, a deploy that stores a new secret, a new
region key) leaves a marker at `state/openbao-snapshot-pending` under the node's
`FILONE_CONTROL_DIR`, and the end of that run, or the next reconcile pass, starts a snapshot
straight away. The marker is cleared only after an upload succeeds, and any run that fails sets it,
so a failed snapshot, the daily one included, is retried every five minutes. A run renames the
marker to `state/openbao-snapshot-claimed` while it works; one left behind by a killed run is
harmless, and the next run takes it over. Runs take turns through
`/run/fil-one/openbao-snapshot.lock`, so one started by hand waits for the timer's.

A snapshot leaves the node as OpenBao wrote it. OpenBao encrypts every value before it reaches raft,
and central's `appliance-unseal-<region>` transit key wraps the root key, so a snapshot cannot be
read without the unseal key at central; the root token and recovery key alone cannot unseal it.
Mount paths, policy names and secret names stay in plaintext. The bucket locks each snapshot in
compliance mode for central's `appliance_backups.retention_days`, 35 days on prod and 7 on staging,
as [fil-forge/infra-central#588](https://github.com/fil-forge/infra-central/pull/588) sets it, and deletes it a day after that. A
staging snapshot taken before that change applied keeps its 35-day lock. Never raise
`min_decryption_version` on the unseal key inside that window, or the older snapshots stop
restoring.

To take one now, as root:

```sh
scripts/host/snapshot-openbao.sh
```

Each run stamps `openbao_snapshot_last_success_timestamp`, described in
[observability.md](observability.md#the-openbao-snapshot-stamp).

[Restore the appliance's OpenBao from a snapshot](runbook/restore-openbao-from-snapshot.md) brings a
lost store back from one of these snapshots, checks a snapshot without downtime, and describes the
quarterly restore drill.

**The Postgres WAL archive and base backups.** Postgres archives every WAL segment through WAL-G to
`<region>/postgres/<system identifier>/wal_005/` in the backup bucket, and
`filone-postgres-backup.timer` adds a base backup to `<region>/postgres/<system
identifier>/basebackups_005/` once a day. Both nodes archive: each `platform/versions.env` sets
`POSTGRES_ARCHIVE_MODE=on` and `POSTGRES_ARCHIVE_TIMEOUT=60`, and each has taken base backups since
2026-12-13. [The decision record](decisions/2026-12-postgres-wal-archive.md#prod-switched-on-early) says why
prod switched on before staging's restore had been tried. Staging's archive was restored the same
day, following "Restore Postgres from the archive into a scratch cluster" below. A restore
to a point in time needs a base backup from before that point and every segment after it, so the
archive reaches back as far as the oldest base backup the bucket still holds, after which the bucket
expires base backups and segments alike: 7 days on staging, as
[fil-forge/infra-central#588](https://github.com/fil-forge/infra-central/pull/588) sets it, and 35
on prod.

The system identifier is the cluster's, chosen by `initdb`:

```sh
docker exec filone-platform-postgres-1 psql -U admin -d admin -Atc 'SELECT system_identifier FROM pg_control_system()'
```

- **Turning it on or off** is a change to those two lines. Both are on Postgres's command line, so
  the deploy that applies either recreates Postgres, behind each Piri's proving gate with the apps
  stopped, like any other platform change. Once the first base backup has landed, add the node to
  infra-central's `appliance_postgres_archive_appliances`, so that the archive alerts cover it;
  listed earlier, "Appliance Postgres base backup is stale" fires until then. To turn it off, take
  the node off that list first: a node still listed fires the same alert 26 hours after its last
  base backup.
- **WAL-G** is a binary on the host, pinned in `node.env` (`WALG_VERSION`, `WALG_SHA256`) and
  installed by `install-tools.sh` under `/usr/local/lib/fil-one/wal-g/<version>/`. The deploys never
  run that script, so run it as soon as a new pin reaches the checkout. The next reconcile pass then
  writes the new version to `/run/fil-one/walg/wal-g-version`, and `archive_command` runs it from
  the next segment on, with no restart. Until then the version before it goes on archiving, and the
  deploys warn. On a node archiving for the first time, segments wait in `pg_wal` and "Appliance
  Postgres WAL archive is failing" fires. Remove a version's directory by hand once nothing names
  it.
- **Its config** is rendered from `filone/backup-target` to
  `/run/fil-one/walg/<system identifier>.json` on every reconcile pass and every platform deploy,
  readable only by the container's `postgres` user (uid 999). It lives on tmpfs, so after a reboot
  Postgres starts without it, and archiving fails until the first pass renders it, then catches up.
  A failure to render warns and lets the deploys go on.
- **The timer** is enabled by each platform deploy and reconcile pass while `versions.env` turns
  archiving on, and disabled while it does not. Until the running cluster's archive has a base
  backup, every pass starts one, and again after a reboot or anything else that leaves a gap in the
  archive. To take one now, as root:

  ```sh
  scripts/host/backup-postgres.sh
  ```

  It runs WAL-G in a container of its own, `filone-postgres-backup`, from the Postgres image, with
  the data directory read-only, 1 GiB of memory and two CPUs. `docker stats filone-postgres-backup`
  shows it while it runs. Runs take turns on a lock. The timer's run waits up to ten minutes for one
  started by hand to finish, and gives up without touching it if it has not; reconcile passes start
  none while a run holds the lock.
- **To check the archiver:**

  ```sh
  docker exec filone-platform-postgres-1 psql -U admin -d admin \
    -c 'SELECT archived_count, failed_count, last_archived_wal, last_archived_time, last_failed_wal, last_failed_time FROM pg_stat_archiver'
  docker logs --since 1h filone-platform-postgres-1 2>&1 | grep -i -e wal-g -e archive
  ```

- **The off switch.** When the archive fails and cannot be fixed before `pg_wal` fills the control
  volume, stop archiving without a restart, as root:

  ```sh
  touch /run/fil-one/walg/discard-wal
  ```

  From the next segment on, `archive_command` reports each segment as archived and uploads nothing.
  Postgres removes the backlog at its next checkpoint, and the archive has a gap from then on: no
  restore can reach a point inside it. "Appliance Postgres WAL archive is switched off" fires after
  15 minutes and keeps firing until the switch is cleared. It counts from the file's modification
  time, so touching the file again restarts the 15 minutes. Clear it once the cause is fixed, then
  take a base backup straight away, since restores after the gap start from one:

  ```sh
  rm /run/fil-one/walg/discard-wal
  scripts/host/backup-postgres.sh
  ```

  A reboot clears the switch too, and the next reconcile pass starts that base backup. A base
  backup that was running while the switch was set fails, saying the archive gained a gap while it
  ran, since WAL it needs may be gone; the one after the switch is cleared replaces it. The switch
  is not a way to turn archiving off for good; `versions.env` is.

Each pass stamps the archiver's state, and each base backup its time, as described in
[observability.md](observability.md#the-postgres-wal-archive). WAL-G sends a CRC32 checksum with
every upload, which the bucket's Object Lock requires. Besides writing, it reads only timeline
history files, which central's writer policy lets it read under the node's own prefix, and a base
backup's stop sentinel, which v3.0.10 checks for once it has started the backup in Postgres and
reserved its name, and which the policy grants since
[fil-forge/infra-central#590](https://github.com/fil-forge/infra-central/pull/590). The key
can't delete a backup or change a locked version, but a put to an existing key adds a newer current
version, so a restore after a leaked key reads the versions written before the leak; central's
[backup target
decision](https://github.com/fil-forge/infra-central/blob/main/docs/decisions/2026-11-appliance-backup-target.md)
says more.

**Restore Postgres from the archive into a scratch cluster.** Staging's archive was restored this
way on 2026-12-13, on the staging host itself. Run it on a machine with Docker and a credential
that can read the backup bucket, from central; the node's writer key cannot. An SSO session's
credentials work, with their session token. Use the image the node's `versions.env` pins and the
WAL-G binary its `node.env` pins, which `install-tools.sh` puts under
`/usr/local/lib/fil-one/wal-g/<version>/` on a node.

Give WAL-G a config like the node's, which is `/run/fil-one/walg/<system identifier>.json`, in a
scratch directory of its own: the node's `AWS_REGION`, the reading credential in place of the
node's, `S3_ENABLE_VERSIONING` set to `disabled`, and a `WALG_S3_PREFIX` naming the archive to
restore. That is the node's own prefix for the cluster running now. For a cluster that is gone, such
as one lost with the node's control volume, it is
`s3://<bucket>/<region>/postgres/<the lost cluster's system identifier>`, since a rebuilt node
archives under a new identifier. The image has no CA bundle, so mount the host's and point
`WALG_S3_CA_CERT_FILE` at it. Keep the config readable by root and the container's user only, and
delete it afterwards.

```json
{
  "WALG_S3_PREFIX": "s3://<bucket>/<region>/postgres/<system identifier>",
  "AWS_REGION": "<the node's AWS_REGION>",
  "AWS_ACCESS_KEY_ID": "<reading credential>",
  "AWS_SECRET_ACCESS_KEY": "<reading credential>",
  "AWS_SESSION_TOKEN": "<reading credential, for an SSO session>",
  "S3_ENABLE_VERSIONING": "disabled",
  "WALG_S3_CA_CERT_FILE": "/etc/ssl/certs/ca-certificates.crt"
}
```

The scratch directory, the config (mode 0600) and an empty `pgdata` inside the directory are all
owned by the image's Postgres user, UID 999. Then fetch a base backup and set the recovery target:

```sh
D=/root/restore-scratch   # holds restore.json and pgdata/
WALG=/usr/local/lib/fil-one/wal-g/<version>
IMAGE=<POSTGRES_IMAGE from the node's platform/versions.env>
run() {
  docker run --rm -u 999:999 -v "$D:/scratch" -v "$WALG:/opt/walg:ro" \
    -v /etc/ssl/certs/ca-certificates.crt:/etc/ssl/certs/ca-certificates.crt:ro "$IMAGE" "$@"
}
run /opt/walg/wal-g --config /scratch/restore.json backup-list
run /opt/walg/wal-g --config /scratch/restore.json backup-fetch /scratch/pgdata LATEST   # or a backup's name from before the target
chmod 0700 "$D/pgdata"
touch "$D/pgdata/recovery.signal"
cat >>"$D/pgdata/postgresql.auto.conf" <<'CONF'
restore_command = '/opt/walg/wal-g --config /scratch/restore.json wal-fetch %f %p'
recovery_target_time = '<UTC time to stop at>'
recovery_target_action = 'promote'
CONF
chown -R 999:999 "$D/pgdata"
```

Start the scratch cluster with `archive_mode=off`: it has the production cluster's system
identifier, and once promoted it would push into the production archive. Start `postgres` itself as
the entrypoint. The image's entrypoint checks its own data directory, finds it empty and refuses to
start without a superuser password. With `listen_addresses` empty the cluster takes connections on
its socket only.

```sh
docker run -d --name restore-scratch -u 999:999 -v "$D:/scratch" -v "$WALG:/opt/walg:ro" \
  -v /etc/ssl/certs/ca-certificates.crt:/etc/ssl/certs/ca-certificates.crt:ro \
  --entrypoint postgres "$IMAGE" -D /scratch/pgdata -c archive_mode=off -c listen_addresses=''
docker logs -f restore-scratch
```

Postgres replays the archive to the target, logs `recovery stopping before commit` and `selected new
timeline ID`, then promotes and accepts connections. Leave out `recovery_target_time` to replay to
the end of the archive. Query it with `docker exec restore-scratch psql -U <the node's
POSTGRES_USER> -d <database>`, then remove the container, the scratch directory and the config.

To test the archive rather than recover from it, stop at a named point instead of a time. Run
`select pg_create_restore_point('<name>')` on the live cluster, which writes only a WAL record, and
then `select pg_switch_wal()` so the segment holding it archives at once. Set
`recovery_target_name = '<name>'` in place of `recovery_target_time`, and compare each table's row
count in the scratch cluster with the live counts taken at the point. Postgres logs `recovery
stopping at restore point`.

**Give a node a new host token.** The host token is the OpenBao token every deploy, reconcile pass
and snapshot runs as, under the `filone-host` policy. A node provisioned before snapshots existed
holds one under the older `filone-deploy` policy, which cannot take a snapshot, and its snapshot job
says so. Rotate the token the same way, or replace it after a restore from a snapshot older than
the token's 72-hour period:

```sh
scripts/host/provision-host-token.sh
```

It asks for the root token from 1Password, or from central when that copy is lost
([Reading them back](https://github.com/fil-forge/infra-central/blob/main/docs/appliance-onboarding.md#reading-them-back)), writes the policy, puts the new token in
`/etc/fil-one/bao-token` before revoking the old one, and deletes `filone-deploy`.

On a node that already holds its backup key and predates snapshots, run the two in this order:
`provision-host-token.sh`, then `provision-backups.sh`. The second checks the key, uploads the
first snapshot and enables the timer; run first, it stops at the snapshot that the old token
cannot take.

**Replace the root token after a leak or a loss.**
[Replace the root token of an appliance's OpenBao](runbook/replace-openbao-root-token.md) mints a
replacement for a leaked token, revokes it and covers the snapshots that still hold it, or
regenerates a lost one from the recovery key. Both update central's copy too.

**Reissue the Piris' delegations to sprue after SPRUE_DID, their commands or a Piri's hostname
change.** Run `keygen.sh` again; provisioning runs it too. It compares each delegation's stored
audience, commands and issuer against the current `SPRUE_DID`, the script's command list and the
Piri's DID, and reissues when any differs, so this is the same command as the first run. A Piri's
DID is the did:web of its public URL, so it changes only when the hostname does. The proofs are read only by
`onboarding-request.sh`: sprue keeps the copy it was given at registration, so a provider already
registered there needs registering again before it holds the new delegation.

**Take a node out of service.** Revoke its unseal token at central and restart its OpenBao. It comes
back sealed, and every deploy on it fails at the first step.

```sh
# at central
bao token revoke -accessor <accessor>
```

Retiring the region for good is infra-central's "Retiring a region": that apply also deletes
central's copy of the node's root token and recovery key. Delete the 1Password entry yourself.

**Read the logs.** Everything ships to Grafana Cloud, labelled with the node and its region. On the
box:

```sh
journalctl -u filone-reconcile.service -n 200
docker logs --tail 200 filone-piri-0
```

In Grafana Explore, select the Loki datasource and query `{appliance="staging-eu-central-3"}` for
everything the node ships, or `{node="staging/eu-central-3"}` for one box. Docker logs carry
`service_name="appliance-<stage>-<region>-<compose-service>"`, so Piri on staging is
`{service_name="appliance-staging-eu-central-3-piri"}`, Piri on prod is
`{service_name="appliance-prod-us-east-2-piri"}`, and Ingot ends in `-ingot`. The Piris
share one `service_name`; add `instance="staging/eu-central-3/piri-1"` to read one of them.

Host metrics sit in the Prometheus datasource under the same `appliance`, `node` and `region` labels, with
`service_name="appliance-<stage>-<region>-host"` and `instance` set to the node name, so
`node_filesystem_avail_bytes{node="staging/eu-central-3"}` is the staging appliance's free space.
On prod/us-east-2 the series come from the Alloy container's node exporter; on staging they come
from the host's own exporter and cAdvisor. Container metrics such as
`container_memory_working_set_bytes` come from the host's cAdvisor on staging and from the cAdvisor
in the Alloy container on prod/us-east-2. Caddy's request metrics ship from both nodes under `service_name="appliance-<stage>-<region>-caddy"`
and `job="caddy"`; [observability.md](observability.md#caddy-requests) has the 5xx queries.

**Add a Piri to a running node.** The node and central keep running: no reset, no restart of the
Piris already there, and customer reads and writes carry on. The new Piri is `piri-<n>`, the next
index after the last one in the node's `apps/compose.yml`. The procedure is the same on staging
and prod, with these values:

| | staging/eu-central-3 | prod/us-east-2 |
|---|---|---|
| Piris today | `piri-0` to `piri-5` | `piri-0` |
| Data directory | `/mnt/data/fil-one/data/piri-<n>` | `/mnt/data/fil-one/piri/piri-<n>`, on the `piri` dataset |
| Hostname | `piri-<n>.eu-central-3.staging.fil-forge.com` | `piri-<n>.us-east-2.fil-forge.com` |
| DNS record | add `piri-<n>` to the list in `terraform/envs/staging/eu-central-3/main.tf` and apply | not in Terraform: add an A record to `162.43.174.98` beside `piri-0`'s |
| Site block | `nodes/staging/eu-central-3/platform/config/caddy/host-caddy.caddy` | `nodes/prod/us-east-2/platform/config/caddy/Caddyfile`, plus an alias on Caddy |
| Port | `127.0.0.1:<15100 + n>:3000` | none; Caddy reaches it on the `filone` network |
| Caddy picks it up with | `scripts/host/reload-staging-host-caddy.sh` | `scripts/host/deploy-platform.sh` |

Two steps differ on prod:

- **Its Piris share one object storage path.** `[repo.s3]` in
  `nodes/prod/us-east-2/apps/config/piri/piri-base-config.toml.tpl` is one section for every Piri,
  with `PIRI_S3_PATH` (`fil-one/piri-0-mainnet/`) from `node.env`. A second Piri there needs a path of its
  own first, which takes a code change this procedure does not cover.
- **Its platform deploy stops the apps once.** The host cannot reach its own public address, so
  Caddy carries each public hostname as an alias on the `filone` network. A new alias changes
  Caddy's service definition, so `deploy-platform.sh` recreates Caddy rather than reloading it,
  and like any platform change it waits for every Piri's safe window and stops the apps until
  Caddy is back. On staging the host's Caddy reloads and nothing stops.

1. Give it a hostname and a data directory: add the DNS record, then on the host create the data
   directory with `install -d -m 0755 <data directory>`. A Piri without its directory is left out
   of the deploy.
2. Pause deploys on the node, so the next step does not start a Piri that has no identity yet.
   Stop the timer, then wait on the deploy lock for any running pass to finish and cancel a
   retry systemd has queued after a failed one:

   ```sh
   systemctl stop filone-reconcile.timer
   flock /run/fil-one/deploy.lock systemctl stop filone-reconcile.service
   ```
3. Merge a pull request that adds `piri-<n>` to `nodes/<node>/apps/compose.yml`, copied from the
   last Piri's service with every `piri-<n-1>` and `piri_<n-1>` renamed, `depends_on` pointing at
   `piri-<n-1>`, and on staging the next loopback port. Add its site block next to the others in
   the site block file. On staging, also add its `http://` hostname to the block that imports
   `filone-acme-peer`, and its site block and alias to machine `b`'s Caddy
   (`platform/config/caddy/Caddyfile` and the `caddy` service in `platform/compose.yml`), so that
   machine `b` obtains the new certificate and serves the same sites. On prod, also add `piri-<n>.${PIRI_HOSTNAME_SUFFIX}` to Caddy's aliases in
   `nodes/prod/us-east-2/platform/compose.yml`. If the node's other Piris declare a failure domain
   path (`PIRI_<n>_FAILURE_DOMAIN` in `node.env`), declare the new one's beside them.
4. On the node, bring the checkout to that commit and create the new Piri's identity, delegation
   and owner wallet. Everything that already exists is left alone.

   ```sh
   . /etc/fil-one/node.conf
   git -C "$FILONE_CHECKOUT" fetch origin && git -C "$FILONE_CHECKOUT" reset --hard origin/main
   scripts/host/keygen.sh
   scripts/host/onboarding-request.sh
   ```

5. Send central the one `make onboard-appliance` command for `piri-<n>`, and fund its owner wallet
   as in [step 6](#6-onboarding-then-the-apps). Central adds it to the region's storage nodes and
   returns the same Ingot delegation as before, so there is nothing to store.
6. Deploy. Load the new site block with the node's Caddy command from the table, then run
   `provision-apps.sh`, the only way a Piri's first start may create its proof set. It skips the
   secrets OpenBao already holds and allows only `piri-<n>` to create a proof set, since the others
   have configs. Its deploy creates `piri_<n>`'s database, leaves the other Piris running and
   starts the new one after them, and it prints the new Piri's log while that first start
   registers it on chain and creates its proof set, which takes minutes. Its acceptance checks
   restart OpenBao once. It is safe to rerun; a plain `deploy-apps.sh` would leave `piri-<n>`
   refusing to start.

   ```sh
   scripts/host/reload-staging-host-caddy.sh   # on prod: scripts/host/deploy-platform.sh
   scripts/host/provision-apps.sh
   systemctl start filone-reconcile.timer
   ```

7. Check it. `https://piri-<n>.<suffix>/readyz` answers, the status document lists it, and its
   logs in Grafana (`instance="<node>/piri-<n>"`) show `/blob/accept` as uploads reach it. Within
   one proving period its Prove task runs and its proving alerts stay quiet; [Piri's proving
   alerts](#piris-proving-alerts) say where to look when they do not.

Several Piris at once, such as staging's `piri-3` to `piri-5` for Reed-Solomon 4+2, take the same
steps once for all of them: one pull request adds them all, and each step on the host covers every
new Piri. After steps 1 to 3, on the host:

1. `keygen.sh` creates each new Piri's key, delegation and owner wallet, and prints the wallet
   addresses.
2. Fund each new owner wallet with at least 6 tFIL from a Calibration faucet. This is by hand: no
   script sends funds.
3. `onboarding-request.sh` prints one `make onboard-appliance` command per Piri, each with
   `PIRI_PATH`, its failure domain path from `node.env`. Send central every Piri's command, not
   only the new ones: for a Piri already onboarded the run only records its path. Central then runs
   once more with `LEVEL=2`, which sends hilt every path and the level (infra-central's
   `docs/appliance-onboarding.md`, "Failure domains").
4. `provision-apps.sh` creates each new Piri's database and starts them one after another, each
   once the one before it is healthy, each creating its proof set.

**Reset the apps on staging.** This drops the `ingot` and Piri databases and empties the apps'
data directories; `provision-apps.sh` recreates the databases empty. It keeps the node's identity: OpenBao and its
unseal token, every key and wallet, and the hilt proof. The node is reset first, and the apps stay
stopped until central has been reset too:

```sh
scripts/host/reset-apps.sh
```

It shows what it will stop, drop and empty, and asks you to type `reset-<stage>`; `--yes` skips the
question. It refuses any other stage, production included; the paragraph below covers
production. It disables `filone-reconcile.timer` before it stops the apps,
because a reconcile pass starts any app container that is not running. Once central is reset,
bring the apps back:

```sh
scripts/host/keygen.sh
scripts/host/onboarding-request.sh
# central runs the make onboard-appliance commands it prints
scripts/host/provision-apps.sh
systemctl enable --now filone-reconcile.timer
```

`keygen.sh` keeps every key and wallet; it reissues a Piri's delegation to sprue only when
`SPRUE_DID`, the delegated commands or the issuer changed, and the onboarding request carries
that delegation. Each Piri needs onboarding again before it starts: until then the registrar
refuses its `piri init`, the container restarts and `provision-apps.sh` stops with
`deploy-apps.sh failed`. Start the apps with `provision-apps.sh`, not `deploy-apps.sh`: each Piri's
data directory is empty, so each creates a new proof set, which only `provision-apps.sh` allows.
It is safe to rerun and skips the secrets OpenBao already holds. infra-central's
[app reset guide](https://github.com/fil-forge/infra-central/blob/main/docs/reset-apps.md) covers
central's side, and the on-chain cost of leaving the old proof sets behind.

**Reset the apps on production.** Only for a production stage that holds nothing worth keeping,
and only alongside the same reset of central's production stage, which infra-central's app reset
guide covers. The node's half is the same script with `--production`:

```sh
scripts/host/reset-apps.sh --production
```

It always asks you to type `reset-prod`; `--yes` is refused. The apps start again with
the same steps as on staging. Two things on this node are outside
what it wipes. Ingot's catalog log has a dataset of its own, `ingot/segments`, which the reset does
not empty: it stops before changing anything when that dataset holds data. Piri's blobs and IPNI
adverts are in the site's object storage, under the path `PIRI_S3_PATH` names, and stay there.
Check that folder is empty first, and clear it by hand if it is not, taking care to stay inside it:
the bucket is shared with other data.

**Change the payee of a node's Piris.** Each Piri is registered in the ServiceProviderRegistry as a
provider with two addresses: the worker, which is the Piri's owner wallet, and the payee, which
Filecoin Pay settles its earnings to. Piri sends `PAYEE_ADDRESS` only when it registers, and a reset
keeps the registration, so changing `PAYEE_ADDRESS` alone changes nothing. Only the current payee
can remove a provider. Once a provider is removed, the next `provision-apps.sh` registers it again
under a new provider ID, with the payee from `node.env`. The registry's owner can instead move a
payee with `changePayee`. Do this only as part of a reset of the node's apps (above), because the
old proof sets belong to the old provider.

1. Reset the node and central as above, and leave the apps stopped.
2. Merge the new `PAYEE_ADDRESS` into `nodes/<node>/node.env` and update the node's checkout.
3. On the node as root, run `bash` first: root's shell is fish, which rejects the variable and
   function syntax below. Then list each Piri's provider:

   ```sh
   . /etc/fil-one/node.conf
   set -a; . "$FILONE_CHECKOUT/nodes/$FILONE_NODE/node.env"; set +a
   rpc=https://api.calibration.node.glif.io/rpc/v1
   piri_bao() {
     BAO_TOKEN="$(cat /etc/fil-one/bao-token)" docker exec -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN \
       filone-openbao bao kv get -mount=filone -field="$2" "$1"
   }
   piris=$(docker compose --project-directory "$FILONE_CHECKOUT/nodes/$FILONE_NODE/apps" \
     config --no-interpolate --services | grep -E '^piri-[0-9]+$' | sort -V)

   for piri in $piris; do
     address="$(piri_bao "$piri" owner_wallet_address)"
     echo "$piri $address"
     cast call "$SERVICE_PROVIDER_REGISTRY_ADDRESS" \
       'getProviderByAddress(address)((uint256,(address,address,string,string,bool)))' \
       "$address" --rpc-url "$rpc"
     cast balance --ether "$address" --rpc-url "$rpc"
   done
   ```

   Each provider shows its ID, its worker, its payee, its name and description, and `true` for
   active. Each wallet needs at least 6 tFIL: registering again costs 5, which is not refunded, and
   the gas comes from the same wallet.
4. Remove the providers, from their current payee:
   - **The payee is the Piri's own owner wallet** (it registered without `PAYEE_ADDRESS`): send
     `removeProvider()` from each wallet, in the same `bash` session:

     ```sh
     for piri in $piris; do
       cast send --private-key "0x$(piri_bao "$piri" owner_wallet_key)" \
         "$SERVICE_PROVIDER_REGISTRY_ADDRESS" 'removeProvider()' --rpc-url "$rpc"
     done
     ```

     `cast` takes a raw key only as `--private-key`; it ignores an `ETH_PRIVATE_KEY` variable. The
     key stays out of the terminal and the shell history, which records the `$(...)` unexpanded,
     but it is in `cast`'s command line while `cast` runs, a few seconds per Piri, where any user on
     the node can read it with `ps`. Run it only on a node without other interactive users.

   - **The payee is a Safe multisig:** its signers send one Safe transaction, built in the
     Transaction Builder at https://safe.filecoin.io/, that calls
     `removeProvider(uint256 providerId, bytes signature)` on `SERVICE_PROVIDER_REGISTRY_ADDRESS`
     once per provider, with the IDs from step 3 and `0x` as the signature.
     `removeProvider()` without arguments does not work here: it looks the provider up by the
     caller's address, which only finds it when the worker calls, and requires that caller to be
     the payee too.

   Run the loop from step 3 again: each provider now shows `false` for active.
5. Start the apps with `provision-apps.sh` and turn reconcile back on, as the reset describes.
   Each Piri registers as a new provider with the new payee.

**Move Ingot's data directory on staging.** A one-off for the change that moved it from the ZFS pool
to `/var/lib/fil-one/ingot` on the root SSD. The directory holds the catalog log under `segments`
and the cache, so copy them across before the new mount goes live. Before merging
that change, stop reconcile and Ingot, and copy. Stopping the timer leaves a pass already running,
and a retry systemd queued after a failed one, either of which could start Ingot again mid-copy.
Wait for the running pass on the deploy lock rather than kill a deploy halfway, then cancel the
retry:

```sh
sudo systemctl stop filone-reconcile.timer
sudo flock /run/fil-one/deploy.lock systemctl stop filone-reconcile.service
sudo docker stop filone-ingot
sudo install -d -m 0755 /var/lib/fil-one/ingot
sudo rsync -aHAX --numeric-ids /mnt/data/fil-one/data/ingot/ /var/lib/fil-one/ingot/
```

Merge, then deploy and restart the timer:

```sh
sudo scripts/host/reconcile.sh
sudo systemctl start filone-reconcile.timer
```

Staging takes no uploads from the `docker stop` until reconcile recreates Ingot. If reconcile runs
before the copy, Ingot fails to start on the missing directory rather than starting empty. Once
`docker inspect -f '{{range .Mounts}}{{.Source}} {{end}}' filone-ingot` lists
`/var/lib/fil-one/ingot` and `scripts/ci/smoke-test.sh staging/eu-central-3` passes, remove the old
copy: `sudo rm -rf /mnt/data/fil-one/data/ingot`.

**Move Postgres's data directory on staging.** A one-off for the change that moved it from
`/mnt/data/fil-one/control/postgres` on the ZFS pool to `/var/lib/fil-one/postgres` on the root SSD.
The root filesystem is a RAID0 of two SSDs, so one failed drive loses Postgres.

The Piris and Ingot keep their state in Postgres, so the whole node stops for the copy. Before
merging, stop reconcile, each Piri in its proving window, Ingot and Postgres, then copy:

```sh
cd /root/fil-one/infra-nodes
sudo systemctl stop filone-reconcile.timer
sudo flock /run/fil-one/deploy.lock systemctl stop filone-reconcile.service
for n in 0 1 2 3 4 5; do
  sudo flock /run/fil-one/deploy.lock sh -c "scripts/host/pdp-gate.sh piri-$n </dev/null && docker stop filone-piri-$n"
done
sudo docker stop filone-ingot filone-platform-postgres-1
sudo install -d -m 0700 /var/lib/fil-one/postgres
sudo rsync -aHAX --numeric-ids /mnt/data/fil-one/control/postgres/ /var/lib/fil-one/postgres/
sudo rsync -aHAXn --checksum --delete --itemize-changes /mnt/data/fil-one/control/postgres/ /var/lib/fil-one/postgres/
```

The last command must list nothing. Merge, then deploy and restart the timer:

```sh
sudo scripts/host/reconcile.sh
sudo systemctl start filone-reconcile.timer
```

Once `docker inspect -f '{{range .Mounts}}{{.Source}} {{end}}' filone-platform-postgres-1` lists
`/var/lib/fil-one/postgres` and `scripts/ci/smoke-test.sh staging/eu-central-3` passes, keep the old
directory for a week, then `sudo rm -rf /mnt/data/fil-one/control/postgres`. To roll back before the
node takes writes, revert the change and deploy; after that, copy back the other way with the same
stops.

**Move staging's Postgres to PostgreSQL 18.** A one-off for the change that moves staging from
`postgres:16-alpine` to production's Postgres: the image digest prod pins, the builtin `C.UTF-8`
locale and the bind at `/var/lib/postgresql`, from a new directory, `/var/lib/fil-one/postgresql`.
Nothing is migrated. The move is an app reset of the node and of central's staging stage, after
which the apps are onboarded again on the new, empty cluster
([decision record](decisions/2026-12-staging-postgres-18.md)). The Alpine cluster stays in
`/var/lib/fil-one/postgres`, without the app databases the reset drops, until step 8 removes it.

The change is safe to merge at any time. Until the reset has emptied every Piri's and Ingot's data
directory, `deploy-platform.sh` on staging refuses to run, before it stops or starts anything, and
the Alpine cluster keeps serving. Merged before step 1, every reconcile pass fails at the platform
deploy with that refusal until the reset: "Appliance has stopped reconciling" fires, Test nodes
fails for staging, no other platform change, such as an OpenBao bump, reaches staging, and a
stopped platform container is not started again. App image bumps still deploy. Merge it at step 3.

It takes root on the staging host (steps 1 and 4 to 8), someone who runs infra-central against
staging for `make reset-apps` and `make onboard-appliance` (steps 2 and 6), the signers of
staging's payer, a Safe, if a Piri hits `InsufficientLockupAllowance` (step 6; [Piri is not adding
aggregates on chain](#piri-is-not-adding-aggregates-on-chain) says what they sign), tFIL to fund
each Piri's owner wallet (step 6), write access here to merge and to start Test nodes (steps 3, 7
and 8), and FilOne's staging credentials for the tenant reset in step 6.

Plan for two hours of downtime, from step 1 until step 7 passes, and longer while a Piri waits for
its onboarding, a wallet top-up or the Safe's signers. Before step 1, say in `#filone-eng` that
staging is going down, and hold these until step 7 passes:

- **Prod promotions.** Test nodes fails for staging while it is down and posts each failure to
  `filone-alerts`, so the prod promotion pull request is not rebuilt. Do not merge it, or run
  `promote-prod.yml` by hand.
- **The Fil One console's tests against https://staging.fil.one.** They use this node, so they
  fail, and the console's production deploys wait for them.
- **Pushes to infra-central's `main`.** An apply there scales central's services back up while its
  reset drops their databases, so none lands until step 6 is done.
- **Staging's alerts.** Silence the staging appliance for the window. "Appliance has stopped
  reconciling", "Appliance container is not running" for each Piri and Ingot, and "Appliance site
  is failing most requests" fire, and so may any alert that reads Piri's or Ingot's metrics.
  Central's "Service has no healthy hosts" fires while its reset has the services scaled to zero.

1. Reset the node's apps, on the Alpine cluster that is still running. Type `reset-staging` when
   it asks:

   ```sh
   cd /root/fil-one/infra-nodes
   sudo scripts/host/reset-apps.sh
   ```

   It disables `filone-reconcile.timer`, stops the Piris and Ingot, drops their databases and
   empties their data directories. The apps stay stopped, and no reconcile pass runs, until steps 6
   and 7 start them. Its closing lines suggest `deploy-apps.sh`; step 6 uses `provision-apps.sh`,
   as the app reset guide does.

2. Reset central's staging stage, from infra-central, as step 2 of its
   [app reset guide](https://github.com/fil-forge/infra-central/blob/main/docs/reset-apps.md).
   Read the opening of that guide's "Procedure" first: if central's onboard phase has changed
   since staging's provision Lambda image was published, publish a new image before you start.
   Steps 3 to 5 here can run while it purges sprue's `agent-message` bucket.

   ```sh
   make reset-apps STAGE=staging
   ```

3. Merge the pull request, unless it has merged already.

4. On the host, create the new directory and bring the checkout to `main`. The directory is
   `0755`, not `0700` as the Alpine cluster's is: the image keeps the cluster in `18/docker` below
   it, `0700` and owned by its `postgres` user, and that user has to pass through to reach it.

   ```sh
   sudo install -d -m 0755 /var/lib/fil-one/postgresql
   sudo git -C /root/fil-one/infra-nodes fetch origin
   sudo git -C /root/fil-one/infra-nodes reset --hard origin/main
   ```

5. Deploy the platform, with `deploy-platform.sh` rather than `reconcile.sh`, which would also
   start the apps before `provision-apps.sh` allows their proof sets. With the apps stopped there
   is no proving window to wait for. The deploy pulls the image, recreates Postgres on the new
   directory, where it initialises an empty cluster, and runs `postgres-init`, which creates the
   `piri` and `ingot` roles with the passwords OpenBao holds.

   ```sh
   cd /root/fil-one/infra-nodes
   sudo scripts/host/deploy-platform.sh
   ```

   Check the new cluster, and that the Alpine one is still on disk:

   ```sh
   sudo docker exec filone-platform-postgres-1 psql -U admin -d admin -c 'SHOW server_version' \
     -c 'SELECT datname, datlocprovider, datlocale, datcollversion FROM pg_database ORDER BY 1' \
     -c "SELECT rolname FROM pg_roles WHERE rolname IN ('piri', 'ingot')"
   sudo cat /var/lib/fil-one/postgres/PG_VERSION
   ```

   The first prints version 18, then `b` and `C.UTF-8` for every database with a `datcollversion`
   of `1` for all but `template0`, then both roles. The second prints `16`. If Postgres does not
   come up, `docker logs filone-platform-postgres-1` says why; `Permission denied` on
   `/var/lib/postgresql` is the directory's mode from step 4.

6. Bring the apps back and onboard them, as steps 3 to 7 of the app reset guide. On the host, in
   the checkout, run `sudo scripts/host/keygen.sh` and then `sudo scripts/host/provision-apps.sh`,
   which creates the app databases in the new cluster and lets each Piri create its new proof set.
   Fund each Piri's owner wallet, and have central run the `make onboard-appliance` command that
   `sudo scripts/host/onboarding-request.sh` prints for each Piri. Hilt's delegation to Ingot
   survives both resets, so there is no proof to store. Rerun `provision-apps.sh` once every Piri
   is healthy, for its acceptance checks. Then reset FilOne's tenants for `eu-central-3` and run
   `make smoke STAGE=staging` at central.

7. Turn reconcile back on, and test the node. The last two commands run from your machine:

   ```sh
   sudo systemctl enable --now filone-reconcile.timer
   scripts/ci/smoke-test.sh staging/eu-central-3
   gh workflow run test-nodes.yml --repo fil-forge/infra-nodes --ref main -f nodes=staging/eu-central-3
   ```

   Once Test nodes passes for staging, lift the silences and the holds.

8. A week later, if nothing has called for going back, remove the way back. On the host, check
   that the directory holds the Alpine cluster, then delete it:

   ```sh
   sudo cat /var/lib/fil-one/postgres/PG_VERSION   # 16
   sudo rm -rf /var/lib/fil-one/postgres
   ```

   Then remove the guard, in a pull request of its own: `require_reset_for_postgres_18` in
   `scripts/host/lib.sh`, its call in `deploy-platform.sh`, its cases, stubs and header sentences in
   `lib.test.sh` and `deploy-platform.test.sh`, and the note on its refusal in
   `docs/observability.md`. Since step 5 it has let every platform deploy on staging through, and it
   never runs on prod. Until this step, a revert of the change is the way back, as below.

To go back to the Alpine cluster before step 8, revert the change. If the change that archives
staging's WAL has merged ([its decision record](decisions/2026-12-postgres-wal-archive.md)), whether
or not staging has archived anything yet, the revert also sets staging's `platform/versions.env` to
`POSTGRES_ARCHIVE_MODE=off` and `POSTGRES_ARCHIVE_TIMEOUT=0`, where it conflicts with that change's
lines anyway; or revert that change first. The Alpine cluster cannot run WAL-G's glibc build, so
with archiving on every segment would fail and `pg_wal` would grow on the host's root filesystem.

Before step 1 nothing else is needed: the guard has kept the Alpine cluster serving, and reconcile
deploys the revert like any other merge. From step 1 on, the apps must hold no state when the revert
lands, because the revert removes the guard too. Before step 6 has started them they hold none. Once
it has, reset them again first, as in steps 1 and 2, which also turns the timer off. Then merge the
revert; with the timer off, nothing brings it to the host by itself. Bring the host's checkout to it
with the two `git` commands of step 4 and run `sudo scripts/host/deploy-platform.sh`: the Alpine
cluster comes back with its roles and no app databases. Delete the cluster step 5 created, so that
the change, merged again later, starts from an empty directory, with
`sudo rm -rf /var/lib/fil-one/postgresql/18`. Reset central as in step 2 if that has not run yet,
then bring the apps back as in steps 6 and 7.

## Re-onboarding after identity loss

On a node that takes backups, first
[restore its OpenBao from a snapshot](runbook/restore-openbao-from-snapshot.md), which keeps every
identity and needs no re-onboarding. This section is for a node with no snapshot that restores.

Losing the control storage loses the node's keys, so the rebuilt node comes back with new Piri
DIDs and central still carries the old ones. Ingot is unaffected as long as its hostname holds: the
`did:web` is derived from the region label and the content domain, both of which central also holds,
so a rebuilt node publishes a new key at the same DID and hilt's delegation to it stays valid.
Everything below is about Piri. A node whose Ingot hostname *does* change is a different case, at
the end of this section.

**1. Rebuild.** Give the node empty control storage at its control directory
(`FILONE_CONTROL_DIR` in `node.env`), then run `provision-platform.sh`, with `--first-machine` on a node whose machines share OpenBao,
on the machine that runs the apps. It initialises an empty OpenBao and generates new
identities. The new OpenBao prints a new root token and recovery key: replace the 1Password entry,
and run `make store-appliance-root-credentials` in infra-central again to replace central's copy. The transit key at central is per-node, not per-identity, so it stays. The unseal token
lives on the root disk and survives unless the host was rebuilt too; if it was, ask central for a
new wrapping token. The backup key lived in the old OpenBao and is gone with it, so on a node
that takes backups ask central to run the mint with `MINT_ARGS=--reissue-backup-key` too: a plain
run would see the region's old key in IAM and skip it.

**2. Remove the old identities at central.** Ask whoever runs infra-central to drop the old Piri
DIDs from the delegator's allow list and to deregister or zero-weight the old providers at sprue.
hilt's provider row is keyed by the Ingot DID, which the rebuild does not change, so it stays as it
is.

**3. Onboard the new Piri DIDs.** [Step 6](#6-onboarding-then-the-apps) again, then
`provision-apps.sh` and the timers. hilt's delegation to Ingot is unchanged and central still holds
it in SSM, so ask for the same `ingot-proof.txt` back rather than a reissue, and store it with
`store-hilt-proof.sh`: the rebuilt OpenBao has no copy of it.

The Piri data directories and Ingot's data directory still hold the old identities' blobs and
cache. Staging data is disposable; wipe it and start clean rather than carry data the new identity
cannot serve.

**When the Ingot DID changes too**, because the region label or the content domain moved, central
carries two pieces of state addressed to an identity that no longer exists: hilt's `provider` row,
keyed by the DID, and the delegation stored at
`/forge-central/<stage>/appliance/<region>/hilt-ingot-s3-proof`, keyed by the region. Ask whoever
runs infra-central to clear both before you onboard:

```sh
make retire-region STAGE=staging REGION=eu-central-3
```

It prints what it found, asks for confirmation, then deletes the row and the parameter. Run it
before onboarding. Neither problem it fixes shows up in the onboarding dry run: that reads hilt by
the *new* DID, finds nothing and reports a clean registration, so the UNIQUE conflict on the
provider row only surfaces once `Apply` has written the allow-list and sprue entries. The stale
delegation raises no error at central at all; it shows up as a 403 on Ingot's first S3 call.
Onboarding's log line has to read "issued hilt's S3 delegation to the appliance" with the new Ingot
DID as the audience. "Returning the delegation issued earlier" means the retire did not take.

`retire-region` leaves `unseal-token.accessor` alone, which is what the onboard phase checks before
it will admit a region at all. It does not touch sprue's registration for the old Piri DIDs either,
which is the same tidying step 2 above describes.

## Rebuilding prod/us-east-2's storage

A one-off that moves prod/us-east-2 from one ZFS mirror of whole drives to the two pools [the
storage record](decisions/2026-11-prod-us-east-2.md#ingots-cache-has-a-pool-of-its-own) gives: a
1 TiB partition of each drive mirrored as the state pool `data`, and the rest of each drive
striped as the cache pool `blobcache`. The state, about 25 GB, is saved to the OS disk and received
into the new state pool. Ingot's cache, 2.65 TB on 2026-12-18, is not copied, because Piri holds
every blob in it, so the cache starts empty and Ingot reads from Piri until it refills.

The node takes no uploads from step 3, and from step 5 until step 16 Ingot's S3 endpoint and Piri
are down. The whole procedure has to fit between two of Piri's challenge windows, about 23 hours;
step 1 says how to read them. Steps 1 and 2 leave every service running. Steps 3 to 9 can be
undone by starting everything again, as each says.

**Step 10 is irreversible.** It destroys the old pool and wipes both drives. From then on the node's
state exists only in the stream step 8 saves, on the OS disk and in the copy step 8 takes off the
host, and in central's backups (the Postgres WAL archive and base backups, and the OpenBao
snapshots), until step 13 restores it. Central's backups hold neither Piri's wallet key store nor
reconcile's state.

The change that commits this layout to the repository, the cache pool's budget in `node.env`, the
key unit and Docker drop-in in `nodes/prod/us-east-2/host/`, and bootstrap's checks for two pools,
is merged at the end of step 9. Merged while reconcile runs, it would give Ingot the new pool's
10.5 TB budget on the old pool's 3.84 TB cache quota; reconcile is off from step 3. Before step 3:

- Have that change approved, with CI green, so that merging it is one click.
- Hold any open change that promotes images to prod/us-east-2. Step 11 deploys whatever `main`
  holds, and a new Piri or Ingot should not ship together with the storage rebuild.
- Tell the team's alerts channel. The merge's own run and the hourly test-nodes run post prod
  smoke-test failures there while the node is down, and step 2 silences only Grafana's alerts.

Run everything on the appliance as root from `/opt/fil-one/infra-nodes`, unless a step says
otherwise, and keep a second SSH session open throughout. Run steps 8 to 15 inside tmux
(`tmux new -s split`, and `tmux attach -t split` after a dropped connection): a dropped SSH session
would kill a send, a receive or the wipe, and steps 9 to 15 use shell variables the steps before
them set.

1. **Check the timing, the space and the key.** Nothing here stops or changes a service.

   Piri's proving window:

   ```sh
   docker exec filone-piri-0 piri client pdp proofset state --config /data/piri/piri-config.toml
   docker exec filone-piri-0 piri status upgrade-check --config /data/piri/piri-config.toml; echo "exit $?"
   ```

   The first prints the current epoch, `In Fault State`, `In Challenge Window`, `Has Proven`, and
   `Next Challenge Epoch` twice, with the time until it. An epoch is 30 seconds. A proving period
   is 2880 epochs, a day, and its challenge window is its last 60 epochs, half an hour. Start only
   after the day's proof: `In Fault State` and `In Challenge Window` read false, and both
   `Next Challenge Epoch` lines are most of a day ahead. Both flags follow from the first
   `Next Challenge Epoch` line and read false whenever it is most of a day ahead. `In Fault State`
   also reads true briefly after each window closes, even when the proof landed, until Piri
   schedules the next period; read again. If it stays true, Piri has not scheduled the next period:
   do not start, and find out why. Ignore `Has Proven`: Piri reports it true only while the
   challenge window is open, so it reads false the rest of the day whether or not the proof
   landed. On 2026-12-18 at 22:30 UTC it read false, with the next challenge 21 hours ahead. Ignore
   `Next Challenge Window` too, which can read a day ahead while the day's challenge is still to
   come.
   `upgrade-check` exits 0, `Safe to upgrade`, whenever the window is not open, however close it
   is, and the gate in step 6 does the same: it only waits out a window that is already open. On
   2026-12-18 at 18:39 UTC it exited 0 with `Has Proven` false and the challenge 57 minutes away.
   Read `proofset state` again before step 3 and before step 6. The node has to be back, with Piri
   healthy and following the chain head, before the next challenge epoch. In Grafana,
   `(piri_pdp_proofset_next_challenge_epoch - piri_chain_head_epoch) / 120` is the hours left. A
   rebuild that runs past the window costs that period's payment for the data set, recorded on
   chain as one fault, and nothing more: there is no slashing, and Piri schedules the next period
   once it is back.

   The state's size and the OS disk's free space:

   ```sh
   zfs list -o name,used,quota,reservation -r data
   zfs list -Hp -r -o name,usedbydataset,usedbysnapshots data/fil-one |
     awk '$1 !~ /^data\/fil-one\/ingot\/blobs/ { s += $2 + $3 } END { printf "%.1f GB of state\n", s / 1e9 }'
   df -h /var/tmp
   ```

   `used` would count Postgres's reservation, so the sum reads each dataset's own data. On
   2026-12-18 the state was about 25 GB, nearly all of it Postgres, and the OS disk had 194 GB
   free. The saved stream and the trial receive in step 9 each take about the state's size, so do
   not go on unless the OS disk has three times the state free.

   The key file must match the password manager's copy, because it is the only key to the streams
   step 8 saves. Paste the password manager's copy at the prompt of the second command; the two
   sums must match:

   ```sh
   sha256sum < /etc/zfs/keys/data.key
   read -rs KEY; printf %s "$KEY" | sha256sum; unset KEY
   ```

   Record the two drives' `/dev/disk/by-id` names, which the later steps read back:

   ```sh
   install -d -m 0700 /var/tmp/split
   zpool status -P data | grep -o '/dev/disk/by-id/nvme-[^ ]*' | sed 's/-part[0-9]*$//' |
     sort -u > /var/tmp/split/drives
   cat /var/tmp/split/drives   # two lines, nvme-<model>_<serial>
   ```

2. **Take fresh backups**, so central holds a copy as recent as the one on the OS disk:

   ```sh
   scripts/host/backup-postgres.sh
   scripts/host/snapshot-openbao.sh
   ```

   Silence prod/us-east-2's alerts in Grafana Cloud for the outage: Alloy stops in step 7, so
   "Appliance has stopped reporting" fires with the rest.

3. **Stop reconcile, the timers and the capture boxes.** Reconcile would start every container this
   procedure stops, so it goes first, and stays off across a reboot. `filone-seal-token-renew.timer`
   keeps running: it needs no local OpenBao, and OpenBao unseals after the rebuild only while its
   seal token is valid.

   ```sh
   systemctl disable --now filone-reconcile.timer
   flock /run/fil-one/deploy.lock systemctl stop filone-reconcile.service
   systemctl stop filone-postgres-backup.timer filone-openbao-snapshot.timer filone-pool-health.timer
   ```

   Then, on each capture box, stop the runners and wait until none is left running, as the boxes'
   own runbook says. Accounts that were uploading fail and run again after step 18.

   To undo: `systemctl enable --now filone-reconcile.timer`, start the three timers, and start the
   runners as step 18 does.

4. **Stop the import service.** It reads every pack back from Ingot before it commits, so it stops
   after the boxes and before Ingot. A manifest sent again later counts as the same import.

   ```sh
   for s in import-lb import-service import-pgbouncer; do
     docker ps -q --filter label=com.docker.compose.project=filone-apps \
       --filter "label=com.docker.compose.service=$s" | xargs -r docker stop
   done
   ```

   To undo: `scripts/host/deploy-import.sh`.

5. **Let Ingot ship its sealed segments, then stop it.** Every catalog block is journaled in Postgres
   until its segment ships, and the segments are restored from the same moment as Postgres, so this
   wait is a margin rather than a requirement. Run the query until it prints 0, which takes seconds
   to minutes once uploads have stopped, then stop Ingot, which seals its open segments as it stops.
   Its container sets no stop timeout, so give it one; Docker's default is 10 seconds:

   ```sh
   docker exec filone-platform-postgres-1 psql -U admin -d ingot -Atc \
     "select count(*) from ingot.segments where retired_at is null and state = 'sealed' and shipped_at is null"
   docker stop -t 120 filone-ingot
   ```

   To undo: `scripts/host/deploy-apps.sh`.

6. **Stop Piri at a safe moment.** Read `proofset state` once more, as in step 1: `In Fault State`
   and `In Challenge Window` false and both `Next Challenge Epoch` lines most of a day ahead. The
   gate then only waits out a window that is already open:

   ```sh
   flock /run/fil-one/deploy.lock sh -c 'scripts/host/pdp-gate.sh piri-0 </dev/null && docker stop filone-piri-0'
   ```

7. **Stop the platform and Docker.** Postgres first, with time to shut down cleanly:

   ```sh
   docker stop -t 120 filone-platform-postgres-1
   docker logs --tail 3 filone-platform-postgres-1   # ends with "database system is shut down"
   docker ps -q | xargs -r docker stop
   systemctl stop docker.service docker.socket
   ```

   To undo steps 3 to 7: `systemctl start docker.service`, then `scripts/host/reconcile.sh`, which
   starts every container that is not running and deploys the import service, then the rest of
   step 3's undo.

8. **Save the state.** A raw send (`-w`) writes the blocks still encrypted, so Postgres, OpenBao's
   store and Piri's wallet key store never reach the OS disk in plaintext, and the stream is the
   size the state takes on disk. `-X` leaves the cache out. Ingot's token store, `tokens.cbor`,
   lives beside the cache in `ingot/blobs` and is copied on its own.

   ```sh
   zfs snapshot -r data/fil-one@split
   zfs send -w -R -X data/fil-one/ingot/blobs data/fil-one@split > /var/tmp/split/fil-one.zfs
   cp -a /mnt/data/fil-one/ingot/blobs/tokens.cbor /var/tmp/split/
   (cd /var/tmp/split && sha256sum fil-one.zfs tokens.cbor > SHA256SUMS)
   zfs list -Hp -t snapshot -o name,guid -r data/fil-one | grep -v '^data/fil-one/ingot/blobs@' |
     sed 's|^data/||' > /var/tmp/split/guids.before
   zpool get all data > /var/tmp/split/zpool-get.before
   zfs get -r all data/fil-one > /var/tmp/split/zfs-get.before
   ```

   Copy the stream and its sums off the host, for example to a workstation, and check the sums
   there. Until step 13 the stream is the only copy of Piri's wallet key store and reconcile's
   state. It is encrypted, so the copy can sit on any disk:

   ```sh
   ssh <host> 'sudo cat /var/tmp/split/fil-one.zfs' > fil-one.zfs   # on the workstation
   ssh <host> 'sudo cat /var/tmp/split/SHA256SUMS' | grep fil-one.zfs | sha256sum -c
   ```

9. **Rehearse step 13's restore** in a scratch pool in a file on the OS disk, created with the
   new pools' settings and key and received with step 13's commands. Snapshot GUIDs survive a send
   and receive, so matching ones mean each snapshot arrived as sent, and the encryption roots show
   that the received tree took the new pool's key. `cachefile=none` keeps a reboot from importing
   the scratch pool:

   ```sh
   COMMON='-o ashift=12 -o autotrim=on -O compression=lz4 -O atime=off -O xattr=sa -O acltype=posixacl
     -O encryption=aes-256-gcm -O keyformat=hex -O keylocation=file:///etc/zfs/keys/data.key'
   truncate -s 100G /var/tmp/split/trial.img
   zpool create $COMMON -o cachefile=none -O mountpoint=none splittrial /var/tmp/split/trial.img
   zfs recv -u -d -x reservation -x quota splittrial < /var/tmp/split/fil-one.zfs
   zfs load-key -L file:///etc/zfs/keys/data.key splittrial/fil-one
   zfs change-key -i splittrial/fil-one
   zfs list -Hp -t snapshot -o name,guid -r splittrial/fil-one | sed 's|^splittrial/||' |
     diff /var/tmp/split/guids.before -   # prints nothing
   zfs get -H -r -t filesystem -o value encryptionroot splittrial/fil-one | sort -u   # splittrial
   zfs get -H -r -t filesystem -o value keystatus splittrial/fil-one | sort -u        # available
   zpool destroy splittrial
   rm /var/tmp/split/trial.img
   ```

   Stop here if any command fails or prints anything else. To undo steps 8 and 9:
   `zfs destroy -r data/fil-one@split`, then step 7's undo.

   Once the rehearsal passes, merge the change that commits this layout. Reconcile is off, so
   nothing deploys it until step 16.

10. **Destroy the old pool and wipe the drives. This cannot be undone.** `zpool destroy` only marks
    the pool's labels destroyed, and `zpool import -D data` could still bring it back, so
    `labelclear` erases them. `blkdiscard` then deallocates every block, which returns the drives to
    their fresh write speed.

    ```sh
    D1=$(sed -n 1p /var/tmp/split/drives); D2=$(sed -n 2p /var/tmp/split/drives)
    zpool destroy data
    for d in "$D1" "$D2"; do
      zpool labelclear -f "$d-part1"
      wipefs -a "$d"
      sgdisk --zap-all "$d"
      blkdiscard -f "$d"
    done
    ```

    `zpool destroy` refuses while anything holds a file on the pool; `fuser -vm /mnt/data` names
    it.

11. **Update the checkout, and install the key unit and the Docker drop-in** that load and guard
    both pools, from the change merged in step 9:

    ```sh
    git -C /opt/fil-one/infra-nodes fetch origin
    git -C /opt/fil-one/infra-nodes reset --hard origin/main
    install -m 0644 nodes/prod/us-east-2/host/zfs-load-key-data.service /etc/systemd/system/
    install -m 0644 nodes/prod/us-east-2/host/10-zfs-mounted.conf /etc/systemd/system/docker.service.d/
    systemctl daemon-reload
    ```

    Bootstrap compares both installed files byte for byte with the checkout's.

12. **Partition both drives**: partition 1, 1 TiB, for the state pool, and partition 2, the rest,
    for the cache pool:

    ```sh
    D1=$(sed -n 1p /var/tmp/split/drives); D2=$(sed -n 2p /var/tmp/split/drives)
    for d in "$D1" "$D2"; do
      sgdisk -a 2048 \
        -n 1:2048:+1T -t 1:BF01 -c 1:filone-state \
        -n 2:0:0        -t 2:BF01 -c 2:filone-cache "$d"
    done
    partprobe "$D1" "$D2"; udevadm settle
    sgdisk -p "$D1"; sgdisk -p "$D2"   # 1: sectors 2048-268437503; 2: 268437504-1875366480
    ls -l "$D1-part1" "$D1-part2" "$D2-part1" "$D2-part2"
    ```

13. **Create the state pool and restore the state into it.** The receive leaves out the old quotas
    and reservations: Postgres's 1.54 TB reservation would not fit. A raw-received tree is its own
    encryption root, locked, and its key is the same file, because the old pool used it too;
    `change-key -i` then makes it inherit the new pool's key, which bootstrap requires.

    ```sh
    COMMON='-o ashift=12 -o autotrim=on -O compression=lz4 -O atime=off -O xattr=sa -O acltype=posixacl
      -O encryption=aes-256-gcm -O keyformat=hex -O keylocation=file:///etc/zfs/keys/data.key'
    zpool create $COMMON -O mountpoint=/mnt/data data mirror "$D1-part1" "$D2-part1"
    zfs recv -u -d -x reservation -x quota data < /var/tmp/split/fil-one.zfs
    zfs load-key -L file:///etc/zfs/keys/data.key data/fil-one
    zfs change-key -i data/fil-one
    zfs mount -a
    zfs list -Hp -t snapshot -o name,guid -r data/fil-one | sed 's|^data/||' |
      diff /var/tmp/split/guids.before -   # prints nothing
    zfs get -r -t filesystem -o name,property,value encryptionroot,keystatus,mounted data
    ```

    Every encryption root is `data`, every key `available`, and every dataset mounted. Then set the
    sizes the storage record gives, which bootstrap checks and never sets on a dataset that exists:

    ```sh
    size=$(zpool get -Hp -o value size data)
    zfs set reservation=$((size * 50 / 100 / 1048576 * 1048576)) data/fil-one/control/postgres
    zfs set reservation=10G data/fil-one/control/openbao
    zfs set quota=50G data/fil-one/control/state data/fil-one/piri data/fil-one/ingot/segments
    ```

    `control/caddy` and `control/alloy` were directories on `control` rather than datasets of their
    own. Move them aside, so that bootstrap creates the datasets in step 15 and their contents go
    back afterwards:

    ```sh
    for d in caddy alloy; do
      zfs list -H "data/fil-one/control/$d" >/dev/null 2>&1 ||
        mv "/mnt/data/fil-one/control/$d" "/mnt/data/fil-one/control/$d.restore"
    done
    ```

    If anything here fails, destroy the new pool with `zpool destroy data` and repeat this step; the
    stream on the OS disk is unchanged.

14. **Create the cache pool and its dataset**, and put Ingot's token store back:

    ```sh
    zpool create $COMMON -o failmode=continue -O mountpoint=none blobcache "$D1-part2" "$D2-part2"
    zfs create -o recordsize=1M -o mountpoint=/mnt/data/fil-one/ingot/blobs blobcache/blobs
    cp -a /var/tmp/split/tokens.cbor /mnt/data/fil-one/ingot/blobs/
    zpool get -Hp -o value size blobcache   # 13159779794944
    ```

    Then check that both keys load the way they will at boot. Exporting and importing the pools
    leaves them locked and unmounted, as after a reboot:

    ```sh
    zpool export blobcache
    zpool export data
    zpool import data
    zpool import blobcache
    systemctl restart zfs-load-key-data.service zfs-mount.service
    zfs get -r -t filesystem -o name,property,value keystatus,mounted data blobcache
    ```

    Every key is `available`, and every dataset but `blobcache` itself is mounted.

    `node.env`'s budget is 80% of that size. If the pool reports another size, commit 80% of it as
    `INGOT_LOCAL_BLOB_MAX_BYTES` before step 16.

15. **Start Docker and run bootstrap**, which checks both pools, the key unit and the drop-in, and
    creates `control/caddy` and `control/alloy`. Then put their contents back:

    ```sh
    systemctl start docker.service
    JUMP_HOST_ADDRESS=<jump host address> scripts/host/bootstrap-prod-us-east-2.sh a
    for d in caddy alloy; do
      [ ! -d "/mnt/data/fil-one/control/$d.restore" ] || {
        cp -a "/mnt/data/fil-one/control/$d.restore/." "/mnt/data/fil-one/control/$d/" &&
          rm -rf "/mnt/data/fil-one/control/$d.restore"
      }
    done
    ```

    Docker starts only once the guard finds both pools mounted, so a start that fails here points at
    the pools: `systemctl status docker.service` shows the guard's exit. Bootstrap prints
    `INGOT_LOCAL_BLOB_MAX_BYTES`, which must equal `node.env`'s.

16. **Start the services.** A reconcile pass deploys the platform, the apps and the import service,
    and starts every container that is not running:

    ```sh
    scripts/host/reconcile.sh
    ```

    `deploy-apps.sh` refuses to start a Piri whose database or data directory looks new, so a Piri
    that comes up has its proof set back.

17. **Check the node, then start the timers.**

    ```sh
    docker ps --format '{{.Names}} {{.Status}}'          # every container up, healthy where it has a check
    docker exec filone-piri-0 piri client pdp proofset state --config /data/piri/piri-config.toml
    docker exec filone-platform-postgres-1 psql -U admin -d ingot -Atc \
      "select count(*) from ingot.segments where retired_at is null and state = 'sealed' and shipped_at is null"
    zpool status data blobcache
    zfs list -o name,used,avail,quota,reservation,recordsize,mounted -r data blobcache
    ```

    Piri names the same proof set and `Next Challenge Epoch` as in step 1, the sealed segments ship
    down to 0, and both pools are `ONLINE` with no errors. From a workstation,
    `scripts/ci/smoke-test.sh prod/us-east-2` passes. Then:

    ```sh
    systemctl enable --now filone-reconcile.timer
    systemctl start filone-postgres-backup.timer filone-openbao-snapshot.timer filone-pool-health.timer
    scripts/host/report-pool-health.sh
    scripts/host/backup-postgres.sh
    zfs destroy -r data/fil-one@split
    ```

    End the alert silence.

18. **Start the capture boxes' runners again**, the way their own runbook starts them.

19. **Afterwards.** Reboot once at a quiet moment, outside Piri's challenge window and with the
    reconcile timer enabled, to confirm that both keys load, both pools mount and Docker starts;
    [The node rebooted](#the-node-rebooted) says what to expect. Compare the next day's ingest with
    the rates in the storage record. Keep `/var/tmp/split` for a week, then `rm -rf /var/tmp/split`.

To return to one mirror of whole drives after step 10:

1. Revert the merged change, update the checkout, and install the single-pool key unit and Docker
   drop-in the reverted storage record gives.
2. Destroy both new pools and wipe the drives: `zpool destroy blobcache` and `zpool destroy data`,
   then step 10's loop with a `zpool labelclear -f "$d-part2"` beside the one for `-part1`.
3. Create one mirror of the whole drives
   (`zpool create $COMMON -O mountpoint=/mnt/data data mirror "$D1" "$D2"`) and receive the stream
   as in step 13, with its `load-key` and `change-key -i`.
4. Set the sizes the reverted bootstrap expects: Postgres's reservation 20% of the pool, rounded
   down to a MiB as in step 13, OpenBao's reservation 10G, and the 50G quotas on `control/state`
   and `piri`, and `ingot/segments`'s quota 5% of the pool. Move `control/caddy` and
   `control/alloy` aside as in step 13.
5. Start Docker and run the reverted bootstrap, which creates `ingot/blobs` with its old quota.
   Put back `tokens.cbor` in `/mnt/data/fil-one/ingot/blobs/` and the contents of `caddy` and
   `alloy` as in step 15, then continue from step 16.

## When something is wrong

**`provision-platform.sh` cannot exchange the wrapping token.** A wrapping token can be spent once,
so a token central refuses inside its 24-hour window is one somebody else has already spent. Treat
it as a compromise: ask central to re-mint with `MINT_ARGS=--reissue-unseal-token`, which revokes
the token that was taken, and work out who could read the channel it was delivered on.

**`provision-backups.sh` cannot exchange the wrapping token.** The same as for the unseal token:
somebody else spent it. Ask central to re-mint with `MINT_ARGS=--reissue-backup-key`, which deletes
the key that was taken, store the new one with `provision-backups.sh --replace`, and work out who
could read the channel.

**The OpenBao snapshot is stale.** The last upload to the backup bucket is more than a day old.
An age of centuries means the node reports no snapshot stamp at all: it has never uploaded one, so
run `provision-host-token.sh` if it predates snapshots and then `provision-backups.sh`, or the code
that writes the stamp is broken. Otherwise the snapshot unit's journal has the failed run's reason:
`{service_name="appliance-staging-eu-central-3-host", unit="filone-openbao-snapshot.service"}` in
Loki, or `journalctl -u filone-openbao-snapshot.service` on the host. A refused snapshot
means the host token still holds `filone-deploy`: run `provision-host-token.sh`. An
`InvalidAccessKeyId` means central deleted the backup key: store the new one with
`provision-backups.sh --replace`. Any other S3 error, or none at all, is easier to read from
`check-backup-target.sh`, which tests the key and the bucket on their own. A timer that stopped
firing shows in `systemctl list-timers filone-openbao-snapshot.timer`.

**The Postgres base backup is stale.** The node's last base backup to reach the bucket is more than
26 hours old. The unit's journal has the reason:
`{service_name="appliance-<stage>-<region>-host", unit="filone-postgres-backup.service"}` in Loki,
with `appliance-staging-eu-central-3-host` on staging, or
`journalctl -u filone-postgres-backup.service` on the host. An age of centuries means none has
finished since archiving was turned on. Every reconcile pass starts one until the running cluster's
archive has its first, so the journal shows each attempt:

- `WAL-G ... is not installed` means run `install-tools.sh`.
- A 403 on `HeadObject` for a `_backup_stop_sentinel.json` means central's writer policy does not
  grant the sentinel check yet. Central adds it in
  [fil-forge/infra-central#590](https://github.com/fil-forge/infra-central/pull/590), and
  [the decision record](decisions/2026-12-postgres-wal-archive.md#before-prod-turns-it-on) says why.
  If the 403 goes on after that PR has merged, run central's
  `scripts/check-appliance-backup-access.sh <stage> <region>` with administrator credentials for the
  stage's account. If its `get ..._backup_stop_sentinel.json` fails too, the grant has not applied
  yet. If that passes and `get missing ..._backup_stop_sentinel.json returns 404` fails, S3 answers
  a missing key with a 403 despite the writer's prefix-limited `s3:ListBucket`, and central has to
  choose between the options that PR gives.
- `cannot reserve backup name ... no backup data uploaded` means the put that reserves the backup's
  name failed. WAL-G sends it with `If-None-Match: *`, before the sentinel check, so this can show
  before the grant applies. If it ends in `object already exists`, the name was already reserved;
  take one by hand with `scripts/host/backup-postgres.sh`, which reserves a new one. Otherwise, the
  `put ... if absent` in
  [fil-forge/infra-central#590](https://github.com/fil-forge/infra-central/pull/590)'s version of
  central's access check shows whether S3 takes such puts on central's bucket at all.
- `discard-wal is set` means the off switch is set; see the next two entries.
- With no attempts at all, check that the timer is enabled
  (`systemctl list-timers filone-postgres-backup.timer`). Each pass enables it while `versions.env`
  turns archiving on.

A key or bucket error reads more plainly from `check-backup-target.sh`. The archive can't be
restored from until a base backup lands, so take one by hand once the cause is fixed.

**The Postgres WAL archive is failing.** A WAL segment has waited more than 15 minutes in `pg_wal`
because WAL-G has not uploaded it. Postgres keeps every one and retries, so nothing is lost yet, but
`pg_wal` grows on the control volume, the host's root filesystem on staging, until archiving works
again, and a restore from the archive would stop at the last segment that made it.
`docker logs filone-platform-postgres-1` has the error from WAL-G or `filone-wal-push` for each
attempt:

- `no WAL-G config for cluster` means no pass has rendered this cluster's config since a boot,
  and the reconcile journal says why: check that OpenBao is unsealed and that
  `filone/backup-target` holds the key.
- `no WAL-G version at /etc/wal-g/wal-g-version` means no pass has written the version since a
  boot, or the pinned WAL-G has never been installed, which the reconcile journal warns about.
  `WAL-G <version> is not installed` means the same. Run `install-tools.sh`.
- `failed to init decrypt reader` on a `.history` file means the archive is encrypted and WAL-G
  cannot check the history file already in the bucket; see
  [Encryption](decisions/2026-12-postgres-wal-archive.md#encryption-is-blocked-on-the-history-overwrite-check).
- A 403 on a `.history` file means WAL-G could not check whether the file is already in the
  bucket. Run central's `scripts/check-appliance-backup-access.sh <stage> <region>` with
  administrator credentials for the stage's account. If its `get .../<stamp>.history` passes and
  `get missing .../missing.history returns 404` fails, S3 answers a missing key with a 403, which
  central has to fix before archiving can go on past a promotion. If the `get` fails too, the
  writer's read of history files is broken; [the backup target
  decision](https://github.com/fil-forge/infra-central/blob/main/docs/decisions/2026-11-appliance-backup-target.md)
  says what it should allow.
- A key or bucket error reads more plainly from `check-backup-target.sh`.

How long that filesystem lasts at the current WAL rate is in
[observability.md](observability.md#postgress-wal-rate). If it would fill before the cause is fixed,
set the off switch, under **The Postgres WAL archive and base backups** in
[Day-to-day operations](#day-to-day-operations), which gives up the archive from then on to keep
Postgres writing.

**The Postgres WAL archive is switched off.** Somebody set the off switch,
`/run/fil-one/walg/discard-wal`, more than 15 minutes ago. Postgres reports every segment archived
and nothing reaches the bucket, so the archive has a gap that grows until the switch is cleared.
Find out why it was set, fix that, then clear it and take a base backup, as the off switch under
**The Postgres WAL archive and base backups** in [Day-to-day operations](#day-to-day-operations)
describes.

**A ZFS pool is not online.** On a mirror, `DEGRADED` means one drive has failed or gone missing
and every dataset is running on the other. `zpool status -x` on the host names the pool, the drive
and its state. Have the provider replace the drive, then run
`zpool replace <pool> <old device> <new device>` and follow the resilver with
`zpool status <pool>`; the alert clears when the pool is `ONLINE` again. A pool holding the node's
state that is `FAULTED`, `SUSPENDED` or `UNAVAIL` has stopped serving I/O, the state is out of
reach, and the node's telemetry usually stops too, so "Appliance has stopped reporting" fires with
it.

On prod/us-east-2 two pools share the two drives: `data`, the mirror of the first partitions, and
`blobcache`, the stripe of the second ([the storage
record](decisions/2026-11-prod-us-east-2.md#the-pools)). One failed drive shows as `data`
`DEGRADED` together with `blobcache` `UNAVAIL` or `SUSPENDED`, and Ingot's uploads and cached
reads fail; follow
**A drive of prod/us-east-2 has failed** below rather than `zpool replace` alone.

**A drive of prod/us-east-2 has failed.** The state pool runs on the other drive, Postgres,
OpenBao and Piri keep running, and Piri keeps proving. The cache pool has failed with the drive and
Ingot cannot read or write its cache. Nothing in the cache is lost: every file there is a copy of a
blob Piri holds. A reboot leaves Docker refusing to start, Piri included, until the cache pool
exists again, so rebuild the cache pool on the surviving drive first, and replace the drive
afterwards. [The storage record](decisions/2026-11-prod-us-east-2.md#when-a-drive-fails) says why.
As root, from `/opt/fil-one/infra-nodes`:

1. Stop the capture boxes' runners, as in step 3 of [Rebuilding prod/us-east-2's
   storage](#rebuilding-produs-east-2s-storage), so nothing uploads until Ingot's budget fits the
   smaller pool. Stop reconcile, so it starts nothing while you work, and note the surviving
   drive's `/dev/disk/by-id` name, the one whose partition `zpool status -P data` shows `ONLINE`:

   ```sh
   systemctl disable --now filone-reconcile.timer
   flock /run/fil-one/deploy.lock systemctl stop filone-reconcile.service
   zpool status -P data blobcache
   S=/dev/disk/by-id/nvme-<surviving drive>
   ```

2. Stop Ingot with `docker stop filone-ingot`. If it does not return within a minute, its
   processes are blocked on the suspended pool; reboot with `systemctl reboot`. Reconcile stays
   off across it. The shutdown can hang unmounting the suspended pool, and the host has no
   console: if the host is still up after five minutes, run `systemctl reboot --force --force`
   from the second SSH session, which reboots without unmounting anything. The state pool's last
   few seconds of writes are lost that way, as in a power cut. After the reboot `blobcache` is not
   imported and Docker does not start.
3. Build the cache pool again on the surviving drive's second partition. `labelclear` removes the
   failed pool's label, which would otherwise make `zpool create` refuse the partition:

   ```sh
   zpool destroy -f blobcache 2>/dev/null || true   # only if it is still imported
   zpool labelclear -f "$S-part2"
   zpool create -o ashift=12 -o autotrim=on -o failmode=continue \
     -O compression=lz4 -O atime=off -O xattr=sa -O acltype=posixacl \
     -O encryption=aes-256-gcm -O keyformat=hex -O keylocation=file:///etc/zfs/keys/data.key \
     -O mountpoint=none blobcache "$S-part2"
   zfs create -o recordsize=1M -o mountpoint=/mnt/data/fil-one/ingot/blobs blobcache/blobs
   zpool get -Hp -o value size blobcache
   ```

4. Fit Ingot to the smaller pool. Either merge a change that sets `INGOT_LOCAL_BLOB_MAX_BYTES` in
   `nodes/prod/us-east-2/node.env` to 80% of the size the last command printed, or one that sets
   `cache_writes: false` in `nodes/prod/us-east-2/apps/config/ingot/config.yaml.tpl`, which keeps
   only bodies in flight on disk and sends every read to Piri. Ingot's token store,
   `tokens.cbor`, went with the cache; on 2026-12-18 it was 9 bytes, an empty store.
5. Start Docker and deploy, then start reconcile and, once Ingot is healthy, the capture boxes'
   runners:

   ```sh
   systemctl reset-failed docker.service docker.socket
   systemctl start docker.service
   scripts/host/reconcile.sh
   systemctl enable --now filone-reconcile.timer
   ```

   Bootstrap refuses a cache pool of one partition, so do not run it until the drive is replaced.
6. Once the provider has replaced the drive, copy the surviving drive's partition table to the new
   one, replace the state pool's failed member, and add the new second partition to the cache
   pool. `zpool status data` shows the failed member's name, or a number in its place.

   The drives use 4096-byte sectors, and a partition table counts sectors, so a new drive
   formatted with 512-byte sectors would get partitions an eighth of the size. Check it first,
   and if `nvme id-ns -H` does not mark the 4096-byte format `(in use)`, format the new drive to
   it, which erases it:

   ```sh
   N=/dev/disk/by-id/nvme-<new drive>
   nvme id-ns -H "$N" | grep 'LBA Format'   # the "Data Size: 4096 bytes" line is "(in use)"
   nvme format "$N" --lbaf=<number of the 4096-byte format>   # only if it is not
   sgdisk -R "$N" "$S"   # writes $S's table onto $N
   sgdisk -G "$N"        # new GUIDs for the copy
   udevadm settle
   zpool replace data <failed member> "$N-part1"
   zpool status data     # wait until the resilver has finished
   zpool add -o ashift=12 blobcache "$N-part2"
   ```

7. Revert the change from step 4, let reconcile deploy it, and run bootstrap, which now passes its
   pool checks:

   ```sh
   JUMP_HOST_ADDRESS=<jump host address> scripts/host/bootstrap-prod-us-east-2.sh a
   ```

**A ZFS pool has data errors.** A scrub or resilver found blocks that no copy could repair, or the
pool lists files with permanent errors. `zpool status -v` lists those files, and the dataset each
is in says which service owns it (the datasets are in [the IST-1
section](#the-produs-east-2-appliance-on-ist-1)). Restore or rebuild them from that service's own
recovery path, then `zpool clear <pool>` and `zpool scrub <pool>` to confirm. On prod/us-east-2's
`blobcache`, a damaged file is a cache copy of a blob Piri holds: delete it, and Ingot reads that
blob from Piri. The stripe keeps one copy of each block, so it cannot repair what a scrub finds.
Checksum errors on one drive of a mirror with no data errors were repaired from the other copy; a
count that keeps growing between scrubs is a drive to have replaced.

**The ZFS pool's health is not reporting.** One of the two sources has stopped. A stale report, or
none, means `filone-pool-health.timer` has not written in thirty minutes or was never enabled, so
scrub results and error counts are not reaching Grafana; the pool's state still is.
`systemctl list-timers filone-pool-health.timer` shows whether the timer runs, and
`journalctl -u filone-pool-health.service` why a run failed. A run that times out after a minute is
a `zpool status` that hung, which happens when the pool's I/O is suspended. A report with no pool
state means Alloy's zfs collector is failing, and a degraded pool would raise no alert until it is
fixed: `docker logs filone-platform-alloy-1` says why, and `zpool status -x` on the host shows the pools'
state in the meantime.

**OpenBao is sealed.** `docker logs filone-openbao` names which half failed: the token was refused
(revoked, expired, or the request came from an address the token is not bound to) or the transit key
does not exist. A node whose address changed has a token bound to the old one and needs a new
token. [Recover from an expired appliance unseal token](runbook/recover-expired-unseal-token.md)
replaces it. A store restored from a snapshot that stays sealed is missing one of the things
[a restore needs](runbook/restore-openbao-from-snapshot.md#what-a-restore-needs).

**`deploy-apps.sh` says OpenBao has no hilt-to-ingot delegation.** Onboarding has not finished. Run
`onboarding-request.sh` and install what central returns with `store-hilt-proof.sh`.

**`deploy-apps.sh` or a reconcile pass says OpenBao has no token for the region wrap key.** The node
predates the region key, or its token was revoked. Run `provision-regionkey.sh`. Until it runs,
every reconcile pass stops at the renewal and every deploy stops at the token read, including
deploys of unrelated changes.

**Ingot starts and answers `/health`, and every object write fails.** Ingot checks neither the
socket path nor the token at startup, so a wrong one reaches the S3 layer as an unclassified error
on the first PutObject or GetObject. Three causes, in the order worth checking:

- The token has lapsed. `bao token lookup` under it says so; `provision-regionkey.sh` replaces it.
- OpenBao is sealed and answers 503 on the socket. No renewal covers this, because a reseal is the
  kill lever central pulls; the node is out of service until it unseals.
- The socket is not there. `docker exec filone-openbao ls -l /openbao/logs/api.sock` shows it, and
  `docker exec filone-ingot ls -l /run/openbao/api.sock` shows the same file from Ingot's side. A
  platform deploy that predates the unix listener leaves the first missing.

**A write fails for one tenant and works for others.** That tenant's `did:plc` document carries no
`#wrap` verification method, so there is no key to encrypt to. The region wrap is unaffected and the
rest of the region keeps working. `curl https://plc.staging.fil-forge.com/<did>` shows the
document Ingot resolved.

**`deploy-apps.sh` says PAYER_ADDRESS is still the placeholder.** Ask whoever runs infra-central for
the stage's payer address, the one its signing service signs for, and commit it to the node's
`node.env`.

**A Piri crash-loops with a 403 from the registrar.** Its DID is not on the delegator's allow list.

**A Piri crash-loops on `wallet balance is too low`.** Its owner wallet holds less than the 5 tFIL
provider registration sends to the registry. Fund it with at least 6, as [step
6](#6-onboarding-then-the-apps) describes, then re-run `provision-apps.sh`. Exactly 5 is not enough,
because the 5 is the transaction's value and the gas comes out of the same wallet.

**A Piri crash-loops on the chain endpoint.** A 403 with JSON-RPC error -32156 ("Access denied")
from Chain.Love means the chain.love token in OpenBao is wrong, expired, disabled, or not allowed
from this host's IP. Fix it in the Chain.Love dashboard, or store a new one as in "Replace a
node's chain.love token" under [Day-to-day operations](#day-to-day-operations), then re-run
`deploy-apps.sh`. Piri sends the token itself, from `PIRI_PDP_LOTUS_AUTH_TOKEN`, so check that the
variable actually reached the container: `docker inspect filone-piri-0` shows its environment.

A Piri that stays up after the provider starts rejecting its token keeps the old token until it is
recreated. The proving gate asks that Piri whether a restart is safe, the Piri cannot reach the
chain to answer, and the deploy waits out the gate's timeout before it aborts. Such a Piri cannot
submit a proof either, so stopping it first costs nothing: rotate the token, run
`docker stop filone-piri-<n>` for each Piri the gate reports as "cannot determine", then re-run
`deploy-apps.sh`.

### Piri's proving alerts

Piri's proving rules in infra-central's `terraform/envs/grafana/alerts.tf` link here. Each entry
below starts with how soon to act, then gives the steps in order. The severity definitions are in
infra-central's `docs/observability.md`.

#### Before you start

Staging runs six Piris, `piri-0` to `piri-5`, and prod/us-east-2 runs `piri-0`. Most alerts say
which one:

- The chain-head, proving-failing, proving-period, deletion-drain, Prove-task and AddRoots alerts,
  and the [CommP-claims](#piri-commp-claims-have-stalled) and
  [proof-cache](#piri-proof-cache-builds-have-stalled) alerts, carry the Piri's `instance` label,
  for example `staging/eu-central-3/piri-1`. Its last digit is the Piri's number. The
  proving-failing, proving-period and deletion-drain alerts also name the `proof_set`.

- The unrecoverable alert carries the Piri's `instance` too, but not the proof set. Step 1 of
  [Piri proof set is unrecoverable](#piri-proof-set-is-unrecoverable) finds it in the logs.

1. On the host, run `bash` first if the login shell is Fish (it is on staging), so the commands
   paste as written. Set the Piri's number, for example `n=1` for `staging/eu-central-3/piri-1`.
   Its container is `filone-piri-$n`, its database `piri_$n`. The commands below fail if `n` is
   unset, rather than reach the wrong Piri.
2. Open a shell in it, in its data directory:

   ```sh
   docker exec -it -w /data/piri "filone-piri-${n:?}" sh
   ```

   The `piri` commands below run there, because they read `piri-config.toml` from the current
   directory. Anywhere else they need `--config /data/piri/piri-config.toml`, or they stop on a
   config error before reaching the node. Keep a second terminal on the host, in `bash` as in step
   1 and with the same `n` set, for the steps that say "on the host". If `docker exec` says the
   container is not running or is restarting, restart it as in step 4's **Anything else** bullet,
   then come back to this step.
3. The commands each entry uses:

   | To see | Run |
   |---|---|
   | Whether the node answers, and whether it's safe to restart | `piri status` |
   | The proof set's state and the chain's current epoch | `piri client pdp proofset state` |
   | Every proof set this Piri has | `piri client pdp proofset list` |

   `piri client pdp proofset state` shows the proof set named in the config; add `--proof-set <id>`
   for another one. `piri status` makes the same call, so it fails with the same errors.
4. If `piri client pdp proofset state` fails (or `piri status`, which makes the same call):
   - **`failed to get chain head`:** the chain endpoint. Run only the key check in step 2 of
     [Piri's chain head is stale](#piris-chain-head-is-stale) and fix what it finds, ignoring that
     entry's "go to" steps. Then restart Piri on the host, and come back to the entry you started
     from.
   - **`no proof set found`:** the database has no proof set with that ID. Check the ID against
     `piri client pdp proofset list`. If the one in `piri-config.toml` (`proof_set`) isn't listed,
     its data set has been deleted: record that on the incident, as for [Piri proof set is
     unrecoverable](#piri-proof-set-is-unrecoverable). Otherwise, use a listed ID and come back to
     the entry you started from.
   - **Anything else:** restart Piri on the host, `docker restart "filone-piri-${n:?}"`. It can show
     `health: starting` in `docker ps` for about eight minutes, or longer if its probes time out,
     before Docker marks it `unhealthy`.
     - **It becomes healthy and the error is gone:** come back to where you started from.
     - **The restart fails, or it ends `unhealthy` or keeps restarting:** on the host, check the
       files it mounts from the tmpfs:

       ```sh
       for f in "piri-${n:?}.pem" "piri-${n:?}-owner-wallet.hex" piri-base-config.toml; do
         test -f "/run/fil-one/secrets/$f" || echo "missing or a directory: $f"
       done
       ```

       If it prints `missing or a directory`, the node has rebooted: follow [The node
       rebooted](#the-node-rebooted). If it prints an error about `n` (`parameter null or not
       set`), set `n` as in step 1 and start this bullet again. If it prints nothing, record the
       error `docker restart` printed and `docker logs "filone-piri-${n:?}"` on the incident.
     - **It becomes healthy but the error comes back:** record the error in full on the incident.
5. The task logs are read on the host, not in the container. Prove tasks:

   ```sh
   docker logs "filone-piri-${n:?}" 2>&1 | grep -e PDPv0_Prove -e 'No such container'
   ```

   For scheduling, use `PDPv0_ProvPeriod` in place of `PDPv0_Prove`. Keep `${n:?}` and the second
   pattern: without them, an unset or wrong `n` prints nothing, which looks like a task that never
   ran.

Staging may still hold a database named `piri`, from when it ran one Piri. Nothing reads it.

#### Free stranded batches

Several entries end here. When Piri cannot add pieces on chain, each batch gets about 3.5 hours of
retries if the chain endpoint is unreachable, or 6.9 if it answers but is stale. After that Piri
gives up on the batch for good ([FIL-1508](https://linear.app/filecoin-foundation/issue/FIL-1508)).
Run this only after the cause is fixed, on the host:

1. Count the stranded batches:

   ```sh
   docker exec filone-platform-postgres-1 psql -U admin -d "piri_${n:?}" -c "
     SELECT count(DISTINCT s.add_task_id) AS batches, count(*) AS roots
     FROM curio.pdp_root_submissions s
     WHERE s.add_task_id IS NOT NULL
       AND NOT EXISTS (SELECT 1 FROM curio.harmony_task h WHERE h.id = s.add_task_id)"
   ```

2. If `batches` is 0, stop: nothing is stranded.
3. Otherwise free them. The next AddRoots run picks them up:

   ```sh
   docker exec filone-platform-postgres-1 psql -U admin -d "piri_${n:?}" -c "
     UPDATE curio.pdp_root_submissions s SET add_task_id = NULL
     WHERE s.add_task_id IS NOT NULL
       AND NOT EXISTS (SELECT 1 FROM curio.harmony_task h WHERE h.id = s.add_task_id)"
   ```

4. Run step 1 again. It should now show 0.

#### Piri's chain head is stale

**Act within about three hours.** Uploads and reads keep working, but Piri cannot add pieces on
chain, and after a few hours it gives up on them (see [Free stranded
batches](#free-stranded-batches)).

Staging and prod/us-east-2 read the chain from Chain.Love (`LOTUS_RPC_URL` in `node.env`) and run
no Lotus of their own.

1. In the Piri's shell, run `piri client pdp proofset state`.
   - **It fails with `failed to get chain head`:** Piri cannot reach Chain.Love. Go to step 2.
   - **It fails with any other error:** read it as in [Before you start](#before-you-start),
     step 4.
   - **It prints a Current Epoch:** that is Chain.Love's head right now. Go to step 3.
2. On the host, check the Chain.Love token with the key check under [The eu-central-3 staging
   appliance on Servers.com](#the-eu-central-3-staging-appliance-on-serverscom); it works on
   prod/us-east-2 too.
   - **403:** fix it as in "A Piri crash-loops on the chain endpoint" above, then go to step 5.
   - **101 Switching Protocols:** the token is fine. Go to step 4.
   - **No `HTTP/1.1` line at all, only curl's timeout, or another status:** the host can't reach
     Chain.Love. Check the host's network and Chain.Love's status page, then come back to step 1
     once it answers.

   A working key prints the `101` line and then a timeout, because the WebSocket stays open; that
   timeout is expected.
3. Compare Current Epoch with Calibration's current height on a block explorer. A Current Epoch of
   0 doesn't mean Chain.Love is behind: it means this proof set is not initialised, or Curio has
   given up on it, so the command shows no head. Run it again with `--proof-set <id>` for an
   initialised proof set from `piri client pdp proofset list`. If this Piri has none, go to step 4.
   - **Behind:** Chain.Love is lagging. Nothing to fix on the node; wait for it to catch up, then go
     to step 5.
   - **Current:** go to step 4.
4. Chain.Love is fine, so Piri's own subscription is stuck. Piri resubscribes after five minutes
   without a tipset, so if the alert has fired, restart it, on the host: `docker restart
   "filone-piri-${n:?}"`. The proving-window gate doesn't apply, since Piri isn't proving without
   a head.
5. Wait for the alert to clear, then [free stranded batches](#free-stranded-batches).

#### Piri is reporting but has no chain head

**Act within about three hours**, as for a stale head. Piri has not seen a single tipset since it
started, usually because the chain endpoint was unreachable then.

1. In the Piri's shell, run `piri client pdp proofset state`.
   - **It fails with `failed to get chain head`:** run only the key check in step 2 of [Piri's
     chain head is stale](#piris-chain-head-is-stale), and fix what it finds, ignoring that
     entry's "go to" steps. Then come back to step 2 here.
   - **It fails with any other error:** read it as in [Before you start](#before-you-start),
     step 4.
   - **It prints a Current Epoch:** the endpoint answers now. Go to step 2.
2. Restart Piri, on the host: `docker restart "filone-piri-${n:?}"`.
3. Wait for the alert to clear, then [free stranded batches](#free-stranded-batches).

#### Piri proving is failing

**Act now.** The alert fires in one of two cases:

- **No proof landed.** PDPVerifier has accepted no proof for this proof set for longer than a
  proving period plus its challenge window. The contract has recorded a fault, and each further
  period records another.
- **Piri cannot read the last proof.** Piri cannot read the proof set's last proven epoch from
  PDPVerifier, so a fault is possible but not confirmed. Piri logs `reading proof set's last proven
  epoch` with the error on the same line. The usual cause is the chain endpoint.

1. Check whether "Piri's chain head is stale" or "Piri is reporting but has no chain head" is also
   firing for this Piri. If either is, follow that entry first: without a chain, Piri can neither
   send a proof nor read the epoch.
2. On the host, read the `PDPv0_Prove` logs, then `PDPv0_ProvPeriod`. Look for a contract revert,
   `no subpiece found`, a send that failed for gas, or no run at all.
3. In the Piri's shell, run `piri client pdp proofset state` for the proof set the alert names. If
   it fails, read the error as in [Before you start](#before-you-start), step 4.
4. Act on what the logs showed:
   - **The data set's payment has ended or been terminated, or the data set is no longer live:**
     Curio stops proving it for good, and the next alert is [Piri proof set is
     unrecoverable](#piri-proof-set-is-unrecoverable). Follow that.
   - **`Proving period scheduling blocked by pending piece deletions; draining first` in the
     `PDPv0_ProvPeriod` logs, or "Piri's deletion drain is stuck" firing for this proof set:**
     follow [Piri's deletion drain is stuck](#piris-deletion-drain-is-stuck). PDPVerifier won't
     schedule the next proving period while piece removals are queued.
   - **Any other contract revert:** Curio retries, but the node can't fix a revert. Post the revert
     reason, the proof set's ID and its state in `#filone-eng` on Slack, now, and record them on
     the incident. The data set's payments come from the Filecoin Pay deposit of
     `PAYER_ADDRESS`, which central manages.
   - **A send that failed for gas, or no Prove run at all:** follow [Piri's Prove task has not run
     in 1.5 proving periods](#piris-prove-task-has-not-run-in-15-proving-periods). The owner
     wallet pays the gas, and that entry checks it.
   - **`no subpiece found`:** Piri is proving pieces it has no record of. Post the log lines and the
     proof set's ID in `#filone-eng`, and record them on the incident.

The alert clears on its own once a proof lands.

#### Piri's proving period has not advanced

**Act within a day.** A challenge window closed and Piri didn't schedule the next one. Each day
costs that day's proving period, and nothing more: once scheduling runs again, Curio carries on.

1. Check whether "Piri's chain head is stale" or "Piri is reporting but has no chain head" is also
   firing. If either is, follow that entry first; a head that isn't moving is the usual cause. If
   "Piri's deletion drain is stuck" is firing for this proof set, follow [that
   entry](#piris-deletion-drain-is-stuck) instead: PDPVerifier won't schedule the next proving
   period while piece removals are queued.
2. In the Piri's shell, run `piri status`. If it fails, read the error as in [Before you
   start](#before-you-start), step 4. If it answers, go on: the task engine can still be stalled
   behind a node that answers, which the logs show.
3. Check the owner wallet. An empty one stops scheduling and AddRoots. Each Piri has
   its own; print its address on the host:

   ```sh
   BAO_TOKEN="$(cat /etc/fil-one/bao-token)" docker exec -e BAO_ADDR=http://127.0.0.1:8200 \
     -e BAO_TOKEN filone-openbao bao kv get -mount=filone -field=owner_wallet_address "piri-${n:?}"
   ```

   Look the address up on a Calibration block explorer. If it holds little or no tFIL, fund it as
   [step 6](#6-onboarding-then-the-apps) describes.
4. On the host, read the `PDPv0_ProvPeriod` logs for whether scheduling ran, and why not. If they
   say `Proving period scheduling blocked by pending piece deletions; draining first`, follow
   [Piri's deletion drain is stuck](#piris-deletion-drain-is-stuck): its steps apply before its
   own alert fires, which is a proving period later than this one.
5. Once scheduling runs again, if the logs showed AddRoots failing too, [free stranded
   batches](#free-stranded-batches).

#### Piri's deletion drain is stuck

**Act within a day.** Piece removals have been queued on a proof set for longer than its proving
period. PDPVerifier won't schedule the next proving period while removals are queued, so Curio
drains them first, with a `processPieceDeletions` transaction from the Piri's owner wallet. Until
the drain finishes, the proof set's proving periods stop advancing, and each day costs that day's
period. Once it finishes, Curio carries on. By the time this alert fires, "Piri proving is failing"
usually is too; if it is, act now.

1. Check whether "Piri's chain head is stale" or "Piri is reporting but has no chain head" is also
   firing. If either is, follow that entry first: Curio sends the drain when the challenge window
   closes, which it learns from the chain head.
2. Check the owner wallet as in step 3 of [Piri's proving period has not
   advanced](#piris-proving-period-has-not-advanced). It pays for every drain transaction.
3. On the host, read the Piri's logs for the drain. A `PDPv0_ProcDel` run that failed logs
   `Removal queue draining failed` with the data set's ID and the error. A drain transaction that
   was sent but failed on chain logs `PDP removal drain transaction failed` with its `txHash`. A
   successful one logs `submitted PDP processPieceDeletions`, then `PDP removal drain confirmed`.
4. Act on what the logs showed:
   - **`processPieceDeletions gas estimate failed at batch size 1`, `PDP removal drain transaction
     failed`, or any other contract revert:** the node can't fix it. Post the error, the
     transaction hash if there is one, and the proof set's ID in `#filone-eng` on Slack, and
     record them on the incident.
   - **`submitted PDP processPieceDeletions` with no `confirmed` or `failed` line for its `txHash`
     an hour later:** the transaction is stuck. Escalate it as above, with the `txHash`.
   - **Any other error, such as the wallet running out of funds:** check the wallet as step 2 says,
     and fund it if it's low. Curio retries the drain on its own.
   - **No `PDPv0_ProcDel` run at all:** run `piri status` as in step 2 of [Piri's proving period
     has not advanced](#piris-proving-period-has-not-advanced). The task engine may be stalled.

The alert clears once the drain finishes and Piri stops reporting the removals as queued.

#### Piri's Prove task has not run in 1.5 proving periods

**Act within a day.** No proof has gone out for one and a half proving periods: one period's
payment is already lost, and each further day loses another. Proving resumes once the cause is
fixed. Causes that can lose more page on their own, as "Piri proving is failing" and "Piri's chain
head is stale"; follow those first if they're firing.

1. Run steps 2 and 3 of [Piri's proving period has not
   advanced](#piris-proving-period-has-not-advanced):
   `piri status`, then the owner wallet.
2. In the Piri's shell, run `piri client pdp proofset state` for each proof set.
3. On the host, read the `PDPv0_Prove` logs for why no run finished.
4. Once it's fixed, if the logs showed AddRoots failing too, [free stranded
   batches](#free-stranded-batches).

#### Piri proof set is unrecoverable

**Act within a day.** Curio has given up on a proof set and won't prove it again. The loss has
already happened, so there is nothing to race.

1. On the host, find why in the `PDPv0_Prove` and `PDPv0_ProvPeriod` logs: the last rejection
   before Curio gave up.
2. Record the proof set's ID and the reason on the incident. What to do with the data set is
   decided outside this runbook.

#### Piri has untracked add pieces

**Act within a day.** A piece addition for the proof set succeeded on chain more than 10 minutes
ago, and Curio has not recorded its pieces from the receipt. Curio retries on every chain head and
reports no failure. A new proof set is not scheduled for proving until its first addition is
recorded, and the added pieces are not proven. The contract records no faults while this holds.

1. On the host, read the Piri's logs for the addition:

   ```sh
   docker logs "filone-piri-${n:?}" 2>&1 | grep -e 'pieces from receipt' -e 'No such container'
   ```

2. If the error names an event that wasn't found in the receipt, PDPVerifier now emits an event
   Piri's Curio can't parse, usually after a contract upgrade. The node can't fix this. Post the
   error, the proof set's ID and the transaction hash in `#filone-eng` on Slack, and record them on
   the incident. A Piri release with a newer Curio records the additions once it is deployed.
3. Otherwise, record the error on the incident and post it in `#filone-eng`.

#### Piri is not adding aggregates on chain

**Act within a day.** Blobs folded into an aggregate more than 10 minutes ago are still waiting for
AddRoots to add the aggregate on chain. They stay readable but are not proven until they land.
AddRoots sends a batch within 30 seconds and the transaction confirms in about a minute, so a
healthy Piri's oldest waiting blob is under 2 minutes old. AddRoots gives up waiting for a
confirmation after 4 minutes and retries. After about 3.5 hours of failing retries Piri
gives up on a batch, and its blobs wait until it is freed.

1. If "Piri's chain head is stale" or "Piri is reporting but has no chain head" is also firing for
   this Piri, follow that entry first: AddRoots needs the chain endpoint. Come back to step 2 once
   it clears.
2. On the host, read the AddRoots logs. Read all of them: a batch Piri gave up on hours ago leaves
   nothing in the recent ones.

   ```sh
   docker logs "filone-piri-${n:?}" 2>&1 | grep -e PDPAddRoots -e 'AddRoots transaction' -e 'No such container'
   ```

   - **`AddRoots transaction confirmed successfully` lines keep appearing up to now:** batches are
     landing, but AddRoots is behind or skips the oldest batches. Go to step 4.
   - **Anything else** (errors, or no AddRoots lines at all): go to step 3. If there are no lines at
     all, run `piri status` in the Piri's shell first; if it fails, read the error as in [Before you
     start](#before-you-start), step 4.
3. Check the owner wallet as in step 3 of [Piri's proving period has not
   advanced](#piris-proving-period-has-not-advanced): an empty one fails every AddRoots
   transaction.
   - **It holds little or no FIL:** fund it as that step describes, then go to step 5.
   - **The error contains `revert reason=[0x8dcd0606`:** the payer's lockup allowance for the
     warm storage contract is used up (`OperatorLockupAllowanceExceeded(allowed, attemptedUsage)` in
     Filecoin Pay). It hits every Piri on the node at once, because they share one payer. Each
     AddRoots fee is deducted from the allowance as well as from the payer's funds, so the
     allowance drains with use even when the payer holds plenty of the token. Filecoin Pay keeps
     a separate allowance for each token. A node is paid in the token at `PAYMENT_TOKEN_ADDRESS` in
     its `node.env`: axlUSDC on prod, and on staging FFTT, a 6-decimal test token that stands in for
     axlUSDC on calibration. Read the approval from an infra-nodes checkout on any machine with
     `cast`, setting `node` to the node's directory under `nodes/`, for example
     `staging/eu-central-3`:

     ```sh
     node=staging/eu-central-3
     set -a; . "nodes/${node:?}/node.env"; set +a
     token="$PAYMENT_TOKEN_ADDRESS"
     rpc=https://api.calibration.node.glif.io/rpc/v1
     [ "$CHAIN_ID" != 314 ] || rpc=https://api.node.glif.io/rpc/v1
     cast call "$FILECOIN_PAY_ADDRESS" \
       "operatorApprovals(address,address,address)(bool,uint256,uint256,uint256,uint256,uint256)" \
       "${token:?}" "$PAYER_ADDRESS" "$FWSS_ADDRESS" \
       --rpc-url "$rpc"
     ```

     The third and fifth values are the lockup allowance and its usage, in the token's smallest
     unit: USDFC has 18 decimals, axlUSDC and FFTT 6. Under USDFC, an AddRoots that tops up a data
     set's reserve adds about 0.5 USDFC of usage, so allow at least 0.5 per Piri above the
     usage, plus room for fees. Under storage terms the top-up follows the storage terms' price.
     Who raises the allowance depends on the node's payer:

     - **prod/us-east-2:** the payer is a mainnet wallet. Ask the payer wallet owner to call
       `setOperatorApproval(token, operator, approved, rateAllowance, lockupAllowance,
       maxLockupPeriod)` on `FILECOIN_PAY_ADDRESS`, with `token` and `operator` as in the call
       above, `approved` true, the new lockup allowance in base units (axlUSDC has 6 decimals),
       and the second and sixth values of the call above unchanged.
     - **staging/eu-central-3:** the payer is a Safe multisig, managed through
       https://safe.filecoin.io/. Ask its signers for a Safe transaction that calls
       `setOperatorApproval(token, operator, approved, rateAllowance, lockupAllowance,
       maxLockupPeriod)` on `FILECOIN_PAY_ADDRESS`, with `token` and `operator` as in the call
       above, `approved` true, the new lockup allowance in base units (FFTT has 6 decimals), and
       the second and sixth values of the call above unchanged.

     Once the new allowance shows in the call above, go to step 5.
   - **It holds FIL and the error is something else:** record the last AddRoots error from step 2
     on the incident and post it in `#filone-eng` on Slack. Go to step 5 once the error is
     understood and fixed, or straight away if the logs showed no error, since the batch may have
     failed on something that has passed.
4. Each AddRoots transaction adds up to `pdp.aggregation.manager.batch_size` aggregates. The node's
   apps `compose.yml` sets it with `PIRI_PDP_AGGREGATION_MANAGER_BATCH_SIZE`: 200 on staging and
   prod. Piri's default is 10. `PIRI_PDP_AGGREGATION_MANAGER_MAX_TASKS` sets how many transactions
   run at once: 10 on prod, and Piri's default of 3 on staging. Each holds its slot until it
   confirms, which took about 200 seconds on average on prod on 2026-12-22, so a Piri adds up to
   transactions at once × batch size aggregates in that time. 98% of prod aggregates hold one blob,
   so that is also about the number of blobs, and larger aggregates would barely raise it. Count the
   queued AddRoots tasks in the Piri's database:

   ```sh
   docker exec filone-platform-postgres-1 psql -U admin -d "piri_${n:?}" -Atc \
     "SELECT count(*) FROM curio.harmony_task WHERE name = 'PDPAddRoots' AND owner_id IS NULL"
   ```

   - **More than 1,000:** the oldest batches may be stuck at the head of the queue. Curio's
     scheduler reads at most 1,000 queued tasks of one type, in no set order, so the oldest tasks
     can miss every pick while newer ones go out. The oldest waiting blob then ages a second per
     second although confirmed lines keep appearing. Those tasks go out once fewer than 1,000 are
     queued. The fix is filecoin-project/curio#1732 and a Piri release with that Curio.
   - **1,000 or fewer:** aggregates are folded faster than AddRoots adds them.

   In both cases a larger batch size helps: fewer, larger tasks drain the queue faster and keep it
   under 1,000. Raise `PIRI_PDP_AGGREGATION_MANAGER_BATCH_SIZE` in the node's apps `compose.yml`
   through a PR; Piri accepts 1 to 500. Try a value on staging first:
   `scripts/dev/addroots-load-test.sh` loads its Piris so that batches fill, and says how to read
   the result. It is an env var because `piri init` ignores
   `[pdp.aggregation]` in the base config. A new batch size applies only to aggregates folded after
   the deploy; queued tasks keep theirs, so to drain the current backlog faster raise
   `PIRI_PDP_AGGREGATION_MANAGER_MAX_TASKS` instead. That spends the owner wallet's FIL faster by
   the same factor, so check its balance first. Post
   the alert, the queued task count and the logs' rate of confirmed transactions in `#filone-eng`.
5. [Free stranded batches](#free-stranded-batches). Then, after 5 minutes, read the logs as in step
   2 again: `AddRoots transaction confirmed successfully` should appear. If AddRoots fails again,
   go back to step 3. The alert clears when the oldest waiting blob is under 10 minutes old again.

#### Piri's owner wallet is low on FIL

**Act the same or the next working day**, sooner if the balance is close to zero. The wallet holds
under 20 FIL. It pays for every PDP transaction Piri sends, so when it runs out AddRoots, proving
period scheduling and proving all stop. In December 2026 prod spent 0.27 to 0.49 FIL an hour, which
makes 20 FIL two to three days. That was with 3 AddRoots transactions at once. Prod now runs 10, so
while roots are queued it can spend about three times as much, and 20 FIL may last under a day.

1. Print the wallet's address on the host, as in step 3 of [Piri's proving period has not
   advanced](#piris-proving-period-has-not-advanced), and check that it matches the address in the
   alert. If they differ, stop and ask in `#filone-eng` before sending anything.
2. Read the balance and how fast it is falling in Grafana Explore, with the node's name, such as
   `prod/us-east-2`:

   ```promql
   piri_pdp_worker_balance_fil_FIL{node="<node>"}
   ```

3. Send FIL to that address, tFIL from a faucet on Calibration. Send enough for at least two weeks
   at the current rate. The alert clears once the balance is 20 FIL or more.
4. If the wallet had run out, check for batches Piri gave up on: [Free stranded
   batches](#free-stranded-batches).

### Piri Postgres pool is saturated

**Act if uploads slowed.** The alert fires when more than 10% of the requests for a connection from
Piri's PDP Postgres pool had to wait, over 15 minutes, for 30 minutes. The pool holds
`pool_max_conns` connections, set in `PIRI_DB_POSTGRES_URL` in the node's apps `compose.yml`: 16 on
prod/us-east-2 and 8 on each of staging's six Piris. On prod/us-east-2 on 2026-12-15, Piri's CPU ran out before its connections did. In
5-minute averages, the share of waits passed 15% where Piri used 11 to 16 of its 16 CPUs, mostly
over 13.8, and stayed under 2% where it used 7.7 to 12.2. The time each request held a connection
grew from about 2 ms to about 65 ms as Piri reached its limit, while Postgres stayed under 0.5 of
its 16 CPUs and spent about 1.5 ms of CPU per request. A larger pool would only have let more work
wait for the same CPUs.

Piri holds an accepted blob for `pdp.aggregation.commp.delay`, 1 hour by default, then computes its
CommP and aggregates it, and that work filled the CPU. A burst of uploads therefore loads Piri
twice: while the uploads arrive, and an hour later. Uploads slow only where the two overlap; after
that, PDP tasks wait for each other and nobody outside Piri notices.

1. Read Piri's CPU against its limit, and the share of waits, for the alert's last two hours. Set
   `node` and `name` to the alert's node and Piri:

   ```promql
   sum(rate(container_cpu_usage_seconds_total{node="prod/us-east-2", name="filone-piri-0", cpu="total"}[5m]))
   sum(container_spec_cpu_quota{node="prod/us-east-2", name="filone-piri-0"}
     / container_spec_cpu_period{node="prod/us-east-2", name="filone-piri-0"})
   sum(rate(piri_pdp_db_pool_acquires_waited_total{instance="prod/us-east-2/piri-0"}[5m]))
     / sum(rate(piri_pdp_db_pool_acquires_total{instance="prod/us-east-2/piri-0"}[5m]))
   ```

   - **The waits rise and fall with Piri's CPU near its limit:** CPU is the bottleneck. Leave
     `pool_max_conns` alone and go to step 2.
   - **The waits stay high while Piri is well below its limit:** connections are the bottleneck.
     Go to step 3.
2. Check whether uploads slowed. Piri serves `blob/accept` and its other UCAN invocations as
   `POST /`:

   ```promql
   histogram_quantile(0.99, sum by (le) (rate(http_server_request_duration_seconds_bucket{instance="prod/us-east-2/piri-0", http_route="/", http_request_method="POST"}[5m])))
   ```

   When idle it answers in under 0.1 s at p99. If it took seconds, or returned 5xx, while Piri sat
   at its limit, raise `cpus` for the Piri in the apps `compose.yml` if the host has idle cores
   (`node_cpu_seconds_total{mode="idle"}`), and post both graphs in `#filone-eng`. The new limit
   recreates the container but does not re-run init. If `POST /` stayed fast, the alert clears by
   itself once the burst's PDP work is done.
3. Raise `pool_max_conns` in `PIRI_DB_POSTGRES_URL`. Every pool on the node shares Postgres's
   `max_connections`, 100 unless the platform's `compose.yml` passes `-c max_connections`. Prod's
   Ingot caps its pool at 60 with `pool_max_conns` in its DSN (its `config.yaml.tpl`), so a larger
   Piri pool comes out of the 21 that leaves for deploys and admin sessions. Read the connections in
   use before choosing a size:

   ```sh
   docker exec filone-platform-postgres-1 psql -U admin -d admin -c 'SHOW max_connections' \
     -c 'SELECT usename, state, count(*) FROM pg_stat_activity GROUP BY 1, 2 ORDER BY 1, 2'
   ```

   The entrypoint hashes `piri init`'s arguments, so a new URL re-runs init on the next start and
   the redeploy restarts the Piri. `piri_pdp_db_pool_max_connections` reports the new size once it
   is serving.

### Piri or Ingot uses too much memory

Every Piri and Ingot on staging and prod serves Go's runtime profiles on `127.0.0.1:6060` inside its
container, set by `PIRI_SERVER_PPROF_ADDRESS` and `INGOT_PPROF_ADDR` in the node's apps
`compose.yml`. Both refuse any address other than a loopback one, so the profiles are reachable only
through `docker exec`. On the host, while memory is high, find the container using it and fetch its
heap profile. The Piri images have `wget` and the Ingot image has `curl`; staging also runs
`filone-piri-1` to `filone-piri-5`:

```bash
docker stats --no-stream --filter name=filone-piri --filter name=filone-ingot
docker exec filone-piri-0 wget -qO- http://127.0.0.1:6060/debug/pprof/heap > heap-1.pb.gz
docker exec filone-ingot curl -sf http://127.0.0.1:6060/debug/pprof/heap > heap-1.pb.gz
```

Take a second profile a few minutes later as `heap-2.pb.gz`, copy both off the host, and read them
with Go's toolchain:

```bash
go tool pprof -top -sample_index=inuse_space heap-2.pb.gz
go tool pprof -top -diff_base heap-1.pb.gz heap-2.pb.gz
```

The first lists what holds memory now, the second what grew between the two. A profile contains
stack traces and fragments of the service's memory, so share it only with people who could read the
host.

On `prod/us-east-2`, Piri runs with `GOMEMLIMIT` at about 90% of its container's `mem_limit`, both
set in the node's apps `compose.yml`. Go collects garbage harder as the heap nears that limit, so
when the live heap approaches it, Piri spends its CPU on garbage collection before the kernel kills
it. A Piri near its CPU limit while its memory sits just under `GOMEMLIMIT` holds more live data
than the limit leaves room for; the heap profile shows what.

### Ingot local disk over budget

**Act within the working day; no upload fails.** The alert fires when Ingot's cache has held more
than its budget, `local_blob_max_bytes`, for 15 minutes. `INGOT_LOCAL_BLOB_MAX_BYTES` in the node's
`node.env` sets the budget; on prod/us-east-2 it is 80% of the cache pool's size. Every 30 seconds
Ingot's sweeper evicts cached bodies, the least recently cached or read first, down to 90% of the
budget, within a 30-second time limit. A full cache fails no upload: Ingot drops a local copy it
cannot write, the upload to Piri goes on with the body uncached, and a later read of that body goes
to the provider. A burst of writes can hold the cache over budget for minutes without anything being
wrong, which is why the rule waits 15 minutes.

1. Read Ingot's logs from when usage first passed the budget; the graph the alert links to shows
   when. Ingot logs the first two lines below once per episode, so a search that starts later misses
   them. In Loki, with the alert's `appliance` and `node` labels:

   ```logql
   {service_name="appliance-<appliance>-ingot", node="<node>"} |= "local blob"
   ```

   - **`local blob budget pass reached its time limit while still over budget`:** ingest outruns
     eviction, and bodies that can be evicted remain. Each pass stops at its time limit and the next
     sweep continues, so usage falls once the writes ease. If it is still over the budget after they
     have, record the line and the usage graph on the incident and escalate to Ingot's maintainers.
   - **`local blob storage is over budget with nothing left to evict`:** the sweeper has nothing it
     may evict. The line's `in_flight` field is the part that is bodies being written, which end by
     themselves. The rest is files Ingot could not remove, or unfinished writes (`.tmp-*` files)
     younger than `local_blob_orphan_age`, 24 hours by default, which the sweeper deletes hourly once
     they are older. A pass that could not remove files logs
     `local blob <pass> pass: could not remove some files; skipped them`, with the number of files,
     the first one and its error; the error says what to fix.
2. On prod/us-east-2 the cache is the `blobcache/blobs` dataset, the only one on the `blobcache`
   pool, mounted at `/mnt/data/fil-one/ingot/blobs`. It has no quota, so the hard limit is the
   pool's size, and the budget is 80% of that. On the host, compare what it holds, in bytes, with the
   budget, `INGOT_LOCAL_BLOB_MAX_BYTES` in `node.env`:

   ```sh
   zfs list -p -o name,used,avail blobcache/blobs
   ```

### Ingot uploads are stalling

**Act within the working day.** Ingot keeps an upload's intent as `uploading` from before a blob's
first network call until a row records the outcome. The alert fires when the bytes of intents still
`uploading` an hour after their last change are more than they were an hour ago, so uploads are
still failing: the upload failed, or it reached the provider and recording that failed. The intents
hold no local disk, and the provider expires an allocation that is never concluded, but nothing
clears the intent, so the figure rarely falls. After one failure the alert shows growth for about an
hour and then resolves.

1. Read why the uploads failed, from two hours before the alert fired: an intent counts as stalled
   only an hour after its last change, and the alert fires when that count grows, so the failed add
   was logged between one and two hours earlier. A failed add logs `blob add failed`, with the space
   and the error, and the task runner's `task will be retried` and `task failed` lines, which carry
   the error too. In Loki, with the alert's `appliance` and `node` labels:

   ```logql
   {service_name="appliance-<appliance>-ingot", node="<node>"} |~ "blob add failed|task will be retried|task failed"
   ```

   The error says what refused the add. Fix that first: the intents that have already stalled do not
   clear by themselves.
2. Release the uploads that have already stalled. `ingot release-stalled` queues a release for each
   upload stalled for over an hour (`--older-than`) and waits up to 10 minutes (`--wait`) for them.
   It prints one line for each with its outcome: `released`, `done` (nothing to release), `failed`,
   `pending`, or `gone` (the release's task row was replaced by a later release or is past its
   retention). A `failed` line ends with the error, and a `pending` one with the last retry's error
   once there is one. A summary line follows, such as `released 12, failed 0, pending 1`, in which
   `done` counts as released and `gone` as pending. The command exits non-zero while any release
   failed or is pending. Fix what a `failed` line says and run it again; the daemon keeps retrying a
   `pending` one. The releases run in the serving daemon, which must be up, and the command reads the
   daemon's config, so run it in the container:

   ```sh
   docker exec filone-ingot ingot release-stalled --config /etc/ingot/config.yaml
   ```

   A release withdraws the space's claim on the blob at the upload service, or cancels its allocation
   if the provider never accepted it, so the provider can delete the bytes. It carries the authority
   the failed add captured, or else the space's authority from its latest write within the hour. A
   release that finds neither keeps retrying until a write to the space brings some, and is reported
   as `pending`.

### Ingot multipart acceptance is stuck

**Act within the working day; uploads that finish while it lasts fail.** Ingot accepts a multipart
upload's parts in the background while the client is still uploading them: the upload's
`queue-multipart-upload.accept` task queues a `queue-space-shard.accept` for each blob of a parked
part, or a `queue-space-stripe.accept` for each stripe, and each of those concludes the blob with the
upload service. A part is normally accepted within seconds. The alert fires when the oldest part
still waiting has waited over 10 minutes, for 5 minutes. A failing accept retries with no attempt
limit, from 5 seconds up to every 5 minutes, so a part waits this long only while its accepts keep
failing, are not running, or can never succeed (step 2). Meanwhile `CompleteMultipartUpload` waits
30 seconds for the parts' accepts and then answers `OperationAborted`, which the AWS CLI treats as a
failed upload. Ingot logs `multipart completion deferred: the parts' accepts did not finish in time`
for each one, and `ingot_multipart_complete_deferred_total` counts them.

1. On the dashboard the alert links to, the "Ingot multipart acceptance failures" panel plots the
   failed passes (`ingot_multipart_accept_passes_total` with `outcome="failed"`). Compare them with
   the age of the oldest part on "Ingot multipart acceptance wait", the panel the alert links to.
   - **Passes are failing:** read their errors in Ingot's logs over the time the age has grown, with
     the alert's `appliance` and `node` labels:

     ```logql
     {service_name="appliance-<appliance>-ingot", node="<node>"} |~ "task will be retried|task failed"
     ```

     Errors from the upload service or the storage provider point at that service. Fix it; the
     retries then succeed by themselves and the age falls. An error saying that the provider no
     longer holds the blob's allocation, or that the upload service did not accept the stripe, is the
     case in step 2, not an outage.
   - **The age grows and the failed passes have stopped:** an accept that fails for good counts
     once as a failed pass, so the failure graph may show one last blip and then go flat. Look for
     step 2's `parked … lost` line, over a range that goes back to when the age began to rise, since
     it is logged only once:

     ```logql
     {service_name="appliance-<appliance>-ingot", node="<node>"} |~ "parked (blob|stripe) lost"
     ```

     If it is not there, nothing is being tried. Record the age graph on the incident and
     escalate to Ingot's maintainers. Don't restart Ingot first: a restart costs every bucket the
     ship authority Ingot holds in memory, as [Ingot catalog shipping has
     stalled](#ingot-catalog-shipping-has-stalled) explains.
2. A part whose allocation the provider no longer holds (`AllocationExpired` or `AllocationNotFound`),
   or whose stripe the upload service did not accept, is not retried: its accept fails for good with
   a `task failed` line, and the part stays parked. `CompleteMultipartUpload` answers `InvalidPart`
   for that part, and the client uploads it again. Ingot also logs one of these, by how the part is
   stored:

   ```text
   parked blob lost: its provider no longer holds the allocation; its parts must be uploaded again
   parked stripe lost: the upload service did not accept it; its parts must be uploaded again
   ```

   The age keeps growing, and the alert stays up, while the part stays parked in an open upload.
   Uploading the part again replaces it, and an abort, or a Complete that leaves the part out,
   releases it. Ingot also aborts an upload that is still open `multipart_session_ttl` after it was
   created, 7 days by default. The `space` field of those lines says whose upload it is: ask its
   owner to upload the part again or abort the upload.

### Piri CommP claims have stalled

**Act within the working day; nothing is lost while blobs wait.** Piri holds each accepted blob for
`pdp.aggregation.commp.delay` before a CommP task may claim it: 1 hour by default, 10 minutes on
staging. Once a blob is due, the task engine claims it on its next poll, seconds later, while one of
the node's `pdp.aggregation.commp.max_tasks` CommP slots is free. The alert fires when the oldest due
blob has gone unclaimed for over 10 minutes, for 10 minutes. The blob stays retrievable, but it is
not entering aggregation or being proven. The blobs on this alert are already past the delay, so
setting it to 0 does not help. The alert carries the Piri's `instance` label; its last digit is the
`n` of [Before you start](#before-you-start).

1. On the dashboard the alert links to, compare `piri_pdp_commp_claimed_blobs` with
   `piri_pdp_commp_max_tasks`. Both are on the "Piri CommP tasks" panel, not on "Piri CommP queue",
   the panel the alert links to, which plots the blobs held and due. "Piri CommP lag" plots the age
   of the oldest unclaimed and the oldest claimed blob.
   - **CommP is at its cap during an upload burst:** this is a backlog, not a fault.
     `piri_pdp_commp_claimed_blobs_oldest_seconds` should fall after the burst ends. If it keeps
     growing, raise `PIRI_PDP_AGGREGATION_COMMP_MAX_TASKS` or the container's `cpus` in the node's
     apps `compose.yml`. The first is 18 on prod/us-east-2 and unset elsewhere, where Piri sizes it at
     each start from its CPU quota: three quarters of it, at three cores per calculation, and at
     least one task. A higher cap finishes a burst sooner but takes CPU from uploads and retrievals
     while it runs, so read Piri's CPU against its limit first, as in step 1 of [Piri Postgres pool
     is saturated](#piri-postgres-pool-is-saturated). "Piri CommP is not keeping up" is the alert for
     a cap too low to drain.
   - **CommP is below its cap:** the task engine is down, or every poll finds other work first. Go
     to step 2.
2. Open a shell in the Piri and run `piri status`, as in [Before you start](#before-you-start). If
   it fails, read the error as in step 4 there. On the host, read the CommP task's logs:

   ```sh
   docker logs "filone-piri-${n:?}" 2>&1 | grep -e PDPCommP -e 'No such container'
   ```

   If `piri status` works and the logs show no cause, record the lines on the incident and escalate
   to Piri's maintainers.

### Ingot catalog shipping has stalled

**Act within the working day; nothing is lost.** Ingot journals every catalog block in Postgres and
ships its log's sealed segments to Forge. The alert fires when the oldest journaled block has waited
longer than the stage's limit for its segment to ship: 30 minutes, or 72 hours on staging, where
fil-one's daily e2e runs leave a segment waiting for the next run. Ingot retries a failed ship on
its own, backing off to every five minutes, except in case 2 below. **Don't restart Ingot to
retry:** a restart drops the ship authority Ingot holds in memory, and idle buckets then wait for
their next write.

1. List each bucket with unshipped segments, on the box:

   ```sh
   docker exec -it filone-platform-postgres-1 psql -U admin -d ingot -c 'SELECT bucket, min(seq) AS oldest_seq, now() - min(created_at) AS age, array_agg(DISTINCT seq ORDER BY seq) AS seqs FROM ingot.catalog_journal GROUP BY 1 ORDER BY age DESC'
   ```

2. Work through every bucket whose `age` is over the limit; one bucket in case 2 can hide another's
   problem. Read its lines in Loki over a time range that goes back as far as the bucket's age, since
   a failure can be logged once, when the oldest block was written. With the alert's `appliance` and
   `node` labels:

   ```logql
   {service_name="appliance-<appliance>-ingot", node="<node>"} |= "logstore:" |= "<bucket>"
   ```

   A ship's failures are the task runner's `task will be retried` and `task failed` lines, which
   name the bucket only in their error text. `uploader: index publication failed` lines, and
   `blob add failed` lines with `publishShardIndex` in their stack trace, come after a ship that
   succeeded and are unrelated to a stall.
3. Take the first case that fits:
   1. **A segment file is gone.** `docker exec filone-ingot ls /data/segments/<bucket>/catalog`
      doesn't list a file for every seq in the bucket's `seqs` (`printf 'seg-%020d.car' <seq>` gives
      the name), or a `task will be retried` or `logstore: tick seal` line says
      `no such file or directory` for a `.car` file. Its blocks are safe in the journal. Run
      `docker restart filone-ingot`, but not while another bucket's `oldest_seq` is moving, for the
      reason in case 6. At startup Ingot rebuilds the segment from the journal. The bucket then ships
      as in case 2, at its next write, and the alert stays until then, so don't restart again.
   2. **`no ship authority` or `no /blob/add authority`.** The bucket's authority lapsed, an hour
      after its last write or at a restart, or was revoked. Ingot gives that ship up, logging one
      `task failed` line, and the bucket's next write queues it again. It ships within a minute of
      that write, however long that takes. There is nothing to do for a bucket still in use. A bucket
      nobody will write to again, such as a test's leftover, holds the alert for good: have its owner
      empty it and delete it with an S3 `DeleteBucket`, which drops its journal rows.
   3. **`task will be retried` with an outage** (connection refused, timeout, 5xx) at the upload
      service or a storage provider. Fix that. Buckets written in the last hour then start shipping
      within five minutes, oldest segment first; the longer the outage, the longer the drain, and
      case 6 tells you whether it is moving. The rest move to case 2.
   4. **`mark catalog segment <seq> shipped` or `mark sealed`.** Postgres isn't taking the ship's or
      the seal's stamp; Ingot retries both. Check Postgres, and escalate if it repeats while Postgres
      is healthy.
   5. **Any other error repeating for that bucket.** Escalate to Ingot's maintainers.
   6. **No line for the bucket, or `task will be retried` lines that stopped over ten minutes ago with
      no `task failed` after them, and the bucket's `oldest_seq` unchanged when you re-run the query
      ten minutes later.** A ship has hung. Run `docker restart filone-ingot`; the bucket then ships
      as in case 2. If this comes back for the same bucket after a restart, escalate rather than
      restarting again. A bucket whose backlog is shipping logs the same, but its `oldest_seq` moves
      on: don't restart while any bucket's `oldest_seq` is moving, since the restart costs every
      bucket its authority and the hung bucket's blocks are safe in Postgres.

### Piri proof cache builds have stalled

**Act within the working day; nothing is lost until the piece is challenged.** Curio, inside Piri,
proves a piece above 32 MiB padded only from a cached Merkle layer, one hash per 4 MiB, which its
`PDPv0_SaveCache` task builds by reading the piece once after Piri parks it. A piece without its
layer therefore fails its proofs once it is in a proof set and challenged. The alert fires when the
oldest parked piece above 32 MiB has waited over 30 minutes for its layer, for 10 minutes. A layer
is normally built within minutes of parking. The wait includes a piece a `PDPv0_SaveCache` task has
claimed: a task that hangs or keeps failing holds its claim, and the piece still cannot be proven.
[Piri proving is failing](#piri-proving-is-failing) pages once proofs fail. A Piri release that
first adds the proof cache fires this alert until every piece parked before it has its layer. The
alert carries the Piri's `instance` label; its last digit is the `n` of
[Before you start](#before-you-start).

1. Open a shell in the Piri and run `piri status`, as in [Before you start](#before-you-start). If
   it fails, read the error as in step 4 there: the task engine may be down.
2. On the host, read the task's logs, including its reads from the blobstore:

   ```sh
   docker logs "filone-piri-${n:?}" 2>&1 | grep -e PDPv0_SaveCache -e 'No such container'
   ```

   Failing blobstore reads or a task that never finishes keep the layer from being built. If
   `piri status` works and the logs show no cause, record the lines on the incident and escalate to
   Piri's maintainers.

### Compatibility server data volume will fill within 6 hours

**Act now; the server's uploads fail once the volume is full.** The volume is the `compat` dataset,
`data/fil-one/compat`, with a 200 GiB quota, mounted at `/mnt/data/fil-one/compat` and bound into
`filone-compat-server` as `/var/pandora`. Each shard's scratch root, repository and commit queue is
`shards/so-shard-NN` on it, and an upload exists only there until node_monitor commits it, so the
volume fills when commits stop draining it while clients keep uploading. The shards' rotated logs,
under `logs/`, take up to about 22 GiB of it. The alert fires when the last hour's rate runs the
volume out within six hours, once it is under 75% free, for 15 minutes. "Appliance free disk space
below 40%" watches the same volume at working-day pace.

1. On the host, see where it stands and which shard is growing:

   ```sh
   zfs list -o name,used,avail,quota data/fil-one/compat
   sudo du -sh /mnt/data/fil-one/compat/shards/* /mnt/data/fil-one/compat/logs | sort -h | tail
   ```

2. Read node_monitor's lines for the growing shards. In Loki, with the alert's `appliance` and
   `node` labels:

   ```logql
   {service_name="appliance-<appliance>-compat-server", node="<node>"} |= "node_monitor: "
   ```

   Commits that fail say what refused them. Fix that first: the queued commits run once it is
   fixed, and the volume drains as they do. A node_monitor that logs nothing at all is stuck or
   restarting; [Compatibility server shard process keeps restarting](#compatibility-server-shard-process-keeps-restarting)
   covers the second.
3. If the cause cannot be fixed before the volume fills, record the lines and the `du` output on the
   incident and escalate to the server's maintainers.

### Compatibility server shard process keeps restarting

**Act within the working day.** The server runs every shard's storagedaemon, fetchdaemon,
node_monitor and stats server, and an admin relay, under s6 inside the one container, and s6
restarts a process about a second after it exits, so the container stays up and its own alerts stay
quiet. The alert fires when a process group's start time moved more than three times in an hour,
for 5 minutes. A deploy moves it once. While one shard's process loops, that shard's accounts cannot
back up, and the uploads it leaves in its scratch count toward the volume alert above. The alert
carries the shard (`so-shard-NN`, none for the admin relay) and the process.

1. Read why the process exits. s6's logger prefixes each of a process's lines with its shard and
   name, so in Loki, with the alert's labels:

   ```logql
   {service_name="appliance-<appliance>-compat-server", node="<node>"} |= "so-shard-NN <process>: "
   ```

   For the admin relay the prefix is `admin_relay: `. The lines before each start say what failed.
2. An exit with no error line before it is often the kernel's OOM killer. The container's memory
   limit is 80 GiB, and the image makes shard processes the first ones the kernel kills when the
   container reaches it. Compare each process's resident memory, and the container's OOM kills:

   ```promql
   topk(10, namedprocess_namegroup_memory_bytes{service_name="appliance-<appliance>-compat-server", memtype="resident"})
   container_oom_events_total{service_name="appliance-<appliance>-compat-server"}
   ```

3. If the lines name no cause you can fix on the node, record them on the incident and escalate to
   the server's maintainers. Restarts per process over the last hour:

   ```promql
   changes((namedprocess_namegroup_oldest_start_time_seconds{service_name="appliance-<appliance>-compat-server"} > 0)[1h:1m])
   ```

### Compatibility server process metrics are missing

**Act within the working day.** The compat project's deploy stamp is present, so the server is
deployed, and none of its process series has arrived for 15 minutes, so nothing would see a shard
process restarting. The series come from the platform Alloy's process exporter, which matches the
server's processes by the `-X shard=so-shard-NN` tag on their command lines, plus the admin relay's
file.

1. Check that the server is running: `docker ps --filter name=filone-compat-server`. A stopped
   server also leaves the exporter with nothing to report after Alloy restarts, and "Appliance
   container is not running" is the alert to follow then.
2. Check that the processes still carry the tag. On the host, this counts at least four per shard
   while the server runs (node_monitor's commit workers carry its tag too):

   ```sh
   pgrep -fc -- '-X shard=so-shard-'
   ```

   Zero with the server running means the image no longer tags its command lines, and the
   exporter's matcher in `nodes/prod/us-east-2/platform/config/alloy/config.alloy` has to follow it.
3. Read Alloy's logs for the exporter: `docker logs filone-platform-alloy-1 2>&1 | grep compat_server`.

### The node rebooted

The first reconcile pass after boot brings the Piris and Ingot back, about a minute after boot plus
up to 30 seconds of jitter. Their keys and rendered configs live on a tmpfs that a reboot empties,
and Docker's own restarts fail on a missing bind-mount source until a deploy renders them again.
Reconcile deploys the apps whenever `/run/fil-one/apps-deployed`, which only a healthy apps deploy
writes, is missing, and logs `no apps deploy has succeeded since boot` when it does. The Piri and
Ingot images are already on the host, so they come back without the registry.

A pass that fails, for example on an OpenBao that has not unsealed yet, is retried after 1 minute,
then about 1m45s, about 3 minutes, and every 5 minutes from then on. Follow it with:

```sh
journalctl -u filone-reconcile.service -f
```

If the apps are still down after a few passes, read the failure there, fix the cause, and deploy by
hand:

```sh
scripts/host/deploy-apps.sh
```

Platform comes back by itself: OpenBao carries its seal token in its environment and unseals against
central without any file from the tmpfs. A host that was off for longer than the seal token's 72-hour
period needs [Recover an expired unseal token](runbook/recover-expired-unseal-token.md) first.

If a volume did not mount, nothing starts on it. Docker refuses every container whose data lives
there (`bind source path does not exist` in `docker start` output). Without the control volume,
every host script stops with `the control volume is not mounted`. On a node whose `node.env` sets
`FILONE_STATE_DIR_IS_MOUNT=true`, as prod/us-east-2's does for its `control/state` dataset, every
host script also stops with `the state directory ... is not a mount point` while that dataset is
unmounted. Without a Piri's volume, the apps deploy leaves that Piri stopped, deploys the rest and
fails, so reconcile retries every pass. Mount the volume; for the control volume or the state
dataset, then run `scripts/host/deploy-platform.sh`.

Reconcile starts the apps on every boot, and on every pass starts any container that is not
running, including in the middle of a manual recovery where you stopped them on purpose. Before
rebooting during one, disable the timer, so it stays off across the reboot, and enable it again when
you are done:

```sh
systemctl disable --now filone-reconcile.timer
```

```sh
systemctl enable --now filone-reconcile.timer
```

A Piri that instead logs `read /keys/piri.pem: is a directory` is on a node whose compose file lets
Docker create a missing bind-mount source. Docker puts an empty directory where the file belongs,
every later render lands inside it, and every pass fails its health wait without stamping. Stop the
timer and the retries of the failed pass, clear the directories, deploy by hand, and start the timer
again:

```sh
systemctl stop filone-reconcile.timer
flock /run/fil-one/deploy.lock systemctl stop filone-reconcile.service
docker stop filone-piri-0 filone-piri-1 filone-piri-2 filone-piri-3 filone-piri-4 filone-piri-5 filone-ingot
find /run/fil-one/secrets -mindepth 1 -type d -exec rm -rf {} +
scripts/host/deploy-apps.sh
systemctl start filone-reconcile.timer
```

**The proving gate never lets a deploy through.** `pdp-gate.sh` waits 45 minutes by default. If a
Piri reports "not safe" for that whole time, the apps deploy leaves it running as it is rather than
risk a proof, recreates no other running Piri, still starts any that are down, and fails at the end;
the next pass tries again. A platform deploy aborts instead; re-run it after the challenge window. A Piri that owes proofs and will not report its state at all is treated
the same way, most often because the chain RPC is unreachable. A platform deploy waits until every
Piri reports safe in the same poll, because restarting Postgres stops all of them at once; three
Piris whose challenge windows rarely line up can take longer than one.

**The gate says `piri-config.toml` is missing.** The container is running but the file is not there
yet, which is where a node sits while `piri init` is still working and where it stays if init died.
`docker logs filone-piri-<n>` says which of the two it is. The gate lets the deploy through only
when init's stamp is missing too: `piri-init.stamp`, or `piri-base-config.applied.toml` on a node
that has not re-run init since the stamp replaced it. The entrypoint writes the stamp once init
returns, so a node that has never got that far holds no proof set. A missing config next to a
present stamp aborts the deploy: init has completed here before, so Piri may still owe a proof.
Restore the config, or `docker stop filone-piri-<n>` if that Piri is being decommissioned.

**Piri logs `WARNING: init failed; serving the existing config version N`.** Piri's entrypoint
re-runs `piri init` whenever one of init's inputs changes: the base config, a `node.env` value init
takes as a flag (public URL, chain endpoint, registrar, PLC directory, operator email), the Postgres
URL, so a rotation of Piri's database password too, or a Piri image that writes a different config
version, which a rollback to an older image does as well as an upgrade. It happens on the next
recreate, which `deploy-apps.sh` does behind the proving gate, so an image bump or such a `node.env`
edit costs one init run, not just a restart. The chain RPC token is not an input of init's: `serve`
reads it from the environment, so a rotation needs only a recreate. A re-run that fails, or does not
finish within 5 minutes (`PIRI_INIT_TIMEOUT` in `node.env`, in seconds; a value that is not a whole
number without leading zeros falls back to 300 with a warning; keep it well under the 420 seconds
`deploy-apps.sh` waits for a recreated Piri to turn healthy, at most 360, since that wait also
covers `serve` starting), ends in this warning when it is safe
to carry on: the image writes a different config version, it is the first start since the stamp
replaced the snapshot and the old snapshot still matches the base config, or init timed out. Piri
then serves the config already on disk, which holds its proof set; `N` is that config's version. A
preceding `did not finish within` line means init was killed with SIGKILL (exit 137): usually by the
timeout, but the kernel's OOM killer exits the same way, and `dmesg` on the host tells the two
apart. The first-start case can hide a `node.env` change that lands in the same deploy: the
config served lacks it until init next succeeds. Any other failure of a re-run still exits, and
Docker restarts the container into the same init. The lines before the warning in the Piri's `docker
logs` carry init's own error, most often the registrar or chain RPC being unreachable. A kill
partway through init is harmless: the wallet import is idempotent and the key files are mounted
read-only, so the next run recovers.

**Piri logs `WARNING: skipping init: it already failed for this Piri and these inputs`.** After the
warning above, the entrypoint writes `piri-init.failed` beside `piri-config.toml`, holding the Piri
binary's hash, the config version it tried to write and the hash of init's inputs. While all three
still match, every later start, whether a gated recreate, a crash, a reboot or a Docker restart,
skips init and serves the existing config straight away, rather than holding off proving for another
failed run each time. Until init succeeds the node serves the older config, which is safe but misses
whatever the re-run was for. A new Piri image or a change to any of init's inputs retries on its
own, a start that needs no init deletes the file, and so does a successful init. To retry with
nothing changed, fix the cause, then wait for the gate, delete the file and restart Piri, in that
order and straight away, so the restart lands in the window the gate found. Run it from the
checkout, holding the deploy lock so a reconcile can neither reset the checkout under the gate nor
recreate Piri around the restart:

```sh
cd /root/fil-one/infra-nodes
flock /run/fil-one/deploy.lock sh -c 'scripts/host/pdp-gate.sh piri-0 \
  && rm /mnt/data/fil-one/data/piri-0/piri-init.failed \
  && docker restart filone-piri-0'
```

Those are staging's checkout and `piri-0`'s service, data directory and container; the other Piris
are `piri-1` to `piri-5`. On prod/us-east-2 the checkout is `/opt/fil-one/infra-nodes` and
`piri-0`'s data directory is `/mnt/data/fil-one/piri/piri-0/`.
Deleting the file without the restart retries on the next start of any kind, gated or not;
`deploy-apps.sh` does not recreate Piri when nothing has changed.

**Piri logs `ERROR: init wrote a config naming proof set N in place of M`.** A re-run of init
came back with a config naming a different proof set from the one the node was proving. `piri init`
reuses the one proof set listed in Piri's Postgres (`pdp_data_sets`). A re-run passes
`--require-existing-proof-set`, so it adopts what that table lists and never creates a proof set;
against a table that lists none it fails, as under the warnings above. A different proof set means
init read a different database, or one that now lists another proof set: a restore from an older
backup, or a `node.env` change to the Postgres URL. That proof set need not be this node's. By the
time the entrypoint sees the config, init has already adopted it. The entrypoint puts the previous
config back, serves it, and writes `piri-init.failed` as for the warnings above, so later starts skip init until the image or init's
inputs change.

What that leaves depends on the cause. `serve` reads the database URL from the config, not from
`node.env`, so after a URL change the restored config points Piri back at the database it had, and
the node keeps proving `M`; put the URL in `node.env` back, or decide to move. After an older
restore of the same database, the restored config names `M` but the database no longer
holds it: Piri cannot add roots to `M` or prove it, and it will fault. Restoring that database is
then urgent. In both cases, make sure the database `node.env` points at holds proof set `M` before
retrying; a retry against one that lists only `N` comes back with `N` again. What to do with `N` on
chain is a decision for whoever owns the wallet, not something to do from the node.

**Piri logs `WARNING: restoring the config from before an init that did not finish`.** The
container stopped during a re-run of init, after the entrypoint copied the config to
`piri-config.toml.before-init` and before it checked what init wrote. The copy is put back before
anything else reads the config, so this start decides from the config the node was serving, and a
proof set that run created or adopted is caught by the check above if init runs again. If init does
not run again, for instance because the change to its inputs was reverted in the meantime, check the
wallet's proof sets on chain for one the interrupted run created.

**Caddy will not get a certificate.** ACME needs port 80 reachable and DNS pointing at this node.
Check that the A records resolve to the node's address (`NODE_IP` in step 3) and that the host
firewall still allows 80.

**Uploads fail with `CandidateUnavailable`.** sprue does not know about this provider: registration
step 2 did not happen, or its weight is zero.

**Hilt rejects every tenant in the region.** The region label does not match. It has to be identical
in the node's `node.env` (`REGION_LABEL`), in Ingot's rendered config, in hilt's `provider add`, and in the
`AWS_REGION` the client signs with.

**A `filone-alerts` message arrived.** One message covers one run of `test-nodes.yml`. Its
headline names every node that failed, and each node gets a line saying which step failed and where
to look first. A node's steps run in order: wait for the pushed commit (after a push only), the smoke
test, the end-to-end test, and the cleanup after it. A prod node stops after the smoke test, since
it gets no end-to-end test. A node stops at the first step that fails,
except that the cleanup also runs after a failed end-to-end test. A run that a newer push or a newer
central deploy replaced posts nothing, because the newer run reports on the same nodes.

When the failing commit is an image bump, the message carries a further line naming the service
commit that produced the image and who wrote it, read from the source commit link the bump left in
the commit body. A lookup that fails drops the line and sends the alert anyway, and the run log names
the repository and commit it could not read.

*The node never reached the commit.* The commit merged and the node has not deployed it within
an hour. `journalctl -u filone-reconcile.service -n 200` on the box shows which: a pass that never
ran, a proving gate that has not opened, a deploy that failed, or a node pointed at another ref by
`FILONE_GIT_REF` in `/etc/fil-one/node.conf`. The entries below cover each.

*The node failed its smoke test.* After a push, the node has the commit and is not serving what
the commit pins, so suspect the image. After any other trigger, the node stopped serving what it
already ran, so check its services. The run's log names the failing check. A check that says the
deployed revision is not in this checkout usually means the clone is behind, so `git fetch` and run
it again; if the revision is still nowhere on origin, the node is following another ref and
`FILONE_GIT_REF` in `/etc/fil-one/node.conf` says which. Rolling back is a pin change like any
other. On staging, dispatch the digest that worked:

```sh
gh workflow run bump-deployed-image.yml -f service=piri -f digest=<the digest that worked>
```

The bump workflow pins staging only, so on a prod node write the pin in a branch of your own and
open the pull request yourself:

```sh
scripts/ci/set-node-pin.sh --node prod/us-east-2 piri <the digest that worked>
```

*The node failed its end-to-end test.* The node answers its health checks, but cannot create a
tenant, create a bucket, store an object or serve it back. The node's line names the operation that
failed, and the run log has the error Hilt or Ingot returned. A failure creating the tenant or its
key points at Hilt, or at the partner key: an HTTP 401 means the `HILT_PARTNER_KEY` secret no
longer matches central's `hilt/partner-key`. Anything after that points at the node, so treat it
like a failed smoke test and suspect the image. The entries above on `CandidateUnavailable` and
region mismatches cover the usual Ingot causes. For the none bucket: a failure setting or reading
its encryption means Ingot refused `none`, which points at `encryption.allow_none` in the node's
`apps/config/ingot/config.yaml.tpl`; "reports encryption ...; it should be stored as received"
means Ingot encrypted an object it should have stored as received; and a failed download or
compare points at Ingot's read path for objects stored as received.

A failed S3 operation runs once more with `aws --debug`, and the log prints what the client signed
(the canonical request, the string to sign and the request headers) and what Ingot answered. The
log is public, so it shows `<access-key-id>` and `<signature>` in place of the key ID and the
signatures, and it leaves out the AWS CRT transfer client's own log lines. For a
`SignatureDoesNotMatch`, run the same operation by hand with `--debug` from a machine where it
passes and compare the two canonical requests. The log's header line names the AWS CLI version.

The line after the nodes says what started the run, and that decides where to look first:

- *Triggered by infra-nodes change* means that commit was pushed to main, and each node reached it
  before its tests ran. Suspect the image the commit pinned, or Hilt.
- *Triggered by infra-central change* means infra-central deployed that commit and started the run
  for the stages it deployed. Suspect the central change first. Every central push starts a run, and
  the run tests the node as it stands, so a central change that touched nothing on the write path
  points at the node instead.
- No such line means the hourly run, and a line *Started by hand* means somebody dispatched it.
  Nothing was deployed for either, so suspect drift on the node or in central, such as a rotated
  partner key.

*The node passed its end-to-end test, but the cleanup failed.* Each delete was tried four times,
and the message names the tenant and bucket left behind. A failed end-to-end test can leave them
too, and its line then ends with the same list. Cleanup stops at the first delete that keeps failing
and never deletes a tenant whose bucket may still hold data, because Hilt cannot recover a deleted
tenant's storage. Delete them by hand as below.

*The node hit its time limit.* The node's job ran past its own time limit, and GitHub stopped it
during the step the line names. Each step has a shorter limit of its own and fails when it runs out,
so this means the job spent its time somewhere else, such as a slow checkout. The run log shows
where.

*The node ended without reporting a result.* Its job stopped before it recorded how its tests
went, usually because the checkout failed or GitHub lost the runner. The run log says where.

*Node test could not start.* The run failed while choosing which nodes to test, before it touched
any. A manual run names an unknown stage or node, or a node outside the stages it names. A dispatch
from infra-central fails here when its payload is malformed or it came from anyone but fil-forge-bot.
The run log names the input.

**A bump pull request is sitting open.** The refresh workflow rebuilds every open bump on current
main, so a stale base is not the reason. It leaves one alone in exactly one case: main moved that
service to a third digest while the branch sat there, which makes the digest the node should run a
question rather than an edit. The run says so in its log. Decide which digest is wanted, then close
the pull request or dispatch a bump for the digest you want:

```sh
gh workflow run bump-deployed-image.yml -f service=piri -f digest=sha256:...
```

**The deadman alert fired.** The node stopped reconciling. Check
`systemctl status filone-reconcile.timer` and the last few
`journalctl -u filone-reconcile.service` runs; a failing pass leaves its error there.

### Setting up the end-to-end test's credential

The end-to-end test reads Hilt's partner key from the `HILT_PARTNER_KEY` secret of a GitHub
Environment named after the stage, `staging`. It is the key FilOne uses, and it can manage
every tenant on that stage's Hilt, so the only thing keeping a pushed branch from reading it is the
Environment's branch rule. Production gets no Environment until
[FIL-1491](https://linear.app/filecoin-foundation/issue/FIL-1491) finds a credential that cannot
reach customer tenants.

Create the Environment with its branch rule before the secret goes in, and before the stage joins
`E2E_STAGES` in `scripts/ci/test-nodes/select.sh`: a workflow that names a missing Environment
creates it with no rules. The commands below are for staging.

```sh
gh api -X PUT repos/fil-forge/infra-nodes/environments/staging --input - <<<'{"deployment_branch_policy":{"protected_branches":false,"custom_branch_policies":true}}'
gh api -X POST repos/fil-forge/infra-nodes/environments/staging/deployment-branch-policies -f name=main -f type=branch
gh api repos/fil-forge/infra-nodes/environments/staging/deployment-branch-policies --jq '.branch_policies[].name'
```

The last command must print `main` and nothing else. Then copy the key from central's SSM into the
Environment without printing it, with AWS credentials for the stage's account:

```sh
aws ssm get-parameter --name /forge-central/staging/hilt/partner-key --with-decryption --query Parameter.Value --output text | gh secret set HILT_PARTNER_KEY --env staging --repo fil-forge/infra-nodes
```

Repeat that whenever central's `hilt/partner-key` changes. Until then, every end-to-end test on
that stage fails with HTTP 401.

The workflow names the Environment with `deployment: false`, so its runs create no deployment
records. Each staging node's job names its stage's Environment, so `test-nodes.yml` runs
from `main` alone, smoke test included. A prod node's job names no Environment and reads no secret.

### Cleaning up after the end-to-end test

A failed cleanup leaves a tenant, and possibly one or both buckets, named
`infra-nodes-e2e-<node>-<run id>` and the same name with `-none` added; a name over 63 characters
is shortened to its first 49 characters, a hash and `-none`, so take the exact names from the
alert. Nothing else will ever delete them: Hilt cannot list tenants, so only their names lead back
to them. The S3 key the test minted has expired by now, so mint another one.

Read the partner key while your AWS credentials still point at central, then give the S3 client
its own files, so the credentials in your environment do not override them. The values below are
staging/eu-central-3's; take `HILT_URL`, `REGION_LABEL` and `INGOT_HOSTNAME` from the node's `node.env`.

```sh
NAME=infra-nodes-e2e-staging-eu-central-3-1234567890-1
HILT_URL=https://auth.staging.fil-forge.com
HILT_PARTNER_KEY="$(aws ssm get-parameter --name /forge-central/staging/hilt/partner-key --with-decryption --query Parameter.Value --output text)"
hilt() { curl -sS -H @<(printf 'Authorization: Bearer %s\n' "$HILT_PARTNER_KEY") -H 'Content-Type: application/json' "$@"; }

dir="$(mktemp -d)"
unset AWS_PROFILE AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN
export AWS_CONFIG_FILE="$dir/config" AWS_SHARED_CREDENTIALS_FILE="$dir/credentials"
printf '[default]\nregion = eu-central-3\nendpoint_url = https://s3.eu-central-3.staging.filonecontent.com\ns3 =\n  addressing_style = path\n' >"$AWS_CONFIG_FILE"
hilt -X POST "$HILT_URL/tenants/$NAME/access-keys" \
  -d '{"name":"manual-cleanup-'"$(date +%s)"'","permissions":["s3:ListBucket","s3:DeleteObject","s3:DeleteBucket","s3:ListBucketMultipartUploads","s3:AbortMultipartUpload"]}' |
  jq -r '"[default]\naws_access_key_id = \(.accessKeyId)\naws_secret_access_key = \(.secretAccessKey)"' >"$AWS_SHARED_CREDENTIALS_FILE"
```

If the alert names no bucket, cleanup failed while disabling or deleting the tenant, so skip to that
step. A disabled tenant also refuses every S3 request with a 403. Otherwise empty each bucket it
names and delete it, with `BUCKET` set to the name. A 404 from either command means it is already
gone:

```sh
aws s3 rm "s3://$BUCKET" --recursive
aws s3api delete-bucket --bucket "$BUCKET"
```

If DeleteBucket keeps answering `BucketNotEmpty` for a bucket that lists no objects, stop here and
leave the tenant in place: deleting it would leak the bucket's storage for good. Otherwise disable the
tenant and delete it. Each call answers 204, and disabling a tenant that is already gone answers 404:

```sh
hilt -X POST "$HILT_URL/tenants/$NAME/status" -d '{"status":"disabled"}' -w '%{http_code}\n'
hilt -X DELETE "$HILT_URL/tenants/$NAME" -w '%{http_code}\n'
rm -rf "$dir"
```

Deleting the tenant also deletes every key it holds.
