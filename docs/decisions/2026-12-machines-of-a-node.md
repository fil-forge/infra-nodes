# A node runs on multiple machines, configured from this repository

A node can run on more than one machine. Staging's `eu-central-3` runs on machine `a`
(23.83.66.244), which runs everything, and machine `b` (172.255.232.182), which runs
in standby mode (see [standby RFC](https://github.com/fil-one/RFC/pull/47)). This record covers how
a machine is named, configured and joined.

## Naming a machine

Each machine has a letter. `FILONE_MACHINE` in its `/etc/fil-one/node.conf` says which letter the
box is, and `nodes/<node>/machines/<letter>/` holds what git knows about it. Git never says which
machine is active: the role changes at a failover, faster than a commit can reach the node, so it
stays out of the repository. A node without a `machines/` directory behaves as it did before.

Letters name machines and never roles, because the names last longer than the roles do. Machine
`b` is the standby today and the leader after a failover. The Raft node ids follow the letter for
the same reason: an id is permanent, and a promotion's `peers.json` has to quote it exactly. Machine
`b` is `filone-staging-eu-central-3-b`. Machine `a` keeps `filone-staging-eu-central-3`, the id its
store was created with, until its first rejoin empties the store; it becomes `…-a` then.

## What lives where

| File                                      | Holds                                                                                                                                                                                                             |
| ----------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `machines/<letter>/machine.env`           | the machine's control and data paths, its OpenBao node id and address, its Postgres address and sizes, `FIREWALL_ADMITS_PEERS_ONLY`, and the six `GRAFANA_*` values on a machine whose Alloy runs in compose. Read after `node.env`; it may not rename the node or the machine. |
| `machines/<letter>/platform-versions.env` | image pins that override `platform/versions.env` on that machine alone. Empty outside a rolling upgrade.                                                                                                          |
| `machines/<letter>/openbao.crt`           | the machine's OpenBao certificate, which its peers pin                                                                                                                                                            |
| `machines/<letter>/blob-sync.pub`         | the public half of the key the machine pulls Piri blobs with, which the other machine trusts ([Sync the Piri blobs](../runbook/sync-piri-blobs.md))                                                               |
| `machines/<letter>/ssh_host_ed25519_key.pub` | the machine's SSH host key, the only one the other machine's pulls accept                                                                                                                                      |
| `/etc/fil-one/node.conf`                  | `FILONE_MACHINE`, and switches such as `FILONE_ACTIVE_ROLE=true`                                                                                                                                                  |

A commit to one machine's files redeploys that machine alone. A machine's pins are its platform's,
and its `machine.env` feeds both of its projects, as `node.env` does.

Which machines run Postgres follows from the role and from the disk. Under the runtime role
(`FILONE_ACTIVE_ROLE=true`, [the active role record](2026-12-active-role.md)), the platform project
includes Postgres on the machine that holds the active role and on a machine whose cluster holds
`standby.signal`, which is a standby's. Any other machine has an empty directory, where the image
would initialise a second, unrelated primary, or the cluster of a primary that was replaced, and a
deploy starts neither. Staging's machine `b` takes the switch when it is seeded: no Postgres until
`seed-postgres-standby.sh` has copied machine `a`'s cluster, and a standby after.

A machine left out gets an override file that gives Postgres a profile nothing enables, so the
other machine's service definitions and their config hashes do not change. `FILONE_POSTGRES=false`
in `node.conf` still leaves Postgres out whatever the disk holds. A machine without the active role
runs no apps: reconcile skips the apps project and the region-key renewal there, and
`deploy-apps.sh` and `provision-apps.sh` refuse to run.

`FILONE_HOST_CADDY=true` says the machine's host runs Caddy, as staging's machine `a` does. Any
other machine runs Caddy in its platform project: staging's compose file gives Caddy a profile
that only such a machine enables, so machine `b` runs it and machine `a` does not.

A rolling upgrade pins the new image on one machine first, through its `platform-versions.env`,
then on the other, and then folds the pin back into `versions.env`. Postgres moves by minor
versions only this way, because streaming replication needs both machines on one major version.

## The machine label

Every series and stream carries `filone_machine="<letter>"`, so both machines of a node, which
carry the same `node`, are told apart. On every machine whose Alloy runs in compose, prod's and
staging's alike, `config.alloy` takes the label from `FILONE_MACHINE` in Alloy's environment, and
the platform's `compose.yml` refuses to start Alloy without it. One `config.alloy` then serves
every machine of a node. Staging's machine `a` ships through its host's own Alloy, which is edited
by hand. [Labels](../observability.md#labels) says why the label is not called `machine`.

## The OpenBao peer link

The machines' OpenBao instances talk over a TLS listener on port 8210 and the cluster port 8201,
both published on each machine's public address.

- **Firewall.** UFW does not filter a port Docker publishes, so an nftables table, `filone_openbao`,
  drops both ports for every address except the peers'. The peers are the other machines'
  addresses in git. `filone-openbao-firewall.service` loads it at boot, before Docker, and every
  reconcile pass loads it again. On a machine whose `machine.env` sets
  `FIREWALL_ADMITS_PEERS_ONLY=true`, the same rule covers its compose Caddy's ports 80 and 443.
  Staging's machine `b` sets it, because clients reach `b` only through machine `a`'s host Caddy.
- **Certificates.** Each machine generates its own key and a self-signed certificate for its
  address, valid for two years, and commits only the certificate. A peer pins that certificate as
  the only CA it trusts, so no public CA and no private CA is needed, and a machine's key never
  leaves it.
- **Membership.** A new machine joins with `raft join -non-voter`, from `join-openbao.sh`, which
  fails unless the Raft configuration lists it as a non-voter. A non-voter never counts towards
  the quorum, so a standby that is down does not take the node's OpenBao with it.
  `openbao_raft_voters` stays 1 on every machine as long as that holds. In a rehearsal with a
  Shamir seal, OpenBao 2.7.3's autopilot promoted a non-voter to a voter within half a minute; under
  staging's transit seal it did not, before or after a restart. The voter-count alert catches it if
  it ever does.

A pinned certificate has limits:

- **Revocation.** There is none. A leaked key is good, from the peer's address, until a new
  certificate is committed and every peer has reconciled. The firewall narrows who can use it to
  that one address.
- **Rotation.** It takes a commit, a reconcile pass on every peer and a restart of the rotated
  OpenBao. [Rotate a peer certificate](../runbook/rotate-openbao-peer-certificate.md) carries two
  pins through it, so a join or redirect never meets a certificate its peer does not trust.
- **Expiry.** The certificate expires after two years. `openbao_peer_tls_not_after_timestamp_seconds`
  alerts 30 days before.
- **What the pin covers.** It protects the API port, at a join and on a redirect. Replication
  between machines already joined runs on OpenBao's own cluster certificates, so a pin that stops
  matching breaks the next join and nothing already running. `openbao_peer_pin_match` reports it.

Machine `a` publishes its listener under its existing node id and address, so joining `b` changes
nothing in `a`'s store.

## Postgres on the peer link

The node's standby replicates from the Postgres of the machine that holds the active role
([sc-327](https://app.shortcut.com/filone/story/327)). Each machine publishes Postgres on port 5432
of the address `machine.env` gives as `POSTGRES_ADDRESS`, and on no other. On staging that is the
machine's address on Servers.com's private network, which routes between the two machines.

- **TLS, on the pins OpenBao already has.** Postgres serves the machine's OpenBao peer certificate,
  and a standby trusts only the certificate its peer committed (`sslmode=verify-ca`, with the peers'
  pins as its only roots). The private network is the provider's and not ours, and the WAL holds
  the whole database. The pin's limits above apply here too. The certificate names the machine's
  public address, so the standby checks the certificate and not the name.
- **A copy of the key.** Postgres refuses a key its own user does not own, and OpenBao's is readable
  by OpenBao's group alone. A platform deploy copies the key, the certificate and the peers' pins to
  `postgres-tls` on the control volume, and Postgres reloads when a copy changed.
- **Firewall.** The `filone_openbao` table also drops port 5432 for every address but the peers',
  and admits a peer from its `POSTGRES_ADDRESS` as well. Without it the image's own `pg_hba.conf`
  line would take password logins from the provider's whole network. A platform deploy loads the
  table before it publishes the port.
- **Access.** `postgres-init` creates the role `replicator`, whose password a platform deploy
  generates in OpenBao. The deploy on the active machine adds one `pg_hba.conf` line per machine of
  the node, for a replication connection over TLS only. A standby's cluster is a copy of its
  primary's, `pg_hba.conf` included, so the lines are already right on it after a failover.
- **Retention.** The standby holds a replication slot, and `max_slot_wal_keep_size` caps what the
  slot keeps while the standby is away, so a standby that stays away cannot fill the primary's disk.
- **Sizes.** `POSTGRES_SHARED_BUFFERS`, `POSTGRES_MEM_LIMIT` and `POSTGRES_CPUS` are per machine,
  because staging's machine `b` is far smaller than machine `a`. For the same reason its
  `machine.env` sets `INGOT_CPUS` and a smaller `INGOT_LOCAL_BLOB_MAX_BYTES`.

- **Seeding.** `seed-postgres-standby.sh` takes a base backup of the primary's cluster with
  `pg_basebackup`, which writes `standby.signal` and the connection back to the primary, and then
  deploys the platform. [Seed a machine's Postgres as a standby](../runbook/seed-postgres-standby.md)
  has the steps.
- **Reports.** `postgres_wal_position_bytes` is the replayed position on a standby, so the two
  machines' values show how far the standby is behind. A standby archives no WAL and takes no base
  backup.

- **Synchronous, with a fallback.** While the standby keeps up, the primary names it in
  `synchronous_standby_names`, and a commit returns only once the standby has it on disk: losing the
  primary's machine then loses no acknowledged write. Postgres waits for a missing standby for ever,
  so `postgres-sync.sh`, on a five-second timer, clears the setting once the standby has been silent
  for 30 seconds and sets it again once the standby has been healthy for 30. Writes on the node stall
  for 30 to 40 seconds when a standby is lost
  ([sc-328](https://app.shortcut.com/filone/story/328)).
  - **Silence is read from the standby's reports,** not from its connection, which Postgres keeps
    open for a minute after a link is cut. Postgres stamps a report with the standby's clock, so the
    watcher does not compare its age with the time on the primary: it times how long the last report
    has stood unchanged, by the primary's clock alone.
  - **Each machine runs it and only a primary acts,** so it follows a promotion with nothing to
    configure. It runs whatever the machine's role, because a machine that rebooted without the
    active role still runs the Postgres that Docker started.
  - **A setting that names anything but the node's standby is cleared at once.** A standby's cluster
    is a copy of its primary's, setting included, so a promoted machine starts out waiting for its
    own name.
  - **A machine that stops being watched has the setting cleared first.** The setting outlives a
    restart, so one left on a machine taken off the peer link, or whose `node.conf` turns Postgres
    off, would keep every commit waiting once its standby went away. Reconcile gives the watcher
    one last run before it disables the timer. Removing the watcher from the repository is the one
    case no run can cover: clear `synchronous_standby_names` on the primary before that merges.
  - **A hold makes a planned stop free.** `postgres-sync.sh hold <minutes>` on the primary switches
    it to asynchronous replication at once and keeps it there, so stopping the standby stalls no
    write. The hold ends by itself, so a forgotten one does not leave the node asynchronous for
    good ([sc-1546](https://app.shortcut.com/filone/story/1546)). Postgres applies a switch when
    its checkpointer next looks, which a checkpoint in progress delays, and until then a new commit
    still waits though none may be waiting now. So `hold` asks for a checkpoint after the switch
    and answers once it ends: the checkpointer applies the setting before it starts one. It waits
    without the lock, so that the watcher keeps running, and looks again under it before it
    answers: a hold shorter than the checkpoint has run out by then, and is refused. The
    watcher's own fallback does not wait for that: its report can say asynchronous a little before
    commits stop waiting.

A primary that has fallen back commits alone, and what it writes then is not on the standby. The
metric and its alert report it, and so does the switch's line in the journal
([Postgres's replication mode](../observability.md#postgress-replication-mode)). Neither is proof
before a promotion. Scrapes are a minute apart, so a primary that falls back and then fails
between two of them leaves Central showing synchronous mode, and the promoted standby lacks
whatever the primary committed alone.

## Moving the leader

A non-voter never takes over by itself, so an operator moves the leader.

A **promotion** makes a standby's OpenBao the leader and only voter after the leader is lost.
`promote-openbao.sh` does it with OpenBao's `peers.json` recovery, on the standby:

- **The id and address come from the standby's own Raft configuration.** A standby reads it with no
  leader, and after its own restart. It is what the lost leader replicated, so it quotes both
  values exactly, and no second record has to be kept in step with it. The script still refuses an
  entry that is not at the address `machine.env` gives.
- **A write decides whether a leader is alive.** A standby goes on naming its leader in
  `sys/leader` long after that leader has died, so the script renews the host token instead and
  refuses when that succeeds.
- **It needs no root token.** The recovery leaves autopilot recording the promoted machine as a
  non-voter, and one `raft promote` corrects that. The `filone-host` policy allows that call, so a
  promotion does not wait for 1Password. Root on the machine can already rewrite the Raft
  configuration, so the line grants nothing more. Demoting a voter and stepping down stay with the
  root token.

[Promote a standby's OpenBao](../runbook/promote-openbao.md) has the steps.

A **switchover** hands the leadership from a working leader to a standby, which becomes the only
voter. `switchover-openbao.sh` does it on the leader, under the root token:

- **The standby votes before the leader steps down.** With one voter, a leader that steps down gets
  its leadership back. So the standby is made a voter, the leader steps down, and the machine that
  led is made a non-voter.
- **Every member has to be recorded at its machine's address.** The other machine sends its votes
  and log entries to the address the Raft configuration records. A store initialised on a single
  machine can record that machine at `127.0.0.1`, where the other one reaches itself: with two
  voters neither then stays the leader. The script checks this before it changes anything.
- **Two voters are a state to leave quickly.** In between, the node's OpenBao needs both machines
  for every write. The script makes the standby a voter only when autopilot reports it healthy, and
  if the leadership does not move, it makes the standby a non-voter again. It stops with two voters
  only when OpenBao refuses a change or does not apply it, and its message then names the next
  command. A machine lost in between is a promotion on the one that is left.
- **It restarts nothing.** Rarely, no machine becomes active after the step-down, and no change
  goes through until OpenBao restarts on the Raft leader. The script stops and says so. An operator
  decides on a restart, and the next run goes on from whatever it finds.

[Switch over OpenBao](../runbook/switch-over-openbao.md) has the steps.

A **rejoin** brings the machine that led before back as a non-voter. It still holds its old store,
in which it is the only voter, and started on it, OpenBao 2.7.3 took leadership back within a
minute and served stale data. `rejoin-openbao.sh` moves that store aside, untouched, and runs
`join-openbao.sh` on the empty one; the machine was a healthy non-voter in about five seconds, with
its old node id or a new one. It refuses unless the machine to join answers as the leader, so a
store is never emptied with no leader to copy it back from. Emptying the store is also the one
moment a node id can change, which is why a machine keeps an id that predates the letters until its
first rejoin. [Rejoin the machine that led before](../runbook/rejoin-openbao.md) has the steps.

## Tokens

Each machine claims its own unseal token from central and mints its own host token. The host token
lives in `/etc/fil-one/bao-token`, and `provision-host-token.sh` revokes only the token in that
file, so minting `b`'s leaves `a`'s alone. The store itself is shared, so both host tokens read the
same secrets, which are the node's own and already on both machines.

`provision-platform.sh` refuses to initialise an empty store on a machine whose node lists peers,
unless `--first-machine` says it starts the store. A machine meant to join therefore cannot start a
second store by mistake. `--joined` runs the steps a joined machine still needs: the Grafana push
token, if the store lacks it, and the platform.

## The Grafana push token

Machine `b` pushes with prod's appliance token, which the operator pastes at the provisioning
prompt and which is stored in the node's OpenBao. A leak from staging, or a rotation of the token,
therefore touches prod as well. A staging-only token is the safer follow-up.

## Backups

The machine whose OpenBao leads snapshots the one store both machines share. Every reconcile pass
enables `filone-openbao-snapshot.timer` on the only voter and disables it on a non-voter, so the
snapshots follow a switchover, a promotion or a rejoin with no step for an operator. In a drill
where an operator had to move the timer, the promoted machine led for 100 minutes without one.

- **The other machine needs no provisioning for it.** The backup key and its target are in the store
  that replicates, the units and `FILONE_TAKES_BACKUPS` come from git, and each machine's own host
  token may read a snapshot. `provision-backups.sh` runs once per node.
- **The voter flag decides, not `sys/leader`.** A leader that restarts names no leader until it has
  won its election. With two voters, or no answer from OpenBao, a pass changes nothing.
- **A leader that cannot read a usable backup key says so on every pass,** with the command that
  fixes it, and its timer is not enabled.
- **A new leader takes a snapshot at once, and a non-voter drops its snapshot stamp.** The
  stale-snapshot alert reads the newest stamp of the node (fil-forge/infra-central#666), so it
  follows the leader. A machine that stopped leading would otherwise go on reporting a stamp that
  only ages.
- **Only the Postgres primary takes base backups, and a standby keeps its base backup stamp.**
  `backup-postgres.sh` exits on a standby, and the stale base backup alert reads the node's newest
  stamp (fil-forge/infra-central#667). The old primary's stamp covers the node until the new
  primary's first base backup lands. That backup takes minutes to hours, where an OpenBao snapshot
  takes seconds, so dropping the stamp would leave the node without one meanwhile.
