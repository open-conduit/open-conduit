GO ?= go
PYTHON ?= python3
CONFIG_PYTHON ?= .venv-contracts/bin/python
VERSION ?= dev
COMMIT ?= $(shell git rev-parse --short HEAD)
LDFLAGS = -X main.version=$(VERSION) -X main.commit=$(COMMIT)
# Per-package test timeout. The integration package (real daemon drills) takes
# about 8 minutes on hosted runners under -race when run in one process.
TEST_TIMEOUT ?= 20m
# test runs the integration package from a pool of test processes
# (scripts/test-integration.sh, scripts/test-pool): INTEGRATION_PROCS at a
# time, one for each processor when empty, each taking the next tests from
# one queue as it comes free. INTEGRATION_SLICE is the share of the package
# this run takes, i/n, so CI can spread it over runners:
# make test-integration INTEGRATION_SLICE=2/3.
INTEGRATION_PROCS ?=
INTEGRATION_SLICE ?= 1/1
# What -race leaves alone. modernc.org/sqlite is SQLite's own C translated to
# Go, beside a C library and an allocator (modernc.org/libc and memory), so
# the race detector would follow every memory access inside SQLite: checks a
# SQLite built from C never gets, and four fifths of the time the tests that
# use the store took. These flags build those packages without it. This
# repository's code, the standard library and the database/sql driver
# (modernc.org/sqlite itself) are instrumented as before. They go in GOFLAGS
# rather than on a command line so that what the tests build with -race (the
# drill daemon, extension processes) is built the same way.
RACE_GOFLAGS = -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false -gcflags=modernc.org/memory=-race=false
# The targets that run tests under -race.
RACE_TARGETS = test-unit test-unit-packages test-unit-runtime test-integration drill drill-replication test-postgres test-postgres-store test-postgres-daemon test-postgres-drills
$(RACE_TARGETS): export GOFLAGS := $(strip $(GOFLAGS) $(RACE_GOFLAGS))
# A race-built process sleeps a second as it exits, in case a late report is
# still coming (GORACE atexit_sleep_ms). Every package's test binary paid
# that, and so did each process a test started: the tests of a package whose
# fakes are processes spent most of their time in it (#491). A report is
# printed by the goroutine that finds the race, so 50ms still lets one finish.
# A GORACE that already sets atexit_sleep_ms is left alone.
RACE_EXIT = $(if $(findstring atexit_sleep_ms=,$(GORACE)),$(GORACE),$(strip $(GORACE) atexit_sleep_ms=50))
$(RACE_TARGETS): export GORACE := $(RACE_EXIT)

.PHONY: previous-release build fmt fmt-check vet lint test test-unit test-unit-packages test-unit-runtime test-rerun test-integration integration-durations boundaries config-check config-deps docs-check docs-gen container-test gateway-image image check check-static checked-test cross-build smoke smoke-run drill drill-replication test-postgres test-postgres-store test-postgres-daemon test-postgres-drills load-postgres bench-history bench-backlog bench-upgrade bench-extension load-ingress load-scheduler load-contention load-writer load-recovery load-idle load-soak load-on-postgres protocol-prototype packages certify certify-packages release-snapshot release-deps release-test ts-deps ts-check ts-scaffold-check ts-client-check ts-secrets-check ts-verifier-check ts-containers-check ts-storage-check ts-executor-check ts-actions-check ts-providers-check ts-telemetry-check ts-config-check ts-hooks-check ts-packages require-node

