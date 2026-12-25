# infra-nodes

Deployment configuration for FilOne Appliance nodes: the regional half of the Forge network.

An appliance is one Piri storage node per storage volume and one Ingot S3 gateway in front of them,
running under Docker Compose on a single host, with the local OpenBao and Postgres they need. Prod
runs Grafana Alloy in the platform project; staging uses the host-owned Alloy service. Central
services live in [infra-central](https://github.com/fil-forge/infra-central); a node talks to them
over public HTTPS and unseals its OpenBao against theirs.

Two nodes: `staging/eu-central-3`, a bare-metal Servers.com appliance paired with infra-central's
staging stage; and `prod/us-east-2`, a bare-metal appliance on the IST-1 host paired with the prod
stage.

## Contents

- [How a node fits together](#how-a-node-fits-together)
- [Repository layout](#repository-layout)
- [How a change reaches a node](#how-a-change-reaches-a-node)
- [Secrets](#secrets)
- [Bringing up a node](#bringing-up-a-node)
- [Before production](#before-production)
- [Development](#development)
- [Related](#related)

## How a node fits together

```
                         Caddy  (80/443, ACME)
                           │
          ┌────────────────┴─────────────┐
 piri-<n>.<region>.<forge>      s3.<region>.<content>
          │                              │
  piri-0 … piri-5 ◄────────────────── Ingot
          │                              │
          ├────────── Postgres ──────────┘
          │              │
     chain.love      OpenBao ──── unseals against ssm.<forge> (infra-central)
```

On the staging node `<forge>` is `staging.fil-forge.com`, `<content>` is
`staging.filonecontent.com` and `<region>` is `eu-central-3`. The Piris and the central services
answer on the Forge domain; Ingot answers on the content one, and that hostname with `did:web:` in
front is the identity central addresses its delegation to. Both names come from [RFC 16][rfc-16].
Each Piri is a storage node of its own, with its own key, wallet and database; sprue spreads
uploads across them. Staging runs six Piris on one data disk, as Reed-Solomon 4+2 needs. Prod runs one Piri, whose blobs go
to object storage over S3.
[The decision record](docs/decisions/2026-10-multiple-piri-per-appliance.md) explains the layout.

[rfc-16]: https://github.com/fil-one/RFC/blob/main/rfcs/2026-07-forge-service-identities.md

Two Compose projects. **platform** is OpenBao and Postgres; prod also runs Caddy and Alloy there,
while staging imports its Caddy configuration into the host-owned service and uses its host-owned
Alloy. **apps** is the Piris and Ingot. They are separate because they restart on different terms:
an apps deploy restarts only the apps whose files changed, one Piri at a time, while a platform
deploy that has anything to apply stops all of them first, because they run on top of Postgres and
Caddy. Both wait for the Piris' proving windows.

The Piris, Ingot, Postgres and OpenBao publish no public ports. On prod, Caddy reaches the apps on
the shared `filone` Docker network. On staging, the Piris and Ingot bind only to host loopback and
the host-owned Caddy proxies them; OpenBao is not on the Docker network.

### Postgres's socket

Postgres's unix socket is on the host in `/run/fil-one/postgres`, for `appliancectl`. Whoever
connects to it is `admin` without a password, because the image trusts local connections. So two
modes keep it to root and to Postgres's own user: Postgres creates the socket with
`unix_socket_permissions=0700`, and only root can enter `/run/fil-one`, whatever another user or
program on the host shares with the container's uid 999. The bind belongs to the Postgres service
alone, and `make check-postgres-socket` fails when another service has it. The base backup's
container has it too, since it takes every mount of Postgres's, and runs as the same user.

The bind and the setting are part of Postgres's definition. The first platform deploy that has them
recreates Postgres once on each machine that runs it, behind each Piri's proving gate with the apps
stopped.

## Repository layout

```
terraform/
  modules/
    shared/constants/   account ids, the state bucket name
    tfstate/            the state bucket, created by the bootstrap root
  envs/
    bootstrap/nonprod/  applied by hand, once per account
    staging/
      eu-central-3/     DNS records for the bare-metal staging appliance
nodes/
  staging/
    eu-central-3/
      node.env          everything about this node that is not a secret
      platform/         OpenBao, Postgres
      apps/             the Piris, Ingot
      machines/
        a/, b/          each machine's paths, OpenBao address and certificate, and
                        image pins of its own during a rolling upgrade
  prod/
    us-east-2/          the same three, for the prod appliance, with Caddy and
                        Alloy in its platform project
scripts/
  host/                 run on the node: provision, deploy, reconcile, keygen, onboarding
  ci/                   run by the workflows, and by a person at a terminal
    test-nodes/         helpers that only one workflow runs, in a directory named after it
systemd/                the reconcile timer and the seal-token renewal timer
docs/
  RUNBOOK.md            bringing a node up, and what to do when it will not
  observability.md      what ships to Grafana, and the queries that find it
  decisions/            why the node is shaped the way it is
```

A node's directory under `nodes/` is its name: `FILONE_NODE` in `/etc/fil-one/node.conf` is the
path, nested by region label: `staging/eu-central-3`, `prod/us-east-2`.

A node can run on more than one machine, each named by a letter. `FILONE_MACHINE` in the machine's
`node.conf` says which one the box is, and `machines/<letter>/machine.env` is read after `node.env`.
A node without `machines/`, prod/us-east-2 today, runs on `node.env` alone.
[The machines record](docs/decisions/2026-12-machines-of-a-node.md) says how the machines share the
node's OpenBao. [The entry point record](docs/decisions/2026-12-staging-entry-point.md) says how
staging routes clients to one machine or the other.

Each node owns its Compose files and templates rather than sharing a parameterized stack. A change
is made on one node, watched, and copied to the next; a shared stack would change every node at the
same instant, which is the failure this layout exists to prevent. Node state is its directory in
git.

## How a change reaches a node

Merge it. `filone-reconcile.timer` fetches `origin/main` every five minutes, works out whether the
new commits touch the platform project, the apps project or neither, and runs only those deploys.

An image bump starts in the service repository rather than here. When piri or ingot publishes a new
`:main` image, its publish workflow dispatches the digest to
[`bump-deployed-image.yml`](.github/workflows/bump-deployed-image.yml), which rewrites the one line
in `nodes/staging/eu-central-3/apps/versions.env` and opens a pull request with auto-merge armed.
The required checks still gate it. Merging queues the image; the staging node deploys it on its next
pass.

A prod node takes staging's pins only when a person merges its promotion pull request, which
[`promote-prod.yml`](.github/workflows/promote-prod.yml) rebuilds on each commit staging passes
Test nodes on. Each prod node has its own, so regions upgrade one at a time
([RFC](https://github.com/fil-one/RFC/blob/main/rfcs/2026-11-continuous-deployment-to-staging.md)).

An apps deploy waits for `piri status upgrade-check` to report a safe window before restarting each
Piri, so an image bump never costs a proof. The gate runs on staging too, because a mechanism that
only runs in production is a mechanism nobody has tested.

Each completed pass stamps `deploy_last_success_timestamp`, which Alloy ships to Grafana Cloud. It
is stamped even when nothing was deployed, because it exists to go stale when the node stops
reconciling.

The node also publishes what it is running, at
`https://<every piri hostname>/.well-known/filone-node-status.json`: the commit each pass and each
project last stamped, and the image digest each Piri and Ingot is actually on. `reconcile` is the
commit the node has reached, stamped on every pass; `apps` and `platform` move only when that
project deploys. The digests are read off the containers, so a pin the node never applied shows up
as a mismatch.

## Secrets

Every secret a node holds is in the OpenBao on that node, except the unseal token that unseals it
and the certificates Caddy manages itself. That OpenBao unseals by asking the central one to decrypt
its seal key. Revoking the node's token at central and restarting it leaves it sealed and serving
nothing: that is the kill lever.

Keys are generated on the node and never leave it. Provisioning creates the two Ed25519 identities,
the EVM owner wallet and every password directly into the local OpenBao. The operator supplies three
things by hand and nothing else: the wrapping tokens the unseal token and, on a node that takes
backups, the backup key are claimed with, the chain.love access token and the Grafana Cloud push
token.

Piri and Ingot read their configuration from files, secrets included, so the deploy scripts render
what they need into `/run/fil-one/secrets` — a root-only tmpfs, mounted read-only into the
containers, re-rendered on every deploy and compared by content so an unchanged deploy restarts
nothing. Nothing secret is written to a disk that survives a reboot.

## Bringing up a node

Six steps, in [docs/RUNBOOK.md](docs/RUNBOOK.md) with the commands:

1. Apply `terraform/envs/bootstrap/nonprod` by hand, once per account.
2. Prepare the host. For staging, apply the DNS-only `terraform/envs/staging/eu-central-3` root,
   configure Caddy's public and Docker-only firewall rules, and run
   `scripts/host/bootstrap-staging-eu-central-3.sh` on the server. The staging runbook has the
   exact UFW rules. For prod, run `scripts/host/bootstrap-prod-us-east-2.sh` on the host.
3. Have central mint the unseal token, which is bound to the host's fixed address, and on a node
   that takes backups the backup key, and send back the wrapping tokens that claim them.
4. Run `provision-platform.sh` on the node: initialise OpenBao, store and check the backup key, install the
   identity tooling, generate keys, start the platform.
5. Run `onboarding-request.sh`, send what it prints to Forge Central, and install the delegation
   they return with `store-hilt-proof.sh`. Then run `provision-apps.sh`.
6. Enable `filone-reconcile.timer` and `filone-seal-token-renew.timer`.

Steps 3 and 5 are a conversation with Forge Central. Each side sends the other what it cannot
produce itself, and neither needs a credential for the other's account.

## Before production

What this repository should have before a node carries anything that matters. Each is tracked in
Linear.

**A backup strategy.** Staging uploads a daily OpenBao raft snapshot to central's backup bucket, and
another after each write to OpenBao. [Restore the appliance's OpenBao from a
snapshot](docs/runbook/restore-openbao-from-snapshot.md) brings a lost store back, and [FIL-1166][]
tracks the first restore drill on staging. Both nodes archive Postgres's WAL to the same bucket and
take daily base backups there, since 2026-12-13; [the archive's decision
record](docs/decisions/2026-12-postgres-wal-archive.md) covers how, and a point-in-time restore
from staging's archive has worked. Postgres replication is [FIL-807][].

**Piri and Ingot reading their secrets from OpenBao.** Ingot already reads the region key from
OpenBao's transit engine over a unix socket; everything else is still a file rendered into a tmpfs
by the deploy scripts. [FIL-1167][] is Piri, [FIL-1168][] is Ingot, and [FIL-1183][] removes the
rendering step once both have landed.

**A decision about who owns the reverse proxy.** Prod runs Caddy in its own Compose project; staging
imports a snippet into the host's. A production node on hardware belonging to a storage provider
takes the staging arrangement. Caddy is the only component that sees a request before Piri or Ingot, and the only
one that sees a request they never answered, so a proxy we do not control takes certificate expiry,
error rate and latency with it. [FIL-1385][] is the decision; [FIL-1384][] is the part worth doing
whichever way it goes.

[FIL-1166]: https://linear.app/filecoin-foundation/issue/FIL-1166
[FIL-807]: https://linear.app/filecoin-foundation/issue/FIL-807
[FIL-1167]: https://linear.app/filecoin-foundation/issue/FIL-1167
[FIL-1168]: https://linear.app/filecoin-foundation/issue/FIL-1168
[FIL-1183]: https://linear.app/filecoin-foundation/issue/FIL-1183
[FIL-1384]: https://linear.app/filecoin-foundation/issue/FIL-1384
[FIL-1385]: https://linear.app/filecoin-foundation/issue/FIL-1385

## Development

`tofu`, `docker`, `shellcheck`, and bash 4.4 or later first on `PATH`. The bash macOS ships
is 3.2, so on a Mac run `brew install bash`; the host scripts and their tests stop with an
error under an older one. There is nothing to build.

```sh
make check
```

That is `check-tofu`, `check-shell`, `check-script-tests`, `check-compose` and
`check-bind-mounts`, the targets the jobs in [`check.yml`](.github/workflows/check.yml) run; the
jobs run nothing else, so CI checks what a laptop does. `check-script-tests` runs every
`*.test.sh` in the repository, wherever it sits, and `check-shell` lints them.

`make test` is `check-script-tests` alone. It runs the test files side by side, one per CPU core,
prints a line as each starts and ends, and shows a file's output only when it fails. `JOBS=1`
runs them one after another, and `VERBOSE=1` shows every file's output. A single file runs on its
own with `bash scripts/host/tests/<name>.test.sh`.

Every OpenTofu root is OpenTofu-only, enforced by a `versions.tf` that no Terraform release
satisfies. Running `terraform` in one of these directories stops at that constraint rather than
writing a state file OpenTofu then refuses to read.

### Dependency updates

Dependabot opens the pull requests, `.github/dependabot.yml` says which and how often, and
[`auto-merge-dependabot.yml`](.github/workflows/auto-merge-dependabot.yml) merges the ones that are
minor or patch bumps. The merge is squashed and armed through `fil-forge-bot`, so `main` moves only
after `tofu`, `shell` and `compose` have passed, and the nodes pull it on the next reconcile like
any other merge.

A major bump stays open for someone to read. So does a group whose highest change is a major, and so
does any Dependabot branch whose first commit Dependabot did not write.

The workflow runs on `pull_request`, so a Dependabot run reads its secrets from the Dependabot store.
`FORGE_BOT_PRIVATE_KEY` is a fil-forge organization secret in both the Actions and the Dependabot
store, and rotating the key means updating both. Dependabot waits a week before proposing a new
action release, because the workflow runs the releases a bump proposes while holding that key.

Dependabot rebases its pull requests in place, and the workflow runs again on each new head, so a
branch that stops qualifying also loses the auto-merge it was given earlier. Each auto-merge is
bound to the head the workflow inspected, which is what stops a head that arrives mid-run from
merging on the previous head's decision.

The container images are outside all of this, and no ecosystem reads them. Piri and Ingot have a
mechanism of their own: each dispatches its new digest here when it publishes, which is
[how a change reaches a node](#how-a-change-reaches-a-node) above. The platform images are a hand
edit: `nodes/prod/us-east-2/platform/versions.env` pins digests, and
`nodes/staging/eu-central-3/platform/versions.env` pins Postgres by digest and names OpenBao by a
mutable tag. Automated bump pull requests for them are [FIL-1165][].

[FIL-1165]: https://linear.app/filecoin-foundation/issue/FIL-1165

## Related

- [infra-central](https://github.com/fil-forge/infra-central) — the services a node registers with,
  and the OpenBao it unseals against
- [smelt](https://github.com/fil-forge/smelt) — the single-VM staging deployment these Compose files
  come from
- [piri](https://github.com/fil-forge/piri), [ingot](https://github.com/fil-forge/ingot) — the two
  services a node exists to run
- [docs/decisions/2026-08-initial-design.md](docs/decisions/2026-08-initial-design.md) — why the node
  is shaped this way
