# Add a machine to a node

A node can run on more than one machine. Each machine is named by a letter,
and `nodes/<node>/machines/<letter>/machine.env` holds its paths and
addresses. `FILONE_MACHINE` in the machine's `/etc/fil-one/node.conf` says
which letter the box is. Git never says which machine is active.

Staging's `eu-central-3` runs on machine `a` (23.83.66.244), whose host owns
Caddy and Alloy, and machine `b` (172.255.232.182), which runs OpenBao, Caddy and
Alloy from the platform's `compose.yml`, and Postgres as a standby of machine
`a`'s once [it is seeded](seed-postgres-standby.md).

[The machines record](../decisions/2026-12-machines-of-a-node.md) says why the node is split this
way.

## Bring up a machine that joins the node's OpenBao

The steps below bring up staging's machine `b` next to machine `a`. Another machine follows them
with its own letter, address and bootstrap script.

### 1. The machine's files, on a branch

Put the machine's files under `nodes/<node>/machines/<letter>/` on a branch and open a pull
request, without merging it yet:

- `machine.env`: the control and data paths, `OPENBAO_NODE_ID` (`filone-<stage>-<region>-<letter>`),
  `OPENBAO_ADDRESS`, and the six `GRAFANA_*` values when the machine ships its own telemetry. On a
  node whose `compose.yml` publishes Postgres to its machines, as staging's does, also
  `POSTGRES_ADDRESS`, `POSTGRES_SHARED_BUFFERS`, `POSTGRES_MEM_LIMIT` and `POSTGRES_CPUS`: the
  platform does not render without them, on a machine that runs no Postgres yet too.
  A machine with fewer cores than a limit in the apps' `compose.yml` also sets that limit, as
  staging's machine `b` sets `INGOT_CPUS`: Docker refuses to create a container whose CPU limit is
  above the host's core count. A machine whose disk cannot hold `node.env`'s
  `INGOT_LOCAL_BLOB_MAX_BYTES` sets its own, as staging's machine `b` does.
- `platform-versions.env`, empty apart from a comment.
- a bootstrap script for the host, such as `scripts/host/bootstrap-staging-eu-central-3-b.sh`.
  It creates every host path the apps' `compose.yml` binds with `create_host_path: false` outside
  the control and data directories, as staging's does for Ingot's data directory: no deploy creates
  those, and the standby's `storage` check fails while one is missing.

The pull request stays open until step 3 adds the machine's certificate. Once merged, the
machine's address is a peer of every other machine on the link: their firewalls admit it, and they
report `openbao_peer_pin_match{peer="<letter>"} 0` until the new machine's OpenBao serves its API
listener, which starts at the join in step 5.

### 2. Bootstrap the host

As root on the machine, clone the repository, check out the branch, and run the bootstrap:

```sh
git clone https://github.com/fil-forge/infra-nodes.git /opt/fil-one/infra-nodes
cd /opt/fil-one/infra-nodes
git checkout <branch>
scripts/host/bootstrap-staging-eu-central-3-b.sh
```

It checks the data disk, the operating system and a pending kernel before it changes anything.
When it asks for a reboot, reboot and run it again. A second run changes nothing.

### 3. Its OpenBao certificate

```sh
scripts/host/openbao-peer-cert.sh init
```

The key stays in `openbao-tls/` on the control volume. Commit the certificate it prints as
`nodes/<node>/machines/<letter>/openbao.crt` on the branch, then merge the pull request. Within
five minutes every other machine reconciles it. To check on machine `a`:

```sh
scripts/host/openbao-firewall.sh status        # lists the new machine's address
cat /mnt/data/fil-one/control/openbao-tls/peers.crt
```

Back on the new machine, move the checkout to `main`, install the peers' pins and load the
firewall table:

```sh
git checkout main && git pull --ff-only
scripts/host/openbao-peer-cert.sh install
systemctl enable --now filone-openbao-firewall.service
scripts/host/openbao-firewall.sh status
```

### 4. Its unseal token

Each machine has its own, bound to its address. Whoever runs infra-central mints it:

```sh
make mint-appliance-credentials STAGE=staging REGION=eu-central-3 MACHINE=b
```

They hand back a wrapping token, which the next step claims. It expires in 24 hours.

### 5. Join

```sh
scripts/host/join-openbao.sh a
```

It asks for the wrapping token, then checks from the host that machine `a`'s listener answers with
its pinned certificate. A dropped connection means `a` has not yet reconciled the merge in step 3.
It joins as a non-voter and waits for the transit seal to unseal it. Then it asks for the node's
root token from 1Password, only to read the Raft configuration, and fails unless the machine is
listed as a non-voter. On a failure that says the machine joined as a voter, remove it on machine
`a` before anything else:

```sh
read -rsp 'root token: ' BAO_TOKEN; echo; export BAO_TOKEN
docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN filone-openbao \
  bao operator raft remove-peer filone-staging-eu-central-3-b
unset BAO_TOKEN
```

Then empty the new machine's store and join again.

### 6. Its host token and its platform

