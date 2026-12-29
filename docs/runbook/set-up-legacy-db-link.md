# Set up the link to the legacy account database

The IST-1 compatibility server on prod/us-east-2 reads
the legacy account database at that database's own site. The two sites are joined by Tailscale: a
subnet router at the far site offers the database's one address, and the tailnet's access rules let
the appliance reach port 5432 on it and nothing else. `scripts/host/setup-legacy-db-link.sh` sets up
the appliance's half.

## What must be in place

- **The tailnet** has `tag:appliance` and a tag for the far site's subnet router, a rule from
  `tag:appliance` to the database's address on `tcp:5432`, and no other rule for `tag:appliance`.
- **The subnet router** is on the tailnet and its route to the database's address is approved.
- **The database's address is on the subnet router itself.** The database then sees the appliance's
  tailnet address. For a database on another machine, the router would replace that address with its
  own.
- **The database** accepts the appliance's tailnet address in `pg_hba.conf`. The address is in
  `tailscale ip -4` once the appliance has joined, and stays the same while it is a member.

## Provision

On the appliance, from the node's checkout, as root:

```sh
LEGACY_DB_ADDRESS=<the database's IPv4 address> scripts/host/setup-legacy-db-link.sh
```

It loads the firewall table, installs Tailscale from its own package repository with the signing key
pinned, and prints a sign-in link. An admin of the tailnet opens the link and approves the machine
within 15 minutes. The machine joins under its tag, so its login does not expire, and no key is
stored for it.

No container may use the link until the script is given the one address that may, which is
compat-pgbouncer's fixed address on the compatibility server's Docker network. Run the script again
with it:

```sh
LEGACY_DB_CLIENT_ADDRESS=<compat-pgbouncer's address> scripts/host/setup-legacy-db-link.sh
```

Both values are kept in `/etc/fil-one/legacy-db-link.conf`, so a later run needs only the one that
changes. Setting `LEGACY_DB_CLIENT_ADDRESS` to nothing takes the client off again.

## Check it

```sh
scripts/host/setup-legacy-db-link.sh status
```

It fails, and says why, when the firewall table is gone, Tailscale is logged out, the route to the
database is missing, or port 5432 does not answer. It does not log in, so `pg_hba.conf` and the
passwords need a test of their own. `tailscale ping <the subnet router>` says whether the two
sites talk directly or through one of Tailscale's relays, which adds delay.

## What the firewall table does

The database's connections have no TLS, so they must never leave outside the tunnel. The nftables
table `filone_legacy_db` drops traffic for the database on every interface but `tailscale0`,
including while Tailscale is down. An unreachable route to
the database's address, added at boot from the settings file alone, does the same when the table is
missing. The table also admits only the client's address into the tunnel, and
lets nothing in the tailnet open a connection to the appliance.
`filone-legacy-db-link.service` loads it at boot, before Docker and Tailscale start, and
Tailscale stays down if that fails. Reconcile loads it again on every pass.

Tailscale's own firewall rules and DNS are off, so it changes nothing in Docker's or UFW's chains or
in the host's resolver.

## Take it off the node

```sh
scripts/host/setup-legacy-db-link.sh down
```

Switch the compatibility server off first; the command refuses while its PgBouncer runs. It logs the
machine out, stops Tailscale, and removes the table and the settings. The package stays installed.
