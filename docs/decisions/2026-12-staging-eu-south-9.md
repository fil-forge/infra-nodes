# `staging/eu-south-9`, a drill node for active/standby failover

`staging/eu-south-9` is a staging node on two identical bare-metal servers in Madrid. It exists to
rehearse failing over from an active machine to a standby, the procedure in
[fil-one/RFC#49](https://github.com/fil-one/RFC/pull/49) (Shortcut sc-1548), on a node whose loss
costs nothing. It pairs with infra-central's staging stage, on Filecoin Calibration, like
`staging/eu-central-3`. The region label follows the [initial
design](2026-08-initial-design.md#the-region-label-is-us-east-9)'s rule for non-production stages: a
name AWS does not use.

Piri answers at `piri-0.eu-south-9.staging.fil-forge.com` and Ingot at
`s3.eu-south-9.staging.filonecontent.com`.

## The machines

| Machine | Host | Address | Starts as |
|---|---|---|---|
| `a` | filorg-2 | 89.222.104.194 | active: OpenBao (starts the store), Postgres, Caddy, Alloy, Piri, Ingot |
| `b` | filorg-3 | 89.222.104.193 | standby: OpenBao as a Raft non-voter, Alloy |

A third server will join later as machine `c`.

Both are Supermicro servers with 32 cores, 123 GiB of RAM and two NVMe drives, running Ubuntu 26.04
on x86_64. The OS is on a 20 GB mdadm RAID1. The rest of both drives is an encrypted ZFS mirror,
`data`, made by hand with [prod/us-east-2's pool options](2026-11-prod-us-east-2.md#the-pools):
`aes-256-gcm`, key file `/etc/zfs/keys/data.key`, mount point `/mnt/data`, about 845 GiB usable,
unlocked at boot by `zfs-load-key-data.service`. There is no second pool. Caddy and Alloy run in the
platform project, as on prod.

The machines share 89.222.104.192/28 on `enp1s0f1np1`, gateway .206, and reach each other on their
public addresses, so OpenBao's peer link runs over ports 8210 and 8201 behind
`openbao-firewall.sh`, as on `staging/eu-central-3` ([the machines
record](2026-12-machines-of-a-node.md#the-openbao-peer-link)).

Machine `b`'s `node.conf` sets `FILONE_POSTGRES=false`. The platform project then adds
`without-postgres.yml`, which takes Postgres, postgres-init and Caddy out. Caddy goes with Postgres
because it fronts the apps, which a machine without Postgres does not run. Alloy finds Caddy through
Docker, so one `config.alloy` serves both machines without reporting a Caddy the standby does not
run.

## One bootstrap for both machines

`scripts/host/bootstrap-staging-eu-south-9.sh <a|b>` is `bootstrap-prod-us-east-2.sh` without the
cache pool. It checks the existing `data` pool against prod's options, the key unit and the Docker
drop-in in `nodes/staging/eu-south-9/host/`, the tools the host scripts use, Docker and the UFW rule
admitting SSH from `JUMP_HOST_ADDRESS`, before it changes anything. It installs the key unit and
the drop-in where they are missing, and refuses to replace ones that differ. It creates the same
datasets on both machines, so either can run the apps after a failover. On machine `b`'s first run
it writes `FILONE_POSTGRES=false`; a later run keeps whatever `node.conf` holds.

The pool holds Postgres, OpenBao, Piri's blobs and Ingot's cache together:

| Dataset | Holds | Size |
|---|---|---|
| `data/fil-one/control/postgres` | the Postgres cluster | reservation, 25% of the pool |
| `data/fil-one/control/openbao` | OpenBao's raft store | reservation, 10 GiB |
| `data/fil-one/control/state` | reconcile's state and the node's status document | quota, 50 GiB |
| `data/fil-one/control/caddy` | Caddy's certificates and ACME account keys | quota, 1 GiB |
| `data/fil-one/control/alloy` | Alloy's write-ahead log | quota, 10 GiB |
| `data/fil-one/piri` | Piri's config, wallet key store and blobs | quota, 35% of the pool |
| `data/fil-one/ingot/segments` | Ingot's catalog log | quota, 50 GiB |
| `data/fil-one/ingot/blobs` | Ingot's data directory and cache | quota, 128 GiB |

`INGOT_LOCAL_BLOB_MAX_BYTES` is 80% of `ingot/blobs`'s quota, leaving room for bodies in flight. The
ZFS ARC is capped at 64 GiB of the 123 GiB, which leaves the containers' limits on the active
machine, about 34 GiB, and room for the kernel.

## What the node does not run

One Piri, `piri-0`, keeping its blobs on the pool as `staging/eu-central-3`'s do. Ingot stores bodies
whole: with one Piri there are no failure domains to code across. No Bucket Intelligence and no
import service: `deploy-rag.sh` and `deploy-import.sh` do nothing on a node whose compose file has
neither, as on prod and on staging.

The bump workflow pins `staging/eu-central-3` alone, so this node's app pins are a hand edit, or
`scripts/ci/set-node-pin.sh --node staging/eu-south-9`. Its node.env sets `FILONE_TESTED=false`, so
Test nodes leaves it out until it is provisioned and a smoke test run by hand passes.

## What bring-up needs from outside the node's files

- **Central's staging appliances.** `eu-south-9 = { a = "89.222.104.194", b = "89.222.104.193" }` in
  infra-central's `terraform/envs/staging/platform/terraform.tfvars`. That creates the transit key
  `appliance-unseal-eu-south-9` the node's `bao.hcl` names, the IAM user the node writes backups
  as, and the signing service's admission of both addresses.
- **Unseal tokens and the backup key.** `make mint-appliance-credentials STAGE=staging
  REGION=eu-south-9 MACHINE=a`, and again with `MACHINE=b`, in infra-central.
- **DNS.** Apply `terraform/envs/staging/eu-south-9`, which points both names at machine `a`. A
  failover to `b` changes the address there and applies it again.
- **Wallets.** `PAYER_ADDRESS` and `PAYEE_ADDRESS` are `PLACEHOLDER` until this node's own
  Calibration wallets exist; `deploy-apps.sh` refuses to run until both are set. The payer needs its
  Filecoin Pay deposit, FWSS approval and the signing service's session key, as on
  `staging/eu-central-3`.
- **Onboarding.** `onboarding-request.sh` on machine `a`, sent to Forge Central, then
  `store-hilt-proof.sh` and `provision-apps.sh`, as in the [runbook](../RUNBOOK.md).
- **OpenBao certificates.** Each machine generates its own with `openbao-peer-cert.sh init`, and
  its certificate is committed as `machines/<letter>/openbao.crt`
  ([runbook](../runbook/add-machine-to-node.md)). Machine `a` runs
  `provision-platform.sh --first-machine`; machine `b` joins with `join-openbao.sh a`.
- **Grafana.** The node's appliance and machines in infra-central's `live_appliances`,
  `live_machines` and `zfs_pool_appliances`, so its alerts cover it.
