# The first production appliance, `prod/us-east-2`, runs on the IST-1 host

> **Update 2026-12-02:** The dev node and its Terraform were removed. The comparisons with dev
> below describe that node. GitHub CI tests staging and prod. Every merged change deploys to
> staging. Promotion goes from staging to prod; see the RFC "Continuous Deployment to Staging"
> ([fil-one/RFC#43](https://github.com/fil-one/RFC/pull/43),
> `rfcs/2026-11-continuous-deployment-to-staging.md`).
>
> **Update 2026-12-08:** Staging moves straight to this node's Postgres by an app reset, rather than
> to glibc's `C.UTF-8` on PostgreSQL 16 by
> [#294](https://github.com/fil-forge/infra-nodes/pull/294)'s dump and restore
> ([decision](2026-12-staging-postgres-18.md)). Where "Platform services" below says dev and
> staging run `postgres:16-alpine` and will move to glibc's `C.UTF-8`, it describes the state and
> the plan before that.
>
> **Update 2026-12-18:** The two NVMe drives are split into a mirrored state pool and a striped
> pool for Ingot's cache alone ([Ingot's cache has a pool of its
> own](#ingots-cache-has-a-pool-of-its-own)). The sections on the pools, encryption, unlocking at
> boot, the datasets and setting up the pools describe that layout.

`prod/us-east-2` is the first production FilOne appliance. It runs on IST-1, a provider's
bare-metal machine with Ubuntu 26.04. It keeps its state on an encrypted ZFS mirror of one
partition of each of the host's two NVMe drives, and Ingot's cache on an encrypted stripe of the
other partitions. It runs one Piri, whose blobs go to the site's disk array over an S3 interface,
and one Ingot. The platform project and the apps are provisioned together.

The node's directory is `nodes/prod/us-east-2`, modelled on `nodes/staging/eu-central-3`, the other
bare-metal node. `scripts/host/bootstrap-prod-us-east-2.sh` prepares the host.

## The region label is a real AWS region name

The node's label is `us-east-2`. The
[initial design](2026-08-initial-design.md#the-region-label-is-us-east-9) gave each appliance a
region name that does not exist in AWS. That rule now applies to non-production stages only, and a
production node carries a real AWS region name.

The label is the string Ingot is configured with, the one central registers the node under and the
one a client signs requests with. Piri answers at `piri-0.us-east-2.fil-forge.com` and Ingot at
`s3.us-east-2.filonecontent.com`. Production names carry no stage label.

## The host

Caddy and Alloy run in the node's platform project, as on dev. On staging the host owns both,
because that machine also serves other workloads. Nothing else on IST-1 serves the node's traffic
or ships its telemetry.

SSH reaches the host only through the jump host that infra-central runs, and the provider offers no
out-of-band console. A lost firewall rule for port 22, a broken sshd or a failed jump host
therefore leaves a ticket with the provider as the only way back in. Bootstrap checks that a UFW
rule admits port 22 from the jump host and stops when none does. It never adds, removes or
reorders a firewall rule. The jump host's address stays private: this repository is public, so the
operator passes it to bootstrap as `JUMP_HOST_ADDRESS` at run time.

UFW does not filter the ports Docker publishes, so the node's Compose files decide which of them
are reachable. Caddy publishes 80 and 443 on every host address. The host has one public address
today. If it gains a second, both ports must be bound to the public address alone.

## The pools

Each 7.68 TB NVMe drive has two partitions. The first partitions, 1 TiB each, form a ZFS mirror,
the state pool `data`, mounted at `/mnt/data`, with about 1016 GiB usable. The second partitions,
the rest of each drive, form a stripe, the cache pool `blobcache`, about 11.97 TiB, which holds
Ingot's cache and nothing else. The operating system stays on its own disk. The node's control and
data directories go on the state pool, under `/mnt/data/fil-one`, and the cache pool's one dataset
mounts at `/mnt/data/fil-one/ingot/blobs`, where Ingot's data directory is bound from.

Either drive can fail without losing state: the state pool runs on the other drive's partition.
The cache pool does not survive it, and the node runs without Ingot until the cache pool is built
again on the surviving drive; [Ingot's cache has a pool of its
own](#ingots-cache-has-a-pool-of-its-own) says why that costs nothing but time.

| Setting | Value | Why |
|---|---|---|
| Layout | `data`: a mirror of partition 1 of both drives; `blobcache`: a stripe of partition 2 of both; each named by `/dev/disk/by-id` | `nvme0n1`-style names can change between boots |
| `ashift` | 12 | 4 KiB blocks, which suits NVMe; fixed at creation |
| `autotrim` | on | returns freed space to the SSDs |
| `compression` | lz4 | costs almost no CPU and usually saves space |
| `atime` | off | no metadata write on every read |
| `xattr`, `acltype` | `sa`, `posixacl` | the usual settings for Linux |

Both pools share these settings. Ubuntu's ZFS package scrubs every pool on the second Sunday of
each month and trims it on the first.

After one drive fails, the state pool and the platform keep running. The node therefore reports
each pool's state, its scrub results and its error counters, and central alerts on them, so that
on-call replaces the drive before a second failure loses the state pool. `docs/observability.md`
lists the series.

## The ARC is capped at 256 GiB

ZFS caches the pool's data in RAM, in the ARC. With `zfs_arc_max` at 0, the ZFS 2.4 default, the
ARC may grow to 498.3 GiB of the host's 499.3 GiB. On 2026-11-30 it held 434 GiB while processes
used about 21 GiB. The kernel counts the ARC as used memory, so `MemAvailable` fell low enough to
fire the critical "Appliance host memory low" alert, though ZFS gives the ARC back under memory
pressure down to its floor, `c_min`, 15.6 GiB here. The ARC is capped at 256 GiB, and the alert in
infra-central counts the ARC above its floor as available.

The cap is what the host's RAM leaves after everything else, measured on 2026-11-30:

| Use | GiB | Source |
|---|---|---|
| Containers with a memory limit: Ingot 16, Piri 64, Postgres 16, OpenBao 0.5 | 96.5 | their `mem_limit` |
| Containers without one: Caddy, the import service, Alloy | 7 | 3.3 measured, doubled |
| Kernel memory outside the ARC | 11.5 | measured |
| Processes outside containers | 0.5 | 0.2 measured |
| `arc_sys_free`, the memory ZFS keeps free for the rest of the system | 16.3 | measured |
| Room to grow | 31.5 | what a 256 GiB cap leaves after the other rows |
| The IST-1 server instances planned for this host | 80 | reserved ahead of them |
| Total | 243.3 | |

499.3 − 243.3 is 256 GiB. A container limit raised past the 31.5 GiB of room,
or a new container beyond the server instances, means lowering the cap.

The smaller ARC costs little. Over five minutes on 2026-11-30 it served 389,089 demand reads with
a 100.0% hit ratio. Its `mfu_ghost` list, the 65 GiB it had evicted most recently, was asked for 39
times in those five minutes. At 380 GiB on 2026-12-05 it still served 100.0% of about 52,000
demand reads a second, most of them the import service reading back packs it had just stored;
256 GiB holds about four and a half minutes of uploads at 1 GB/s, longer than an import takes to
read its packs back.

`scripts/host/bootstrap-prod-us-east-2.sh` writes the cap to `/etc/modprobe.d/zfs.conf` as
`options zfs zfs_arc_max=274877906944` (256 × 2^30 bytes), which the `zfs` module reads when it
loads at boot. On a running host, as root, the first command lowers the ceiling at once, and ZFS
evicts down to it; the second keeps it across reboots:

```sh
echo $((256 * 2**30)) > /sys/module/zfs/parameters/zfs_arc_max
echo "options zfs zfs_arc_max=$((256 * 2**30))" > /etc/modprobe.d/zfs.conf
```

An initramfs that holds the `zfs` module loads it before the OS disk is mounted, with the copy of
`zfs.conf` it was built with. Bootstrap runs `update-initramfs -u -k all` after writing the file
when `lsinitramfs` lists `zfs.ko` for the running kernel. `-k all` rebuilds every installed
kernel's initramfs, which matters when a kernel update waits for a reboot: that kernel boots from
its own. After the hand-run commands above, run
`lsinitramfs /boot/initrd.img-$(uname -r) | grep zfs.ko`, and `update-initramfs -u -k all` if it
lists the module. After the next reboot,
`cat /sys/module/zfs/parameters/zfs_arc_max` prints 274877906944.

A 380 GiB cap was applied this way on 2026-11-30, with `update-initramfs -u -k all` because the
initramfs held `zfs.ko`; available memory rose from 57 GiB to 119 GiB. The cap was lowered to
300 GiB the same way on 2026-12-05. It comes down to 256 GiB the same way to make room for Piri's
64 GiB limit: on 2026-12-18 an import ran Piri out of memory at 32 GiB.

## Encryption

Both pools are encrypted with ZFS native encryption (`aes-256-gcm`), set on each pool's root
dataset so that everything created on the pool inherits it. One key unlocks both: 64 hex characters
in `/etc/zfs/keys/data.key` on the OS disk, readable by root only. Each pool wraps its own master
key with it; a second key file beside the first on the same disk would protect nothing more. A copy
is kept in the team password manager, because without the key the state pool's data cannot be read
and a failed OS disk would take the only copy with it. The key loads unattended at boot, so the
node comes back after a reboot with nobody at the console.

This protects the data on the NVMe drives when they leave the machine without the OS disk, for
example on a drive return. It does not protect against someone who has the OS disk, the whole
machine or root on it, because the OS disk holds the key and the node's tokens unencrypted.

## Unlocking at boot

Ubuntu 26.04, with ZFS 2.4, ships `zfs-load-key.service` masked, so nothing loads a key file at boot on its own. A
local unit, `zfs-load-key-data.service`, loads both pools' keys before `zfs-mount.service` mounts
them, the state pool's first, so a cache pool that did not import still leaves the state pool
mounted. The unit keeps the name it had when it loaded the state pool alone.

Docker must not start the containers before the pools are mounted, or Postgres would initialise a
new, empty cluster on the OS disk, and Ingot would fill the state pool with its cache. Two checks
prevent that. The node's Compose files set
`create_host_path: false` on every bind of data, under `/mnt` or `/var/lib/fil-one`, so a container
fails to start when its directory is missing ([#252](https://github.com/fil-forge/infra-nodes/pull/252)). That check passes when a
dataset is unmounted but its mount point still exists as an empty directory in the dataset above
it, as `ingot/blobs` does in `data/fil-one/ingot`. So a drop-in for `docker.service` also makes
Docker wait for `zfs-mount.service` and refuse to start while the state pool or the cache dataset
is missing, or any dataset of either is unmounted. Once the pools are fixed,
`systemctl reset-failed docker.service docker.socket` clears the failed starts so Docker can start
again.

The bootstrap script's test also fails when a bind under `/mnt` in the node's Compose files lies
outside the datasets bootstrap creates and the cache dataset.

## The checkout

The node's checkout of this repository is at `/opt/fil-one/infra-nodes` on the OS disk, the path
the cloud nodes use. The node's bootstrap refuses to run from anywhere else.

The checkout holds no state. Secrets are rendered to a tmpfs, the node's state is on the state pool, and
the repository is public, so the pool's encryption and redundancy protect nothing in it. On the OS
disk the scripts are still there when the pool is locked or missing, which on a host with no
console is when the person repairing it needs them. A lost OS disk takes the pool's key file, the
node's configuration under `/etc` and the systemd units with it, so bootstrap runs again either
way, and cloning again is one command.

A checkout on the pool would also need a dataset of its own, created by hand before the bootstrap
that creates the datasets: bootstrap gives `data/fil-one` the mount point `/mnt/data/fil-one`,
the directory a checkout cloned below that path would already occupy.

## Datasets

On the state pool, bootstrap creates one dataset under `data/fil-one` for each kind of state,
mounted at the same path under `/mnt/data/fil-one`. The cache pool's one dataset, `blobcache/blobs`,
mounted at `/mnt/data/fil-one/ingot/blobs`, is created by hand with the pool, because the Docker
drop-in keeps Docker down until it exists and bootstrap needs Docker; bootstrap checks it. The
cache pool's root dataset mounts nowhere.

| Dataset | Holds | Size |
|---|---|---|
| `data/fil-one/control/postgres` | the Postgres cluster | reservation, 50% of the state pool |
| `data/fil-one/control/openbao` | OpenBao's raft store | reservation, 10 GiB |
| `data/fil-one/control/state` | reconcile's state, the node's status document and the deploy metrics | quota, 50 GiB |
| `data/fil-one/control/caddy` | Caddy's certificates and ACME account keys | quota, 1 GiB |
| `data/fil-one/control/alloy` | the write-ahead log Alloy buffers telemetry in | quota, 10 GiB |
| `data/fil-one/piri` | Piri's config and the key store holding its wallet key | quota, 50 GiB |
| `data/fil-one/ingot/segments` | Ingot's segments, the catalog log | quota, 50 GiB |
| `blobcache/blobs` | Ingot's data directory: its cache and its token store | the whole cache pool; 1 MiB records |

A reservation keeps space for Postgres and OpenBao however full the rest of the pool gets. A quota
stops one kind of state from growing into the space the others share. With the cache on a pool of
its own, Postgres and OpenBao are the only datasets on the state pool without a cap, and OpenBao's
raft store is small, so Postgres's reservation guards it mostly against the capped ones, and it can
grow past the reservation into the rest of the pool. The
quotas of `control/caddy` and `control/alloy` are a first guess, to be corrected once the node has
run.

OpenBao's store is the `control/openbao` dataset's own mount point, which cannot be renamed. A
restore that moves a damaged store aside therefore copies its contents aside and empties the
directory. The files move only while OpenBao is stopped, and the move refuses to run while its
container is running.

Ingot's byte budget for its cache, `INGOT_LOCAL_BLOB_MAX_BYTES`, is 80% of the cache pool's size.
Request bodies in flight are written above the budget and need room there, and ZFS keeps back part
of the pool for itself, so the budget leaves at least 17% of the dataset free. Central pages when an
Ingot volume falls below 10% free, but that alert matches only the cloud nodes'
`/mnt/fil-one/data`, so it does not yet cover this dataset. Bootstrap prints the value, and `node.env` commits it before the
apps are provisioned: `provision-apps.sh` refuses to start without it. A stripe of the two
partitions above is 766 metaslabs of 16 GiB, 13159779794944 bytes, so the budget is
10527823835955.

## Ingot's cache uses 1 MiB records

Ingot's cache dataset is created with `recordsize=1M`. The other datasets keep the pool's 128K
default. The measurements below were taken on the mirror, before the cache moved to a pool of its
own, where the same record size applies.

At 128K records the pool accepted less than Ingot wrote. Measured on 2026-12-18:

| Measure | Value |
|---|---|
| Logical writes the pool accepts | 0.49 to 0.76 GB/s |
| Write transactions held by the ZFS write throttle | 99.5% |
| 128K writes one drive sustains, afternoon | about 0.7 GB/s |
| Same, hourly rate from 03:00 to 17:00 UTC | 1.07 falling to 0.69 GB/s |
| Rate at which Ingot evicts to stay inside its 3.07 TB budget | 0.4 to 2 GB/s |
| Capture box upload time per GB to Ingot | rising from 58 to 96 s |
| Import read-back time per GB | 5 to 7 s |

The two PM983 drives are a mirror, so each drive writes every byte. Raising
`zfs_vdev_async_write_max_active` from 10 to 32 on the live host, 16:34 to 16:47 UTC that day,
brought no lasting gain: drive write latency rose from 1.5 ms to 6 ms. It was set back to 10.
Encryption costs about 1.4 cores and stays on.

Ingot's cache files average 226 MB, and 97% are 128 MB or larger. At 1M a 226 MB file is 216
records instead of 1,725, so the drives take fewer, larger writes, and an eviction frees an eighth
as many blocks. Compression and encryption work per record and are unchanged.

A record size applies only to files created after it is set. The cache pool starts empty at 1M, so
every file in it has 1M records. The logical rate is the dirty bytes per completed transaction group
in `/proc/spl/kstat/zfs/blobcache/txgs` over the groups' open time, and the per-drive rate is
`rate(node_disk_written_bytes_total{device=~"nvme[01]n1"}[1h])` in Grafana. If the cache pool accepts
at most about 0.76 GB/s of logical writes at the same hour of day, neither the record size nor the
mirror was the limit. To reverse it, run `zfs set recordsize=128K blobcache/blobs` and change
`CACHE_RECORDSIZE` in `scripts/host/bootstrap-prod-us-east-2.sh`; the cache turns back over the
same way.

## Ingot's cache has a pool of its own

Ingot's cache has the cache pool, a stripe of one partition of each drive, and the node's state
has the state pool, a mirror of the other partitions; the split was decided on 2026-12-18. A
stripe writes each byte to one drive, so the cache can take writes at up to twice the rate the
mirror of whole drives could. The
[appliance layout RFC](https://github.com/fil-one/RFC/blob/f0a3e7ad24a4a946cc05838bcce9a05a3bc84ba6/rfcs/2026-10-appliance-layout-and-disaster-recovery.md#fast-pool)
puts state and cache on one fast pool; this node departs from it for that rate.

Ingot's PUT writes every byte of a body into its local cache as it streams the body to Piri, so the
node can ingest no faster than the cache's pool accepts writes. On the mirror each drive wrote
every byte, and one PM983 sustained 1.07 GB/s at 03:00 UTC on 2026-12-18, falling to 0.69 GB/s by
17:00, while the pool held 99.5% of its write transactions in the ZFS write throttle; [Ingot's cache
uses 1 MiB records](#ingots-cache-uses-1-mib-records) has the measurements. The stripe's ceiling is
the two drives together, about 1.4 to 2.1 GB/s at the same hours. That is an estimate from those
rates, and the first day of ingest on the new layout tests it.

The split also takes Postgres, OpenBao and Ingot's catalog log out of the cache's write throttle.
ZFS limits dirty data and syncs transaction groups per pool, so a cache that fills its pool's
budget no longer delays a Postgres commit or a catalog segment. Both pools still share the two
drives, so a cache writing at a drive's full rate still slows the state pool's writes at the
device.

The cache is not copied when the drives are split. Every file in it is a copy of a blob Piri
already holds: a body enters the cache only once Piri has accepted it, and a read that misses the
cache goes to Piri. An empty cache costs read latency until it refills, and nothing else. The
state, about 25 GB on 2026-12-18, is saved to the OS disk as raw ZFS streams, which stay
encrypted, and received into the new state pool. [The runbook](../RUNBOOK.md#rebuilding-produs-east-2s-storage)
gives the procedure.

### Copies into the cache are limited to 1 GB/s

On 2026-12-23 the stripe slowed to about 1.05 GB/s of ingest. Between 03:15 and 06:00 UTC the mean
PUT of a 237 MB pack went from 6.7 s to 15.9 s, almost all of it streaming the body, while Piri's
part uploads to its store got faster. The cache pool was in the ZFS write throttle, and the drives'
mean write latency had risen from about 1 ms to 14 ms.

Ingot's `cache_write_rate` was therefore set to 750 MB/s. A blob over the limit keeps no local copy:
its PUT does not wait for the drives, and its reads go to Piri. Drive write latency fell to 1 to 2 ms
and ingest rose to about 1.5 GB/s, but Ingot went from 11 to 22 CPUs and Caddy from 6 to 19, most
likely from reading skipped packs back through Piri. The rate is now 1 GB/s, so that more packs are
read from the drives. They took about 1.4 GB/s of copies through 2026-12-22, and why they slowed is
not known. The limit is fixed and does not follow the drives, so if they sustain less than 1 GB/s,
PUTs slow down again; 750 MB/s is the rate to go back to.
`ingot_local_blobs_copy_bytes_total` counts kept and skipped bytes by `outcome`. To reverse it,
remove `cache_write_rate` from Ingot's config.

### Sizing

| Pool | Layout | Size |
|---|---|---|
| `data` | mirror of two 1 TiB partitions | 1016 GiB, 127 metaslabs of 8 GiB |
| `blobcache` | stripe of two 6581981089792-byte partitions | 13159779794944 bytes (11.97 TiB), 766 metaslabs of 16 GiB |

The state partition is 1 TiB, about 40 times the state on 2026-12-18, chosen for room to grow.
Postgres used 25.6 GB, 18 GB of it one queue table, `ingot.queue_bucket_tasks`, and the rest of the
state was under 150 MB.
Postgres's growth rate is not yet measured: the cluster dates from 2026-11-20, and most of its rows
arrived with the IST-1 import from about 2026-12-12.
`node_filesystem_avail_bytes{mountpoint="/mnt/data/fil-one/control/postgres"}` in Grafana gives it.
`ingot/segments` gets a fixed 50 GiB quota; 5% of the old pool was 384 GB, and it held 109 MB.

The state partition can grow later without moving state, because the cache can be thrown away:
destroy the cache pool, delete partition 2 on both drives, enlarge partition 1, create partition 2
and the cache pool again, and run `zpool online -e data` on both state partitions. The kernel must
see the larger partitions first, which on drives in use can take a reboot.

The budget, 80% of the cache pool, is 10.5 TB. Ingot's cache TTL bounds the cache below that in
practice: prod sets no `cache_ttl`, so a blob leaves the cache an hour after it was written or last
read, and the 2.65 TB the cache held on 2026-12-18 is about an hour of ingest at 0.7 to 1 GB/s. At
2 GB/s an hour is 7.2 TB, still under the budget.

### When a drive fails

The state pool runs degraded on the other drive, as the mirror of whole drives did. Postgres,
OpenBao and Piri keep running, and Piri keeps proving.

The cache pool fails with the drive. It is created with `failmode=continue`, so on ZFS 2.4 Ingot's
writes and fsyncs to it return I/O errors instead of blocking as they would under ZFS's default,
`wait`, and reads of records on the failed drive return errors too. Ingot keeps running, but
uploads fail, and so do reads of cached blobs that touch the failed drive, because Ingot does not
fall back to Piri on a local read error. Unmounting the pool, as a reboot does, can still hang on
data ZFS had already accepted. The state pool keeps the default. No data is lost, since every
cached blob is also in Piri's store. A reboot in this state brings the state pool back and leaves
the cache pool unimported, so the Docker drop-in refuses to start Docker, and nothing runs, Piri
included, until the cache pool exists again. That is deliberate: without it, Ingot would start on the empty `ingot/blobs`
directory on the state pool and fill the pool Postgres is on.

Recovery has two stages, and the runbook's "A drive of prod/us-east-2 has failed" gives the
commands:

1. Until the drive is replaced, the cache pool is created again on the surviving drive's second
   partition alone, with an empty cache, and Ingot runs on it at one drive's write rate. That pool
   is about 6.6 TB, smaller than the 10.5 TB budget, so Ingot runs either with
   `INGOT_LOCAL_BLOB_MAX_BYTES` lowered to 80% of the one-partition pool, or with
   `cache_writes: false` in its config, which drops each body's local copy once Piri accepts it and
   keeps only bodies in flight on disk. Every read then goes to Piri. Bootstrap's checks refuse this layout, so bootstrap is not run until the
   drive is replaced.
2. The new drive is partitioned like the surviving one. Its first partition replaces the failed
   member of the state pool, and its second joins the cache pool as a second top-level vdev, after
   which bootstrap's checks pass and the budget goes back to the committed value.

## Bootstrap changes nothing it did not create

`scripts/host/bootstrap-prod-us-east-2.sh` first checks the host against this record: both pools,
their layouts on the same two drives, their encryption and key file, the key unit, the Docker
drop-in and the SSH rule. A failed check names itself and stops the run before anything changes.

An existing dataset whose reservation, quota, mount point or, for `blobcache/blobs`, record size
differs from the table above, that is unmounted, that has `canmount` set to anything but `on` and so would stay unmounted after a reboot,
or that has an encryption root other than its pool, which the key unit would not unlock, is reported
and left alone. So is a quota or reservation on a pool's root dataset or on a dataset above the
others: a quota there caps them all together, and a reservation takes space they were promised. So
is a `data/fil-one/ingot/blobs` dataset, which would take the cache dataset's mount point on the
state pool. So is an existing `/etc/docker/daemon.json` that differs from the log
rotation bootstrap would write, and an existing `/etc/modprobe.d/zfs.conf` that differs from the
ARC cap. A smaller quota on a dataset that holds data, or a Docker restart
under running containers, is not a change to apply unattended. A second run changes nothing.

## Platform services

**Postgres is `postgres:18-bookworm`.** Dev and staging run `postgres:16-alpine`. A node with no
data yet starts on 18 so that it needs no major-version upgrade for a while, and so that it matches
Pandora's move to 18. The image is Debian's because a cluster's sort order depends on the image's
libc, and Alpine's musl is what dev and staging are moving away from. PostgreSQL 18 turns data
checksums on by default and keeps its cluster one directory per major version below the directory
the node binds, so a later version can be initialised beside this one.

The cluster is initialised with `--locale-provider=builtin --locale=C.UTF-8 --encoding=UTF8`,
PostgreSQL's own `C.UTF-8` locale, available from version 17. It sorts by code point, the order dev
and staging get from glibc's `C.UTF-8` when they move to the Debian image
([#293](https://github.com/fil-forge/infra-nodes/pull/293),
[#294](https://github.com/fil-forge/infra-nodes/pull/294)), so text sorts the same on every node.
The order is part of PostgreSQL, so it stays the same when the image's Debian release changes, on a
standby and on a restore to another machine. Dev and staging keep glibc's `C.UTF-8` until they
leave PostgreSQL 16, which has no builtin provider. `initdb` sets the locale new databases get, and
a database keeps the one it was created with.

**The four platform images are pinned by digest.** OpenBao, Postgres, Caddy and Alloy each carry
`tag@sha256:…` in `platform/versions.env`. A tag can move to another image and a digest cannot, so
production runs only an image someone reviewed. Nothing bumps the pins automatically: a new one is
a hand edit, reviewed like any other change to the node.

**Piri and Ingot are promoted from staging, one region at a time.** The node takes
`nodes/staging/eu-central-3`'s app pins through a pull request the bot keeps on
`bot/promote-prod-us-east-2`, built on a commit staging passed Test nodes on, and merged by a
person. Each prod node has its own, so a later region can be upgraded apart from this one. The
[runbook](../RUNBOOK.md) describes the pull request.

**The node takes backups.** `FILONE_TAKES_BACKUPS=true`, as on staging: provisioning stores the
access key for central's production backup bucket and uploads the first OpenBao snapshot, and a
timer takes one daily from then on. The node will push Postgres backups to the same bucket once
[catalog database replication and point-in-time recovery](https://app.shortcut.com/filone/story/131/catalog-database-replication-and-point-in-time-recovery)
is implemented. The dev node takes none.

## Piri keeps its blobs on the site's disk array

IST-1's storage is a disk array of many petabytes that the site exposes over an S3 interface. Piri
therefore uses its S3 blob backend, and the node runs one Piri. Piri keeps blob bytes, uploads
staged before their digest is known, and its IPNI adverts in a folder of the bucket `fil-one`, which
the site shares with other data: blobs and staged uploads under `piri-0/pdp/`, adverts under
`piri-0/ipni/`. Its records go to the node's Postgres: allocations, acceptances,
claims, receipts, the PDP pipeline's tasks and proof cache, and the index of staged uploads.

The `piri` dataset holds the rest: the config file `piri init` writes, the entrypoint's init
markers beside it, and a LevelDB key store under `wallet/` that holds the owner wallet's private
key. The node's identity key stays in the secrets tmpfs, and the config names its path. Piri's
temp directory is in the container's own filesystem and stays empty, because uploads to S3 stream
from memory. The dataset therefore stays at a few megabytes. Piri's egress journal also goes on
the dataset when the egress tracker runs, in batches of up to 100 MiB that Piri deletes once the
tracker has consolidated them. The Piri this node runs does not start the egress tracker, and the
50 GiB quota leaves room for the journal if egress tracking is turned on.

The endpoint and the path, `fil-one/piri-0/`, are in `node.env`, and the credentials come from OpenBao.
`provision-apps.sh` refuses to start while the endpoint or the path is missing and asks for the
credentials, and `deploy-apps.sh` refuses a deploy while OpenBao lacks them. `piri init` copies the
credentials into the config file it writes on the `piri` dataset, which the pool's encryption
covers.

## Chain, telemetry and tests

The node runs on the Calibration testnet, as central's production stage does for now. It pushes
logs, metrics and traces to the one Grafana Cloud stack every appliance reports to.

GitHub CI runs the smoke test against the node as it does for dev and staging: after every push to
this repository, after every production deploy of central and each hour. The end-to-end test does
not run for the production stage until it has a credential that cannot reach customer tenants
(FIL-1491). The node joins the tests once it is provisioned and a smoke test run by hand passes.

## The database VPN

A service on the node reaches a database in central's VPC over two IPsec tunnels to central's AWS
Site-to-Site VPN. `scripts/host/setup-vpn.sh` builds the node's half: strongSwan, one route for the
database's network alone, and a health check that moves the route to the other tunnel when one
goes down. UFW gains rules only for the two tunnel endpoints, and traffic arriving through a tunnel
is dropped unless it answers a connection the node opened. Every site-specific value is an input at
provisioning time, because this repository is public.

## The import service

The import service runs as a Compose service of its own in the node's apps project and reaches its
ledger database through the VPN. It publishes one port, which an nftables table of the node's own
admits only from a list of client addresses kept on the host. With an empty list the port is closed
to everyone. `scripts/host/deploy-import.sh` deploys it apart from Piri and Ingot and leaves it
stopped while any of its settings is still a placeholder. The service reads the site secret its
pack keys derive from as a file, which the deploy renders from the node's OpenBao onto a
memory-backed directory.

## Setting up the pools

As root, after checking with `wipefs -n` that both drives are blank:

```sh
apt install -y zfsutils-linux gdisk

install -d -m 700 /etc/zfs/keys
(umask 077; openssl rand -hex 32 | tr -d '\n' > /etc/zfs/keys/data.key)
cat /etc/zfs/keys/data.key; echo   # copy into the password manager now

D1=/dev/disk/by-id/nvme-<first drive>
D2=/dev/disk/by-id/nvme-<second drive>
for d in "$D1" "$D2"; do
  sgdisk -a 2048 \
    -n 1:2048:+1T -t 1:BF01 -c 1:filone-state \
    -n 2:0:0        -t 2:BF01 -c 2:filone-cache "$d"
done
udevadm settle

COMMON='-o ashift=12 -o autotrim=on -O compression=lz4 -O atime=off -O xattr=sa -O acltype=posixacl
  -O encryption=aes-256-gcm -O keyformat=hex -O keylocation=file:///etc/zfs/keys/data.key'
zpool create $COMMON -O mountpoint=/mnt/data data mirror "$D1-part1" "$D2-part1"
zpool create $COMMON -o failmode=continue -O mountpoint=none blobcache "$D1-part2" "$D2-part2"
```

Use the drives' `nvme-<model>_<serial>` names, not the `_1` aliases beside them. `sgdisk -n 2:0:0`
gives partition 2 the rest of the drive. Naming no vdev type makes each partition-2 a top-level
vdev of its own, a stripe.

The cache dataset mounts inside `data/fil-one/ingot`, so that dataset comes first. Bootstrap
creates the other datasets under it later and leaves the two that exist as they are:

```sh
zfs create -p data/fil-one/ingot
zfs create -o recordsize=1M -o mountpoint=/mnt/data/fil-one/ingot/blobs blobcache/blobs
```

The repository holds the key unit and the Docker drop-in in `nodes/prod/us-east-2/host/`, and
bootstrap compares the installed files with those. The key unit,
`/etc/systemd/system/zfs-load-key-data.service`:

```ini
[Unit]
Description=Load the ZFS encryption keys for the data and blobcache pools
DefaultDependencies=no
After=zfs-import.target
Before=zfs-mount.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'zfs get -H -o value keystatus data | grep -qx available || zfs load-key data'
ExecStart=/bin/sh -c 'zfs get -H -o value keystatus blobcache | grep -qx available || zfs load-key blobcache'

[Install]
WantedBy=zfs-mount.service
```

The Docker drop-in, `/etc/systemd/system/docker.service.d/10-zfs-mounted.conf`:

```ini
[Unit]
Wants=zfs-mount.service
After=zfs-mount.service

[Service]
ExecStartPre=/bin/sh -c 'zfs list -H -o name data blobcache/blobs >/dev/null && ! zfs get -H -r -t filesystem -o value mounted data blobcache/blobs | grep -vqx yes'
```

```sh
cd /opt/fil-one/infra-nodes
install -m 0644 nodes/prod/us-east-2/host/zfs-load-key-data.service /etc/systemd/system/
install -d -m 0755 /etc/systemd/system/docker.service.d
install -m 0644 nodes/prod/us-east-2/host/10-zfs-mounted.conf /etc/systemd/system/docker.service.d/
systemctl daemon-reload
systemctl enable zfs-load-key-data.service
```

Before anything writes to the pools, check that the keys load from the file. Exporting and
re-importing the pools leaves them as they are at boot, locked and unmounted:

```sh
zpool export blobcache
zpool export data
zpool import data
zpool import blobcache
systemctl restart zfs-load-key-data.service zfs-mount.service
zfs get -r -t filesystem keystatus,mounted data blobcache   # every key available; all mounted but blobcache itself
```

A reboot at a quiet moment confirms the boot order.
