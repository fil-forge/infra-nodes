# The active role is runtime state, and a gate keeps the apps off a machine without it

A node with a standby runs the apps on one machine only. Which machine that is changes at a
failover, faster than a commit reaches the node, and a machine that rebooted must not take it on its
own. So the role is runtime state on the machine, not configuration in git. This record covers the
first part of [the runtime role in Phase 1][appendix-b] ([sc-1548][sc-1548]): the target, the claim
and the apps gate.

## The switch

A machine runs this way only while its `/etc/fil-one/node.conf` sets `FILONE_ACTIVE_ROLE=true`.
Without it nothing changes: a machine that runs Postgres runs the apps. The switch stays off on
staging and prod until a machine that rebooted can ask its peer whether it was promoted. Until then
a reboot of the active machine leaves the node without apps until an operator runs `resume`.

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
  check that fails is a refusal. Then it opens the apps gate and starts a reconcile pass, which
  deploys the apps.
- **`resume`** first waits up to 90 seconds for this machine's OpenBao to have a leader. A restarted
  one takes 15 to 30 seconds, and a pass that runs before then fails and is retried a minute later.
- **The release** closes the apps gate, then stops every container of the apps project, Ingot first,
  and removes each one that does not bind the gate. It needs no control volume, because it also
  runs at shutdown. Reconcile runs it on every pass of a machine without the role, so apps deployed
  before the switch was set, which have no gate, are stopped and removed rather than left running or
  started again by Docker at its next start. The next deploy on the active machine recreates them
  with the gate; their data is on bind mounts.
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

Postgres and OpenBao get their gates with replication to the standby: their evidence on the disk, a
`standby.signal` and a permit written by the non-voter join, does not exist before then.

## What is not here yet

- Taking the role back without an operator, and the stand-down record. Only `resume` and the claim
  ask the peer, so a machine with the switch on stays without the role after every reboot until
  `resume`.
- The standby's single-writer timers, `provision-apps.sh --standby`, and the cleanup of Ingot's and
  Piri's local state at promotion.
- Alerts. Reconcile publishes `filone_active_role` (docs/observability.md, "The active role"), but
  "Appliance container is not running" still pages for the apps of a machine at 0, and nothing yet
  alerts on a node with no active machine, or two. Both rules are in fil-forge/infra-central.

## Operating it

```sh
scripts/host/active-role.sh status   # whether this machine holds the role, and why not
scripts/host/active-role.sh resume   # take it, on the machine that was active last
systemctl stop filone-active.target  # give it up: closes the gate, stops the apps
```

`resume` refuses while the other machine's OpenBao leads. When that machine gives no answer, run it
only once you know the machine is not running the apps. Never create a gate file
or start an app container by hand.

[appendix-b]: https://github.com/fil-one/RFC/pull/49
[sc-1548]: https://app.shortcut.com/filone/story/1548