```sh
scripts/host/provision-host-token.sh
scripts/host/provision-platform.sh --joined
```

The first asks for the root token again and mints this machine's own host token. It revokes only
the token in this machine's `/etc/fil-one/bao-token`, so machine `a`'s keeps working. The second
asks for the Grafana push token when the node's store lacks it. Staging's machine `b` uses prod's
appliance token, from 1Password. It then starts OpenBao, Alloy and, where the host runs no Caddy
of its own, Caddy.

Do not run `provision-platform.sh` without `--joined` here. On a machine with peers and an empty
store it refuses anyway, because an init would start a second store.

### 7. The timers

```sh
systemctl enable --now filone-reconcile.timer
systemctl enable --now filone-seal-token-renew.timer
systemctl enable --now filone-openbao-peer.timer
```

Leave the snapshot timer off: reconcile enables it only on the machine whose OpenBao leads, which
snapshots the store both machines share.

### 8. Its blob sync key

On a node whose Piris keep their blobs on local disk,
[set up the keys](sync-piri-blobs.md#set-up-the-keys) the machines pull each other's blobs with.

The sync, and any failover, need both machines under the active role. If the machine that runs the
apps predates it, [put that one under the role](put-machine-under-active-role.md) first, then this
one.

### 9. Check it

On machine `a`, the Raft peers show `a` as leader and voter and the new machine as a non-voter:

```sh
read -rsp 'root token: ' BAO_TOKEN; echo; export BAO_TOKEN
docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN filone-openbao \
  bao operator raft list-peers
unset BAO_TOKEN
```

On the new machine:

```sh
docker ps --format '{{.Names}}'                   # OpenBao, Caddy and Alloy, nothing else
scripts/host/renew-seal-token.sh
journalctl -u filone-reconcile.service -n 50      # two passes in a row exit 0
scripts/host/deploy-apps.sh                       # refuses: this machine runs no apps
```

In Grafana, `deploy_last_success_timestamp{filone_machine="b", project="reconcile"}` advances, and
`openbao_peer_pin_match` is 1 on both machines.

## Rejoin after the leader's store is replaced

A restore from a snapshot, a drill with `simulate-openbao-loss.sh`, or a rebuild with
`provision-platform.sh --first-machine` gives machine `a` a store that no longer lists the other
machines. Their OpenBao stays sealed or keeps an outdated copy. On each of them, once `a` is back,
stop reconciliation and OpenBao, move the store aside, leave an empty directory with the same owner
and mode, and join again. A reconcile pass left running would start OpenBao on the old store
between the stop and the move, and the join would then find it initialised and skip.

```sh
systemctl stop filone-reconcile.timer filone-reconcile.service
docker stop filone-openbao
bash -euc '. /etc/fil-one/node.conf; . "$FILONE_CHECKOUT/scripts/host/lib.sh"; filone_init
  cd "$FILONE_CONTROL_DIR"
  mv openbao openbao.old
  install -d -m "$(stat -c %a openbao.old)" -o "$(stat -c %u openbao.old)" \
    -g "$(stat -c %g openbao.old)" openbao'
cd /opt/fil-one/infra-nodes
scripts/host/join-openbao.sh a
```

The machine keeps its unseal token and its host token's file, but the token in that file died with
the old store. Mint a new one, then turn reconciliation back on:

```sh
scripts/host/provision-host-token.sh
systemctl start filone-reconcile.timer
```

Delete `openbao.old` once the next reconcile pass succeeds.

## Remove a machine

On the leader, remove the machine from the Raft configuration, then delete its files under
`machines/` and merge:

```sh
read -rsp 'root token: ' BAO_TOKEN; echo; export BAO_TOKEN
docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN filone-openbao \
  bao operator raft remove-peer <its node id>
unset BAO_TOKEN
```

The other machines' firewalls stop admitting its address within five minutes.

## Label each machine's telemetry

Every stream and series a machine ships carries `filone_machine`, its letter.
[Labels](../observability.md#labels) says why the label is not called
`machine`.

### A machine whose Alloy runs in compose

Nothing to do by hand. The platform's `compose.yml` passes `FILONE_MACHINE`
to Alloy and refuses to start it without one, and `config.alloy` puts
`filone_machine = sys.env("FILONE_MACHINE")` in the `external_labels` of both
writers. Staging's machine `b` and prod's machine `a` work this way.

### A machine whose host owns Alloy

Staging's machine `a` ships through the host's own Alloy, whose configuration
lives outside this repository. Add the label to it by hand:

1. In the `prometheus.remote_write` component, add `filone_machine = "a"` to
   its `external_labels`, next to `appliance`.
2. In the `loki.write` component, add an `external_labels` block:

   ```alloy
   external_labels = {
       filone_machine = "a",
   }
   ```

3. Reload Alloy and check that a new series carries the label:

   ```promql
   count by (filone_machine) (up{appliance="staging-eu-central-3"})
   ```

The host's Alloy also ships workloads that are not the appliance's, and they
carry `filone_machine="a"` too, as they already carry `appliance`.
