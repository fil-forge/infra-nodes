# Finding an appliance's logs and metrics in Grafana

Every appliance ships its host journal, its container logs and its host metrics to the Filecoin
Foundation Grafana Cloud stack through Grafana Alloy. On `prod/us-east-2`, Alloy is a platform
container and its config is `nodes/prod/us-east-2/platform/config/alloy/config.alloy`. On
`staging/eu-central-3`, machine `a`'s host owns Alloy and its config lives outside this repository;
the staging section of the [runbook](RUNBOOK.md) says what that config has to contain. Machine `b`
runs Alloy as a platform container with `nodes/staging/eu-central-3/platform/config/alloy/config.alloy`,
which ships its journal, its containers' logs, its host and container metrics and its textfile
directory. This page says what arrives, under which labels, and the queries that
find it. Why the pipeline is shaped this way is in the [telemetry section of the initial
design](decisions/2026-08-initial-design.md#telemetry).

## What ships

**Logs.** Every line each FilOne container writes to stdout or stderr: Piri, Ingot, OpenBao,
Postgres, and on prod also Caddy and Alloy itself. On staging's machine `a`, Caddy is the host's,
and the runtime log it writes for itself ships under the `-caddy` service name; machine `b` runs
Caddy in a container, as prod does. The host journal too: on prod the
whole journal, which is where Docker and a failed unit are legible; on staging only the reconcile,
OpenBao snapshot and Postgres base backup units, since the rest of that host's journal is not the
appliance's.

**Metrics.** The host's CPU, disk I/O, filesystems, load and memory from a node exporter, scraped
every minute, plus the deploy stamp and Postgres's WAL position, which the reconcile timer writes on
every pass. Caddy's request metrics, also every minute: counts, durations and sizes per site,
handler, method and status code, which is where the public error rate is read from. Staging also
ships per-container CPU, memory, network and I/O from cAdvisor every fifteen seconds.
`prod/us-east-2` ships per-container metrics from a cAdvisor inside its Alloy container every
minute, limited to CPU usage, CPU throttling, memory working set, the CPU and memory limits and
OOM kills;
[Container metrics on prod/us-east-2](#container-metrics-on-produs-east-2) below says what that takes.
Each staging and prod container with a CPU and memory limit in its Compose file has it reported as
`container_spec_memory_limit_bytes` and `container_spec_cpu_quota`; the capacity alerts read usage
as a share of those.
Piri's and Ingot's own application metrics, which each pushes over OTLP to Alloy: Piri every
thirty seconds, Ingot every minute.
Ingot's metrics arrive under `job="forge/ingot"`, among them `ingot_local_blobs_usage_bytes` and
`ingot_local_blobs_budget_bytes`, which infra-central's "Ingot local disk over budget" alert reads.
On `prod/us-east-2`, the import service also pushes its metrics over OTLP, every minute, under
`job="forge/import-service"`; [The import service](#the-import-service) below lists them.
On a node whose state is on ZFS, `prod/us-east-2` and staging's machine A, the pool's state and
what its last scrub found; [The ZFS pool](#the-zfs-pool) below says what arrives.

**Traces.** Whatever spans Piri and Ingot record, pushed over OTLP to Alloy and on to the stack's
Tempo unchanged apart from the node's identity.

**Not shipped.** The network interface collector, which inside the Alloy container would report
the container's namespace rather than the host's.

## Where to look

| Signal  | Data source                            | Query language |
| ------- | -------------------------------------- | -------------- |
| Logs    | `grafanacloud-filecoinfoundation-logs` | LogQL          |
| Metrics | `grafanacloud-filecoinfoundation-prom` | PromQL         |
| Traces  | the stack's Tempo data source          | TraceQL        |

Both are in Explore. Pick the data source, paste a query below, set the time range.

## Labels

`appliance`, `node`, `region` and `filone_machine` are on every stream and every series an
appliance ships, whichever node it is. `service_name` is on the journal, the host metrics and every
container Compose started.
A container started by hand with `docker run` has no Compose service, so its logs ship under
`job="docker"` and `container=<name>` with no `service_name`.

`filone_machine` is not called `machine` because node exporter's `node_uname_info` already carries
`machine="x86_64"`, and Alloy's `external_labels` never override a label a series already has. On
prod and on staging's machine `b` it comes from `FILONE_MACHINE` in `/etc/fil-one/node.conf`, and
the platform's `compose.yml` refuses to start Alloy without it. Staging's machine `a` sets it by hand
in the host's Alloy; [Add a machine to a node](runbook/add-machine-to-node.md#a-machine-whose-host-owns-alloy)
says where. Traces do not carry it.

| Label          | Example                          | Meaning                                                                                                                                                        |
| -------------- | -------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `appliance`    | `staging-eu-central-3`           | `<stage>-<region>`. One matcher for everything the appliance ships. On staging it is also on the host's other metrics, since it sits on the metrics writer.   |
| `node`         | `staging/eu-central-3`, `prod/us-east-2` | The box. `FILONE_NODE`, which is the node's path under `nodes/`.                                                                                                                          |
| `region`       | `eu-central-3`, `us-east-2`      | `REGION_LABEL` in `node.env`.                                                                                                                                  |
| `filone_machine` | `a`, `b`                       | The machine within the node that sent it, a letter. Prod runs on machine `a`; staging runs on `a` and `b`, and `b` runs OpenBao, Caddy and Alloy and no apps. Both machines of a node carry the same `node`, so this is what tells their host and container series apart. |
| `service_name` | `appliance-staging-eu-central-3-piri` | `appliance-<stage>-<region>-<service>`. `<service>` is the Compose service name, or `host` for the journal and the host metrics. The Piris `piri-0` to `piri-2` all ship as `piri` and are told apart by `instance`. Two nodes in one stage and region share it and are told apart by `node`. Absent on a container started by hand; select that one by `container`. |

## Logs

Everything the staging appliance ships, host journal and containers together:

```logql
{appliance="staging-eu-central-3"}
```

Piri on prod/us-east-2:

```logql
{service_name="appliance-prod-us-east-2-piri"}
```

Piri on every node, told apart by the `node` label:

```logql
{service_name=~"appliance-.*-piri"}
```

One Piri, by the `instance` its logs and metrics carry, `<node>/piri-<n>`:

```logql
{service_name="appliance-staging-eu-central-3-piri", instance="staging/eu-central-3/piri-1"}
```

Everything an appliance's containers wrote, errors only:

```logql
{node="staging/eu-central-3", container=~"filone-.*"} |= "ERROR"
```

The reconcile timer's own output, which is where a failed deploy is legible:

```logql
{node="staging/eu-central-3", unit="filone-reconcile.service"}
```

The containers a reconcile pass found not running and started, and the Piris an apps deploy left
down because they did not come up healthy:

```logql
{unit="filone-reconcile.service"} |~ "deploying (apps|platform) to start it|did not come up healthy"
```

A pass that leaves a Piri down fails. While that Piri's change is unrecorded every pass retries it
and fails again, so the `reconcile` deploy stamp below goes stale and its alert fires. A Piri that
was only started and then crash-loops or runs unhealthy counts as running, and the next pass
succeeds; Piri's proving alerts and the site's request alerts cover it.

The whole prod/us-east-2 journal, every unit, for a boot or a Docker problem:

```logql
{service_name="appliance-prod-us-east-2-host"}
```

On a node with the [database VPN](runbook/set-up-database-vpn.md), the health check's output: a line each time it moves the
database route to the other tunnel, and an error on every run while both tunnels are down. The
tunnels' own state is alerted on from the AWS side, by infra-central's two VPN tunnel rules, a
warning for one tunnel down and a critical for both. A host whose Alloy ships only the units it lists needs
`filone-vpn-health.service` and `filone-vpn.service` added to that list.

```logql
{node="prod/us-east-2", unit="filone-vpn-health.service"}
```

On a node with the [legacy account database link](runbook/set-up-legacy-db-link.md), Tailscale's own
log, which records a lost connection to the far site and a login that ended. Nothing alerts on the
link itself: `scripts/host/setup-legacy-db-link.sh status` tests it from end to end.

```logql
{service_name="appliance-prod-us-east-2-host", unit="tailscaled.service"}
```

### Caddy

Both nodes ship Caddy's runtime log as JSON: certificate issuance and renewal, TLS cache
maintenance, config loads, the per-request error entries Caddy writes when an upstream fails, and
on prod the Compose healthcheck reading the admin API every fifteen seconds, which is most of prod's
lines. No node has access logs. On prod the stream is the Caddy container's stdout. On staging it is
`/root/storacha/logs/caddy/caddy.log`, which the host Caddy writes and rolls itself.
Staging's machine `b` runs Caddy in a container, behind machine `a`'s. Its stdout and its request
metrics ship under the same `-caddy` service name with `filone_machine="b"`, so a query for
staging's Caddy reads both machines unless it selects one. infra-central's Caddy alerts add the
two machines' series up per site, and a request machine `a` routes to `b` is counted by both.
Most runtime entries name no site, so the staging stream covers every site that Caddy serves,
Guppy's and Curio's included. The per-request error entries do name one, in the `request.host`
field, which `| json` flattens to `request_host`.

Caddy on every node, without the prod healthcheck:

```logql
{service_name=~"appliance-.*-caddy"} | json | logger != "admin.api"
```

Requests to a FilOne site on staging that Caddy could not serve, such as a 502 while Piri restarts:

```logql
{service_name="appliance-staging-eu-central-3-caddy"} | json | logger =~ "http.log.error.*" | request_host =~ "piri-[0-9]+.eu-central-3.staging.fil-forge.com(:443)?"
```

Certificate activity for a FilOne hostname on staging:

```logql
{service_name="appliance-staging-eu-central-3-caddy"} | json | logger =~ "tls.*|http.acme_client" |= "s3.eu-central-3.staging.filonecontent.com"
```

A certificate Caddy failed to obtain or renew. Caddy logs each failed attempt at `error`, with the
site in `identifier`, and retries with a backoff for up to 30 days, so one line is not yet a problem;
[Caddy's certificates](#caddys-certificates) says what is:

```logql
{service_name=~"appliance-.*-caddy"} | json | level="error" | logger =~ "tls.(obtain|renew).*|tls.cache.maintenance" | line_format "{{.identifier}} {{.msg}} {{.error}}"
```

Warnings and errors from Caddy on every node:

```logql
{service_name=~"appliance-.*-caddy"} | json | level =~ "warn|error"
```

### Log labels

| Label            | Example                     | On which streams                                                                                                      |
| ---------------- | --------------------------- | --------------------------------------------------------------------------------------------------------------------- |
| `container`      | `filone-piri-0`             | Container logs. The Docker container name.                                                                            |
| `compose_project`| `filone-apps`               | Container logs on prod. `filone-apps` or `filone-platform`.                                                           |
| `unit`           | `filone-reconcile.service`  | Journal lines. The systemd unit that wrote the line.                                                                  |
| `job`            | `docker`, `journal`         | Prod streams. Staging container logs carry no `job`; its reconcile journal carries the Alloy component name.          |
| `hostname`       | `curio`                     | Staging streams. The host's own label, shared with everything else that Alloy ships.                                 |
| `service`, `stream` | `piri-0`, `stderr`       | Staging container logs. The host's own labels: bare Compose service name and the Docker stream. The staging Caddy log carries `service="caddy"` and the tailed file's path as `filename`, and no `stream`. |
| `detected_level` | `info`                      | Loki, parsed from the line.                                                                                           |

Select by `appliance`, `service_name`, `node`, `container` or `unit`. The others differ between nodes, so a query
built on them works on one node only.

## Metrics

Metric names are the node exporter's `node_*` family, cAdvisor's `container_*` family on staging
and prod,
Caddy's `caddy_http_*` family, `caddy_site_tls_*` ([Caddy's certificates](#caddys-certificates)),
`deploy_last_success_timestamp`, `filone_active_role` on a machine with the active role switched on
([The active role](#the-active-role)),
`filone_appliancectl_*` ([appliancectl](#appliancectl)),
`piri_blob_sync_*` on a standby ([The blob sync](#the-blob-sync)),
`filone_standby_*` on a standby
([Standby readiness](#standby-readiness)),
`openbao_snapshot_last_success_timestamp`, `openbao_seal_token_renew_*` ([The OpenBao seal
token](#the-openbao-seal-token)), `postgres_wal_position_bytes`,
`postgres_databases_size_bytes`, the WAL archive's series on a node that archives ([The Postgres
WAL archive](#the-postgres-wal-archive)), and `zfs_pool_*` on a node with a ZFS pool. Every series carries the four
labels above plus `instance`, which is the node name (`<node>/piri-<n>` on Piri's own and container series,
`<node>/import-service-<n>` on the container series of the import service's replicas, and
`<node>/import-service/<host name>` on their OTLP series), and
`job`, which is `integrations/unix` for the host, `cadvisor` for containers, `caddy` for Caddy and
`forge/piri` for Piri.

staging/eu-central-3 ships every host series twice. The host's own Alloy, which the host owner runs
and FilOne leaves intact, has its own `prometheus.exporter.unix` and ships the same `node_*` series
with `job="integrations/unix"` and `instance="calibnetsp-forge-staging"`. Its metrics writer adds
`appliance` and `filone_machine`, but not `service_name`, `node` or `region`. A query over host
metrics selects FilOne's copy with `service_name=~"appliance-.*-host"` or `node!=""`, as
infra-central's alerts and the Forge Regions dashboard do. Matching on `appliance` or `job` alone
returns both.

Free space on the prod/us-east-2 appliance's filesystems:

```promql
node_filesystem_avail_bytes{node="prod/us-east-2"}
```

Five-minute load across every appliance, one series per node:

```promql
node_load5{service_name=~"appliance-.*-host"}
```

Memory used, as a fraction, per node:

```promql
1 - node_memory_MemAvailable_bytes{job="integrations/unix", node!=""} / node_memory_MemTotal_bytes
```

On `container_*` series, `service_name` and `instance` match the container's logs: every Piri is
`appliance-<stage>-<region>-piri` with `instance` set to `<node>/piri-<n>`, as on its logs and its
OTLP metrics, and every other container has `instance` set to the node name. A query that joins a
container's logs and metrics matches on `service_name`, plus `instance` for a Piri; only the Piris'
logs carry `instance`. infra-central's container alerts have to group by `instance` as well as
`service_name`, or one Piri down while another runs on the same node stays quiet. Staging's cAdvisor series
take these labels once the host's Alloy has the Piri rules in the runbook's staging section; until
then each Piri there ships as `appliance-staging-eu-central-3-piri-<n>` with the node as `instance`.

The first Piri's working set on prod/us-east-2, from cAdvisor:

```promql
container_memory_working_set_bytes{service_name="appliance-prod-us-east-2-piri", instance="prod/us-east-2/piri-0"}
```

Every FilOne container's CPU on staging, one series per container:

```promql
sum by (service_name, instance) (rate(container_cpu_usage_seconds_total{node="staging/eu-central-3", service_name!=""}[5m]))
```

Which container holds the memory on prod/us-east-2, largest first:

```promql
sort_desc(container_memory_working_set_bytes{service_name=~"appliance-prod-us-east-2-.*"})
```

cAdvisor also reports the host's other containers under `job="cadvisor"`. The `service_name`
matcher keeps the appliance's ones. On staging, `appliance` alone is not that filter: it sits on
the metrics writer, so the host's Lotus, Sophon and other series carry it too, and a query for the
appliance's own metrics adds `service_name=~"appliance-.*"`.

### Container metrics on prod/us-east-2

Alloy's `prometheus.exporter.cadvisor` runs inside the Alloy container and is scraped every minute.
It ships these series per Compose container, and drops the rest of cAdvisor's output, including
disk, network and per-process series:

| Metric                                   | Read by                                                    |
| ---------------------------------------- | ---------------------------------------------------------- |
| `container_cpu_usage_seconds_total`      | "Appliance container is not running", CPU capacity alert, forge-regions Containers panel |
| `container_memory_working_set_bytes`     | Memory capacity alert                                       |
| `container_spec_memory_limit_bytes`      | Memory capacity alert                                       |
| `container_spec_cpu_quota`, `container_spec_cpu_period` | CPU capacity alert                           |
| `container_oom_events_total`             | OOM kills of a process the container survives              |
| `container_cpu_cfs_periods_total`, `container_cpu_cfs_throttled_periods_total`, `container_cpu_cfs_throttled_seconds_total` | Whether the kernel throttled a container at its CPU limit |

The three `container_cpu_cfs_*` counters come only for a container with a CPU limit, one series of
each. On 2026-12-18 that was four containers on prod/us-east-2 (Ingot, Piri, Postgres and OpenBao)
and OpenBao on staging's machine B, so about fifteen series. Staging's machine A already ships them
from the host's own cAdvisor. The kernel enforces a limit over 100ms periods, so a container whose
usage averages below its limit can still be throttled in bursts; usage alone does not show that.
The share of periods in which each container was throttled:

```promql
sum by (service_name, instance) (rate(container_cpu_cfs_throttled_periods_total{job="cadvisor"}[5m]))
  / sum by (service_name, instance) (rate(container_cpu_cfs_periods_total{job="cadvisor"}[5m]))
```

And the time it spent throttled, in seconds per second:

```promql
sum by (service_name, instance) (rate(container_cpu_cfs_throttled_seconds_total{job="cadvisor"}[5m]))
```

`container_start_time_seconds` is not shipped. The cAdvisor in Alloy v1.18.1 (0.54.1) reports
Docker's creation time there, which a restart in place leaves unchanged; reporting the start time
arrived in cAdvisor 0.57.0.

The scrape's `up` goes on too, with `job="cadvisor"` and `instance="prod/us-east-2"`, for the
alert on the cAdvisor scrape's health.

cAdvisor needs three things from `compose.yml` that the rest of Alloy does not:

- **`cgroup: host`** gives the container the host's cgroup namespace. In Docker's default private
  namespace, `/sys/fs/cgroup` holds Alloy's own cgroup alone, and cAdvisor sees no other container.
- **`/var/lib/docker` and `/run/containerd`**, read-only, let cAdvisor find each
  container's writable layer, which it does before it reports a container at all. Docker's overlay2
  driver keeps that under `/var/lib/docker`; the containerd image store answers over
  `/run/containerd/containerd.sock`. With neither, the only `container_*` series left is the root
  cgroup, which the relabel drops. The mount is the directory because containerd creates a new
  socket file each time it restarts. A mount of the file keeps the old one, cAdvisor's dials are
  refused, and it stops recognising new containers while it goes on reporting the ones it already
  knew. The next deploy then fires "Appliance container is not running" for a container that is
  running, and Alloy logs `unable to create containerd client` once a minute.
- **`/dev/kmsg` and `CAP_SYSLOG`** let cAdvisor read OOM kills from the kernel log. Ubuntu sets
  `kernel.dmesg_restrict`, so the device alone is not enough. Without them Alloy logs
  `Could not configure a source for OOM detection` and `container_oom_events_total` stays at 0.

`container_oom_events_total` counts a kill only while the container that took it keeps running,
such as a Postgres backend killed under a Postgres that stays up. cAdvisor keeps the count on its
record of the cgroup, and a container whose main process is killed restarts with a new cgroup, so
that count is gone before the next scrape. The new cgroup starts its CPU counter from zero, so a
restart in place, for an OOM kill or any other reason, shows as a reset of
`container_cpu_usage_seconds_total`. A redeploy creates a new container and a new series instead,
so it does not count:

```promql
resets(container_cpu_usage_seconds_total{service_name=~"appliance-prod-us-east-2-.*"}[1h]) > 0
```

The kernel's `Memory cgroup out of memory` line in the host journal says whether the restart was an
OOM kill:

```logql
{service_name="appliance-prod-us-east-2-host", job="journal"} |= "out of memory"
```

The containerd socket, like the Docker socket Alloy already has, gives whoever controls the Alloy
process control of the host's containers.

On the host, the exporter's own output says whether containers are recognised. Alloy publishes no
port, so read it through Caddy, which shares its network:

```sh
docker exec filone-platform-caddy-1 wget -qO- \
  http://alloy:12345/api/v0/component/prometheus.exporter.cadvisor.containers/metrics \
  | grep '^container_memory_working_set_bytes'
```

A series per container with `name="filone-..."` and a `container_label_com_docker_compose_service`
label means cAdvisor works. Only `id="/"` means it did not recognise the containers: check
`docker info --format '{{.Driver}}'` against the two mounts above and
`docker logs filone-platform-alloy-1 2>&1 | grep -iE 'cadvisor|oom detection|factory'`.

### Caddy requests

Caddy records every request it serves. The counters and histograms carry `server`, `handler`,
`method` and `code`, plus `host`, which is the site the request was for. `caddy_http_requests_total`
has no `code` label, so a status-code query reads the histogram's count instead.

| Label     | Example                                | Meaning                                                                                                              |
| --------- | -------------------------------------- | -------------------------------------------------------------------------------------------------------------------- |
| `host`    | `piri-0.us-east-2.fil-forge.com`       | The hostname the request was for. On prod any other name is counted under `_other`. On staging the host Caddy is 2.9.1, which records every name it sees, and the scrape keeps only the appliance's. |
| `handler` | `reverse_proxy`, `file_server`         | The handler that produced the response. `file_server` is the node status document; the rest is proxied to Piri or Ingot. |
| `server`  | `public`                               | The listener. On prod, `public` is :443 and `remaining_auto_https_redirects` is the :80 redirect Caddy adds itself.  |
| `code`    | `502`                                  | The response status. A 502 is Caddy failing to reach the upstream; a 500 came from Piri or Ingot itself.             |

The prod/us-east-2 appliance's 5xx responses as a share of everything it served, over five minutes:

```promql
sum(rate(caddy_http_request_duration_seconds_count{appliance="prod-us-east-2", code=~"5.."}[5m]))
/
sum(rate(caddy_http_request_duration_seconds_count{appliance="prod-us-east-2"}[5m]))
```

The same split by site, so Piri and Ingot each get a line:

```promql
sum by (host) (rate(caddy_http_request_duration_seconds_count{appliance="prod-us-east-2", code=~"5.."}[5m]))
/
sum by (host) (rate(caddy_http_request_duration_seconds_count{appliance="prod-us-east-2"}[5m]))
```

5xx responses per second, by status code and handler, which separates a proxy that cannot reach
its upstream from an upstream returning errors:

```promql
sum by (appliance, host, handler, code) (rate(caddy_http_request_duration_seconds_count{service_name=~"appliance-.*-caddy", code=~"5.."}[5m]))
```

On staging, Caddy belongs to the host and serves sites that are not the appliance's. The host's
Alloy ships only the series for the appliance's four hostnames, plus Caddy's own process series,
which carry no `host`, all under `service_name="appliance-staging-eu-central-3-caddy"`:

```promql
sum by (host) (rate(caddy_http_request_duration_seconds_count{node="staging/eu-central-3", host=~"piri-[0-9]+.eu-central-3.staging.fil-forge.com|s3.eu-central-3.staging.filonecontent.com", code=~"5.."}[5m]))
/
sum by (host) (rate(caddy_http_request_duration_seconds_count{node="staging/eu-central-3", host=~"piri-[0-9]+.eu-central-3.staging.fil-forge.com|s3.eu-central-3.staging.filonecontent.com"}[5m]))
```

### Caddy's certificates

Caddy gets and renews the certificate of each site itself, over ACME. If it cannot, it keeps
serving the old certificate until that expires, so nothing else on this page shows the failure
until clients start to get TLS errors. `scripts/host/report-caddy-certs.sh` writes three families to
`caddy_certs.prom` in the textfile collector every fifteen minutes, from
`filone-caddy-certs.timer`, which the [runbook](RUNBOOK.md) enables on each machine that runs Caddy:

| Metric | Value |
|---|---|
| `caddy_site_tls_probe_success{host}` | 1 when Caddy answered a handshake for the host with a certificate that names it, else 0 |
| `caddy_site_tls_not_before_timestamp_seconds{host}` | when the certificate Caddy served became valid, as Unix time |
| `caddy_site_tls_not_after_timestamp_seconds{host}` | when it expires, as Unix time |

The script reads the certificate Caddy serves, by connecting to Caddy's own listener on the
machine's loopback with each site as the server name, so it sees what a client of that machine
would, including on a machine whose public ports are closed to everything but its peer. It does not
verify the chain. The hosts are the `https://<host> {` blocks of the checkout's Caddy configuration for the
machine, `platform/config/caddy/Caddyfile`, or `host-caddy.caddy` where `node.conf` sets
`FILONE_HOST_CADDY=true`. A machine with neither file gets no `caddy_certs.prom`. A failed handshake
is `caddy_site_tls_probe_success 0` and no dates, and the run still succeeds. Alloy adds the
`filone_machine` label.

On staging's machine `a`, the file lists only the sites in `host-caddy.caddy`, so it leaves out Guppy's and
Curio's, which the same host Caddy serves and which are not FilOne's to page about.

Staging's machine `b` runs Caddy in the platform project, so it reads the node's `Caddyfile`, the
same seven sites as machine `a`'s. Its Caddy gets certificates only through the HTTP-01 challenges
`a` forwards to it. Until the first is issued, the report says `caddy_site_tls_probe_success 0` for
each site, with no dates, and "Caddy does not serve a certificate for a site" fires after its 30
minutes. The probe to `127.0.0.1:443` is not affected by the peer firewall, which drops only
forwarded connections from addresses that are not peers.

Caddy starts renewing a certificate when a third of its lifetime is left, which is about 30 days
for a 90-day certificate. CertMagic, the library Caddy uses, sets that as
`DefaultRenewalWindowRatio = 1.0 / 3.0` and checks every ten minutes (`DefaultRenewCheckInterval`),
both in [`maintain.go`](https://github.com/caddyserver/certmagic/blob/master/maintain.go). Its
`certNeedsRenewal` in
[`certificates.go`](https://github.com/caddyserver/certmagic/blob/master/certificates.go) renews on
the time the CA's ACME Renewal Information selects, if the CA offers any, and otherwise, or as a
backstop, once the ratio is reached, so renewal never starts later than the ratio says. After a
failure Caddy retries
[with at most a day between attempts and for up to 30
days](https://github.com/caddyserver/website/blob/master/src/docs/markdown/automatic-https.md).
Those are the `master` branches, not the release the platform's `CADDY_IMAGE` pins, and the
host Caddy on staging is another release again.

A certificate with a quarter of its lifetime left, 22.5 days of 90, is a twelfth of its lifetime
past the point where Caddy should have started renewing it, which is 7.5 days of 90, with a retry
at least daily meanwhile. A healthy renewal happens within minutes of that point, so the margin
keeps the alert quiet for those, and still leaves three weeks to act. It uses a fraction of the
certificate's own lifetime and not a day count, so it stays right if the CA's certificates get
shorter:

```promql
caddy_site_tls_not_after_timestamp_seconds - time()
  < 0.25 * (caddy_site_tls_not_after_timestamp_seconds - caddy_site_tls_not_before_timestamp_seconds)
```

A site Caddy does not serve a certificate for, which is a first issuance that has not worked, a
Caddy that is down, or a certificate that does not name the site:

```promql
caddy_site_tls_probe_success == 0
```

When the report stops, its last file stays in place and the series with it, so its age is the
signal, as for the import service's certificates:

```promql
time() - node_textfile_mtime_seconds{file=~".*/caddy_certs[.]prom"} > 60 * 60
```

Each run logs to the journal of `filone-caddy-certs.service`, including each site it could not read.
Prod ships that journal to Loki; staging does not, so there read it on the machine with `journalctl`:

```logql
{node="prod/us-east-2", unit="filone-caddy-certs.service"}
```

There is no alert on Caddy's own ACME error lines. Each failed attempt logs one, and Caddy's
documentation has it retry within moments and then over days, so most of those lines come from
renewals that fix themselves. A rule on them would page for those, where the expiry alert waits
until a renewal has been failing for a week and still leaves three weeks to act. On
staging the host Caddy's log is also every other site on that host, Guppy's and Curio's, whose
failures are not FilOne's to page about. When the alert does fire, the query under
[Caddy](#caddy) shows why.

### Piri

Piri pushes its metrics over OTLP/HTTP to Alloy on port 4318: on prod to the platform Alloy at
`alloy:4318` on the filone network, on staging to the host's Alloy at `host.docker.internal:4318`.
The `[telemetry]` section of Piri's base config sets the address. Alloy converts the metrics to Prometheus
series under `job="forge/piri"` and `service_name="appliance-<stage>-<region>-piri"`, with
`instance` set to `<node>/piri-<n>`, the `service.instance.id` each Piri reports from
`OTEL_RESOURCE_ATTRIBUTES`. A Piri image older than fil-forge/piri#173 ignores that variable and
reports its DID instead. The conversion builds `job` from
Piri's `service.namespace` and `service.name`: every Forge service reports
`service.namespace="forge"`, so `job=~"forge/.+"` selects all of them.

The conversion keeps each metric's own attributes as labels, but not Piri's resource attributes.
Those land on one `target_info` series per Piri, which is where its version is read from:

```promql
target_info{job="forge/piri"}
```

Everything Piri ships on one node:

```promql
{service_name="appliance-staging-eu-central-3-piri"}
```

A Piri that stops pushing leaves no `up` series to go to zero, since nothing scrapes it. Its absence
is the signal, one query per Piri:

```promql
absent(target_info{job="forge/piri", instance="staging/eu-central-3/piri-1"})
```

Chain RPC failures Piri cannot get past, such as Chain.Love answering 403 to a revoked token,
crash-loop it, and they show up as this absence. The runbook's "Piri crash-loops on the chain
endpoint" entry covers the response. Rate limits and dropped WebSockets that Piri survives have no
signal yet.

A Piri with no config that something other than `provision-apps.sh` started crash-loops the same
way. Its entrypoint runs `piri init` with `--require-existing-proof-set`, which stops init from
creating a proof set, and it says so before init runs:

```logql
{service_name=~"appliance-.*-piri"} |= "allow-new-proof-set"
```

The same query finds each first init `provision-apps.sh` allowed, and each leftover marker the
entrypoint deleted. Step 6 of the runbook, "Onboarding, then the apps", says what to run.

### Ingot

Ingot pushes its metrics to the same Alloy receiver as Piri, at the `OTEL_EXPORTER_OTLP_ENDPOINT`
each stage's `apps/compose.yml` sets for it. It pushes every minute, the OpenTelemetry SDK's
default, since nothing sets `OTEL_METRIC_EXPORT_INTERVAL`. The series arrive under
`job="forge/ingot"` and `service_name="appliance-<stage>-<region>-ingot"`, converted as Piri's are.
The metrics table in the [local disk section of Ingot's
README](https://github.com/fil-forge/ingot#local-disk) lists its local disk metrics, under their
OpenTelemetry names; in Prometheus the dots become underscores. The query below lists everything
Ingot ships.

Every metric Ingot ships, per node:

```promql
count by (__name__, node) ({job="forge/ingot"})
```

As with Piri, an Ingot that stops pushing shows as an absence:

```promql
absent(target_info{job="forge/ingot", node="staging/eu-central-3"})
```

Ingot streams Swarf's revocation firehose to drop revoked keys from its authorization caches, and
logs `revocation: record processed` for each revocation. It logs `revocation: stream error` only
when it cannot connect at all, such as at startup with Swarf down. Once connected, the Swarf client
reconnects a dropped stream without reporting it, so an outage that starts later leaves no error.
While the stream is down, policy changes and key deletions do not reach the node, and a revoked key
keeps working until its cache entry expires.

The signal is Hilt publishing revocations while Ingot processes none. Hilt logs
`published revocation` for each one, under the `aws_log_group` of its stage
(`/forge-central/staging/hilt`). The firehose is shared, so every Ingot on the stage processes every
record, including ones Hilt did not publish, and the two counts are not equal. The query returns
Hilt's count only when the node processed nothing in the same window:

```logql
sum(count_over_time({aws_log_group="/forge-central/staging/hilt"} |= "published revocation" [15m]))
  unless on()
sum(count_over_time({service_name="appliance-staging-eu-central-3-ingot"} |= "revocation: record processed" [15m]))
```

Both stages set Ingot's `encryption.allow_none`, which lets a bucket's default encryption be
`none`, so its objects are stored as received. Ingot ships no metric for that mode. The signal is
the end-to-end test (`scripts/ci/e2e-test.sh`), which sets a bucket to `none`, reads the setting
back, and checks that an object there reports no `x-amz-server-side-encryption` while an object in
an ordinary bucket reports AES256, and that it reads back unchanged. A failure posts to
`filone-alerts` like any other end-to-end failure, so it needs no alert of its own in
fil-forge/infra-central. The test runs on staging only, so on prod check by hand as the runbook's
"Run the end-to-end test by hand" describes: `aws s3api get-bucket-encryption` answers `none`, and
`aws s3api head-object` on an object written since shows no `ServerSideEncryption`.

### Bucket Intelligence

On staging, `rag-engine` and `rag-embed` (the embedding model it calls) ship container logs and
cAdvisor metrics like the other containers, under `service_name="appliance-staging-eu-central-3-rag-engine"`
and `-rag-embed`. Neither is on the storage path: when they are down, Bucket Intelligence fails in
Forge regions and Piri and Ingot keep serving. The apps deploy hands them to `deploy-rag.sh` after
it has recorded the Piris and Ingot as deployed and moved the `apps` deploy stamp. When the two fail
to deploy or to come up healthy, `deploy-rag.sh` logs a warning to the reconcile journal, and every
reconcile pass retries them on their own, without touching Piri or Ingot, until they come up. The
`apps` stamp does not cover them, so the warning below is the signal. The engine logs one JSON line
per failed request or sync at level `error`. Its requests go through the host Caddy under `/_rag/`
on Ingot's hostname, so Caddy's request metrics count them with Ingot's.

```logql
{service_name="appliance-staging-eu-central-3-rag-engine"} | json | level="error"
```

A deploy that left the engine undeployed or unhealthy:

```logql
{node="staging/eu-central-3", unit="filone-reconcile.service"} |= "WARNING: Bucket Intelligence"
```

infra-central's "Appliance container is not running" alert fires when `rag-engine` or `rag-embed`
stops, as it does for every appliance container. Nothing alerts on an engine that runs but fails
requests, or that a deploy never started or left unhealthy; the two queries above cover those. Add alerts for them
before the engine runs on a node that serves customers.

### The compatibility server

On prod/us-east-2, the IST-1 compatibility server's three containers ship their logs and cAdvisor
metrics like the other containers, under `service_name="appliance-prod-us-east-2-compat-server"`,
`...-compat-pgbouncer` and `...-compat-ledger-pgbouncer`. Each shard's lines carry the prefix
`so-shard-NN <process>: `. While the project is switched on, infra-central's "Appliance container
is not running" alert covers all three. A deploy that fails, a drain that fails included, logs a
warning to the reconcile journal and is retried on the next pass:

```logql
{node="prod/us-east-2", unit="filone-reconcile.service"} |= "WARNING: the compatibility server"
```

A successful deploy stamps `deploy_last_success_timestamp{project="compat"}`; switching the project
off removes the stamp. Nothing yet alerts on a shard that runs and fails its commits, or on the
data volume filling. [Set up the compatibility server](runbook/set-up-compat-server.md) covers its
settings and deploys.

### The import service

On prod/us-east-2, `import-service` ships its container logs and cAdvisor metrics like the other
containers, under `service_name="appliance-prod-us-east-2-import-service"`. It is not on Piri's or
Ingot's path: when it is down, imports stop and Piri and Ingot keep serving. The apps deploy hands
it to `deploy-import.sh` after it has recorded the Piris and Ingot as deployed. While any of its
settings is a placeholder, that script logs which ones, starts nothing, removes a container an
earlier deploy left and records no retry. Removing that container fires the "Appliance container
is not running" alert below for `import-service`, which stays on until it is silenced or the
service is deployed again. When the service fails to deploy or to come up healthy, it logs a
warning to the reconcile journal, and every reconcile pass retries it on its own until it comes
up. The `apps` stamp does not cover it, so the warning is the signal:

```logql
{node="prod/us-east-2", unit="filone-reconcile.service"} |= "WARNING: the import service"
```

infra-central's "Appliance container is not running" alert fires when `import-service` stops, as
it does for every appliance container. Nothing alerts on a service that runs and fails its imports.
Once the service has a container, or has once come up healthy, every reconcile pass applies its
firewall table, which puts back a table that went missing or was flushed, or whose client set was
changed by hand; a pass that cannot apply it logs `WARNING: the import service's firewall`, which
the query above matches. When that pass also finds no table loaded, it stops the service, so the "Appliance container is not running"
alert fires, and the next pass's deploy loads the table before it starts the service again. A pass
that cannot stop it, or cannot leave the retry marker after stopping it, fails, and the reconcile
deadman goes stale. `scripts/host/import-firewall.sh status` says what the loaded table's client set admits, and exits non-zero when the table is gone
or has lost its drop rule, or its client set differs from the list, or the list has not been
applied. Add an alert on that warning, and one for failing imports, before the service takes production
imports.
[Set up the import service](runbook/set-up-import-service.md) covers its settings, deploy and
checks.

With `IMPORT_SERVICE_REPLICAS` set, the service runs as that many replicas,
`filone-apps-import-service-<n>`, behind `filone-import-lb` with `filone-import-pgbouncer` in front
of the ledger. The replicas share `service_name="appliance-prod-us-east-2-import-service"` and are
told apart by `instance`, `<node>/import-service-<n>`, on their logs and container series, as the
Piris are. The load balancer and PgBouncer ship under their own `service_name`s,
`appliance-prod-us-east-2-import-lb` and `appliance-prod-us-east-2-import-pgbouncer`, and the
container alert covers all three. A replica that `deploy-import.sh` found unhealthy and restarted,
on an apps deploy or a retry, shows in the reconcile journal:

```logql
{node="prod/us-east-2", unit="filone-reconcile.service"} |= "is unhealthy; restarting it alone"
```

The load balancer logs every replica it takes out of service or back, after three missed or two
answered health checks:

```logql
{service_name="appliance-prod-us-east-2-import-lb"} |~ "Server replicas/replica[0-9]+ is (DOWN|UP)"
```

PgBouncer logs errors only, such as a refused login or a ledger it cannot reach:

```logql
{service_name="appliance-prod-us-east-2-import-pgbouncer"} |~ "ERROR|WARNING"
```

The service also pushes its own metrics over OTLP to the node's Alloy, every minute, at the
`OTEL_EXPORTER_OTLP_ENDPOINT` prod/us-east-2's `apps/compose.yml` sets. Compose names it
`import-service` in the `forge` namespace, so the series arrive under `job="forge/import-service"`
and `service_name="appliance-prod-us-east-2-import-service"`, the same `service_name` as its logs.
With replicas, each pushes its own series, told apart by `service.instance.id`,
`<node>/import-service/<host name>`, which arrives as `instance`, so a query of the service's
totals sums over it, as the ones below do. A recreated replica starts new series under a new host
name; `increase()` and `rate()` read across the change. As one process, the service's series carry
the node name as `instance`.
They are the stage timings the capture clients send with their imports, the service's own imports
and read-backs, and the read guard's per-node summaries. No account id is ever a label. In
Prometheus the dots become underscores and the converter adds the unit and `_total` suffixes:
`ist1.stage.bytes` arrives as `ist1_stage_bytes_total`.

| Metric                                                  | Type    | Labels                                   | Meaning                                                                                                    |
| ------------------------------------------------------- | ------- | ---------------------------------------- | ---------------------------------------------------------------------------------------------------------- |
| `ist1.stage.bytes`                                      | counter | `client`, `stage`, `node` (fetch only)   | Bytes a stage moved. `stage` is `fetch`, `build`, `upload`, `import` or `read-back`                        |
| `ist1.stage.seconds`                                    | counter | `client`, `stage`, `node` (fetch only)   | Seconds the stage spent moving them. A stage's throughput is the rate of its bytes over its seconds' rate  |
| `ist1.stage.packs`                                      | counter | `client`, `stage` (`upload`, `import`)   | Packs a client uploaded or the service imported                                                            |
| `ist1.node.read.bytes`                                  | counter | `client`, `node`                         | Bytes the client's read guard saw a source node send                                                       |
| `ist1.node.read.pauses`                                 | counter | `client`, `node`                         | Times the read guard paused a source node's stream                                                         |
| `ist1.node.read.rate.mean`, `ist1.node.read.rate.peak`  | gauge   | `client`, `node`                         | A source node's mean and peak read rate, bytes per second, over the last summary's minute                  |
| `ist1.node.load.peak`, `ist1.node.iowait.peak`          | gauge   | `client`, `node`                         | A source node's highest 1-minute load average and iowait percentage over the last summary's minute         |

`client` is the capture client's certificate common name, and `node` the source node it read. A
gauge is sent only after a summary sets it, so a node no client reads any more goes stale.

Everything the service ships:

```promql
count by (__name__) ({job="forge/import-service"})
```

Each stage's throughput in bytes per second, per client:

```promql
sum by (client, stage) (rate(ist1_stage_bytes_total{job="forge/import-service"}[15m]))
  / sum by (client, stage) (rate(ist1_stage_seconds_total{job="forge/import-service"}[15m]))
```

Read guard pauses per source node in the last hour:

```promql
sum by (node) (increase(ist1_node_read_pauses_total{job="forge/import-service"}[1h]))
```

A running service that stops pushing shows as an absence:

```promql
absent(target_info{job="forge/import-service", node="prod/us-east-2"})
```

Nothing alerts on these metrics and no dashboard reads them yet. They report capture progress and
the load on the source nodes; the service's health is covered by the container alert and the
reconcile warning above.

### The import service's certificates

`import_tls_not_after_timestamp` is the Unix time each certificate of the import service's mutual
TLS expires. `scripts/host/report-import-certs.sh` writes it to `import_certs.prom` in the textfile
collector every fifteen minutes, from `filone-import-certs.timer`, which the [import service's
runbook](runbook/set-up-import-service.md) enables. A node without the import service gets no file.

| `cert` | `name` | Read from |
|---|---|---|
| `ca` | each CA's common name | `client-ca.pem`, the bundle `deploy-import.sh` renders and the service trusts. While a CA switch has both CAs in it, each has a series |
| `server` | `import-service` | `server.pem`, the service's own certificate as rendered |
| `client` | each name in `IMPORT_SERVICE_ALLOWED_CLIENTS` | OpenBao's `import-pki` engine, read with the host token: the newest unrevoked certificate it signed for that name, by notBefore |

A rendered file that is missing, as after a reboot until the import service is deployed again,
leaves its series out. Until the `import-pki` engine is mounted, the client series are left out and
the run still succeeds. Once it is mounted, a host token the host policy does not let list it fails
the run, as an unreachable OpenBao does. A box certificate that engine
did not sign, such as one from the CA it replaces, has no series, and nor does an allow-listed
name with no certificate there. Two certificates with the same `cert` and `name` report the
earlier expiry.

A certificate that expires within 30 days:

```promql
import_tls_not_after_timestamp - time() < 30 * 86400
```

When OpenBao cannot be read, the run fails and leaves the last report in place, so its age keeps
growing:

```promql
time() - node_textfile_mtime_seconds{file="/metrics/import_certs.prom"} > 60 * 60
```

A node whose timer was never enabled, or whose first run failed, has no file to grow old. A node
that runs the import service but sends no report:

```promql
count by (node) (target_info{job="forge/import-service"})
  unless on (node) count by (node) (node_textfile_mtime_seconds{file="/metrics/import_certs.prom"})
```

Each run logs to the journal of `filone-import-certs.service`, including why it left a series out:

```logql
{node="prod/us-east-2", unit="filone-import-certs.service"}
```

### The deploy stamp

`deploy_last_success_timestamp` is the Unix time of the last successful pass of each project, with
a `project` label of `apps`, `platform` or `reconcile`. `reconcile` moves on every pass, whether
anything deployed or not; `apps` and `platform` move only when that project deployed. The timer
runs every five minutes, so a `reconcile` stamp older than fifteen minutes means the node has
stopped reconciling:

```promql
time() - deploy_last_success_timestamp{project="reconcile"} > 15 * 60
```

When each project last deployed, per node:

```promql
deploy_last_success_timestamp{project=~"apps|platform"}
```

Until staging's move to PostgreSQL 18 is done, a staging platform deploy that refuses with
`Postgres moves to the PostgreSQL 18 cluster` is waiting for the app reset in the runbook's "Move
staging's Postgres to PostgreSQL 18", and the `reconcile` stamp goes stale until then. The Alpine
cluster keeps serving meanwhile. The line goes with the guard, a week after the move:

```logql
{node="staging/eu-central-3", unit="filone-reconcile.service"} |= "Postgres moves to the PostgreSQL 18 cluster"
```

### Pinned images

Each reconcile pass writes `pinned_images.prom`, from `stamp_pinned_images` in
`scripts/host/lib/pinned-images.sh`, with one series for each running container of the
compatibility server (every service of the `compat` unit) and of the import service (`import-service`,
`import-lb` and `import-pgbouncer` in the `apps` unit). `FILONE_PINNED_IMAGES_SCOPE` names them; a
node that runs none of them, as staging, writes the file with no series.

| Metric | Value |
|---|---|
| `compose_container_pin_match{project, service, container}` | 1 when the container's image carries the digest its unit pins for its service, else 0 |

The pins are the ones the unit was last deployed from, read at the revision in
`state/revisions/<unit>`, as `scripts/ci/smoke-test.sh` reads them, so a pin merged and not yet
deployed is no mismatch. A unit with no recorded revision is compared with the checkout. The pass
writes it before it updates the checkout, under the deploy lock, so it never reads a deploy halfway
through. A 0 is a container left on another image: a manual pull, a deploy that recreated some
containers and failed, or the import service's deploy, which only warns when it fails.

A container in scope whose unit pins no digest for it has no series, and the pass logs why: a tag
pin, an unset image variable, or a compose project with no directory under the node. When Docker
fails or does not answer within 20 seconds, the pass warns and removes the file, so the series
stop; the pass itself goes on.

Every container in scope on another image than its pin:

```promql
compose_container_pin_match == 0
```

The digests each mismatch runs and the unit pins, and the containers it could not compare:

```logql
{unit="filone-reconcile.service"} |~ "the [a-z0-9_-]+ unit pins|not compared;"
```

### The active role

`filone_active_role` is 1 on the machine that holds the node's active role and runs the apps, and 0
on a machine that does not. The claim writes 1 once it has opened the apps gate, the release writes
0 once it has stopped the apps, and every reconcile pass writes it from whether
`filone-active.target` runs. A release that cannot write it, as at a shutdown without the control
volume, warns and goes on. Only a machine whose `/etc/fil-one/node.conf` sets
`FILONE_ACTIVE_ROLE=true` publishes it
([docs/decisions/2026-12-active-role.md](decisions/2026-12-active-role.md)). A node with the switch
on should have exactly one machine at 1. None means nothing serves S3; two means both may run the
apps:

```promql
sum by (node) (filone_active_role) != 1
```

Which machine holds it:

```promql
filone_active_role == 1
```

A machine at 0 has its apps stopped on purpose, so "Appliance container is not running" has to
leave out the apps containers of a machine at 0. That rule change, and an alert on the query above,
are in fil-forge/infra-central.

### appliancectl

Every reconcile pass installs the latest [appliancectl](appliancectl.md) built from `main` and writes
three gauges. `filone_appliancectl_info` is always 1 and names the commit the installed one was built
from in its `commit` label, `none` before the first install.
`filone_appliancectl_last_check_timestamp` is the Unix time this machine last had the latest build, and
0 before the first time. It moves on every pass that finds nothing newer or installs what it finds, so
an old one means the machine may run an old binary:

```promql
time() - filone_appliancectl_last_check_timestamp > 3600
```

`filone_appliancectl_refused` says why. It is 1 when the image under the `main` tag could not be
verified as built from `main`, and 0 when the last image the machine looked at was fine, which leaves
the registry not answering. A pass that cannot reach the registry keeps the last value.

```promql
min_over_time(filone_appliancectl_refused[30m]) == 1
```

One machine at 1 usually cannot reach Sigstore. All of them at 1 means that something other than the
publish workflow moved the tag, or that Sigstore is down. The log below has cosign's reason: `no
signatures found` or `no matching CertificateIdentity` is the first, a connection error the second.
[What a machine trusts](appliancectl.md#what-a-machine-trusts) has what is checked.

Which build each node runs. More than one commit is normal for the few minutes after a merge:

```promql
count by (commit, node) (filone_appliancectl_info)
```

The pass logs why a check failed:

```logql
{unit="filone-reconcile.service"} |~ "appliancectl|signatures|CertificateIdentity|sigstore"
```

None of these shows a publish workflow that failed, since the machines then agree on the build before.
GitHub reports that one. Alerts on the first two queries belong in fil-forge/infra-central.

### The OpenBao snapshot stamp

`openbao_snapshot_last_success_timestamp` is the Unix time of the last OpenBao raft snapshot that
reached the backup bucket. `scripts/host/snapshot-openbao.sh` writes it to the textfile collector
after each upload, so it ships the way the deploy stamp does, with no Alloy change on either node.
It exists only on a node that takes backups, from its first successful snapshot on.
infra-central's stale-snapshot alert expects it from every appliance in a stage that takes backups,
so one that reconciles without reporting it fires the alert as well.

On a node whose machines share an OpenBao store, only the machine that leads reports it. The alert
takes the oldest stamp of the node, so a reconcile pass on a non-voter removes the stamp left from
when it led, and the pass that enables the new leader's timer starts a snapshot, which writes its
stamp. A leader that lacks a usable backup key logs a warning on every pass:

```logql
{unit="filone-reconcile.service"} |= "leads and cannot take a snapshot"
```

The timer fires daily with up to 30 minutes of random delay, and a write to OpenBao starts an extra
run. A failed run is retried on the next reconcile pass, so a stamp older than 26 hours means every
run for a day has failed, or none has started:

```promql
time() - openbao_snapshot_last_success_timestamp > 26 * 3600
```

Every run, the timer's and the ones a write starts, logs to the journal of
`filone-openbao-snapshot.service`. Prod ships it with the rest of its journal. Staging's host Alloy
gives it its own journal source, which the staging section of the [runbook](RUNBOOK.md) lists, so
it carries the `-host` service name with the unit on the `unit` label, as on prod:

```logql
{service_name="appliance-staging-eu-central-3-host", unit="filone-openbao-snapshot.service"}
```

### The OpenBao peer link

On a node whose machines each run OpenBao, joined into one Raft cluster over the peer link that
`scripts/host/lib/openbao.sh` describes, `scripts/host/report-openbao-peer.sh` writes three
families to `openbao_peer.prom` in the textfile collector every five minutes, from
`filone-openbao-peer.timer`. Each machine reports its own view, and Alloy adds its
`filone_machine` label. A machine off the link gets no file.

| Metric | Value |
|---|---|
| `openbao_peer_tls_not_after_timestamp_seconds` | when the machine's own peer certificate, in `openbao-tls/openbao.crt` on the control volume, expires, as Unix time |
| `openbao_peer_pin_match{peer}` | 1 when the peer's API port, 8210, serves the certificate committed as `nodes/<node>/machines/<peer>/openbao.crt`, else 0. A peer with no committed certificate, or one that does not answer within ten seconds, counts as 0 |
| `openbao_raft_voters` | the voters in the Raft configuration the machine's OpenBao holds, read with the host token |

The machine that runs the apps is the node's only voter, so any other count means a machine
joined as a voter or the leader was removed. A pin that does not match means a joining machine
would refuse the peer, and a client a standby redirects there would too; replication between
machines already joined goes on, on OpenBao's own cluster certificates. When OpenBao cannot be
read, the run leaves `openbao_raft_voters` out, writes the rest and fails. A machine with no peer
on the link yet reports no `openbao_peer_pin_match`.
[Rotate a machine's OpenBao peer certificate](runbook/rotate-openbao-peer-certificate.md) says what
to do about either alert below.

A certificate that expires within 30 days:

```promql
openbao_peer_tls_not_after_timestamp_seconds - time() < 30 * 86400
```

A peer that does not serve its pin, and a node whose voter count is wrong:

```promql
openbao_peer_pin_match == 0
openbao_raft_voters != 1
```

Each run logs to the journal of `filone-openbao-peer.service`, and the firewall table's load at
boot to that of `filone-openbao-firewall.service`. Staging's machine a ships both with the
`-host` service name, through the journal sources the [runbook](RUNBOOK.md) lists:

```logql
{service_name="appliance-staging-eu-central-3-host", unit=~"filone-openbao-(peer|firewall).service"}
```

### The blob sync

On a node of two machines whose Piris keep their blobs on local disk, the machine that does not run
the apps pulls them from the other, from `filone-blob-sync.timer`, ten seconds after each pass
ends. [Sync the Piri blobs to the standby](runbook/sync-piri-blobs.md) says how it works. Every
pass writes `piri_blob_sync.prom` to the textfile collector. A machine that runs the apps, or that
gave up the role and still holds the node's blobs, removes its file, so only a copy has these series.

| Metric | Value |
|---|---|
| `piri_blob_sync_complete_until_timestamp_seconds` | the start of the machine's last pass that succeeded, as Unix time: its copy holds every blob older than that. Missing while the copy is seeding |
| `piri_blob_sync_seeding` | 1 while the machine's copy has never been complete, or is being built again; else 0. Written before the first transfer starts, which can take hours |
| `piri_blob_sync_last_pass_timestamp_seconds` | when the last pass ended, successful or not |
| `piri_blob_sync_last_pass_exit_code` | rsync's exit status in the last pass: 0 and 24 are success, -1 is a pass that copied nothing, and -2 is a pass on a machine where the sync is held. The runbook lists the others |
| `piri_blob_sync_pass_duration_seconds` | how long the last pass took |
| `piri_blob_sync_pass_received_bytes` | the bytes of the files the last pass copied |

How far behind a standby's copy is, and a standby whose copy has never been complete:

```promql
time() - piri_blob_sync_complete_until_timestamp_seconds
piri_blob_sync_seeding == 1
```

An operator can [hold the sync](runbook/sync-piri-blobs.md#hold-the-sync). The standby's last pass then
reports -2 when the hold is on the standby, and 12 when it is on the machine that runs the apps. Either
way the first query grows, and the alert on it fires: a held standby is not a ready one.

A pass that gets no answer from systemd about the claim of the role copies nothing and reports -1. It
keeps the file, so the first query grows until systemd answers again.

A timer that stopped leaves its file in place, so the first query grows then too. A machine whose
timer never ran has no series: every reconcile pass enables the timer and starts one that is stopped,
and says in its own log why it did not.

A pass that succeeds logs nothing. A failure logs to the journal of `filone-blob-sync.service`.
Staging's machine a ships it through the journal source the [runbook](RUNBOOK.md) lists:

```logql
{service_name="appliance-staging-eu-central-3-host", unit="filone-blob-sync.service"}
```

### Standby readiness

On a node of two machines with the active role switched on, the machine that does not hold the role
checks every five minutes whether it could take it, from `filone-standby-check.timer`. Each run of
`appliancectl standby check` writes `standby_readiness.prom` to the textfile collector:

| Metric | Value |
|---|---|
| `filone_standby_ready` | 1 when every check below passes, else 0 |
| `filone_standby_check_ok{check}` | 1 when that check passes, else 0. One that gives no answer in ten seconds counts as 0 |
| `filone_standby_synchronous_confirmed_timestamp_seconds` | when the primary last named this machine its synchronous standby, as Unix time. Later answers that do not name it leave the value as it is, and it is missing until the first that does |

| `check` | What passes |
|---|---|
| `postgres_streaming` | the machine's Postgres is in recovery and its WAL receiver is streaming. The check asks over [Postgres's socket on the host](../README.md#postgress-socket). It fails with "Postgres does not answer" when Postgres is down, and on a machine whose Postgres container is older than that socket, until a platform deploy recreates it |
| `openbao_unsealed` | the machine's OpenBao answers and is unsealed |
| `openbao_addresses` | the Raft configuration the machine's OpenBao holds lists this machine, and lists every member at the `OPENBAO_ADDRESS` its machine's `machine.env` gives, on port 8201. A member whose id no `machine.env` gives fails it too |
| `tokens` | the host token has more than 24 hours left or does not expire, and it may update `sys/storage/raft/promote`, the call [a promotion of OpenBao](runbook/promote-openbao.md) ends with. `seal_token_renew.prom` says the last run of the seal token's timer renewed it, less than 48 hours ago. That token lives 72 hours |
| `images` | every image pinned in the node's `apps/versions.env` is on the machine. A pin that is empty or `PLACEHOLDER` is left out |
| `certificates` | `caddy_certs.prom` is less than an hour old, and Caddy serves a certificate that has not expired for every host in it. The machine's own OpenBao peer certificate has not expired either |
| `storage` | the data directory is mounted and has the 50 GiB free that the blob sync keeps in reserve. Where it is on ZFS, its pool is `ONLINE`. Every host path the apps bind that no deploy creates is there, such as Ingot's data directory on staging |
| `blob_copy` | the machine's copy of the Piri blobs is not seeding, and is complete up to less than 15 minutes ago. When an operator [holds the sync](runbook/sync-piri-blobs.md#hold-the-sync) on the machine, the reason says so. A machine that ran the apps since it last pulled holds the node's own blobs and passes, unless the other machine's OpenBao says that it leads or votes, or this machine's own is a non-voter: then it is a standby again and needs a copy. Missing on a node whose Piris keep their blobs in object storage |
| `postgres_synchronous` | every commit on the other machine waits for this one: its `synchronous_standby_names` lists `machine_<letter>` within the first `n` names, or `ANY n` covers every name. Asked over replication at that machine's `POSTGRES_ADDRESS`. Fails on a machine whose own `machine.env` sets no `POSTGRES_ADDRESS` |
| `commit` | the last commit this machine reconciled to is the other machine's too. The other machine's is read from the status document its Caddy serves, at its own address and not through DNS |
| `chain_rpc` | the endpoint in `LOTUS_RPC_URL` opens a WebSocket for the node's token, asked from this machine |
| `registrar` | the endpoint in `REGISTRAR_URL` gives any HTTP answer to this machine |

`postgres_synchronous` and `commit` depend on the other machine, which may be gone when an operator
needs its answer. The last ones are kept, each with its time, in `standby-peer-answers.json` on the
control volume. A run that gets no answer leaves them as they are, and an answer counts for ten
minutes. The file holds no secret.

Two limits:

- `openbao_unsealed`, `openbao_addresses` and `tokens` do not show whether the machine's OpenBao still follows its leader.
  A non-voter cut off from its leader stays unsealed and answers from its own copy. The host token
  shows it only once it has under 24 hours left, about two days later. The signals for it are the
  alerts on [the OpenBao peer link](#the-openbao-peer-link) and a reconcile stamp that goes stale
  ([The deploy stamp](#the-deploy-stamp)).
- Nothing pulls the apps' images on a machine that runs no apps, so `images` fails on a standby after
  every change of a pin. Until the pull is automated, run `docker pull` there for each pin the
  journal lists; the import service's image is private and needs a registry login first.

A standby that is not ready, which check says why, how old each report is, and how long ago the
primary last named the standby:

```promql
filone_standby_ready == 0
filone_standby_check_ok == 0
time() - node_textfile_mtime_seconds{file=~".*/standby_readiness[.]prom"}
time() - filone_standby_synchronous_confirmed_timestamp_seconds
```

The machine that holds the role, takes it or gives it up removes its file at its next run, and so does one whose `node.conf`
does not set `FILONE_ACTIVE_ROLE=true` or whose node does not have exactly two machines. Reconcile
enables the timer on every machine of a node with another one, once the installed `appliancectl` has
the command. On a machine without another one it disables the timer and removes the file. A timer that
stopped leaves the file in place, so only its age shows that. So does a run that gets no answer from
systemd about the claim of the role: it checks nothing and fails, and the unit's journal says so.

A run prints one line for each check that fails, with the reason, to the journal of
`filone-standby-check.service`, and nothing when all pass. Staging's machine a ships it through the
journal source the [runbook](RUNBOOK.md) lists:

```logql
{service_name="appliance-staging-eu-central-3-host", unit="filone-standby-check.service"}
```

`appliancectl standby status` runs the same checks on the standby for an operator, and writes no
report. [Decide whether to fail over](runbook/decide-failover.md) says how to read it and what to do
about each check that fails.

The alerts are the "Forge standby readiness" group in fil-forge/infra-central: a standby whose
Postgres has not streamed for ten minutes, a check that has failed for an hour, and a report that is
missing or stale.

### The OpenBao seal token

Each machine's OpenBao unseals through the transit key at central, with a seal token of its own.
OpenBao renews the token itself while it runs, and `filone-seal-token-renew.timer` renews it daily
from the host, for the days the container is stopped (`scripts/host/renew-seal-token.sh`). Central
refusing that renewal does not stop the machine, but its next restart cannot
unseal. Every run therefore reports its outcome to `seal_token_renew.prom` in the textfile
collector, and Alloy adds the `filone_machine` label:

| Metric | Value |
|---|---|
| `openbao_seal_token_renew_success` | 1 when the last run renewed the token, else 0: central refused it, could not be reached, or the machine has no seal token |
| `openbao_seal_token_renew_last_success_timestamp_seconds` | when a run last renewed it, as Unix time. A run that fails keeps the previous value, and a machine that has never renewed reports none |

infra-central alerts on a failed run and on a last success more than two days old, for a timer that
has stopped, since the collector keeps re-exporting the last file. A machine whose timer was never
enabled sends no file, and nothing alerts on that. The reason for a failure is in the journal of
`filone-seal-token-renew.service`, and `systemctl start filone-seal-token-renew.service` runs the
renewal again:

```promql
openbao_seal_token_renew_success == 0
time() - openbao_seal_token_renew_last_success_timestamp_seconds > 2 * 86400
```

### The entry point

On staging, machine `a`'s host Caddy routes clients to machine `a` or to machine `b`
([the record](decisions/2026-12-staging-entry-point.md)). `scripts/host/route-to.sh` writes the
target to `entry_point.prom` in the textfile collector on machine `a`, each time it runs:

| Metric | Value |
|---|---|
| `filone_entry_point_target{target}` | 1 for the machine the flag file names, `a` or `b`, and 0 for the other. No series before the script's first run, when the target is `a`. |

It reports the flag file, not what Caddy does with it. The script checks that the two agree each
time it runs, and nothing checks between runs.

Staging routing to machine `b`:

```promql
filone_entry_point_target{target="b"} == 1
```

Requests machine `b`'s Caddy answered, by site and status code:

```promql
sum by (host, code) (rate(caddy_http_request_duration_seconds_count{filone_machine="b"}[5m]))
```

Certificate issuance and renewal on machine `b`:

```logql
{service_name="appliance-staging-eu-central-3-caddy", filone_machine="b"} | json | logger =~ "tls.*|http.acme_client"
```

No alert reads any of these, and a target left on `b` after a drill needs none. A standby `b` runs
no apps, so every site answers 502: the hourly Test nodes run fails its smoke test and posts to
`filone-alerts`, and infra-central's Caddy 5xx alert fires for each site with traffic. Once `b`
runs the apps, a target left on `b` breaks nothing and neither fires, so the gauge needs a panel on
infra-central's `forge-regions` dashboard then.

### Postgres's WAL rate

Two series measure what archiving Postgres's WAL would cost before archiving is turned on: how fast
`pg_wal` would grow while archiving fails, the upload bandwidth it needs, and the size of a base
backup. Both nodes archive now, so their figures include
what archiving adds, as below. Every reconcile pass reads them with `psql` in the platform's
Postgres container and writes `postgres.prom` to the textfile collector, so they ship the way the
deploy stamp does, with no Alloy change on either node. The pass reads them first, before it
updates its checkout, so a pass that fails later, in the fetch, a token renewal or a deploy, still
reports.

| Metric | Type | Value |
|---|---|---|
| `postgres_wal_position_bytes` | counter | Where Postgres is writing WAL, `pg_current_wal_lsn()` in bytes from `0/0`. On a standby, the position it has replayed, `pg_last_wal_replay_lsn()` |
| `postgres_databases_size_bytes` | gauge | `pg_database_size` summed over every database: about what a base backup copies, less the WAL it carries |

A node with a standby reports the series from both machines, told apart by `filone_machine`. How
far the standby is behind, in bytes:

```promql
max by (node) (postgres_wal_position_bytes) - min by (node) (postgres_wal_position_bytes)
```

Each machine reads its position on its own reconcile pass, up to five minutes from the other's, so
on a healthy pair the difference is the WAL written in that time, and it keeps growing while the
standby is not replaying. A standby whose Postgres is down reports nothing, and the difference then
reads 0. No alert reads this difference, which is too coarse for one. The primary's own report says
whether its standby keeps up, and the alerts on it cover a standby that stops:
[Postgres's replication mode](#postgress-replication-mode) below. What the standby says about
itself, and whether it could take over, is under [Standby readiness](#standby-readiness).

The position only moves forward. Unlike `pg_stat_wal`, no statistics reset touches it, and it keeps
its value across a restart. A new cluster starts near zero, as one a dump is restored into does,
and `rate()` reads that drop as a counter reset.

The value changes only when a pass runs. Passes start five minutes apart, but one that waits for a
Piri's proving window can run for up to 70 minutes, the start timeout of `filone-reconcile.service`,
and no pass starts while one runs. Across such a gap the value stands still, then jumps by
everything written meanwhile. A rate whose window starts inside the gap counts all of that jump, so
just after a long pass a 30-minute rate can read up to about three and a half times too high, and a
window that ends inside the gap reads low. The queries below use two hours, which keeps the error
within about 60% either way. WAL written per second, per node:

```promql
rate(postgres_wal_position_bytes[2h])
```

The busiest two hours of the last week. The upload has to keep up with this; shorter bursts wait in
`pg_wal`. Being a maximum, it picks out a window a long pass inflated, if the week had one:

```promql
max_over_time(rate(postgres_wal_position_bytes{node="prod/us-east-2"}[2h])[7d:5m])
```

So check the longest gap between reports in the same week, in seconds. Five minutes or so means the
peak above is real; over an hour means it may be up to 60% high:

```promql
max_over_time((time() - node_textfile_mtime_seconds{node="prod/us-east-2", file=~".*/postgres.prom"})[7d:5m])
```

WAL written per day, which is what the archive would take in before compression:

```promql
increase(postgres_wal_position_bytes{node="prod/us-east-2"}[1d])
```

While archiving fails, Postgres keeps every WAL segment, so `pg_wal` grows at this rate until its
filesystem is full. Hours until then on prod/us-east-2, where the cluster is the `control/postgres`
dataset, whose free space is the pool's plus what is left of its reservation. On staging the cluster
is under `/var/lib/fil-one/postgresql`, on the root filesystem (`mountpoint="/"`):

```promql
node_filesystem_avail_bytes{node="prod/us-east-2", mountpoint="/mnt/data/fil-one/control/postgres"}
  / on (node) rate(postgres_wal_position_bytes{node="prod/us-east-2"}[2h]) / 3600
```

Once archiving runs with an `archive_timeout`, as on staging, each segment switch it forces moves
the position on to the next segment boundary, every 16 MiB by default, so the counter then counts
the unused end of each switched segment too, as the archive does.

When Postgres is not running, or gives no answer within ten seconds, or Docker gives none within
twenty, the pass removes `postgres.prom`, so both series stop rather than hold their last value, and
logs a warning:

```logql
{unit="filone-reconcile.service"} |= "WAL position goes unreported"
```

Nothing alerts on these series; they are for measurement.

### Postgres's replication mode

On a node whose machines replicate Postgres, `postgres-sync.sh` runs every five seconds on each of
them, from `filone-postgres-sync.timer`, and writes `postgres_replication.prom` to the textfile
collector. On the primary it also acts: it clears `synchronous_standby_names` once the standby has
been silent for 30 seconds, so that commits stop waiting for it, and names the standby again once it
has been healthy for 30 seconds. [The machines record](decisions/2026-12-machines-of-a-node.md#postgres-on-the-peer-link)
says why.

| Metric | Value |
|---|---|
| `postgres_replication_primary` | 1 on the machine whose Postgres is the primary, 0 on a standby. A standby reports this series alone |
| `postgres_replication_synchronous` | 1 while the primary waits for its standby before a commit returns, 0 while it commits alone |
| `postgres_replication_standby_healthy` | 1 while the standby streams, replays, sent a report within 20 seconds and is less than 16 MB behind |
| `postgres_replication_standby_lag_bytes` | How far the standby's disk is behind the primary. Absent while no standby is connected |
| `postgres_replication_slot_retained_bytes` | The WAL the standby's slot holds back on the primary. Absent once the slot is lost |
| `postgres_replication_slot_limit_bytes` | `max_slot_wal_keep_size`: a slot that retains more is lost, and its standby is seeded again |
| `postgres_replication_last_switch_timestamp_seconds` | When this machine last switched mode, since its last boot |
| `postgres_replication_hold_until_timestamp_seconds` | When a hold set with `postgres-sync.sh hold` ends. Present only while one lasts |

The file is rewritten on every run, so its age says whether the watcher runs. While Postgres is
stopped or does not answer, the file keeps its last values and goes stale; a machine that
publishes no Postgres to its peers has none. Scrapes are a minute apart, so a fallback that lasts
less than that can pass between two of them; the switch's line in the journal, below, is the full
record. A primary that fails within a minute of falling back may have sent neither, so a last
value of 1 does not prove that the standby holds every commit.

A primary that commits alone. Writes made now are on one machine only, so do not promote the
standby without reading [Seed a machine's Postgres as a standby](runbook/seed-postgres-standby.md#when-the-primary-commits-alone)
first:

```promql
postgres_replication_synchronous == 0
```

A node should have exactly one primary:

```promql
sum by (node) (postgres_replication_primary) != 1
```

How full the standby's slot is:

```promql
postgres_replication_slot_retained_bytes / postgres_replication_slot_limit_bytes
```

A watcher that stopped running, on either machine:

```promql
time() - node_textfile_mtime_seconds{file=~".*/postgres_replication.prom"} > 300
```

Each switch is one line in the unit's journal, and a run that changes nothing prints nothing:

```logql
{service_name=~"appliance-.*-host", unit="filone-postgres-sync.service"} |~ "asynchronous replication|synchronous replication"
```

infra-central alerts on a primary that commits alone, a stale report, a slot past 80% of its cap,
and a standby that is far behind its primary.

### A Postgres promotion's record

`appliancectl postgres promote` records where the standby stood before it promotes: the WAL position
it had received, the position it had replayed, and its timeline. After a failover the positions say
what the lost primary may have committed alone. The record is one line in `postgres-promotions.log`
on the promoted machine's control volume, and the same line in that machine's journal:

```logql
{job="journal"} |= "postgres promote: machine"
```

A promotion whose line did not reach the journal says so on the terminal and still writes the file.

### The Postgres WAL archive

Two textfile metrics files report the archive on a node whose `platform/versions.env` turns
archiving on: `staging/eu-central-3`. `prod/us-east-2` reports neither until it is turned on there.
The RUNBOOK's "The Postgres WAL archive and base backups" describes the archive itself.

`postgres-backup.prom` holds `postgres_basebackup_last_success_timestamp`, the Unix time of the
last base backup that reached the backup bucket, written by `scripts/host/backup-postgres.sh`. The
timer runs daily with up to 30 minutes of random delay, so a stamp older than 26 hours means a day
without one.

Only the primary takes base backups. A standby, or any machine that stopped taking them, keeps
exporting the stamp of its last one, so a query for the node's last base backup takes the newest
stamp across its machines. infra-central's "Appliance Postgres base backup is stale" alert fires
when this stays over 26 hours for 10 minutes:

```promql
(
  time() - max by (node, region, appliance) (
    postgres_basebackup_last_success_timestamp{service_name=~"appliance-.*-host"}
  )
  or
  max by (node, region, appliance) (
    deploy_last_success_timestamp{project="reconcile", service_name=~"appliance-.*-host"}
  ) * 0 + 1e10
) > 26 * 3600
```

The alert also limits both halves to the appliances in infra-central's
`appliance_postgres_archive_appliances`. The second half makes a listed appliance that still
reconciles but reports no stamp read as stale, with an age of centuries.

A switchover needs no special handling: the old primary's stamp covers the node until the new
primary's first base backup lands.

`postgres-archive.prom` is written by every reconcile pass, before it deploys anything, from
`pg_stat_archiver` and `pg_wal/archive_status`:

| Metric | Type | Value |
|---|---|---|
| `postgres_wal_archived_total` | counter | Segments archived since the archiver's statistics were last reset, discarded ones included |
| `postgres_wal_archive_failed_total` | counter | Failed attempts in the same span |
| `postgres_wal_last_archived_timestamp` | gauge | When the last segment was archived, or 0 |
| `postgres_wal_last_failed_timestamp` | gauge | When the last attempt failed, or 0 |
| `postgres_wal_archive_pending` | gauge | Segments waiting in `pg_wal` |
| `postgres_wal_archive_oldest_pending_timestamp` | gauge | When the oldest of them became ready to archive; present only while one waits |
| `postgres_wal_archive_discarding_since_timestamp` | gauge | When the off switch was set; present only while it is |

A segment waits seconds while uploads work, so the signal is the oldest one's age. It is computed
in Grafana from a fixed time, so it goes on growing if the passes stop refreshing it:

```promql
time() - postgres_wal_archive_oldest_pending_timestamp > 15 * 60
```

The failure count can't serve. Postgres counts only an `archive_command` that exits 1 to 125. One
that can't run WAL-G (126, 127) or is killed by a signal takes the archiver down with it, and
Postgres restarts it, leaving the count, and `postgres_wal_last_failed_timestamp`, unchanged while
segments pile up. A quiet database cuts no segments, so the age of the last archived one says
nothing on its own either.

While the off switch is set, the archiver reports each segment archived, so the archive looks
healthy by every series but one:

```promql
time() - postgres_wal_archive_discarding_since_timestamp > 15 * 60
```

A pass that finds Postgres not running, or a standby, or a server started with archiving off,
writes nothing, and the last two cases remove the file. infra-central's three archive alerts, on
the base backup's age, the oldest waiting segment and the off switch, cover the appliances listed
in its `appliance_postgres_archive_appliances`. A node goes on the list once its first base backup
has landed. Prod is listed. Staging's first base backup landed on 2026-12-13, and until staging is
listed nothing pages for its archive, which is read from these series. Segments waiting on
staging:

```promql
postgres_wal_archive_pending{node="staging/eu-central-3"}
```

The base backups log to the journal of `filone-postgres-backup.service`. Prod ships it with the
rest of its journal. Staging's host Alloy needs a journal source of its own for it, which the
staging section of the [runbook](RUNBOOK.md) gives, so that it carries the `-host` service name
with the unit on the `unit` label, as on prod:

```logql
{service_name=~"appliance-.*-host", unit="filone-postgres-backup.service"}
```

WAL-G's errors for each segment go to the Postgres container's log, here staging's:

```logql
{service_name="appliance-staging-eu-central-3-postgres"} |~ "(?i)wal-g|archive"
```

### The ZFS pool

`prod/us-east-2` keeps its state on the ZFS pool `data`, a mirror of one partition of each of two
drives, and Ingot's cache on `blobcache`, a stripe of the other partitions. When one drive fails,
the cache pool fails with it and Ingot stops serving, while the state pool runs on the other drive
and the platform and Piri keep serving. `zpool status -P data blobcache` names the failed drive. Staging's
machine A, a host that also runs other workloads, keeps the Piris and OpenBao on its pool
`sp-pool`.

The state comes from the node exporter's zfs collector, which reads it from the kernel on every
scrape. `node_zfs_zpool_state` has one series per pool and state (`online`, `degraded`, `faulted`,
`offline`, `removed`, `unavail`, `suspended`), at 1 for the state the pool is in and 0 for the
rest. The collector's other `node_zfs_*` series are dropped in the node's `prometheus.relabel
"host"`, except [the ARC's](#the-zfs-arc) below. A pool that is not online:

```promql
node_zfs_zpool_state{node="prod/us-east-2", state!="online"} == 1
```

What the last scrub found is not in the kernel's statistics. `scripts/host/report-pool-health.sh`
reads it from `zpool status` every five minutes, from `filone-pool-health.timer`, and writes
`zfs_pool.prom` to the textfile collector. The timer runs only where the runbook's timer step
enables it.

On OpenZFS 2.3 and later the script reads `zpool status -j --json-int`, which prod's ZFS 2.4
prints. Machine A runs Ubuntu 24.04's ZFS 2.2, whose `zpool status` has no JSON output, so there the
script reads the text of `zpool status -p` instead; `zpool version` decides which. The text gives
no error count for a scan that is still running or was canceled, so on A such a scan reports its end
time and no `zfs_pool_scan_errors`. A scan line the script does not know, or a pool whose text has
no vdev rows or no `errors:` line, fails the run instead.

| Metric | Labels | Value |
|---|---|---|
| `zfs_pool_scan_errors` | `zpool`, `function` (`scrub` or `resilver`) | Errors the latest scrub or resilver could not repair. Absent on a pool never scanned |
| `zfs_pool_scan_end_timestamp` | `zpool`, `function` | Unix time it ended, 0 while it runs |
| `zfs_pool_data_errors` | `zpool` | Files with permanent errors, the list `zpool status -v` prints |
| `zfs_pool_vdev_errors` | `zpool`, `vdev`, `type` (`read`, `write`, `checksum`) | Errors on each vdev, the root and the mirror included, since the pool was imported at boot or last cleared with `zpool clear` |

A scrub that found errors it could not repair, or a pool with damaged files:

```promql
zfs_pool_scan_errors{function="scrub"} > 0 or zfs_pool_data_errors > 0
```

Ubuntu's ZFS package scrubs on the second Sunday of each month, so the last scrub's end is at most
about five weeks old on a healthy node. The second line leaves out a scrub that is still running,
whose end is 0:

```promql
time() - zfs_pool_scan_end_timestamp{function="scrub"} > 40 * 86400
  and zfs_pool_scan_end_timestamp{function="scrub"} > 0
```

The textfile collector exports each file's modification time, so a timer that stopped writing shows
as an age that keeps growing. The `file` label is the path inside the Alloy container:

```promql
time() - node_textfile_mtime_seconds{file="/metrics/zfs_pool.prom"} > 30 * 60
```

Each half can also go missing on its own. A node whose zfs collector fails sends the report but no
`node_zfs_zpool_state`, so a degraded pool would raise nothing. A node whose timer was never enabled
sends the state but writes no report, so nothing reads its scrubs. Either one:

```promql
count by (node) (node_textfile_mtime_seconds{file="/metrics/zfs_pool.prom"})
  unless on (node) count by (node) (node_zfs_zpool_state)
or
count by (node) (node_zfs_zpool_state)
  unless on (node) count by (node) (node_textfile_mtime_seconds{file="/metrics/zfs_pool.prom"})
```

Each run logs to the journal of `filone-pool-health.service`. Machine A's host Alloy ships its
journal under `hostname="curio"`, without the node label:

```logql
{node="prod/us-east-2", unit="filone-pool-health.service"}
{hostname="curio", filone_machine="a", unit="filone-pool-health.service"}
```

On staging, infra-central's pool rules read only the report. They match the appliance's host
series, `service_name=~"appliance-.*-host"`, and machine A's `node_zfs_zpool_state` comes from the
host's own Alloy with neither that label nor `node`, so a degraded `sp-pool` raises nothing. A's
report does carry the appliance labels, so "Appliance ZFS pool has data errors" warns on scrub and
data errors in `sp-pool`. Its `file` label is the path on the host,
`/mnt/data/fil-one/control/state/metrics/zfs_pool.prom`, which "Appliance ZFS pool health is not
reporting" does not match, so a report on A that stops raises nothing.

### The ZFS ARC

ZFS caches the pool's data in RAM, in the ARC, and the kernel counts the ARC as used memory.
`node_memory_MemAvailable_bytes` therefore leaves it out, and on `prod/us-east-2` it can read
almost nothing available while most of the RAM is cache ZFS gives back under pressure. ZFS shrinks
the ARC down to its floor, `c_min`, and no further. The ARC is capped at 256 GiB on that host;
[the storage record](decisions/2026-11-prod-us-east-2.md#the-arc-is-capped-at-256-gib) says how
the cap was sized.

Every field of `/proc/spl/kstat/zfs/arcstats` arrives as `node_zfs_arc_<field>`, about 150 series
that do not grow with the number of datasets. The collector's other series do: each dataset adds
about 27, which is why they are dropped. These are the ones the queries below read:

| Metric | Value |
|---|---|
| `node_zfs_arc_size` | Bytes the ARC holds now |
| `node_zfs_arc_c_min` | Its floor: the size ZFS does not shrink it below |
| `node_zfs_arc_c_max` | Its ceiling, `zfs_arc_max` once that is set |
| `node_zfs_arc_demand_data_hits`, `node_zfs_arc_demand_data_misses` | Reads of file data the ARC served, and those that went to disk |

Memory available, as a fraction, counting the ARC above its floor:

```promql
(
  node_memory_MemAvailable_bytes{node="prod/us-east-2"}
  + clamp_min(node_zfs_arc_size - node_zfs_arc_c_min, 0)
) / node_memory_MemTotal_bytes
```

The share of data reads the ARC served. When the cap holds it near 1, a smaller ARC is costing
little:

```promql
rate(node_zfs_arc_demand_data_hits{node="prod/us-east-2"}[5m])
  / (rate(node_zfs_arc_demand_data_hits{node="prod/us-east-2"}[5m])
    + rate(node_zfs_arc_demand_data_misses{node="prod/us-east-2"}[5m]))
```

A ceiling other than the cap means `/etc/modprobe.d/zfs.conf` did not apply at the last boot:

```promql
node_zfs_arc_c_max{node="prod/us-east-2"} != 300 * 1024^3
```

On the host, the same numbers are in `/proc/spl/kstat/zfs/arcstats`, in bytes:

```sh
awk '$1 ~ /^(size|c_min|c_max|arc_sys_free)$/ { printf "%s %.1f GiB\n", $1, $3 / 2^30 }' \
  /proc/spl/kstat/zfs/arcstats
```

`arc_summary` prints a fuller report, hit ratios included.

infra-central needs three alert rules on these, with the other appliance rules: a critical one on a
pool that is not online, a warning on scrub or data errors, and a warning when the pool's health is
not reporting, which covers a stale report and either half missing.

## Traces

Piri and Ingot push their spans to the same Alloy receiver as their metrics. Alloy does not
relabel them into Prometheus series; it adds `node`, `region` and `appliance` as resource
attributes, under the same names and values as the labels above, and sends them on over OTLP.
`service.name` stays `piri` or `ingot` and `service.namespace` stays `forge`, as each service sets
them, and Piri's `service.instance.id` is `<node>/piri-<n>`.

Every Piri trace from the staging appliance:

```traceql
{ resource.service.name = "piri" && resource.node = "staging/eu-central-3" }
```

Every Forge trace from the staging appliance, whichever service it came from:

```traceql
{ resource.service.namespace = "forge" && resource.node = "staging/eu-central-3" }
```

Both services follow the caller's sampling decision when a request arrives with one, so a sampled
caller gets its full Ingot and Piri spans. A trace that starts at the service itself is sampled at
a ratio. On staging that ratio is 1, every trace. On prod it is 0.05, set in the apps compose file
by `OTEL_TRACES_SAMPLER_ARG` on Ingot and by `OTEL_TRACES_SAMPLER=parentbased_traceidratio` with
`OTEL_TRACES_SAMPLER_ARG` on each Piri. At a ratio of 1, prod sent about 96 million spans a day,
61% from Ingot and most of Piri's from `objectstore.get` calls that start their own traces. Neither traces
its health check (Piri's `/healthz`, `/livez` and `/readyz`, Ingot's `/health`), so a node that
only answers health checks shows few or no traces.

## CI timing

How long this repository's `check` and `Test nodes` runs take, from
[`telemetry.yml`](../.github/workflows/telemetry.yml). Once a run completes, the telemetry workflow
rebuilds it from the GitHub API and sends it over OTLP to the same stack, as both metrics and
traces, under `job="infra-nodes-ci"`. fil-one's CI arrives the same way under `job="filone-ci"`.
A rerun is reported again as its own attempt. A run cancelled by a newer change and a fork's pull
request send nothing.

Three metrics, each labelled with `workflow_name` and `repository`, and the job ones with
`job_name` and `job_conclusion`:

- `github_workflow_duration_seconds`, how long the whole run took;
- `github_job_duration_seconds`, how long each job ran;
- `github_job_queued_duration_seconds`, how long each job waited for a runner.

Each `Test nodes` job's longest run over the past week:

```promql
max by (job_name) (
  max_over_time(github_job_duration_seconds{job="infra-nodes-ci", workflow_name="Test nodes"}[7d])
)
```

`Test nodes` is mostly waiting: a push's run lasts until every node has deployed the commit, which
can take 45 minutes, so its duration tracks the nodes' reconcile as much as the tests.

Every run is also a trace in Tempo, one span per job and step. The root span carries the run id from
the run's URL:

```traceql
{ resource.service.name = "infra-nodes-ci" && resource.ci.pipeline.name = "check" }
```

The export authenticates with the `OTEL_EXPORTER_OTLP_HEADERS` Actions secret,
`Authorization=Basic <base64 of instance-id:token>` for the stack's OTLP gateway with a token that
can write metrics and traces. Without it the telemetry job fails and nothing else does.

## Adding a signal

What a new service or feature needs so that its logs and metrics reach Grafana, and where its alerts
go.

- **Logs.** Container stdout and stderr ship without any extra work, under the labels above. Prod
  ships the whole host journal under the appliance labels, and staging only the units the runbook
  lists. The rest of the staging host's journal ships as `{hostname="curio"}`, with no appliance
  labels. That host's Alloy config lives outside this repository, so for a new host service there,
  add its journal source to the staging section of the [runbook](RUNBOOK.md) and say in the PR that
  the host's config needs the change.
- **Metrics pushed over OTLP**, as Piri does. The service sets `service.name` to its Compose
  service name and `service.namespace="forge"`, and sends to Alloy on port 4318: `alloy:4318` on
  prod and `host.docker.internal:4318` on staging, configured as Ingot's entry in each stage's
  `apps/compose.yml` is. Neither Alloy then needs a change; on staging, a series without that
  namespace is dropped.

  Replicas are the exception. Staging's `piri-0` to `piri-5` share one `service.name` (`piri`) and
  are told apart by `service.instance.id`, and prod's `config.alloy` keeps replicas apart only for
  Piri and the import service:
  its `prometheus.relabel "apps"` keeps `instance` for `job="forge/piri"` and
  `job="forge/import-service"` alone, and its container log and cAdvisor rules set a per-replica
  `instance` only for `piri-<n>` and `filone-apps-import-service-<n>`. A new replicated service
  needs those rules extended to it. Staging sets `instance` to the node for every series and names logs per
  Compose service, so replicas there would need rules of their own too.
- **Metrics scraped on prod.** Add a scrape to `nodes/prod/us-east-2/platform/config/alloy/config.alloy`,
  routed through a `prometheus.relabel` that sets `service_name` (built as
  `sys.env("SERVICE_NAME_PREFIX") + "-<service>"`) and `instance`, as the host and Caddy ones do.
  `appliance`, `node`, `region` and `filone_machine` come from the writer's `external_labels`.
- **Metrics scraped on staging.** Only `appliance` and `filone_machine` are on the writer, so add the scrape to the
  staging section of the runbook with rules that set `service_name`, `node`, `region` and
  `instance` as the existing staging rules do, and say in the PR that the host's Alloy config
  needs it.
- **Host-side signals**, such as a timer that has to keep running, can follow the deploy stamp: a
  textfile-collector gauge written by `scripts/host/lib.sh`.
- **Behaviour the write path must keep**, such as a bucket mode with no log or metric of its own,
  can be a step in `scripts/ci/e2e-test.sh`, whose failures already post to `filone-alerts`. The
  `none` bucket check under Ingot above is one.
- **This page.** Add each new log or metric here, with an example query.
- **Alerts and dashboard panels** live in fil-forge/infra-central, under `terraform/envs/grafana/`:
  the Forge Regions rule groups and the `forge-regions` dashboard. Open a companion PR there, or
  say in this PR that one is needed.

## Is the pipeline itself healthy

Alloy scrapes its own node exporter, so `up` says whether the host metrics scrape is working, one
series per node:

```promql
up{service_name=~"appliance-.*-host"}
```

The Caddy scrape has its own `up`. A zero here with the host scrape at one means Alloy is running
and Caddy's metrics listener is not answering:

```promql
up{job="caddy"}
```

No series at all for a node means Alloy is not pushing. On prod, that is the Alloy container: check
it on the box with `docker logs filone-platform-alloy-1` (the Compose default name for the `alloy` service), or from Grafana with
`{service_name="appliance-prod-us-east-2-alloy"}`, which arrives only while the Loki push still
works. On staging it is the host's `alloy` systemd service, `journalctl -u alloy`. The journal and
container streams have no equivalent of `up`; a node whose metrics arrive and whose logs do not has
a Loki push problem, and Alloy logs that as a write error.

`prod/us-east-2` picks up an Alloy config change on the next reconcile pass after it merges:
the platform deploy hashes the file's content along with the service definition and, when only the
file changed, loads it into the running Alloy through `/-/reload`, with no restart and no stopped
apps. A change to Alloy's definition recreates the container inside the proving-window gate. A
config Alloy refuses keeps the old one running and fails the platform deploy on every pass, so
the `reconcile` deploy stamp goes stale and Alloy logs `failed to reload config`:

```logql
{service_name=~"appliance-.*-alloy"} |= "failed to reload config"
```

A reload does not relabel container logs Alloy is already tailing; the runbook's "Change a
platform config file" says when to restart Alloy. Staging picks one up
after the operator restarts the host's Alloy; a reload is not enough for the container log labels,
as the runbook explains.
