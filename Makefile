# The checks CI runs, so the same commands are available before pushing.
#
# A node deploys itself by pulling origin/main and running the host scripts, so
# `check` is the whole surface; only appliancectl/ is built, by its publish
# workflow. Each job in
# .github/workflows/check.yml calls one of these targets and nothing else,
# which is what keeps local and CI from drifting.

# bash for `set -o pipefail` and for the loops below. .SHELLFLAGS would be the
# tidier place for the flags, but the make macOS ships is 3.81, which ignores
# it, so each multi-command recipe sets them itself.
SHELL := /bin/bash

.PHONY: check
check: check-tofu check-shell check-script-tests check-compose check-bind-mounts check-postgres-socket \
  check-import-replicas check-import-ca check-appliancectl

# -backend=false because validating a root does not need its state, and reaching
# the state bucket would need credentials the CI job does not have.
.PHONY: check-tofu
check-tofu:
	tofu fmt -check -recursive terraform/
	@set -euo pipefail; \
	for root in terraform/envs/*/ terraform/envs/*/*/; do \
	  [ -f "$$root/versions.tofu" ] || continue; \
	  echo "==> $$root"; \
	  tofu -chdir="$$root" init -backend=false -input=false; \
	  tofu -chdir="$$root" validate; \
	done

# The host scripts run as root on a box nobody watches, so a quoting mistake in
# one of them is an outage rather than a typo.
#
# -x follows the `. lib.sh` in each script, so the helpers it defines are checked
# in the context that uses them. -P SCRIPTDIR is what lets it find that file: the
# scripts source it through a `$(dirname ...)` that no static check can resolve.
# The CI scripts source nothing, so they need neither flag.
#
# Following lib.sh costs about a second per host script, and that line is nearly
# all of the target's time, so its files are checked JOBS at a time, one
# shellcheck per file. Each file's warnings go to their own file and are printed
# in list order once every check has ended, so the output of two files never
# interleaves.
.PHONY: check-shell
check-shell:
	@set -euo pipefail; \
	[[ "$(JOBS)" =~ ^[1-9][0-9]*$$ ]] || { echo "JOBS must be a positive number, got '$(JOBS)'" >&2; exit 1; }; \
	out_dir="$$(mktemp -d "$${TMPDIR:-/tmp}/check-shell.XXXXXX")"; \
	trap 'rm -rf "$$out_dir"' EXIT; \
	files=(scripts/host/*.sh $(SCRIPT_TESTS)); \
	status=0; \
	printf '%s\0' "$${files[@]}" | \
	  xargs -0 -n 1 -P $(JOBS) sh -c 'exec shellcheck -x -P SCRIPTDIR "$$2" >"$$1/$$(printf %s "$$2" | tr / %)" 2>&1' check-shell "$$out_dir" || \
	  status=$$?; \
	for file in "$${files[@]}"; do \
	  cat "$$out_dir/$$(printf %s "$$file" | tr / %)" || status=1; \
	done; \
	exit "$$status"
	find nodes -name '*.sh' -exec shellcheck {} +
	shellcheck scripts/ci/*.sh scripts/ci/*/*.sh scripts/dev/*.sh

# Every *.test.sh in the repository, at any depth, committed or new. Listed
# through git, so a git worktree nested in the checkout, such as one under
# .claude/worktrees, and ignored files are left out. $(wildcard) drops a
# committed test deleted from the working tree.
SCRIPT_TESTS := $(wildcard $(shell git ls-files --cached --others --exclude-standard -- '*.test.sh'))

# The scripts' own tests: every *.test.sh in SCRIPT_TESTS. Each runs the script
# under test against stub commands in its own temporary directory, so it needs
# no root and no node, and the files run side by side: JOBS at a time, one per
# CPU core unless set, through a make started for that. JOBS=1 runs them one
# after another.
#
# A file prints a line when it starts and one when it ends, and its full output
# only when it fails, or for every file with VERBOSE=1, which CI sets. Every file
# runs even after one fails, and the run ends with the list of those that did.
# Finding no test file means the listing broke, not that there is nothing to
# test.
#
# The largest files start first: they take longest, and starting them last
# would leave the run waiting on them after the rest are done.
JOBS ?= $(shell getconf _NPROCESSORS_ONLN)
VERBOSE ?=
SCRIPT_TEST_RUNS := $(addprefix run-script-test/,$(if $(SCRIPT_TESTS),$(shell ls -S $(SCRIPT_TESTS))))

.PHONY: test
test: check-script-tests

.PHONY: check-script-tests
check-script-tests:
	@set -euo pipefail; \
	[ -n "$(SCRIPT_TESTS)" ] || { echo "no *.test.sh found; is this a git checkout?" >&2; exit 1; }; \
	[[ "$(JOBS)" =~ ^[1-9][0-9]*$$ ]] || { echo "JOBS must be a positive number, got '$(JOBS)'" >&2; exit 1; }; \
	run_dir="$$(mktemp -d "$${TMPDIR:-/tmp}/script-tests.XXXXXX")"; \
	trap 'rm -rf "$$run_dir"' EXIT; \
	mkdir "$$run_dir/logs"; \
	: >"$$run_dir/results"; \
	echo "running $(words $(SCRIPT_TESTS)) test files, $(JOBS) at a time"; \
	SECONDS=0; \
	$(MAKE) --no-print-directory -j$(JOBS) SCRIPT_TEST_RUN_DIR="$$run_dir" $(SCRIPT_TEST_RUNS); \
	ended="$$(($$(wc -l <"$$run_dir/results")))"; \
	failed="$$(sed -n 's/^FAIL //p' "$$run_dir/results")"; \
	echo; \
	if [ "$$ended" -ne $(words $(SCRIPT_TESTS)) ]; then \
	  echo "only $$ended of $(words $(SCRIPT_TESTS)) test files reported a result" >&2; exit 1; \
	elif [ -n "$$failed" ]; then \
	  echo "$$(printf '%s\n' "$$failed" | wc -l | tr -d ' ') of $$ended test files failed in $${SECONDS}s:"; \
	  printf '  %s\n' $$failed; exit 1; \
	else \
	  echo "all $$ended test files passed in $${SECONDS}s"; \
	fi

# One test file, for check-script-tests above to run several at once.
.PHONY: $(SCRIPT_TEST_RUNS)
$(SCRIPT_TEST_RUNS): run-script-test/%:
	@VERBOSE="$(VERBOSE)" scripts/ci/run-script-test.sh "$*" "$(SCRIPT_TEST_RUN_DIR)" $(words $(SCRIPT_TESTS))

# `compose config` resolves every interpolation, so it catches a variable a
# compose file expects and no env file supplies, which on a node shows up as a
# service starting with an empty password. scripts/ci/render-compose.sh renders
# each node's projects as each of its machines runs them.
.PHONY: check-compose
check-compose:
	scripts/ci/render-compose.sh

# No appliance data bind may let Docker run on an unmounted volume;
# scripts/ci/check-bind-mounts.sh says why. On the interpolated renderings, so
# a source under ${FILONE_CONTROL_DIR} is checked at the path it resolves to.
.PHONY: check-bind-mounts
check-bind-mounts:
	scripts/ci/render-compose.sh scripts/ci/check-bind-mounts.sh

# Only Postgres's own service may bind its unix socket, which it has to create
# for its own user alone; scripts/ci/check-postgres-socket.sh says why.
.PHONY: check-postgres-socket
check-postgres-socket:
	scripts/ci/render-compose.sh scripts/ci/check-postgres-socket.sh

# The import service's load balancer and PgBouncer configs, which
# check-compose validates neither of: the pinned HAProxy checks its config,
# and the pinned PgBouncer starts on an ini rendered from a sample DSN, the
# way deploy-import.sh renders it. Needs a Docker daemon.
.PHONY: check-import-replicas
check-import-replicas:
	scripts/ci/check-import-replicas.sh

# scripts/host/import-ca.sh against the pinned OpenBao in dev mode: init,
# server, trust and sign, then a mutual-TLS handshake under Python 3.13 with
# what they issued, which the stub tests cannot show. Needs a Docker daemon.
.PHONY: check-import-ca
check-import-ca:
	scripts/ci/check-import-ca.sh

# The Go commands in appliancectl/, and their build for both platforms.
# main_test.go also runs scripts/host/tests/active-role.test.sh against them.
# GOWORK=off: a go.work above the checkout must not choose the dependencies.
.PHONY: check-appliancectl
check-appliancectl: export GOWORK := off
check-appliancectl:
	@unformatted="$$(gofmt -l appliancectl)"; [ -z "$$unformatted" ] || { echo "run gofmt on: $$unformatted" >&2; exit 1; }
	cd appliancectl && go mod tidy -diff && go vet ./... && go test ./...
	scripts/ci/publish-appliancectl/build.sh check
