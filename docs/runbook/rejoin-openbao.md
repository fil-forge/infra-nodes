# Rejoin the machine that led before

After a [promotion](promote-openbao.md), the machine that led before still holds its old Raft store,
in which it is the only voter. Started on that store, its OpenBao takes leadership back within a
minute and serves what it held when it stopped. A rejoin moves that store aside and joins the
machine to the leader as a non-voter, on an empty store, which takes about five seconds.
[The machines record](../decisions/2026-12-machines-of-a-node.md#moving-the-leader) says why it
works the way it does.

A rejoin covers OpenBao alone. It stops and starts no app, and leaves Postgres and the entry point
alone.

## What it needs

- **The leader up.** The script asks the leader's `sys/leader`, on its pinned certificate, and
  refuses unless it answers as the leader. It empties this machine's store only with a leader to
  copy it back from.
- **The machine's lettered node id committed.** `OPENBAO_NODE_ID` in the machine's
  `machines/<letter>/machine.env` has to end in `-<letter>`. A rejoin is the one moment a node id
  can change, so a machine whose id predates the letters takes its lettered id here. Bring the
  machine's checkout to that commit by hand, with its reconcile timer still stopped: a reconcile
  pass would start OpenBao on the old store.

  ```sh
  git -C /root/fil-one/infra-nodes fetch origin
  git -C /root/fil-one/infra-nodes reset --hard origin/main   # or the ref FILONE_GIT_REF names
  ```

- **A seal token.** The join claims one from central when none is on disk. A machine that was off
  for more than 72 hours has one on disk that has expired, and OpenBao does not unseal on it.
  Replace that token alone. [Recover from an expired unseal token](recover-expired-unseal-token.md)
  is not for this machine: it starts OpenBao on the old store and brings the apps and reconcile
  back. Whoever runs infra-central reissues the machine's credential and hands back a wrapping
  token:

  ```sh
  make mint-appliance-credentials STAGE=<stage> REGION=<region> MACHINE=<this machine's letter> \
    MINT_ARGS=--reissue-unseal-token
  ```

  On the machine, move the expired token aside, so that the join asks for the wrapping token:

  ```sh
  mv /etc/fil-one/seal-token /etc/fil-one/seal-token.expired-$(date -u +%Y%m%dT%H%M%SZ)
  ```
- **The node's root token**, which the join asks for to check that the machine is a non-voter.

## Rejoin

On the machine that led before, as root, naming the leader's letter:

```sh
scripts/host/rejoin-openbao.sh <letter of the leader>
```

It refuses, changing nothing, when this machine's own OpenBao is active, or any of the above is
missing. Otherwise it:

1. Disables the reconcile, snapshot and seal-token-renew timers, and says which.
2. Stops OpenBao and moves its store to `<control dir>/openbao-before-rejoin-<UTC timestamp>`.
   Nothing is deleted.
3. Runs `join-openbao.sh`, which starts OpenBao on the empty store, joins the leader as a non-voter
   and asks for the root token to check that.

The `Next:` line `join-openbao.sh` prints is for a new machine. A rejoined machine has its platform
already. It needs `provision-host-token.sh` only if its host token lapsed, which a host token does
after 72 hours without renewal.

The script ends by naming the reconcile and seal-token-renew timers that are off, with the command
that enables each, and where the old store is. It names a timer that an earlier run disabled, and one
that was off before the rejoin.

## Afterwards

The timers stay disabled. Whether reconcile may run on this machine depends on its role, so the
operator enables them once that is decided:

```sh
systemctl enable --now filone-reconcile.timer <the other timers the script named that ran here before>
```

Leave `filone-openbao-snapshot.timer` off. Reconcile enables it on the machine whose OpenBao leads
and disables it on the other.

Delete the old store once the machine checks out: it runs as a non-voter and
`openbao_raft_voters` stays 1. `openbao-restore-cleanup.sh` lists it with the other leftovers it
deletes, and asks for the node's name first:

```sh
scripts/host/openbao-restore-cleanup.sh
```

## When it fails

Running the script again is safe. An OpenBao here that already follows the leader keeps its store,
and the script only runs the join's membership check again. In any other state the script moves the
store aside again, into a directory of its own.

- **"does not answer as the leader".** The leader is down, its firewall does not list this machine,
  or it serves another certificate than the committed one. Nothing was changed. Without a leader,
  promote one first.
- **"this machine's OpenBao is active".** After a promotion, this machine has started on its old
  store and taken the leadership back; the promoted machine leads again within seconds of this
  one's OpenBao stopping. Stop `filone-reconcile.timer`, which would start it again, then
  `docker stop filone-openbao`, and run the script again. With no promotion, this machine is the
  leader and not the one to rejoin.
- **"does not end in -<letter>".** Commit the lettered id in `machines/<letter>/machine.env`, bring
  the checkout to that commit by hand as above, and run the script again.
- **"the join failed".** The message says where the old store is, and `join-openbao.sh` says why
  above it. "could not read the Raft configuration with that token" is followed by OpenBao's own
  error, such as "permission denied" for a wrong root token: run the script again with the right
  one. The old store stays where it is until it is deleted. A join that found a seal token and left
  OpenBao sealed has an expired one: replace it as above and run the script again.
