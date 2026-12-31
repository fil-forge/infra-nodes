# The active role is runtime state, and gates keep the apps and a replaced OpenBao stopped

A node with a standby runs the apps on one machine only. Which machine that is changes at a
failover, faster than a commit reaches the node, and a machine that rebooted must not take it on its
own. So the role is runtime state on the machine, not configuration in git. This record covers the
first two parts of [the runtime role in Phase 1][appendix-b]: the target, the claim and the apps gate
([sc-1548][sc-1548]), then OpenBao's gate and taking the role back ([sc-2322][sc-2322]).

## The switch

A machine runs this way only while its `/etc/fil-one/node.conf` sets `FILONE_ACTIVE_ROLE=true`.
Without it nothing changes: a machine that runs Postgres runs the apps. Set it once the machine is
provisioned: OpenBao cannot start on an empty store behind a closed gate. On a machine that already
runs the apps, [Put a running machine under the active role](../runbook/put-machine-under-active-role.md)
has the steps: a reconcile pass that finds the switch on and does not get the role stops the apps.

## The target

`filone-active.target` is the role. It has no `[Install]` section, so it cannot be enabled, and
every machine boots without it. `active-role.sh resume` starts it. It requires
`filone-claim.service`, whose start is the claim and whose stop is the release; stopping the target
stops the claim, and so does a clean shutdown.

- **The claim** refuses unless the switch is on, the machine runs Postgres, and its Postgres cluster
  exists and holds no `standby.signal`, which a replica has until it is promoted. It also refuses
  while the OpenBao of the node's other machine answers, on its pinned certificate, that it leads. A
  machine that comes back after a failover needs that check: its own disk still shows a primary, and
  a promotion makes the other machine's OpenBao the leader before anything else. A peer that gives no
  answer is no refusal, because it may be the machine that was lost; the operator is told to check. A
  non-voter's permit, a stand-down record and a check that fails are refusals too. Then it opens
  OpenBao's gate, starts OpenBao if it is stopped and waits up to 90 seconds for its leader, which a
  restarted one elects in 15 to 30. Then it stops a [blob sync](../runbook/sync-piri-blobs.md) pass
  in flight and takes the lock a pass runs under, so that none deletes under a Piri that is about to
  start, and records the claim in `active-role-claimed` on the control volume, by which the blob
  sync knows the machine that ran the apps last. Last it opens the apps gate and starts a reconcile
  pass, which deploys the apps.
- **The release** closes the apps gate, then stops every container of the apps project, Ingot first,
  and removes each one that does not bind the gate. It needs no control volume, because it also
  runs at shutdown. Reconcile runs it on every pass of a machine without the role, so apps deployed
  before the switch was set, which have no gate, are stopped and removed rather than left running or
  started again by Docker at its next start. The next deploy on the active machine recreates them
  with the gate; their data is on bind mounts.
  Then it closes OpenBao's gate and stops OpenBao, unless the permit says it is a non-voter, as after
  a switchover.
- **`machine_is_active`** in `lib.sh` is the one test reconcile, `deploy-apps.sh` and
  `provision-apps.sh` ask. With the switch off it is `machine_runs_postgres`; with it on, whether the
  target runs.

## The apps gate

Docker starts every container with a restart policy when its daemon starts, before any script runs,
so a machine that was hard-reset while active would start the apps again. Each container of the apps
project therefore bind-mounts `/run/fil-one/gate/apps` with `create_host_path: false`, and Docker
refuses to start it while the file is missing, at its own start and on `docker start` or
`compose up` by hand.

- `compose_apps` adds the bind through an override it writes to `/run/fil-one/apps-gate.yml` from
  the apps project's `compose.yml`, so every service is gated, a new Piri from its first deploy.
- `filone-gates.service` deletes the gate directory at boot, before Docker. `/run` is a tmpfs, but a
  soft reboot keeps it. Reconcile enables and starts the unit on a machine with the switch on, so
  that its first run does not come with a later restart of Docker, which would close an open gate.
- The claim opens the gate. Reconcile reopens it when it is missing on the machine that holds the
  role, after that first run or after a pass that closed it just as a claim opened it, and closes it
  again if the role went meanwhile. Nothing else creates the file.

