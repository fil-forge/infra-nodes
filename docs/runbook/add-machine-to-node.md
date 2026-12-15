# Add a machine to a node

A node can run on more than one machine. Each machine is named by a letter,
and `nodes/<node>/machines/<letter>/machine.env` holds its paths and
addresses. `FILONE_MACHINE` in the machine's `/etc/fil-one/node.conf` says
which letter the box is. Git never says which machine is active.

Staging's `eu-central-3` runs on machine `a` (23.83.66.244), whose host owns
Caddy and Alloy, and machine `b` (172.255.232.182), which runs OpenBao and
Alloy from the platform's `compose.yml` and nothing else.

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
