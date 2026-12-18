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

`prod/us-east-2` is the first production FilOne appliance. It runs on IST-1, a provider's
bare-metal machine with Ubuntu 26.04, and keeps its state on an encrypted ZFS mirror of the host's
two NVMe drives. It runs one Piri, whose blobs go to the site's disk array over an S3 interface,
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

## The pool

The two 7.68 TB NVMe drives form one ZFS mirror, a pool named `data` mounted at `/mnt/data`, with
about 6.9 TiB usable. Either drive can fail without losing data or stopping the node. The operating
system stays on its own disk. The node's control and data directories go on the pool, under
`/mnt/data/fil-one`.

| Setting | Value | Why |
|---|---|---|
| Layout | a mirror of both NVMe drives, named by `/dev/disk/by-id` | `nvme0n1`-style names can change between boots |
| `ashift` | 12 | 4 KiB blocks, which suits NVMe; fixed at creation |
| `autotrim` | on | returns freed space to the SSDs |
| `compression` | lz4 | costs almost no CPU and usually saves space |
| `atime` | off | no metadata write on every read |
| `xattr`, `acltype` | `sa`, `posixacl` | the usual settings for Linux |

Ubuntu's ZFS package scrubs the pool on the second Sunday of each month and trims it on the first.

After one drive fails, the pool and the containers keep running. The node therefore reports the
pool's state, its scrub results and its error counters, and central alerts on them, so that
on-call replaces the drive before a second failure loses the pool. `docs/observability.md` lists
the series.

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

The whole pool is encrypted with ZFS native encryption (`aes-256-gcm`), set on the pool's root
dataset so that everything created on the pool inherits it. The key is 64 hex characters in
`/etc/zfs/keys/data.key` on the OS disk, readable by root only. A copy is kept in the team password
manager, because without the key the pool's data cannot be read and a failed OS disk would take the
only copy with it. The key loads unattended at boot, so the node comes back after a reboot with nobody at
the console.

This protects the data on the NVMe drives when they leave the machine without the OS disk, for
example on a drive return. It does not protect against someone who has the OS disk, the whole
machine or root on it, because the OS disk holds the key and the node's tokens unencrypted.

## Unlocking at boot

Ubuntu 26.04, with ZFS 2.4, ships `zfs-load-key.service` masked, so nothing loads a key file at boot on its own. A
local unit, `zfs-load-key-data.service`, loads the key before `zfs-mount.service` mounts
the pool.

