# appliancectl

`appliancectl` is a Go binary for the operations of an appliance that check state and handle failure
more than they run commands in order. It is a port of four scripts in `scripts/host/`:

| Script | Command |
| --- | --- |
| `promote-openbao.sh` | `appliancectl openbao promote` |
| `switchover-openbao.sh <letter>` | `appliancectl openbao switchover <letter>` |
| `rejoin-openbao.sh <letter>` | `appliancectl openbao rejoin <letter>` |
| `active-role.sh status`, `resume`, `stand-down`, ... | `appliancectl active-role status`, `resume`, `stand-down`, ... |

`appliancectl postgres promote`, `step-down` and `rejoin <letter>` have no script: they exist in the
binary alone, so [moving the Postgres primary](runbook/move-postgres-primary.md) needs a machine
that has installed it.

`appliancectl blob-sync` has no script either. Reconcile and sshd call it, so
[syncing the Piri blobs](runbook/sync-piri-blobs.md) needs both machines to have installed it.

`appliancectl standby status` and `check` have no script. `status` shows an operator what decides a
failover, and writes no file. It exits 1 when the standby is not ready or the machine is not a
standby, with no `ERROR:` line, because the screen says why.
[Decide whether to fail over](runbook/decide-failover.md) says how to read it.

`filone-standby-check.timer` runs `check` every five minutes on both machines of a node, and it
reports whether the one without the active role could take it. It keeps the other machine's last
answers in `standby-peer-answers.json` on the control volume.
[Standby readiness](observability.md#standby-readiness) lists the checks and the metrics. Reconcile
enables the timer once `appliancectl --help` lists the command.

**The scripts are still what runs.** Each machine installs `appliancectl` by itself, and nothing
calls it for those four yet: the runbooks, the systemd units and reconcile call the scripts. Those
move to the binary, and the scripts are deleted, once every machine has it. Until then a change to
one of the scripts needs the same change in `appliancectl/`.

The binary still runs `join-openbao.sh`, `openbao-firewall.sh` and `seed-postgres-standby.sh` from
the checkout. The rules it shares with the bash scripts, such as what the OpenBao permit and the
gates are, are in
`appliancectl/internal/node` and in `scripts/host/lib.sh` and `lib/openbao.sh`.

## How the commands reach OpenBao, Postgres, Docker and systemd

The commands use Go clients, so they need no `docker`, `bao`, `psql`, `curl` or `systemctl` program
for the calls below:

| What | How |
| --- | --- |
| This machine's OpenBao | its API on the unix socket `/run/fil-one/bao/api.sock`, which only root and OpenBao's own user can open |
| A peer's OpenBao | its API over HTTPS on port 8210. The client trusts the certificate in that machine's `openbao.crt` and nothing else, not the system's certificate authorities either |
| This machine's Postgres | as `admin`, without a password, on the unix socket in `/run/fil-one/postgres`, which only root and Postgres's own user can open ([the socket](../README.md#postgress-socket)) |
| Another machine's Postgres | the replication protocol over TLS on port 5432, as `replicator` with the password OpenBao holds. The client trusts the certificates in the control volume's `postgres-tls/peers.crt` and nothing else |
| Another machine's Caddy | HTTPS at that machine's `OPENBAO_ADDRESS`, under the public hostname of the node's first Piri. The client trusts the system's certificate authorities, as for the two below |
| The chain RPC and Central's registrar | HTTPS to `LOTUS_RPC_URL`, with the node's token in a header, and to `REGISTRAR_URL` |
| Docker | the engine's API on its socket, or at `DOCKER_HOST` when that is set. The client negotiates the API version and needs 1.40 or later |
| systemd | D-Bus on systemd's own socket, `/run/systemd/private`, or on the system bus when that socket refuses |

A token travels only in a request header. `BAO_TOKEN` in the environment replaces the host token,
except for `promote` and for the calls to a peer, which always use the host token. A call to this
machine's OpenBao under a token waits up to 90 seconds, or for as long as `BAO_CLIENT_TIMEOUT` says.
Nothing changes the other limits: 40 seconds for the write with which `promote` looks for a leader,
60 seconds for a call without a token, 5 seconds for each question that finds out whether a peer was
promoted, and 10 seconds for `rejoin` to ask whether the peer leads. The clients read no other `BAO_` setting, and use
no proxy.

Each SQL statement and replication command has a connection of its own, which may take 10 seconds to
open. The statement may take 30 seconds, and `pg_promote`, which waits up to 60 seconds itself, 90.
The client passes on nothing from the `PG` variables of the environment.

The blob sync asks the other machine which of them holds the role over an SSH connection of its own,
without the `ssh` program. It offers the machine's blob-sync key alone and takes only the host key
that `blob-sync install` wrote, of the ed25519 kind. Connecting may take 10 seconds, and a connection
that gives no sign of life for 45 seconds is closed. It reads no SSH configuration.

These stay programs, because no Go client fits them: `docker compose`, the `bash` that reads
`node.conf` and the env files, `openbao-firewall.sh`, `join-openbao.sh`, `seed-postgres-standby.sh`,
the `cp -a` that copies a store with its owners, the `mv` that moves a Postgres cluster aside, which
copies when the two directories are on different filesystems, `zpool list` for the health of a ZFS
pool, and for the blob sync `rsync`, `rrsync` and `sshd -T`. `rsync` runs `ssh` for its transfer.
`blob-sync keygen` makes its SSH key itself, without `ssh-keygen`.

## How it reaches a machine

There are no releases and no version pins. A merge to `main` that changes `appliancectl/` deploys it
to every machine:

1. `.github/workflows/publish-appliancectl.yml` tests and builds it, pushes
   `ghcr.io/fil-forge/infra-nodes/appliancectl` for amd64 and arm64 with the full commit as its tag,
   and signs it. Then it moves the `main` tag, which machines follow. It only ever runs on `main`.
2. Every reconcile pass runs `scripts/host/install-appliancectl.sh`, which pulls the `main` tag.
   When that is not the installed image, it checks the signature, copies the binary to
   `/usr/local/lib/fil-one/appliancectl/<image digest>/` and points `/usr/local/bin/appliancectl` at
   it.

When the registry does not answer or the image cannot be verified, the machine keeps the binary it
has, logs why and tries again on the next pass. The pass itself does not fail. `appliancectl
version` prints the commit it was built from, and [observability.md](observability.md#appliancectl)
has the metrics that show a machine left behind or refusing an image.

To roll back, revert the commit on `main`. Each machine also keeps the build it replaced. To use
that one, stop `filone-reconcile.timer` first, because the next pass installs the latest build
again.

The first publish creates the package. Machines pull without a credential, so an organization owner
has to set the package's visibility to public once.

## The binary and the checkout can differ

Machines take the latest build from `main`, not the one that matches their checkout. The scripts and
the binary on a machine can therefore be one merge apart, in either direction, for a few minutes
after a merge, and for longer when a publish or a pull fails. A node that tracks a feature branch
still runs `main`'s binary.

So a change to a command's arguments, or to a file that both the scripts and the binary read, has to
work with the version before it and the version after it. Add the new form in one merge and remove
the old one in a later merge.

## What a machine trusts

The `main` tag says nothing about who moved it: anyone who can push a package from this repository
can. So a machine installs an image only if [Sigstore](https://docs.sigstore.dev/) says that
`publish-appliancectl.yml`, running on `refs/heads/main` of `fil-forge/infra-nodes`, signed it. The
workflow holds no signing key. GitHub vouches for the running workflow, and Sigstore puts the
workflow's file and ref in a short-lived certificate, which the installer compares exactly.

It refuses an image that nothing signed, and one signed by a run on another branch, an edited copy
of the workflow on a branch, another workflow, or a fork. A signing service that does not answer
counts as a refusal.

The workflow having no trigger but a push to `main` does not replace this check. A branch can edit
its own copy of the workflow and publish from there, so that restriction only prevents mistakes. The
check on the machine is what refuses a build that did not come from `main`.

What is still trusted:

- **What is merged to `main`.** Its protection and reviews are what stand between a change and every
  machine. That includes the actions and Go modules the build uses.
- **GitHub and Sigstore.** GitHub issues the identity, and Sigstore's certificate authority and
  transparency log record it.
- **The verifier.** `scripts/host/cosign.env` pins cosign's image by digest. It runs in a container
  without the host's files or any privilege.
- **Older builds.** A build of `main` stays valid for good. Someone who can push the package can
  move the `main` tag back to one, so a fixed bug could return. The `commit` label of
  `filone_appliancectl_info` shows it.

To upgrade cosign, change the pin in a pull request. The next publish signs with it and each machine
verifies with it. Dependabot does not read that file.

Renaming the workflow or the repository changes the identity, so `install-appliancectl.sh` has to
change in the same merge.

## Tests

`make check-appliancectl` runs them. `scripts/host/tests/active-role.test.sh` covers the script and
the port: `appliancectl/main_test.go` runs it against the binary. On macOS it needs Homebrew's bash
first on `PATH`.

That test replaces the Go clients with ones that run the suite's stub `docker`, `systemctl` and
`curl`, so the suite checks the port's calls as it checks the script's. The tests in
`appliancectl/internal` cover the OpenBao and Docker clients themselves, against servers in the test.
In `make check-appliancectl` the D-Bus calls run against a stand-in.

`internal/node/systemd_live_test.go` runs them against a real systemd and compares each with
`systemctl`. It is left out of the build unless asked for, because it needs root on a Linux machine
with systemd, where it creates and removes units named `appliancectl-live-*`. A container that runs
systemd will do. Build it, copy it there and run it:

```bash
cd appliancectl
CGO_ENABLED=0 GOOS=linux go test -tags systemdlive -c -o node.test ./internal/node
./node.test -test.run TestLive -test.v
```

`scripts/dev/test-appliancectl-postgres.sh` runs the Postgres commands against two real Postgres
servers, a primary and a standby that streams from it, with systemd and OpenBao replaced. They go
through a whole planned move, in which the commands stop, read and start the primary's container
themselves. It also shows that the socket refuses every user but root and Postgres's own. The tests
are in `internal/postgresrole/postgresrole_live_test.go`, behind the build tag `postgreslive`. The
script needs Docker with the images `postgres:18` and `ubuntu:24.04`, runs the tests in a Linux
container that has Docker's socket, and removes what it creates:

```bash
scripts/dev/test-appliancectl-postgres.sh
```
