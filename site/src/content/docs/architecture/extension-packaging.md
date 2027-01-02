---
title: "Extension packaging, SDK and certification"
description: "How to write, package, install, upgrade, roll back, remove and certify a third-party extension package."
---

This is the reference for writing, packaging, installing and certifying an extension.
New to extensions?
[Build your first extension](../../guides/first-extension/) (or [in TypeScript](../../guides/first-extension-typescript/)) is a 30-minute tutorial that writes, tests and installs one.

An installed package runs as a separate process that speaks the [subprocess protocol](../extension-protocol/) (decision B08) under its [trust model](../extension-protocol/#trust-model).
**Packaging, the SDK and certification are provisional**, like the protocol: they may still change, and decisions 21–32 [at the end](#provisional-decisions-for-user-review) are listed for review.

## Starting a package

```sh
open-conduit extension new NAME [--lang go|ts] [--dir DIR] [--module PATH] [--replace DIR]
```

This writes a package repository in `DIR` (default `./NAME`) whose `make check` passes on its first run.
It has one operation an agent can call (`NAME.hello`), tests, a certification fixture, a playbook, a README, a Makefile, a CI workflow and a [release workflow](#provenance).

- **The release it builds against** is the one that ran the command: the Open Conduit module in Go, or `@open-conduit/sdk` at the same version in TypeScript.
  In Go, `go.mod` names that release by its commit, as a version like `v1.14.1-0.20261225042407-24778bfc3ae3`, because Go doesn't accept this module's release tags from v2 on.
  To move to another release, run `go get github.com/open-conduit/open-conduit@COMMIT` with the commit its `open-conduit version` prints, then `go mod tidy`.
  `--replace DIR` builds against an Open Conduit checkout instead.
  A development build has no released TypeScript SDK, so `--lang ts` needs `--replace` there.
- **`make` targets** are `check`, `package` (the [package layout](#package-layout) in `dist/NAME`), `lint` (`extension check`), `certify` and `archive`.
  In a Go package, `OPEN_CONDUIT_REF=<branch or tag> make certify` certifies against Open Conduit built from that ref, and skips a ref older than the version `go.mod` requires.
- **In TypeScript**, run `npm install` first.
  `lint` and `certify` run the `open-conduit` on PATH, or `OPEN_CONDUIT`.
- **Node for a TypeScript package.**
  The packaged launcher uses the Node that built it while that Node still exists, and otherwise the first on PATH.
  `make package PORTABLE=1` records no path, for a package you publish.

The command refuses a name that the [manifest rules](../extension-protocol/#manifest) or Open Conduit's own registrations rule out, and a directory that isn't empty.

## Writing an extension with the SDK

An extension is a program that speaks protocol version 1 on stdin and stdout.
Any language works, because the protocol is newline-delimited JSON-RPC 2.0 and certification checks every package the same way.

In Go, start one with `sdk.New`, register each handler and call `sdk.Serve`.
Registering a handler also declares it, so the manifest is derived from the code and can't disagree with it:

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

The extension runs the command `<name>-extension` unless `sdk.Command` says otherwise.
Set what can't be inferred with `sdk.Version`, `sdk.Summary`, `sdk.Permissions` and `sdk.KVVersion`, or on `ext.Manifest`.

| Registration | Declares |
| --- | --- |
| `Operation(name, sdk.Handler(fn), opts…)`, or `sdk.Wait(fn)`, `sdk.Emit(fn)` | `operations[]` with its kind, `summary` (`sdk.Describe`), `guidance` (`sdk.Guidance`), `wants` (`sdk.Wants`, what a call does in a person's words), `commit` (`sdk.Commit`, emit only), `serves` (`sdk.Serves`, handler only), `answers` (`sdk.Answers`, the event types a call answers) and `input` |
| `Route(handler, h, opts…)` | `routes[]`, with `samples` when `h` is an `extension.RouteSampler`, `binding` (`sdk.RouteBinding`) and `config` (`sdk.RouteConfig`) |
| `WorkKind(kind, opts…)` | `work_kinds[]`, `standing` (`sdk.Standing`), `trigger` (`sdk.Trigger(fn)`), `timed` (`sdk.Timed`: a dry run starts none of its Work) |
| `Task(name, every, fn)`, `Check(name, fn, opts…)` | `tasks[]` with its interval, `checks[]` (`sdk.Deep`) |
| `IngressType(type, lookup, families…)`, `Family(families…)` | `extensions[]` with `ingress`, and `families[]` |
| `EntrySources(type, fn)` | `sources` on an ingress type: `fn` says which sources `Configure` would declare for an entry, from the entry alone |
| `Recurrence(kind, fn)`, `DependencyFilter(fn)` | `recurrences[]`, `dependency_filter` |
| `Access(fields…)` | `access`: the package takes a binding's `access`, which `Validate` checks with kind `access` |

**Operation inputs are decoded strictly.**
A missing required field, an unknown field or a value of the wrong type is refused with `bad_request` and a message naming the field, before the handler runs.
Each top-level key must be exactly one of the input's field names, once, so the handler can't read a value that a gate reading the same input didn't see.

- The input struct also gives the manifest its JSON Schema: fields by their `json` names, required unless tagged `omitempty` or `omitzero` or a pointer, with a `doc` tag as the description.
- The host carries that schema but doesn't check calls against it.
- The output is sent under the schema `<operation>.v1` unless `sdk.OutputSchema` names another.
- Use `domain.Payload` as the input or output type to handle the raw payload yourself.

A registration that can't be served panics when the extension is built: `sdk.Commit` on an operation that isn't an emit, or an input that isn't a struct or a payload.

Surfaces with no registration method are set as `sdk.Extension` fields, with their declaration on `ext.Manifest.Provides`.
A literal `sdk.Extension` with a hand-written `Manifest` works too.
The SDK serves the public Go contracts unchanged, so code written for the in-process interfaces runs in a subprocess as it is.

| `sdk.Extension` field | Manifest declaration | Wire methods |
| --- | --- | --- |
| `Configure`, `Migrate` | always | `configure` (KV migration first when `kv.stored < kv.declared`) |
| `Validate` | connection, extension, route (`config`), executor or resource types, and route bindings (`routes[].binding`, kind `binding`). Return an `*extension.ConfigError` to say which field is wrong and why ([config diagnostics](../extension-protocol/#config-diagnostics)) | `validate` |
| `Ingress` | `extensions[].ingress` | `ingress.push`, `ingress.reconcile` |
| `Webhooks` | `webhooks` | `webhook.handle` |
| `Addresses`, `RevealAddress` (only for an address marked `Secret`) | `addresses` | `address.list`, `address.reveal` |
| `Choices` | `extensions[].choices` | `choice.list` |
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
| `StartSignIn`, `CompleteSignIn`, `SignIns`, `ForgetSignIn` | `sign_ins`, each named with `SignIn` ([sign-ins](../extension-protocol/#sign-ins)) | `signin.*`, and `secret.keep`, `secret.kept`, `secret.drop` (E→H) |
| `Tasks`, `Checks`, `CheckRuns` (a check that reads the configuration view or reports its own status, code and items) | `tasks`, `checks` | `task.run`, `check.run` |
| `Exporter` | `exporters` | `telemetry.export` |
| `Sink` | permission `telemetry.sink` | `telemetry.sink` |
| `RunEnvironment` | `run_environment` | `run.environment` |
| `Annotate` | `annotate` | `work.annotate` |
| `Actions`, `Act` | `actions` (and `secret_actions`, set by hand, when an action has a `Secret`) | `work.actions`, `work.act` |
| `Render` | `render` | `event.render` |
| `DescribeEvents` | `describe_events` | `event.describe` |
| `Target` (`TargetResolvers`) | `targets` | `target.resolve` |
| `OnSegmentEnd` (`SegmentEnded`) | `segment_end` | `segment.ended` |
| `OnWorkErased` (`WorkErased`) | `work_erased` | `work.erased` |
| `Setups` | `setup` (`flags` to explain each flag in `init <type> --help`, `first_run` for the setup that builds the default configuration, `trial` for one `open-conduit try` can run) | `setup.run` with the `setup.*` callbacks |
| `Upcasters` | `schemas` | applied before extension code sees an older payload |
| — | `extensions[].settings`, `extensions[].describe` | none: the host reads an entry's [safe settings and describe lines](../extension-protocol/#manifest) from its config |
| — | `fields` on `connections[]`, `extensions[]`, `routes[]`, `executors[]` and `resources[]` | none: `open-conduit adapters` and the config editor show each type's [described fields](../extension-protocol/#manifest) |

**Reaching the host.**
`sdk.Host` is passed to `Configure`, `Migrate` and tasks, and any handler gets it from `sdk.HostFrom(ctx)`.
It offers KV, derived Events, scoped state reads, secrets and artifacts, and further calls for each [permission](../extension-protocol/#permissions) the manifest declares.

- **What it reaches is the extension's own.**
  `Deliver` takes deliveries for its own sources.
  `BindingSecrets` resolves the secrets a binding of one of its executors selects.
  `UnresolvedBindingSecrets` gives the names and codes, never the values, of those a binding one of its routes binds would be missing.
- `WaitTarget` needs a wait operation, and `RenderOwned` an executor.
- **`sdk.Store`** is `storage.Store` over the host, so code written against a coordination transaction runs unchanged.
  One `Transact`'s writes commit as a single batch whose preconditions are every key it read.
  - If one of those keys changed meanwhile, nothing is applied and the error is `storage.ErrTransient`, so wrap the store in `storage.Retry`, as `Host.Update` already is.
    A refusal that reading again cannot cure stays `storage.ErrConflict`.
  - Conflict detection covers the keys read and not prefix ranges, so it is weaker than the host's serialisable transactions.
  - A guard's lease fences the transaction as it does in process.
    The host checks it before the callback runs and again as the batch commits, and one no longer held is `storage.ErrLeaseLost` (`extension.ErrUnsupported` on a host too old to check).
  - A guard's `Instance` is refused with `storage.ErrInvalid`.
  - An event read costs the Events it returns, not the whole log.
    Those the host has no indexed call for are refused with `storage.ErrUnsupported`: `UnroutedEvents`, `UnroutedInput`, `UnroutedOfType`, and `QueryEvents` by `Key` or for the `Newest` up to a `Limit` without a `WorkID`.
  - Core writes return `sdk.ErrReadOnly`.
    Return an Event from the transaction with `sdk.EmitInTx`, and the host accepts it with the transaction's writes.
    With no parent it is a root Event, and one already accepted is answered with `added` false and not emitted again.
    If a causal limit refuses the Event, the rest commits and `Transact` returns an error wrapping `inproc.ErrCausalLimit`.
- **`sdk.Artifacts`** writes to the host's artifact store in acknowledged chunks.
  Open and Delete are for the host only.

**Rules for every extension.**

- Write nothing but protocol messages to stdout.
  `sdk.Serve` moves `os.Stdout` to stderr for you.
- Log to stderr.
  The host keeps a bounded log at `<state>/logs/extensions/<name>.log`.
- Exit when stdin closes.
- Keep durable state in host KV or in recovery metadata.
  Both are in the coordination store, whatever its backend, so a backup bundle carries them in the same snapshot as the Work they describe.
- Treat the private state directory (`<state>/extensions/<name>`) as a cache on one host.
  No bundle carries it, a new host starts with it empty, and after a restore it may hold files from after the bundle.
  Keep there only what the extension can rebuild, and check it against KV before trusting it.

### Writing an extension in TypeScript

`@open-conduit/sdk` ([`sdk/typescript`](https://github.com/open-conduit/open-conduit/tree/main/sdk/typescript)) is the same SDK for Node 22.18 or later, with no runtime dependencies.
Each Open Conduit release publishes it to npm at its own version.
It serves every kind of surface `protocol/sdk` does.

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

- **Schemas** are built with `t`.
  One value is both the JSON Schema the manifest declares and the type the code receives, and inputs are decoded as strictly as in Go.
  Use `t.object({})` for an operation with no input.
  The output is sent under `<operation>.v1` unless `output` names another schema.
- **Refusals.**
  Throw `OperationError` to refuse an operation with your own code.
  Anything else thrown crosses as `internal`, with the message kept in the extension's log.
- **`main()`** answers `package-manifest` and `package-certification`, or serves.
  It moves stdout to stderr while it serves, so `console.log` can't corrupt the protocol stream, and it exits when stdin closes.
- **Newer hosts.**
  Fields a newer host adds are ignored, and a malformed message is refused.

| Registration | Declares |
| --- | --- |
| `operation(name, { input, summary, guidance, wants, serves, answers, output, handler })` | `operations[]`, kind `handler` |
| `wait(name, { …, handler })` | `operations[]`, kind `wait`: the handler returns the wait, any dependencies and the caller's output |
| `emit(name, { …, commit, handler })` | `operations[]`, kind `emit`: the handler returns the one Event to emit and, with `commit: true`, a commit that runs in the accepting transaction |
| `entryType(type, { config, validate, configure, choices })` | `extensions[]`: a Scope entry type, with what lists each config field that has [choices](../extension-protocol/#flow-control). A config that `config` refuses, or that `validate` throws on, is invalid before the daemon applies it ([config diagnostics](../extension-protocol/#config-diagnostics)) |
| `ingressType(type, { config, validate, families, sources, namespaces, push, reconcile, webhook, webhookMaxBytes, addresses, reveal, choices })` | `extensions[]` with `ingress`, with `sources` when `namespaces` says which namespaces an entry reads, its `families[]`, and `webhooks` when it has a `webhook`, served at `/<source name>`; `addresses` when it says [where to send](../extension-protocol/#flow-control). A source's name and namespace are under the extension's name |
| `route(handler, { config, match, samples })` | `routes[]`. The config is checked before the daemon applies it, and decoded before `match` sees it |
| `workKind(kind, { standing, timed, runOnce, trigger })` | `work_kinds[]` |
| `family(...families)`, `schema(name, ...versions)` | `families[]`, `schemas[]`. A schema is named `<extension>.<thing>`, with the versions it reads, ascending. An Event's `data` must be absent or carry `<name>.v<N>` for the highest version, or the host refuses it with `unreadable_schema` |
| `check(name, fn, { deep })`, `task(name, intervalSeconds, fn)` | `checks[]` (return the detail line or a [whole result](../extension-protocol/#doctor-checks), throw to fail), `tasks[]` |
| `executor(name, { capabilities, config, run, recover, resume, inject, interrupt, stop, … })` | `executors[]`, with its `controls` from the handlers given |
| `resourceProvider(type, …)`, `sandboxProvider(type, …)`, `containerProvider(type, …)`, `tunnelProvider(type, …)` | `resources[]`, `sandboxes[]`, `containers[]`, `tunnels[]` |
| `backupDestination(type, …)`, `secretScheme(scheme, …)`, `verifier(type, …)` | `backup_destinations[]`, `secret_schemes[]`, `verifiers[]` |
| `actions({ list, act, requests, panels, … })`, `page(id, …)`, `annotate(fn)` | `actions` and `panels`, `pages[]`, `annotate` |
| `exporter(…)`, `runEnvironment(fn)` | `exporters`, `run_environment` |
| `metrics(fn)`, `traces(fn)`, `sink(fn)` | the permissions `telemetry.metrics`, `telemetry.traces` and `telemetry.sink` |
| `probe(name, { summary, args, run })` | `probes[]` |
| `signIns({ kinds, start, complete, list, forget })` | `sign_ins[]`, with `keepSecret`, `keptSecret` and `dropSecret` on the host ([sign-ins](../extension-protocol/#sign-ins)) |
| `setup({ type, summary, usage, firstRun, trial, run })` | `setup`: the `open-conduit init <type>` flow |
| `configCandidate(fn, { edits })` | `config_candidate`, and the `config.read` permission |
| `access(validate, fields?)` | `access`: the package takes a binding's `access`, which operations find in `authority.access` |
| `recurrence(kind, fn)`, `dependencyFilter(fn)` | `recurrences[]`, `dependency_filter`, which needs a wait operation. Both are synchronous and get no host, since the host calls them inside its transaction |
| `operationGate(fn)`, `startGate(fn)` | `operation_gate` and `start_gate`, with the permissions `operation.gate` and `work.start_gate` |
| `target(kind, fn)`, `onSegmentEnd(fn)`, `onWorkErased(fn)`, `render(fn)`, `describe(fn)` | `targets[]`, `segment_end`, `work_erased`, `render`, `describe_events` |

An optional capability is declared by giving its handler.
Some handlers need each other: an action provider's `list` and `act`, a secret scheme's `store` and `delete`, a backup destination's `stored` and `delete`, and a container provider's `place` and `siteRun`.
An executor that declares `interrupt`, `inject` or `resume` without its handler is refused at registration.
A stored config that no longer matches its schema refuses the call: as `invalid` from an executor, a resource provider or a backup destination, and as `sandbox_unavailable` from a sandbox or container provider.
The doc comment on each type says what the host sends, what the handler answers and which codes to refuse with.
The `Host` client (`ctx.host`) makes every call the Go SDK's does, under the same scoping and permissions, and `call(method, params, resultSchema)` reaches any method directly.

**What each kind must keep to.**

- **A source.**
  `reconcile` answers `complete` only once a scan has covered everything, since a complete scan lets the host record an object as gone.
  A source without `reconcile` answers every scan with an empty partial page, which never says anything is gone.
  `push` and `reconcile` give an object the same ID and version, so a webhook and a later scan of that version are one Event.
  `webhook` verifies the vendor's own signature, then hands the body to `ctx.deliver`, which returns once the Events are durably accepted.
  A 2xx answered after that tells the sender the delivery is safe.
- **An executor.**
  `run` saves its continuity state with `persistRecovery`, then launches, then returns.
  `recover` adopts an attempt without launching anything, and saves the same state again.
  The signal given to a handle's `wait` aborts when the host stops observing, which doesn't end the attempt, and the host may wait again.
  Throw `Code.NotAdoptable` when there is nothing to adopt, `Code.AdoptionUnavailable` when you can't tell yet (let one a broker throws through), `Code.NotAccepting` from `inject` only when the Event was definitely not delivered, `Code.NotLive` from `live` and `Code.NothingToAttach` from `attach`.
  If a sandbox or container broker refuses a launch, an adoption or a reattach, nothing may run.
  The SDK refuses an invalid result as `invalid`, and a named usage unit can't be one the host counts itself.
  What `folderConfig` throws refuses the binding as `invalid`, without its text.
- **A turn that uses the toolbelt.**
  One `Toolbelt` is one turn.
  Once a call parks the run or declares its outcome, every later call throws `TurnEnded` without reaching the host.
  After a wait, the attempt ends `waiting` with the wait's description.
  The client reads the host's token file at each call, because the host rotates it.
- **A resource provider.**
  `acquire` is idempotent per owner and mode, and records a lease before it makes anything.
  `lookup` answers only a lease the owner holds and never makes one, `reconcile` is safe to call again, and `sweep` never removes a resource in use or with unsaved work.
  `hostEnv` is the only host environment a provider may add to its own.
  A mode the type doesn't list is refused as `unsupported` before `acquire` runs.
  Throw `ResourceSetupError` when the resource exists but its setup failed, and the host keeps it for inspection.
  Refuse with `Code.ResourceNotFound` for a lease the owner doesn't hold, and `Code.ResourceExhausted`, saying what to free, when a capacity is too low.
  Throw `OutageError` when a service it depends on, such as a Git host, didn't answer, and the Work waits for that service.
  Anything else crosses as `internal`.
  The operator reads what `sandboxWorkspace` throws, so it must never quote the config.
- **A sandbox or container provider.**
  `plan` checks every need against the policy and never widens it.
  Refuse with `Code.SandboxDenied` for a need outside the policy, and `Code.SandboxUnavailable` for what can't be enforced.
  A container provider also has `NoCapacityError`, with `inUse` when removing one of the host's containers may make room and `reasonCode` and `endsAt` for a cause worth telling the person who asked, and `Code.SiteUnavailable` from `siteRun`.
  Anything else crosses as `internal`, which the host treats as unavailable, so nothing runs.
  A sandbox provider's `adopt` refuses anything it can't prove, a plan it never made included.
  A container provider's `create` records the container unstarted, with the host's labels.
  `inspect` answers gone only when the daemon that answered holds no such container, and `list` gives every container with the host's label or a former one, or only an execution's when the owner names one.
  An inspection or listing that fails must throw, and must never answer gone or empty, because the host acts on both.
  The toolbelt forward is served on a loopback or private IP, over mutual TLS under the host's own CA.
  Its client verifies the host, presents the execution's certificate and never falls back to cleartext.
- **A tunnel provider.**
  `run` keeps the tunnel up until its signal aborts, and publishes each public URL as it changes and `""` while it is down.
  The host takes only a URL `checkPublicURL` accepts.
  Throw `TunnelConfigError` for a config it can't run with, and the host waits for the config to change.
  Any other failure, or returning before the signal aborts, is the tunnel going down, and the host starts it again after a growing wait.
- **A backup destination.**
  Nothing of a file may become visible if the upload fails or is abandoned.
  `list` names only the bundles that hold `BackupManifest`, and `files` answers an empty list for a bundle it doesn't hold.
  Refuse a bundle or path that `validBackupBundle` or `validBackupPath` refuses.
  A `ProtocolError` or `OperationError` crosses as its code, and anything else as `internal`.
  The host authenticates what it fetches, so a destination is never trusted for a bundle's integrity.
- **A secret scheme or credential verifier.**
  A scheme refuses with `SecretRefusal` and a safe code: lower-case letters, digits and underscores, at most 64 characters.
  `store` and `delete` refuse a value another secret store owner wrote with `SecretRefusal(SecretUnowned)`.
  An empty value is refused as `empty`, and an empty reference as `no_reference`.
  A verifier throws `CredentialRefusal` for a credential the issuer didn't sign or that isn't valid now, which crosses as `unauthorized` with a fixed message.
  Anything else thrown by either crosses as `internal` with a fixed message, so neither a value, a credential nor a manager's error text leaves the process, and the SDK logs nothing of a secret request.
  The host answers 401 whichever way a verifier fails, and refuses the credential once `expiresAt` passes.
  An `expiresAt` that isn't a valid date fails the call.
  A verifier must not call the network on every request, so cache the issuer's keys.
- **Telemetry.**
  The host bounds each call, and drops and counts a batch the exporter throws on or is slow with.
  It never retries one.
  What an exporter's `shutdown` throws is ignored.
  A captured event's Scope is one of the extension's configured Scopes, or none for an event about the machine, and never one of its properties.
- **A run environment.**
  The host asks only for a run in a Scope that uses the extension.
  If `fn` throws, or its files are refused, the run fails and doesn't start without its layer.
  It may carry at most 16 files, each a plain name of at most 64 KiB with no NUL, and they are dropped when the run has no `filesDir`.
  The host skips an `OS_*` variable, a name that isn't a variable name and a value with a NUL.
- **Actions, requests and panels.**
  `list`, `requests` and `panels` are asked on every view refresh and must not write state.
  `act` must plan the same Event for the same call, so a replay is safe.
  It gets a secret's name and never its value.
  Only the Event's type, correlation key and data cross, and the host assigns the rest and accepts it under `core.action`.
  Refuse with an `OperationError`, whose code and message reach the caller.
  `list` offers nothing where nothing is outstanding, and an action that names a secret needs `secretActions`, or the host refuses the whole listing.
  A panel's button names an action `list` offers on the same target, and a panel over `PanelLimits` isn't shown.
- **A probe.**
  It is read-only, and a `ProbeFailure`'s reason reaches the agent, so it must be fixed text with no secret in it.
  Any other error answers only that the probe failed.
  The Go SDK passes any error's text on, so a Go probe must keep secrets out of all of them.
  The host checks the arguments against the declaration first.
  For one marked `connection` the probe can read that connection's secrets only while the run lasts, and the agent names the connection and never sees its credential.
- **A configuration candidate.**
  The host asks only about Work of a kind the extension owns, and never without the `config.read` permission.
  A change of several edits decided together needs `{ edits: true }`.
  It proposes edits to text behind a handle and sees only redacted copies.
  Only the operator applies it.
  A handle the host no longer holds is `not_found`, so read the base again.
- **A setup flow.**
  Without interactive input `prompt` and `choose` throw `SetupNoInput`, so fall back to a default or a flag.
  `storeSecret` answers the reference the config names and never the value.
  Throw `SetupUsageError` for arguments that don't make sense.
  Any other `ProtocolError` crosses with its code and message, and anything else as a fixed internal error.

**An artifact store isn't an extension.**
The state directory's `storage.json` names its executable, and the host speaks the [artifact provider protocol](../artifact-providers/) to it.
`serveArtifactStore(backend)` is that executable's entry point, and one package can be both.
A store that keeps an ownership marker refuses another installation's claim with `ArtifactCode.OwnedElsewhere`, whose message reaches the operator.
The other `ArtifactCode`s cross with fixed messages, and anything else as `internal`.
A store without an ownership marker answers `method_not_found` to a claim, and doctor warns that nothing stops two installations sharing it.

**Packaging without the scaffold.**
The manifest's command must be an executable file inside the package, so bundle the extension to one file with a `#!` line naming Node.

- If you bundle as CommonJS, write `{ "type": "commonjs" }` as the package's own `package.json`.
  Without it, a `"type": "module"` one above the package makes `package-manifest` fail with `require is not defined in ES module scope`.
- `env node` is the first Node on the daemon's PATH, which under the background service is the PATH `service install` recorded.
  After changing which Node you use, run `service install` again and check with `open-conduit doctor`.

### Examples

In Go:

- [`notes`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/notes) covers most extension surfaces, with schema evolution and a KV migration.
- [`runner`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/runner) is an executor with detached jobs, inject, interrupt, stop and forget.
- [`sentry`](https://github.com/open-conduit/open-conduit/tree/main/extensions/sentry), [`pagerduty`](https://github.com/open-conduit/open-conduit/tree/main/extensions/pagerduty) and [`webhook`](https://github.com/open-conduit/open-conduit/tree/main/extensions/webhook) are sources built only on `protocol/sdk`, as a third party would build one.

In TypeScript, under [`protocol/examples`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples):

| Example | Shows |
| --- | --- |
| `weather` | One operation, configured by its Scope's entry |
| `steps` | An executor |
| `yard` | A resource, a sandbox and a tunnel provider. Its sandbox shows the contract and confines nothing |
| `farm` | A container provider that places runs on a pool of machines |
| `shelf` | A backup destination and an artifact store in one executable |
| `memvault` | A writable secret scheme |
| `jwks` | A credential verifier |
| `signoff` | Actions, a panel, requests, a page and a probe |
| `tally` | A telemetry exporter, metrics, a sink and a run environment |
| `clerk` | A configuration candidate and a setup flow |
| `window` | A recurrence, a dependency filter, gates, a wait target, segment end and rendering |

## Serving an in-process extension

[`protocol/sdk/inprocsdk`](https://github.com/open-conduit/open-conduit/tree/main/protocol/sdk/inprocsdk) serves an extension written against `extension/inproc` as a package, without changing it.
It is the only way such an extension runs: the host composes only packages, and `make boundaries` keeps `extension/inproc` to the extensions and the SDKs that serve them.

`inprocsdk.New(x, base)` derives the manifest from the extension's surfaces, and `base` supplies what they can't say:

- the version, summary and command;
- the Event families and schemas;
- each operation's kind;
- Work kinds its routes create without a policy;
- its doctor checks' names, by position;
- its permissions, panels and gates.

A task not already named after the package is prefixed with it (`projection` becomes `github-projection`), as the manifest requires, and `Host.WakeTask` takes its unprefixed name.
The extension starts at the first `configure`.
Its action providers are offered as one, and an invocation goes to the first that offers the action.

The bridge keeps the in-process contract as far as the wire allows, with these differences:

- An Event accepted in a transaction has `Sequence` 0, because its sequence is assigned only at commit.
  Key records by its ID.
- An Event already accepted is answered as it stands, with `added` false, and isn't emitted again.
- A causal limit is known only at commit.
  The host records it, the rest of the batch commits, and `Transact` returns an error wrapping `inproc.ErrCausalLimit`.
- `Timers`, `CancelWork`, `Config` and `Probes` are nil unless the manifest declares what they need: recurrences, Work kinds, and the `config.read` and `probes` permissions.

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

A package is self-contained: install copies it, resolving symlinks.
Packaged Go binaries also answer `package-manifest` and `package-certification` (`sdk.PackageCommand`), so the manifest has one source of truth in code.

**Playbooks.**
Each `<name>.md` file in the playbooks directory is the playbook of that name, and other files are ignored.
`{{bin}}` in the text becomes how the agent runs Open Conduit.
A package's playbook never replaces a first-party one of the same name: it is logged and left out.
Identical playbooks from several packages are one playbook and no conflict.
`init --with claude` starts on the first-run setup's playbook, the one named after its setup type.

### Checking a package

- **`open-conduit extension inspect DIR`** checks the layout and the [manifest rules](../extension-protocol/#manifest) offline, and shows the package's permissions and digest.
- **`open-conduit extension check DIR [--json] [--allow NAME,…]`** lints a package without starting it or a daemon.
  It reports every problem it finds, each with what to change.
  The exit status is 1 when any finding is an error, and warnings don't stop install or start.

`check` covers:

- **the manifest:** each broken rule on its own line, and a command inside the package that exists and is executable;
- **compatibility with this binary:** a protocol version in common, no field from a newer Open Conduit, a command built for this OS and architecture, and no name Open Conduit registers itself;
- **the playbooks:** the directory holds some, and every `` `ns.op` `` or `"ns.op"` they name, in a namespace the package or core owns, is an operation the package declares or core registers, an Event family the package declares, or a setup probe the host runs.
  Names in other namespaces are left alone.
  The check can't see a package's own setup probes, so name them with `--allow`;
- **`certification.json`:** it parses, and an inline fixture has the cases [certification](#certification) requires for ingress and executors and names only declared handlers and operations.
  A fixture printed by a command is left to `certify`.

Run it in the package's CI before `certify`.

### Served by open-conduit itself

A first-party package builds no executable of its own.
Its manifest's command is exactly `["open-conduit", "extension-run", "<name>"]`, and the host runs that with its own executable, so the release stays one download while each extension is still its own supervised process.

- **The command always runs the host's executable.**
  A file the package ships under that name is never run, so nothing escapes the executable, platform and digest checks other commands get.
  A manifest naming `open-conduit` with any other arguments is refused.
- **The manifest comes from the host** and not from the copy written at install, so upgrading Open Conduit updates such a package without a reinstall.
  A host that doesn't serve the name refuses the package.
- `open-conduit extension-run` with no name lists the extensions it serves.

A third-party package keeps its own executable.

### Bundled with the release

The release archive carries packages under `extensions/<name>/` beside `open-conduit` and `os`, and the daemon discovers them there as [bundled packages](../extension-protocol/#loading).
They are the [setup assistant](../setup-sessions/) (`setup`) and every package `open-conduit extension-run` lists except `sentry` and `pagerduty`.
`open-conduit extension list` shows them.

- **Replacing one.**
  A package of the same name installed in `<config dir>/extensions` replaces the bundled one.
- **Upgrading.**
  install.sh and `open-conduit upgrade` replace the bundled directory as a whole and never touch packages installed in the config directory.
  A failed swap leaves the old one.
- **Config checks** include bundled packages even with no config file.
- **`setup` lives in its own repository**, pinned in this repository's `go.mod`.
  To release a new version, run `go get github.com/open-conduit/extension-setup@VERSION`.

## Compatibility ranges

- **Protocol.**
  The manifest's `protocol` lists every version the package speaks, and this host speaks `[1]`.
  The highest version both list is used.
  With none in common, install and every start refuse the package (`incompatible_protocol`).
- **Host release.**
  There is no host-version field.
  The protocol version changes only for a breaking change, and the host then keeps speaking the previous one for at least one release.
  A new method or manifest field arrives without a version bump, so a package that uses one needs that release or later, and an older host refuses it as `needs_newer_host`, at install and at every start.
  A behaviour that would be unsafe on an older host gets a declaration for this reason: `secret_actions` says an action may ask for a secret, so a host that can't take the value privately refuses the package, and a host that can refuses the action listing of a package that didn't declare it.
- **The package's own `version`** is informational.
- **KV layout.**
  `kv_version` never goes down.
  A newer release migrates from the stored layout at configure, an update to a lower one is refused, and so is a start (`kv_downgrade`).
- **Payload schemas.**
  `schemas[].versions` lists what the release reads, and the last is what it writes ([schema evolution](../extension-protocol/#event-payload-schema-evolution)).
  The host checks it on every call.
- **Executor capabilities.**
  A package declares exactly what it implements, and a binding's `requires` is checked against that when the config is validated.

## Install, update, rollback and removal

Installed packages live in `<config dir>/extensions/<name>/`, beside `config.json`.
The daemon reads them only at start, so **every change takes effect at the next `open-conduit serve`**.
Directories starting with `.` there belong to the installer.

- **`open-conduit extension install SOURCE [--sha256 HEX] [--signature PATH|URL]`** installs a package directory or a release archive.
  - A failed install changes nothing.
  - It refuses a name that conflicts with one the core or another installed package registers (`registration_conflict`), and an executable built for another OS or architecture (`wrong_platform`).
    A command that is a script is not checked for its platform.
  - An archive is a path or an `http(s)` URL to a `.tar.gz` holding one package directory.
    It is refused (`invalid_archive`) when it comes over plain `http` without `--sha256`, when an entry's path escapes the package directory, when it holds a link or special file, or when it holds more than one top-level entry (macOS `._*` metadata is skipped).
    It is checked against `--sha256` when given.
    Publish one per OS and architecture, each with its [signature bundle](#provenance) beside it.
- **`open-conduit extension update SOURCE`** does the same for an installed name.
  A lower `kv_version` is refused, and the replaced release is kept for one rollback.
- **`open-conduit extension rollback NAME`** swaps the kept release back.
  If the newer release already migrated the KV layout, the daemon refuses the older one at start with `kv_downgrade`, because there is no automatic downgrade.
  Restore a [backup](../backup-bundles/) taken before the update.
- **`open-conduit extension remove NAME [--force]`** is refused while the config still uses the package's types, unless forced.
  It deletes the package and its kept release and never its durable state, so reinstalling the same or a newer release resumes from it.
  The KV and its recorded layout stay in the coordination store.
  `<state>/extensions/<name>` and the log stay on disk, and you can delete them after removal.
- **`open-conduit extension list`** shows the installed packages, what they provide, their permissions and publisher, the release kept for rollback and any problems.

Install, update and rollback print the [permissions](../extension-protocol/#permissions) the release declares, each with what it allows.

### Provenance

A package runs with the operator's privileges, and its playbooks are the instructions agents start their turns on.
So the operator says which packages may run, and the host enforces it at install and at every start.
Open Conduit runs no registry and doesn't decide whose packages are good.
`settings.extension_trust` in the config file ([reference](../../reference/config/#settingsextension_trust)) lists whom the operator trusts, and included fragments can't set it:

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

- **A publisher** is a Sigstore identity: the signing certificate's subject (exact, or `subject_regexp` matching all of it) and the OIDC issuer that vouched for it.
  `packages` limits what it is trusted for, so a publisher's stolen signing identity can't stand in for another package's.
- **A pin** admits one package's exact contents, whoever published them: the package tree's digest (`extension list` and `inspect` show it) or its release archive's SHA-256, which `--sha256` takes.
- **Install** admits a package a pin names, without fetching a signature, so a pinned install never depends on the signature's host.
  Otherwise it verifies the Sigstore bundle published beside the archive (`ARCHIVE.sigstore.json`, with a URL's query kept at the end, or what `--signature` names) over the archive's bytes, as a publisher trusted for the package.
  The certificate must chain to Sigstore's public-good root and its entry must be in the Rekor log, so install needs to reach `tuf-repo-cdn.sigstore.dev`.
  A directory carries no signature, so under a policy only a pin of its tree admits it.
  Anything else fails with `untrusted_package` and installs nothing.
- **The record.**
  Install always writes `.open-conduit-install.json` in the package directory, with or without a policy: the digests of the tree and the archive, where it came from and the identity that signed it, when a signature verified.
  A record a package ships itself is never copied.
- **Start** compares each installed package's tree with the record install made and with the current policy.
  It verifies no signature, so it needs no network.
  It refuses (`untrusted_package`) a package with no record, one that changed since install, and one whose recorded signer is no longer trusted.
  A refused package still replaces a bundled one of the same name.
- **With no policy**, neither install nor start refuses a package for who published it or for having no record.
  One changed since install is logged and shown by `extension list` and doctor, and still runs.
- **An unreadable or malformed policy** refuses every installed package rather than admit them unchecked.
  A problem elsewhere in the config doesn't drop the policy.
- **Which policy applies.**
  `extension install`, `update` and `list`, `config check` and offline doctor read the config file.
  The daemon reads the committed generation at start, or the file on a first start, so apply a change with `config apply` and restart serve.
  A [daemon policy](../config-management/#daemon-policy) can set `extension_trust` too, and at start a package must pass both.
- **Bundled packages** aren't subject to the policy, because the updater verifies the release's signature.
  An installed package that `open-conduit` itself serves is, because its playbooks are files in the package.
- **Doctor's `extension_trust` check** reports `untrusted_package` (fail) for a package the daemon refuses, `changed_package` (warn) for one changed without a policy, `unreadable_policy` (fail) when the policy can't be read, and `no_policy` (info) when none is set.

**What it doesn't prove.**
A process running as the daemon's user can rewrite a package and its record alike.
The check proves what was installed and that it was the publisher's, and can't show that nothing running as the operator changed it afterwards.
Only a kernel boundary closes that.

The release workflow `open-conduit extension new` writes signs each archive and uploads it with its bundle, and its README gives the `publishers` entry an operator adds.

### Upgrade procedure

1. Run `open-conduit extension certify NEW_DIR`.
2. If the new release raises `kv_version`, stop the daemon and run `open-conduit backup create DEST`.
3. Run `open-conduit extension update NEW_DIR`.
4. Restart the daemon.
   The new release migrates its KV as it is configured, and payloads it cannot read are skipped.
   There are no rolling upgrades.
5. Check `open-conduit doctor` (the `extensions` check).
   On trouble, run `open-conduit extension rollback NAME` and restart, or restore the backup if the new release migrated its KV.

### Removal procedure

1. Remove the config entries, bindings and routes that use the package, and confirm with `config check`.
2. Finish or cancel Work bound to the package's executor, because detached jobs keep running until they end.
   Then apply the config to the running daemon.
3. Run `open-conduit extension remove NAME` and restart the daemon.

## Daemon wiring

- **Packages start before the configuration opens**, so their validators check it.
  A conflicting set is refused as a whole.
- **The first `configure` carries an empty generation.**
  The real one follows once the configuration and ingress exist.
- **`configure` is sent again** on every config apply and every tunnel URL change.
  Ingress registrations are fixed for one daemon run, so a renamed source needs a restart.
- **Secrets reach a package only when it asks**, and only in a configured Scope: those its own entries select, those of a connection one of its entries names, or those a binding of one of its executors selects.
- **Tasks and checks.**
  A task runs at its interval, or when it [next asks to run](../extension-protocol/#when-a-task-next-runs).
  Deep doctor checks run under `--check-secrets`.
- **In-transaction calls** (`work_kind.trigger`, `recurrence.next` and `dependency.filter`) are bounded, [with fallbacks](../extension-protocol/#transactions-and-in-transaction-calls).
- **Offline commands start packages too.**
  `config check` starts a package only to validate, with no coordination store and a throwaway state directory, then stops it.
  `open-conduit init TYPE` starts one for the setup flow, also without a coordination store.

### Process environment

A package's process starts with a sanitised baseline only: `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `LANG`, `LC_*`, `TZ`, `TMPDIR` and `TERM`.
No credential or Open Conduit setting reaches it through its environment.
If a package needs one of the daemon's own variables, such as `SSH_AUTH_SOCK`, `DOCKER_HOST` or `NGROK_AUTHTOKEN`, the operator grants it by package name:

```json
"settings": { "extensions": { "ssh": { "pass_env": ["SSH_AUTH_SOCK"] } } }
```

- **What is refused.**
  `OS_*` and `OPEN_CONDUIT_*` names are `pass_env_reserved`, and a variable an `env:` secret reference names is `pass_env_secret`.
  An included folder's fragment can't grant one.
- **An unknown package name** is a `config check` warning and no error, so a config survives removing a package.
- **The grant reaches that package alone** and never a run.
  A binding's `pass_env` and its resource's are separate grants.
- **When it applies.**
  Every start takes the grant then current.
  A daemon start reads the committed generation, or the config file on a first start, `config check` and offline doctor read the config being checked, and a setup run reads the config file.
  A running package keeps the environment it started with.
  A change made with `config apply` reaches it at its next start: a serve restart, or its restart after a crash.
- **What the operator sees.**
  The `extension started` log line and the doctor `extensions` check name the variables granted, never their values, and those granted but not set.
  Doctor shows a grant changed since the package started as `extension_grant_pending`.

## Diagnostics

Every refusal and failure gets a stable code, a summary, a remedy and a link to the table below.
They appear in the daemon log, the `extensions` doctor check and the CLI, and never include config values or secrets.

A binding that requires a capability its executor does not declare is refused as `unsupported_capability` when the config is validated.
The host never calls a surface the package didn't declare, and refuses a call from one with `undeclared`.

## Troubleshooting

`extension check` gives the codes marked *check* before install.
The others come from install, start, `config check` or doctor.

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
| `store_failed` | The host's store failed, or was too slow, reading or recording the package's KV layout while it started | The package isn't at fault: run `open-conduit doctor`, and check the disk or database the daemon's state is on |
| `handshake_failed` | Exited or silent during `initialize`/`configure` | Read `<state>/logs/extensions/<name>.log`; only protocol on stdout, logs on stderr |
| `configure_refused` | Refused the config, or registered names outside its namespace | `config check` and the log |
| `binding_refused` | A route handler refuses the binding its route binds | Change the binding's executor, operations, grants or config to what the message asks, or route to another handler |
| `extension_unavailable` | Config couldn't be checked, because the package it belongs to isn't running or didn't answer. The config may be right | Read what `open-conduit doctor` says of the package, then check or apply the config again |
| `extension_failed` | Any other failure | Read `<state>/logs/extensions/<name>.log` |
| `extension_restarted` (warn) | The process crashed and was restarted in the last hour, or is about to be. The check gives the time | Read `<state>/logs/extensions/<name>.log` |
| `extension_check_failed` (warn) | A declared doctor check failed | The check's detail |

## Testing a package

Use `sdktest` for a handler's logic: it runs in milliseconds and needs nothing built.
Use `extensiontest` to see the package working in the daemon: configured, routed, run by an agent and shown to the operator.

### Unit tests: `sdktest`

[`protocol/sdk/sdktest`](https://github.com/open-conduit/open-conduit/blob/main/protocol/sdk/sdktest/sdktest.go) serves your extension on an in-memory host, and every call crosses the wire as it would in the daemon.

```go
h := sdktest.New(t, acme.Build(), sdktest.WithKV("acme.index", "a", []byte(`{"text":"hi"}`)))
got, err := sdktest.Call[acme.Note](ctx, h, "acme.lookup", acme.LookupRequest{ID: "a"})
```

- **It enforces what the daemon does** about undeclared methods, KV namespaces and versions, Scopes, leases and deduplication.
- **It doesn't enforce** causal depth and rate limits, and it doesn't serve timers, Work control, probes or `config.*`, which answer unsupported.
- **The clock is fixed** unless you pass one with `sdktest.WithClock` and advance it.

[`protocol/examples/notes`](https://github.com/open-conduit/open-conduit/blob/main/protocol/examples/notes/notes_test.go) is tested this way.

### Unit tests in TypeScript: `@open-conduit/sdk/testing`

`testHost(ext, options)` does the same for the TypeScript SDK.
It never reads a real clock, the network or the operator's config.

```ts
const host = await testHost(build(), { secrets: { s1: { token: "t0k" } } });
await host.configure([{ scope_id: "s1", type: "desk", config: { secret: "hush" } }]);
const { status } = await host.webhook("/desk/s1", { headers: { "X-Sig": sig }, body });
assert.equal(host.events()[0]?.event.type, "desk.ticket.opened");
```

- Close the host when the test ends (`t.after(() => host.close())`).
- A `TestClock` moves only when the test calls `advance` or `set`.
- Each kind of provider, executor and action has a matching test client, and the `check…` functions (`checkExecutor`, `checkResourceProvider`, `checkContainerProvider`, `checkActions` and the rest) hold it to the contract the Go conformance suites check.
- It doesn't enforce causal limits, and refuses a method it doesn't serve as unsupported.

[`protocol/examples/weather`](https://github.com/open-conduit/open-conduit/blob/main/protocol/examples/weather/src/weather.test.ts) is tested this way.

### Daemon tests: `extensiontest`

[`extensiontest`](https://github.com/open-conduit/open-conduit/blob/main/extensiontest/daemon.go) runs the package in the real daemon.
Pin the two commands it builds with `tool` directives in `go.mod`:

```
tool (
	github.com/open-conduit/open-conduit/cmd/open-conduit
	github.com/open-conduit/open-conduit/cmd/os
)
```

A test names the package, scripts the agent, starts a Work and checks what came back:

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

- **`Package(src)`** takes a built package directory or a Go main package, which it builds.
  `Package(".")` works from a repository's root when there is one main package under `cmd/`.
- **The generated Scope**, `test`, is made from the manifest:
  - an entry for each extension type, with config `{}` unless `Entry(type, config)` gives one;
  - a route for each route handler, and a `manual` route last;
  - a binding running the scripted agent, granted every operation the manifest declares plus `read_context`, `wait` and `declare_outcome`.
    `Grant(operations...)` adds more.

  A config that `config check` refuses fails the test, with each refusal, what to change and the generated config.
- **`Secret(name, value)`** adds a secret and selects it in every generated entry.
- **`d.Agent()`** is the scripted agent, and it needs no model.
  `Call` adds a toolbelt call to the turn, `Ends` ends it and `Turn` starts the next.
  Script it before starting the Work.
  A turn ends `completed`, `failed`, `handoff`, or `waiting` after a `wait` call.
- **`UseFakeClaude()`** runs a fake Claude Code on a `claude-code` binding instead, with the MCP toolbelt, inject and resume.
  Use it to keep a Work open without a wait, which fails a shell turn.
- **`Webhooks(fields)`** starts the webhook listener, and `d.WebhookURL()` is where it listens.
  Unless `fields` names an `addr`, the daemon picks the port each time it starts, so read the URL again after `d.Restart()`.
  A handler reads when the host received a request with `extension.WebhookReceivedAt`, and judges a sender's signed timestamp against that and not its own clock.
- **`d.Client()`** is the operator's client, to assert what an operator sees.
  `d.Restart()` kills the daemon and starts it again on the same state.
- **Closing** fails the test on a race report in the daemon's log, or on a process it started that is still running.
- **Builds are cached** under the user cache directory, or in `OPEN_CONDUIT_EXTENSIONTEST_CACHE`.

### A config of your own

When a test needs more than the generated Scope, such as connections or several Scopes, pass the whole config as `extensiontest.Options{Config: ..., Packages: []string{dir}}`.
There is then no generated agent.
Write one with `extensiontest.ScriptedShell(dir, turns...)` and name its `Path` as a `shell` binding's `config.argv` (with `requires.toolbelt` `cli`), or with `extensiontest.FakeClaude(dir, turns...)` and name its `Path` as a `claude-code` binding's `binary`.
Each Work needs a scripted agent of its own.

### Running a package while you build it: `open-conduit dev`

To watch a package work, run it against a throwaway daemon:

```sh
open-conduit dev ./weather --secret api_key=env:WEATHER_KEY --entry 'weather={"service":"http://127.0.0.1:8080"}'
```

`open-conduit dev [DIR]` builds and installs the package, and starts `serve` on the [generated Scope](#daemon-tests-extensiontest) with a `claude-code` binding running your own Claude Code.
Its state is a new directory under `/tmp`, never your own config or state.
It prints the web view's sign-in URL, the command that starts a Work, and where the state, config and log are.
`dev` serves the web view itself, on one address it holds from start to exit, so the URL keeps working through every restart of the daemon.

- **A config that `config check` would refuse** stops it from starting, with each refusal and the generated config.
- **On a change** in `DIR` it rebuilds the package and restarts the daemon on the same state.
  A build or config that fails is reported, and the running daemon is left as it was.
- **On Ctrl-C** it stops the daemon and anything it started, and removes the directory.
- **`--secret NAME=VALUE`** adds a secret and selects it in every generated entry.
  `NAME=env:VAR` reads it from the environment, so the value stays off the command line.
- **`--entry TYPE=JSON`** is the config of the generated entry for `TYPE`.
- **`--agent PATH`** is the Claude Code CLI to run, by default `claude` on `PATH`.
  It uses your own sign-in, and has only the toolbelt and no built-in tools.
- **`--web-addr ADDR`** picks where the web view listens.
  `dev` stops before it builds anything when it can't listen there.

## Certification

```sh
open-conduit extension certify DIR [--json] [--report FILE]
```

This starts the package as the daemon does, with a real store in a temporary directory and the package's own fixture, runs the criteria and prints or writes a report.
The exit status is 0 only when the package is certified.

**A package is certified when every applicable criterion passes.**

- It fails without fixture cases for any of these it declares: an ingress type, an executor, an executor's `resource_mode`, a resource type's `mode_default` or `sandbox`, or a sandbox, container, tunnel or verifier type.
- Missing route and operation cases are noted and don't fail it.

### Criteria

These are the criteria of version 8, which a report names:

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
| `ingress.sources` | ingress type whose config names its scope | Declared with `sources`; `validate sources` answers each fixture entry with exactly the sources `configure` declared, twice identically |
| `routes.decisions` | routes and cases | Each case decided deterministically as expected, with any Work display within its limits and http(s) links |
| `operations.cases` | operations | Each case's output or refusal code; an undeclared operation is refused |
| `executor.conformance` | executor | `conformance.CheckExecutor` |
| `executor.inject` | inject capability | `conformance.CheckInjectExecutor` |
| `executor.controls` | stop or forget | Served for an execution the package does not hold |
| `executor.resource_mode` | executor with `resource_mode` | Each executor mode case's `validate executor_mode` answer is the expected mode, twice identically |
| `resources.workspace` | resource type with `mode_default` or `sandbox` | Each resource case's `validate resource_mode` names the expected mode and `validate resource_sandbox` refuses exactly as expected, twice identically |
| `sandboxes.policy` | sandbox provider type | Each sandbox case's `validate sandbox` refuses exactly as expected, twice identically, with an accepted and a refused case for every type; `sandbox_provider.adopt` of a plan the provider never made is refused |
| `containers.policy` | container provider type | Each container case's `validate container` refuses exactly as expected, twice identically, with an accepted and a refused case for every type; `container_provider.inspect` never reports a container the provider never made as running, and `container_provider.list` for an execution it never saw lists nothing |
| `tunnels.policy` | tunnel provider type | Each tunnel case's `validate tunnel` refuses exactly as expected, twice identically, with an accepted and a refused case for every type |
| `verifiers.policy` | credential verifier type | Each verifier case's `validate verifier` refuses exactly as expected, twice identically, with an accepted and a refused case for every type, and under every accepted config `credential.verify` refuses the case's `refused_tokens` and a string that is no credential at all |
| `surfaces.served` | checks or tasks | Every check answers; every task is served, with a result the host can honour |

### Fixtures

`certification.json` holds either an inline `fixture` or a `command`.
The command prints the fixture as one JSON line and keeps serving, for example a fake service, until stdin closes.
`{tmp}` and `{state}` in the fixture are replaced with the run's temporary and state directories.

| Field | Holds |
| --- | --- |
| `entries`, `secrets`, `scopes` | What `configure` sends, the values of the secret names bound to it, and any extra Scopes |
| `ingress` | One case: source, delivery, canonical observation, and a one-shot family and delivery. A source whose families can all be re-derived leaves the one-shot family empty |
| `routes`, `operations` | Cases for route handlers and handler operations |
| `executor`, `inject` | One case each. The inject case names its ready and finish files |
| `resources` | A resource `type` and `config`, the `mode_default` it names, and whether a sandboxed executor requesting `mode` is refused it (`sandbox_refused`) |
| `executor_modes` | An `executor`, a binding `config` and the `mode` it requests |
| `sandboxes`, `containers`, `tunnels` | A `type`, a `config` and whether validation refuses it (`refused`) |
| `verifiers` | The same, with the `refused_tokens` an accepted config must refuse |

An ingress case may set `receive_time_varies`, for a package that stamps reconcile observations with its own clock.
The runner then compares observations without `received_at` and says so in the result.

### Reports

A report states the criteria version, the runner, the package's name, version and digest (SHA-256 of the whole package tree, as `settings.extension_trust` pins it), the protocol versions on both sides and the negotiated one, the host build, Go version and platform, every criterion's result, and the **limits** of what certification establishes:

- It checks protocol conformance and not safety: it is no sandbox and no review.
- Only the package's own fixture is exercised, against fakes.
- One host build, platform and protocol version are tested.
- Some surfaces have no criterion, among them webhooks, setup, resource acquisition, running a sandbox, container or tunnel, telemetry, actions and rendering, emit and wait operations, the in-transaction callbacks, and the size and overload limits.
  The report lists them.

## Provisional decisions for user review

21. Packages are directories under `<config dir>/extensions/<name>/`, read only at daemon start.
    Install, update, rollback and removal are offline CLI commands that take effect at the next serve; there is no hot load.
22. Install stages and renames atomically, keeps exactly one previous release for rollback, refuses a lower `kv_version`, and refuses names the host registers itself.
    A package installed under a bundled package's name replaces the bundled one ([bundled with the release](#bundled-with-the-release)).
23. Removal keeps durable state (KV, recorded layout, state directory, log) and is refused while the config uses the package, unless forced.
24. Compatibility is the protocol version (no host-version range), which changes only for a breaking change, with a policy of keeping the previous protocol version for at least one release after one.
    Additive surfaces (new methods and manifest fields) ship without a bump; a package that uses one is refused by an older host with `needs_newer_host`.
25. The SDK's final shape is `sdk.Extension` fields per surface, `sdk.Host`, `sdk.Store` (optimistic commits with preconditions on what was read; prefix ranges not protected) and `sdk.Artifacts`, plus `sdk.PackageCommand` for packaging.
    `sdk.New` and its registrations fill the same fields and derive the manifest from them; an operation's input struct gives its manifest `input` schema.
26. `secret.resolve` takes a `connection` field and `configure` entries carry `name` and `connection`, so a package reaches its connections' secrets without bootstrap glue (B05 scoping kept).
27. Packages start before the configuration opens.
    A package that fails to start leaves its types unregistered, so a config using them fails validation and the daemon refuses to start with the diagnostic.
28. Certification runs criteria version 8 (above) against the package's own fixture with `open-conduit extension certify`.
    The fixture format lives in `protocol`.
    A declared ingress type or executor requires a fixture case.
29. `receive_time_varies` relaxes only `received_at` equality for packages that stamp reconcile observations with their own clock.
30. The certification runner is production code in the `open-conduit` binary, so composition may depend on the public `conformance` checks (never `conformance/reference`); the boundary rule says so.
31. The Slack package requires source namespaces `slack` or `slack/…` (the subprocess namespacing rule).
32. Playbooks of installed packages are wired into agent executors as first-party ones are: the host writes every package's playbooks into the turn plugin.