Docker must not start the containers before the pool is mounted, or Postgres would initialise a
new, empty cluster on the OS disk. Two checks prevent that. The node's Compose files set
`create_host_path: false` on every bind of data, under `/mnt` or `/var/lib/fil-one`, so a container
fails to start when its directory is missing ([#252](https://github.com/fil-forge/infra-nodes/pull/252)). That check passes when a
dataset is unmounted but its mount point still exists as an empty directory in the dataset above
it. So a drop-in for `docker.service` also makes Docker wait for `zfs-mount.service` and refuse to
start while the pool is missing or any dataset on it is unmounted. Once the pool is fixed,
`systemctl reset-failed docker.service docker.socket` clears the failed starts so Docker can start
again.

The bootstrap script's test also fails when a bind under `/mnt` in the node's Compose files lies
outside the datasets bootstrap creates.

## The checkout

The node's checkout of this repository is at `/opt/fil-one/infra-nodes` on the OS disk, the path
the cloud nodes use. The node's bootstrap refuses to run from anywhere else.

The checkout holds no state. Secrets are rendered to a tmpfs, the node's state is on the pool, and
the repository is public, so the pool's encryption and redundancy protect nothing in it. On the OS
disk the scripts are still there when the pool is locked or missing, which on a host with no
console is when the person repairing it needs them. A lost OS disk takes the pool's key file, the
node's configuration under `/etc` and the systemd units with it, so bootstrap runs again either
way, and cloning again is one command.

A checkout on the pool would also need a dataset of its own, created by hand before the bootstrap
that creates the datasets: bootstrap gives `data/fil-one` the mount point `/mnt/data/fil-one`,
the directory a checkout cloned below that path would already occupy.

## Datasets

The pool is created with its root dataset only. Bootstrap creates one dataset under `data/fil-one`
for each kind of state, mounted at the same path under `/mnt/data/fil-one`, following the fast pool
layout in the
[appliance layout RFC](https://github.com/fil-one/RFC/blob/f0a3e7ad24a4a946cc05838bcce9a05a3bc84ba6/rfcs/2026-10-appliance-layout-and-disaster-recovery.md#fast-pool).

| Dataset | Holds | Size |
|---|---|---|
| `control/postgres` | the Postgres cluster | reservation, 20% of the pool |
| `control/openbao` | OpenBao's raft store | reservation, 10 GiB |
| `control/state` | reconcile's state, the node's status document and the deploy metrics | quota, 50 GiB |
| `control/caddy` | Caddy's certificates and ACME account keys | quota, 1 GiB |
| `control/alloy` | the write-ahead log Alloy buffers telemetry in | quota, 10 GiB |
| `piri` | Piri's config and the key store holding its wallet key | quota, 50 GiB |
| `ingot/segments` | Ingot's segments | quota, 5% of the pool |
| `ingot/blobs` | Ingot's spool and cache | quota, 50% of the pool; 1 MiB records |

A reservation keeps space for Postgres and OpenBao however full the rest of the pool gets. A quota
stops one kind of state from growing into the space the others share. The quotas of
`control/caddy` and `control/alloy` are a first guess, to be corrected once the node has run.

OpenBao's store is the `control/openbao` dataset's own mount point, which cannot be renamed. A
restore that moves a damaged store aside therefore copies its contents aside and empties the
directory. The files move only while OpenBao is stopped, and the move refuses to run while its
container is running.

Ingot's byte budget for its spool and cache, `INGOT_LOCAL_BLOB_MAX_BYTES`, is 80% of the
`ingot/blobs` quota. Request bodies in flight are written above the budget and need room there, and
central pages when an Ingot volume has less than 10% free. Bootstrap prints the value, and
`node.env` commits it before the apps are provisioned: `provision-apps.sh` refuses to start
without it. The 2026-11-20 run printed 3071760610099, 80% of the 3839700762624-byte quota.

## Ingot's cache uses 1 MiB records

`ingot/blobs` is created with `recordsize=1M`. The other datasets keep the pool's 128K default.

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

A record size applies only to files created after it is set. Files already in the cache keep
128K records until Ingot evicts them, so the change takes full effect once about 3.07 TB of new
cache has been written. The logical rate is the dirty bytes per completed transaction group in
`/proc/spl/kstat/zfs/data/txgs` over the groups' open time, and the per-drive rate is
`rate(node_disk_written_bytes_total{device=~"nvme[01]n1"}[1h])` in Grafana. If the pool still
accepts at most about 0.76 GB/s of logical writes at the same hour of day after that, the record
size was not the limit. To reverse it, run `zfs set recordsize=128K
data/fil-one/ingot/blobs` and drop the record size from the datasets table in
`scripts/host/bootstrap-prod-us-east-2.sh`; the cache turns back over the same way.

## Bootstrap changes nothing it did not create

`scripts/host/bootstrap-prod-us-east-2.sh` first checks the host against this record: the pool, its
encryption and key file, the key unit, the Docker drop-in and the SSH rule. A failed check names
itself and stops the run before anything changes.

An existing dataset whose reservation, quota, mount point or, for `ingot/blobs`, record size
differs from the table above, that is unmounted, that has `canmount` set to anything but `on` and so would stay unmounted after a reboot,
or that has an encryption root other than the pool, which the key unit would not unlock, is reported
and left alone. So is a quota or reservation on the pool's root dataset or on a dataset above the
six: a quota there caps them all together, and a reservation takes space they were promised. So is an existing `/etc/docker/daemon.json` that differs from the log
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

## Setting up the pool

As root, after checking with `wipefs -n` that both drives are blank:

```sh
apt install -y zfsutils-linux

install -d -m 700 /etc/zfs/keys
(umask 077; openssl rand -hex 32 | tr -d '\n' > /etc/zfs/keys/data.key)
cat /etc/zfs/keys/data.key; echo   # copy into the password manager now

zpool create -o ashift=12 -o autotrim=on \
  -O compression=lz4 -O atime=off -O xattr=sa -O acltype=posixacl \
  -O encryption=aes-256-gcm -O keyformat=hex -O keylocation=file:///etc/zfs/keys/data.key \
  -O mountpoint=/mnt/data \
  data mirror /dev/disk/by-id/nvme-<first drive> /dev/disk/by-id/nvme-<second drive>
```

The key unit, `/etc/systemd/system/zfs-load-key-data.service`:

```ini
[Unit]
Description=Load the ZFS encryption key for the data pool
DefaultDependencies=no
After=zfs-import.target
Before=zfs-mount.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'zfs get -H -o value keystatus data | grep -qx available || zfs load-key data'

[Install]
WantedBy=zfs-mount.service
```

The Docker drop-in, `/etc/systemd/system/docker.service.d/10-zfs-mounted.conf`:

```ini
[Unit]
Wants=zfs-mount.service
After=zfs-mount.service

[Service]
ExecStartPre=/bin/sh -c 'zfs list -H -o name data >/dev/null && ! zfs get -H -r -t filesystem -o value mounted data | grep -vqx yes'
```

```sh
systemctl daemon-reload
systemctl enable zfs-load-key-data.service
```

Before anything writes to the pool, check that the key loads from the file. Exporting and
re-importing the pool leaves it as it is at boot, locked and unmounted:

```sh
zpool export data
zpool import data
systemctl restart zfs-load-key-data.service zfs-mount.service
zfs get -r -t filesystem keystatus,mounted data   # available, yes
```

A reboot at a quiet moment confirms the boot order.
