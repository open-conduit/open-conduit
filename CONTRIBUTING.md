# Contributing to Open Conduit

This guide covers setting up a checkout, the checks a change must pass, and the rules the code follows. [The architecture section of the docs site](https://open-conduit.github.io/open-conduit/architecture/) describes how each part is built and what it guarantees, and [the docs index](docs/README.md) lists the build and check commands. AI coding agents should also follow [AGENTS.md](AGENTS.md).

Open Conduit's core is released under the [FSL-1.1-ALv2](LICENSE), and the extension SDKs, public contracts and examples under the MIT License (each of those directories holds its own `LICENSE`). A contribution is accepted under the licence of the directory it changes; [Licensing](https://open-conduit.github.io/open-conduit/reference/licensing/) lists them. Ask before you start a large change.

To report a vulnerability, follow [SECURITY.md](SECURITY.md). Don't open a public issue for it.

## Setup

You need Go, Python, Make and Git, on macOS or Linux; [Toolchain](#toolchain) lists the versions and what else some targets need.

```sh
make config-deps   # once: installs the config schema checker into .venv-contracts
make check         # what CI runs
```

`make config-deps` is the only step that installs anything. Apart from Go fetching the modules `go.mod` and `tools/go.mod` pin into its module cache the first time, `make check` runs offline. It runs `check-static`, which is everything but the tests:

- `fmt-check`: `gofmt` on every Go file. Run `make fmt` to fix it.
- `vet`: `go vet`, including the fault-injection build tag.
- `lint`: [staticcheck](https://staticcheck.dev/) with the checks `staticcheck.conf` selects, including the fault-injection build tag. Fix a finding rather than disabling its check; when a check is wrong for this code base, turn it off in `staticcheck.conf` with a comment saying why.
- `boundaries`: the package boundary checker (below).
- `config-check`: the configuration schema and its example fixtures.
- `docs-check`: the README and docs examples (below), and that the generated reference pages are current.
- `build` and `smoke`: builds `bin/open-conduit` and `bin/os`, and runs their help and version commands.

and then `test`:

- `test-unit`: `go test -race` on every package but `integration/`.
- `test-rerun`: the same packages (but the storage suites: the SQLite backend's and `conformance`'s) built with `-tags rerun`, which aborts the first run of every transaction in the SQLite backend and the reference store with `storage.ErrTransient` and lets `storage.Retry` run it again. A `Transact` or `View` callback that accumulates into state outside it, keeps a flag from an earlier run or runs an effect inside the transaction fails its own tests here.
- `test-integration`: the daemon integration tests in `integration/`, under `-race`. This is the slow part. `scripts/test-integration.sh` builds the test binary once and runs the tests from a pool of processes (`scripts/test-pool`), `INTEGRATION_PROCS` at a time (one for each processor by default): each process takes the next tests from one queue, the longest first, so the processes finish together and there is no list of slow tests to keep. `INTEGRATION_SLICE` takes one share of the package (`make test-integration INTEGRATION_SLICE=2/4`), which is how CI spreads it over runners. The slices are evened by the processor time each test costs, from `integration/testdata/durations.txt`. A test the file doesn't list counts as a second, so a new test needs no entry; a run of the whole package says when the file has drifted, and `make integration-durations` rewrites it. A test runs in a process with only some of the others, so it can't rely on state another test left behind. The performance budget tests (`TestInTransactionRPCBudget*`) are not in the pool: they run alone after it, in the run that takes slice 1. The docs tests (`TestDocs*`) are left out, since `docs-check` runs them. A plain `go test -race ./...` runs the whole integration package in one process under go test's default ten-minute timeout, which a loaded machine can exceed; the timeout's panic then names whichever test happened to be running. Pass `-timeout 20m` (`make test` does), or run the integration tests through `make test-integration`.

CI runs the same checks on Linux with the current stable Go, spread over parallel jobs so a pull request waits only for the slowest: `make check-static`, `make test-unit`, `make test-rerun`, `make test-integration` over several runners that take a slice of the package each, and `make ts-check` with `make certify`. The required `check` job passes when they all have. `make cross-build`, `make release-snapshot` and `make image` run alongside. Each Go job restores the shared module cache and a build cache that a job building the same things saved on its last run on `main` (`.github/actions/go`), so a pull request compiles only what it changed. The cross-build and packaging jobs share one. The release restores none of them, and builds from nothing. The action also prunes the restored cache to what the run that saved it used, so a cache doesn't grow with every merge; the unit tests still run with `-count=1`, so no test result is reused. On macOS, CI runs only the process sandbox's isolation tests (the `sandbox` job), and only on a push to `main` and in a release, so that a pull request never waits for a macOS runner: a break there shows once the change has merged, and stops a release. To run them on a branch first, run the release workflow on it with `dry_run`, or on a Mac with srt installed run `OPEN_CONDUIT_SANDBOX_TESTS=1 go test -count=1 -run 'TestSandbox|TestSweepFindsSandboxedChildren|TestHealth' ./integration/ ./extensions/git/ ./extensions/srt/ ./extension/`. CI tests nothing else on macOS, and doesn't test the Go 1.27.3 minimum, so check those locally when a change could affect them. A pull request that only changes docs (`site/`, `docs/**/*.md` and the Markdown at the repository root) skips it and runs `make docs-check` instead; the docs site only builds when `site/` changes, or the web view's tokens and fonts that it shares (`internal/web/static`). To check the minimum toolchain locally:

```sh
GOTOOLCHAIN=go1.27.3 make check
```

Other targets:

```sh
make cross-build          # darwin and linux, amd64 and arm64, into dist/ (build evidence only)
make drill                # the daemon kill and restart drills on their own
make drill-replication    # replicate a daemon with Litestream, lose its disk, restore and start
make test-postgres        # the PostgreSQL store against the shared storage suite, on a throwaway postgres:17 container (needs Docker)
make ts-deps              # once: installs the TypeScript SDK's and example's npm dependencies (needs Node 22.18+)
make ts-check             # Prettier, typecheck and unit tests for the TypeScript SDK, its examples and the web view's React app (npm run format fixes formatting)
make certify              # builds the extension packages and certifies them, plus the negative controls (needs Node and npm)
make protocol-prototype   # the extension transport comparison; downloads its own modules on first run
make docs-check           # only the docs example checks
make docs-gen             # rewrite the generated reference pages (CLI, config, toolbelt operations)
make release-snapshot     # a local release build with GoReleaser (below); publishes nothing
make image                # the daemon's image, built and checked from the snapshot's Linux archives (needs Docker)
```

`make protocol-prototype` lives in its own Go module under `prototypes/transport`, so its dependencies never enter `go.mod`. It needs the network the first time, which is why it isn't part of `make check`.

### Toolchain

| Tool | Version | Needed by |
| --- | --- | --- |
| Go | 1.27.3 or later (the `go` line in `go.mod`) | everything |
| Make, Git | any recent | everything |
| Python | 3.10 or later, as `python3` (or set `PYTHON`) | `config-deps`, which creates the `.venv-contracts` virtualenv `config-check` runs in |
| staticcheck | pinned in `tools/go.mod`; nothing to install | `lint` |
| Node, with npm | 22.18 or later | `ts-deps`, `ts-check`, `ts-packages`, `certify` |
| GoReleaser | v2, on your PATH (or set `GORELEASER`) | `release-snapshot` |
| Docker | a running daemon (OrbStack or Docker Desktop on macOS) | `container-test`, `test-postgres`, `gateway-image`, `image` |

staticcheck is a `tool` in a module of its own, `tools/go.mod`, which `make lint` runs with `go tool -modfile=tools/go.mod staticcheck`. That keeps staticcheck's dependencies out of `go.mod`, and its version and checksums in the repository. To upgrade it, run `go get -tool honnef.co/go/tools/cmd/staticcheck@<version>` in `tools/`.

Write a `package-lock.json` with the npm that CI runs on Node 24 (Node 26 for `tools/release`), not whichever one you have installed: an older npm can leave out entries that CI's `npm ci` needs, and still accept the file itself. In the package's directory, run `npx -y npm@<version> install --package-lock-only`, then check the result with `npx -y npm@<version> ci --dry-run`. The version is in the log of a recent CI run, under "Environment details" in a job on that Node's `actions/setup-node` step; it moves with that Node line's releases.

### Images the checks pull

The checks that need Docker run a few images from Docker Hub: Alpine and `alpine/git` in `container-test`, and PostgreSQL and PgBouncer in `test-postgres`. A check must not fail because one registry is down, so an image a check runs is pinned by digest and listed with every registry that serves that digest: Docker Hub, then its mirrors that need no Docker Hub sign-in (`public.ecr.aws/docker/library/<name>` and `mirror.gcr.io/library/<name>` for an official image, `mirror.gcr.io/<name>` for any other). `scripts/pull-image.sh` uses the copy already on the machine, without calling a registry, or pulls from the first registry that answers. The digest holds every registry to the same image.

To move a pin, read the new digest with `docker buildx imagetools inspect <image>:<tag>`, check that each mirror listed serves it (`docker buildx imagetools inspect <mirror>@<digest>`), and change the digest where the pin is: `POSTGRES_PIN` and `PGBOUNCER_PIN` in the `Makefile`, `dockerTestDigest` and `dockerGitDigest` in `integration/`, `buildkit` and `binfmt` in `scripts/publish-image.sh`. When you add an image to a check, give it a second registry the same way.

`make check` needs only Go, Make, Git and the `config-deps` virtualenv; it never needs Node. The web view's React app is built into `internal/web/static/view.js`, which is committed: after changing `internal/web/app`, run `npm run build` there. After changing the data the server sends it, run `OPEN_CONDUIT_UPDATE_VIEW_DATA=1 go test ./internal/web -run TestViewData`. `OPEN_CONDUIT_WEB_EXAMPLE=127.0.0.1:7499 go test ./internal/web -run TestServeExample -timeout 0` serves the pages with example Work. The targets above check for their tools first and stop with what to install (`scripts/require-tool.sh`): `config-check` without the virtualenv says to run `make config-deps`, and the Node targets say when `node` is missing or older than 22.18.

## Commits and pull requests

Use [Conventional Commits](https://www.conventionalcommits.org/): `type(scope): summary`, for example `feat(slack): …` or `fix(runtime): …`. The history uses `feat`, `fix`, `docs`, `test` and `build`; `refactor` and `chore` are fine too. The scope is usually the package or area, such as `runtime`, `github`, `workspaces` or `readme`. The commitlint workflow checks every pull request's title and commits, because the release workflow reads them to pick the next version.

Keep each commit to one change, and run `make check` before you push. If a change touches a README example or command, `make docs-check` tells you when the docs and the code disagree. The site's command line, configuration and toolbelt operations references are generated from the CLI's help, the config schema with the adapter catalogue the packages' manifests describe, and the operation registry: change those sources, then run `make docs-gen`.

Most changes need no docs edit. Edit a doc only when a user or operator must do something differently, or your change makes a sentence false. Put reasons in a comment beside the code, and what changed in the PR. Don't document routes, config, pages or tests that the code already shows.

An accepted decision record is history. Don't edit it for a later change. Write a new one, and link to it from the old.

### The merge queue

Once `main` has [GitHub's merge queue](https://docs.github.com/en/pull-requests/how-tos/merge-and-close-pull-requests/merging-a-pull-request-with-a-merge-queue), merging an approved pull request puts it in the queue instead. GitHub makes the commit it will land as, on top of `main` and whatever is ahead of it in the queue, and runs the required checks on that: `check` and `build` on those files, and `commitlint` on the squashed commit's message, with the ` (#123)` GitHub adds. The pull request lands when they pass, so there is no need to bring its branch up to date with `main` first unless the two conflict. If a check fails, GitHub takes the pull request out of the queue and leaves it open: fix it, push, and merge it again. The failed run is under Actions, on a branch that starts `gh-readonly-queue/main/`.

## Releases

Releases are cut by hand from the release workflow (Actions, release, Run workflow) on `main`. It releases the commit `main` was at when the run started: CI's checks must have passed on that commit's files, so it runs whichever of them have not already (`scripts/checked.py`; after a green push to `main`, usually none), and anything that merges meanwhile waits for the next release. Beside them it takes the daemon through an upgrade's first day on a store of half a million events, on SQLite and on PostgreSQL (`make load-scale`), and a step over its limit stops the release. When the release is itself the repair of what that found, tick `despite_scale`: it goes out all the same, and the run's summary says so. Then semantic-release picks the next version from the Conventional Commits since the last tag and tags the commit, and GoReleaser publishes the GitHub release with the generated notes: `open-conduit` and `os` for macOS and Linux on amd64 and arm64, with `checksums.txt`. With no `feat`, `fix`, `perf` or breaking commit since the last tag, nothing is released; a run that releases nothing for any other reason fails. It then pushes the daemon's image, `ghcr.io/open-conduit/open-conduit`, built from the Linux archives (`scripts/publish-image.sh`, `image/Dockerfile`). The image is pushed after GoReleaser has published, so a failed push leaves the release without its image; CI builds both of its platforms first (`make image`) to make that unlikely. To publish it for a release that has none, check out the tag, download its Linux archives with `gh release download vX.Y.Z -p 'open-conduit_*_linux_*.tar.gz' -D dist/release`, sign Docker in to `ghcr.io` with a token that can write packages, and run `scripts/publish-image.sh X.Y.Z`. The workflow's `release` job, which tags and publishes, runs in the GitHub environment `release`, which is open to `main` alone, so each release is listed as a deployment; a dry run names no environment. The Homebrew cask in `open-conduit/homebrew-tap` is updated only when `HOMEBREW_TAP_TOKEN`, a secret that belongs to that environment, is set. Before GoReleaser, `scripts/publish-sdk.sh` publishes `@open-conduit/sdk` to npm at the release's version, using npm trusted publishing, so there is no npm token to keep. The package needs setting up once on npmjs.com: the `open-conduit` scope, then a trusted publisher for repository `open-conduit/open-conduit`, workflow `release.yml` and environment `release`. Until the package exists on npm, a refused publish is a warning and the release carries on; after that, a failed publish stops the release before the binaries ship. npm accepts trusted publishing only from GitHub-hosted runners, so the `release` job runs on `ubuntu-latest`; the checks run before it in the `verify` job. A release that fails after tagging leaves its tag behind, and the next run counts from that tag: if there is no GitHub release for it, delete the tag (`git push origin :refs/tags/vX.Y.Z`) before running the workflow again. Run the workflow with `dry_run` to see the next version and its notes; on a branch, that tries a change to the workflow before it merges. `main` only takes changes through pull requests, so a release commits nothing back to it: the GitHub releases are the changelog, and `CHANGELOG.md` stops at 1.0.0.

`make release-snapshot` runs the same GoReleaser build locally with `--snapshot` (CI runs it on every pull request that changes code). It needs `goreleaser` v2 on your PATH. It writes every archive, the checksums and the cask into `dist/release`, then smoke-tests this machine's archive and checks the version the binaries report. `make image` then builds the daemon's image for both platforms from the Linux archives it wrote, as a release does, and checks the one for your Docker; CI runs it after the snapshot. Building the other platform needs emulation, which the script registers itself (a privileged `tonistiigi/binfmt` container) when the builder lacks it. What the build fetches from Docker Hub has a second registry, as the images the checks pull do (above), in a release too: the builder's BuildKit and the emulator's installer are pinned by digest, and the image's base stays a tag, taken from the first registry that answers for it. A copy's tag can be behind Docker Hub's, so the build says when it used one.

## Package boundaries

The core knows nothing about GitHub, Slack, Git or Claude. Decision B01 in [package boundaries](https://open-conduit.github.io/open-conduit/architecture/packages/) sets out who may import what:

- `domain`, `extension`, `storage`, `observability` and `protocol` are the public contracts.
- `internal/runtime` uses only the public contracts. It never imports an extension, executor, SQLite, config or management code. Its tests may run it over SQLite through `internal/runtime/runtimetest`, which production code can't import.
- Extensions (`extensions/<name>`, executors included: an executor is an extension that declares one) use the public contracts, `client` and the protocol SDK they are served with, never the runtime, SQLite or each other. The exceptions are the shared tracker kit, which Linear, Jira and Bitbucket may use, and the shared model provider kit (`extensions/modelprovider`), which the Chat Completions, Codex and Claude Code executors may use.
- `internal/bootstrap` and `cmd/open-conduit` are the composition root that wires implementations together.

`scripts/check-boundaries` (`make boundaries`) enforces these rules over Go's resolved production and test dependency graph, so a test import can't bring in an adapter either. It also checks the core's source. The public contracts and `internal/runtime` import only the standard library (and not `database/sql`) unless the checker's `thirdParty` allowlist names a module. Their code, comments aside, names no service, executor or workflow (`github`, `slack`, `claude`, issue, review, pull request). No production file in `internal/bootstrap` imports an extension or executor: bootstrap composes only packages. Only an extension's own code, the SDKs that serve it (`protocol/sdk`) and `integration`'s tests import `extension/inproc`. A new top-level package is refused until it has a rule. Add the rule to `scripts/check-boundaries/main.go` and a case to its tests ([decision B10](https://open-conduit.github.io/open-conduit/architecture/package-ownership/)).

## Shared conformance suites and negative controls

`conformance` holds reusable suites for the public contracts. Every implementation of a contract runs them:

- `RunStorage` for coordination storage;
- `RunRuntime` for routing, waits, races and causal limits;
- `RunReconcile` for a host reading a source that changes, stops answering or has an item it can't read, mid-scan;
- `RunIngress`, `RunExecutor`, `RunInjectExecutor`, `RunExecutorUsage`, `RunToolbelt` and `RunObserver` for extensions, executors, the toolbelt and telemetry;
- `RunExtensionKV` for an extension's scoped storage;
- `RunWrites` for an operation that writes something to a service once (a comment, a review, an issue): what it does when the service refuses it, limits it or loses the answer;
- `RunOutcomeWrites` for a comment that passes publish from a Work's outcome, with no caller to try again: which refusals end it and which are tried again later.

`conformance/reference` has small in-memory doubles for testing the suites themselves. Production code and runtime tests must not use them. Runtime tests run against the runtime under test, and real compositions belong in `integration/`.

A passing suite only means something if it can fail. Each suite has negative controls: deliberately weakened implementations, such as storage that loses deduplication, a toolbelt that skips authority or an extension that drops a version check. The control tests pass only when the suite rejects them (`TestWeakened…` in `conformance` and `internal/storage/sqlite`, and `TestCertificationNegativeControls` for extension packages). If you add a case to a suite, add or extend a negative control that the case catches.

## Adding an extension

Every extension, first-party or not, runs as a package: its own process, speaking the [extension protocol](https://open-conduit.github.io/open-conduit/architecture/extension-protocol/), discovered from its manifest and composed by bootstrap through the same surfaces as any other. Bootstrap names no extension, so nothing registers one in process. There are two ways to write one, and both implement the same public contracts from `extension` (ingress, route handlers, toolbelt operations, executors, resource providers) and run the same shared suites.

**A Go library on `extension/inproc` (first-party).** Add a package under `extensions/<name>` that imports only the public contracts. Implement the surfaces it has from `extension/inproc` (config types, operations, routes, start, configure, toolbelt registration, actions, annotations, rendering, tasks, doctor checks, playbooks, telemetry). Describe its config types' fields with `Fields` on each `inproc.ConfigType` (and `inproc.Executor`), and its `open-conduit init` setup, if it has one, with `inproc.SetupFlower`. Then bundle it as a package: add `extensions/<name>/pkg` with a `Manifest` and a `Main` that serve the extension through `protocol/sdk/inprocsdk`, which declares the manifest from those surfaces (with what it can't read from them, such as the title, summary and permissions, in a base manifest) and serves each surface over the protocol. Its manifest's command is `protocol.HostRunCommand(name)`, so `open-conduit extension-run <name>` serves it and it builds no executable of its own: add it to `runnable` in `cmd/open-conduit/extension_run.go` (with `Bundled` set, so the release archive carries it) and to `RUNNABLE_PACKAGES` in the Makefile, and certify it (`make certify`). `extensions/human` and `extensions/posthog` are good models, and `extensions/schedule` shows ingress, webhooks, timers and derived Events. If the contract lacks a surface you need, add it to the protocol, `protocol/sdk` and the `internal/extproc` adapter, so an installed package can use it too, and to `extension/inproc` and `inprocsdk`; never wire the extension into bootstrap.

**A program on `protocol/sdk` (installed package).** Write a program on `protocol/sdk` that speaks the extension protocol over stdin and stdout, then package, install and certify it with `open-conduit extension`. [Extension packaging](https://open-conduit.github.io/open-conduit/architecture/extension-packaging/) is the guide, and `protocol/examples/notes` and `protocol/examples/runner` are complete examples. A setup sets `sdk.Extension.Setups` and the manifest's `setup`. `sdk/typescript` is the SDK for TypeScript, and `protocol/examples/weather`, `protocol/examples/memvault`, `protocol/examples/jwks`, `protocol/examples/farm`, `protocol/examples/shelf`, `protocol/examples/steps`, `protocol/examples/signoff`, `protocol/examples/yard`, `protocol/examples/tally`, `protocol/examples/clerk` and `protocol/examples/window` are examples written with it. `extensions/sentry` and `extensions/pagerduty` are sources written only on the SDK and served by `open-conduit extension-run`, each with a fake of its service for tests and certification.

Either way, run the shared suites against it in its own tests, and add an end-to-end case in `integration/` when it changes daemon behavior. Domain types stay in the extension: core gets no new primitive, and the runtime never learns the service's vocabulary. `make certify` runs the conformance runner over every package `open-conduit extension-run` serves. The protocol and packaging are provisional.

An extension runs with the operator's privileges either way. The host enforces the protocol surface, but it is not a sandbox (see [SECURITY.md](SECURITY.md#trust-model)).

## Tests

- **No real services.** Tests never call GitHub, Slack, Linear, Jira, Bitbucket, PostHog or Claude. Use the in-repo fakes, such as `extensions/github/githubtest` and `extensions/slack/slacktest`, which serve each service's API over `httptest`, and fake processes for CLIs.
- **No real time.** Use the explicitly advanced `conformance.Clock` (`conformance.NewClock()`), or inject a `Now func() time.Time` where a component takes one. Don't wait for timers with sleeps. Wait on a barrier or a condition with a deadline instead. In `integration/`, `eventually` (and `waitFor`, `waitWithin`, `drill.until` built on it) is the one place that polls a condition, and `drill.settle` waits for the daemon's loop barrier: full host loop passes that began after the call, published by the `faultinject` build. To show that something did not happen, settle and then check. `TestNoSleep` parses `integration/`, `conformance/` and `internal/runtime/` and fails on any `time.Sleep` beyond its allowlist, which may only shrink.
- **No shared state.** Use `t.TempDir()` for config, state and workspaces. Never read or write the operator's `~/.config/open-conduit` or `~/.local/state/open-conduit`. Stop every process a test starts, and check that none is left behind. A run or task wrapper detaches into a process group of its own, which only a host's sweep bounds, so the harness that spawns it owns it: `extensions/claudecode`'s harness and `integration/`'s drill kill every group under their root in a cleanup, and the claude-code package's `TestMain` fails a run that leaves one alive. Leave nothing in the temp directory either: something kept for the whole test binary (a binary built once) needs removing after the run (in `integration/`, make it with `keptDir`, or `sharedBuild` for a build parallel runs can share; each holds a lock for the run's life, so `TestMain` clears them after the run and the next run reclaims what a timed-out or killed one left). `make test-unit` and `make test-integration` run under `scripts/check-temp-dir.sh`, which fails a run that leaves anything there.
- **Race detector.** `make check` runs everything with `-race`. A flaky test is a bug, so fix it rather than retrying.
- **Runtime tests.** `go test ./internal/runtime/...` runs the shared runtime suite (`conformance.RunRuntime`) and the router, scheduler, wait, timer, causal and ingress cases against the production runtime on SQLite in a temp dir with `conformance.Clock`, in seconds. `internal/runtime/runtimetest` has the fixtures. Put a case there when it only exercises runtime semantics.
- **Real daemon tests.** `integration/` starts the real daemon on SQLite, drives it through the CLI and client, and kills and restarts it (`make drill`). Add a case there when a change crosses the daemon boundary.

## Secrets in fixtures

Never commit a real credential, token, webhook secret or private URL: not in a fixture, a test, a config example, a log or a commit message.

- Configs and fixtures hold secret references (`env:NAME`, `keyring:name`, `file:name`), never values. The config validator rejects literals in secret slots.
- Fixture values must be obviously fake, like `test-token` or `xoxb-test`. Give webhook tests a synthetic signing secret and sign the body in the test.
- Tests that check redaction should assert that the fake value is absent from output, responses and storage.
- Keep `.env` files and local operator config out of the repository.