## OpenBao's gate

A machine that led before a failover still holds a store in which it is the only voter. Started on
it, OpenBao takes the leadership back from the promoted machine and serves what it held when it
stopped. So OpenBao's container has a gate of its own, `/run/fil-one/gate/openbao`, and at boot it
opens only for a store that cannot lead.

- **The permit**, `openbao-non-voter` on the control volume, says that this machine's member is a
  non-voter. `sync_openbao_permit` writes it when the Raft configuration says so and removes it when
  the member votes. The join, the promotion, the switchover, the claim and every reconcile pass call
  it, so a machine that joined before the permit existed gets one by itself. A promotion and a rejoin
  remove it before they touch the store.
- **At boot** `filone-gates.service` opens the gate if the permit is there. A machine without it is
  **idle**: OpenBao and the apps stay stopped, and reconcile deploys nothing, because every platform
  secret is in OpenBao.
- **A running OpenBao is never stopped for want of a permit.** Between a promotion and the claim, the
  promoted machine leads without the role.
- `join-openbao.sh` refuses a store that holds data and has no permit, since it may be a replaced
  leader's; `rejoin-openbao.sh` moves it aside. `promote-openbao.sh` starts a gated OpenBao to finish
  a promotion that a crash cut short, unless another machine was promoted.

## Taking the role back

With OpenBao gated, a crash of the active machine would leave the node without an OpenBao leader
until an operator came. So on every reconcile pass an idle machine runs `active-role.sh reclaim`:
it takes the role when the claim's checks pass and every other machine says it was not promoted. No
answer means wait, because the silent machine may be the one that leads.

What a peer says is read from whether it votes, not from `sys/leader` alone as [the RFC][appendix-b]
proposes. For 15 to 30 seconds after a restart the only voter answers `is_self: false` with no
leader, exactly as a non-voter does whose leader is gone. A machine that asked in that window would
take the role next to the promoted one. The Raft configuration tells the two apart, and the peer
serves it from its own copy, without a leader, to this machine's host token.

`active-role.sh stand-down` gives the role up for good: a record on the control volume keeps the
machine from taking it back until `resume`. Stopping the target alone lasts until the next pass.

## Drilled

On two bare-metal servers, with stand-ins for Ingot, Piri and central:

| Test | Result |
|---|---|
| Hard reset of the active machine, no promotion | It took the role back by itself; 170 s without writes |
| Crash, promotion, and the old machine back on the network | Its OpenBao stayed stopped; the promoted one never lost the leadership |
| Both machines hard-reset together | The one that was active took the role; 154 s without writes |

## What is not here yet

- A gate for Postgres. A deploy starts Postgres only on the machine that holds the role and on one
  whose cluster holds `standby.signal`
  ([the machines record](2026-12-machines-of-a-node.md#what-lives-where)), so it starts neither an
  empty cluster nor a replaced one. Docker still starts a replaced machine's old Postgres as a
  primary at boot; its apps stay stopped, so nothing writes to it. The gate comes with promotion
  ([sc-1545](https://app.shortcut.com/filone/story/1545)).
- A machine that keeps running while it is cut off from its peer. Only powering it off before a
  promotion protects against two active machines then.
- The standby's single-writer timers, `provision-apps.sh --standby`, and the cleanup of Ingot's and
  Piri's local state at promotion.
- Alerts. Each machine publishes `filone_active_role` (docs/observability.md, "The active role"), but
  "Appliance container is not running" still pages for the apps of a machine at 0, and nothing yet
  alerts on a node with no active machine, or two. Both rules are in fil-forge/infra-central.

## Operating it

```sh
scripts/host/active-role.sh status      # whether this machine holds the role, and why not
scripts/host/active-role.sh resume      # take it, on the machine that was active last
scripts/host/active-role.sh stand-down  # give it up, and keep it given up
```

`resume` refuses while the other machine's OpenBao leads. When that machine gives no answer, run it
only once you know the machine is not running the apps. Never create a gate file
or start an app container by hand.

[appendix-b]: https://github.com/fil-one/RFC/pull/49
[sc-1548]: https://app.shortcut.com/filone/story/1548
[sc-2322]: https://app.shortcut.com/filone/story/2322
