# Staging's entry point is machine a's host Caddy, and a flag file picks its target

The [standby RFC](https://github.com/fil-one/RFC/pull/47) routes clients to the active machine
through a virtual IP that moves with the role. Staging's `eu-central-3` cannot have one: machine `a`
(23.83.66.244) and machine `b` (172.255.232.182) each have a public address of their own and share
no private network ([machines of a node](2026-12-machines-of-a-node.md)). DNS points at `a`. This
record covers what stands in for the virtual IP on staging, how `b` serves HTTPS, and how `a` routes
clients to it ([sc-1549](https://app.shortcut.com/filone/story/1549)).

## Terms

- **Entry point.** Where a client's connection to the node arrives, as the RFC uses the term. On
  staging it is machine `a`'s host Caddy, `caddy-guppy`.
- **Entry point target.** The machine the entry point sends requests to: `a` or `b`.

## The entry point does not move

Machine `a`'s host Caddy is the entry point whichever machine is active. It stands in for the
provider's NAT on IST-1, and its target stands in for which machine holds the virtual IP.

A failover drill on staging can therefore stop `a`'s containers and never `a`'s host. With the host
down, staging has no entry point. The alternative is the RFC's DNS fallback, which needs a merge and
a TTL for every failover.

Machine `a` itself stays as it is: its host Caddy serves its apps on loopback, and proxies to `b`
only while the target is `b`. Running a compose Caddy on `a` too, behind the host Caddy, would
rehearse IST-1 more closely, and `a` would then hold two certificates for each hostname.

## The target is a flag file

While `/etc/fil-one/entry-point/b` exists on machine `a`, the entry point targets `b`. Without it,
`a` serves its own apps. `host-caddy.caddy` carries both routes at all times and a `file` matcher
picks one for each request:

```caddyfile
(filone-entry-point) {
	@to_b file {
		root /etc/fil-one/entry-point
		try_files /b
	}
	handle @to_b {
		reverse_proxy https://172.255.232.182 {
			header_up Host {host}
			transport http {
				tls_server_name {host}
			}
		}
	}
}
```

Every site imports the snippet ahead of its own `handle` blocks.

We chose the flag over a file that the snippet imports and a reload of `caddy-guppy`:

- The stored target and the one Caddy acts on cannot differ. An imported file that was written and
  not yet reloaded names one machine while Caddy serves the other.
- Nothing reloads, so a switch cannot fail the host's other sites. An import that does not resolve
  fails a `caddy-guppy` restart, which takes every site on the host down.
- A missing flag means `a`, which is where a machine that has never failed over should send its
  requests.

It costs one `stat` for each request to a FilOne site. It also fails quietly: when Caddy cannot read
the directory, the matcher does not match and `a` keeps serving. The switch script checks for that
(see [The switch script](#the-switch-script)).

The flag is its own state, apart from the machine's runtime role
([sc-1548](https://app.shortcut.com/filone/story/1548)). The role says what a machine runs. The flag
says where the entry point sends clients, as the NAT's forwarding does on IST-1, and a failover
moves it as a step of its own. It lives under `/etc`, not `/run`, because a reboot of `a` must not
send clients back to `a`. Git never names the target, and the file is outside the checkout, so
reconcile never sees it as an uncommitted change.

## The route to machine b

Machine `a` connects to `b`'s address over the public internet and asks for the hostname the client
asked for, as the TLS server name and as `Host`. It verifies `b`'s certificate against the public
certificate authorities. There is no private CA and no pinned certificate, and `b` needs a valid
certificate for a hostname before `a` can route that hostname to it.

`header_up Host {host}` is required. Without it, `b`'s Caddy matched no site and answered an empty
200.

Machine `b`'s Caddy does not trust `a` as a proxy, so everything on `b` sees `a`'s address as the
client's. No node keeps access logs, and Ingot does not read the address.

## Machine b's Caddy

Machine `b` runs Caddy as a service of the platform project, shaped like `prod/us-east-2`'s, with a
`Caddyfile` of its own that proxies to the apps by service name. The service has a compose profile
that a machine enables unless its `node.conf` sets `FILONE_HOST_CADDY=true`, which keeps it off
machine `a`. The site blocks therefore exist twice, in
`host-caddy.caddy` and in the `Caddyfile`, and a new Piri edits both.

`b`'s Caddy takes the node's hostnames as aliases on the `filone` network, as prod's does. Ingot
uploads to each Piri by its public URL, and without the aliases every upload on `b` would leave the
machine, pass through `a` and come back.

## Certificates

Each machine obtains its own certificates for the same hostnames. The certificate authority
connects to the entry point, so machine `a` forwards the ACME HTTP-01 challenges it has no answer
for to `b`'s port 80, whichever machine is the target. `b` disables the TLS-ALPN challenge, which
cannot be forwarded.

The forward runs from `a` to `b` only. On IST-1 the virtual IP moves, so each machine forwards to
its peer, and the RFC's `acme_peer` snippet marks a forwarded request with a header to stop it
bouncing. On staging no request from the authority can arrive at `b` first, so `filone-acme-peer`
needs no header.

`a`'s own challenges are unaffected: Caddy answers a token it issued before the forward sees the
request.

## Firewall

Docker publishes `b`'s ports 80 and 443 past UFW, so they are open to every address once Caddy
starts. The peer firewall table drops them for every address but `a`'s, switched on by
`FIREWALL_ADMITS_PEERS_ONLY=true` in `b`'s `machine.env`. It is a setting for one machine because on
IST-1 the standby's Caddy takes public traffic through the NAT once it holds the virtual IP. The
table is IPv4 only, so `b`'s Caddy publishes its ports on IPv4 only.

## The switch script

`scripts/host/entry-point.sh a|b|status` runs on the machine whose `node.conf` sets
`FILONE_HOST_CADDY=true`.

- Before it targets `b`, it checks that `b` presents a valid certificate for every hostname, by
  connecting to `b`'s address under each name. It does not check the apps: a failover claims the
  entry point before it starts Piri and Ingot.
- After either switch, it reads `filone-node-status.json` through the entry point and compares the
  document's `machine` field, which each machine writes with its own letter, with the target. This
  catches a flag that Caddy cannot read. A switch to `b` that `b` does not answer is undone, so a
  new flag never names a machine the entry point is not routing to. A run that found `b` the target
  already leaves the flag and fails: removing it would move clients to `a`.
- It has no option to skip the checks. An operator who has to override creates or removes the flag
  file by hand ([runbook](../runbook/switch-staging-entry-point.md)).

While the target is a standby `b`, every FilOne site on staging answers 502, since `b` runs no apps.
CI's smoke test reads the status document through the entry point too, so it reads `b`'s and fails
until the target is `a` again.

## Observability

Each run of the script writes `filone_entry_point_target` to a textfile of its own, 1 for the
machine the flag names and 0 for the other: one metric family declared in two files stops every
textfile metric on the node. The gauge reports the flag, and the script's own check is what says
Caddy acts on it. `b`'s compose Alloy scrapes its Caddy and ships its log, as prod's does, which
covers certificate issuance and requests `b` could not serve. Both machines' Caddy series carry the
same service name, and infra-central's Caddy alerts add them up per site. Staging has no alert on
the target.

## What was tested

Locally, on two smelt stacks standing in for the machines' apps, with the Caddy 2.11 image the repo
pins for both Caddys and Caddy's own ACME server in place of Let's Encrypt:

- `b` obtained its certificates by HTTP-01 through `a`'s forward, and `a` obtained its own by
  TLS-ALPN-01 and, with that disabled, by HTTP-01 with the forward in place and the flag set.
- Creating the flag moved the status document, Ingot's DID document and Piri from `a`'s stack to
  `b`'s, and removing it moved them back, with no reload.
- A signed S3 bucket create, a 256 KiB upload and a 24 MiB multipart upload through `a` to `b` read
  back with the same hashes and were listed by `b`'s Ingot directly.
- With `b`'s Caddy stopped, the entry point answered 502 and the certificate check failed.
- `b`'s Ingot resolved a Piri hostname to `b`'s own Caddy.

The firewall setting, the compose profile and the switch script have tests that run them against
stubs. Left for staging: the firewall rule on a real host, issuance against Let's Encrypt, a switch
with the script, and whether `caddy-guppy` can read `/etc/fil-one/entry-point`.
