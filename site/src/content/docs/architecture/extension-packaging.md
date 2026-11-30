---
title: "Extension packaging, SDK and certification"
description: "How to write, package, install, upgrade, roll back, remove and certify a third-party extension package."
---

New to extensions? [Build your first extension](../../guides/first-extension/) (or [in TypeScript](../../guides/first-extension-typescript/)) is a 30-minute tutorial that writes, tests and installs one; this page is the reference behind it.

This guide covers writing, packaging, installing, upgrading, rolling back, removing and certifying a third-party extension. Installed packages run as separate processes that speak the [subprocess protocol](../extension-protocol/) (decision B08) and are supervised under its [runtime, trust model and schema evolution](../extension-protocol/#runtime-trust-model-and-schema-evolution). **Packaging, the SDK and certification are provisional**, like the protocol: they may still change, and decisions 21–32 at the end are listed for review.

Code:

- [`protocol/sdk`](https://github.com/open-conduit/open-conduit/blob/main/protocol/sdk/sdk.go): the extension-side SDK;
- [`protocol/certification.go`](https://github.com/open-conduit/open-conduit/blob/main/protocol/certification.go): the certification fixture format;
- [`conformance.Criteria`](https://github.com/open-conduit/open-conduit/blob/main/conformance/certification.go): the criteria;
- [`internal/certify`](https://github.com/open-conduit/open-conduit/blob/main/internal/certify/certify.go): the runner;
- [`internal/extproc/install.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/extproc/install.go): install, update, rollback and removal;
- [`internal/extproc/archive.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/extproc/archive.go): release archives and the platform check;
- [`internal/extproc/diagnose.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/extproc/diagnose.go): diagnostics;
- [`internal/bootstrap/extensions.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/bootstrap/extensions.go): daemon wiring.

## Starting a package

`open-conduit extension new NAME [--lang go|ts] [--dir DIR] [--module PATH] [--replace DIR]` writes a package repository in `DIR` (default `./NAME`) whose `make check` passes on its first run. With `--lang go`, the default, it holds:

- `go.mod`, with module `PATH` (default `example.com/NAME`), requiring the release of Open Conduit that ran the command, and `tool` directives for `cmd/open-conduit` and `cmd/os` so the tests and `make certify` need nothing installed. A development build requires the commit it was built from instead. `--replace DIR` builds against an Open Conduit checkout with a `replace` directive, starting from the checkout's requirements and `go.sum` so the package builds from the module cache the checkout builds from. The command runs `go mod tidy` there, so `go.sum` is complete; with `--replace`, a tidy that can't fetch what it wants is reported and the checkout's files are kept.
- `main.go`, with one operation an agent can call, `NAME.hello`, in the declare-once form, a certification fixture with a case for it, and a playbooks directory in the manifest.
- `main_test.go`, a unit test on [`sdktest`](#unit-tests-sdktest), and `e2e_test.go`, which installs the package in a real daemon with [`extensiontest`](#daemon-tests-extensiontest) and has a scripted agent call the operation.
- A `Makefile`: `check` (formatting, vet, `test -race`, build and `lint`), `package` (the [package layout](#package-layout) in `dist/NAME`), `lint` (`extension check` on it) and `certify`. `certify` uses the Open Conduit `go.mod` requires; `OPEN_CONDUIT_REF=<branch or tag>` builds Open Conduit from source at that ref instead, and skips a ref older than the version `go.mod` requires.
- `.github/workflows/ci.yml`, which runs `make check` and certifies against Open Conduit's `main` and its latest release.
- `playbooks/NAME.md`, a stub playbook naming the operation, and a README saying what to change first.

With `--lang ts` it writes the same package in TypeScript, on the [TypeScript SDK](#writing-an-extension-in-typescript):

- `package.json`, depending on the `@open-conduit/sdk` released with the Open Conduit that ran the command (they share a version), with TypeScript, esbuild and Prettier as the SDK pins them. A development build has no released SDK, so it needs `--replace DIR`, which depends on the checkout's `sdk/typescript` instead. Nothing is installed: run `npm install` first.
- `src/extension.ts`, with `NAME.hello`, its certification fixture and the playbooks directory; `src/main.ts`, the command; and `src/extension.test.ts`, on the [test host](#unit-tests-in-typescript-open-conduitsdktesting).
- `scripts/package.mjs`, which lays out the package in `dist/NAME`. It bundles the extension to a `.cjs` file, which Node loads as CommonJS whatever `package.json` is above it, and writes the executable as a small `sh` launcher. The launcher runs the bundle with the Node that packaged it while that Node still exists, whatever the daemon's PATH finds, and otherwise with the first Node on PATH, so a package copied to another machine still runs. `make package PORTABLE=1` records no path, for a package you publish: it always uses the Node on PATH.
- A `Makefile`: `check` (Prettier, the typecheck, the tests and `package`), `package`, and `lint` and `certify`, which run the `open-conduit` on PATH (or `OPEN_CONDUIT`).
- `.github/workflows/ci.yml`, which runs `make check`, then lints and certifies with Open Conduit's `main` and its latest release built by `go install`, and `.github/workflows/release.yml`, which [signs each release](#provenance).
- `playbooks/NAME.md` and a README, as for Go.

It refuses a name the [manifest rules](../extension-protocol/#manifest) or Open Conduit's own registrations rule out, and a directory that isn't empty. `TestExtensionNew` runs the command against this checkout and runs the new repository's `make check`, and `TestExtensionNewTS` (`make ts-scaffold-check`) does the same for `--lang ts`, then runs the built package with and without Node on PATH. `TestTutorialFirstExtension` does the same with every file [the tutorial](../../guides/first-extension/) shows saved over the scaffold's, then runs its install and `config set` steps on a GitHub scope's config, so the tutorial fails CI when it stops working. `TestTutorialFirstExtensionTS` does the same for [the TypeScript tutorial](../../guides/first-extension-typescript/).

## Writing an extension with the SDK

An extension is a program that speaks protocol version 1 on stdin and stdout. In Go, `protocol/sdk` does that for you. Start one with `sdk.New`, register each handler, and call `sdk.Serve`. Registering a handler also declares it, so the manifest is derived from the registrations and can't disagree with them:

```go
type ForecastRequest struct {
	City string `json:"city" doc:"The city to forecast, by name."`
	Days int    `json:"days,omitempty"`
}

func forecast(ctx context.Context, a extension.Authority, in ForecastRequest) (Forecast, error) { … }

func main() {
	ext := sdk.New("weather", sdk.Version("0.1.0")).
		Operation("weather.forecast", sdk.Handler(forecast), sdk.Guidance("Call `weather.forecast` before planning anything outdoors."))
	if sdk.PackageCommand(os.Args[1:], ext.Manifest, nil, os.Stdout) {
		return // package-manifest / package-certification
	}
	_ = sdk.Serve(ext)
}
```

`sdk.New(name, opts...)` speaks protocol version 1 and runs the command `<name>-extension` unless `sdk.Command` says otherwise. Set what can't be inferred with `sdk.Version`, `sdk.Summary`, `sdk.Permissions` and `sdk.KVVersion`, or on `ext.Manifest` directly. Each registration returns the extension, so they chain:

| Registration | Declares |
| --- | --- |
| `Operation(name, sdk.Handler(fn), opts…)`, or `sdk.Wait(fn)`, `sdk.Emit(fn)` | `operations[]` with its kind, `summary` (`sdk.Describe`), `guidance` (`sdk.Guidance`), `wants` (`sdk.Wants`, what a call does in a person's words), `commit` (`sdk.Commit`, emit only), `serves` (`sdk.Serves`, handler only) and `input` |
| `Route(handler, h, opts…)` | `routes[]`, with `samples` when `h` is an `extension.RouteSampler`, `binding` (`sdk.RouteBinding`) and `config` (`sdk.RouteConfig`) |
| `WorkKind(kind, opts…)` | `work_kinds[]`, `standing` (`sdk.Standing`), `trigger` (`sdk.Trigger(fn)`), `timed` (`sdk.Timed`: a dry run starts none of its Work) |
| `Task(name, every, fn)`, `Check(name, fn, opts…)` | `tasks[]` with its interval, `checks[]` (`sdk.Deep`) |
| `IngressType(type, lookup, families…)`, `Family(families…)` | `extensions[]` with `ingress`, and `families[]` |
| `Recurrence(kind, fn)`, `DependencyFilter(fn)` | `recurrences[]`, `dependency_filter` |

An operation's `fn` takes a typed input: `func(ctx, extension.Authority, In) (Out, error)` for `sdk.Handler`, returning an `extension.WaitPlan` or `extension.EmitPlan` for the other two. The SDK decodes the input's data into `In` strictly. A missing required field, a field `In` doesn't have, or a value of the wrong type is refused with `bad_request` and a message naming the field, before `fn` runs. Each top-level key must be exactly one of `In`'s field names, once: Go's `encoding/json` would match `Role` to `role`, and take the last of repeated keys, so the handler could read a value that a gate reading the input didn't see. `Out` is sent as the output's data, under the schema `<operation>.v1` unless `sdk.OutputSchema` names another. The JSON Schema of `In` (`sdk.SchemaOf`) becomes the operation's `input` in the manifest: its fields by their `json` names, required unless tagged `omitempty` or `omitzero` or a pointer, with a `doc` tag as the description. The host carries `input` but doesn't check calls against it yet. Use `domain.Payload` for `In` or `Out` to handle the raw payload yourself.

A registration that can't be served panics when the extension is built: `sdk.Commit` on an operation that isn't an emit, or an input that isn't a struct or a payload. The surfaces with no registration method (`Configure`, `Validate`, `Webhooks`, `Executors`, `Providers`, `Sink`, `Actions`, `Render` and the rest in the table below) are set as fields, with their declaration on `ext.Manifest.Provides`. A literal `sdk.Extension` with a hand-written `Manifest` works too, and is what older packages use:

```go
func main() {
	if sdk.PackageCommand(os.Args[1:], manifest(), certification(), os.Stdout) {
		return
	}
	_ = sdk.Serve(&sdk.Extension{
		Manifest:  manifest(),
		Configure: configure,                 // entries → ingress sources, webhook paths
		Validate:  validate,                  // config objects of your declared types
		Ingress:   func(name string) (extension.Ingress, bool) { … },
		Routes:    map[string]extension.RouteHandler{"acme": route{}},
		Operations: []extension.Operation{…}, // toolbelt operations
		Executors: map[string]extension.Executor{"acme": executor{}},
		Tasks:     map[string]func(context.Context, *sdk.Host) error{"acme-sync": sync},
	})
}
```

The SDK serves the public Go contracts unchanged, so code written for the in-process interfaces (`extension.Ingress`, `extension.Executor` and its optional controls, `extension.RouteHandler`, `extension.Operation`, `extension.ResourceProvider`, `observability.Exporter`, `extension.Setup`) runs in a subprocess as it is. The first-party Slack extension and shell executor run this way with no change to their packages ([`extensions/slack/pkg`](https://github.com/open-conduit/open-conduit/blob/main/extensions/slack/pkg/slack.go), [`extensions/shell/pkg`](https://github.com/open-conduit/open-conduit/blob/main/extensions/shell/pkg/shell.go)).

| `sdk.Extension` field | Manifest declaration | Wire methods |
| --- | --- | --- |
| `Configure`, `Migrate` | always | `configure` (KV migration first when `kv.stored < kv.declared`) |
| `Validate` | connection, extension, route (`config`), executor or resource types, and route bindings (`routes[].binding`, kind `binding`). Return an `*extension.ConfigError` to say which field is wrong and why ([config diagnostics](../extension-protocol/#config-diagnostics)) | `validate` |
| `Ingress` | `extensions[].ingress` | `ingress.push`, `ingress.reconcile` |
| `Webhooks` | `webhooks` | `webhook.handle` |
| `Routes`, `Triggers` | `routes` (`samples` for a handler that is an `extension.RouteSampler`), `work_kinds` | `route.match`, `route.samples`, `work_kind.trigger` |
| `Recurrences` | `recurrences` | `recurrence.next` |
| `Operations`, `Filter` | `operations` (`entry_gated` to offer them only with an entry), `dependency_filter` | `operation.*`, `emit.commit`, `dependency.filter` |
| `Executors` | `executors` (`pool: "jobs"` for an executor whose runs count against `settings.job_concurrency`) | `executor.*` |
| `Providers` | `resources` | `provider.*` |
| `Sandboxes` | `sandboxes` | `sandbox_provider.*` |
| `Containers` | `containers` (`forward` for an `extension.ContainerForwarder`, `place` for an `extension.ContainerPlacer`, `collect` for an `extension.ContainerCollector`, `reattach` for an `extension.ContainerReattacher`) | `container_provider.*` |
| `Tunnels` | `tunnels` | `tunnel.run`, `tunnel.url` (E→H), `validate` kind `tunnel` (`Validate`) |
| `Verifiers` | `verifiers` | `credential.verify`, `validate` kind `verifier` (`Validate`) |
| `Secrets` | `secret_schemes` (`writable` for an `extension.SecretWriter`) | `secret.serve`, `secret.store`, `secret.delete` |
| `Tasks`, `Checks`, `CheckRuns` (a check that reads the configuration view or reports its own status, code and items) | `tasks`, `checks` | `task.run`, `check.run` |
| `Exporter` | `exporters` | `telemetry.export` |
| `Sink` | permission `telemetry.sink` | `telemetry.sink` |
| `RunEnvironment` | `run_environment` | `run.environment` |
| `Annotate` | `annotate` | `work.annotate` |
| `Actions`, `Act` | `actions` (and `secret_actions`, set by hand, when an action has a `Secret`) | `work.actions`, `work.act` |
| `Render` | `render` | `event.render` |
| `Target` (`TargetResolvers`) | `targets` | `target.resolve` |
| `OnSegmentEnd` (`SegmentEnded`) | `segment_end` | `segment.ended` |
| `Setups` | `setup` (`first_run` for the setup that builds the default configuration) | `setup.run` with the `setup.*` callbacks |
| `Upcasters` | `schemas` | applied before extension code sees an older payload |
| — | `extensions[].settings`, `extensions[].describe` | none: the host reads an entry's [safe settings and describe lines](../extension-protocol/#manifest) from its config |
| — | `fields` on `connections[]`, `extensions[]`, `routes[]`, `executors[]` and `resources[]` | none: `open-conduit adapters` and the config editor show each type's [described fields](../extension-protocol/#manifest) |

Reaching the host:

- **`sdk.Host`** is passed to `Configure`, `Migrate` and tasks, and is available inside any handler through `sdk.HostFrom(ctx)`. It has KV (`Get`, `List`, `Commit`, `Update`), `Accept` (derived Events with records), `Deliver` (your own receiver's deliveries), state reads (`Works`, `Events`), `Secrets`, `ConnectionSecrets` and `BindingSecrets` (the secrets a binding of one of its executors selects, for a doctor check of the binding's credential), and `Artifact`, `Authorize` (`scope.authorize`, whether one of its scopes may read or file in another), `WaitTarget` (`wait.target`, with a wait operation) and `RenderOwned` (`event.render_owned`, with an executor). With the matching [permission](../extension-protocol/#permissions) it also has `Capture` (`telemetry.capture`), `Probes` and `Probe` (`probes`), `ConfigBase`, `ConfigEdit`, `ConfigValidate` and `ConfigTrace` (`config.read`), `Act` and `Actions` (`action.submit`), which invoke and list actions for a person the package identified on its own surface, and `SettleHold` (`work.start_gate`), which settles a hold its start gate placed.
- **`sdk.Store`** is `storage.Store` over the host. It lets code written against a coordination transaction run unchanged. KV reads carry version tokens, and one `Transact`'s writes commit as a single `kv.commit` batch whose preconditions are every key it read. A concurrent change to one of those keys applies nothing and is `storage.ErrTransient`, so wrap the store in `storage.Retry` to run the transaction again over the new values (the in-process bridge's store and `Host.Update` already are); a refusal rereading cannot cure, such as an Emission's identity clash, stays `storage.ErrConflict`. Code that retried on `ErrConflict` around `sdk.NewStore` should use `storage.Retry` instead. State reads are the scoped `state.*` methods. Every core write returns `sdk.ErrReadOnly`; an Event is instead returned from the transaction with `sdk.EmitInTx(tx, scope, parent, event)`, which the host accepts with the transaction's writes as a `kv.commit` Emission (a root Event when `parent` is empty; one already accepted is answered with `added` false and not emitted again; a causal refusal makes `Transact` return an error wrapping `inproc.ErrCausalLimit` after the rest commits), and `sdk.EventScopeInTx` reads the scope an Event was accepted into. Conflict detection covers keys read, not prefix ranges, so it is weaker than the host's serializable transactions. The Slack projector and tools run on it.
- **`sdk.Artifacts`** is `storage.Artifacts` over `artifact.*`. It writes in acknowledged chunks; Open and Delete are host-only. The shell executor writes its logs through it.

Other rules:

- Write nothing but protocol messages to stdout; `sdk.Serve` moves `os.Stdout` to stderr for you.
- Log to stderr. The host keeps a bounded log at `<state>/logs/extensions/<name>.log`.
- Exit when stdin closes.
- Keep durable state in host KV or in recovery metadata. Those are in the coordination store, so a backup bundle carries them in the same snapshot as the Work they describe, and they move with the store whatever its backend. The private state directory (`Server.StateDir()`, `<state>/extensions/<name>`) is a host-local cache: no bundle carries it, a new host starts with it empty, and after a restore it may hold files from after the bundle. Keep there only what the extension can rebuild, and check it against KV before trusting it.

Any language works: the protocol is newline-delimited JSON-RPC 2.0, and the certification runner checks a non-Go extension the same way.

### Writing an extension in TypeScript

[`sdk/typescript`](https://github.com/open-conduit/open-conduit/tree/main/sdk/typescript) is the same SDK for TypeScript on Node 22.18 or later, with no runtime dependencies. It covers serving, the host client and declare-once. `extension(name, options)` starts one, each registration declares itself in the manifest, and `main()` answers `package-manifest` and `package-certification` or serves on stdin and stdout:

```ts
import { extension, OperationError, t } from "@open-conduit/sdk";

const ext = extension("weather", { version: "0.1.0" })
  .operation("weather.forecast", {
    input: t.object({
      city: t.string({ description: "The city to forecast, by name." }),
      days: t.optional(t.integer()),
    }),
    guidance: "Call `weather.forecast` before planning anything outdoors.",
    handler: async ({ city, days = 1 }, { host, authority }) => {
      if (city === "atlantis") throw new OperationError("unknown_city", `no forecast for ${city}`);
      return { city, days, summary: "rain" };
    },
  });

void ext.main();
```

Schemas are built with `t` (`string`, `enum`, `literal`, `integer`, `number`, `boolean`, `array`, `object`, `record`, `optional`, `nullable`, `any`). One value is both the JSON Schema the manifest declares and the type the code receives, so neither needs a type assertion. An operation's input is decoded as strictly as the Go SDK decodes it: a missing required field, a field the schema doesn't have, or a value of the wrong type is refused with `bad_request` before the handler runs. Use `t.object({})` for an operation with no input. The output is sent as `<operation>.v1` unless `output` names another schema. Throw `OperationError` to refuse with your own code; anything else thrown crosses as `internal`, with the message kept in the extension's log.

| Registration | Declares |
| --- | --- |
| `operation(name, { input, summary, guidance, wants, serves, output, handler })` | `operations[]`, kind `handler`, with `summary`, `guidance`, `wants`, `serves` and `input` |
| `entryType(type, { config, validate, configure })` | `extensions[]`: a scope entry type. A config that `config` refuses, or that `validate` throws on, is invalid before the daemon applies it. The host reports what `config` refuses at each field, and a `ConfigError` thrown from `validate` with its own diagnostics ([config diagnostics](../extension-protocol/#config-diagnostics)), and `configure` receives each generation's entries with their config typed |
| `check(name, fn, { deep })` | `checks[]`; `fn` returns the detail line and throws to fail |
| `task(name, intervalSeconds, fn)` | `tasks[]` |
| `family(...families)` | `families[]`, for Events derived with `host.accept` or emitted |
| `schema(name, ...versions)` | `schemas[]`: a payload schema named `<extension>.<thing>`, with the versions it reads, ascending. An Event's `data` (ingress, `host.accept` or emitted) must be absent or carry `<name>.v<N>` for the highest, or the host refuses it with `unreadable_schema` |
| `ingressType(type, { config, validate, families, sources, push, reconcile, webhook, webhookMaxBytes })` | `extensions[]` with `ingress`, its `families[]`, and `webhooks` (with `webhook_max_bytes`) when it has a `webhook`. Each generation, `sources` turns the type's entries into the sources they register (a name and a namespace under the extension's name, a scope, a reconcile interval and any data the handlers need), which configure returns with the webhook path `/<source name>` of each that takes one |
| `route(handler, { config, match, samples })` | `routes[]`, with `config` when it has a config schema (checked at `validate`, field by field, and decoded before `match` sees it) and `samples` when it offers them, so `routes.decisions` certification and route traces apply |
| `workKind(kind, { standing, timed, runOnce, trigger })` | `work_kinds[]`; `trigger` picks the pending input that triggers the next execution |
| `wait(name, { input, summary, guidance, wants, output, handler })` | `operations[]`, kind `wait`: the handler returns the wait (keys, types, timeout), any dependencies, and the output the caller gets |
| `emit(name, { input, summary, guidance, wants, commit, output, handler })` | `operations[]`, kind `emit` (with `commit`): the handler returns the one Event to emit, and with `commit: true` a commit that runs in the accepting transaction and returns KV records and the output |
| `verifier(type, { config, fields, validate, verify })` | `verifiers[]` with `fields`, served through `credential.verify`. `config` and `validate` check a trusted issuer's config (`validate` kind `verifier`), and `verify` returns who a credential names (`subject`, `groups`, `expiresAt`) |
| `secretScheme(scheme, { summary, serve, store, delete })` | `secret_schemes[]`, served through `secret.serve`, and `writable` with `store` and `delete` (one needs the other), served through `secret.store` and `secret.delete`. `serve` returns the value a reference names, `store` the reference that reads a stored value back, and `delete` removes what a reference it stored names |
| `backupDestination(type, { config, fields, validate, put, list, files, read })` | `backup_destinations[]` with `fields`, served through `backup_destination.*`. `config` and `validate` check a `settings.backup.destinations[].config` (`validate` kind `backup_destination`), and `put`, `list`, `files` and `read` store and give back a bundle's files |
| `containerProvider(type, { settings, validate, probe, plan, create, signal, stop, inspect, list, remove, forward, place, siteRun, collect, reattach })` | `containers[]`, with `forward`, `place` (`place` and `siteRun` together), `collect` and `reattach` as the spec gives them, and `probe` when set; served through `container_provider.*`. `settings` and `validate` check a binding's container config (`validate` kind `container`), `settings` its `provider` field |
| `resourceProvider(type, { modes, config, fields, settings, validate, modeDefault, sandboxWorkspace, needsSite, acquire, lookup, reconcile, sweep, unsaved })` | `resources[]` with its `modes`, `settings` and `fields`, and `mode_default`, `sandbox`, `sites`, `sweep` and `unsaved` as the spec gives `modeDefault`, `sandboxWorkspace`, `needsSite`, `sweep` and `unsaved`; served through `provider.*`. `config` and `validate` check a binding's resource config (`validate` kind `resource`), and `modeDefault`, `sandboxWorkspace` and `needsSite` answer config check's `resource_mode`, `resource_sandbox` and `resource_site` |
| `sandboxProvider(type, { config, validate, plan, adopt })` | `sandboxes[]`, served through `sandbox_provider.plan` and `adopt`. `config` and `validate` check a binding's sandbox config (`validate` kind `sandbox`) |
| `tunnelProvider(type, { config, fields, validate, run })` | `tunnels[]` with `fields`, served through `tunnel.run`. `config` and `validate` check `settings.webhooks.tunnel.config` (`validate` kind `tunnel`) |
| `executor(name, { capabilities, config, validate, fields, pool, run, recover, resume, inject, interrupt, stop, forget, sweep, live, attach })` | `executors[]` with `capabilities` (`interrupt`, `inject`, `resume`, `workspace`, `toolbelt`, `noProcess`), `controls` from the handlers given (`stop`, `forget`, `sweep`, `live`, `attach`), `pool` and `fields`; served through `executor.*`. `config` and `validate` check a binding's executor config (`validate` kind `executor`), `run`, `recover` and `resume` start or adopt an attempt and return its handle, and the rest are its controls |
| `actions({ list, act, requests, panels, secretActions, entryNamed })` | `actions` with `list` and `act` (one needs the other), served through `work.actions` and `work.act`, and `work.requests` with `requests`; `panels`, served through `view.render`, which may stand alone with no buttons; `secret_actions` and `entry_named` when set |
| `annotate(fn)` | `annotate`, served through `work.annotate`: `fn` returns a Work's name/value lines |
| `exporter({ export, shutdown })` | `exporters`, served through `telemetry.export`; `shutdown` runs when the host shuts the extension down |
| `metrics(fn)` | the `telemetry.metrics` permission, served through `telemetry.metrics` |
| `sink(fn)` | the `telemetry.sink` permission, served through `telemetry.sink` |
| `runEnvironment(fn)` | `run_environment`, served through `run.environment`: `fn` returns a run's layer of `env` and `files` |
| `page(id, { title, summary, entry, workKind, start, compose, route })` | `pages[]`: a page of the operator's web view, checked as `extension.Page` is when it is declared |
| `probe(name, { summary, args, run })` | `probes[]` with their `args` (`required`, `connection`), served through `probe.serve` |

A source that owns a vendor's objects is the three handlers together. `reconcile` reads one page of what the vendor holds now (`complete` only once a scan has covered everything, since a complete scan is what lets the host record an object as gone), and `push` maps a delivery's body to observations, each an object's ID and version with the Event it maps to, so a webhook and a later reconcile of the same version are one Event. `webhook` receives each request on the source's path with its headers and body: it verifies the vendor's own signature, then hands the body to `ctx.deliver`, which reaches `push` through the host and returns once the Events are durably accepted, so a 2xx it answers after that tells the sender the delivery is safe. A source without `reconcile` answers every scan with an empty partial page, which never says anything is gone. The route then maps those Events to Work, with a `create_id` and `display` from the vendor's object so that a deal or a ticket is one Work, and a `wait` operation lets an agent wait for that object's next Event ("this ticket is resolved").

A secret scheme is served as the Go SDK serves `Secrets` ([secrets](../config-management/#secrets-and-process-environment)). Throw `SecretRefusal` with a safe code (lower-case letters, digits and underscores, at most 64 characters) for a reference the scheme can't serve, and `SecretRefusal(SecretUnowned)` from `store` or `delete` for a value another secret store owner wrote. An empty value is refused as `empty` and an empty reference as `no_reference`. Anything else thrown crosses as `internal` with a fixed message, never its own, and the SDK logs nothing of a secret request, so neither a value nor a manager's error text leaves the process.

A credential verifier is served as the Go SDK serves `Verifiers` ([authentication](../toolbelt-management/#local-management-api)). `verify` gets the issuer's ID, its config and the credential as the request carried it. It throws `CredentialRefusal` for a credential the issuer didn't sign or that isn't valid now, and must not call the network on every request, so cache the issuer's keys. A refusal crosses as `unauthorized` and anything else thrown as `internal`, each with a fixed message, so neither the credential nor the reason reaches the host's log; the host answers 401 either way. An `expiresAt` that isn't a valid `Date` fails the call. The host decides the rest: the actor, the role the groups map to, and refusing the credential once `expiresAt` passes.

A container provider is served as the Go SDK serves `Containers` ([container providers](../extension-protocol/#manifest), [sandboxes](../sandboxes/)). Each call gets a `ContainerContext`: the type's state directory (`dir`), the host's container label (`hostLabel`) and its former ones (`formerHosts`), and the enabled bindings that use the type (`uses`, from the last configure). `plan` gets the binding's whole container config with its `provider` settings decoded by `settings` (settings that no longer match refuse as `sandbox_unavailable`), the attempt's paths, the merged needs, the launch and the placement, and checks every need against the config, never widening it. `create` records the container unstarted, with the host's labels, and answers the `argv` and `env` the executor's wrapper runs to start it; `inspect` answers `gone` only when the daemon that answered holds no such container, and `list` every container carrying the host's label (or a former one) and, for an owner with an `execution_id`, that execution's. A failing inspection or listing must throw, never answer gone or empty. Refuse with a `ProtocolError` of the confinement codes, whose message reaches the executor: `Code.SandboxDenied`, `Code.SandboxUnavailable`, `Code.NoCapacity` (with `resetAt` when known) and, from `siteRun`, `Code.SiteUnavailable`; anything else crosses as `internal`, which the host treats as the container being unavailable. `forward` names the loopback or private IP the host serves the toolbelt on; the host serves it only over mutual TLS under its own CA, and `dialForward(portFile, host)` is the client a provider's run or relay uses: it verifies the host for `ForwardServerName` against the CA beside the port file, presents the execution's certificate and never falls back to cleartext (`forwardAddress` checks an address as the host does). `ContainerLabel` names the labels.

A resource provider is served as the Go SDK serves `Providers` ([resource providers](../extension-protocol/#manifest), [workspaces](../workspaces/)). Each call gets a `ResourceContext`: the type's state directory (`dir`, the host's `<state>/resources/<type>`, so leases and workspaces outlive a move of the provider in or out of process), the extension's (`stateDir`), and `site(id)`, a site the host resolves for a type declared with sites. `acquire` gets the trusted owner the host bound, the binding's resource config decoded by `config` (a stored config that no longer matches refuses as `invalid`), the executor's `mode` ("" for the config's default) and `params`, the `files` it wants read, the host's values of the binding's resource `pass_env` (`hostEnv`, the only host environment a provider adds to its own), `log(text)` for progress the host keeps, and, for a type declared with sites whose launch is placed off the host, the `site` to make it at, whose `run(command)` runs one command there through `site.run`. A mode the type doesn't list is refused as `unsupported` before `acquire` runs. `acquire` is idempotent per owner and mode, and records a lease before it makes anything; `lookup` answers only a lease the owner holds and never makes one; `reconcile(status)` releases what finished owners held, reading each owner's durable state from the host through `status(owner)` (`provider.owner_status`), and is safe to call again; `sweep(status)` removes spare resources no release covers, never one with unsaved work or one in use; `unsaved()` reports what a move would lose. Throw `ResourceSetupError(resource)` when the resource exists but its setup failed: the host gets it with `setup_failed` and keeps it for inspection. Refuse with a `ProtocolError`: `Code.ResourceNotFound` for a lease the owner doesn't hold, `Code.ResourceExhausted` (saying what to free) when a capacity the provider guards is too low; anything else crosses as `internal`. `sandboxWorkspace(config, mode)` throws to refuse a config a sandboxed executor could only use by writing outside its workspace, and the thrown message is the reason the operator reads, so it must never quote the config.

A sandbox provider is served as the Go SDK serves `Sandboxes` ([sandboxes](../sandboxes/)). `plan` gets the trusted owner, the binding's sandbox config decoded by `config` (a stored config that no longer matches refuses as `sandbox_unavailable`), the attempt's `paths`, the launch's `needs` with the resource's and the host's protected set merged in, and the `launch`, and answers the `argv` (and `env`, `signals`, `summary`, `data` and `dir`) that runs in its place; the host computes the plan's digest from `argv` and `data` and pins it. It checks every need against the policy and never widens it: `Code.SandboxDenied` for a need outside it, `Code.SandboxUnavailable` for what it can't enforce. `adopt` proves, when a restarted host recovers a segment, that the plan's process tree still runs inside it, and refuses anything it can't prove, a plan it never made included. Anything else thrown crosses as `internal`, which the host treats as the sandbox being unavailable, so nothing runs. `SandboxSignals` names what an interrupt can promise.

A tunnel provider is served as the Go SDK serves `Tunnels` ([webhooks](../extension-protocol/#manifest)). `run` gets the listener's local address (`addr`) and the operator's tunnel config decoded by `config`, and keeps the tunnel up until `ctx.signal` aborts, calling `publish(url)` with each public URL as it changes and `""` while it is down. Calls reach the host one at a time, in order; the host takes only a URL `checkPublicURL` accepts. Throw `TunnelConfigError` for a config it can't run with: the host doesn't start the run again until the config changes. Anything else thrown, or returning before the signal aborts, is the tunnel going down, and the host starts it again after a growing wait.

Telemetry exporters, metrics and sinks are served as the Go SDK serves `Exporter`, `Metrics` and `Sink` ([export pipeline](../observability-history/#export-pipeline)). `export` gets each batch of the host's lifecycle records (`TelemetryRecord`: name, time, correlation, the transition's `from` and `to`, attributes and usage), `metrics` each collection of the host's meter (`Metric`, whose sums and histograms are cumulative, so a lost collection loses nothing the next doesn't carry), and `sink` every named telemetry event the host records (`TelemetryEvent`), from every scope and every extension that captures one. The host bounds each call and drops a batch the extension throws on or is slow with, counting it, and never retries it. An exporter's `shutdown` runs when the host shuts the extension down, and what it throws is ignored. `metrics` and `sink` add the permission that sends them to the manifest; `host.capture({ scopeId, name, at, properties })` records an event itself, under the `telemetry.capture` permission, which `Options.permissions` asks for. Its scope is one of the extension's configured scopes, or none for an event about the machine, and never one of its properties.

A run environment is served as the Go SDK serves `RunLayer` (`extension.RunLayer`). `fn` gets the run's trusted `owner`, the `connection` and `binding` it runs on, and `filesDir`, the directory the run reads its files from at the same path on the host, in a process sandbox and in a container (`""` when the run has none, and then files are dropped), and returns the layer: `env`, and `files` by name for the host to write there owner-only before the run starts. The host asks only for a run in a scope that uses the extension. It skips a variable that isn't a variable name, an `OS_*` one and a value with a NUL (`appliedEnv`), and fails the run when the files break `checkRunFiles` (at most `MaxRunFiles`, each a plain name of at most `MaxRunFileBytes` with no NUL) or `fn` throws, so a layer that can't be had stops the run rather than running it without.

A backup destination is served as the Go SDK serves `BackupDestinations` ([backup destinations](../backup-bundles/#backup-destinations)). Each call gets the target: its `type`, the operator's `name` for it and its `config`, decoded by `config` (a stored config that no longer matches refuses as `invalid`). The host puts a file in chunks of at most `MaxChunkBytes`, and `put` reads them as they arrive from its `body`, an `AsyncIterable` of exactly the file's size: each chunk's request is answered only once `put` has taken it, so a slow store holds the host back rather than the process buffering the file. If the host's reader fails or it abandons the upload, `body` throws and `ctx.signal` aborts, and nothing of the file may become visible. `list` names only the bundles holding `BackupManifest`, `files` answers an empty list for a bundle it doesn't hold, and `read` answers up to `length` bytes from `offset` with whether they reach the end. Refuse a bundle or path that `validBackupBundle` or `validBackupPath` refuses. What is thrown crosses as its code when it is a `ProtocolError` or an `OperationError`, and as `internal` otherwise. The bytes are opaque: the host authenticates what it fetches, so a destination is never trusted for a bundle's integrity.

An executor is served as the Go SDK serves `Executors` ([execution scheduling](../execution-scheduling/), [executors across restarts](../extension-protocol/#executors-across-extension-restarts)). It is whatever runs an attempt: a command, a job queue, a person or a model; the SDK assumes none of them. `capabilities` are the labels a binding's `requires` and a route's binding check see, `noProcess` among them, and declaring `interrupt`, `inject` or `resume` without its handler is refused at registration, as the host would refuse the binding. Each handler gets an `ExecutorContext`, whose `stateDir` is the executor's state directory (the host's `executors/<name>`, or the extension's own when the host names none). `run` gets an `AttemptRequest`: the Work, the execution, the trigger and inputs, the binding's `config` decoded by the spec's `config` (a stored config that no longer matches refuses as `invalid`), the rest of the execution `context` (secrets, toolbelt, env, playbooks), `resources` when the binding has a resource provider (`acquire` and `lookup`, over `resource.*`), and `persistRecovery`. It saves the attempt's continuity state with `persistRecovery` before it returns, then launches, and returns a `RunHandle` whose `wait(signal)` resolves with the result; the signal aborts when the host stops observing, which doesn't end the attempt, and the host may wait again. `recover` adopts the attempt from that state without launching anything, saving the same state again, or throws `ProtocolError(Code.NotAdoptable)`; `resume` carries a parked attempt on with the wake's inputs. `inject` throws `Code.NotAccepting` when the Event was definitely not delivered, `live` `Code.NotLive` and `attach` `Code.NothingToAttach`. The result is an `ExecutorResult`: the outcome, a `usage` record (tokens, a cost and its currency, named `units` and an `attribution`, none of them a unit the host counts itself), artifacts, a retry hint or `permanent` on a failure, the injected inputs it has proof it took in (`consumedInputs`) and the workspace it ran in. The SDK refuses an invalid one as `invalid` rather than answering it (`invalidResult`). `sweep` gets a `known` function that asks the host in batches of `MaxKnownBatch`.

An executor that declares the `sandbox` or `container` capability runs a binding's launch confined, through the run's brokers, which the host binds to the binding's provider and policy. A run whose binding names a sandbox gets `sandbox` in its `AttemptRequest`: `plan(needs, launch)` answers the wrapped launch (over `sandbox.plan`) the executor runs in place of its own argv, and `adopt(parent)` proves on recovery that the wrapper with that pid still runs inside it (`sandbox.adopt`). One whose binding names a container gets `container`: `launch(needs, launch)` creates the container and answers its wrapper (`container.launch`), `adopt(alive)` proves a recovered segment's container is the one pinned and, with its wrapper gone, answers how it exited (`container.adopt`), and `reattach(run)` gives such a segment a new wrapper (`container.reattach`). Any refusal (`Code.SandboxDenied`, `Code.SandboxUnavailable`, `Code.NotAdoptable`) means nothing may run. The answers config check and doctor ask for are declared by being given, each reading the binding config decoded by `config` (one that doesn't match answers nothing): `resourceMode` names the resource mode a binding config requests (`validate` kind `executor_mode`, manifest `resource_mode`), `playbook` the playbook its turns start on (`executor_playbook`), and `versionProbe` the command, with its container variables, that shows the program it runs is installed where it runs (`executor_probe`). `folderConfig(config, folder, resource)` adapts a binding from an included folder before it is validated and stored (`executor_folder`), getting the config as written; anything it throws refuses the binding as `invalid`, without its text. `containerAttach` answers the interactive launch an operator's takeover runs in the binding's container (control `container_attach`), and `interactiveLaunch` the command that starts the executor's own CLI on a playbook in the operator's terminal, outside any Work (control `interactive_launch`), with `launchNames` the other names an operator may launch it by.

An attempt's process calls the toolbelt with `toolbelt(context)` (or `new Toolbelt({ endpoint, token, tokenFile })`), which speaks the execution's toolbelt API at the context's endpoint, reading the host's token file at each call since the host rotates it. One `Toolbelt` is one turn: once a call's result carries a wait, whichever operation made it (the core `wait`, a package's wait operation, a gated call), the run is parked and the host has released its authority, so `ended` says how, and every later call throws `TurnEnded` without reaching the host. A declared outcome ends the turn too. The attempt then ends `waiting` with the wait's description, as the [Chat Completions executor](../chat-completions-executor/) does, and a resume carries it on.

An artifact store isn't an extension: the state directory's `storage.json` names a provider executable, and the host speaks the [artifact provider protocol](../artifact-providers/) to it. `serveArtifactStore(backend)` is that executable's entry point, as `artifactstore.Serve` is in Go: the `ArtifactBackend` opens an `ArtifactStore` at a location, which creates writers, opens content as an `AsyncIterable`, deletes, lists in ID order, and imports a body as exactly a ref. A store that keeps an ownership marker implements `claim` and `checkOwner`, refusing another installation's claim with `ArtifactError(ArtifactCode.OwnedElsewhere, message)`, whose message crosses to the operator; without them the store answers `method_not_found`, and doctor warns that nothing stops two installations sharing it. `shared` says whether another host can reach what it holds. Throw `ArtifactError` with the other `ArtifactCode`s (`NotFound`, `Conflict`, `Invalid`, `Corrupt`, `InUse`), which cross with fixed messages; anything else crosses as `internal`. One package can be both, as `aws` is: [`protocol/examples/shelf`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/shelf)'s executable serves its backup destination as an extension and, given `artifact-provider`, its artifact store.

The `Host` client (`ctx.host`) offers `get`, `list`, `commit`, `update`, `accept`, `deliver`, `events`, `works`, `secrets`, `connectionSecrets`, `artifact`, `waitProgress` and `capture`, plus `call(method, params, resultSchema)` for any other method. KV values are bytes (`Uint8Array`), or strings stored as UTF-8. `onMigrate` upgrades the extension's KV namespaces to `kvVersion`, and the `playbooks` option names the package's playbooks directory. Everything the host sends is decoded through the schemas in `src/wire.ts`, which ignore fields a newer host adds, and a malformed message is refused rather than passed on.

`main()` moves stdout to stderr while it serves, so `console.log` can't corrupt the protocol stream, and it exits when stdin closes. The manifest's command must be an executable file inside the package, so bundle the extension to one file with a `#!` line naming Node, and make it executable. A package `extension new --lang ts` starts has a launcher that does this for you ([Starting a package](#starting-a-package)). [`protocol/examples/weather`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/weather) does this with esbuild in `scripts/package.mjs`, as CommonJS, and writes `{ "type": "commonjs" }` as the package's own `package.json`. Node reads an extensionless file as the nearest `package.json` says, so without it a `"type": "module"` one above the package (the project's own, when the package is built inside it) makes Node load the bundle as ESM, and `package-manifest` fails with `require is not defined in ES module scope`. The daemon runs the command with its own PATH, so `env node` is the first Node on that PATH: under the background service, the PATH `service install` recorded from the installer's shell. After changing which Node you use (with a version manager, say), run `service install` again, and check the extension with `open-conduit doctor`. Its unit tests run on the SDK's [test host](#unit-tests-in-typescript-open-conduitsdktesting), and `make certify` certifies its package.

Actions, requests and panels are served as the Go SDK serves `Actions`, `Act`, `Requests` and `Panels` ([actions](../extension-protocol/#manifest)). Each handler gets the target, a scope and, on a Work's page, its Work. `list` offers the actions available on the target now, none where nothing is outstanding, and an action whose `secret` names a secret needs `secretActions`, or the listing is refused, as the host refuses it. `act` gets the target, the action, the person's `input` (a choice, text, or a secret's name, never its value) and the `caller` (`LocalOperator` is the local operator), and authorises the invocation by returning the one Event the host accepts under `core.action` and an optional `message`, or refuses it with an `OperationError`, whose code and message reach the caller; only the Event's type, correlation key and data cross, and the host assigns the rest. The same call must plan the same Event, so a replay is safe. `requests` reports what a person is asked to decide (`RequestInfo`): open, naming the action that answers it, or settled, with who settled it and `settledAt`. `panels` returns documents core renders in every operator view (sections of text, fields, a table, messages, links and buttons), each button an action `list` offers on the same target; `panelProblem` says why a panel over the limits (`PanelLimits`) won't be shown. `list`, `requests` and `panels` are asked on every view refresh and must not write state. `annotate` returns a Work's lines for its view.

A probe is served as the Go SDK serves `Probes` (`extension.SetupProbe`): a read-only check a setup session's agent may run, listed as `<extension>.<name>`. The host checks its arguments against the declaration before `run` sees them. For an argument marked `connection`, it hands the probe that connection for the one run (`ctx.connection`: its config, the names of its secrets, and `secret(name)`, which works only while the run lasts) and the scope the run is for (`ctx.scopeId`); the agent names the connection and never sees its credential. `run` returns the `command` it stands for and safe `output`. Throw `ProbeFailure` for a probe that ran and found a problem: its reason reaches the agent, so it must be fixed text with no secret in it. Anything else thrown answers "the probe failed", never its message, where the Go SDK passes any error's text: the TypeScript SDK keeps a thrown error's text, which may quote a credential or a command's output, inside the process, as it does for its other kinds.

The SDK serves executors, with their sandbox and container brokers, their `resource_mode`, `playbook`, `version_probe` and `folder_config` answers, and `container_attach` and `interactive_launch`; of the provider and host-side kinds, it serves resource providers, sandbox providers, container providers, tunnel providers, backup destinations, secret reference schemes, readable and writable, credential verifiers, telemetry exporters, metrics and sinks, and run environments; it serves actions, requests, panels, annotations, pages and probes; and it serves artifact stores over the artifact provider protocol. It doesn't yet serve configuration candidates (`config.candidate`), setup flows (`setup.run`), recurrences (`recurrence.next`), dependency filters (`dependency.filter`), operation and start gates (`operation.gate`, `work.admit`), wait target resolvers (`target.resolve`), segment ends (`segment.ended`) or event rendering (`event.render`); nor the host's `action.submit`. Each is a gap still to fill, not a difference by design. Each release publishes it to npm as `@open-conduit/sdk`, at the same version as the core. `src/wire.ts` is written by hand. `TestTypeScriptWireMatchesGo` fails when a field there is no longer a JSON field of the Go type it names, or when Go can send null for a field the SDK doesn't accept null for.

### Examples

- [`protocol/examples/notes`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/notes): every extension surface. It has ingress with a webhook receiver, a route with a trigger, operations including a committed emission, a recurrence, tasks, a resource provider, a telemetry exporter, annotations, a setup flow, validation, three releases with schema evolution, and a KV migration. It declares every permission: a task records telemetry events and runs the host's probes, another builds, validates and traces a config candidate, it receives the host's telemetry events as a sink, and its entry type declares settings, describe lines and the fields `open-conduit adapters notes` shows.
- [`protocol/examples/notes` fixture profile](https://github.com/open-conduit/open-conduit/blob/main/protocol/examples/notes/extension.go): the declare-once form. `TestFixtureManifestIsDerived` checks that its derived manifest equals the hand-written one.
- [`protocol/examples/runner`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/runner): an executor with detached jobs, inject, interrupt, stop and forget.
- [`protocol/examples/weather`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/weather): an extension in TypeScript, with one operation answered from its scope's config and a lookup count in host KV.
- [`protocol/examples/memvault`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/memvault): a secret reference scheme in TypeScript that the daemon's secret store can write to, holding values in memory. `make ts-secrets-check` runs the shared secret suites (`conformance.RunSecretWriter` and `RunSecretHost`) against its packaged binary under a real host, with modes that ignore a write or overwrite another owner's value failing them.
- [`protocol/examples/jwks`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/jwks): a credential verifier in TypeScript for EdDSA JSON Web Tokens signed by keys an identity provider publishes as a JWKS (or the issuer config gives inline), with the keys cached and fetched again on rotation. Its unit tests run against a fake identity provider on a loopback port, `make certify` certifies it (`verifiers.policy`), and `make ts-verifier-check` runs the shared verifier cases (`conformance.RunVerifier`) against its packaged binary under a real host, with modes that ignore a token's expiry or trust any signature failing them.
- [`protocol/examples/farm`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/farm): a container provider in TypeScript that places each run on one of a pool of machines, faked as directories under its state directory, runs commands there, and relays a run's toolbelt to the host over the forward's mutual TLS with `dialForward`. Its unit tests run the SDK's container, placement and forward checks, `make certify` certifies it (`containers.policy`), and `make ts-containers-check` runs `conformance.CheckContainerProvider`, `CheckContainerPlacer` and `CheckContainerForwarder` against its packaged binary under a real host, with a mode whose relay falls back to cleartext failing the forward check.
- [`protocol/examples/shelf`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/shelf): a backup destination and an artifact store in TypeScript, both keeping what they hold in a directory, in one executable: it serves the destination as an extension and, given `artifact-provider`, the store over the artifact provider protocol. A file reaches a bundle, and content the store, by a rename once all of it is written, and the store records which installation owns its location in `owner.json`, refusing another, one above it or one below it. Its unit tests run the SDK's backup and artifact checks, `make certify` certifies it, and `make ts-storage-check` runs `conformance.RunBackup` against its packaged destination under a real host and `conformance.RunArtifacts` against its store through the host's provider client, with modes that corrupt a read or lose a commit failing them.
- [`protocol/examples/signoff`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/signoff): a sign-off desk in TypeScript. On a scope whose `signoff` entry names its approvers, the `request` action plans the Event its route opens as a sign-off Work; on that Work, `decide` (approve or reject) is offered to its approvers until one decides, read back from the Work's own Events. It shows a panel with the decide button, reports one request, open or answered, annotates the Work with its decision, declares a page that starts and decides a sign-off in one place, and offers a probe that says how an approver name reads. Its unit tests run the SDK's action, panel and request checks, `make certify` certifies it, and `make ts-actions-check` runs `conformance.RunActions`, `RunPanels` and `RunRequests` against its packaged binary under a real host, with modes that let anyone decide, show a button for an action it doesn't offer, or name one on a request failing them.
- [`protocol/examples/steps`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/steps): an executor in TypeScript whose binding config is a list of steps, each a command to run or a toolbelt operation to call. Each attempt runs them in order as a detached job with a directory of its own, so it outlives the extension and is adopted from its continuity state; a call whose result parks the run ends the turn, and a resume runs the next segment from the step after it with the wake's inputs. It declares interrupt, inject and resume, with stop, forget and sweep. A binding with a resource runs its commands in the workspace it acquires, in the mode its `workspace_mode` names (`resource_mode`); one without runs them in its `dir`, which a binding from an included folder resolves against that folder (`folder_config`). Its `playbook` reaches the commands as `STEPS_PLAYBOOK` (`playbook`), and doctor probes for the first command's program where a binding runs (`version_probe`). Its unit tests run the SDK's executor, inject, state sweep and turn checks, `make certify` certifies it, `executor.resource_mode` among the criteria, and `make ts-executor-check` runs `conformance.RunExecutor`, `RunInjectExecutor` and `RunStateSweeper` against its packaged binary under a real host, with an attempt surviving the extension's restart and a mode whose sweep releases nothing failing the state sweep.
- [`protocol/examples/yard`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/yard): a resource, a sandbox and a tunnel provider in TypeScript. `yard` hands out scratch workspaces under its state directory, one per execution, Work or scope by mode, recording each lease before it makes the directory and running an optional setup command in a new one. `yard-fence` plans a launch to run through the package's own helper with only the environment variables its policy names, denying a need to write outside its directories or reach the network, and adopts only a plan it made whose wrapper still runs, proved by a seal over the plan's argv and policy under a key in its state directory, so it keeps nothing per launch; it shows the contract, not a confinement, which a real sandbox provider gets from the platform, as `srt` does. `yard-gate` relays the webhook listener on a loopback port and publishes that URL, or the one a proxy in front of it answers on. Its unit tests run the SDK's resource, sandbox and tunnel checks, `make certify` certifies it (`resources.workspace`, `sandboxes.policy`, `tunnels.policy`), and `make ts-providers-check` runs its packaged binary under a real host through the host's own adapters, with a mode that passes every workspace for a sandbox, adopts any plan and accepts any tunnel config failing all three criteria.
- [`protocol/examples/tally`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/tally): a telemetry exporter, metrics, a sink and a run environment in TypeScript. Its exporter counts the host's lifecycle records by name and its sink the telemetry events extensions capture, each per scope, and its metrics keep each instrument's latest value, all in its KV; `tally.counts` answers an agent its own scope's counts and `tally.mark` captures a named event there. Its run environment hands each run in a scope with a `tally` entry its identity as `TALLY_*` variables and in a `tally.json` that `TALLY_FILE` names. `make certify` certifies it, and `make ts-telemetry-check` runs its packaged binary under a real host through the host's exporter, metrics, sink and run layer adapters, with a mode that writes its run file under a path and captures its scope among an event's properties refused by the host's own checks.
- [`extensions/slack/pkg`](https://github.com/open-conduit/open-conduit/tree/main/extensions/slack/pkg) and [`extensions/shell/pkg`](https://github.com/open-conduit/open-conduit/tree/main/extensions/shell/pkg): real first-party workloads packaged, each the extension itself served through `inprocsdk`.
- [`extensions/github/pkg`](https://github.com/open-conduit/open-conduit/tree/main/extensions/github/pkg): the GitHub extension, unchanged, served by [`protocol/sdk/inprocsdk`](#serving-an-in-process-extension). It passes certification against the GitHub fake (`githubtest`), so the in-process contract crosses the boundary without loss, and it is how GitHub runs: bundled with the release, with its setup probes and its `work-issue` playbook.
- [`extensions/sentry`](https://github.com/open-conduit/open-conduit/tree/main/extensions/sentry) and [`extensions/pagerduty`](https://github.com/open-conduit/open-conduit/tree/main/extensions/pagerduty): sources built only on `protocol/sdk`, as a third party would build one. Each verifies its service's signed webhooks, reconciles against its API, opens one Work per issue or incident and binds its operations to the calling Work's item. Each fake (`sentrytest`, `pagerdutytest`) serves both the package's tests and its certification fixture.
- [`extensions/webhook`](https://github.com/open-conduit/open-conduit/tree/main/extensions/webhook): a source on `protocol/sdk` alone, bundled with the release, that makes each signed POST Work of its own ([webhook extension](../webhook-extension/)).
- [`extensions/codex/pkg`](https://github.com/open-conduit/open-conduit/tree/main/extensions/codex/pkg): the Codex CLI executor, which exists only as a package, is served by `open-conduit extension-run codex` and is bundled with the release ([Codex executor](../codex-executor/)).
- [`extensions/chatcompletions/pkg`](https://github.com/open-conduit/open-conduit/tree/main/extensions/chatcompletions/pkg): the toolbelt-only Chat Completions executor, which exists only as a package, is served by `open-conduit extension-run chat-completions` and is bundled with the release ([Chat Completions executor](../chat-completions-executor/)).
- [`extensions/mcp/pkg`](https://github.com/open-conduit/open-conduit/tree/main/extensions/mcp/pkg): the MCP bridge, which exists only as a package, is served by `open-conduit extension-run mcp` and is bundled with the release ([MCP bridge](../mcp-bridge/)).

## Serving an in-process extension

[`protocol/sdk/inprocsdk`](https://github.com/open-conduit/open-conduit/tree/main/protocol/sdk/inprocsdk) serves any extension written against `extension/inproc` as a package, without changing it. It is the only way such an extension runs: the host composes only packages and never registers an extension in process, and `make boundaries` keeps `extension/inproc` to the extensions and the SDKs that serve them. Each first-party extension on it has a `pkg` beside it whose `Main` serves it this way ([served by open-conduit itself](#served-by-open-conduit-itself)). `inprocsdk.New(x, base)` derives the manifest from the extension's surfaces (config types, routes, Work kinds, recurrences, executors with their pools and controls, tasks, wait target kinds, and the webhook, render, annotate, actions, run-environment and segment-end flags). `base` supplies what the surfaces can't say: the version, summary and command, the Event families and schemas, each operation's kind (a toolbelt registration exists only once started), Work kinds its routes create without a policy, and its doctor checks' names, by position. A task not already named after the package is prefixed with it (`projection` becomes `github-projection`), as the manifest requires. A task with a `Plan` returns when it next runs; `Host.WakeTask` takes its unprefixed name.

The extension starts at the first `configure`, with an `inproc.Host` whose services are the host's methods: `sdk.Store` for its store, `secret.resolve`, `ingress.deliver`, `scope.authorize`, `wait.target`, `wait.progress`, `event.render_owned`, `action.submit`, `action.list`, `request.list`, `work.settle_hold` and `telemetry.capture`. In-transaction acceptance (`AcceptInTx`, `AcceptDerivedInTx`) returns the Event from the transaction with `sdk.EmitInTx`, so the host accepts it with the transaction's writes. The answer keeps the in-process contract as far as the wire allows. An Event already accepted (read through `state.event`, or emitted earlier in the transaction) is answered as it stands with `added` false and isn't emitted again, so a caller's dedupe holds. A new one is answered with `added` true and `Sequence` 0, because its sequence is assigned only at commit, so records are keyed by its ID. A causal bound is known only at commit: the host records it, the rest of the batch commits, and `Transact` returns an error wrapping `inproc.ErrCausalLimit`. `EventScope` reads `state.event`. `Timers` go through `timer.arm` and `timer.cancel` when the manifest declares recurrences, `CancelWork` through `work.cancel` when it declares Work kinds, and `Config` and `Probes` through `config.*` and `probe.*` when it declares the `config.read` and `probes` permissions; otherwise they are nil, as in process. Each `configure` answers the extension's sources, and as webhook paths those it has a webhook handler for. Its per-scope action providers are offered as one: the actions of every provider on the target's scope, with an invocation going to the first that offers it, the requests of those that are `extension.RequestProvider`s (`work.requests`), and the panels of those that are `extension.PanelProvider`s (`view.render`, when the base manifest declares `panels`). The operation and start gates of its toolbelt registration answer `operation.gate` and `work.admit` when the base manifest declares `operation_gate` and `start_gate` (with their permissions), since a registration exists only once started. An `inproc.Exporting` extension's exporter answers `telemetry.export` (the bridge declares `exporters`), and an `inproc.Sink` receives `telemetry.sink` when the base manifest has the `telemetry.sink` permission. `Bridge.Serve` runs it on stdin and stdout.

## Package layout

A package is one directory, named after the manifest:

```
acme/
  open-conduit-extension.json   manifest (required); "name": "acme"
  acme-extension                the manifest's command[0], relative and executable
  playbooks/                    the manifest's playbooks directory, if declared
  certification.json            the conformance runner's fixture (recommended)
  …                             anything else the command needs
```

`open-conduit extension inspect DIR` checks a directory offline. It checks the [strict manifest rules](../extension-protocol/#manifest), a relative command inside the package that exists and is executable (unless the command is `open-conduit extension-run <name>`, [served by open-conduit itself](#served-by-open-conduit-itself)), and the declared playbooks directory. A package is self-contained: install copies it, resolving symlinks.

### Checking a package

`open-conduit extension check DIR [--json] [--allow NAME,…]` lints a package without starting it or a daemon. It reports every problem it finds rather than the first, and each comes with what to change and a link to [Troubleshooting](#troubleshooting). The exit status is 1 when any finding is an error; warnings don't stop install or start. It checks:

- **the manifest:** the strict rules, each broken rule on its own line, and a command inside the package that exists and is executable;
- **compatibility with this binary:** a protocol version in common, no field from a newer Open Conduit, a command built for this OS and architecture, and no name Open Conduit registers itself;
- **the playbooks:** the declared directory exists and holds playbooks, and every `` `ns.op` `` or `"ns.op"` a playbook names, in a namespace the package or core owns, is an operation the package declares or core registers, an event family the package declares, or a setup probe the host runs. Names in other namespaces, such as config paths and file names, are left alone. A package's own setup probes run inside its process, so the check can't see them; name them with `--allow`;
- **`certification.json`:** it parses, and an inline fixture has an ingress case when an extension type takes ingress, an executor case naming a declared executor when there is one, and route and operation cases only for declared handlers and operations. A fixture printed by a command is left to `certify`.

Run it in the package's CI before `certify`. The setup package's own `make check` runs it, with `--allow setup.fs.list,setup.tools` for its probes.

Packaged Go binaries also answer `package-manifest` and `package-certification` (`sdk.PackageCommand`), so the manifest has one source of truth in code. `make packages` writes the first-party packages and builds the examples into `dist/packages/<name>/` this way.

### Served by open-conduit itself

A first-party package builds no executable of its own. Its manifest's command is exactly `["open-conduit", "extension-run", "<name>"]` (`protocol.HostRunCommand`), and the host runs that with its own executable, so the release stays one download and one build while each extension is still its own supervised process (#428). The package directory holds the manifest, the certification fixture and any playbooks, which `open-conduit extension-run NAME package-playbooks DIR` writes (the trackers share `work-tracker-issue`; identical playbooks from several packages are one playbook, not a conflict). `open-conduit extension-run NAME [ARGS…]` serves the named extension over protocol version 1, or answers its `package-manifest`, `package-certification` and fixture subcommands. An extension that runs itself again (Codex's detached segments, its fake CLI) gets the command to do it from `sdk.Self`, which the multicall sets. `open-conduit extension-run` with no name lists the extensions it serves: aws, bitbucket, claude-code, cloudflared, codex, docker, git, github, human, introspection, jira, linear, ngrok, observe, pagerduty, posthog, schedule, sentry, shell, slack, srt and ssh today. Any other command word stays a file in the package, and a manifest naming `open-conduit` with any other arguments is refused. The command always runs the host's executable: a file the package ships under that name is never run, so nothing escapes the executable, platform and digest checks every other command gets. Discovery takes such a package's manifest from the host (`open-conduit extension-run NAME package-manifest`, read once per process; the daemon is that executable, so it answers in process rather than running itself), not the copy written at install, so upgrading open-conduit updates an installed host-run package without a reinstall; a host that doesn't serve the name refuses the package (`ErrNotServed`). A third-party package keeps its own executable, as before.

### Bundled with the release

The release archive carries packages as well as binaries, under `extensions/<name>/` beside `open-conduit` and `os`. The daemon discovers them there as [bundled packages](../extension-protocol/#loading), and a package of the same name installed in `<config dir>/extensions` replaces the bundled one. Today the archive bundles twenty-four: `setup`, the [setup assistant](../setup-sessions/#where-it-lives-and-how-it-ships), which a fresh install needs for its first-run configuration, and twenty-three that `open-conduit` itself serves: [`aws`](../aws-extension/), short-lived AWS role credentials for a run, `claude-code`, the [Claude Code executor](../claude-code-executor/), `codex`, the [Codex executor](../codex-executor/), `chat-completions`, the [Chat Completions executor](../chat-completions-executor/), `mcp`, the [MCP bridge](../mcp-bridge/), `posthog`, the [PostHog telemetry exporter](../installed-integrations/#posthog), `human`, [human decisions](../../workflows/human-decisions/), `observe`, observed sources, the [trackers](../installed-integrations/) `linear`, `jira` and `bitbucket`, [`schedule`](../schedule-extension/), [`introspection`](../issue-reporting/), [`slack`](../slack-extension/), [`github`](../github-extension/), the [`shell`](../shell-executor/) executor, the [`srt`](../sandboxes/) sandbox provider, the [`git`](../workspaces/) workspace provider, the [`docker` and `ssh`](../sandboxes/) container providers, the [`otlp`](../observability-history/) metrics exporter and the [`ngrok` and `cloudflared`](../operator-setup/#webhooks-tunnels-and-reconcile-only-operation) tunnels. Each first-party extension moved out of process by leaving bootstrap's in-process list, which #508 removed, and gaining a `pkg/` package and a `runnable` entry marked bundled, which `open-conduit extension-run --bundle` and so `scripts/bundle-packages.sh` lay out; offline config validation (`config check`, `ValidateConfig`) includes bundled packages even with no config file, so its types still validate. The integration drills lay the same packages out beside their daemon binary through the same command, and `TestReleaseBundlesThroughTheBinary` checks that `scripts/bundle-packages.sh` bundles through it, so the two lists can't drift.

- **Source.** `setup` lives in its own repository and module, built on `protocol/sdk` like any third party's, and is pinned in this repository's `go.mod` with a `tool` directive. Nothing imports it. The other nineteen live in this repository and run as `open-conduit extension-run NAME`, so each bundled directory is a manifest and certification with no binary.
- **Build.** `scripts/bundle-packages.sh OUT [GOOS_GOARCH…]` builds `setup` from the module cache for each platform and writes its manifest, certification and playbooks beside the binary, and writes each package `open-conduit` serves from a host build's `extension-run NAME package-manifest`. GoReleaser runs it before building and adds each platform's directory to that platform's archive. `make packages` runs it for this host into `dist/packages/setup`, and `make certify` certifies it with the others. `make release-snapshot` checks that `extension list` shows `setup` and every package in the Makefile's `BUNDLED_PACKAGES` (the runnable packages but `sentry` and `pagerduty`) as bundled, and that `codex` ships no executable.
- **Install and upgrade.** install.sh and `open-conduit upgrade` replace `extensions/` beside the binary with the release's as a whole (upgrade stages it, then swaps it in after the binaries, so a failed swap leaves the old one). Packages installed in the config directory are never touched. The Homebrew cask keeps the whole archive in its directory, so the daemon finds `extensions/` beside the linked binary.
- **Updating the pin.** Bump the version in `go.mod` (`go get github.com/open-conduit/extension-setup@VERSION`). The package's own CI certifies it against the latest release and `main` before it is tagged.

## Compatibility ranges

| What | Range | Checked |
| --- | --- | --- |
| Protocol | The manifest's `protocol` lists every version the package speaks. This host speaks `protocol.Versions` (`[1]`). They are compatible when the lists intersect; the highest common version is used. | at install (`incompatible_protocol`) and at every start (`initialize` refusal) |
| Host build | No host-version field. The protocol version changes only for a breaking change, and the host then keeps speaking the previous one for at least one release. An additive surface (a new method or manifest field) arrives in a release without a version bump, so a package that uses one needs that release of Open Conduit or later. An older host does not know the field and refuses the package as needing a newer Open Conduit. A behaviour that would be unsafe on an older host gets a declaration for this reason: `provides.secret_actions` says the package's actions may ask for a secret (`extension.Action.Secret`), so a host that can't take the value privately refuses the package instead of drawing a plain text box, and a host that can refuses the action listing of a package that didn't declare it. | at install and at every start (`needs_newer_host`) |
| Own release | `version` is informational: shown in `list`, doctor and reports. | — |
| KV layout | `kv_version` never goes down. A newer release migrates from the stored layout at configure. | at update (refused) and at start (`kv_downgrade`) |
| Payload schemas | `schemas[].versions` lists what the release reads; the last is what it writes ([schema evolution](../extension-protocol/#event-payload-schema-evolution)). | every call (deterministic read gate) |
| Executor capabilities | Bindings `requires` mechanical labels; a package declares exactly what it implements. | at config validation |

## Install, update, rollback and removal

Installed packages live in `<config dir>/extensions/<name>/`, beside `config.json`. The daemon reads them only at start, so **every change takes effect at the next `open-conduit serve`**. Directories starting with `.` belong to the installer: `.staging` and `.previous/<name>`.

- **`open-conduit extension install DIR`** checks the layout and protocol compatibility. It refuses, atomically, any name that conflicts with a first-party registration or another installed package. It then copies into a staging directory and renames into place, so a failed install changes nothing. A package that claims a name the core registers (a built-in route handler such as `manual`, say) is refused (`registration_conflict`); one named after a bundled package (`slack`, `shell`, `claude-code`, …) replaces it.
- **`open-conduit extension install ARCHIVE [--sha256 HEX] [--signature PATH|URL]`** installs a release archive instead of a directory. `ARCHIVE` is a path or an `http(s)` URL to a `.tar.gz` holding one package directory (`acme/open-conduit-extension.json`, `acme/acme-extension`, …). The archive is checked against `--sha256` when given, unpacked into the installer's staging directory and then installed exactly as a directory is. It is refused (`invalid_archive`) when it comes over plain `http` without `--sha256`, when an entry's path escapes the package directory, when it holds a link or special file, or when it holds more than one top-level entry (macOS `._*` metadata is skipped). Publish one archive per OS and architecture, each with its Sigstore bundle beside it ([provenance](#provenance)).
- Any install or update refuses a package whose command is an executable built for another OS or architecture (`wrong_platform`), naming both platforms. A command that is a script is not checked.
- **`open-conduit extension update DIR`** (or `ARCHIVE [--sha256 HEX]`) does the same for an installed name. A lower `kv_version` is refused. The replaced release is kept as `.previous/<name>`.
- **`open-conduit extension rollback NAME`** swaps the kept release back. If the newer release already migrated the extension's KV layout, the daemon refuses the older one at start with `kv_downgrade`, because there is no automatic downgrade. The remedy is to restore a backup taken before the update ([backup bundles](../backup-bundles/)).
- **`open-conduit extension remove NAME`** is refused while the config at `--config` still uses the package's types (it validates the config without the package). `--force` overrides. Removal deletes the package and its kept release, never its durable state. Its KV namespaces and recorded layout stay in the coordination store, and `<state>/extensions/<name>` and its log stay on disk, so reinstalling the same or a newer release resumes from them. To purge, delete those directories after removal.
- Install, update and rollback print the [permissions](../extension-protocol/#permissions) the installed release declares, each with what it allows, so the operator sees what the package may use beyond its own surfaces.
- **`open-conduit extension list`** shows installed packages, their protocol versions, what they provide, their permissions, the release kept for rollback, who published each ([provenance](#provenance)), and any discovery, conflict or provenance problems. `inspect` shows a directory's permissions and its digest before install.

### Provenance

A package runs with the operator's privileges, and its playbooks are the instructions agents start their turns on. So which packages may run is the operator's to say, and the host enforces it where it installs and discovers packages. Open Conduit runs no registry and doesn't decide whose packages are good: `settings.extension_trust` in the operator's config file ([reference](../../reference/config/#settingsextension_trust)) lists whom the operator trusts. Included fragments can't set it.

```json
"extension_trust": {
  "publishers": [
    {
      "subject_regexp": "https://github\\.com/acme/acme-extension/\\.github/workflows/release\\.yml@refs/tags/v.*",
      "issuer": "https://token.actions.githubusercontent.com",
      "packages": ["acme"]
    }
  ],
  "pinned": {
    "local-tools": ["sha256:<64 hex digits>"]
  }
}
```

- **A publisher** is a Sigstore identity, the same check the release updater makes for Open Conduit itself: the signing certificate's subject (exactly, or `subject_regexp` matching all of it) and the OIDC issuer that vouched for it. `packages`, when set, limits the packages it is trusted for, so a publisher's stolen signing identity can't stand in for another package's.
- **A pin** admits one package's exact contents, whoever published them: the package tree's digest (`extension list` and `inspect` show it), or its release archive's SHA-256 (the digest `--sha256` takes).
- **Install** records what it installed in `.open-conduit-install.json` in the package directory: the tree's digest, the archive's, where it came from and, when a signature verified, the identity that signed it. A record that a package ships itself is never copied. Under a policy, install admits a package when a pin names one of its digests. Only otherwise does it fetch the Sigstore bundle published beside the archive (`ARCHIVE.sigstore.json`, as `cosign sign-blob --bundle` writes it, with a URL's query kept at the end, or the path or URL `--signature` names), so a pinned install never depends on the signature's host, and verifies it over the archive's bytes as a publisher trusted for the package. The certificate must chain to Sigstore's public-good root (brought up to date over TUF, so install needs to reach `tuf-repo-cdn.sigstore.dev`) and its entry must be in the Rekor log. A directory carries no signature, so under a policy only its tree's pin admits it. Anything else installs nothing and fails with `untrusted_package`. Without a policy, install behaves as before and still writes the record.
- **Start** compares every installed package's tree with its record and the current policy. A package with no record (installed before the policy, or copied in by hand), one whose tree changed since install (its command, a playbook, any file), or one whose recorded signer the policy no longer trusts is refused with `untrusted_package`. The refused package still replaces a bundled one of the same name, as a refused package always does. Start verifies no signature, so it needs no network. Without a policy, a changed tree is logged and shown by `extension list` and doctor, and the package still runs.
- **Which policy:** `extension install`, `update`, `list`, `config check` and offline doctor read the config file's. The daemon reads the committed generation's at start (the file's on a first start), as it reads package grants. Apply a change with `config apply` and restart serve. A policy that can't be read, because the file can't be read or the policy is malformed, refuses every installed package rather than admit them unchecked. A problem elsewhere in the document doesn't drop the policy.
- **Bundled packages** are the release's. The updater verifies the release's signature before it installs them, so they aren't subject to the policy. An installed host-run package (`open-conduit extension-run NAME`) runs the host's executable, but its playbooks are files in the package, so it is checked like any other.
- **Doctor** has an `extension_trust` check that lists each installed package's publisher and result: `untrusted_package` (fail) for one the daemon refuses, `changed_package` (warn) for one changed without a policy, and `no_policy` (info) when none is set.
- **What it doesn't prove.** A process running as the daemon's user can rewrite a package and its record alike. The check proves what was installed and that it was the publisher's, not that nothing running as the operator changed it afterwards; only a kernel boundary closes that, as for the operator token.

`open-conduit extension new` writes a release workflow (`.github/workflows/release.yml`) that builds the release with `make archive` (an archive per platform for Go, one portable archive for TypeScript), signs each with `cosign sign-blob` as that workflow, and uploads it with its bundle beside it. Its README gives the `publishers` entry an operator adds.

### Upgrade procedure

1. `open-conduit extension certify NEW_DIR` (below).
2. `open-conduit backup create DEST` with the daemon stopped, if the new release raises `kv_version`.
3. `open-conduit extension update NEW_DIR`.
4. Restart the daemon. At start the old process is gone; the new one migrates its KV at `configure`, and payloads it cannot read are skipped deterministically. There are no rolling upgrades.
5. Check `open-conduit doctor` (the `extensions` check). On trouble, run `open-conduit extension rollback NAME` and restart. If the new release migrated KV, the rollback is refused at start and you restore the backup instead.

### Removal procedure

1. Remove the config entries, bindings and routes that use the package; `config check` confirms.
2. Apply the config to the running daemon. Work bound to the package's executor should be finished or cancelled first; detached executor jobs keep running until they end.
3. `open-conduit extension remove NAME`, then restart the daemon.

## Daemon wiring

At start, `serve`:

1. discovers the packages and refuses a conflicting set atomically;
2. starts each behind its scoped service, before the configuration opens, so the packages' validators check it. The first `configure` carries an empty generation; the real one follows once the configuration and ingress exist;
3. registers, for bundled and installed packages alike:
   - config types with `validate`-backed validators;
   - route handlers, Work kinds and recurrences;
   - executors (their binding config validated by the package);
   - resource providers, reconciled with the daemon's owner status;
   - toolbelt operations;
   - the ingress sources each `configure` returns;
   - webhook paths on the webhook listener;
   - declared tasks at their intervals, or when each next asks to run ([when a task next runs](../extension-protocol/#when-a-task-next-runs));
   - doctor checks, each under its own name beside the first-party ones (deep checks under `--check-secrets`), with the `extensions` check reporting the package's own health;
   - Work annotations, prompt rendering for the package's own families, and telemetry export.

It then sends `configure` again on every config apply and every tunnel URL change. Ingress registrations are immutable for one daemon instance, as for first-party ingress, so a renamed source needs a restart. Nothing in core branches on a package: every decision reads the manifest.

Secrets reach a package only through `secret.resolve`. It returns the secret names selected by the package's own entries in a configured scope, or, with `connection` set, the secret names of a connection one of those entries names (B05), or, with `binding` set, the secret names a binding of one of its executors selects. `config check` offline knows the installed packages' types, and each package checks its own opaque config there too: it is started for `validate` alone, without a coordination store, on a throwaway state directory, and stopped afterwards ([doctor checks](../extension-protocol/#doctor-checks)). `open-conduit init TYPE` offers installed packages' setups by starting the package for the duration of the flow, without a coordination store.

### Process environment

A package's process starts with the sanitized baseline only (`PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `LANG`, `LC_*`, `TZ`, `TMPDIR`, `TERM`), so no credential or Open Conduit setting reaches it through its environment. A package that needs a variable of the daemon's own outside any binding (the ssh agent a container provider reaches every remote with, `DOCKER_HOST` for the docker CLI, `NGROK_AUTHTOKEN` for the ngrok tunnel) is granted it by the operator, by package name, in the configuration:

```json
"settings": { "extensions": { "ssh": { "pass_env": ["SSH_AUTH_SOCK"] } } }
```

The host checks the names with the rules of a binding's `pass_env` (`pass_env_reserved` for `OS_*` and `OPEN_CONDUIT_*`, `pass_env_secret` for a variable an `env:` secret reference names), and an included folder's fragment has no `settings`, so a checkout can't grant one. A name no installed or bundled package has is a `config check` warning, not an error, so a config survives removing a package. When it starts the package, the host adds the named variables it has set to that package's process environment, on top of the baseline. The grant reaches that package alone, and never through a run: a binding's `pass_env` reaches its runs (`ExecutionContext.HostEnv`) and its resource's `pass_env` the provider's acquisitions (`ResourceAcquisition.HostEnv`), each apart.

Every start takes the grant then current: a daemon start (from the committed generation, or the config file on the first start, before the configuration opens), a restart after a crash, an offline start for `config check` or doctor (from the config being checked) and a setup run (from the config file). A running package keeps the environment it started with, so a change applied with `config apply` reaches it at its next start, a serve restart or its restart after a crash. The `extension started` log line and the doctor `extensions` check name the variables each package was granted (names only, never values), those granted but not set in the daemon's environment, and a grant changed since it started (`extension_grant_pending`).

An installed package's `work_kind.trigger`, `recurrence.next` and `dependency.filter` run through the [bounded in-transaction calls](../extension-protocol/#transactions-and-in-transaction-calls), with the same fallbacks.

A package's playbooks join the Claude Code plugin the daemon writes at start, beside the first-party ones. Each `<name>.md` file in the manifest's `playbooks` directory is the playbook (a skill) of that name; other files are ignored. `{{bin}}` in the text becomes how the agent runs Open Conduit (`open-conduit` in a turn). A package playbook never replaces a first-party one of the same name: it is logged and left out. `init --with claude` starts on the first-run setup's playbook, the one named after its setup type, from the package.

## Diagnostics

Every refusal and failure gets a stable code, a summary, a remedy and a link to [Troubleshooting](#troubleshooting) (`extproc.Diagnose`). They appear in the daemon log, the `extensions` doctor check and the CLI. They never include config values or secrets.

Unsupported capabilities are refused at config validation: a binding requiring `inject` against an executor that does not declare it is `unsupported_capability` at the binding's `requires` path. An undeclared surface is never called, and callbacks from one are refused with `undeclared`.

## Troubleshooting

What each code means and what to change. `extension check` gives the codes marked *check* before install; the others come from install, start, `config check` or doctor.

| Code | What is wrong | What to change |
| --- | --- | --- |
| `invalid_package` (check) | A manifest rule is broken, the command is missing or not executable, or the playbooks directory is missing | Run `extension check DIR`: it names each rule and the change for it |
| `incompatible_protocol` (check) | The package and this host share no protocol version | List a version this host speaks in `protocol` and build against an SDK release for it, or upgrade Open Conduit |
| `needs_newer_host` (check) | The manifest has a field this Open Conduit doesn't know | Correct it if it's a typo; otherwise upgrade Open Conduit to the release that added it, or install a release of the package built for this one |
| `wrong_platform` (check) | The command is built for another OS or architecture | Build it for this platform, or install the release archive built for it |
| `registration_conflict` (check) | The package claims a name Open Conduit or another package registers | Rename what the package declares; names the core registers (`manual`, `core`, the builtin operations, …) can't be taken. A bundled package's name isn't a conflict: the installed package replaces it |
| `unknown_operation` (check) | A playbook names an operation nobody declares | Declare it under `provides.operations`, correct the name, or `--allow` it if it is one of the package's own setup probes |
| `no_playbooks` (check, warning) | The playbooks directory has no `<name>.md` | Add one, or drop `playbooks` from the manifest |
| `no_certification` (check, warning) | No `certification.json` | Add one so `certify` can check each surface ([fixtures](#fixtures)) |
| `invalid_certification` (check) | `certification.json` doesn't parse or has neither a fixture nor a command | Fix it against `protocol.CertificationFile` |
| `fixture_missing_case` (check) | The fixture lacks a case `certify` requires, or a case names something undeclared | Add an ingress or executor case, or name a declared handler or operation |
| `invalid_archive` | The release archive was refused | Check the URL or path and its `--sha256`; an archive is a `.tar.gz` holding one package directory of regular files |
| `untrusted_package` | `settings.extension_trust` doesn't admit the package: no trusted publisher signed it, no pin names it, it changed on disk since install, or it has no install record | Install a release a trusted publisher signed (`extension update ARCHIVE`, with `--signature` if its bundle isn't beside it), or pin its digest; `extension list` shows who published each package |
| `install_state` | Installing over an installed package, or changing one that isn't installed | `extension list` shows what is installed; use `update` to replace |
| `manifest_mismatch` | The process announced a different manifest | Binary and manifest are from different releases; reinstall |
| `kv_downgrade` | Older KV layout than recorded | Roll forward, or restore a backup |
| `start_failed` | The command could not start | Check that it exists and is executable for this platform |
| `handshake_failed` | Exited or silent during `initialize`/`configure` | Read `<state>/logs/extensions/<name>.log`; only protocol on stdout, logs on stderr |
| `configure_refused` | Refused the config, or registered names outside its namespace | `config check` and the log |
| `binding_refused` | A route handler refuses the binding its route binds | Change the binding's executor, operations, grants or config to what the message asks, or route to another handler |
| `extension_restarted` (warn) | The process crashed and was restarted | The log |
| `extension_check_failed` (warn) | A declared doctor check failed | The check's detail |

## Testing a package

There are two harnesses. Use `sdktest` for a handler's logic: it runs in milliseconds and needs nothing built. Use `extensiontest` to see the package working in the daemon: configured from a real config, routed, run by an agent and shown to the operator.

### Unit tests: `sdktest`

[`protocol/sdk/sdktest`](https://github.com/open-conduit/open-conduit/blob/main/protocol/sdk/sdktest/sdktest.go) serves your `sdk.Extension` on an in-memory host behind a real `jsonrpc` pipe, so every call crosses the wire as it would in the daemon. `sdktest.New(t, ext, opts...)` initializes it with a temporary state directory.

- **Seeding (options):** `WithScopes`, `WithWorks`, `WithExecutions`, `WithWaits`, `WithEvents(scope, events...)` (accepted as causal roots), `WithKV`, `WithKVVersion` (the stored layout, so `Configure` runs `Migrate`), `WithSecrets`, `WithConnectionSecrets` and `WithBindingSecrets`, `WithAuthority` (what `Operation` calls carry) and `WithClock`. Pass `conformance.NewClock()` and advance it; the default clock is fixed at `sdktest.Start`.
- **Calling in:** `sdktest.Call[Out](ctx, h, name, in)` calls a declared operation with `in` encoded as its input and decodes the output into `Out`, so a test never builds a payload by hand. `Operation(ctx, name, input)` calls a declared operation by its kind and returns an `OperationResult`: a handler's output, a wait's plan, or an emission's accepted Event with its commit's output (the records are written to KV). `Configure`, `Route`, `RunTask`, `Check` and `CheckRun` cover the other common surfaces, `Tunnel` holds a `tunnel.run` open and collects the URLs the package reports, and `Call` reaches any other method (`webhook.handle`, `event.render` …).
- **Inspecting:** `KV(namespace)`, `Events()` (seeded, derived, delivered and emitted), `Commits()` (each applied `kv.commit` batch), `Artifacts()`, `Captured()` and `KVVersion()`.

The host answers the scoped methods the way the daemon does. KV values carry the same version tokens, a stale check is `storage.ErrConflict`, and another extension's namespace is unauthorized. `event.accept` needs a parent Event in the same configured scope, deduplicates by source and delivery ID, and writes its records only when the Event is new. A `kv.commit` batch's Emissions are accepted with its writes, or, on a failed check or a refused Emission, nothing is. `ingress.deliver` runs the delivery through the source's adapter (`ingress.push`) from the last `Configure`. State reads and secrets see only configured scopes. A method the manifest does not enable is refused as undeclared. It does not enforce causal depth and rate limits, and it does not serve timers, Work control, probes or `config.*` (they answer unsupported). [`protocol/examples/notes`](https://github.com/open-conduit/open-conduit/blob/main/protocol/examples/notes/notes_test.go) is tested this way.

```go
h := sdktest.New(t, acme.Build(), sdktest.WithKV("acme.index", "a", []byte(`{"text":"hi"}`)))
got, err := sdktest.Call[acme.Note](ctx, h, "acme.lookup", acme.LookupRequest{ID: "a"})
```

### Unit tests in TypeScript: `@open-conduit/sdk/testing`

`testHost(ext, options)` from `@open-conduit/sdk/testing` is `sdktest` for the TypeScript SDK. It serves the extension over a pair of in-memory streams, so every call crosses the wire as it would in the daemon, and it answers the host methods from memory. It never reads a real clock, the network or the operator's config. Close it when the test ends (`t.after(() => host.close())`).

- **Seeding (options):** `scopes`, `works`, `events` (accepted as causal roots), `pending`, `kv`, `kvVersion`, `secrets` (by scope), `connectionSecrets`, `authority` (what operation calls carry) and `clock`. A `TestClock` starts at `testStart` and moves only when the test calls `advance` or `set`.
- **Calling in:** `configure(entries)` registers the sources and webhook paths in its result. `operation(name, input, authority?)` calls a declared operation by its kind: it returns a handler's output, a wait's plan with its output, or an emission's accepted Event with its commit's output, and the commit's records are written to KV. `route`, `samples` (as of the clock's now), `reconcile` and `reconcileAll` (every page of a source), `push`, `webhook(path, { headers, body })`, `trigger`, `task`, `check` and `validate` cover the other surfaces. `serveSecret`, `storeSecret` and `deleteSecret` call a secret scheme as the host does, and `secretProvider(scheme)` is the scheme as the host reaches it, each refusal thrown as `SecretRefusal`. `verify(type, token, { issuer, config })` calls a credential verifier as the host does, and `credentialVerifier(type, { issuer, config })` is the verifier under one trusted issuer, each refusal or failure thrown as `CredentialRefusal`. `containerProvider(type)` is a container provider type as the host's adapter reaches it, each call one `container_provider.*` request and a refusal thrown as its `ProtocolError`; `containerDirs`, `containerHost` and `containerFormerHosts` seed `initialize`, and `configure(entries, { containers })` the bindings that use it. `checkContainerProvider`, `checkContainerPlacer` and `checkContainerForwarder` hold one to the contract the Go conformance checks do, the last serving the forward under a CA of its own (`ForwardAuthority`) and failing a client that calls it in cleartext or doesn't verify the host. `backupDestination(type, { name, config })` is a backup destination under one target as the host's adapter reaches it, putting a file in chunks under a fresh upload and aborting it when the body fails or ends short, and `checkBackupDestination(targets)` holds one to the shared cases `conformance.RunBackup` does, given a function that names a fresh target each call. `testArtifactProvider(backend)` serves an artifact store as the host's `artifactstore.Command` reaches one, each `open(location)` over a connection of its own and every ref and read checked for size and digest as the host checks them, and `checkArtifactStore({ provider, location, nested })` holds it to the cases of `conformance.RunArtifacts` that don't need its stored bytes damaged, ownership included. `backupCases` and `artifactCases` are the cases one by one. `executor(name)` is an executor as the host's adapter reaches it: `run`, `recover` and `resume` each take the request (`testRunRequest` fills in what a test leaves out) and a `persist` callback that answers the attempt's `execution.persist_recovery`, refusing it when it throws, and the handle's `wait` is one `executor.wait`; `sweep(known)` answers the sweep's `executor.known` calls, and a control the manifest doesn't declare is refused without a call. `executorDirs` names the executors' state directories (`<stateDir>/executors/<name>` by default), and `resources` answers a run's `resource.acquire` and `resource.lookup`. `sandbox` and `container` answer a run's `sandbox.*` and `container.*` calls as the binding's bound provider would, refusing them as `unsupported` for a run whose request doesn't set `context.sandbox` or `context.container`, as the host does. The executor's `resourceMode`, `playbook`, `versionProbe` and `folderConfig` ask its `validate` answers as the host reads them, without a call when the manifest doesn't declare them, and `containerAttach` and `interactiveLaunch` are one call each. `checkExecutor`, `checkInjectExecutor` and `checkStateSweeper` hold an executor to what `conformance.CheckExecutor`, `CheckInjectExecutor` and `CheckStateSweeper` do. `TestToolbelt.start(parks)` serves a toolbelt on a Unix socket of its own, answering a call to an operation in `parks` with a wait as the host answers one that parks the run and recording every call, and `checkTurnEnds({ executor, request, belt, park })` fails an attempt that makes another call after that one or doesn't end waiting or handing off. `actionProvider()` is the extension's actions, requests and panels as the host's adapter reaches them, each call one `work.actions`, `work.act`, `work.requests` or `view.render`, a refusal thrown as the `OperationError` it crossed as and a listing that asks for an undeclared secret refused; `checkActions`, `checkPanels` and `checkRequests` hold it to what `conformance.CheckActions`, `CheckPanels` and `CheckRequests` do, on targets `testScope` and `testWork` build. `annotate(work)` asks for a Work's annotations, and `probe(name, args, { scopeId, connection, values })` runs a probe as the host's `probe.run` does, refusing an argument it doesn't declare or a missing required one, and, through a connection, granting the probe that connection's `values` until the run ends. `resourceProvider(type)` is a resource provider type as the host's adapter reaches it, each call one `provider.*` or `validate` request: `reconcile(status)` and `sweep(status)` answer the provider's `provider.owner_status` from `status` while they run, and an `acquire` given a `site` runs its `site.run` at that site of `sites`, which also answers `site.run` naming a site directly; `resourceDirs` names the types' state directories (`<stateDir>/resources/<type>` by default). `sandboxProvider(type)` plans with the digest the host pins (`sandboxDigest`) and adopts, and `tunnelProvider(type)` starts a `tunnel.run` it holds open until `stop`, taking the URLs it publishes as the host does and refusing one `checkPublicURL` refuses. `checkResourceProvider`, `checkSandboxProvider` and `checkTunnelProvider` hold one to the contract the host relies on: a lease acquired again is the same one, looked up by its owner only and kept while its owner runs; a need outside the policy denied and a plan the provider never made not adopted; a published URL the host takes and, for a tunnel reachable from the test, one that reaches the address it was given. `exportTelemetry(records)` and `exportMetrics(metrics)` send the exporter and metrics what the host's pipeline does, only to an extension that declares them; `sink(event)` hands an event to an extension with the `telemetry.sink` permission, and to no other; and `runEnvironment({ owner, connection, binding, filesDir })` asks for a run's layer as the host does, dropping files for a run with no `filesDir`, refusing files `checkRunFiles` refuses as `invalid` and answering the variables the host applies. `call` reaches any other method. `webhook` answers 404 for a path no source registered, as the listener does, without reaching the extension.
- **Inspecting:** `kv` and `kvText`, `events()` (seeded, derived, delivered and emitted), `sources()`, `artifacts()`, `progress(workId)` and `captured()`, the events `host.capture` recorded, each refused as the host refuses it: without the `telemetry.capture` permission (`undeclared`), for a scope not configured (`unauthorized`), or with a name over 128 bytes or on more than one line, the scope among the properties, or properties over 64 KiB (`invalid`).

It answers the scoped methods as `sdktest` does. KV values carry content versions, a stale check conflicts, and another extension's namespace is unauthorized. `event.accept` needs a parent Event in the same configured scope, deduplicates by source and delivery ID, and writes its records only when the Event is new. `ingress.deliver` runs the delivery through the source's `push` and accepts what it observed, deduplicated the same way, so a sender's retry adds nothing. A payload an Event carries (delivered, accepted or emitted) must name the current version of a schema the manifest declares, or it is refused with `unreadable_schema`, and a delivery with one refused accepts nothing. `state.works` applies the host's query: the same filters (`sources` by the Work's subject key's source, `executor` by its latest attempt's), instants compared as times, a page of at most 1000, and a malformed query refused as invalid. State reads and secrets see only configured scopes. It doesn't enforce causal limits, and it doesn't serve timers, Work control or `config.*` (they answer unsupported). [`protocol/examples/weather`](https://github.com/open-conduit/open-conduit/blob/main/protocol/examples/weather/src/weather.test.ts) is tested this way.

```ts
const host = await testHost(build(), { secrets: { s1: { token: "t0k" } } });
await host.configure([{ scope_id: "s1", type: "desk", config: { secret: "hush" } }]);
const { status } = await host.webhook("/desk/s1", { headers: { "X-Sig": sig }, body });
assert.equal(host.events()[0]?.event.type, "desk.ticket.opened");
```

### Daemon tests: `extensiontest`

To see the package working in the real daemon, its repository's tests use [`extensiontest`](https://github.com/open-conduit/open-conduit/blob/main/extensiontest/daemon.go), which needs only this module as a dependency. Pin the two commands it builds with `tool` directives, so `go mod tidy` keeps what they need and the build works from the module cache:

```
tool (
	github.com/open-conduit/open-conduit/cmd/open-conduit
	github.com/open-conduit/open-conduit/cmd/os
)
```

A test asks the question a package's author has: when an agent calls my operation, does it work? It names the package, scripts the agent, starts a Work and checks what came back:

```go
func TestForecast(t *testing.T) {
	service := httptest.NewServer(fakeWeatherService)
	defer service.Close()
	d := extensiontest.Daemon(t, extensiontest.Package("."),
		extensiontest.Secret("api_key", "test-key"),
		extensiontest.Entry("weather", map[string]any{"service": service.URL}))
	agent := d.Agent().
		Call("weather.forecast", map[string]any{"city": "Leeds"}).
		Call("weather.report", map[string]any{"summary": "rain"}).
		Ends("completed")

	work := d.Start("weather.check", nil)
	if r := agent.Result(1, "weather.forecast"); r.IsError || !strings.Contains(r.Text, "rain in Leeds") {
		t.Fatalf("forecast: %+v", r)
	}
	d.WaitWork(work.ID, "completed")
	reported := d.Events("weather.reported")
	// ...
}
```

- **`extensiontest.Package(src)`** is the package under test: a built package directory (one with an `open-conduit-extension.json`), or its Go main package, which the harness builds as `make packages` would, asking the binary for its manifest and certification and copying the manifest's `playbooks` from `src` or the module's root. A directory with exactly one main package under `cmd/` builds that one, so `Package(".")` works from a package repository's root.
- **The generated scope.** With a package and no `Options.Config`, the daemon runs one scope, `test` (`extensiontest.ScopeID`), made from the manifests:
  - an entry for each extension type, named after the type, with config `{}` unless **`extensiontest.Entry(type, config)`** gives one;
  - a binding running the scripted agent, granted every operation the manifests declare plus `read_context`, `wait` and `declare_outcome`, and whatever **`extensiontest.Grant(operations...)`** adds: the [entry operations](../extension-protocol/#entry-operations) a generated entry's config declares, say, or a toolset of them as `@<name>`. It is a `shell` binding on the CLI toolbelt by default, so testing an operation needs no LLM executor; **`extensiontest.UseFakeClaude()`** makes it a `claude-code` binding (the MCP toolbelt, inject and resume) running `FakeClaude` instead;
  - a route for each route handler they declare, and a `manual` route last.

  Before the daemon starts, the generated config goes through `config check` with the packages installed. When it is refused, the test fails with each refusal, what to change (an `Entry`, or the whole config) and the generated config. A package directory that can't be built or whose manifest is refused fails the same way.
- **`extensiontest.Secret(name, value)`** adds a secret to the scope's `secret_refs` and selects it in every generated entry, so the package's `secret.resolve` returns `value` as it would the operator's. Use it to point the package at an `httptest` fake of its service.
- **`d.Agent()`** is the scope's scripted agent. `Call(operation, input)` adds a toolbelt call to the turn being scripted, `Ends(state)` ends it, and `Turn()` starts the next. By default each turn is a launch of the shell binding: it makes its calls with the `os` CLI (`os call` for a package's operations; `os context`, `os wait`, `os emit`, `os work create` and `os outcome` for the core ones) and ends with `state` as the attempt's outcome: `completed`, `failed` or `handoff`, declared with `os outcome`, or `waiting` after a `wait` call, so the Work parks and the next turn plays in the attempt its wake starts. For one release, `finished` (what the scaffold's test used to end on) is taken as `completed`, with a deprecation note in the turn's output. The other Claude Code states (`building`, `review`, `help`, `done`) keep a Work open, which a shell turn can't do without a wait, so they fail the turn and point to `UseFakeClaude`. With `UseFakeClaude`, `state` is the structured status the fake Claude Code turn ends with. The agent plays one turn each time the daemon launches it, for any Work, so script it before starting the Work. `Played(n)` waits for turn `n` and returns its input (the shell turn's `OS_INPUT_FILE`, or the message the fake Claude turn was started or resumed with) and each call's result; `Result(n, operation)` is one call's result, its `Text` and whether it was a refusal (`IsError`).
- **Webhooks.** **`extensiontest.Webhooks(fields)`** starts the daemon's webhook listener with the generated config's `settings.webhooks`: the fields given (`public_url`, `probe`, `forwarder`, as in the [configuration reference](../../reference/config/)) and, unless they name one, an `addr` on a free local port. `d.WebhookURL()` is where it listens, so a test posts the package's webhook requests to it as its service would, or as a [forwarder](../operator-setup/#behind-a-forwarder) would, signing with `extension.ForwardSignature`. The package's handler reads the receipt the host attested for each request with `extension.WebhookReceivedAt` (and the forwarder's delivery ID with `extension.WebhookForwardID`), and judges a sender's signed timestamp against it rather than its own clock.
- **Work and Events.** `d.Start(kind, input)` creates Work of a kind in the scope, run by the agent, with `input` as its context. `d.Submit(event)` submits an operator Event, as `open-conduit events emit` does. `d.WaitWork(id, state)` and `d.Events(type)` wait, up to `extensiontest.Deadline`, for the Work to reach a state and for at least one Event of a type. None of them sleeps for a fixed time.
- **The daemon.** `extensiontest.Daemon(t, options...)` builds `open-conduit` and `os` once per test binary, at the version `go.mod` pins (with `-race` when the test runs under it). It keeps them, and each package it builds, in a cache under the user cache directory (`open-conduit/extensiontest`, or the directory `OPEN_CONDUIT_EXTENSIONTEST_CACHE` names), keyed by what went into the build, so a later run with the same source reuses them and a run leaves nothing in the temp directory. The next run removes an entry no run has used for a day, and any binaries beyond the four most recently used (unless used within the hour). It starts `serve` with its state in a temporary directory and a short poll interval, and returns once the management API answers. `Client()` is the operator's `*client.Client`: assert what an operator sees with `Pages`, `Actions` and `Panels`, and what was recorded with `Events` and `Work`. `Until(what, timeout, fn)` polls a condition; `Restart()` kills the daemon and starts it again on the same state. `Close`, which the test's cleanup runs, kills it and fails the test on a race report in its log or on a process it started that is still running; the log is printed when the test failed.

`TestExtensiontestPackage` tests a small package in `integration/testdata/weather` this way, and `TestExtensiontestPackageFakeClaude` the same package with `UseFakeClaude`. `TestExtensiontestForwardedWebhook` tests `integration/testdata/relay`, a package whose webhook answers with its request's receipt, behind a forwarder: it reads the time and ID the forwarder attested, never sees the forwarder's headers, and isn't reached by a request without the forwarder's MAC.

### A config of your own

When a test needs more than the generated scope (connections, several scopes, a binding with grants, the execution token itself), pass the whole config as `extensiontest.Options{Config: ..., Packages: []string{dir}}`. `Options.Packages` are installed under `extensions/<name>` beside it. With your own config there is no generated agent: write one with **`extensiontest.ScriptedShell(dir, turns...)`** and name its `Path` as a `shell` binding's `config.argv` (with `requires.toolbelt` `cli`), where each launch plays the next `Turn` with the `os` CLI as above; or with **`extensiontest.FakeClaude(dir, turns...)`** and name its `Path` as a `claude-code` binding's `binary`. Each launch of the fake plays the next `Turn`: its toolbelt `Calls` (`Operation`, `Input`, `RequestID`) through the real `os mcp` server, then a wait for its `Barrier` file if it has one, then the end of the turn with its `State`. `Turn(n)` returns what turn `n` saw once its calls are made, including its toolbelt endpoint and token while the turn holds at its barrier. Each Work needs a participant of its own. Either one is the test binary itself, run again with an environment variable set, so it costs no extra build. The setup assistant's daemon tests (`TestDaemonSetupSession` and `TestDaemonSetupChangeSet`, in [extension-setup](https://github.com/open-conduit/extension-setup)) are written this way, because they test the binding and the agent's token as well as the package.

### Running a package while you build it: `open-conduit dev`

Tests show a package works. To watch it work, with a Work you start, the agent calling the operation and the page the package declares, run it against a throwaway daemon:

```sh
open-conduit dev ./weather --secret api_key=env:WEATHER_KEY --entry 'weather={"service":"http://127.0.0.1:8080"}'
```

`open-conduit dev [DIR]` (default `.`):

- builds the package in `DIR` as [`extensiontest.Package`](#daemon-tests-extensiontest) does and installs it;
- writes a config of the [generated scope](#daemon-tests-extensiontest) (one entry per extension type, a `claude-code` binding running the author's own Claude Code, granted the package's operations plus `read_context`, `wait` and `declare_outcome`, its routes and a `manual` route), and refuses to start, with each refusal and the generated config, when `config check` would;
- starts `serve` on that config with its state in a new directory under `/tmp`, never the operator's config or state, with the web view on a free local port (`--web-addr` picks one);
- prints the web view's sign-in URL, a link to each page the package declares, the `work create` command that starts a Work in the scope, and where the state, config and daemon log are;
- checks `DIR` for changes every half second, leaving out hidden directories, `dist`, `bin` and `node_modules`. On a change it rebuilds the package and restarts the daemon on the same state, so earlier Work and Events stay. A build or config that fails is reported and the running daemon is left as it was;
- on Ctrl-C (or SIGTERM), stops the daemon, kills anything it started that is still running a few seconds later (an agent's wrapper outlives its daemon by design), and removes the directory.

Flags:

- **`--secret NAME=VALUE`** adds a secret to the scope and selects it in every generated entry, as `extensiontest.Secret` does. `NAME=env:VAR` resolves it from `VAR` in `dev`'s environment instead, so the value stays off the command line. Repeat it for each secret.
- **`--entry TYPE=JSON`** is the config of the generated entry for `TYPE`, as `extensiontest.Entry` gives it; `{}` when not given.
- **`--agent PATH`** is the Claude Code CLI the binding runs; by default, `claude` on `PATH`. The agent runs with your own Claude Code sign-in (`CLAUDE_CONFIG_DIR` when set). It has no built-in tools, only the toolbelt.

`dev` and `extensiontest` share the build and the scope's generation ([`extensiontest/devscope`](https://github.com/open-conduit/open-conduit/blob/main/extensiontest/devscope/devscope.go)), so a package runs under `dev` exactly as its tests run it. `TestDev` drives `dev` against `protocol/examples/notes` with a scripted agent: a Work calls `notes.lookup`, the notes page loads, a change to the source restarts the daemon, and an interrupt leaves no process or directory behind.

## Certification

`open-conduit extension certify DIR [--json] [--report FILE]` is the distributable conformance runner. It ships in the `open-conduit` binary. It starts the package exactly as the daemon does: `internal/extproc`, with a real SQLite coordination store and artifact store in a temporary directory, and the package's own fixture. It then runs the criteria and prints or writes a report. The exit status is 0 only when the package is certified. `make certify` certifies the first-party packages and the examples, and runs the negative controls.

### Criteria (version 6)

| ID | Applies | Requirement |
| --- | --- | --- |
| `manifest.valid` | always | Strict manifest and package layout, directory named after the manifest |
| `handshake.manifest` | always | `initialize` returns the file's manifest at a common version; `configure` with the fixture succeeds and registers only own names |
| `handshake.version_refusal` | always | An offer of only unsupported versions is refused with `unsupported_protocol_version` |
| `lifecycle.before_initialize` | always | A request before `initialize` is refused |
| `lifecycle.unknown_method` | always | `method_not_found`, and the connection stays usable |
| `lifecycle.shutdown` | always | `shutting_down` after `shutdown` |
| `lifecycle.stdin_eof` | always | Exits within 5 s of stdin closing |
| `lifecycle.restart` | always | Killed, it is restarted and completes the handshake again |
| `transport.clean_stdout` | always | Only protocol messages on stdout |
| `scope.host_surface` | always | No host call refused as unauthorized during the run |
| `storage.kv_migration` | `kv_version > 0` | Migrates from layout 0, and again from 0 (idempotent) |
| `ingress.conformance` | ingress type | `conformance.CheckIngress` on the fixture's case |
| `routes.decisions` | routes and cases | Each case decided deterministically as expected, with any Work display within its limits and http(s) links |
| `operations.cases` | operations | Each case's output or refusal code; an undeclared operation is refused |
| `executor.conformance` | executor | `conformance.CheckExecutor` |
| `executor.inject` | inject capability | `conformance.CheckInjectExecutor` |
| `executor.controls` | stop or forget | Served for an execution the package does not hold |
| `executor.resource_mode` | executor with `resource_mode` | Each executor mode case's `validate executor_mode` answer is the expected mode, twice identically |
| `resources.workspace` | resource type with `mode_default` or `sandbox` | Each resource case's `validate resource_mode` names the expected mode and `validate resource_sandbox` refuses exactly as expected, twice identically |
| `sandboxes.policy` | sandbox provider type | Each sandbox case's `validate sandbox` refuses exactly as expected, twice identically, with an accepted and a refused case for every type; `sandbox_provider.adopt` of a plan the provider never made is refused |
| `containers.policy` | container provider type | Each container case's `validate container` refuses exactly as expected, twice identically, with an accepted and a refused case for every type; `container_provider.inspect` never reports a container the provider never made as running, and `container_provider.list` for an execution it never saw lists nothing (negative control `list-any`) |
| `tunnels.policy` | tunnel provider type | Each tunnel case's `validate tunnel` refuses exactly as expected, twice identically, with an accepted and a refused case for every type (negative control `tunnel-open`) |
| `verifiers.policy` | credential verifier type | Each verifier case's `validate verifier` refuses exactly as expected, twice identically, with an accepted and a refused case for every type, and under every accepted config `credential.verify` refuses the case's `refused_tokens` and a string that is no credential at all (negative control `verifier-open`) |
| `surfaces.served` | checks or tasks | Every check answers; every task is served, with a result the host can honour |

A package is certified when every applicable criterion passes. A declared ingress type or executor, an executor declaring `resource_mode`, a resource type declaring `mode_default` or `sandbox`, or a sandbox, container, tunnel or verifier type without its fixture cases fails. Missing route and operation cases are noted. `tunnel.run` has no criterion: the host keeps the listener and what it serves, so a provider can only report where webhooks point, which the operator's `public_url` does too, and running one needs its third-party program. A tunnel type's config check does have one (`tunnels.policy`), because the host passes the operator's config on unread.

### Fixtures

`certification.json` holds either an inline `fixture` or a `command`. The command prints the fixture as one JSON line and keeps serving (for example a fake service) until stdin closes. `{tmp}` and `{state}` in the fixture are replaced with the run's temporary and state directories. The format is `protocol.Fixture`:

- `entries`, sent in `configure`, with their scopes, and `secrets` for the names bound to them;
- one `ingress` case: source, delivery, canonical observation, one-shot family and delivery. A source whose families are all re-derivable (reconcile recovers everything) leaves the one-shot family empty;
- `routes`, `operations` (handler operations), one `executor` case and one `inject` case with its ready and finish files;
- `resources`: a resource `type` and `config`, the `mode_default` it names, and whether `resource_sandbox` refuses it (`sandbox_refused`) for an executor requesting `mode`;
- `executor_modes`: an `executor`, a binding `config` and the `mode` it requests;
- `sandboxes`: a sandbox `type`, a `config`, and whether `validate sandbox` refuses it (`refused`).

`receive_time_varies` declares a package that stamps reconcile observations with its own clock (Slack does). The runner then compares observations without `received_at` and says so in the result.

### Reports

A report states:

- the runner and criteria version;
- the package name, version and digest (SHA-256 of the whole package tree, as `settings.extension_trust` pins it);
- the package's and host's protocol versions and the negotiated one;
- the host build, Go version, OS and architecture;
- every criterion's result;
- the **limits**: what certification does not establish. It is not a sandbox or a safety review. Only the fixture is exercised, against fakes. One host, platform and protocol version are tested. The surfaces not covered by version 2 are webhooks, setup, providers, telemetry, annotations, rendering, emit and wait operations, the in-transaction callbacks, and the size and overload limits; the host's own suites cover those adapters.

### Negative controls

[`protocol/examples/weakened`](https://github.com/open-conduit/open-conduit/blob/main/protocol/examples/weakened/weakened.go) packages the examples with one defect each. `TestCertificationNegativeControls` proves that each fails the criterion it names, and is never certified:

- version-blind negotiation;
- manifest drift;
- stdout noise;
- no exit on EOF;
- unstable push identities;
- non-deterministic routes;
- wrong operation refusals;
- a non-idempotent migration;
- a foreign KV write;
- acknowledgement before recovery metadata;
- replacement on recover;
- inject accepted for unknown executions.

## Evidence

- `TestCertificationFirstPartyPackages`: every package `open-conduit extension-run` serves, and the `notes` and `runner` examples, are certified, and their reports state versions and limits.
- `TestCertificationNegativeControls` and `TestCertificationInvalidPackage`.
- `make certify` certifies the TypeScript examples (`weather`, `memvault`, `jwks`, `farm`, `shelf`, `steps`, `signoff`, `yard` and `tally`), `make ts-actions-check` runs the shared action, panel and request contracts against `signoff` under a real host, its weakened modes failing them, and `make ts-providers-check` runs `yard`'s resource, sandbox and tunnel providers under a real host, its loose mode failing their certification criteria, and `make ts-telemetry-check` runs `tally`'s exporter, metrics, sink and run environment under a real host, its sloppy mode refused; `make ts-check` typechecks and unit-tests the TypeScript SDK and the examples.
- `TestTypeScriptWireMatchesGo`: every field of the TypeScript SDK's wire messages is a JSON field of the Go type it encodes, and every field Go can send as null is nullable there.
- `TestExternalSlackRoundTrip`: the Slack package round trip. Socket envelope through `ingress.deliver`, acknowledged after acceptance; remote route; `slack.reply` via `sdk.Store` and the projector against the fake; projection task; check; render.
- `TestExternalShellAdoptionAndArtifacts`: the shell package's process group survives an extension crash and is re-adopted with the same recovery metadata; its log reaches the host artifact store.
- `TestExternalSurfacesRoundTrip`: `validate`, `webhook.handle`, `provider.*` with `provider.owner_status`, `telemetry.export`, `run.environment`, `work.annotate`, and `setup.run` with callbacks.
- `TestSDKStoreOverProtocol`.
- `TestDaemonExtensionPackages` (in `make drill`): CLI install, conflict refusal, offline config check, a workflow end to end in the real daemon, the `validate` hook, configure on apply, no orphans after a daemon kill, restart, and removal refused while in use.
- Unit tests in `internal/extproc` (install, update, rollback, removal, diagnostics, and `extension check` in `check_test.go`).
- `TestExtensionNew`: `extension new` writes a repository whose own `make check` passes against this checkout, and refuses a directory that isn't empty.
- `TestExtensionCheckCommand`: `extension check` through the binary, text and `--json`.
- Workflows A–D pass on the composed daemon, with every first-party extension running as a package (`TestDaemonAllWorkflows`).

## Provisional decisions for user review

21. Packages are directories under `<config dir>/extensions/<name>/`, read only at daemon start. Install, update, rollback and removal are offline CLI commands that take effect at the next serve; there is no hot load.
22. Install stages and renames atomically, keeps exactly one previous release for rollback, refuses a lower `kv_version`, and refuses names the host registers itself. A package installed under a bundled package's name replaces the bundled one ([bundled with the release](#bundled-with-the-release)).
23. Removal keeps durable state (KV, recorded layout, state directory, log) and is refused while the config uses the package, unless forced.
24. Compatibility is the protocol version (no host-version range), which changes only for a breaking change, with a policy of keeping the previous protocol version for at least one release after one. Additive surfaces (new methods and manifest fields) ship without a bump; a package that uses one is refused by an older host with `needs_newer_host`.
25. The SDK's final shape: `sdk.Extension` fields per surface, `sdk.Host`, `sdk.Store` (precondition-on-read optimistic commits; prefix ranges not protected) and `sdk.Artifacts`, plus `sdk.PackageCommand` for packaging. `sdk.New` and its registrations (`Operation` with typed `sdk.Handler`, `sdk.Wait` and `sdk.Emit`, `Route`, `WorkKind`, `Task`, `Check`, `IngressType` …) fill the same fields and derive the manifest from them; an operation's input struct gives its manifest `input` schema.
26. `secret.resolve` takes a `connection` field and `configure` entries carry `name` and `connection`, so a package reaches its connections' secrets without bootstrap glue (B05 scoping kept).
27. Packages start before the configuration opens. A package that fails to start leaves its types unregistered, so a config using them fails validation and the daemon refuses to start with the diagnostic.
28. Certification criteria version 7 (above; version 2 added the Work display limits to `routes.decisions`, version 3 `executor.resource_mode` and `resources.workspace`, version 4 `sandboxes.policy`, version 5 `containers.policy`, version 6 `tunnels.policy`, version 7 `verifiers.policy`), run against the package's own fixture by `open-conduit extension certify`. The fixture format lives in `protocol`. A declared ingress type or executor requires a fixture case.
29. `receive_time_varies` relaxes only `received_at` equality for packages that stamp reconcile observations with their own clock.
30. The certification runner is production code in the `open-conduit` binary, so composition may depend on the public `conformance` checks (never `conformance/reference`); the boundary rule says so.
31. The Slack package requires source namespaces `slack` or `slack/…` (the subprocess namespacing rule).
32. Playbooks of installed packages are wired into agent executors as first-party ones are: the host writes every package's playbooks into the turn plugin.

## History

:::note
These notes record how this part was built and the evidence gathered at each stage. They describe the code at the time; the sections above describe current behaviour.
:::

- **07-03.** Built on the protocol (07-01) and its runtime (07-02). It wired installed packages into the daemon, adapted the surfaces 07-02 had left catalogued (`webhook.handle`, `provider.*` with `provider.owner_status`, `telemetry.export`, `work.annotate`, `validate`, `setup.run` with the `setup.*` callbacks), settled the SDK's final shape, added the package layout, the `open-conduit extension` commands, diagnostics and certification, and packaged the Slack extension and the shell executor as the round trip of two first-party integrations. It added the `connection` field to `secret.resolve` and the `name` and `connection` fields to `configure` entries, and narrowed the package boundary rule so composition may depend on the public `conformance` checks. It recorded decisions 21–32 and the evidence listed above.
- 07-03 listed two items as "not wired, and recorded as follow-ons": playbooks of installed packages were not copied into the Claude Code plugin directory, and installed packages' `work_kind.trigger`, `recurrence.next` and `dependency.filter` ran through 07-02's bounded in-transaction calls with the same fallbacks.