build:
	$(GO) build ./...
	$(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/open-conduit ./cmd/open-conduit
	$(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/os ./cmd/os

fmt:
	$(GO) fmt ./...

fmt-check:
	@test -z "$$(gofmt -l $$(git ls-files '*.go') $$(git ls-files --others --exclude-standard '*.go'))" || { gofmt -l $$(git ls-files '*.go') $$(git ls-files --others --exclude-standard '*.go'); exit 1; }

vet:
	$(GO) vet ./...
	$(GO) vet -tags faultinject ./internal/bootstrap ./cmd/open-conduit
	$(GO) vet -tags loadtest ./integration

# staticcheck with the checks staticcheck.conf selects. It is pinned with a
# go tool directive in tools/go.mod, a module of its own so staticcheck's
# dependencies and its Go 1.26 minimum stay out of go.mod; Go fetches it
# into the module cache like any other module, so nothing is installed.
# Under an older Go (GOTOOLCHAIN=go1.24.2 make check, the minimum-toolchain
# run) it says so and skips: its findings don't depend on the toolchain, and
# CI lints with the current stable Go.
STATICCHECK = $(GO) tool -modfile=tools/go.mod staticcheck
STATICCHECK_GO = 1.26
lint:
	@scripts/require-tool.sh $(GO) 'staticcheck needs it to build' $(STATICCHECK_GO) 2>/dev/null || \
		{ echo "lint skipped: staticcheck needs Go $(STATICCHECK_GO) or later, this is $$($(GO) env GOVERSION)"; exit 0; }; \
		set -ex; \
		$(STATICCHECK) ./...; \
		$(STATICCHECK) -tags faultinject ./internal/bootstrap ./cmd/open-conduit; \
		$(STATICCHECK) -tags loadtest ./integration

test: test-unit test-rerun test-integration

# Both run under scripts/check-temp-dir.sh, which fails a run that leaves
# anything in the temp directory (#445).
#
# go test runs packages side by side but one package's tests one after
# another, and internal/runtime's tests take as long as every other
# package's together. So that package runs in a pool of processes
# (scripts/test-pool), and each half is a target of its own for CI to give
# a runner.
test-unit: test-unit-packages test-unit-runtime

test-unit-packages:
	scripts/check-temp-dir.sh $(GO) test -race -timeout $(TEST_TIMEOUT) $$($(GO) list ./... | grep -v -e '/integration$$' -e '/internal/runtime$$')

test-unit-runtime:
	scripts/check-temp-dir.sh $(GO) run ./scripts/test-pool -race -timeout $(TEST_TIMEOUT) ./internal/runtime

# test-rerun runs the unit tests with every transaction's first run aborted
# (storage.ErrTransient) and rerun by storage.Retry, in the SQLite backend
# and the reference store alike, so a callback that isn't safe to rerun
# fails its own tests (internal/storage/sqlite/rerun.go). The storage
# suites are left out: they hold a backend to running a callback once.
test-rerun:
	scripts/check-temp-dir.sh $(GO) test -tags rerun -timeout $(TEST_TIMEOUT) $$($(GO) list ./... | grep -v -e '/integration$$' -e '/internal/storage/sqlite$$' -e '/conformance$$')

test-integration:
	GO='$(GO)' TEST_TIMEOUT='$(TEST_TIMEOUT)' scripts/check-temp-dir.sh scripts/test-integration.sh -slice $(INTEGRATION_SLICE) $(if $(INTEGRATION_PROCS),-procs $(INTEGRATION_PROCS)) $(INTEGRATION_RECORD)

# integration-durations runs the whole integration package and rewrites
# integration/testdata/durations.txt, the processor time each test costs,
# which is what evens the slices. Nothing fails when the file is stale: a
# test it doesn't list counts as a second, and a run says when the file has
# drifted far enough to rewrite.
integration-durations: INTEGRATION_RECORD = -record integration/testdata/durations.txt
integration-durations: test-integration

boundaries:
	$(GO) run ./scripts/check-boundaries

# Explicit bootstrap; ordinary check never installs packages or uses the network.
config-deps:
	@scripts/require-tool.sh $(PYTHON) 'install Python 3.10 or later, or set PYTHON' 3.10
	$(PYTHON) -m venv .venv-contracts
	.venv-contracts/bin/python -m pip install -r scripts/requirements-config-contract.txt

config-check:
	@scripts/require-tool.sh $(CONFIG_PYTHON) 'run make config-deps (needs python3)'
	$(CONFIG_PYTHON) scripts/check-config-contract.py

# The README, docs index, CONTRIBUTING and SECURITY: example configs pass
# offline validation (what config check runs), every open-conduit command
# shown is in the help and every make target shown is in this Makefile.
docs-check:
	$(GO) test -timeout $(TEST_TIMEOUT) -count=1 -run 'TestDocs' ./integration

# Rewrite the generated reference pages (CLI, config, toolbelt operations)
# from their sources; docs-check fails while one is stale.
docs-gen:
	$(GO) test -timeout $(TEST_TIMEOUT) -count=1 -run 'TestDocsReferenceCurrent' ./integration -args -update

# Real isolation tests for the Docker container provider, on the Docker
# context OPEN_CONDUIT_DOCKER_CONTEXT names (the CLI's current one when
# unset): the container CI job on Linux, and by hand on OrbStack or Docker
# Desktop. A PR that touches the provider posts this run's output.
#
# The tests build the gateway image themselves. CONTAINER_TEST_RUN narrows
# them, and OPEN_CONDUIT_CONTAINER_FORWARD=tcp forces the toolbelt forward
# macOS uses (the CI job's second pass).
CONTAINER_TEST_RUN ?= TestDocker
container-test:
	@scripts/require-tool.sh docker 'container-test needs Docker (OrbStack or Docker Desktop on macOS)'
	OPEN_CONDUIT_CONTAINER_TESTS=1 $(GO) test -count=1 -v -timeout $(TEST_TIMEOUT) -run '$(CONTAINER_TEST_RUN)' ./integration/ ./extensions/docker/...

# The gateway image for this machine's Docker (the context
# OPEN_CONDUIT_DOCKER_CONTEXT names, the CLI's current one when unset),
# from the gateway and os built for its architecture. It prints the image's
# ID, which OPEN_CONDUIT_GATEWAY_IMAGE takes in a build without a released
# gateway. A release builds and pushes both architectures
# (scripts/publish-gateway.sh) and pins the digest in the binary.
DOCKER_CONTEXT_FLAG = $(if $(OPEN_CONDUIT_DOCKER_CONTEXT),--context $(OPEN_CONDUIT_DOCKER_CONTEXT))
gateway-image:
	@scripts/require-tool.sh docker 'gateway-image needs Docker (OrbStack or Docker Desktop on macOS)'
	@set -eu; arch=$$(docker $(DOCKER_CONTEXT_FLAG) version --format '{{.Server.Arch}}'); \
		for binary in open-conduit-gateway os; do \
			CGO_ENABLED=0 GOOS=linux GOARCH=$$arch $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/gateway/linux-$$arch/$$binary ./cmd/$$binary; \
		done; \
		docker $(DOCKER_CONTEXT_FLAG) build -q --build-arg TARGETARCH=$$arch -f gateway/Dockerfile -t open-conduit-gateway:dev dist/gateway

# The daemon's image (image/Dockerfile), from the Linux archives `make
# release-snapshot` wrote (which runs this after it, so CI and the release
# build the image before anything is tagged). It builds both platforms as a
# release does, without keeping them, then loads Docker's own as
# open-conduit:dev and checks it: the daemon and os report the snapshot's
# version, claude, git and the bundled packages are there, it runs as the
# conduit user (uid 10001), and the entry point installs a mounted config
# owner-only and removes it once it is no longer mounted. A release pushes
# both platforms (scripts/publish-image.sh).
image:
	@scripts/require-tool.sh docker 'image needs Docker (OrbStack or Docker Desktop on macOS)'
	@set -eu; archive=$$(ls $(RELEASE_DIR)/open-conduit_*_linux_amd64.tar.gz 2>/dev/null | head -n 1); \
		test -n "$$archive" || { echo 'image: no release archive in $(RELEASE_DIR); run make release-snapshot first' >&2; exit 1; }; \
		version=$$(basename $$archive _linux_amd64.tar.gz); version=$${version#open-conduit_}; \
		scripts/publish-image.sh --check $$version; \
		scripts/publish-image.sh --load $$version; \
		docker run --rm open-conduit:dev --version | grep -q "^open-conduit $$version "; \
		docker run --rm --entrypoint /opt/open-conduit/os open-conduit:dev --version | grep -q "^os $$version "; \
		docker run --rm --entrypoint id open-conduit:dev -u | grep -qx 10001; \
		docker run --rm --entrypoint claude open-conduit:dev --version >/dev/null; \
		docker run --rm --entrypoint git open-conduit:dev --version >/dev/null; \
		docker run --rm open-conduit:dev extension list | grep -q '^  claude-code .*(bundled with open-conduit)'; \
		mkdir -p dist/image/mount; printf '{}\n' > dist/image/mount/config.json; printf '{"k": "v"}\n' > dist/image/mount/secrets.json; \
		chmod 0755 dist/image/mount; chmod 0644 dist/image/mount/*.json; \
		docker run --rm -v "$$PWD/dist/image/mount:/mnt/oc:ro" --entrypoint sh open-conduit:dev -c \
			'set -e; d=.config/open-conduit; mkdir -p /tmp/now; export OPEN_CONDUIT_CONFIG_SOURCE=/tmp/now; \
			cp /mnt/oc/config.json /mnt/oc/secrets.json /tmp/now/; \
			open-conduit-entrypoint version >/dev/null 2>&1; \
			test "$$(stat -c %a:%u $$d/config.json)" = 600:10001; test "$$(stat -c %a:%u $$d/secrets.json)" = 600:10001; \
			rm /tmp/now/secrets.json; open-conduit-entrypoint version >/dev/null 2>&1; \
			test -f $$d/config.json; test ! -e $$d/secrets.json; test ! -e $$d/secrets.json.from-mount; \
			rm /tmp/now/config.json; printf "{}\n" > $$d/secrets.json; chmod 0600 $$d/secrets.json; \
			open-conduit-entrypoint version >/dev/null 2>&1; \
			test ! -e $$d/config.json; test -f $$d/secrets.json'; \
		echo "image open-conduit:dev: both platforms build; open-conduit and os $$version, claude, git, uid 10001, mounted config installed 0600 and removed once unmounted"

check: check-static test

# Everything in check but the tests; CI runs it beside them.
check-static: fmt-check vet lint boundaries config-check docs-check checked-test build smoke

# The tests of scripts/checked.py, which tells a CI run what it has left to
# check.
checked-test:
	@scripts/require-tool.sh $(PYTHON) 'install Python 3.10 or later, or set PYTHON' 3.10
	$(PYTHON) scripts/checked_test.py

smoke: build smoke-run

# The smoke tests over the binaries in SMOKE_BIN (release-snapshot points it
# at an extracted release archive).
SMOKE_BIN ?= bin
smoke-run:
	$(SMOKE_BIN)/open-conduit --help
	$(SMOKE_BIN)/open-conduit version
	$(SMOKE_BIN)/open-conduit --version
	$(SMOKE_BIN)/os --help
	$(SMOKE_BIN)/os version
	$(SMOKE_BIN)/os --version
	@$(SMOKE_BIN)/open-conduit run >/dev/null 2>&1; result=$$?; test $$result -eq 2
	@$(SMOKE_BIN)/os emit >/dev/null 2>&1; result=$$?; test $$result -eq 2

# Build evidence only; cross compilation is not runtime/platform verification.
# ./... is built with -trimpath because the binaries are: the flag is part of
# Go's build cache key, and without it every platform was compiled twice
# here. GoReleaser builds with the same flags (.goreleaser.yaml), so `make
# release-snapshot` after this compiles nothing a second time.
cross-build:
	@set -eu; for target in darwin/amd64 darwin/arm64 linux/amd64 linux/arm64; do \
		target_os=$${target%/*}; target_arch=$${target#*/}; \
		CGO_ENABLED=0 GOOS=$$target_os GOARCH=$$target_arch $(GO) build -trimpath ./...; \
		mkdir -p dist/$$target_os-$$target_arch; \
		for binary in open-conduit os; do \
			CGO_ENABLED=0 GOOS=$$target_os GOARCH=$$target_arch $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/$$target_os-$$target_arch/$$binary ./cmd/$$binary; \
		done; \
	done

# Stage 02 gate evidence: real daemon kill/restart drills (also part of test).
drill:
	$(GO) test -race -timeout $(TEST_TIMEOUT) -count=1 -v -run 'TestDaemon|TestServeCommand|TestToolbeltTypeOnlyWait|TestDeclarationSurvivesRecovery' ./integration

# The supported WAL replication setup against a real daemon and the pinned
# Litestream, built into bin/ so it adds nothing to go.mod.
LITESTREAM_VERSION ?= v0.5.18
drill-replication:
	GOBIN='$(CURDIR)/bin/litestream-$(LITESTREAM_VERSION)' CGO_ENABLED=0 $(GO) install github.com/benbjohnson/litestream/cmd/litestream@$(LITESTREAM_VERSION)
	OPEN_CONDUIT_LITESTREAM='$(CURDIR)/bin/litestream-$(LITESTREAM_VERSION)/litestream' $(GO) test -race -timeout $(TEST_TIMEOUT) -count=1 -v -run '^TestDaemonReplicationDrill$$' ./integration

# test-postgres runs the PostgreSQL storage backend's tests, the shared
# storage and lifecycle suites among them, the daemon and offline commands
# on a PostgreSQL location (bootstrap's Postgres tests), and the takeover
# drills over PostgreSQL (a killed, a stopped and a partitioned holder, each
# daemon on its own network path to the server), against a throwaway
# server: a container on a free port docker picks, removed afterwards whether
# the tests pass or not, with its data volume (rm -v: a forced rm leaves the
# image's anonymous volume behind, even with run --rm). A PgBouncer in front
# of the same server, with a database in each pool mode, shows which poolers
# the store refuses. Needs docker. Not part of check. The upgrade drill runs the previous release
# (the latest release tag, PREVIOUS_RELEASE, built into bin/ with the
# faultinject tag as the drills build this one) beside this binary, so it
# fetches the history and tags it needs when the checkout is shallow.
#
# The server and the pooler are pinned by digest: PostgreSQL 17 (what
# postgres:17 was on 24 December 2026) and PgBouncer 1.26.1
# (edoburu/pgbouncer:v1.26.1-p0), so a run tests the same server until a
# commit moves the pin. Each pin is the digest and then the registries that
# serve it, Docker Hub's first; scripts/pull-image.sh uses the copy already
# on this machine or pulls from the first registry that answers, so the
# tests run through an outage of one of them. POSTGRES_IMAGE or
# PGBOUNCER_IMAGE names another image instead, as docker run takes it
# (POSTGRES_IMAGE=postgres:13 for the oldest server the store supports).
POSTGRES_PIN = sha256:00bac32e99d4924150fa2a55aa5ae7ef0cea493b04f9484af55219ca20152a57 postgres public.ecr.aws/docker/library/postgres mirror.gcr.io/library/postgres
PGBOUNCER_PIN = sha256:488422e38cff912895d0d65d8963fcd306e6ac589a724398b6eb8e294e94d624 edoburu/pgbouncer mirror.gcr.io/edoburu/pgbouncer
POSTGRES_IMAGE ?=
PGBOUNCER_IMAGE ?=
PREVIOUS_RELEASE ?= $(shell git describe --tags --abbrev=0 --match 'v*' 2>/dev/null)
# The three parts, each against a server of its own, so CI can give each a
# runner: the store's tests, bootstrap's and the drills. The first two run
# in a pool of processes (scripts/test-pool), because most of their time is
# a few long tests that go test would run one after another. The server
# allows more connections than its 100 for that: four processes of store
# tests at once ran out.
test-postgres: test-postgres-store test-postgres-daemon test-postgres-drills

test-postgres-store:
	$(call with_postgres,$(GO) run ./scripts/test-pool -race -timeout $(TEST_TIMEOUT) ./internal/storage/postgres)

test-postgres-daemon:
	$(call with_postgres,$(GO) run ./scripts/test-pool -race -timeout $(TEST_TIMEOUT) -run Postgres ./internal/bootstrap)

test-postgres-drills: previous-release
	$(call with_postgres,$(GO) test -race -count=1 -timeout $(TEST_TIMEOUT) -v -run '^TestPostgres' ./integration)

# with_postgres runs a command with OPEN_CONDUIT_TEST_POSTGRES and
# OPEN_CONDUIT_TEST_PGBOUNCER naming a throwaway server and its pooler.
define with_postgres
	@scripts/require-tool.sh docker 'test-postgres needs Docker (OrbStack or Docker Desktop on macOS)'
	@set -eu; \
	postgres='$(POSTGRES_IMAGE)'; [ -n "$$postgres" ] || postgres=$$(scripts/pull-image.sh $(POSTGRES_PIN)); \
	pgbouncer='$(PGBOUNCER_IMAGE)'; [ -n "$$pgbouncer" ] || pgbouncer=$$(scripts/pull-image.sh $(PGBOUNCER_PIN)); \
	name="open-conduit-test-postgres-$$$$"; \
	trap 'docker rm -fv "$$name" "$$name-pgbouncer" >/dev/null 2>&1 || true; docker network rm "$$name" >/dev/null 2>&1 || true' EXIT; \
	trap 'exit 130' INT TERM; \
	docker network create "$$name" >/dev/null; \
	docker run -d --rm --name "$$name" --network "$$name" --network-alias postgres -e POSTGRES_PASSWORD=test -e POSTGRES_DB=conduit -p 127.0.0.1::5432 "$$postgres" -c max_connections=400 >/dev/null; \
	docker run -d --rm --name "$$name-pgbouncer" --network "$$name" -v '$(CURDIR)/internal/storage/postgres/testdata/pgbouncer:/etc/pgbouncer:ro' -p 127.0.0.1::6432 "$$pgbouncer" >/dev/null; \
	ready=0; \
	for i in $$(seq 1 120); do \
		if docker exec "$$name" pg_isready -q -h 127.0.0.1 -U postgres -d conduit; then ready=1; break; fi; \
		sleep 0.5; \
	done; \
	if [ "$$ready" != 1 ]; then echo "test-postgres: PostgreSQL did not become ready" >&2; docker logs "$$name" >&2; exit 1; fi; \
	port=$$(docker port "$$name" 5432/tcp | head -n 1 | sed 's/.*://'); \
	bouncer=$$(docker port "$$name-pgbouncer" 6432/tcp | head -n 1 | sed 's/.*://'); \
	export OPEN_CONDUIT_PREVIOUS_RELEASE='$(CURDIR)/bin/previous-$(PREVIOUS_RELEASE)/open-conduit'; \
	export PGPASSWORD=test OPEN_CONDUIT_TEST_POSTGRES="postgres://postgres@127.0.0.1:$$port/conduit?sslmode=disable" OPEN_CONDUIT_TEST_PGBOUNCER="postgres://postgres@127.0.0.1:$$bouncer/?sslmode=disable"; \
	$(1)
endef

# previous-release builds the latest release tag's daemon and toolbelt into
# bin/previous-<tag>, laid out as the drills lay out this binary, for the
# upgrade drill. It builds once per tag.
previous-release:
	@set -eu; \
	tag='$(PREVIOUS_RELEASE)'; \
	if [ -z "$$tag" ] && [ "$$(git rev-parse --is-shallow-repository)" = true ]; then \
		git fetch --quiet --unshallow --tags origin; \
		tag=$$(git describe --tags --abbrev=0 --match 'v*' 2>/dev/null || true); \
	fi; \
	if [ -z "$$tag" ]; then echo "previous-release: no release tag here: fetch tags (git fetch --tags) or set PREVIOUS_RELEASE" >&2; exit 1; fi; \
	out="$(CURDIR)/bin/previous-$$tag"; \
	if [ -x "$$out/open-conduit" ]; then exit 0; fi; \
	src=$$(mktemp -d); trap 'rm -rf "$$src"' EXIT; \
	git archive "$$tag" | tar -x -C "$$src"; \
	mkdir -p "$$out"; \
	(cd "$$src" && $(GO) build -tags faultinject -o "$$out/open-conduit" ./cmd/open-conduit && $(GO) build -o "$$out/os" ./cmd/os); \
	"$$out/open-conduit" extension-run --bundle "$$out/extensions"

# #36 history growth: routing, the idle routing pass, Poll and the Work list
# against 1k, 10k and 50k retained events on real SQLite. Not part of check.
bench-history:
	$(GO) test -timeout $(TEST_TIMEOUT) -count=1 -run '^$$' -bench 'BenchmarkHistory' -benchtime 20x -benchmem ./integration
	$(GO) test -timeout $(TEST_TIMEOUT) -count=1 -run '^$$' -bench 'BenchmarkBackupHistory' -benchtime 3x -benchmem ./integration

# #705 the routing pass draining a backlog of 1k and 10k unrouted events,
# the state an outage leaves, on real SQLite. Not part of check.
bench-backlog:
	$(GO) test -timeout $(TEST_TIMEOUT) -count=1 -run '^$$' -bench 'BenchmarkBacklogDrain' -benchtime 3x -benchmem ./integration

# #1248 the bundle a first start on a new record format takes and verifies
# before the daemon answers. UPGRADE_BENCH_MB and UPGRADE_BENCH_ARTIFACTS size
# the state, and UPGRADE_BENCH_STATE keeps it, to time two builds on one state.
# Not part of check.
bench-upgrade:
	$(GO) test -timeout 60m -count=1 -run '^$$' -bench 'BenchmarkUpgradeBundle' -benchtime 1x ./internal/bootstrap

# #703 the load harness: the composed daemon on real SQLite, with fakes only.
# Each target appends its tables to OC_LOAD_REPORT, and writes the raw
# measurements behind them as CSV to OC_LOAD_RAW (default: beside the report,
# <report>-raw/). None is part of check.
# OC_LOAD_RATES, OC_LOAD_EVENTS, OC_LOAD_DELIVERIES, OC_LOAD_HISTORY,
# OC_LOAD_DURATION, OC_RECOVERY_* and OC_SOAK_DURATION size the runs.
LOAD_TIMEOUT ?= 12h
load-ingress:
	$(GO) test -tags loadtest -timeout $(LOAD_TIMEOUT) -count=1 -v -run '^TestLoadIngress$$' ./integration
load-scheduler:
	$(GO) test -tags loadtest -timeout $(LOAD_TIMEOUT) -count=1 -v -run '^TestLoadScheduler$$' ./integration
load-contention:
	$(GO) test -tags loadtest -timeout $(LOAD_TIMEOUT) -count=1 -v -run '^TestLoadContention$$' ./integration
	$(GO) test -timeout $(LOAD_TIMEOUT) -count=1 -run '^$$' -bench 'BenchmarkTransactEmpty|BenchmarkAcceptEvent|BenchmarkListEvents' -benchmem ./internal/storage/sqlite
# The writer's holds on state the size of a long-lived daemon's: OC_LOAD_MB of
# Events (1700, which takes several minutes to seed) for OC_LOAD_SECONDS (40).
load-writer:
	$(GO) test -tags loadtest -timeout $(LOAD_TIMEOUT) -count=1 -v -run '^TestLoadWriter$$' ./internal/runtime
load-recovery:
	$(GO) test -tags loadtest -timeout $(LOAD_TIMEOUT) -count=1 -v -run '^TestLoadRecovery$$' ./integration
load-idle:
	$(GO) test -tags loadtest -timeout $(LOAD_TIMEOUT) -count=1 -v -run '^TestLoadIdle$$' ./integration
load-soak:
	$(GO) test -tags loadtest -timeout $(LOAD_TIMEOUT) -count=1 -v -run '^TestLoadSoak$$' ./integration
# #955 many daemons, each with a standby, in schemas of their own on one
# PostgreSQL server: a throwaway container, as for test-postgres, whose CPU
# the scenario reads. OC_LOAD_DAEMONS sizes the runs and OC_LOAD_BUSY_RATE
# the Events a second each holder takes in its busy window.
# load-on-postgres (#1019) runs the single-daemon ingress, scheduler and
# recovery scenarios with the daemon's state on such a server
# (OC_LOAD_BACKEND=postgres), to set beside their SQLite figures;
# LOAD_POSTGRES_SCENARIOS narrows it.
LOAD_POSTGRES_SCENARIOS ?= TestLoadIngress|TestLoadScheduler|TestLoadRecovery
define load_postgres_run
	@set -eu; \
	postgres='$(POSTGRES_IMAGE)'; [ -n "$$postgres" ] || postgres=$$(scripts/pull-image.sh $(POSTGRES_PIN)); \
	name="open-conduit-load-postgres-$$$$"; \
	trap 'docker rm -fv "$$name" >/dev/null 2>&1 || true' EXIT; \
	trap 'exit 130' INT TERM; \
	docker run -d --rm --name "$$name" -e POSTGRES_PASSWORD=test -e POSTGRES_DB=conduit -p 127.0.0.1::5432 "$$postgres" -c max_connections=500 >/dev/null; \
	ready=0; \
	for i in $$(seq 1 120); do \
		if docker exec "$$name" pg_isready -q -h 127.0.0.1 -U postgres -d conduit; then ready=1; break; fi; \
		sleep 0.5; \
	done; \
	if [ "$$ready" != 1 ]; then echo "load-postgres: PostgreSQL did not become ready" >&2; docker logs "$$name" >&2; exit 1; fi; \
	port=$$(docker port "$$name" 5432/tcp | head -n 1 | sed 's/.*://'); \
	export OPEN_CONDUIT_PREVIOUS_RELEASE='$(CURDIR)/bin/previous-$(PREVIOUS_RELEASE)/open-conduit'; \
	export PGPASSWORD=test OPEN_CONDUIT_TEST_POSTGRES="postgres://postgres@127.0.0.1:$$port/conduit?sslmode=disable" OC_LOAD_PG_CONTAINER="$$name"; \
	$(2) $(GO) test -tags loadtest -timeout $(LOAD_TIMEOUT) -count=1 -v -run '^($(1))$$' ./integration
endef
load-postgres:
	$(call load_postgres_run,TestLoadPostgresDaemons,)
load-on-postgres:
	$(call load_postgres_run,$(LOAD_POSTGRES_SCENARIOS),OC_LOAD_BACKEND=postgres)

# The in-transaction extension calls' performance budget (#428), without
# -race so the numbers are the protocol's: make check runs the same test
# under -race with the budget scaled.
bench-extension:
	$(GO) test -timeout $(TEST_TIMEOUT) -count=1 -run 'TestInTransactionRPCBudget' -v ./integration

# 07-01 transport evidence: JSON-RPC over stdio versus go-plugin/gRPC on one
# workload. A separate module keeps go-plugin and gRPC out of go.mod; it
# downloads those modules on first run, so it is not part of check.
protocol-prototype:
	cd prototypes/transport && $(GO) test -timeout $(TEST_TIMEOUT) -count=1 -v ./...

# 07-03 extension packages: each first-party subprocess package and example
# as an installable directory. A first-party package is its manifest and
# certification fixture: bin/open-conduit serves it (`open-conduit
# extension-run NAME`, #428), so it builds no executable of its own. The
# examples, written as a third party would, ship their own binaries.
PACKAGES_DIR ?= dist/packages
RUNNABLE_PACKAGES = aws slack github shell claude-code sentry pagerduty codex chat-completions mcp posthog human observe linear jira bitbucket schedule introspection srt git docker ssh ngrok cloudflared oidc otlp webhook
# BUNDLED_PACKAGES are the runnable packages the release archive carries
# (Bundled in cmd/open-conduit/extension_run.go); release-snapshot checks each.
BUNDLED_PACKAGES = $(filter-out sentry pagerduty,$(RUNNABLE_PACKAGES))
EXTENSION_PACKAGES = notes:./protocol/examples/notes/cmd/notes-extension runner:./protocol/examples/runner/cmd/runner-extension

packages: build
	@set -eu; for name in $(RUNNABLE_PACKAGES); do \
		dir=$(PACKAGES_DIR)/$$name; rm -rf $$dir; mkdir -p $$dir; \
		bin/open-conduit extension-run $$name package-manifest > $$dir/open-conduit-extension.json; \
		bin/open-conduit extension-run $$name package-certification > $$dir/certification.json; \
		bin/open-conduit extension-run $$name package-playbooks $$dir/playbooks; \
		echo "packaged $$dir"; \
	done
	@set -eu; for spec in $(EXTENSION_PACKAGES); do \
		name=$${spec%%:*}; pkg=$${spec#*:}; dir=$(PACKAGES_DIR)/$$name; \
		rm -rf $$dir; mkdir -p $$dir; \
		$(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $$dir/$$name-extension $$pkg; \
		$$dir/$$name-extension package-manifest > $$dir/open-conduit-extension.json; \
		$$dir/$$name-extension package-certification > $$dir/certification.json; \
		echo "packaged $$dir"; \
	done
	@# setup lives in github.com/open-conduit/extension-setup (go.mod tool)
	@# and is laid out as the release archive bundles it.
	GO='$(GO)' LDFLAGS='$(LDFLAGS)' scripts/bundle-packages.sh $(PACKAGES_DIR)/.bundled
	rm -rf $(PACKAGES_DIR)/setup && mv $(PACKAGES_DIR)/.bundled/*/extensions/setup $(PACKAGES_DIR)/setup && rm -rf $(PACKAGES_DIR)/.bundled

# The TypeScript SDK (sdk/typescript), the web view's React app
# (internal/web/app, whose build static/view.js is committed, so check needs
# no Node; its tests fail when that is out of date) and the example packages
# (protocol/examples/weather, memvault, jwks, farm, shelf, steps, signoff, yard, tally, clerk and window). Installing their npm dependencies uses the
# network, so it is explicit, as config-deps is; ts-check checks they are
# formatted with Prettier's defaults (npm run format fixes it), typechecks
# and unit-tests them, and ts-packages bundles the examples into the package
# layout certify runs (installing its dependencies first if ts-deps hasn't).
# These three and certify need Node 22.18 or later (require-node).
TS_DIRS = sdk/typescript sdk/management internal/web/app protocol/examples/weather protocol/examples/memvault protocol/examples/jwks protocol/examples/farm protocol/examples/shelf protocol/examples/steps protocol/examples/signoff protocol/examples/yard protocol/examples/tally protocol/examples/clerk protocol/examples/window
NODE_MIN = 22.18

require-node:
	@scripts/require-tool.sh node 'install Node $(NODE_MIN) or later (with npm)' $(NODE_MIN)
	@scripts/require-tool.sh npm 'install Node $(NODE_MIN) or later (with npm)'

ts-deps: require-node
	@set -eu; for d in $(TS_DIRS); do (cd $$d && npm ci --no-audit --no-fund); done

ts-check: require-node
	@set -eu; for d in $(TS_DIRS); do (cd $$d && npm run --silent format:check && npm run --silent typecheck && npm test --silent); done

# Runs the package `extension new --lang ts` writes, on the weather example's
# dependencies (installing them and the SDK's first if ts-deps hasn't).
# certify runs it, as the CI job with both Go and Node.
ts-scaffold-check: require-node
	@set -eu; for d in $(TS_DIRS); do (cd $$d && { [ -d node_modules ] || npm ci --no-audit --no-fund; }); done
	OPEN_CONDUIT_TS_SCAFFOLD_TESTS=1 go test ./integration -run '^(TestExtensionNewTS|TestTutorialFirstExtensionTS)$$' -count=1

# The management API's TypeScript client (sdk/management) against a daemon:
# create Work, list runs and read a run's live output. certify runs it, as
# the CI job with both Go and Node.
ts-client-check: require-node
	cd sdk/management && { [ -d node_modules ] || npm ci --no-audit --no-fund; }
	OPEN_CONDUIT_TS_CLIENT_TESTS=1 go test ./integration -run '^TestManagementClientTS$$' -count=1

ts-packages: require-node
	@set -eu; for name in weather memvault jwks farm shelf steps signoff yard tally clerk window; do \
		(cd protocol/examples/$$name && { [ -d node_modules ] || npm ci --no-audit --no-fund; } && node scripts/package.mjs $(abspath $(PACKAGES_DIR))/$$name); \
	done

# The shared secret suites (conformance.RunSecretWriter and RunSecretHost)
# against the packaged TypeScript vault, memvault, in its own process under
# the host, and its weakened modes failing them. certify runs it, as the CI
# job with both Go and Node.
ts-secrets-check: require-node ts-packages
	OPEN_CONDUIT_TS_MEMVAULT=$(abspath $(PACKAGES_DIR))/memvault go test ./integration -run '^TestTSMemvault' -count=1

# The shared credential verifier cases (conformance.RunVerifier) against
# the packaged TypeScript verifier, jwks, in its own process under the host
# and a fake identity provider, and its weakened modes failing them.
# certify runs it, as the CI job with both Go and Node.
ts-verifier-check: require-node ts-packages
	OPEN_CONDUIT_TS_JWKS=$(abspath $(PACKAGES_DIR))/jwks go test ./integration -run '^TestTSJWKS' -count=1

# The container provider checks (conformance.CheckContainerProvider,
# CheckContainerPlacer and CheckContainerForwarder) against the packaged
# TypeScript container provider, farm, in its own process under the host,
# and its cleartext mode failing the forward check. certify runs it, as
# the CI job with both Go and Node.
ts-containers-check: require-node ts-packages
	OPEN_CONDUIT_TS_FARM=$(abspath $(PACKAGES_DIR))/farm go test ./integration -run '^TestTSFarm' -count=1

# The shared backup destination cases (conformance.RunBackup) against the
# packaged TypeScript destination, shelf, in its own process under the
# host, and the artifact suite (conformance.RunArtifacts) against its
# artifact store through the host's provider client, with its corrupting
# and losing modes failing them. certify runs it, as the CI job with both
# Go and Node.
ts-storage-check: require-node ts-packages
	OPEN_CONDUIT_TS_SHELF=$(abspath $(PACKAGES_DIR))/shelf go test ./integration -run '^TestTSShelf' -count=1

# The shared executor suites (conformance.RunExecutor, RunInjectExecutor
# and RunStateSweeper) against the packaged TypeScript executor, steps, in
# its own process under the host, an attempt outliving the process that
# started it, and its hoarding mode failing the state sweep. certify runs
# it, as the CI job with both Go and Node.
ts-executor-check: require-node ts-packages
	OPEN_CONDUIT_TS_STEPS=$(abspath $(PACKAGES_DIR))/steps go test ./integration -run '^TestTSSteps' -count=1

# The shared action, panel and request contracts (conformance.RunActions,
# RunPanels and RunRequests) against the packaged TypeScript sign-off
# desk, signoff, in its own process under the host, its annotations and
# probe as the host reaches them, and its lenient, stray and loose modes
# each failing the contract its defect breaks. certify runs it, as the CI
# job with both Go and Node.
ts-actions-check: require-node ts-packages
	OPEN_CONDUIT_TS_SIGNOFF=$(abspath $(PACKAGES_DIR))/signoff go test ./integration -run '^TestTSSignoff' -count=1

# The packaged TypeScript resource, sandbox and tunnel providers, yard, in
# its own process under the host: its workspaces' leases, its fence's plans
# and adoption and its gate's relay, as the host's adapters reach them, and
# resources.workspace, sandboxes.policy and tunnels.policy certified, with
# its loose mode failing each. certify runs it, as the CI job with both Go
# and Node.
ts-providers-check: require-node ts-packages
	OPEN_CONDUIT_TS_YARD=$(abspath $(PACKAGES_DIR))/yard go test ./integration -run '^TestTSYard' -count=1

# The packaged TypeScript telemetry exporter, metrics, sink and run
# environment, tally, in its own process under the host: what it counts
# from the host's exporter, metrics and sink adapters, the events it
# captures and the run layer the host writes, with its sloppy mode refused
# where the host refuses it. certify runs it, as the CI job with both Go
# and Node.
ts-telemetry-check: require-node ts-packages
	OPEN_CONDUIT_TS_TALLY=$(abspath $(PACKAGES_DIR))/tally go test ./integration -run '^TestTSTally' -count=1

# The packaged TypeScript config candidate and setup flow, clerk, in its own
# process under the host: proposals made through the host's config
# service, the candidate it answers on handles the host holds, and
# `open-conduit init clerk` driven through the setup callbacks, with its
# sloppy mode's pointer refused by the host. certify runs it, as the CI job
# with both Go and Node.
ts-config-check: require-node ts-packages
	OPEN_CONDUIT_TS_CLERK=$(abspath $(PACKAGES_DIR))/clerk go test ./integration -run '^TestTSClerk' -count=1

# The packaged TypeScript in-transaction and routing hooks, window, in its
# own process under the host: its recurrence, dependency filter, operation
# and start gates (with work.settle_hold), wait target, segment end and
# rendering, with its sloppy mode's occurrence and target refused by the
# host. certify runs it, as the CI job with both Go and Node.
ts-hooks-check: require-node ts-packages
	OPEN_CONDUIT_TS_WINDOW=$(abspath $(PACKAGES_DIR))/window go test ./integration -run '^TestTSWindow' -count=1

# 07-03 certification: the public runner over the two first-party workloads
# and the examples, the TypeScript one included (reports beside the
# packages), then the negative controls, which must each fail their
# criterion. certify-packages is all of it but the controls: they are
# integration tests like any other, so CI's integration job runs them, under
# -race, and its certify job doesn't run them a second time.
certify: certify-packages
	$(GO) test -timeout $(TEST_TIMEOUT) -count=1 -v -run 'TestCertification' ./integration

certify-packages: require-node build packages ts-packages ts-scaffold-check ts-client-check ts-secrets-check ts-verifier-check ts-containers-check ts-storage-check ts-executor-check ts-actions-check ts-providers-check ts-telemetry-check ts-config-check ts-hooks-check
	@set -eu; for name in aws slack github shell claude-code sentry pagerduty codex chat-completions mcp posthog human observe linear jira bitbucket schedule introspection srt git docker ssh ngrok cloudflared oidc otlp webhook notes runner setup weather memvault jwks farm shelf steps signoff yard tally clerk window; do \
		bin/open-conduit extension certify $(PACKAGES_DIR)/$$name --report $(PACKAGES_DIR)/$$name.certification.json; \
	done

# What cuts a release (scripts/release.sh), installed in node_modules, and its
# test against a throwaway repository.
release-deps: require-node
	npm install --no-save --no-package-lock --no-audit --no-fund semantic-release@25 @semantic-release/exec@7 conventional-changelog-conventionalcommits@9

release-test: require-node
	scripts/check-temp-dir.sh scripts/test-release.sh

# 09-03 release packaging without publishing: GoReleaser --snapshot builds
# every platform's archive, the checksums and the Homebrew cask into
# dist/release (.goreleaser.yaml). Then this host's archive is extracted and
# smoke-tested, its binaries must report the snapshot version, and the cask
# must link only open-conduit and state no license, and the daemon's image
# is built from the Linux archives and checked (`make image`). CI runs it on
# pull requests, and for the release workflow before it publishes.
GORELEASER ?= goreleaser
RELEASE_DIR = dist/release
release-snapshot:
	@scripts/require-tool.sh $(GORELEASER) 'install GoReleaser v2 (https://goreleaser.com/install/), or set GORELEASER'
	$(GO) mod tidy -diff
	$(GORELEASER) release --snapshot --clean --skip=sign
	@set -eu; host=$$($(GO) env GOOS)_$$($(GO) env GOARCH); \
		test $$(ls $(RELEASE_DIR)/open-conduit_*.tar.gz | wc -l) -eq 4; \
		test $$(wc -l < $(RELEASE_DIR)/checksums.txt) -eq 4; \
		grep -q '"sqlite"' dist/record-formats.json; \
		(cd $(RELEASE_DIR) && if command -v sha256sum >/dev/null 2>&1; then sha256sum -c checksums.txt; else shasum -a 256 -c checksums.txt; fi); \
		archive=$$(ls $(RELEASE_DIR)/open-conduit_*_$$host.tar.gz); \
		version=$$(basename $$archive .tar.gz); version=$${version#open-conduit_}; version=$${version%_$$host}; \
		rm -rf $(RELEASE_DIR)/smoke; mkdir -p $(RELEASE_DIR)/smoke; tar -xzf $$archive -C $(RELEASE_DIR)/smoke; \
		$(RELEASE_DIR)/smoke/open-conduit --version | grep -q "^open-conduit $$version "; \
		$(RELEASE_DIR)/smoke/os --version | grep -q "^os $$version "; \
		test ! -e $(RELEASE_DIR)/smoke/extensions/codex/codex-extension; \
		listed=$$($(RELEASE_DIR)/smoke/open-conduit extension list); \
		for name in setup $(BUNDLED_PACKAGES); do \
			printf '%s\n' "$$listed" | grep -q "^  $$name .*(bundled with open-conduit)" || { echo "release-snapshot: $$name is not bundled" >&2; exit 1; }; \
		done; \
		cask=$(RELEASE_DIR)/homebrew/Casks/open-conduit.rb; \
		grep -q '^  binary "open-conduit"$$' $$cask; \
		test $$(grep -c '^  binary ' $$cask) -eq 1; \
		! grep -qi 'license' $$cask; \
		echo "snapshot $$version: 4 archives, checksums verified, setup $(BUNDLED_PACKAGES) bundled, cask links open-conduit only"
	$(MAKE) --no-print-directory smoke-run SMOKE_BIN=$(RELEASE_DIR)/smoke
	$(MAKE) --no-print-directory image
