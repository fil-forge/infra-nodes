# The checks CI runs, so the same commands are available before pushing.
#
# There is nothing to build here: a node deploys itself by pulling origin/main
# and running the host scripts, so `check` is the whole surface. Each job in
# .github/workflows/check.yml calls one of these targets and nothing else,
# which is what keeps local and CI from drifting.

# bash for `set -o pipefail` and for the loops below. .SHELLFLAGS would be the
# tidier place for the flags, but the make macOS ships is 3.81, which ignores
# it, so each multi-command recipe sets them itself.
SHELL := /bin/bash

.PHONY: check
check: check-tofu check-shell check-go check-go-tests check-script-tests check-compose check-bind-mounts check-import-replicas \
  check-import-ca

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

# The scripts that stay shell: the CI helpers and the ones that run inside a
# node's containers. None of them sources another file, so shellcheck needs no
# flags to follow one.
.PHONY: check-shell
check-shell:
	find nodes -name '*.sh' -exec shellcheck {} +
	shellcheck scripts/ci/*.sh scripts/ci/*/*.sh scripts/host/*.sh $(SCRIPT_TESTS)

# The host commands are Go, in one program a node runs from bin/filone-host in
# its checkout. Standard library only, so nothing is downloaded to build it.
GO_PACKAGES := ./scripts/host/...

.PHONY: build
build:
	go build -o bin/filone-host ./scripts/host/cmd/filone-host

# What CI publishes and a node downloads: one static binary per architecture,
# in dist/. -trimpath keeps the runner's paths out of them.
.PHONY: build-release
build-release:
	@set -euo pipefail; \
	for arch in amd64 arm64; do \
	  echo "building dist/filone-host-linux-$$arch"; \
	  CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -trimpath \
	    -o dist/filone-host-linux-$$arch ./scripts/host/cmd/filone-host; \
	done

# The host commands run as root on a box nobody watches. gofmt and go vet are
# the lint; the type check is the compile both of them and go test make.
.PHONY: check-go
check-go:
	@set -euo pipefail; \
	unformatted="$$(gofmt -l scripts/host)"; \
	[ -z "$$unformatted" ] || { echo "not gofmt-formatted:" >&2; echo "$$unformatted" >&2; exit 1; }
	go vet $(GO_PACKAGES)

# The host commands' tests run in-process against fakes, so they need no root,
# no node and no Docker.
.PHONY: check-go-tests
check-go-tests:
	go test $(GO_PACKAGES)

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

# Both suites at once: the Go tests take a few seconds and the shell tests are
# bounded by their slowest file.
.PHONY: test
test:
	@$(MAKE) --no-print-directory -j2 check-go-tests check-script-tests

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
# compose file expects and no env file supplies — which on a node shows up as a
# service starting with an empty password.
#
# A node's apps/import-replicas.yml, which deploy-import.sh adds when
# IMPORT_SERVICE_REPLICAS is set, is checked merged over its compose.yml too,
# here and in check-bind-mounts.
#
# The loop finds nodes by their node.env rather than by a fixed glob depth, so
# a node may sit directly at nodes/<stage> or one level deeper, as
# nodes/staging/eu-central-3 does.
.PHONY: check-compose
check-compose:
	@set -euo pipefail; \
	secrets="$$(mktemp "$${TMPDIR:-/tmp}/filone-check-compose.XXXXXX")"; \
	trap 'rm -f "$$secrets"' EXIT; \
	printf '%s\n' \
	  SEAL_TOKEN=x \
	  POSTGRES_ADMIN_PASSWORD=x \
	  PIRI_POSTGRES_PASSWORD=x \
	  INGOT_POSTGRES_PASSWORD=x \
	  CHAIN_RPC_TOKEN=x \
	  GRAFANA_PUSH_TOKEN=x \
	  FILONE_MACHINE=a >"$$secrets"; \
	for env in nodes/*/node.env nodes/*/*/node.env; do \
	  [ -f "$$env" ] || continue; \
	  node="$${env%node.env}"; \
	  for project in platform apps; do \
	    echo "==> $${node}$${project}"; \
	    docker compose \
	      --project-directory "$${node}$${project}" \
	      --env-file "$${node}node.env" \
	      --env-file "$${node}$${project}/versions.env" \
	      --env-file "$$secrets" \
	      config >/dev/null; \
	  done; \
	  replicas="$${node}apps/import-replicas.yml"; \
	  [ -f "$$replicas" ] || continue; \
	  echo "==> $${node}apps with $${replicas##*/}"; \
	  IMPORT_SERVICE_REPLICAS=2 docker compose \
	    --project-directory "$${node}apps" \
	    -f "$${node}apps/compose.yml" -f "$$replicas" \
	    --env-file "$${node}node.env" \
	    --env-file "$${node}apps/versions.env" \
	    --env-file "$$secrets" \
	    config >/dev/null; \
	done; \
	echo "==> nodes/prod/us-east-2/platform without FILONE_MACHINE"; \
	grep -v '^FILONE_MACHINE=' "$$secrets" >"$$secrets.nomachine"; \
	if docker compose \
	  --project-directory nodes/prod/us-east-2/platform \
	  --env-file nodes/prod/us-east-2/node.env \
	  --env-file nodes/prod/us-east-2/platform/versions.env \
	  --env-file "$$secrets.nomachine" \
	  config >/dev/null 2>&1; then \
	  rm -f "$$secrets.nomachine"; \
	  echo "compose accepted prod's platform without FILONE_MACHINE" >&2; exit 1; \
	fi; \
	rm -f "$$secrets.nomachine"

# No appliance data bind may let Docker run on an unmounted volume;
# scripts/ci/check-bind-mounts.sh says why. --no-interpolate because the bind
# sources are literal paths, so no env file is needed.
.PHONY: check-bind-mounts
check-bind-mounts:
	@set -euo pipefail; \
	for env in nodes/*/node.env nodes/*/*/node.env; do \
	  [ -f "$$env" ] || continue; \
	  node="$${env%node.env}"; \
	  for project in platform apps; do \
	    echo "==> $${node}$${project}"; \
	    docker compose --project-directory "$${node}$${project}" \
	      config --no-interpolate --format json | scripts/ci/check-bind-mounts.sh; \
	  done; \
	  replicas="$${node}apps/import-replicas.yml"; \
	  [ -f "$$replicas" ] || continue; \
	  echo "==> $${node}apps with $${replicas##*/}"; \
	  docker compose --project-directory "$${node}apps" \
	    -f "$${node}apps/compose.yml" -f "$$replicas" \
	    config --no-interpolate --format json | scripts/ci/check-bind-mounts.sh; \
	done

# The import service's load balancer and PgBouncer configs, which
# check-compose validates neither of: the pinned HAProxy checks its config,
# and the pinned PgBouncer starts on an ini rendered from a sample DSN, the
# way deploy-import.sh renders it. Needs a Docker daemon.
.PHONY: check-import-replicas
check-import-replicas:
	scripts/ci/check-import-replicas.sh

# filone-host import-ca against the pinned OpenBao in dev mode: init,
# server, trust and sign, then a mutual-TLS handshake under Python 3.13 with
# what they issued, which the stub tests cannot show. Needs a Docker daemon.
.PHONY: check-import-ca
check-import-ca:
	scripts/ci/check-import-ca.sh
