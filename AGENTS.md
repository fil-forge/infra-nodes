# Agent Guidelines

## Observability

When a change adds or alters something that runs on an appliance, decide how
on-call would know it had broken, and add that in the same PR where it is
useful: logs, metrics, a line in `docs/observability.md`, and an alert or
dashboard panel in fil-forge/infra-central. Skip it for changes nothing
operational depends on. "Adding a signal" in `docs/observability.md` says how
to do each.

## CI scripts

A script that only one workflow runs lives in `scripts/ci/<workflow>/`, where
`<workflow>` is the workflow's file name without `.yml`: the helpers of
`.github/workflows/test-nodes.yml` are `scripts/ci/test-nodes/select.sh`,
`report.sh` and so on. A script that several workflows share, or that a person
also runs from a terminal, such as `smoke-test.sh` or `e2e-test.sh`, stays
directly in `scripts/ci/`.

A script that no workflow runs, such as `addroots-load-test.sh`, lives in
`scripts/dev/`.

A workflow step longer than a few lines of shell goes in such a script rather
than in its `run:` block, so `make check-shell` lints it.

## Script tests

`make test` runs every `*.test.sh` side by side, one per CPU core, and prints
how long each file took. CI has four cores, so the suite takes as long as its
total work divided by four, and never less than its slowest file. Keep both
small when adding cases:

- A test file stays under 20 seconds in CI. Past that, split it by section into
  `<script>.<topic>.test.sh` files that source a shared `<script>.testlib.sh`,
  as `setup-vpn` and `bootstrap-prod-us-east-2` do, and cut only where a case
  starts from a fresh directory.
- The time goes into starting processes: every stub call and every run of the
  script under test is a fork. Read one run of the script with several checks,
  write the stubs once per file, and use shell builtins inside them.
- A case that waits for a timeout passes the script the shortest deadline it
  accepts, so the test waits a fraction of a second.
