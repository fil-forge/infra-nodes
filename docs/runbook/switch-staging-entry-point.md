# Switch staging's entry point between its machines

Staging's `eu-central-3` runs on machines `a` and `b`, and DNS points every hostname at `a`. Machine
`a`'s host Caddy is the node's entry point, and routes each request to its target: `a`, which serves
it from its own apps, or `b`, whose Caddy it connects to by address.
[The entry point record](../decisions/2026-12-staging-entry-point.md) says why.

`scripts/host/entry-point.sh` sets the target. It runs on machine `a`, as root. It reloads nothing
and stops nothing, and a switch takes effect with the next request.

## See the target

```sh
scripts/host/entry-point.sh status
```

It prints the machine the entry point routes clients to, and fails when the machine that answers
through the entry point is not the one the flag file names.

## Route clients to machine b

Announce it first. Machine `b` runs no apps until a failover starts them, so while it is the target
every request but the status document answers 502. CI's smoke test and its wait for a merge read
the status document through the entry point, so they read machine `b`'s while it is the target, and
the smoke test fails.

```sh
scripts/host/entry-point.sh b
```

Before it changes anything, it connects to `b`'s Caddy under each of the node's hostnames and
checks the certificate. If one does not verify, it names the hostname and leaves the target on `a`.
Machine `b`'s Caddy log says why a certificate was not issued:

```sh
docker logs "$(docker ps -q --filter label=com.docker.compose.service=caddy)" 2>&1 | grep -i acme
```

It then creates `/etc/fil-one/entry-point/b` and reads the status document through the entry point.
When machine `b` wrote it, the switch is done. When another machine did, or the document cannot be
read, it removes the file again and fails. If `b` was the target before the run, it fails and
leaves the file: removing it would be a switch to `a`. Check that the host Caddy has loaded the
snippet with the switch in it, which `scripts/host/reload-staging-host-caddy.sh` validates and
loads, and that the user it runs as can read `/etc/fil-one/entry-point`.

## Route clients back to machine a

```sh
scripts/host/entry-point.sh a
```

It removes the flag file and checks that machine `a` answers.

## Without the script

The script has no option to skip its checks. To override them, create or remove the flag file on
machine `a` by hand, then run `entry-point.sh status`, which also corrects the metric:

```sh
install -d -m 0755 /etc/fil-one/entry-point
install -m 0644 /dev/null /etc/fil-one/entry-point/b    # route to b
rm /etc/fil-one/entry-point/b                           # route to a
```

The file outlives a reboot of machine `a`. It is not in git, and reconcile does not touch it.

## What to watch

`filone_entry_point_target{target="b"}` is 1 while the flag file names `b`. Each machine's Caddy
ships its request metrics and its log under the `-caddy` service name, told apart by
`filone_machine`. [Observability](../observability.md#the-entry-point) has the queries.
