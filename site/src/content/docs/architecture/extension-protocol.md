---
title: "Extension subprocess protocol"
description: "How third-party extensions run as separate processes that speak JSON-RPC 2.0 over stdio: transport, manifest, lifecycle, runtime, trust model and schema evolution."
---

This page records decision B08: every extension runs as a separate process and speaks JSON-RPC 2.0 to the daemon over its stdin and stdout.
**The protocol is provisional**: it may still change, and the decisions it rests on are [listed for review](#provisional-decisions-for-user-review) at the end of this page.

The executable definition is package [`protocol`](https://github.com/open-conduit/open-conduit/blob/main/protocol/protocol.go): the [manifest](https://github.com/open-conduit/open-conduit/blob/main/protocol/manifest.go) and its validation, the [method catalogue](https://github.com/open-conduit/open-conduit/blob/main/protocol/methods.go) and the wire types ([`wire.go`](https://github.com/open-conduit/open-conduit/blob/main/protocol/wire.go), [`messages.go`](https://github.com/open-conduit/open-conduit/blob/main/protocol/messages.go)).
This page gives the rules an implementer in any language needs beyond those shapes.
Packaging, installation, the SDKs and certification are in [Extension packaging, SDK and certification](../extension-packaging/).

The protocol adds **no core primitive**.
Every method is an adapter over an existing public contract, or over a hook the daemon drives.
Every extension, first-party or not, runs as a package over it.

## Decision summary

| Question | Decision (provisional) |
| --- | --- |
| Transport | JSON-RPC 2.0 over the extension process's stdin/stdout, one JSON object per line, standard library only, symmetric (both sides send requests). Not go-plugin/gRPC. |
| Version | Integer protocol versions. `initialize` picks the highest common version. No common version is a deterministic refusal before any other call (`unsupported_protocol_version`). Version 1 is the first. A version changes only for a breaking change; additive methods and manifest fields ship in a release without one, and an older host refuses a manifest that uses them as needing a newer Open Conduit. |
| Manifest | `open-conduit-extension.json` beside the binary: name, own version, command, and `provides` (mechanical declarations only). Validated offline. The handshake must return the same manifest. |
| Capabilities | Executor labels are exactly the core's mechanical labels (`interrupt`, `inject`, `resume`, `workspace`, `toolbelt: none\|cli\|mcp\|sdk`, `sandbox`, `container`, `no_process` for an executor that runs no process the agent controls, which a scope that [requires isolation](../sandboxes/#requiring-isolation) accepts unconfined, and `on_demand` for one that can [start before its workspace is made](#resources-made-on-demand)), plus optional controls (`stop`, `forget`, `sweep`, `attach`, `container_attach`, `live`, `taken_in`, `account`, `interactive_launch`) that are methods, not suitability claims. Unknown fields are rejected, so a semantic label cannot be expressed. |
| Storage | Mandatory namespaced KV under the extension's name, always available and never negotiated (a `storage` field is rejected). A store larger than coordination state is an `external_stores` entry naming a connection type, so it is explicit in config. |
| Transactions | The host never holds a coordination transaction across an open-ended call. Four pure callbacks run inside a transaction (`recurrence.next`, `work_kind.trigger`, `dependency.filter`, `emit.commit`). They are bounded (250 ms) and may make no callback. KV writes from an extension are one atomic `kv.commit` with preconditions. |
| Process model | Extension processes are disposable. Durable state lives in host KV, executor recovery metadata or the extension's own state directory, so a crash or host restart means restart plus recover. The host never reattaches to an old process. |

## Methods

H→E methods are requests the host sends and the extension serves.
E→H methods are requests the extension sends and the host serves.
A manifest enables the methods of the surfaces it declares, and the host neither calls nor serves any other.
The last column names fields of the manifest's `provides`.

| Surface | H→E | E→H | Enabled by |
| --- | --- | --- | --- |
| Lifecycle | `initialize`, `configure`, `validate`, `shutdown` | | always |
| Cancellation | `$/cancel` | `$/cancel` | always |
| Ingress | `ingress.push`, `ingress.reconcile` | `ingress.deliver` | `extensions[].ingress` |
| Webhooks | `webhook.handle` | | `webhooks` |
| Delivery addresses | `address.list`, `address.reveal` | | `addresses` |
| Field choices | `choice.list` | | `extensions[].choices` |
| Routing | `route.match` | | `routes` |
| Route samples | `route.samples` | | `routes[].samples` |
| Work kinds | `work_kind.trigger` | `work.cancel` | `work_kinds` |
| Recurrences | `recurrence.next` | `timer.arm`, `timer.cancel` | `recurrences` |
| Operations | `operation.call` | | `operations` |
| Wait operations | `operation.wait` | `wait.progress`, `wait.target` | an operation of kind `wait` |
| Emit operations | `operation.emit`, `emit.commit` | | an operation of kind `emit`, and its `commit` |
| Gates | `operation.gate`, `work.admit` | `work.settle_hold` | `operation_gate`, `start_gate`, with their [permissions](#permissions) |
| Dependency filter | `dependency.filter` | | `dependency_filter` |
| Event rendering | `event.render` | `event.render_owned` | `render`; an executor for `event.render_owned` |
| Event descriptions | `event.describe` | | `describe_events` |
| Wait targets | `target.resolve` | | `targets` |
| Cross-scope authority | | `scope.authorize` | always |
| Container segments | `segment.ended` | | `segment_end` |
| Erased Work | `work.erased` | | `work_erased` |
| Executors | `executor.run`, `executor.wait`, `executor.recover`, `executor.resume`, `executor.interrupt`, `executor.inject` | `execution.persist_recovery`, `execution.answered` | `executors`, and the capability for `resume`, `interrupt` and `inject` |
| [Executor controls](#public-executor-controls) | `executor.stop`, `executor.forget`, `executor.sweep`, `executor.attach`, `executor.container_attach`, `executor.interactive_launch`, `executor.taken_in`, `executor.account`, `executor.live`, `executor.continuity`, `executor.clear_continuity` | `executor.known` (with `sweep`) | the control of that name |
| Workspaces for executors | | `resource.acquire`, `resource.lookup` | executor capability `workspace` |
| Confinement for executors | | `sandbox.plan`, `sandbox.adopt`, `container.launch`, `container.adopt`, `container.reattach` | executor capabilities `sandbox`, `container` |
| Entry sandboxes | | `sandbox.entry_plan` | `extensions[].sandbox` |
| Resource providers | `provider.acquire`, `provider.lookup`, `provider.reconcile`, `provider.refresh`, `provider.read`, `provider.sweep`, `provider.unsaved`, `provider.make`, `provider.reach`, `provider.remove` | `provider.owner_status`, `provider.step`, `site.run`, `site.store_run` | `resources`, with `refresh`, `read`, `sweep`, `unsaved` and `sites` for those methods, and `accesses` for the last three |
| Sandbox providers | `sandbox_provider.plan`, `sandbox_provider.adopt` | | `sandboxes` |
| Container providers | `container_provider.plan`, `.create`, `.signal`, `.stop`, `.inspect`, `.list`, `.remove` | | `containers` |
| Container provider options | `container_provider.forward`, `.deliver_forward`, `.place`, `.site_run`, `.store_run`, `.collect`, `.reattach` | | `containers[]` fields `forward`, `deliver_forward`, `place` (also `.site_run`), `store`, `collect`, `reattach` |
| Tunnels | `tunnel.run` | `tunnel.url` | `tunnels` |
| Backup destinations | `backup_destination.write`, `.abort`, `.list`, `.files`, `.read`; `.stored`, `.delete` | | `backup_destinations`; `prune` for the last two |
| Credential verifiers | `credential.verify` | | `verifiers` |
| Secret providers | `secret.serve`; `secret.store`, `secret.delete` | | `secret_schemes`; `writable` for the last two |
| KV | | `kv.get`, `kv.list`, `kv.commit` | always |
| State reads | | `state.work`, `.works`, `.executions`, `.execution`, `.event`, `.delivery`, `.events`, `.work_events`, `.scopes`, `.timers`, `.waits`, `.pending`, `.retry`, `.sequence` | always |
| Derived Events | | `event.accept` | `families` |
| Artifacts | | `artifact.create`, `.write`, `.commit`, `.abort`, `.read` | always |
| Secrets | | `secret.resolve`, `secret.unresolved` | always |
| Sign-ins | `signin.start`, `signin.complete`, `signin.list`, `signin.forget` | `secret.keep`, `secret.kept`, `secret.drop` | `sign_ins` |
| Tasks | `task.run` | `task.wake` | `tasks` |
| Telemetry export | `telemetry.export` | | `exporters` |
| Telemetry streams | `telemetry.metrics`, `telemetry.traces`, `telemetry.sink` | `telemetry.capture` | the permission of each name |
| Actions and requests | `work.actions`, `work.requests`, `work.act` | | `actions` |
| Acting for people | | `action.submit`, `action.list`, `request.list` | permission `action.submit` |
| Panels and annotations | `view.render`, `work.annotate` | | `panels`, `annotate` |
| Setup probes | `probe.serve` | `probe.list`, `probe.run` | `probes`; permission `probes` for the last two |
| Config host | `config.candidate` | `config.base`, `config.edit`, `config.validate`, `config.trace` | permission `config.read`, and `config_candidate` for the first |
| Doctor checks | `check.run` | | `checks` |
| Run environment | `run.environment` | | `run_environment` |
| Setup | `setup.run` | `setup.print`, `.prompt`, `.choose`, `.open_url`, `.store_secret`, `.look_path`, `.run_command` | `setup` |

### What does not cross the boundary

- **Core-record writes.**
  Accepting Events, writing Work, and leases, timers and waits never cross the boundary.
  They are reached only through `event.accept`, `timer.arm`, `work.cancel` and `wait.progress`, which apply the same causal limits and fencing as the host's own callers.
- **Other extensions.**
  An extension may depend on another only through Events, correlation keys and public state reads.
  It may read another's Event payloads from the log by their public schema.
- **The store and the host's clock.**
  An extension gets only its KV namespaces, scoped reads, its own clock, and `dry_run` in `configure`.

## Transport comparison

A [prototype](https://github.com/open-conduit/open-conduit/tree/main/prototypes/transport) ran one workload over JSON-RPC on stdio and over go-plugin with gRPC.
`make protocol-prototype` runs it again.

**Decision: JSON-RPC 2.0 over stdio.**

- It meets every semantic the shipped workloads need with no new dependency. go-plugin needs 14 modules, plus protoc and codegen for typed messages.
- It was faster on this workload.
- It is symmetric, which is essential: KV, state reads, artifacts, recovery metadata, resources, push and setup are all extension-to-host calls made while serving a host call.
- It is language-neutral without codegen.
  Any language with JSON and pipes will do.
- A session is human-readable lines, and can be replayed from a log.

go-plugin's real advantages are native cancellation and streaming, and built-in reattach.
Cancellation and acknowledged chunks are simple to do here, and this process model doesn't need reattach.

What would reverse the decision: a need for very high-throughput streaming, or a third-party ecosystem that standardises on go-plugin.

## Wire format

- **Framing.**
  UTF-8 JSON, one object per line (`\n`), at most 16 MiB (`MaxMessageBytes`).
  A longer line or invalid JSON is a protocol error that closes the connection.
- **stdout is the protocol.**
  Stray output on it corrupts the stream, so an extension, and any child process that inherits its stdout, must write diagnostics to stderr.
  The host captures stderr to a bounded log for each extension ([Loading](#loading)).
- **Messages.**
  JSON-RPC 2.0 requests (`id`, `method`, `params`), responses (`result` or `error`) and notifications (no `id`).
  Ids are unique per sender while in flight.
  Responses may arrive in any order.
- **Payloads.**
  Wire types are snake_case JSON.
  They mirror the management API's wire shapes where those exist.
  An Event payload's data is raw JSON.
  Byte fields (delivery bodies, artifact chunks) are base64.
- **Errors.**
  Transport errors use the JSON-RPC reserved codes: `-32700` parse, `-32601` method not found, `-32602` invalid params, `-32603` internal, `-32800` cancelled.
  Anything authored uses `-32000` with `data.code`, a stable `[a-z][a-z0-9_]*` code.
  The protocol's codes map one-to-one onto the public Go sentinel errors ([`errors.go`](https://github.com/open-conduit/open-conduit/blob/main/protocol/errors.go)).
  An operation handler's own code and message cross verbatim, with `data.own: true`, which says the code is the extension's even when the protocol has one of the same name.
  The SDKs set it for an `OperationError`; without it, a code in the table below has the meaning given there.
  Unauthored errors cross as `internal` with no detail; the detail stays in the side's own log.
  `data.panicked: true` on one says that the handler panicked, so asking again won't help: the host [gives up at once](../routing-lifecycle/#route-failures) on an Event whose route answers so.
  The Go SDK sets it. An `internal` error without it, such as anything a TypeScript handler throws, is retried.

| Code | Meaning |
| --- | --- |
| `invalid` | Malformed or refused params, result or config. A refusal of a config object may carry `data.diagnostics` ([config diagnostics](#config-diagnostics)). |
| `unsupported` | The capability isn't offered. |
| `unauthorized` | The authority, namespace or scope is refused. |
| `undeclared` | The family, operation, kind or permission isn't in the manifest. |
| `not_found` | No such item, or one the extension may not see. |
| `conflict` | A revision, KV precondition or lease fence failed. |
| `lease_lost` | The lease a `kv.commit` names is not held. |
| `causal_limit` | The causal chain is over its depth or rate bound. |
| `not_adoptable` | `executor.recover` found nothing to adopt. |
| `adoption_unavailable` | `executor.recover`, `executor.wait`, or a sandbox or container asked about the run, couldn't tell yet, with the reason. The attempt stays running and is recovered again. |
| `not_accepting` | `executor.inject` definitely didn't deliver the input. |
| `nothing_to_attach` | `executor.attach` has nothing yet. |
| `not_live` | `executor.live`: the attempt isn't running. |
| `no_continuity` | `executor.continuity`: nothing is kept for the Work. |
| `resource_setup_failed` | The resource exists and its setup failed. The resource is still returned. |
| `resource_not_found` | The owner has no such lease. |
| `resource_version` | The version to make a resource at no longer exists. Nothing was made. |
| `resource_exhausted` | Too little capacity to create a resource. The provider's message, which says what to free, crosses with it. |
| `service_unavailable` | A service the request depends on didn't answer, with the reason and `data.service`, its name. From `provider.acquire`, or any `container_provider` call a launch makes, the host [holds the Work](../execution-scheduling/#outages) until it does and spends no retry. The name is shown to people and tells the service from the provider's others. |
| `sandbox_denied` | A launch needs something outside the policy. The message names the need. |
| `sandbox_unavailable` | The sandbox or container can't run the launch, with the provider's reason. |
| `container_running` | A container of the execution is still running, with the reason. |
| `container_unconfirmed` | The container's state couldn't be confirmed, with the reason. |
| `container_failed` | A container provider couldn't signal, stop, inspect, list, remove or collect, with its reason for the operator. |
| `site_unavailable` | A command couldn't be run at a placement, with the reason. |
| `site_gone` | The placement's machine is gone for good, with the reason. It also counts as `site_unavailable`. |
| `no_capacity` | A container provider has no room now, with the reason and `data.reset_at` for when to ask again. The host holds the Work and spends no retry. `data.in_use` says the host's containers there are why, so the host asks again [as soon as it removes one](../execution-scheduling/#container-capacity). Leave it out for a reason a removal doesn't fix, such as a quota used up. For a cause worth telling the person who asked, `data.reason_code` is the provider's own word for it and `data.ends_at` when it ends, if known, however far off. The code is a lower-case word (then digits, `-` or `_` too, at most 64 characters); the host keeps no list of codes and ignores one of another form. Naming a code also says that the message is fit to show to that person, so a pool that is only busy names none. |
| `retry_after` | A retryable executor limit, with optional `data.reset_at`. It is the only code that crosses as a retry hint. Every other code is a plain refusal, so an executor's `not_adoptable` never delays its retry. |

The protocol also has its own codes: `unsupported_protocol_version`, `method_not_found`, `unreadable_schema`, `kv_downgrade`, `reentrant_call`, `overloaded`, `cancelled`, `shutting_down` and `internal`.

### Config diagnostics

An extension that refuses a config object it owns in `validate` (an entry's, a connection's, a route's, a binding's executor config, a resource's, sandbox's, container's, tunnel's or backup destination's, or a trusted issuer's) may say why.
It refuses with `invalid` and `data.diagnostics`, a list of `{path, code, message}`:

- `path` is the JSON pointer of the field within the object (`/jobs/1/cron`, empty for the object);
- `code` is a stable `[a-z][a-z0-9_]{0,63}` code (`invalid_cron`, `unknown_field`);
- `message` says what is wrong and what is allowed.
  It is shown to the operator, so it is fixed text that never quotes a configured value.

The host reports each one in `config validate`, `config check` and the management API's `details` at the field's full path in the document (`scopes/0/extensions/0/config/jobs/1/cron`), with the extension's code and message.
It passes at most 32 diagnostics and drops any with a malformed path or code, or a message that is empty, over 500 bytes or not printable.
A refusal without valid diagnostics is reported only as `invalid_config` at the object, because its message could quote a value.

**A rule you add later must not stop a daemon that already runs on a config it refuses.**
When only such rules refuse an object, answer `validate` with `later_refusals` (the same list) and the rest of the answer, in place of the error.
The host refuses a config being applied for them, and still loads one that was applied before, so keep treating that object as you did.
In the SDKs, mark the diagnostic: `AddLater` in Go, `later: true` in TypeScript.

The SDKs build these for you, with codes such as `unknown_field`, `invalid_type`, `malformed_config`, `invalid_value` and `missing_field`.

## Lifecycle

1. **Discovery.**
   The host reads `open-conduit-extension.json` from each extension directory ([Loading](#loading)) and validates it strictly and offline.
   `config check` without a daemon starts a package only when the config has an object of one of its types, for `validate` alone ([Doctor checks](#doctor-checks)).
   Conflicts with other registrations (names, types, operations, families) are refused atomically.
2. **Start.**
   The host runs `command` (its own executable for `open-conduit extension-run <name>`, [served by open-conduit itself](../extension-packaging/#served-by-open-conduit-itself)) with a sanitised environment (the B05 baseline and the variables the operator grants the package, no secrets), the protocol on stdin/stdout, and the extension's private state directory.
   The process is a child of the daemon, in its own process group.
3. **`initialize`.**
   The host sends `{protocol_versions, host: {name, version}, state_dir, executor_dirs}`, and what [resource](#resource-providers) and [container](#container-providers) providers need besides.
   `executor_dirs` maps each executor the package declares to the host's `<state>/executors/<name>`, the directory that executor keeps its runs in: the binding's sandbox and container guards accept launches only from runs under it.
   The extension returns `{protocol_version, manifest}`.
   The host refuses a manifest that differs from the file, or no common version.
   No other method is valid before `initialize` succeeds.
4. **`configure`.**
   The host sends the current generation's entries, connections (secret names only, never references), `public_url` and `dry_run`.
   It is sent again on every config apply and tunnel URL change, without a restart.
   - `disabled` lists the extension's entries in scopes that are configured but disabled.
     The extension starts nothing for them but keeps what it holds for them, such as armed timers.
   - Each entry carries the connection it names (`connection`) and the connections the bindings in its scope name (`binding_connections`), each when it is of one of the extension's declared connection types and the scope authorization grants it.
   - The params' own `binding_connections` list, for every enabled scope, entry or not, the connections of those types its bindings name (`scope_id`, `connections`), so an operation can act as a binding's connection in a scope that takes no events from the extension.
   - The extension returns the ingress sources and webhook paths it registers, under its own namespaces.
     A source's `poll_interval_seconds` is how often it asks to be reconciled on a host with no webhook listener; its `interval_seconds` and a `settings.reconcile_seconds` the operator set both win over it.
     The sources are the generation's: the host registers the new ones, takes a changed interval for those it has, and unregisters any an earlier result declared that this one doesn't.
     An entry the generation renamed or moved to another scope, keeping its namespace, takes the source over with its checkpoint at this boundary ([event ingress](../event-ingress/)).
   - A source the runtime refuses fails doctor's `extensions` check with its code and the fix.
   - A webhook path covers the paths beneath it, so `/schedule/<scope>/<entry>` serves `.../<job>/<token>`.
5. **Running.**
   The host calls the surfaces the manifest enables: routing, operations, executor and provider methods, and `task.run` at each declared interval or when the task [next asks to run](#when-a-task-next-runs).
   The extension calls the host's KV, state, artifact, secret, timer, event and resource methods, and `ingress.deliver` from its own receivers.
6. **Shutdown.**
   The host sends `shutdown`.
   The extension answers `shutting_down` to new requests, finishes or cancels in-flight work, and exits.
   Then the host closes stdin, sends SIGTERM after a grace period, and SIGKILL, to the process group.
   An extension must also exit when stdin reaches EOF, so a host crash never leaves an orphaned extension serving nobody.

An executor extension's *executions* are separate.
Its detached processes survive the extension and the daemon.
They are adopted through `executor.recover` with their recovery metadata, never by reattaching to the old extension process.

## Cancellation

Either side cancels an in-flight request with the `$/cancel {id}` notification.
The canceller returns at once and discards a late response.
The receiver cancels the handler and answers `-32800`, if it answers at all.
A `$/cancel` counts however closely it follows its request: one that arrives before the handler has started stops it from starting.
A call whose context has already ended is never sent.

Cancellation means "stop serving this request".
It never means "undo":

- cancelling `executor.wait` cancels observation only.
  The execution keeps running;
- `executor.interrupt` and `executor.stop` are the controls that act on a process;
- a cancelled `operation.call` may already have made its external write.
  A retry carries the same `request_id`, and the handler uses it to avoid making the write twice ([below](#operation-handlers-and-request-ids)).

The host cancels everything in flight when it stops.
An ingress page's provider call (a push or a reconcile page) runs under the runtime's page timeout, and its acceptance under the caller's context.
In-transaction methods run under [their own deadline](#transactions-and-in-transaction-calls).

## Flow control

- **Each chunk is acknowledged.**
  That is the backpressure for streams.
  An artifact is written in chunks of at most 256 KiB (`MaxChunkBytes`), each acknowledged before the next.
  `artifact.commit` returns the reference with its `sha256` digest, and an extension returns that reference unchanged in its result.
  When a result's reference has no digest, the host reads that content to its end, which the store verifies, and records the reference with its digest.
  A reference that names no stored content fails the result.
- **Reconcile is paged** by the runtime's item and byte limits.
- **A slow exporter never blocks scheduling.**
  Telemetry batches are requests with a deadline.
  A slow exporter fills the host pipeline's bounded buffer, and the host drops with accounting.
- **Concurrency is bounded without blocking the reader.**
  Each side serves at most 64 requests at once (`MaxInflight`).
  Over the bound it answers `overloaded` instead of pausing its reader, because the reader also delivers the responses that in-flight handlers' nested callbacks wait for, so pausing it deadlocks.
  An `overloaded` refusal means the request was not served, so the caller retries it with backoff.
- **Some calls are outside that bound.**
  The bound is on work an extension is doing, and doesn't cap running attempts, which the host bounds through its concurrency.
  `executor.wait` stays open for a whole attempt and takes no slot.
  `executor.stop`, `executor.forget`, `executor.interrupt` and `executor.recover` have 16 slots (`MaxControlInflight`) reserved on top of the bound, because they are how the host proves an attempt has ended.
  This applies on the extension's side only, so an extension can't use a lane on the host.
  If a launch is still refused after the host's retries, nothing ran: the Work is held for executor capacity without spending a retry.
- **A peer that stops reading** fills its pipe, and a write to it can't be taken back once begun.
  A caller still returns when its context ends, and so does every call queued behind it: a request not yet written is withdrawn and never served, and one partly written goes on in the background, followed by its `$/cancel`, once the peer reads again.
  The connection stays open, since a peer that is only slow would otherwise lose everything else in flight.
  A reader that has to refuse requests a peer sends without reading the answers stops reading it after 256 of them.
- **One message is at most 16 MiB.**
  Anything larger, such as a big transcript, is an artifact.
- **Webhook receipts.**
  `webhook.handle` carries the listener's receipt for the request: `received_at`, when it was received, and `forward_id`.
  Behind a [forwarder](../operator-setup/#behind-a-forwarder) the operator configured, `received_at` is when the forwarder first received the delivery and `forward_id` its delivery ID, both attested by a MAC the host verified before the call; the forwarder's own headers are removed.
  A handler judges a sender's signed timestamp against the receipt, not its own clock, and may make a delivery's identity from `forward_id` when the sender gives none, so a forwarder's retry is one delivery.
- **Delivery addresses.**
  An extension with `addresses` says where an outside service should send for each of its sources, so any client of the management API can show a person what to paste into that service.
  `address.list` names a registered source, its path under one of the package's `webhook_paths`, and the `senders` connected to it: absent when the package can't tell, empty when nobody is yet.
  The package gives the path only, and the host puts the listener's public address in front.
  A path that is enough to send to, because it ends in a token, is marked `secret` and left out of the list.
  The host asks `address.reveal` for that one path when an admin does (`POST /v1/addresses/{source}/reveal`), and the package resolves only that entry's secret to answer.
  The host drops an address that names another source or a path the package doesn't serve, and shows a secret one only once its audit record is written.
- **Field choices.**
  Some fields of an entry's config name things by the outside service's own IDs, such as a chat channel's.
  A package lists those fields in `extensions[].choices`, and answers `choice.list` with what one of them can name: each thing's `value` (what the field takes), its `name`, and whether it is `private`, shown only to some of the service's people.
  It asks the service each time, with the entry's own credential, so any client of the management API can offer a person the names ([how](../../reference/http-api/#what-a-field-can-name)) without a credential of its own.
  An answer holds at most 1,000, and one that leaves some out says `truncated`.
  When the service refuses or can't be reached, the package answers with an error of its own that says which, never an empty list.
  The host asks only about an entry in effect in an enabled scope, waits 20 seconds, and refuses a list with an invalid choice in it whole.
- **Webhook bodies.**
  The host reads a webhook request's body before `webhook.handle`, up to the limit the manifest declares (`webhook_max_bytes`) or 1 MiB when it declares none.
  A larger request never reaches the package: the host answers 413 with the limit and counts it.
  Doctor's `webhooks` check has the count at once.
  The log and the telemetry event `webhooks.body_too_large` have one report a minute at most for each webhook path the package registered: the extension, that path, the limit, how many were refused and, when a request said, the largest length.
  They never have the rest of a request's path, which may end in a token.
  No package may declare more than 10 MiB (`MaxWebhookBodyBytes`), which is what fits one message once encoded as base64, less 2 MiB for the headers and envelope.
  The bundled GitHub package declares that bound; GitHub itself sends up to 25 MiB, and a delivery over 10 MiB is refused until the message bound rises.
- **Webhooks the host drops.**
  When the host can't serve a webhook (too many are waiting, or the package stops, crashes or never answers), it scans the sources the webhook could have been for.
  A path named for a source (`/<source name>`), or beneath one, is taken to be for that source alone, so give a path that serves several sources another name.
- **Operation inputs.**
  A toolbelt operation call's input reaches its extension in one message, so the host reads at most 14 MiB (`MaxOperationInputBytes`) of a `POST /v1/toolbelt/call` body to an extension operation.
  Every other management mutation, and a built-in operation (whose input becomes an Event or a Work's context), takes 1 MiB.
  A file moves [by reference](#toolbelt-files), so its size is bounded by the host and by the service the operation sends it to.
  An input may still carry a file inline as `content_base64`, up to 10 MiB (`MaxOperationFileBytes`).
  That is how an operation whose input schema declares `content_base64` and no `file` is given a file, and the host refuses a larger one for it, naming the bound.

### Toolbelt files

A file moves between an agent and an operation by reference, never inline.
The host holds it as an artifact, and the call names it.

- **Sending.**
  The `os` client sends a `file_path`'s content to `POST /v1/toolbelt/files` on the execution's own socket, streamed into the artifact store under the execution's token, and the host answers a file: `{id, size, media_type, sha256, name}`.
  The client puts it in the call's input as `file`, in place of `file_path`.
  The host bounds one file at 1 GiB and refuses a larger one with `file_too_large`.
  Sending the same content under the same name again answers the same file, so a call retried with its `request_id` names the same input as the first.
- **The call.**
  The toolbelt accepts a call whose input names a `file` only when the calling execution holds it, and refuses any other as unauthorized before the operation runs: one it never sent, another execution's, or one with a forged ID.
  It hands the operation the file as the host stored it (its size, type and digest, under the name the call gave it) and tells the host serving the call which files the call names.
- **`artifact.read`.**
  `{artifact, offset, length}` reads up to `length` bytes (at most `MaxChunkBytes`) of a file the call the extension is serving names, only while it serves that call, answering `{chunk, eof}`.
  Anything else is refused as unauthorized: content no call names, a file once its call has ended, and every read through a call's name the extension invents.
  A ref that doesn't match the named file is refused as invalid.
  The store checks the content against its digest at its end, so the last chunk is answered only once that check passes.
- **Handing a file back.**
  An operation that hands the caller a file (`save_to`) writes it with `artifact.create`, `.write` and `.commit` and answers an `open-conduit.toolbelt.file.v1` output naming it as `file`.
  The host accepts only content the extension committed within the hour, each once, and records the file as one the execution holds.
  The `os` client reads it from `GET /v1/toolbelt/files/{id}` and writes it to `save_to`.
  An executor that calls the toolbelt itself reads it there too.
  An output that carries the content inline as `base64` is still saved.
- **Lifetime.**
  The record that an execution holds a file keeps its content from collection, however long the execution runs, waits or parks.
  The record goes once the execution has finished, and then the content is collected after the artifact grace period like any unattached artifact.
  A send that fails deletes its content at once, unless the store can't say whether the record was committed: the content then stays for the record that may name it, or for collection.
  Sending and reading a file are recorded as `toolbelt.called` (or `toolbelt.rejected`) with `toolbelt.operation` `put_file` and `open_file`.

## Transactions and in-transaction calls

The host never makes an open-ended call while it holds a coordination transaction.
A hung extension would otherwise stall every writer.
Core runs four pure callbacks inside a transaction:

- `recurrence.next`, in the transaction that fires and rearms the timer;
- `work_kind.trigger`, in the start transaction;
- `dependency.filter`, which keeps the in-transaction rules though the subscription scan asks it before its transaction opens, since a route trace asks it inside one;
- `emit.commit`, in the emission transaction.
  It needs the accepted Event's ID, sequence, root and depth, which exist only inside the transaction, and its records must join the emission atomically.

They are **bounded in-transaction methods**:

- They must be pure and deterministic.
  Each may be asked again when its transaction aborts transiently and runs again, so it must answer from its input alone.
  Keep an emission's commit answerable after its first call for the same reason.
- The host enforces a hard deadline of 250 ms (`InTransactionDeadlineMillis`) and doesn't wait for a restart.
- They may make no callback.
  The wire does not say which request a callback belongs to, so the host holds any callback from that extension until the in-transaction call ends.
  If the call was answered, it wasn't waiting on the callback, which is then served, so another handler of the same process that overlaps it is only delayed.
  If the call runs out its deadline with a callback held, both are refused with `reentrant_call`.
- A timeout or transport failure aborts that transaction with a retryable error, and the work stays pending.
  Two of the four have [fallbacks](#when-an-in-transaction-call-gets-no-answer) that cannot fail a transaction.

Extension KV writes are never interactive transactions:

- **Reads.**
  `kv.get` returns a value and a version (a digest of the value, or absent).
  It, `kv.list` and the `state.*` reads never wait for the host's writer or hold it.
- **Paged lists.**
  `kv.list` with `paged` answers a page of about 8 MiB of entries (`MaxKVPageBytes`), always at least one, and `next` when there are more, which the caller sends back as `after`.
  Each page is its own read, so a key written between two pages may or may not be listed; the versions a commit checks are what make a transaction safe.
  A caller that doesn't ask for pages gets every entry in one answer, refused as `invalid` when they pass the message bound.
  A host that predates pages ignores `paged` and answers the same way.
- **Commits.**
  `kv.commit` applies preconditions (`version` or `absent`) and puts and deletes as one atomic unit.
  A failed precondition is `conflict`, and the extension reads again and retries.
- **Leases.**
  A `kv.commit` batch may carry the attempt's `lease` (`execution_id`, `owner`, `epoch`), which the host checks in the batch's own transaction.
  One no longer held applies nothing and is `lease_lost`.
  A batch of only a lease asks whether it is held.
  A host that predates the field ignores it on a batch with writes, but refuses a batch of only a lease as empty.
  So ask before committing under a lease, and treat that refusal as `unsupported` rather than write unfenced.
  Both SDKs do.
- **Records of an Event.**
  `event.accept` takes the same checks and records, so an Event and its index records commit together.
- **Emissions.**
  A `kv.commit` batch may also carry `emissions`: Events of the extension's own families, each a root Event of the scope or one derived from `parent`.
  The host applies the checks, then accepts each Emission, then the writes, all in one transaction, and answers each Emission's accepted Event and whether it was new.
  A failed check or a refused Emission (undeclared family, foreign source, bad schema, a parent outside the scope) applies nothing.
  An Emission over its chain's causal bounds is refused alone (`refused: causal_limit`, recorded for the operator) and the rest commits.
  The emitted Event's ID is derived from its source and delivery ID (`protocol.EmittedEventID`), so the batch's own records can name it before it commits, and emitting it again is the same Event.
- **Opened items.**
  An operation that makes something other Work may come to own, such as an issue, a pull request or a thread, says so with `opened` in the `kv.commit` that records it: the item's `id` (the extension's own name for it), the `work_id` and `execution_id` it was made for, and the `keys` that Work would own it under.
  The host records it with the batch's writes and compares the keys with those of other Work, so `GET /v1/work/{id}/flow` and the web view's Flow tab can show that one Work led to another.
  A key that isn't known yet is left out, and declared under the same `id` once it is.
  The keys must be in the extension's source namespace, or the batch applies nothing.
  An item for Work the extension has nothing to do with is refused alone (`refused: unauthorized`) and the rest commits.
  The first to open an item keeps it.
  A host that predates the field ignores it on a batch with writes, and refuses a batch of only `opened` as empty.

### When an in-transaction call gets no answer

- **`dependency.filter`** that gets no answer (a timeout, a transport failure, an overloaded or restarting process) is an error, never "no match".
  The subscription stops before that Event and asks about it again on the next pass; a dependency such as a merge happens once, so passing the Event by would leave the wait parked for good.
  - Once a namespace's filter can't be reached in a pass, its other filtered subscriptions wait for the next pass, so an extension that isn't answering costs one deadline per pass rather than one per held subscription.
    The next pass starts with the subscriptions it held back.
  - Each held subscription records the Event, since when and how many passes asked.
    The daemon logs a `dependency_filter_unavailable` diagnostic with the Wait as its subject and the namespace, dependency and Event as its cause.
  - While the filter can't be reached, the subscription holds for as long as that lasts.
  - Only a failure the live extension itself returns about the Event (an `internal` error from its handler) counts towards a bound.
    After 20 such passes over an hour, the subscription passes the Event by as a non-match, records that and logs `dependency_filter_passed_by`, so an Event the filter always fails on can't hold the wait for good.
    Such a failure doesn't hold back the namespace's other subscriptions.
  - The extension's own refusal (`unreadable_schema`, `invalid`, `undeclared`, `method_not_found`), like a payload the manifest can't read, is a definite "no match".
- **`work_kind.trigger`** falls back to the runtime's documented first input.
- **`recurrence.next` and `emit.commit`** return errors and abort the transaction, which is retried.

## When a task next runs

A task's `task.run` result can hand its waiting back to the host.
An empty result keeps the declared `interval_seconds`.

| Field | Meaning |
| --- | --- |
| `next_run_at` | Nothing to do until this time. |
| `wake.families` | Run once after an Event of one of these types is accepted in a scope the package may read. |
| `wake.work` | Run when Work the package may read, or one of its attempts, changes. |
| `idle` | Nothing to do at any time: only `task.wake` or the host's own wakes below run it. Refused alongside `next_run_at`. |

- **The host keeps the wait.**
  It is stored with the position the run started from, so a restart keeps the time, and anything accepted during the run or while the daemon was stopped still wakes the task.
- **A task can't starve itself.**
  The host runs it within one hour (`protocol.MaxTaskSleep`) whatever it asked for, and no sooner than a second after its last run unless something wakes it.
  A failed run, or a result the host can't honour, returns the task to its interval.
  The bound only keeps a running daemon live: [quiescence](../timers-waits/#when-the-daemon-next-needs-to-be-awake) owes a stopped daemon the time the task asked for, and nothing for a task that asked only for a wake or said it is idle.
  A task with nothing timed to do answers `idle` rather than a time an hour out, or a stopped daemon is woken hourly for it.
- **`task.wake`** runs one of the package's own tasks on the next pass, for work it made that no Event or Work change shows (a queued delivery, a credential to revoke).
  A package holding state in memory calls it from `configure`, since a daemon restart keeps the wait but not the process.
- **The host also wakes sleeping tasks** when the configuration or tunnel URL changes, when a secret is changed through Open Conduit, and when the package's process restarts within a running daemon.
- **Authority.**
  A wake only watches what the package may already read: its configured scopes and its own Work kinds.

## Doctor checks

`check.run` takes `{check, deep, config}`.
`config` is a read-only view of the current configuration, so a check can judge how the configuration uses the extension.
It never carries secret values or reference text.
It holds:

- `dir`, the config file's directory, for relative paths;
- each enabled scope that uses the extension (an entry of its types, a route on its handlers, a binding granted its operations, naming its connections, or on its executors or resource providers), with that scope's routes, bindings and the extension's own entries.
  Each binding has its executor, that executor's toolbelt capability, granted operations, connection, resource provider and config;
- for a binding of one of the extension's own executors, also the binding's executor config, the secret names it selects, and in `grants` the config and secret names of a run that took each grant selecting a secret;
- the connections of its own types those name, config only;
- `webhooks`, whether the daemon has a webhook listener.

A route on one of its handlers has its `config`, and a route, binding or entry a scope takes from its parent as it is has `inherited`, so a check can report it once.

The result is `{ok, detail}` or, with `status` (`ok`, `info`, `warn`, `fail`), a full check: `status`, `code`, `detail` and `items`.
Without `status`, `ok` gives `ok`, and its absence `warn` with `extension_check_failed`.
An unknown status is `warn` with `extension_check_invalid`.
Either may add `data`, a `{schema, data}` for programs to read, under a schema of the extension's own.
The host never reads it: it goes as it is to anyone who may run doctor, so it must hold no secret.
Doctor lists each declared check under its own name: the check's name when it is the package's name or starts with `<package>_` or `<package>-`, else `<package>_<check>`.
The `extensions` check keeps the packages' own health (started, version, protocol, restarts).

**Offline validation.**
`config check`, offline doctor and the removal check have no daemon, so a package whose types the config uses is started for `validate` alone: no coordination store (KV, state and event methods refuse), a temporary state directory removed afterwards, an empty `configure` that reports the KV layout as current so nothing migrates, and a 15 s start timeout.
It is stopped once the document is checked.
Each object of a package that cannot start is refused as `extension_unavailable`, and one more diagnostic with that code names the package and says why.
Offline doctor also runs a check declared `offline`, through that same process, and only for a package an enabled scope uses.
A check declared `config` reads nothing but the view it is given.
`config check` runs it as well, and prints each of a `warn` result's `items` as a warning, which is how an extension says that a valid config can't do what it reads as.
The host asks the package rather than read a schema from the manifest, because validators check more than a schema can (secret names, cross-field rules, patterns that must compile).

## Crash and reconnect

A broken pipe or process exit fails every pending request with a transport error.
It is never a hang or an authored error.
The host restarts the process with backoff, then runs `initialize` and `configure` again.
It never retries a call the crash ended.
What a crash means depends on the call:

| In flight | Outcome |
| --- | --- |
| `webhook.handle` / `ingress.push` | Nothing accepted, so the delivery is not acknowledged (non-2xx). The service retries, and reconcile is the backstop. |
| `ingress.deliver` (receiver) | The extension acknowledges upstream only after the host's answer. A crash before that leaves the delivery unacknowledged, and the service redelivers. |
| `ingress.reconcile` | Partial scan: no absence is inferred and no checkpoint advances. The runtime retries the generation. |
| `route.match` | The routing pass fails and the Event stays pending. Routing is deterministic ([the display](#work-display-and-wait-descriptions) aside) and retried. |
| `route.samples` | That handler's samples are left out of the list, which the operator can ask for again. |
| `operation.call` / `.wait` / `.emit` | The toolbelt caller gets a retryable internal error. The retry carries the same `request_id`, which the handler must be idempotent on ([below](#operation-handlers-and-request-ids)). A declared wait or emission either committed or did not. |
| In-transaction method | The transaction aborts and is retried after restart. |
| `executor.*` | The extension's crash is not the execution's failure. After restart the host calls `executor.recover` with the persisted recovery metadata, as after a daemon restart. `not_adoptable` leads to `executor.stop`, confirmation that the attempt stopped, and retry policy; `adoption_unavailable` gives the attempt back to recovery, which asks again. Old per-execution tokens stay fenced by lease epoch. |
| `provider.*` | Acquisition is idempotent per owner and mode, and `provider.reconcile` repairs the rest. |
| `sandbox_provider.*` | Fails closed: the launch is refused as `sandbox_unavailable` and nothing runs, and an adoption is `adoption_unavailable`, so nothing is adopted until the package answers. A plan is pure, so the executor's next attempt plans again. |
| `container_provider.*` | Fails closed: a plan, create, forward or place is refused as `sandbox_unavailable` and nothing runs, and a site command that can't be run is `site_unavailable`; an inspect or list that fails is an error, never "gone" or an empty list, so the host confirms nothing stopped and removes nothing, and retries on its next pass. |
| `tunnel.run` | The run ends: the host clears the public URL, records the stop and starts the run again after a growing wait, once the package is back. A `tunnel.url` quoting a run the host no longer holds is refused (`conflict`). |
| `backup_destination.*` | The upload fails and nothing of it becomes visible. The host reports the destination and ships the newest bundle again after its retry delay; a fetch fails and publishes nothing. |
| `credential.verify` | Fails closed: the request is `401 unauthenticated`. A credential the host verified earlier stays accepted until its expiry, so a restart of the package costs only new sign-ins. |
| `secret.store`, `secret.delete` | The write fails: `PUT` or `DELETE /v1/secrets/{name}` answers `502 provider_refused` with the code `provider_failed` (`503 provider_unavailable` while the package is down), the host records no reference and falls back to no other store, and the operator writes again. |
| `secret.serve` | Fails closed: the consumer gets no value and its resolution fails `provider_failed` (`provider_unavailable` while the package is down), so the attempt does not start, the package's `secret.resolve` fails, or doctor reports the reference unresolved. Nothing falls back to another store. |
| `task.run`, `check.run`, `telemetry.export`, `telemetry.metrics`, `telemetry.traces` | Reported, and retried next pass. A dropped telemetry batch is accounted, a lost metrics collection is covered by the next, since its sums and histograms are cumulative, and a lost batch of spans is gone. |

If the *host* crashes, extensions see EOF and exit, and the new daemon starts them again.
Durable progress is all in host storage, recovery metadata or the extension's own state directory, so there is nothing to reattach to.

### Operation handlers and request IDs

**A handler of `operation.call` must be idempotent on the call's `request_id`.**

The host runs a handler outside any transaction, then commits its result under the request ID, and a retry with that ID replays the committed result without calling the handler.
A crash in between, after the handler's effect and before that commit, leaves no result, so the caller's retry runs the handler again.
The same happens when the call is cancelled in that window or the extension restarts mid-call.

A handler whose effect isn't naturally idempotent (posting a comment, opening an issue) derives an intent identity from the request ID and checks for it before acting.
The GitHub extension writes its intent ID into what it creates and looks for it first.
A call without a request ID has no replay at all, so a handler can't tell a retry from a new call.

## Authority and scoping

Process separation is [not sandboxing](#trust-model): an extension runs with the operator's user privileges.
What the host enforces is the protocol surface.
It applies scoping to every extension-to-host call from the identity it bound when it started the process.
The extension never supplies that identity.

- **Methods.**
  Only methods the manifest enables, which leaves out those whose [permission](#permissions) it does not declare.
  A host-to-extension method sent to the host is `method_not_found`.
- **Names.**
  Families, operations, kinds, recurrences, types, handlers, executors, providers and tasks are only names under the extension's own name.
- **KV.**
  Only the extension's own namespaces: its name, or `name.` + suffix.
  A `kv.commit` batch touching any foreign namespace applies nothing.
  The extension's KV layout version lives in the reserved `core.extensions` namespace, which no extension can address.
- **Source namespaces.**
  Its own name, or `name/` + suffix.
- **State reads.**
  Only scopes whose configuration uses the extension, and Work of its own declared kinds in any scope, so it can retire Work left where its entry was removed.
  In any other scope, only the Work whose operation call it is serving, while it serves it (`operation.call`, below), and a Work it is told was erased, while it answers (`work.erased`, below).
  A record outside them is `not_found`, so a read is never an existence oracle.
  Scope reads drop secret references.
  [State reads](#state-reads) has the shape of each.
- **`event.accept` and `kv.commit` Emissions.**
  - The scope must be configured.
    The family must be declared.
    The source must be the extension's (`name`, `name/*`).
    The payload must be its current schema version.
  - The host assigns causation, execution and the Event ID.
  - A derived Event's parent must be an accepted Event of the same scope.
  - Causal depth and per-minute limits are the runtime's, and records commit atomically with a newly added Event.
  - `event.accept` only derives.
    A root Event comes only from ingress or a `kv.commit` Emission with no parent, of one of the extension's own families in a configured scope.
    A root starts a new causal chain, so an extension that answers its own routed Events with roots can loop where a derived Event would hit the chain's bounds.
    The host does not detect that.
- **`timer.*` and `work.cancel`.**
  Only declared recurrences and the extension's own families in configured scopes.
  `work.cancel` reaches Work of its own declared kinds, wherever it is.
  Cancellation keys are prefixed with the extension name.
- **`webhook.handle`.**
  The package verifies the request, then delivers it, and answers 2xx only after durable acceptance.
- **`ingress.deliver`.**
  Only sources the last `configure` registered.
  The answer comes after durable acceptance.
  It gives the accepted Events and, in `added`, whether this delivery added each one (false for one already accepted with the same source and delivery ID), as `event.accept` does.
- **`operation.call`.**
  The extension receives the validated authority, never the bearer token.
  Only an executor receives the execution's toolbelt endpoint and token, in `executor.run`.
  - A binding can be granted an operation in a scope that doesn't otherwise use the extension.
    While the extension serves such a call (or an `operation.wait` or `operation.emit`), and no longer, it may read the calling Work: `state.work`, `.executions`, `.execution`, `.waits`, `.pending`, `.retry` and `.work_events` of it, and `.event` and `.delivery` of an Event of it.
    It may also ask `scope.authorize` from that scope.
    Every other request about the scope is refused: its other Work, emitting Events, timers, actions, secrets.
  - Its `connection` is the connection the calling Execution's binding names (empty when it names none), so an operation can act as it: its config arrives in `configure` and its secrets through `secret.resolve`.
  - Its `resource` is the workspace resource the binding declares (`provider` and `config`, absent for none), pinned with the attempt and passed on unread, so an extension that knows the provider can tell what the binding works on from config rather than from the prompt.
    Its `snapshot` is the version of that resource the Work is at when the call is made, as the provider named it, and is absent while there is none.
    An operation that reads the resource reads that version unless its caller names another ([B12](../resource-access/#snapshots)).
    Its `line` is what the Work's own changes go on, as the provider named it (the branch of a git workspace), so an operation that acts on them needn't guess. It is absent while there is none.
- **Entry operations.**
  Named `<name>.<entry>.<operation>`, in the extension's own namespace, served only in the scopes where the entry that declares them is in effect, and called with that entry as the caller's scope configures it ([entry operations](#entry-operations)).
- **`artifact.read`.**
  Only a file a toolbelt call the extension is serving names, while it serves it ([toolbelt files](#toolbelt-files)).
  The authority comes from the toolbelt's check of the call, never from anything the extension sends.
  An operation's file result is accepted only for content the extension committed itself.
- **`secret.resolve` with a `connection`.**
  Only in configured scopes, and only a connection the scope authorization grants, of one of the extension's declared connection types, that is one of:
  - named by one of the extension's entries in the scope;
  - named by one of the scope's bindings as its own `connection`, for an extension with an entry in the scope or one that serves toolbelt operations;
  - named by a binding's container config (`container.config.connection`), when the binding's container provider is one the extension declares.
    A package that provides only containers resolves only what its containers name;
  - granted to a running probe (`probe_grant`, see [permissions](#permissions)).

  Any other connection is refused.
  Without a connection, only the names bound to the extension's entries resolve.
- **`secret.resolve` with `delivery`** (and neither a `binding` nor a `probe_grant`).
  The package sets it to look up the secret it checks a webhook delivery's signature or token against, and nothing else (`extension.WithDeliveryCheck` in the Go SDK, `deliverySecrets` in the TypeScript one).
  The host may then answer with what it resolved [up to a minute ago](../config-management/#resolving), so a delivery costs no keychain lookup or command.
  Refuse a request that carries no signature before looking anything up.
- **`secret.resolve` with a `binding`** (and no `connection`).
  Only the names a binding in an enabled scope selects, and only when the binding's executor is one the extension declares: what each of its runs is given, for the executor's doctor check of the binding's credential ([doctor](../observability-history/#doctor)).
  Another executor's binding, an unselected name or a disabled scope is refused.
  A check's view carries a binding's selected names and executor `config` only to the extension whose executor it names.
- **`secret.unresolved`.**
  `{scope_id, binding, grants}` answers `{secrets: [{name, code}]}`: the secrets the binding selects for its runs, with the named grants it offers applied, that don't resolve now, resolved as an attempt's start would.
  A name with no reference is `unknown_secret`, and a reference whose value is gone carries its resolution's safe code.
  Only names and codes cross, never a value or reference text.
  It is allowed only for a binding in an enabled, configured scope that a route of that scope binds to one of the extension's own route handlers.
  Another binding, a grant the binding doesn't offer or a disabled scope is refused.
  An extension that starts Work on its route's binding uses it to say which secret to store before it offers a start that couldn't run.
- **`execution.persist_recovery`, `execution.answered`, `resource.*`, `sandbox.*` and `container.*`.**
  Only through a run the host opened for this process ([executors across restarts](#executors-across-extension-restarts)).
  - `sandbox.entry_plan` is the exception: it plans with the sandbox of the package's own entry in a scope that uses it.
  - `sandbox.*` and `container.*` work only for a run whose binding has a sandbox or container.
    The binding's provider plans every launch the package asks for and the host's guard checks it, so a package can't widen its confinement.
  - Launching through the plan is the executor's job.
    The host can't see a process the package starts on its own, so the sandbox or container confines the commands of an executor you trust to use it.
- **`wait.progress`.**
  Only the owner of the Work's active Wait ([wait progress](#work-display-and-wait-descriptions)).
- **`target.resolve` and `wait.target`.**
  Only in the extension's own scopes.
  A resolved target's Event types must be the resolving package's own families.
- **`scope.authorize`.**
  Whether one of the extension's own scopes, or the scope of an operation call it is serving, may read (`authorization.read_scopes`) or file in (`authorization.file_scopes`) another, answered `{allowed, reason}`.
- **`telemetry.capture`, `probe.*` and `config.*`.**
  Only with the [permission](#permissions) that gates them.

### State reads

- **`state.sequence`** answers `{sequence}`, the latest accepted Event's sequence in the whole log: a cursor for `state.events`.
  It says nothing of what is in the log.
- **Pages of Events and Work.**
  With `paged`, `state.events` and `state.work_events` answer `{events, next}` and `state.works` answers `{works, next}`.
  A page stops at `limit`, at 1000 rows or at about 8 MiB (`MaxStatePageBytes`), whichever comes first, and always holds at least one row when there is one.
  `next` is there whenever there may be more: send it back as `after`, or as `cursor` to `state.works`. Without it, the page is the last, however short or long it is.
  Without `paged`, the answer is an array of the rows, short of its limit only at the end, and refused as `invalid` when they pass the message bound.
  A host that predates these pages answers that array whatever it is asked, so go on after a full one.
- **`state.events`** filters by scope before it applies its limit, so the Events of other scopes never make a page short.
  Each event that it and `state.event` return carries `scope_id`, the scope it was accepted into.
  `correlation` (`{source, external_id}`), `type` and `scopes` narrow it to the Events carrying that key, of that type and accepted into one of those scopes, at the cost of those rather than of the log.
  `source` narrows any of these to the Events whose own source it is, and the host sends no others.
  A scope that isn't the extension's own selects nothing.
  A host that predates a field ignores it and sends more, so keep only what you asked for.
- **`state.work_events`** (`id` the Work, with `after` and `limit` as for `state.events`) is one Work's Events, those naming it and those routed to it, filtered by scope the same way.
  A Work outside the extension's scopes, or none, reads as an empty page, never not found.
  Of Work of its own kinds outside them, it reads only `core.work.source_moved`, which says the host ended the Work because the source it came from [moved to another scope](../event-ingress/#registration-canonical-identities-and-push).
  The entry that has the source now can then say so where the Work's item is.
- **`state.works`** is a query.
  `states`, `scope_id`, `kind`, `parent_id`, `sources`, `executor` and `updated_since` select Work.
  `order` (`created`, `-created`, `updated`, `-updated`), `cursor` (`{at, id}`, the last Work's position in that order) and `limit` (at most 1000; none asks for every Work selected, or with `paged` for as many as a page holds) page it.
  `correlation` (`{source, external_id}`) reads the one Work owning that key, and `key_prefix` (the same shape) the Work owning a key of that source that begins with that external ID.
  A host that predates a field ignores it and lists more, so keep only what your query matches.
- **`state.executions`** (`id` the Work) with `paged` answers `{executions, next}`: the Work's attempts by number, those after the one numbered `after`, in `order` (`attempt`, or `-attempt` for the latest first), at most `limit` of them.
  A Work that runs on a schedule has an attempt for every run it ever had, so ask only for those you need.
  `next` is there only when the page stopped short of what you asked for, at 1000 attempts or about 8 MiB; send it back as `after`.
  Without `paged`, the answer is an array of every attempt, refused as `invalid` when they pass the message bound.
  A host that predates pages answers that array whatever it is asked, so keep only the attempts you asked for.
- **`state.execution`** (`id` the attempt) and **`state.delivery`** (`source`, `delivery_id`) read one attempt and one Event.
  An attempt of Work outside the extension's reach, or an Event of another scope, is not found.
- **`state.waits`** is a Work's Waits, in the extension's scopes.
- **`state.pending`** is the input for a Work, in the extension's scopes or of its own kinds, that no attempt of it has read yet: what is queued for it, oldest first, then accepted Events not routed yet that would go to it (`unrouted`).
  Each has `event_id`, `sequence`, `type`, `binding` and `unrouted`.
  Ready Work with none pending has read everything; ready Work with some is about to start on it, which the Work's state alone can't tell apart.
- **`state.retry`** is what the runtime will do about a Work's latest failed attempt, for a Work in the extension's scopes or of its own kinds: `execution_id`, `failures`, `blocked`, `exhausted` and `eligible_at`, or `null` when its latest attempt didn't fail.
- **`state.hold`** is what keeps a Work from starting though it has input, for a Work in the extension's scopes or of its own kinds, or `null` when nothing does.
  `kind` is what placed it (`usage_limit`, `outage`, `secret`, `budget`, `gate`, `admission`, `capacity`, or none for a person's), with `reason` and `at`.
  `until` is when the Work is tried by itself (for an outage, when one of the Work held for it is, and past while one is trying), and `resets_at` a usage limit's reset, or when the cause of a capacity refusal ends, when the provider gave one.
  For a capacity refusal that named a code, `reason_code` is that code and `detail` the provider's message, which is fit to show to the person who asked.
  For an outage they are `provider_unavailable` and which service isn't answering, and for a secret that isn't stored yet, `secret_unavailable` and which one, by its name in the config.
  For the budget of the person who asked for the Work, they are `person_budget` and the limit (`50 usd per month`), with `resets_at` when its count starts again; the hold stays on after that until somebody releases it.
  `reason` is for an operator.
- **`state.start_delay`** is why ready Work that nothing holds hasn't started, for a Work in the extension's scopes or of its own kinds, or `null` when nothing is known to keep it back.
  `code` is the host's own code for what kept its last start back, such as those under [Waiting for a slot](../execution-scheduling/#waiting-for-a-slot), or `scope_inactive`.
  `queued` says it only waits its turn and starts by itself once there is room; without it, something else has to change first.
- **Archived Events.**
  Once a daemon has an [event archive](../domain-storage/#event-archive), `state.event`, `state.events`, `state.delivery` and `state.work_events` answer archived Events too, whole and under the same scope limits, and a cursor pages across the live log and the archive without a gap.
  They are slower over archived ranges.

## Permissions

Some host services reach beyond an extension's own surfaces: they show it other scopes' activity or let it run things on the machine.
A manifest asks for each in `permissions`, and the operator sees them at install and in `open-conduit extension list` and `inspect`.
The host neither serves nor calls a method a permission gates unless the manifest declares it; an undeclared call is `undeclared`.
An unknown permission is refused as needing a newer Open Conduit, as an unknown field is.

| Permission | Methods | What it allows |
| --- | --- | --- |
| `telemetry.sink` | `telemetry.sink` (H→E) | Receives every named telemetry event the host records, from every scope, with the scope as `scope_id`. It sees the whole machine's activity. |
| `telemetry.metrics` | `telemetry.metrics` (H→E) | Receives each collection of the host's meter, on an interval, while the package runs. The numbers cover every scope and carry no identifiers ([exporting metrics](../observability-history/)). |
| `telemetry.traces` | `telemetry.traces` (H→E) | Receives each batch of the host's finished spans, one for each lifecycle record, while the package runs. They cover every scope and carry its identifiers ([exporting traces](../observability-history/)). |
| `telemetry.capture` | `telemetry.capture` (E→H) | Records a named telemetry event for one of its configured scopes, or for the machine (`scope_id` empty). The name is at most 128 bytes, the properties at most 64 KiB and never carry `scope`. Every sink receives it. |
| `probes` | `probe.list`, `probe.run` (E→H) | Lists and runs the read-only [setup probes](#setup-probes) the host, its extensions and its executors offer. `open-conduit.runs` shows it how recent runs ended in every scope, and `github.repository` the languages and top-level file names of every repository that has a `github` entry. |
| `config.read` | `config.base`, `config.edit`, `config.validate`, `config.trace` (E→H), and `config.candidate` (H→E, with manifest `config_candidate`) | Reads the whole configuration and builds candidates of it, which it validates and traces routes against, and offers them for the operator's review. It never applies one, and never receives reference text: see [the config host](#the-config-host). |
| `work.start_gate` | `work.admit` (H→E, with manifest `start_gate`), `work.settle_hold` (E→H) | Is asked before the first attempt of any Work in a scope the package is configured for starts, and may hold it ([gates](#gates)). |
| `operation.gate` | `operation.gate` (H→E, with manifest `operation_gate`) | Is asked about every call of another extension's toolbelt operation in a scope the package is configured for, with the call's input and authority, and may park or refuse it ([gates](#gates)). Calls in other scopes never reach it. |
| `action.submit` | `action.submit`, `action.list`, `request.list` (E→H) | Invokes an action for a person the package identified on its own surface, and lists the actions and requests every provider offers there ([acting for people](#acting-for-people)). |

Packages are not sandboxed (see the [trust model](#trust-model)), so a permission is the operator's consent and a guard against accidental leaks, not a security boundary.
It is enforced as though it were one, because it becomes one if packages are ever sandboxed.

### Setup probes

Probes are named in full, as `<name>.<probe>` for an extension's own (manifest `probes`).

- The host checks the arguments of `probe.run` against the probe's declaration, refusing a missing required one or an undeclared one as `invalid` with every argument the probe takes, and bounds the run to 30 seconds.
- An argument declared `connection: true` names a connection.
  The caller passes `scope_id`, a scope it is configured in, and the host runs the probe only if that enabled scope's `authorization.connections` grants the connection and it is of a type the probe's owner declares.
  `probe.serve` then carries the connection, without reference text, and a `grant` that lets the owner's `secret.resolve` (`probe_grant`) read that connection's secrets until the run ends.
- A probe declared `secrets: true` takes secrets that no entry or connection holds yet, which its arguments refer to by name.
  Only an operator can give one, as a reference, with `POST /v1/probes/{probe}` or `open-conduit extension probe`, both of which need `admin`.
  `probe.run` can't, because the agent it runs for also chooses where the probe would send them.
  `probe.serve` then carries their names in `secrets`, and a `grant` that lets `secret.resolve` (`probe_grant`, with no `connection`) read them until the run ends.
- A probe that fails answers its reason in `error`, cut to 300 bytes, and in `code` what kind of failure it is: `invalid_input`, `needs_input` (it needed an answer it can't ask for), `timeout`, `failed` or a code of the probe's own.
  `probe.serve` answers the same `code`, and none means `failed`.

### Sign-ins

A person can sign in to an outside service in their browser for an extension to act with.
The manifest names each kind under `sign_ins`, with its arguments, and in full it is `<name>.<kind>`, such as `mcp.server`.

- **The caller owns the browser.**
  An operator with `admin` starts one through [the management API](../../reference/http-api/#sign-in-to-a-service) with the address to come back to.
  `signin.start` answers the page to send the person to and the `state` that will come back with them, and `signin.complete` takes the query the browser returned with.
  The CLI does this from a loopback address, and a web application from its own.
- **What it gives is a secret the extension keeps.**
  `secret.keep` stores or replaces a value in the daemon's secret store, `secret.kept` reads it as it is now, and `secret.drop` removes it.
  A config reads it as `stored:NAME`, so `secret_refs` and `secret_names` say who may use it.
- **A kept name is the extension's alone.**
  The host refuses it a name already stored, and refuses any other extension the read, the replacement and the removal.
  An operator can remove one but not write it.
- **`signin.list`** answers from the extension's own records: each sign-in's name, service and state (`pending`, `signed_in` or `ended`), and who signed in and when.
- **An extension that keeps a secret stays running**, whether or not the config uses it, so it can look after the sign-in and revoke it when it is no longer wanted.

### Gates

- **`work.admit`** carries the Work, its binding and its first input, and may answer `{hold?: {reason}}`.
  An error refuses the start for now.
- **`work.settle_hold`** `{work_id, admit, reason, key}` settles only a hold the package placed, idempotent per key (a key reused for another Work is `conflict`).
  It answers `not_found` for a Work the package's gate doesn't hold, never held or already settled under another key.
  `admit` lets the next start through once, and otherwise the Work is cancelled ([start gates](../execution-scheduling/#start-gates)).
- **`operation.gate`** carries `{operation, owner, authority, input, capability?, wants?}`, where `capability` names the capability a client made the call for and `wants` is the operation's own sentence for a person.
  It answers `{wait?}`: no wait lets the call through, and an error refuses it.
  A gate that times out, crashes or fails with anything but an operation error refuses with `gate_failed`, so the host fails closed ([toolbelt gates](../toolbelt-management/#gates)).

### Acting for people

- **`action.submit`** `{scope_id, work_id?, provider?, action, input?, caller, key}`, in one of the package's configured scopes, answers `{event, added, message?}`.
  The caller is always `<package name>:<caller>`, and the action's provider decides whether that caller may act ([operator controls](../operator-setup/#operator-controls)).
- **`action.list`** `{scope_id, work_id?}` answers `{actions: [{provider, id, label, prompt?, choices?, detail?, awaited?}]}`.
  `detail` is what a person is deciding, and `awaited` says the Work waits for a person to take the action.
  An action that asks for a secret is left out, because a surface acting for people has nowhere private to take the value.
- **`request.list`** `{scope_id, work_id}` lists the requests every provider reports on that Work: `{requests: [{provider, id, label, detail?, action?, responders?, state, by?, settled_at?, wording?}]}`.
  - `state` is `open`, `answered`, `refused`, `expired` or `withdrawn`.
  - `responders` is who may answer it now, each `kind` or `kind:id`, the caller forms `action.submit` gives.
  - `by` is who settled it and `settled_at` when.
  - `wording` is the request in a person's words, in parts a surface lays out itself: `{wants?, question?, fields?: [{name, value}], input?, note?, choices?: [{choice, label?, tone?, confirm?}]}`.
    `wants` is what an approval's asker wants to do, `input` the whole input when a value is nested, and `tone` `affirm` or `danger`.
    A request without wording reads as its label and detail.
  - A package that doesn't answer `work.requests` reports none.

### The config host

The config host lets an extension propose configuration for the operator to apply, as the setup extension does.

- **The host keeps the text.**
  `config.base` answers the committed generation and hash, the scopes from included folders, and a handle on the config file's text.
  The text it answers is a copy with every `secret_refs` value replaced by `[redacted]` (an unset `false` stays).
  The real text stays with the host, behind the handle.
- **Edits go against a handle.**
  `config.edit {handle, op, pointer, value?}` makes one edit (`add`, `replace`, `remove`, as in RFC 6902; array elements by `id` or `name`) to the text behind the handle.
  `add` adds or replaces an object member, and into an array it inserts before the element at a numeric index, appending at the array's length or `-`; it never overwrites an element, so it refuses one named by `id` or `name` (that is `replace`).
  The host holds the result as a new candidate and answers its handle, its redacted text, and the value the edit replaced (none for an insert), also redacted.
  A value may set a new reference; it is redacted in everything the host answers back.
  The pointer is at most 512 bytes and the value at most 64 KiB.
- **Validate and trace a handle.**
  `config.validate {handle}` runs the validation of `POST /config/validate` and answers the candidate hash or the diagnostics.
  `config.trace {handle, scope, sample?}` runs a route trace against the candidate and writes nothing; without a sample it lists the scope's samples, and a trace that can't run answers its fixed reason in `error`.
  Neither reads a folder the active config doesn't have, because the host can't tell who asked the package.
  The result leaves that include out, and the folder is read and checked when an admin reviews and applies the candidate.
  Until it is applied, such a candidate's hash is never the active configuration's.
- **Handles are the host's.**
  They are random, the same text keeps its handle while it is held, and the host holds the 256 most recently used.
  A handle it no longer holds (after a restart, or long unused) is `not_found`: read the base again.
- **Never apply.**
  Nothing on the wire applies a configuration.
  An extension whose Work proposes one answers `config.candidate {work}`: every change with its title, state, reason, edits (each a pointer with its redacted before and after), problems and the IDs of its own actions that approve and reject it, and, once the approved changes make a candidate, its handle and the hash `config.validate` gave.
  `GET /work/{id}/config-candidate`, an operator-class read, serves the changes, and to an admin the text behind the handle; core draws the review, and only an admin applies it with `POST /config/apply`.
- **A change is what the operator decides as one thing**: one edit (`op`, `pointer`, `before`, `after`), or several made together (`edits`), approved or rejected whole.
  A package with changes of several edits declares `candidate_edits`, so a host too old to draw them refuses the package instead of offering Approve on edits it hides, and the host refuses such a candidate from a package without it.
  An operator's approval stays the extension's action, a `core.action` Event that the host records.

### Pages

An extension may contribute pages to the web view: manifest `pages`, at most four, each `{id, title, summary?, entry, work_kind, start, compose?, route?}`.
The ID is the page's path (`/pages/<id>`) and follows the identifier rule.
`entry`, `work_kind` and `route` name the package's own extension type, Work kind and route handler, and the page needs `actions`.
Core draws the page with no extension code and no markup from the package:

- **With no session open:** the `start` action on a scope with the entry, and as checkboxes the grants the binding of the scope's first `route` offers, each one turned on added to the start input as `+name`.
  When the action takes an opening message, the message box is the start screen, and the choice (its first preselected) and the grants are folded away beneath it.
  Above it stand the panels the entry (or the declaring package) shows on those scopes, so a package can say why it offers no `start` now, such as a secret to store first.
- **With a session open** (Work of `work_kind` in such a scope): the Work's panels.
  The first section with `messages` is the conversation (`{from: operator|participant|note, by?, label?, text, at?, choices?, chosen?}`, a participant's text read as Markdown; `agent`, the old name for `participant`, is still accepted), and the rest stand beside it.
  - `by` is the `actor` of the Event behind a message: who wrote it, or did what a note says.
    Core shows that person "You" and everyone else their name, so the text itself never says "you" ("Approved c1").
  - One message box sends the first of `compose` the entry offers on the Work, its choices as buttons.
  - When what was last sent didn't wake the session (its Wait doesn't match it, or the Work is held), the page says so by the box, with End session, which cancels the session's Work and asks first only when that would lose a running turn or changes that can no longer be applied.
  - Once the session has ended, Start a new session replaces the box.
    A message that was refused, or not yet sent when the session ended or another control was used, is kept in the tab for the box or the new session's opening message.
  - An action marked `awaited` that neither a panel beside the conversation nor the message box draws gets its own control at the end of the conversation, so a request for a secret is answerable on the page without the package placing it in a panel.
- **The session's change set**, from `config.candidate`, when the package proposes configuration: the review and Apply are core's.
  The changes still to decide or apply end the conversation, just above the message box, with what each adds and removes, Approve, Reject and Apply.
  The list of every change and its state stands beside it.
- **When the session's last turn failed** and no turn runs: why, in the conversation, as the outcome's summary with the `detail` and `remedy` its data carries ([executor outcomes](../extensions/)).
  While the runtime retries on its own the page says so; once retries stop it offers Run again, the same retry as the Work page's.

`GET /pages` lists every extension's pages.
`proposes_config` marks those whose package proposes configuration (manifest `config_candidate` with permission `config.read`): the web view sends people to the first of them to change configuration, and to no page when there is none.

## Manifest

[`protocol.Manifest`](https://github.com/open-conduit/open-conduit/blob/main/protocol/manifest.go) is the specification.
Three examples show its range: an [ingress workload](https://github.com/open-conduit/open-conduit/blob/main/protocol/testdata/ingress-support.json) with no executor, an [executor with its workspace provider](https://github.com/open-conduit/open-conduit/blob/main/protocol/testdata/executor-workspace.json), and [scheduled reporting](https://github.com/open-conduit/open-conduit/blob/main/protocol/testdata/scheduled-reporting.json) with timers, standing Work and a committed emission.
Nothing in core distinguishes an "ingress extension" from an "executor extension".
The host registers the surfaces a manifest declares through the same runtime interfaces for every package, bundled or installed.

Validation rules:

- the protocol list includes a supported version;
- the name is an identifier and not reserved (`core`, `execution`, `manual`, `os`, `open-conduit`);
- the optional `title`, the display name operators read where the extension's Work and sources are listed, is one line of at most 64 characters.
  `GET /v1/extensions` lists it, and the web view labels sources with it.
  Without a title, the extension shows as its name;
- identifier-shaped names are `name` or `name-…`, and dotted names are `name.…`, with no duplicates;
- a non-re-derivable family states its loss, and a re-derivable one cannot;
- an ingress type declares families, and webhooks need an ingress type;
- `ingress_scope` is absent or `in_effect`, and only on an ingress type.
  Absent, an entry takes ingress into the scope it is in, and its descendants don't inherit it, so one upstream isn't ingested twice.
  The package gets that scope's ID in the entry's config as `scope`: the host adds it where the operator leaves it out, and refuses any other (`ingress_target_mismatch`).
  `in_effect` makes the entry's sources its own in each scope it is in effect in, as configure lists it there, for a type whose sources carry only what that scope asked for; its config names no scope;
- `sources` is only on an ingress type.
  It says `validate` answers which sources an entry declares ([what `validate` answers](#what-validate-answers));
- an entry type's `connection` is a connection type the package declares.
  Every entry then needs a connection of it, and config check refuses one without (`connection_required`, `connection_type`);
- `webhook_max_bytes` needs `webhooks` and is at most 10 MiB, so a package can't ask for an unbounded read ([flow control](#flow-control));
- work kinds need a route handler;
- operation kinds are `handler`, `wait` or `emit`, only emit may `commit`, only a handler `serves` a capability, named like an operation, only one that does may be `read_only`, and only a handler or a wait has a `secret_output`: at most 16 distinct field names ([secret outputs](../extensions/#secret-outputs)), and an operation's `answers` is at most 16 distinct event types;
- an operation's `summary` is one line of at most 200 bytes.
  So is its `wants`: what a call does in a person's words, a phrase after "wants to" with `{field}` for a top-level input value, which a gate is given to word an approval.
  Its `guidance` is at most 4096 bytes, and its `input` (the JSON Schema of its input's data) is an object;
- `targets` are wait target kinds (lower-case letters, digits, `-` or `_`), each declared once;
- `dependency_filter` needs a wait operation;
- `entry_gated` needs operations and an extension type;
- `access` needs operations;
- `secret_actions` needs `actions`;
- `candidate_edits` needs `config_candidate`;
- a toolset is named `<name>.…`, declared once, and grants at least one operation, each one the manifest declares or a builtin, once;
- toolbelt labels are `none`, `cli`, `mcp` or `sdk`;
- resource modes are distinct `shared`, `work` or `fresh`;
- task intervals are at least one second;
- the command and playbooks stay inside the extension directory;
- external stores name a declared connection type;
- an extension type's `settings` are distinct top-level field names, each a `string`, `boolean`, `number` or `strings` with a default of that type, and its `describe` names its `list`, `name` and `detail` fields;
- a type's `fields` each name a distinct field (a connection's `secret` keys apart from its config fields), with help of one line of at most 400 bytes, no default when `required`, distinct non-empty `options` that include the default, `secret` only on a connection type, `playbooks` only on an executor, `verbatim` only on an extension type, and no default that differs from the same field's `settings` default;
- permissions are known and distinct;
- payload schema bases are dotted names under the extension's name without a version suffix, with positive, strictly increasing readable versions; `kv_version` is not negative;
- unknown fields are rejected.
  Additive manifest fields ship without a protocol version bump, so an unknown field is refused as needing a newer Open Conduit, not as an invalid manifest.

### Describing config to the operator

An extension type may declare what the operator's view of an entry shows (`GET /v1/config`).

- `settings` lists the top-level config fields that are safe to show, with their value types and optional defaults.
  The host reads each from the entry's config and leaves out a value of another type; every other field is shown by name alone.
- `describe` lists what an entry sets up, one line per element of the array field `list`, named by its `name` field and detailed by its `detail` field.

The host reads both from the config itself, so they need no process and work offline.
Neither may name a field that can carry a credential.
`validate` may also answer `describe` lines for a valid entry or route, which the host keeps for the config view.

```json
"extensions": [{"type": "chat", "ingress": true,
  "settings": [{"field": "team", "type": "string"}, {"field": "manage_webhook", "type": "boolean", "default": true}],
  "describe": {"list": "jobs", "name": "name", "detail": "schedule"}}]
```

Every config type a package declares (a connection, an extension type, a route handler, an executor, or a resource, tunnel, backup destination or verifier provider) may also describe its config's fields for the operator, as `fields`: each field's `name`, `help`, the `default` it takes when absent (as text), whether it is `required` and, for a fixed set of values, its `options`.
On a connection type, a field marked `secret` is a key of the connection's `secret_refs` rather than of its config.
The fields are descriptive only, since the type's `validate` still checks a config, with two exceptions.
An executor marks the field that names the directory it reads its playbooks from with `playbooks`: when a binding in an included folder names one, the host holds that directory read-only for confined runs.
The host takes a relative path there as beneath the folder, so an executor's `folder_config` must do the same.
An extension type marks a field that holds JSON taken from elsewhere, such as another program's JSON Schema, with `verbatim`.
The host refuses a `null` anywhere in a config, but passes on one inside such a field for `validate` to judge.
A field the type's `settings` also declare takes its default from there when it gives none.
`open-conduit adapters`, the config editor and the generated configuration reference build their catalogue from them, for every package installed or bundled alike.

```json
"connections": [{"type": "chat", "fields": [
  {"name": "api_url", "default": "https://chat.example/api"},
  {"name": "auth", "default": "token", "options": ["token", "app"]},
  {"name": "token", "help": "an API token", "required": true, "secret": true}]}]
```

### What `validate` answers

`validate` checks a config object of one of the package's types: `kind` says which check, `type` names the declared type and `config` is the object.
For `binding`, `type` is the route handler and `binding` carries the binding; for `sources`, `entry` carries the entry as `configure` would send it; for the `executor` kinds, `type` is the executor and `config` the binding's executor config.
A package that isn't running or doesn't answer in time refuses the object too, as `extension_unavailable`: nothing unchecked is accepted.
Some kinds ask for more, and only of a declaration that says it answers:

| Kind | Declared by | Asks | Answer | If it refuses or fails |
| --- | --- | --- | --- | --- |
| `extension` | `extensions[]` | whether an entry's config is valid | optionally `describe`, `operations` ([entry operations](#entry-operations)), `bindings`, the binding names its config refers to, and `references`, the operations and Work kinds of other extensions its config names, each `{operation, path}` or `{work_kind, path}` | The entry is refused. A name in `bindings` with no enabled binding is refused as `missing_binding`, in each scope the entry applies to. An operation in `references` that nothing registers is refused as `unknown_reference`, at its `path`; a prefix (`deploy.*`) or a Work kind that matches nothing is a warning. |
| `sources` | `extensions[].sources` | which sources `configure` would declare for an entry | `{sources}`, each `{namespace, scope_id}` | The entry counts as declaring none. When nothing answers, `config validate` refuses as `extension_unavailable`. |
| `route` | `routes[]` | whether a route's config is valid | optionally `describe` and `work_kinds`, the kinds of child Work the route binds, each `{kind, description}` | The route is refused. Config validation reads `work_kinds` before letting a binding ask for a kind, and an asking agent's guidance shows them. |
| `binding` | `routes[].binding` | whether a handler accepts the binding its route binds: its `executor`, the `capabilities` that executor declares, `operations`, executor `config` and `grants` | | `binding_refused` at the route's `binding`, with the reason, capped at 300 bytes. An executor the host hasn't registered sends no capabilities, which reads as declaring nothing. |
| `resource_mode` | `resources[].mode_default` | the mode a resource `config` itself writes | `{mode}`, empty for none | |
| `resource_sandbox` | `resources[].sandbox` | whether a resource suits a binding with a sandbox or container, given the `mode` its executor requests (empty for the config's default) | | `sandbox_workspace`, with the reason, capped at 300 bytes. |
| `resource_site` | `resources[].sites` | whether a resource `config` can only be made at a site | `{site}` | A failed call answers that it can. |
| `executor` | `executors[]` | whether a binding's executor `config` is valid | optionally `{warnings}`, fixed sentences about a valid config that should change | The binding is refused. A failed call gives no warnings. |
| `executor_mode` | `executors[].resource_mode` | the resource mode an executor `config` makes it request | `{mode}`, empty for the resource config's default | A failed call names no mode. |
| `executor_playbook` | `executors[].playbook` | the playbook an executor `config` starts turns on | `{playbook}`, empty for none | |
| `executor_probe` | `executors[].version_probe` | the command that shows the executor's program is installed and which version it is, with the variables it runs with in a container | `{probe: {argv, env}}`, or no `probe` | A failed call gives no probe. |
| `executor_needs` | `executors[].launch_needs` | what every confined launch of an executor `config` needs, given `pass_env`, the names in the binding's own | `{needs}`, or none. A need that the value of one of those variables could change is left out | A failed call gives none, so nothing is refused that the launch itself wouldn't check. |
| `executor_folder` | `executors[].folder_config` | the binding's executor `config` adapted to an included folder | `{config}` | `invalid_config`: a binding is never stored unadapted. |
| `sandbox` | `sandboxes[]` | whether a sandbox policy is valid | with `warnings: true` in the call, optionally `{warnings}`, sentences about a valid policy that should change; with `needs` in the call, what the binding's executor says every launch needs, optionally `{shortfall}`, those the policy could never satisfy, each as `host <name>`, `write <path>` or `read <path>` | The binding or entry is refused, and so is a binding with a shortfall. A failed call for either refuses nothing. |
| `access` | `access`; `type` is the package's name | whether a binding's `access` for the package is valid | | The binding is refused. |
| `secret_store` | `secret_schemes[].store_config`; `type` is the scheme | whether `settings.secret_store.config` is valid for the scheme's store | | The config is refused. |
| `connection`, `resource`, `container`, `tunnel`, `backup_destination`, `verifier` | the type | whether that type's config is valid | | The object is refused. |

A `binding` refusal's message names the rule and never echoes a config value.
A handler gets the executor's `capabilities` so it can accept an executor for what it runs, such as `no_process`, rather than by name.
The `resource_sandbox` check is asked only for a binding that declares a sandbox or container.

- **Sources.**
  The host asks about a config that may never be applied, to say which Work applying it would end ([one owner for each source](../event-ingress/)).
  So the answer comes from the entry alone, and starts, stores, reaches and changes nothing.
- **Warnings.**
  `config check` shows each one, prefixed with the scope and binding, without failing.
  A binding a scope inherits unchanged warns once.
  At most eight are shown, each on one line and capped at 300 characters.
  They need no manifest declaration.
  A sandbox provider's cover extension entries too, and doctor's `sandboxes` check asks for them again, so they can say what is wrong on this machine, such as a path every launch would refuse.
  They may name a path found there, but never echo the config.
  The host asks for them in a call of their own (`warnings: true`), so one that is slow or fails never has a valid policy refused; doctor then says the policy wasn't checked.
- **Modes.**
  The executor's mode feeds the sandbox check and the mode warning: `config check` warns when the resource names a mode the executor's request overrides ([workspaces](../workspaces/#modes-from-the-real-github-needs)).
- **Playbooks.**
  Config check compares what the playbook declares it uses with what the binding is granted.
- **Launch needs.**
  `needs` is what is known without launching: `hosts`, and `write`, `read` or `read_only` paths beneath `{workspace}` or `{run}`, or absolute.
  The Work's home, which is `HOME` in a container, is always granted, so leave it out.
  A `~` path is ignored, since `~` in a grant is the daemon's own home on the host.
  Config check refuses a binding whose container grant could never satisfy them (`container_grant`, [containers](../sandboxes/#containers)).
- **Version probes.**
  For a binding in a container whose provider declares `containers[].probe` (docker does; ssh doesn't yet), the host puts the probe in that provider's check view, and that check runs it in a container from the binding's image, with no network, mounts or secrets.
  So doctor tests the program where the binding runs it, not on the host.
  Every extension's view then marks the binding `probed`, so the executor's own check can leave it to the provider.
  A binding no provider probes is unmarked, and the executor's check can only say it didn't test it.
- **Folders.**
  `executor_folder` adapts a binding from an [included folder](../config-management/#included-folders).
  Composition asks once for each such binding, before validation, with the included `folder` and `resource` (whether the binding has a resource).
  The adapted config is what the host validates and the stored generation keeps.
  Without the declaration the config is composed unchanged.

### Entry operations

Some packages offer operations that exist because the operator's config says so: an MCP bridge whose server's tools become operations, or an entry that runs a script with JSON on stdin.
An extension type declares this with `"operations": true`, and its entries' config is then authoritative for which operations exist:

- **Declaring.**
  `validate` for an entry of the type answers `operations`, each with its `name` within the entry, `summary`, `guidance`, `input` schema, optionally the `toolset` within the entry it joins, and its `kind`: absent for an operation that answers the call, or `wait` for a translated wait, which parks the caller as a fixed wait operation does.
  The package reads them from the config alone, without starting or reaching anything, so `config check` resolves grants offline.
- **Naming.**
  Each is the operation `<name>.<entry>.<operation>`, and a toolset `@<name>.<entry>.<toolset>`.
  The entry and the operation are each a name segment (a lower-case letter, then letters, digits, `-` or `_`, no dot), so a name splits one way only.
  The whole name must still be an operation name, at most 128 bytes, so `config check` refuses a longer one as `invalid_operation`.
  The toolbelt's namespace and conflict checks apply to them as to any operation ([operation names](../toolbelt-management/#registered-operations)).
- **Failing closed.**
  Only what an entry declares can be granted: anything else under the entry's name is `unknown_reference`, as is every operation of an entry that is removed or that its owner refuses.
  A binding may name an entry operation only in a scope where the entry is in effect (declared there or inherited), `operation_not_in_effect` otherwise; a toolset brings only those in effect.
  Two entries may share a name across scopes only if they declare its operations the same way (`operation_conflict`).
- **Registering.**
  Each generation registers the operations its enabled scopes' entries declare, each with the scopes it is in effect in.
  A call from any other scope is `undeclared`, granted or not, and an operation no entry declares is never registered, so a removed entry takes its operations with it.
- **Calling.**
  The host serves a call through `operation.call` with `entry`: the entry's `type`, `name`, its `config` in the caller's scope and the `operation`'s name within it.
  The extension's side checks the config declares that operation under the name called, and refuses anything else as `undeclared` before it serves it (the SDKs do).
  It then checks what the entry fronts still offers the operation as declared, and refuses a call to one that has drifted (a tool the MCP server no longer lists, or whose schema changed) until the operator re-applies the config.
- **Waiting.**
  One of kind `wait` is planned through `operation.wait` with the same `entry`, and the host declares its plan under the same fence and checks as a fixed wait operation's, so it can depend on Events the package accepts on its own keys.
  A wait called through `operation.call`, or a call through `operation.wait`, is refused as `undeclared`.
  A type that declares entry operations enables `operation.wait`, since the manifest can't show which kinds an entry declares.

### Operations and toolsets

- **`entry_gated`**: the package's operations join a generation's toolbelt only when an enabled scope has one of its entries.
  Removing the last entry removes them, and a binding that still grants them keeps running, with its calls undeclared.
- **`access`**: the package holds a binding's runs to what the operator lists for it in the binding's `access`, under the package's name, in the package's own terms.
  Each call's `authority` carries it as `access`, and so does `run.environment`.
  With one, it is all the binding has of what the package reaches, whatever the scope's entries say.
  The host reads it from the current config at each call, so a change reaches runs already going, and gives a package only its own.
  A config with `access` for a package that doesn't declare it is refused, because nothing would enforce it.
- **`toolsets`**: named sets of the package's operations for its agents' roles, each operation with the version it joined in (`{"name": "notes.author", "operations": [{"name": "notes.read"}, {"name": "notes.write", "since": 2}]}`).
  Config grants one as `@notes.author` ([toolsets](../toolbelt-management/#toolsets)).

### Resource providers

`resources` declares resource provider types, served through `provider.acquire`, `provider.lookup` and `provider.reconcile`.

- **Directories.**
  `initialize` names each declared type's state directory (`resource_dirs`, the host's `<state>/resources/<type>`) and the config file's directory (`config_dir`), against which a relative path in a config object resolves.
- **`host_env`.**
  `provider.acquire` carries the host's values of the variables the binding's resource names in its own `pass_env`: the only daemon variables a provider adds to its own sanitized environment.
  It is the provider's grant, apart from the binding's `pass_env`, which reaches the run.
- **`read_only`.**
  The run is [signed in only to read](../extensions/#served-capabilities), so nothing it makes in the resource is work to keep.
  What an earlier run of the owner's left there still is.
- **`call`.**
  While a `provider.acquire` runs, the package may say what it is doing with `provider.step` quoting its `call`, in a few words for a person ("cloning the repository").
  The Work's page shows it until the next step or the end of the acquisition, and the run's history keeps up to eight for each acquisition.
  Quoted as the ID in `provider.owner_status`, it also asks whether another owner the provider holds something for has finished, as a reconcile does.
  A resource several runs share needs that: a finished run is only released by the next reconcile, and another may start first.
- **`sweep`** marks a provider the host also asks, every 6 hours, to remove the spare resources no release covers, through `provider.sweep`, which quotes its ID in `provider.owner_status` as a reconcile does.
- **`settings`** declares the resource config fields safe to show the operator, as an extension type's `settings` do.
- **`created`, `remade` and `remade_note`.**
  A provider answers `provider.acquire` with `created` when that acquisition made the resource, rather than handing back one the owner had.
  The host remembers which resource each Work last had, and gives the executor `remade` when the provider made that one again, so an agent can be told that what it left there is gone ([a workspace that was lost](../workspaces/#a-workspace-that-was-lost)).
  What is gone is the provider's to say, in `remade_note`, which it gives with every answer and the executor passes on when `remade` is set.
  A provider that never says `created` gets no such notice, and what a provider says in `remade` is ignored.
- **`snapshot` and `moved_from`.**
  A provider whose resources have versions names the one a resource holds in `snapshot`, each time it answers `provider.acquire` or `provider.lookup` ([B12](../resource-access/#snapshots)).
  - It is the newest version from outside that the resource contains, a commit for git, read from the resource itself.
    So the owner's own changes don't move it, and a newer version is named only once the resource holds it.
  - It is at most 256 bytes of printable text on one line, without backticks.
    The host ignores any other and logs that it did, and the run goes on.
  - The host keeps it with the Work and never reads it.
    It gives the executor `moved_from`, the version the Work's last turn started with, when that was another, so an agent can be told that what it read then may no longer hold.
    That stays set until a turn has ended normally, and what a provider says in `moved_from` is ignored.
  - `conformance.CheckResourceSnapshot` checks a provider in Go.
- **`line`.**
  A provider that gives each Work something of its own to change, such as a branch, names it here, within `snapshot`'s limits.
  The host keeps it with the Work and gives it to operations, and never reads it.
- **`latest` and `latest_told`.**
  The host gives the executor `latest`, the newest version upstream as the run launches, so an agent can be told when that isn't the `snapshot` its resource holds.
  It gives `latest_told` when a turn of the Work that ended normally already knew of that version, so it needn't be told again.
  - A provider may name `latest` itself when it has just been upstream, to make the resource say.
    Otherwise the host asks one that declares `refresh`, with `look`.
  - What a provider says in `latest_told` is ignored.
- **`refresh`**: the provider finds out the newest version of a resource when an agent calls `resource.refresh` ([B12](../resource-access/#refresh)).
  The host asks `provider.refresh` with the `ref` of the lease the owner holds, or none when it has no resource yet.
  - The answer's `snapshot` is the version the resource holds now, and `latest` the newest upstream.
    With no `ref` they are the same.
    `latest` is absent when the provider couldn't look.
  - `next` tells the agent, in Markdown, how to bring `latest` in, or how to look for it.
    The host cuts it at 1,024 bytes.
  - `look` says that the host is asking as it launches a run, which waits, and not the agent.
    The provider only says what the newest version is, as quickly as it can, and brings nothing.
    The host carries on without an answer after 10 seconds, so a provider should give up sooner than that.
  - `site` comes with a `look` for a launch placed off the host, as with `provider.acquire`, and `site.run` quoting its `call` runs there with the launch's own sign-in.
  - It may bring the new version to where the agent can take it from, but never into the resource, since a run is working there.
    It never makes a resource.
  - The host moves the Work to `snapshot`, so the version never gets ahead of the files.
  - It refuses a `ref` the owner doesn't hold as `resource_not_found`, and a resource it can't refresh as `unsupported`.
    A refusal with a code of the package's own reaches the agent as it is, and any other error is only logged.
  - `conformance.CheckResourceRefresh` checks a provider in Go.
- **`version`**: the version to make the resource at, by the provider's own naming, when the host has one the Work has been reading ([resources made on demand](#resources-made-on-demand)).
  - A provider makes the resource at exactly that version, or refuses with `resource_version` and leaves nothing behind.
    It never makes another in its place.
  - It means nothing for a resource the owner already has, which is handed back as it is.
  - `conformance.CheckResourceVersion` checks a provider in Go, and `checkResourceProvider` with a `goneVersion` in TypeScript.
- **`read`**: the provider can read files of its resource with none made.
  When a run starts [before its resource is made](#resources-made-on-demand), the host asks `provider.read` for the `files` its executor named, at the `version` the Work is reading.
  - A file is a slash-separated path within the resource, and one that ends in `/` is every file beneath that directory.
    The answer's `files` has the contents of each that is there, by path.
  - What isn't there or isn't text is left out, which is no error.
    A link is followed while it stays within the resource.
  - It refuses a version that no longer exists with `resource_version`, and never reads another.
    It answers with at most 1 MiB in all, or refuses.
  - `site` comes as with a `look`.
    The host carries on without an answer after 30 seconds.
  - `conformance.CheckResourceRead` checks a provider in Go, and `checkResourceProvider` with `files` in TypeScript.
- **`sites`**: the provider makes resources at the site a launch is placed at ([workspaces at the launch's site](../workspaces/#workspaces-at-the-launchs-site)).
  Only such a provider gets an acquisition's site: `provider.acquire` carries `site`, its `id` and a `call` ID.
  - The package runs a command there with `site.run` quoting that `call`, which the host answers only while that `provider.acquire` runs, at that site, with the execution's toolbelt and the run's environment layer.
  - When the site has a [store](../site-stores/), `site` names it in `store`, and the package runs a command there with `site.store_run`, quoting the same `call`.
    Its `command` has a `key`, the command `from` that runs in the store and, when its output is to reach the site, the command `to` that takes it as input.
    The answer has what each did.
    Without a store it is refused as `site_unavailable`, and with no `call` as `invalid`.
  - Later, a reconcile reaching a resource it made, `site.run` names the `site` with no `call`.
    The host runs it only at a site it gave that resource type in an acquisition, when a binding of an enabled scope still pairs the type with the site's container provider and that provider places launches, with no toolbelt.
  - A `type` the package doesn't declare with `sites` is refused as `unauthorized`, a `call` no acquisition holds as `conflict`, a site the host can't run at as `site_unavailable`, and one gone for good as `site_gone`.
    A command that ran and failed is its exit code, not an error.
  - `provider.owner_status` answers `site_leaving` while the owner's container at a site is about to be removed, and the `provider.reconcile` result carries `lost`, `gone` and `unsettled` ([a site that goes for good](../workspaces/#a-site-that-goes-for-good)).
    With either, a pass that failed for some leases answers them with `failed: true` rather than an error, since a loss is said only once.
    The host records a loss only from the provider it gave that run at that site.
  - Config check refuses (`site_required`) a binding whose resource can only be made at a site and whose container provider doesn't declare `containers[].place`.

#### Resources made on demand

A binding with `resource.on_demand` starts its runs before their resource is made ([B12](../resource-access/#provisioning)).
The agent asks for it by calling the `resource.acquire` operation, which parks the run, and the launch that resumes it makes the resource.

An executor supports this by declaring the capability `on_demand`, which needs `resume`, `workspace` and a toolbelt.
Config check refuses `on_demand` with any other executor.
What the host answers the executor's own `resource.acquire` call then carries:

- **`unmade`**: there is no resource, so no `ref`, `dir` or `env`.
  The run starts in a private directory of the executor's own, and `snapshot` is the version the Work is reading.
- **`asked`**: the agent asked for it, and has not been told how that went.
  With `unmade` it couldn't be made, and `problem` says why, in at most 1,024 bytes.
  That is an answer for the agent and not a failure of the run.
- **`files`**: the files the call named, such as the project's instructions, from a provider that declares `read`.
  With `unread` they couldn't be read, and the agent should be told so.
  The executor may call again in the same run for more, such as what one file imports: that makes nothing and only `files` differs.

The executor keeps the agent's session when the directory it runs in changes.
In Go, `extension.AskNote` is what to tell the agent in each case.
A provider needs nothing for this beyond `version`, and `read` for the files.
What one says in the other fields is ignored.

#### Resources made while a run keeps going

A workspace has to be there as a run starts.
Something a run can reach where it already is, such as a branch of a database, can be made when the run asks, with no turn ended ([B12](../resource-access/#instances)).
Each one made is an instance.

A provider declares `accesses`, the ways of reaching what it makes: `{"name": "connect", "kind": "branch", "summary": "Read and write a copy of the database of your own."}`.
Accesses that name one `kind` share an instance, and others never do.
A provider that makes no workspace leaves `modes` empty.

A binding grants them in its `resources`, and the run asks with `resource.acquire`.
The host checks the access, gives the instance an `id` and records it, and only then calls the package:

- **`provider.make`** makes the instance, or answers with the one made under its `id` before.
  `ref` is the package's own name for it, for a person to find it by.
- **`provider.reach`** says how a run reaches it by an `access`: `handle` for what isn't secret, `secrets` for what is, and a `note` in Markdown.
  The host asks each time a run is told, stores neither, and scrubs the secrets from what the run publishes.
  One that is no longer there is refused as `resource_not_found`.
- **`provider.remove`** succeeds only once nothing is left under the `id`, whether or not it was ever made.
  The host repeats it until then.

**The daemon may be killed after the outside system has made something and before the package has answered**, and then the `id` is all the next call has.
So pass it to the outside system, as an idempotency key or as a name or tag that can be looked up.
A system that can do neither can't be offered this way.

An error with a code of the package's own says that nothing exists under the `id` and nothing will.
Its message is what the agent is told, and only after one can another instance be made.
Any other error says that the package can't tell, so the host makes nothing else and asks again later with the same `id`.

A call waits up to 40 seconds for the instance.
After that the agent carries on, and hears how it went from a `core.resource.settled` Event, which also wakes Work that is waiting.

`conformance.CheckResourceInstances` checks a provider in Go, and `checkResourceInstances` in TypeScript.
[`protocol/examples/branches`](https://github.com/open-conduit/open-conduit/tree/main/protocol/examples/branches) is a complete one.

### Sandbox providers

- **`sandboxes`**: process sandbox provider types.
  For each attempt the host merges the resource's needs and its own protected set into a launch's needs before `sandbox_provider.plan`, computes the plan's digest itself from what comes back and pins it, and asks `sandbox_provider.adopt` with the pinned plan when it recovers a segment.
  `held` lists the paths the host holds read-only whatever the policy grants (an included folder's configuration).
  They are among the `read_only` needs too, so a provider that ignores `held` still holds them, but they aren't needs to read, and a write grant that names one marked `liftable` exactly makes it writable.
  One with `unread` is a whole folder whose configuration the host couldn't read, and why: a provider that reads `held` refuses a launch that may write there.
  In Go, `extension.HoldPaths` works out what the provider's grants leave to hold.
  A refusal crosses as `sandbox_denied` or `sandbox_unavailable`, and anything else (the package down, an internal error) as `sandbox_unavailable`, so nothing runs.
  The provider's checks see each binding of theirs with its `sandbox`.
- **`extensions[].sandbox`**: an entry of the type names a process sandbox for the processes the package runs for it, `required` or `optional`; config check refuses a sandbox on any other type.
  The package launches them through `sandbox.entry_plan`, which the host plans with the entry's own provider and policy in a directory it makes ([entry processes](../sandboxes/#entry-processes)).

### Container providers

`containers` declares container provider types.
A binding's whole `container` config is checked with `validate` kind `container`.

- **What the provider is given.**
  `initialize` names each declared type's state directory (`container_dirs`, the host's `<state>/containers/<type>`) and the host's container label (`container_host`, the installation's ID), with any former labels it still recognises (`container_former_hosts`): a provider lists what carries one as the host's too, and labels nothing new with one.
  `configure` carries `containers`, every enabled binding whose container provider the package declares with its config, for a listing of every container of the host and a reference's context or remote.
  The host sets its container switches (`OPEN_CONDUIT_GATEWAY_IMAGE`, `OPEN_CONDUIT_GATEWAY_PULL`, `OPEN_CONDUIT_CONTAINER_FORWARD`) in the package's environment.
  The provider's checks see each binding of theirs with its `container`, and its [version probe](#what-validate-answers) when there is one.
- **Plan and create.**
  The host merges the resource's needs and its protected set into a launch's needs before `container_provider.plan`, computes the plan's digest itself, and pins it and the container from `container_provider.create`, with the `size` the provider reports it provisioned (`cpus` and `memory_bytes`, both given, or neither).
  A plan or create refusal crosses as `sandbox_denied`, `sandbox_unavailable`, `no_capacity` or `service_unavailable` (the engine didn't answer), anything else as `sandbox_unavailable`; `container_running` and `container_unconfirmed` cross as themselves.
- **Afterwards** the host signals, stops, inspects, lists and removes through the rest, and decides when.
  It keeps only the listed containers that carry the owner's execution label.
  A failure the provider explains crosses as `container_failed`, whose message the daemon's log and doctor show the operator, so write it on one line and put no credential in it.

**A connection's credentials.**
A binding's container config may name a `connection` of a type the package declares; validation refuses one of another type, `connection_type`, or one the scope doesn't grant.
The provider reads it from the config it gets at every call and resolves its secrets with `secret.resolve` (`{scope_id, connection, names}`, the owner's scope), at use.
It never puts them in `container_provider.create`'s `argv` or `env`, which reach the executor's wrapper, nor in the plan, the labels or the reference.
The host resolves the connection's current values for each launch and refuses as `sandbox_denied`, and removes, a placement, plan or created container that carries one ([credentials from a connection](../sandboxes/#credentials-from-a-connection)).

Each option below is a field of the declaration.
For a type not declared with it the host calls nothing.

- **`forward`**: containers may reach the toolbelt through a TCP address rather than its socket.
  Before each launch and recovery the host asks `container_provider.forward` with the binding's container config, and serves the execution's toolbelt on the address it names (none when empty), which must be a literal loopback or private IP, or the launch is refused as `sandbox_unavailable`.
  The forward is always mutual TLS: the host writes the CA's certificate and the execution's client certificate beside `toolbelt.port`, and the provider's containers must verify the host and present that certificate ([the toolbelt forward](../sandboxes/#the-toolbelt-forward)).
- **`deliver_forward`**, which needs `forward`: the provider's runs share no filesystem with the host.
  The host calls `container_provider.deliver_forward` with the container's `ref` and the forward's `material` (`host`, `port`, `ca`, `client` and `token`) once the launch's container is created and again each time a recovery adopts or reattaches a running one, since a restart or takeover serves the forward under a new CA, port and address.
  The provider writes the material where the run's client reads it before it answers `{}`, and never into `argv`, `env` or its `record`.
  An error fails the launch as `sandbox_unavailable` (or holds the Work, as `service_unavailable`), or leaves the segment unadopted.
- **`place`**: the provider chooses the machine a launch runs on.
  Before anything is acquired for an execution, the host asks `container_provider.place` with the binding's container config and the Work's last placement (`prefer`), and plans at the placement it gives (`container_provider.plan`'s `placement`).
  It runs a resource provider's commands at the placement through `container_provider.site_run`, whose command carries the execution's toolbelt socket and token file during an acquisition.
  A place refusal crosses as `sandbox_unavailable`, `no_capacity` when the pool is full or `service_unavailable` when what places it didn't answer, a command that couldn't run as `site_unavailable`, and one at a machine that was destroyed as `site_gone`.
- **`store`**, which needs `place`: the provider keeps storage no run can reach, and a placement names the one it reaches in `store` ([what it must hold](../site-stores/#the-store)).
  The host calls `container_provider.store_run` with the `placement` and a `command`: a `key` of 64 hex digits, `from`, which runs in the directory kept for the key, and an optional `to`, which runs at the placement with what `from` writes as its input.
  The two may run at once, so a `from` that fails may have given `to` part of its output.
  It answers with what each did, leaving out `to` when `from` failed first and `from`'s output when there is a `to`.
  Refusals are `site_run`'s.
- **`collect`**: containers write somewhere other than the host, so a run whose wrapper died, with the daemon that ran it, would otherwise leave its work there.
  - The host calls `container_provider.collect` with an exited container's `ref` before an adoption returns its exit and before it removes it (a launch removing what an earlier one left, a removal of the execution's containers, reconcile, or an attach's detach).
    Reconcile stops a running container of an execution that is over before it collects it.
  - The provider brings back only what the run was granted to write, with what a normal end leaves out left out.
    A container collected already, by its wrapper or by an earlier call, changes nothing, and one with nothing to collect answers `{}`.
  - Any error keeps the container: the adoption waits (`adoption_unavailable`, so the attempt doesn't end with the run's exit), the removal fails and keeps the workspace, and the next launch, removal or reconcile pass collects it again.
  - Before a launch, the host also collects the stopped containers of the Work's other executions (its `dev.open-conduit.work` label, from a host-wide `container_provider.list`), and refuses the launch while one fails, so a retry never runs in the workspace beside work still to come back.
    Doctor's `resources` check warns `container_uncollected` until one does.
- **`reattach`**: containers outlive the wrapper that started them ([reattach](../sandboxes/#reattach)).
  - `container_provider.create` may then answer a `record`, the provider's own record of the container, which the host pins with the segment in the shared store (at most 64 KiB, refused as `sandbox_unavailable` when larger and as `sandbox_denied` when it carries a credential the host resolved).
  - For a recovered segment whose wrapper is gone, the host calls `container_provider.reattach` with the container's `ref` and the `pin`: its digest, image, daemon and ID, the `paths` it was launched with, its `token_file` and its `record`.
    It passes this host's `paths` (`run`, the executor's run directory for the segment here, `toolbelt`, `records` and `home`) and its `token_file`, holding the adopting epoch's token.
  - The answer has the shape of a create's, and its `argv` and `env` are what the executor's new wrapper runs.
    The new wrapper relays on its stdout and stderr what the run writes from the reattach on.
  - A provider whose wrapper first writes everything the run has written since its start, because it keeps the run's output where the run is, answers `replays: true`.
    The host passes it on in `container.reattach`'s plan, and an executor then starts its copy of the run's output afresh.
    Without it, an executor adds what the new wrapper writes to the copy it has, so a provider that relays only what comes after the reattach loses nothing it kept.
  - Any error makes the segment not adoptable, and it is stopped and retried.
- **`probe`**: the provider's check runs an executor's [version probe](#what-validate-answers) in the binding's image.

### Tunnel providers

`tunnels` declares tunnel provider types, which `settings.webhooks.tunnel.provider` names.
A type is the package's own name, or begins with it.

- **Config.**
  The tunnel's `config` is the package's own: the host never reads it.
  `tunnels[].fields` describe it for `open-conduit adapters` and the config editor.
- **Running.**
  When `serve` starts its webhook listener with a tunnel of the type, the host calls `tunnel.run` with the listener's address (`addr`), the operator's tunnel config as written (schema `core.config.tunnel.v2`, `{}` when there is none; from `settings.webhooks` or `serve --tunnel-config`) and a fresh `run` ID, and holds the call open for the daemon's life.
  The package forwards to that address only.
- **URLs.**
  The package calls `tunnel.url` with the `run` ID and each public URL as it changes (`""` while the tunnel is down).
  The host takes only a URL the operator's own `public_url` could be (http or https, with a host and no credentials) and refuses anything else as `invalid`, so a provider can't point webhooks at a malformed or credential-bearing URL.
  `tunnel.url` is a request, not a notification, so the host takes the URLs in the order they were sent.
  The host keeps the listener and decides what it serves, and the URL only changes where managed hooks point.
- **Stopping.**
  The host cancels the call (`$/cancel`) to stop the tunnel, and the package answers once it has.
  If the call ends any other way, the host clears the URL, logs the stop and starts the run again after a growing wait (5 seconds, doubling to 5 minutes, reset by a URL).
  A refusal coded `invalid` is a config the provider can't run, which the host doesn't start again.
- **Checks.**
  A check of a package that declares the tunnel's type sees it in its view (`tunnel`: `type` and `config`), from `settings.webhooks` or `serve`'s flags over it, and offline doctor starts that package to run it.

### Backup destinations

`backup_destinations` declares backup destination types, which `settings.backup.destinations[].type` names.
A type is the package's own name, or begins with it and a hyphen.
The bytes are opaque to the package, and the host authenticates what it fetches ([backup destinations](../backup-bundles/#backup-destinations)).

A type declared with `prune` also serves `backup_destination.stored` (every name a target holds files under, complete or not, with when the newest was stored) and `backup_destination.delete` (one file; one already gone is no error).
The destination only lists and deletes: which bundles and parts go is the host's call, since only it reads which parts a bundle names.

### Credential verifiers

`verifiers` declares credential verifier types, which a trusted issuer names ([authentication](../toolbelt-management/#local-management-api)).

- **Trusted issuers are not config.**
  An admin sets each one through `PUT /v1/auth/issuers/{id}` with its `type`, its `config` (the package's own, which `verifiers[].fields` describe for `open-conduit adapters`) and its group table.
- **Asking.**
  When a request's bearer is neither an operator credential nor an execution token, the host offers it to each trusted issuer in ID order with `credential.verify`: the verifier `type`, the issuer's `issuer` ID, its `config` (schema `core.auth.issuer.v1`) and the `token` as the request carried it.
  The package answers `{subject, name?, groups, expires_at}` or refuses (`unauthorized`, or any code).
- **The host decides the rest.**
  The actor is `operator:<issuer>:<subject>`, never anything the package or the request says.
  `name`, what the issuer calls the person, decides nothing: views show it in place of the subject.
  The role is the highest one the issuer's group table gives the groups.
  An answer without a usable subject (1 to 256 printable characters, no spaces) or a future `expires_at` is a refusal, and every refusal or failure is `401`.
- **Caching.**
  The host caches an accepted credential by its digest until `expires_at`, tied to the issuer record, so a verifier is asked once per credential and a changed or removed issuer is asked again or refused.
  A package must not call the network per request: it caches the keys its issuer publishes.
- **What a verifier must do.**
  It accepts what its issuer signed, naming that subject and those groups until no later than the credential's expiry and five minutes' leeway.
  It refuses an expired credential, a forged one and what is no credential at all.

### Secret providers

`secret_schemes` declares secret reference schemes the package resolves ([secrets](../config-management/#secrets-and-process-environment)).
A scheme is the package's own name, or begins with it and `-`, and is never `stored`, `keyring`, `file`, `env` or `cmd`; `summary` says in a line what a reference names.
A secret slot may then hold `<scheme>:<reference>`, which validation accepts only while a package declares the scheme.

- **Serving.**
  The host asks with `secret.serve` (`{scheme, reference}`, the reference being the text after `<scheme>:`) only when the slot's authorised consumer needs the value.
  The package answers `{value}`, or `{code}` for a reference it can't serve: lower-case letters, digits and underscores, at most 64 characters, never the value, the reference or its manager's error text.
  An answer with both, an invalid code, an error or a timeout fails closed.
- **Holding.**
  The host holds an answer per consumer and reference for at most a minute (a refusal ten seconds), shares one call among concurrent resolutions and drops everything at a config apply.
  It registers the value for redaction, records each resolution (`secret.resolved`, `secret.refused`) and never asks a package for a credential of its own through a scheme it serves (`provider_cycle`).
  The package's own identity comes from its environment (`settings.extensions.<name>.pass_env`).
- **Writing.**
  A declaration with `writable` says the package stores values of the scheme too, so the daemon's secret store can write to it.
  With `store_config` too, the host checks `settings.secret_store.config` with it (`validate`, kind `secret_store`) before a config is applied, and without it a wrong one is found when a value is stored.
  - `secret.store` carries `{scheme, name, value, config, owner}`: `name` is the operator's name in the store, `config` the operator's opaque `settings.secret_store.config` and `owner` the secret store's stable identity, one per installation.
    The package saves the value where it chooses for the name, creating or replacing it, and answers `{reference}`, the text after `<scheme>:` that `secret.serve` reads it back with, or `{code}`.
  - `secret.delete` (`{scheme, reference, owner}`) removes what a stored reference names, answering `{}` (also when it is already gone) or `{code}`.
  - Both touch only what the same `owner` stored: a value that exists but that another installation stored, or that was made outside Open Conduit, is refused as `exists_unowned` and left as it was.
  - The host decides who may write (the `admin` role) and which schemes the daemon policy allows, bounds each call by 10 seconds, as it does `secret.serve`, never logs, records or replays the value, and drops what it holds for the reference once a write ends.

### Executor declarations

- **`session_paths`**: the files and directories under a Work's container home that hold the executor's session, slash-separated and relative to the home.
  The host saves them to the artifact store as each container segment ends and puts them back in a home that lacks them, so a session resumes on another host ([the Work's home](../sandboxes/#the-works-home)).
  Name what resuming needs and nothing else: never a credential or a cache.
  It needs the `container` capability, and a path that is absolute, unclean or leads out of the home is refused with the manifest.
- **`pool`**: the capacity pool the executor's runs count against.
  Empty is agent turns (`settings.concurrency`); `jobs` is jobs (`settings.job_concurrency`).
  Any other value is refused, at discovery and again when the host registers the executor, so no executor runs unbounded.
- **A run's `host_env`** is the daemon's values of the variables the binding's own `pass_env` names, those set.
  The operator names them in the configuration and the host checks them there, refusing `OS_*`, `OPEN_CONDUIT_*` and any variable an `env:` secret reference names (`pass_env_reserved`, `pass_env_secret`).
  A package never chooses which of the daemon's variables it sees.

The other fields are answered through [`validate`](#what-validate-answers) or are [controls](#public-executor-controls).

### Run environment

With `run_environment`, `run.environment` answers an environment layer for each run of Work in a scope that uses the extension.

- It is told the `connection` the run's binding names, the `binding`, the workspace `resource` it declares (its provider and config), the `operations` the run is granted, and the binding's `access` for the package.
- Layers merge into the run's environment before the executor starts: later layers win, and git's `GIT_CONFIG_*` entries are appended.
  An error fails the run before launch.
  Executors apply it after the resource's layer and give the process the toolbelt client, so a layer can name `os`.
- A layer can also carry `files`: at most 16 plain file names of up to 64 KiB each.
  The host writes them owner-only into `files_dir`, the extension's own directory of the run's files, before the executor starts, replacing what the last segment's layer wrote, so a variable in the layer can name one.
  The run reads that directory at the same path on the host, in a process sandbox and in a container, and it goes with the run's directory.
  A run without a toolbelt has none, so `files_dir` is empty and files are dropped.

### Actions, requests and descriptions

- **Actions.**
  `work.actions` lists what a person may do on a scope or Work, and `work.act` authorises and plans one Event, which the host accepts under `core.action`.
  A provider goes by its package's name, or with `entry_named` by the name of its first entry on the scope, which its annotations' source takes too.
- **What an action takes.**
  `pattern` is a regular expression (RE2) the whole of any input the action takes matches.
  When several extensions offer the same action, a command that names no provider, such as `open-conduit claim ENG-12`, goes to the one whose pattern matches.
  The provider still checks the input.
- **Actions that ask for a secret** (`secret`) are declared with manifest `secret_actions`.
  The web view stores the value with `PUT /v1/secrets/{name}` as that person and invokes the action with the name, and the host refuses any other input, so no value reaches the provider or an Event.
  A package that lists such an action without the declaration has its whole listing refused with `undeclared_secret_action`, which also refuses its invocations.
- **Opening messages.**
  An action with `opening` also takes the operator's own words for what it starts to work from, given beside the input, at most 8192 characters whatever they take in bytes.
  The host refuses one to an action that takes none, `opening_not_taken`.
- **Requests.**
  `work.requests` reports the requests its awaited actions answer, open and settled, with who may answer each and how it ended.
- **Panels.**
  `view.render` answers a constrained document on a scope or Work page, its buttons naming the provider's actions.
  A section of `messages` is a conversation.
- **Event descriptions.**
  `event.describe` says whose doing an Event of the package's family was, what they wrote and where, for a person reading a Work's history.
  It is asked when a view is read, never stored, and an installed package only about Work in its own scopes.
  `by` names a person as an Event's `actor`, and core shows what that person is called in place of `author`.
  What a Work said itself is proven by the extension's record of what it posted, never by a mark in the text.
  `item` says how the Event leaves an item: its `key`, a `word` for what happened ("merged") and whether it is `over`.
- **Sealed families.**
  Only the extension's own emit operations may emit a family declared `sealed: true`.
  The builtin `emit` refuses it.
- **Timed work kinds.**
  A work kind declared `timed` runs on a clock, so a dry run starts none of its Work.
- **Segment ends.**
  `segment.ended` tells the package a container segment is settling, so it revokes what it issued.
  It is best effort and not awaited, so a slow package never holds an execution's settle.
- **Erased Work.**
  `work.erased` tells the package that an admin had a piece of ended Work [erased](../observability-history/#erasing-one-piece-of-work), with the Work's keys and attempts.
  The package takes the words out of what it keeps of that Work, in its own namespaces and on disk, and keeps what stops it doing something twice.
  Until it answers, it can read that Work in any scope, and with `state.event` and `state.delivery` the Events of its own families on the Work's keys, whichever Work has them.
  Its result's `events_on` names the keys, which no Work owns, of Events it accepted that are about the Work, such as a question's: the host erases what those carry too.
  It may be told of the same Work again; an error has the host tell it again later.
  A package that keeps no words declares it too, because the answer to an erasure names each running package that doesn't.
- **`setup.flags`**: what each of the setup's flags does, for `open-conduit init <type> --help`: a `name` without its dashes, the `value` it takes (omitted for a switch) and a one-line `summary`.
  They are optional; without them the help prints `usage` alone.
- **`setup.first_run`**: this setup, run with no flags on a host that prompts for nothing, stores nothing and runs nothing, builds the configuration a daemon runs on when it has no config file and no stored generation ([setup sessions](../setup-sessions/#a-fresh-install)).
- **`setup.trial`**: this setup needs no service and no answers, so [`open-conduit try`](../../start/quick-start/#see-it-before-you-connect-anything) can run it to show one agent at work before anything is connected.
  The host gives it `--dir DIR` alone.
  Its result has no connection, and the first binding of its scope does a task a person gives it by hand (kind `manual.task`, payload `operator.task.v1` with a `title` and a `body`) in the folder `DIR`.
  Its `summary` says what the agent may do there, because the host prints that before it asks the person to start.
  The setups of `claude-code`, `codex` and `antigravity` are ones, and an installed package's is offered beside them.
- **Playbooks** are a directory the manifest declares: a first-party convention for agent executors, not a core concept.

## Public executor controls

An executor declares each control in `controls`.
One it doesn't declare answers `unsupported` without a call, which the operator API reports as the executor not supporting it.

- **`stop`** supplies physical-stop evidence for an execution and epoch, so the host can confirm the attempt stopped.
- **`forget`** releases the private state the executor keeps for an ended execution whose history retention has expired.
  The host never calls it for an attempt that could still be recovered or resumed.
  It must be idempotent, and never signal or adopt a process.
- **`sweep`** releases the private state an executor keeps for executions the host's coordination state doesn't know, which `forget` never reaches: after an [in-place restore](../recovery/#restoring-after-a-bad-release-or-lost-state), every execution from after the bundle, and any whose record went before its `forget` succeeded.
  - The executor maps its own state back to execution IDs and asks the host about them.
    `executor.sweep` carries the executor's name and a sweep ID, which the package quotes in `executor.known` (`{sweep, executions}`, at most 256 a call, answered `{known}`) while the call runs.
    The host refuses `executor.known` under any other ID.
  - It releases only what the host says it doesn't hold and never what a live process uses, keeps and reports what it can't map to an execution (`kept`: `in_use`, `unmapped` or `remove_failed`), and fails closed: a failed `known` call fails the sweep.
  - The daemon asks each executor that declares the control once, when the daemon starts or the executor's package first runs, and again after 6 hours if the sweep failed, which it reports as an `executor_sweep` diagnostic.
    It logs every execution whose state a sweep released and everything it kept, and doctor's `executor_state` check lists the last sweep of each executor ([doctor](../observability-history/#doctor)).
- **`attach`** gives an operator the command to attach to an execution's session, or `nothing_to_attach`.
  The operator's shell supplies the attach environment.
- **`container_attach`** is attach for Work that ran in a container.
  `executor.container_attach` sends the Work, its binding's config and secrets and the Work's container home, and the package answers the needs and launch, which the host's container broker plans under the binding's current policy.
  The package never launches the attach container itself.
- **`interactive_launch`** starts an executor's own CLI on a playbook in the operator's terminal, outside any Work (`init --with`).
  - It sends the executor's name, the playbook's text, name and summary, the commands the session may run without asking, the working directory, a host directory for the files the launch needs and the operator's choice of program.
    The package answers the argv, the directory and `set_env`, the variables to add.
  - The host decides all of what has authority; the package only expresses it in its CLI's terms.
    It never receives the operator's environment, and the host refuses a `set_env` that names an `OS_*` variable or `OPEN_CONDUIT_CONFIG`.
  - `executors[].launch_names` are other names `--with` takes for the executor.
    They need the control, must be names, and may repeat neither one another nor an executor of the same manifest, and a name two packages claim is refused when an operator gives it.
- **`live`** gives an operator a running attempt's output so far.
  `executor.live` takes the execution and a `tail`, and answers each output's name, media type, size and last `tail` bytes, or `not_live`.
  The web view shows an agent's activity from an output, live or an artifact, of type `application/vnd.open-conduit.conversation+jsonl`, whose lines are described at `extension.ConversationMediaType`.
  Without one it reads the transcript, which it can show only if that is in the same form.
- **`taken_in`** lets the host tell injected input an attempt took in before it declared a wait or an outcome from input it took in after ([generic inject acknowledgement](../runtime-semantics/#generic-inject-acknowledgement)).
  `executor.taken_in` takes the execution and answers `{events}`.
  The attempt is inside its declaring call meanwhile, so the package must answer without waiting for it.
- **`account`** says which account a binding's runs sign in with, so a [usage limit](../execution-scheduling/#usage-limits) (a result's `limit`) or an [outage](../execution-scheduling/#outages) (its `outage`) holds only the Work that shares it.
  `executor.account` takes the Work, its binding's config, secrets and environment, whether it runs in a container, and the host's `key`, and answers `id`, `name`, `agent` and `class`, or `no_account` when it can't be told.
  - The `id` is made with the key, so it can't be read back or checked against a guess (`extension.AccountRequest.ID`, or the request's `id` in TypeScript).
    It changes when another account's credential takes the place of this one's.
  - `name` is shown to people, so it is a secret's name or the like and never a value.
  - `class` is the part of the account's use the runs count towards, such as a model family.
  - The host asks before a launch and about once a minute while Work is held, so the package starts nothing and calls no model.
    `conformance.RunAccount` checks an executor in Go.
- **`continuity`** lets an operator see and clear what an executor keeps for a Work between attempts, such as a conversation.
  Core gives it no meaning.
  `executor.continuity` takes the Work and a `tail` and answers outputs as `executor.live` does, or `no_continuity`.
  `executor.clear_continuity` discards it, so the next attempt starts as the first did, and answers `conflict` while an attempt of the Work is running.

## Runtime, trust model and schema evolution

Provisional, like the rest of the protocol.

### Loading

- **Install location.**
  `<config dir>/extensions/<name>/open-conduit-extension.json`, beside `config.json`.
  The directory must be named after the manifest's name.
  Install, update, rollback and removal are `open-conduit extension` commands ([packaging](../extension-packaging/#install-update-rollback-and-removal)).
- **Bundled packages.**
  Packages can also ship with the binary, in `extensions/` beside the real executable (links resolved).
  They are discovered after the installed ones ([which ones](../extension-packaging/#bundled-with-the-release)).
  An installed package of the same name replaces the bundled one, even when the installed one is refused, so a release that needs a newer Open Conduit is reported rather than silently swapped for the bundled one.
  Removing the installed copy brings the bundled one back.
  `extension list` shows bundled packages, marked as such.
- **Discovery.**
  Every manifest is parsed strictly and offline.
  Invalid or misnamed manifests are reported and skipped.
  A missing root means no extensions.
- **Conflicts.**
  The whole set is checked atomically against the names the host itself takes (its own route handlers and reserved names), and against each other: the name, config types, handlers, executors, resource types, operations, families, work kinds, recurrences and schemas.
  Either every extension is admitted or none is.
- **Start.**
  - The command runs in the extension directory, in its own process group.
  - The environment is the B05 baseline (`PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `LANG`, `LC_*`, `TZ`, `TMPDIR`, `TERM`), plus the daemon variables the operator grants that package by name (`settings.extensions.<name>.pass_env`, [process environment](../extension-packaging/#process-environment)), those set.
    No credential or Open Conduit setting reaches it, apart from the [container switches](#container-providers).
  - stderr goes to a bounded log, `<state>/logs/extensions/<name>.log`.
    It is truncated with a marker at 1 MiB.
  - The private state directory is `<state>/extensions/<name>`.
    It is a host-local cache, not in a backup bundle ([extension packaging](../extension-packaging/#writing-an-extension-with-the-sdk)).
- **Handshake.**
  - `initialize` refuses the extension when there is no common version, or when the returned manifest differs from the file.
    The comparison is semantic, not byte-for-byte.
  - `configure` sends the generation's entries and `kv: {stored, declared}`.
    The host checks that every registered source name, source namespace, family and webhook path stays in the extension's namespace and matches the manifest.
  - Deterministic refusals are never restarted: a version mismatch, a manifest mismatch or a KV downgrade.
- **Supervision.**
  A crash restarts the process with exponential backoff (100 ms to 30 s; the backoff resets after a minute of uptime), followed by `initialize` and `configure`.
  Open artifact writers are aborted.
  A call waits, bounded by its context, for a running process.
  New Work that can't start without the package waits too, as below.
- **A first start that fails** for any reason but a deterministic refusal is tried again with the same backoff for as long as something needs the package, with no apply or restart.
  Until it starts, the Events that reach its routes are [kept](../routing-lifecycle/#route-failures), its webhooks are answered 503, its gates refuse and Work that can't start without it waits, as below.
  The same holds for a refused package, until an apply or a restart starts it.
  `open-conduit doctor` names the package and says why it isn't running.

**Work that waits for a package.**
Work isn't started while a package its launch asks for something isn't running: its executor, its binding's resource, sandbox or container provider, the provider of a secret it is given, or a package that gives runs in its scope an environment (`run_environment`).
It stays ready, with no attempt made and no retry or budget spent, and starts once the package runs.
The Work's page and `open-conduit doctor` name the package.
A package that only adds operations to a binding holds nothing back: the run starts, and a call to one of them is refused until the package runs.

**Running on demand.**
The daemon runs a package's process only while something needs it.
A package is needed when:

- the configuration uses it, in any scope, enabled or not: an entry of one of its types, a route to one of its handlers, a binding of one of its executors or of its resource, sandbox or container providers, a binding (or one of its grants) given one of its operations, a binding naming a connection of one of its types, or a secret reference (a connection's or a scope's) of a scheme it serves;
- the host needs it: the webhook tunnel it runs (`settings.webhooks.tunnel` or `serve --tunnel`), the first-run setup while there is no config file, or the verifier of a stored trusted issuer.
  Checking a credential never starts a package; an admin storing an issuer (`PUT /v1/auth/issuers/{id}`) starts its verifier's package when it isn't running, at most once a minute after a failed start, and it stays up for the daemon's life;
- a timer of one of its recurrence kinds is armed, so the timer can fire or be cancelled;
- it is a resource or container provider whose state directory (`<state>/resources/<type>`, `<state>/containers/<type>`) holds anything, since the workspaces and containers it made must still be reconciled and swept;
- an execution may still need it (one live or parked, or finished with its resource exclusion not yet confirmed): one that ran on one of its executors, or whose binding used it in the generation that stopped using it.

What follows from that:

- **At start**, the packages the generation about to open uses, worked out from the manifests alone, start at once, so the start takes the slowest handshake, not their sum.
  The configuration's own validation then decides, starting any that were missed and stopping any started needlessly.
- **An apply** starts the packages the new generation uses before it is built; a failed build stops nothing.
  Only once the generation is active and every running package has had its `configure`, so that a package whose entries went has let go of what it held for them, are the packages it no longer uses retired: each leaves the running set, the generation is rebuilt without it, and then its process stops.
  One that executions may still need stops once they have finished, the same way.
- **A stopped package's** ingress sources are unregistered; the store keeps their checkpoints for its next start.
- **A package that isn't running is still validated by itself**, in a process started for `validate` alone with a throwaway state directory and stopped after a minute unused, so a candidate config that names it gets that package's own diagnostics.
  Its setup flow and setup probes start it for the call alone.
  Its playbooks and pages are manifest data, so they are available whether it runs or not (a scope offers a page only once it has an entry of the page's type, which starts the package).
- **What an operator sees.**
  `GET /v1/extensions` lists every installed package with its `version` and whether it is `running`; `extension list` shows the same when a daemon answers; doctor's `extensions` check lists each package that isn't running, and says of a running one the configuration no longer uses how many live executions it waits for.

### Executors across extension restarts

An extension crash is not an execution failure.
When the process restarts under a running `executor.wait`, or the new process doesn't know the run, the host calls `executor.recover` on the new process with the last metadata persisted through its run.

- Persisting recovery metadata is fenced by the run's lease, so an observer whose lease has been superseded is refused.
- A crash before anything was persisted, and `not_adoptable`, go to the scheduler's stop-and-retry policy.
- An `executor.recover` the extension never answers, because it crashed, is stopped or had no room for the call, counts as `adoption_unavailable`.
- Runs are addressed by unguessable host-assigned IDs.
  A closed run refuses persistence and resources, so a stale or restarted process cannot persist for an attempt the host no longer serves through it.
- When the host refused the persistence that made the extension's `executor.run` fail, the run fails with the host's own error.
  In the same way, a sweep that failed because the host's answer to `executor.known` failed carries the reason the host gave.

### Trust model

An extension process runs with the operator's user privileges.
**Process separation is fault isolation, not a sandbox.**
An extension can read and write anything the operator's account can, open network connections, and spawn processes.
Installing an extension is therefore the same trust decision as installing any program the operator runs.

[Certification](../extension-packaging/#certification) checks protocol conformance.
It cannot make a malicious extension safe.
The operator can make the trust decision enforceable: `settings.extension_trust` names the publishers (Sigstore identities) and digests they trust, and the host refuses any installed package outside it at install and at every start ([provenance](../extension-packaging/#provenance)).

What the host does enforce is the protocol surface.
Every extension-to-host call is bound to the identity the host started the process with, never to anything the extension sends ([authority and scoping](#authority-and-scoping)).

Restarts cannot widen authority.
A restarted process gets the same identity.
Causal chains, leases, KV layout records and canonical ingress identities all live in host storage, so a restart neither resets a chain nor revives a superseded lease.

### Event payload schema evolution

The payload schema identifier is `<base>.v<N>`.
The manifest's `provides.schemas` declares each base, in the extension's namespace, with the versions the running release can read, in strictly increasing order.
The last of them is the version it writes.
Persisted envelopes are immutable: the host never rewrites a stored Event.
The host classifies a payload deterministically:

| Status | Meaning | Outcome |
| --- | --- | --- |
| `foreign` | absent, or outside the extension's namespace | passed verbatim; reading it is a data contract |
| `current` | the version the extension writes | passed |
| `upcast` | an older version still listed | passed verbatim; the extension upcasts it to the current version (the SDKs chain upcasters) before its code sees it |
| `retired` | own, older than every listed version | not passed for decisions |
| `newer` | own, newer than the written version (persisted before a downgrade) | not passed for decisions |
| `undeclared` | own namespace, undeclared base or no version suffix | not passed for decisions |

**Reads.**
The host applies the gate before any call, so an unreadable payload never depends on what a process does with it.
`route.match` answers "no match", so the event falls through to later routes or the unmatched disposition, as for any non-matching route.
`dependency.filter` answers false, `event.render` falls back to generic rendering, and `event.describe` isn't asked about it, so it goes by its type.
Executors receive their inputs verbatim, because executors are generic.

**Writes** are strict: every payload an extension produces must be absent or the current version of one of its own schemas, otherwise it is refused with `unreadable_schema`.
This covers ingress observations and events, `event.accept`, emissions, recurrence occurrences and armed timers.

**Ingress identity is part of evolution.**
Core binds an observation's `(item, version)` and `(source, delivery)` to a canonical signature of the envelope.
A release that changes the payload for unchanged items must therefore mint new observation versions and delivery IDs, for example by including the schema version (`rev.s2`).
That re-observes each item once, as a visible change.
An extension that keeps its identities across a payload change gets core's deterministic `conflict` on every page: nothing is accepted and no checkpoint advances.

**Extension KV layout.**

- The manifest's `kv_version` (default 0) versions the extension's own KV layout.
  The host records the version the extension last reported from a successful `configure`.
- Starting a manifest with an older `kv_version` is refused before the process starts (`kv_downgrade`).
- For a newer version, `configure` carries `kv.stored < kv.declared`.
  The extension migrates before it configures, using ordinary precondition-guarded `kv.commit` batches, which must be idempotent.
  The host records the new version only after `configure` succeeds, so a crash mid-migration is retried at the next start.

**Rolling upgrades and downgrades.**

- There are no rolling upgrades.
  One daemon owns a state directory and runs one process per extension, so old and new releases never run at once.
  An upgrade stops the old process before the new one starts.
- There is no automatic downgrade.
  Once a release has migrated KV, the older release is refused.
  The operator restores a backup taken before the upgrade ([backup bundles](../backup-bundles/)) or reinstalls the newer release.
- An older release that does run against newer events, with an unchanged `kv_version`, answers them deterministically as `newer`.
- Retiring a version is a release decision, and events still in use should be re-observed first.

## Route traces

A route trace (`POST /v1/scopes/{id}/route/trace`, `open-conduit route --trace`) asks every route how it would decide a hypothetical Event, so `route.match` is called for Events that never happen, as often as an operator asks.
The host calls it outside any transaction.
A handler must therefore be free of side effects: it decides from its input alone and records, sends, counts and caches nothing.
Routing may also call it again for the same Event after a revision conflict.
The `reason` it returns explains the verdict in a trace and never changes the decision.

A handler declared with `"samples": true` in `provides.routes` also answers `route.samples`: given the scope, the route and the host's clock (`now`), it returns named sample Events (`id`, `title`, `event`) that `GET /v1/scopes/{id}/route/samples` and `open-conduit route --samples` offer for a trace.
A sample whose data carries a time writes it as of `now`, not the process's own clock, so it traces the same under a test clock or skew.
The host drops a sample whose payload the extension may not write.
Like `route.match`, it must be free of side effects.

## Work display and wait descriptions

Operator views say what a Work is and what it waits for in the words of the source that knows, not by reading correlation keys or event types.
Core stores both and never interprets the text.
The fields below are part of `route.match`'s result.

**Work display.**
A match may carry `display`: `title`, a short `ref` (`#136`, `ENG-12`), `requester`, and up to 8 `links`, each a `label` and an http or https `url`.

- The router stores it on the Work in the same transaction that routes the Event, replacing what was there.
  A match without one keeps the current display, which the handler sees on the input's `work.display`, so it can add a link to what it already said.
- When a key attachment brings earlier input into the same routing pass, the displays apply in evaluation order: the Event's own first, then each earlier input's, each handler seeing the display it replaces, so a link one adds is not lost.
- `GET /v1/work` and `GET /v1/work/{id}` return it as `display`.
  Work whose source says nothing has none.
- A display describes the Work and decides nothing, so it is the one part of a decision that may draw on more than the input: what the extension already holds, such as a person's name its ingress read.
  The handler still calls no service.
  What it holds may be missing (a restart forgets what is in memory), so it falls back to what the Event says and keeps a better display the Work already has.
  While what it holds is unchanged, the same input gives the same display.
  Everything else in the decision comes from the input alone.
- `work.annotate` carries the display only to extensions configured for the Work's scope.

The bundled sources give:

| Source | Title | Ref | Requester | Links |
| --- | --- | --- | --- | --- |
| GitHub issue (and held issue) | the issue title | `#N` | the issue author | `Issue #N`, then `PR #N` once a PR's merge, close, checks or comment reaches the Work |
| Linear, Jira | the issue title | the issue key | the author | `Linear KEY` or `Jira KEY` |
| Slack thread | the first line of the first message, without mention tokens | | their display name, or the user ID when it isn't known | `Slack thread` |
| Schedule job | the job name | | | |

**Work context.**
A match that creates Work may carry `context`.
It becomes the new Work's context: what `read_context` returns, and what an executor reads per Work, such as the [Claude Code executor](../claude-code-executor/)'s `model` from its `models`.
When a route can start several Works on one item, each under a key of its own, `item` in the context's data names the item (`{"item": "issue/ENG-1"}`), and the executors' `branch` template uses it as `{key}`.
`ref` beside it says how something made for the item elsewhere refers to it, so that the item's own service links the two: `{"item": "issue/ENG-1", "ref": {"key": "ENG-1", "text": "Closes ENG-1"}}`.
`github.pr.create` ends a pull request's body with `text` when the body doesn't name `key`.
It applies only to Work the match creates and never changes an existing Work's context.

**Successors.**
For input of finished Work, the handler is called with that Work on the input (`work.state` terminal).
A match with `successor: true` opens new Work to succeed it: `create_id`, `kind`, `display`, `context` and `grants` describe it, and `attach_keys` are its own keys, at least one, the first being its generation key.
The core links it to the finished Work, gives it the input, and routes the finished Work's keys to it from then on ([runtime semantics](../runtime-semantics/), rule 9).
On input for Work that hasn't finished, `successor` means nothing.
Like any Work a route creates, the successor's `kind` must be one the extension declares (else the route fails as `undeclared`), with one exception: a successor of the finished Work's own kind carries that Work on and creates no new kind, so any route may ask for it.

**Renewed retries.**
A match with `renew: true` says the input is a reason to try again, from someone the route lets start the Work, such as an admitted person's message.
If the Work's automatic retries are spent, it gets a fresh retry budget and the input starts an attempt; otherwise the input waits for a manual retry.
On any other Work it means nothing, and it lifts no hold or cancellation ([retries](../execution-scheduling/#outcomes-handoff-and-retry)).
Leave it out when the route can't tell who sent the input, and for automated news, which would restart Work that fails every time.

**Waking from any wait.**
A match with `wake: true` says the Work must always hear this input, such as an admitted person's message.
Waiting Work wakes for it whatever its Wait matches, so what an agent chose to wait for can't leave a person unanswered; input queued during the turn that then waits does the same.
Without it, input a Wait doesn't match is kept as context until something else wakes the Work.
It lifts no hold and no causal refusal, and means nothing with `deliver: "none"` or on Work that isn't waiting.
A host from before it ignores it, so a Wait should still list the types it expects.

**Input only a route may take.**
An Event no route takes still ends a Wait it matches, so `route.match` can't be all that keeps something from the Work: the config may have no route left to ask.
An ingress marks such an Event with `route_only: true`, for example a comment by someone its entry doesn't admit.
If no route takes it, it stays in the Work's history with the `attach` disposition and ends no Wait.
A route that takes it decides as it would without the mark.
The mark is no part of an observation's identity, so the same version may be sent with another one once the config changes, and the host keeps the one it first accepted.

**Work grants.**
A match that creates Work may carry `grants`: the names of the bound binding's [grants](../config-management/#binding-grants) the new Work opts into.
They are stored on the Work and never change.
A scope's bindings carry their `grants` over the state reads, so a package can offer them.

**Who asked for the Work.**
A match that creates Work, or a successor, may say who asked for it in `requested_by`, so that a [budget for each person](../execution-scheduling/#budgets) counts it.
It is `kind:id`, at most 320 characters, where the kind is the extension's name and the ID is one that nobody else on its service has, such as a user ID, not what they are called.
The Event's `actor` may be named instead, for Work an operator asked for by hand; naming anybody else fails the route as `undeclared`.
Leave it out for Work nobody asked for, such as an alert or what a bot opened.
A successor without one has its predecessor's.

**Input for waiting Work** goes where its Wait sends it (it wakes the Wait or is queued as context) without a route policy, but the router still evaluates the routes, for its display and `wake`: a match's display replaces the Work's, under the same limits, and nothing else about the decision applies.
A route that matches nothing leaves the display as it is.
Input whose route errs isn't the Wait's to take until the route has answered, and holds nothing else up meanwhile ([route failures](../routing-lifecycle/#route-failures)).

**Open Work without a display**, from before route displays, gets one once per store when the daemon starts.
The router reads each such Work's last 50 Events on its keys and its first, and asks the routes about them newest first until one gives a display on its own.
It then replays the Events after that one, so each can add to it.
No source service is called, and a route that gives nothing leaves the Work without.

**Wait description.**
A wait request may carry `description` (`operation.wait` result `wait.description`; the builtin `wait` input `description`, and `os wait --description`).
The toolbelt stores it on the Wait when it is declared, cut to its first line within the limit, so an agent's or an extension's text never fails the wait.
A timed Wait given none is described there as `until 25 Oct 2026 09:00 UTC`, which outlives its timer.
The description never changes afterwards.
`GET /v1/waits` returns it as `description`, with `due_at` while the Wait's timeout timer exists.
`github.wait` and holds describe the conditions in words (`checks on PR #137`, `PR #12 to merge, or 25 Oct 2026 09:00 UTC`).
`human.ask` says `a person's answer` without repeating the question, which may be private.

**Wait progress.**
The extension whose operation declared a Wait (`operation.wait`) owns it.
While the Wait is active, its owner may set a short `progress` line beside the description ("3 of 7 checks finished") with `wait.progress` (`work_id`, `progress`).

- It names the Work, not the Wait: a Work has at most one active Wait, and the extension knows its Work from the wait it planned.
- The host cuts the text to one line within 120 bytes and never reads it; `""` clears it.
- A Work whose active Wait another extension declared, or a builtin `wait` declared (no owner), is refused as `unauthorized`; a Work with no active Wait as `not_found`, so a woken or cancelled Wait keeps the progress it had.
- `GET /v1/waits` returns it as `progress`.
- GitHub supplies it for `pr:N:checks` from each pending observation of the head the Work waits on (`1 of 2 checks finished, 1 failed`); a required check that has not reported counts as unfinished.

**Limits.**
Every display field is one line of UTF-8 without control characters: title 200 bytes, ref 40, requester 100, link label 60 (required), URL 2048; a display needs a title or a ref.
A wait description is cut to 200 bytes.
A display that breaks a limit is never truncated into something its source did not say, and never stops routing: the router drops it, keeps the Work's current display, routes the Event as usual and records why in the Event's route record (`GET /events/{id}/route` field `display_refused`).
A package's is dropped before that, and the host logs the extension, handler and reason.
Certification fails a route case whose display breaks a limit or links anywhere but http or https.

## Provisional decisions for user review

1. JSON-RPC 2.0 over stdio, line-delimited, standard library only, symmetric, rather than go-plugin/gRPC.
2. Integer protocol versions negotiated in `initialize`, with a deterministic refusal on mismatch.
3. The manifest file name, its fields, and the namespacing rule: identifier names are `name`/`name-…`, dotted names `name.…`, sources `name/…`.
4. Bounded in-transaction callbacks (250 ms, no reentrancy) for the four existing pure callbacks, rather than restructuring core.
5. KV through precondition batches (`kv.commit`) rather than interactive transactions.
6. Disposable processes with no reattach.
   Crash means restart plus `executor.recover`.
7. State reads limited to the extension's configured scopes.
8. Limits: 16 MiB messages, 256 KiB chunks, 64 in flight with an `overloaded` refusal, plus 16 reserved for control calls; `executor.wait` takes no slot.
9. Playbooks as a manifest-declared directory: a first-party convention for agent executors, not a core concept.
10. The listed cross-extension couplings stay in-process and are not offered to subprocesses.
11. The install location `<config dir>/extensions/<name>/`, with the directory named after the manifest.
12. The trust model: process separation is fault isolation, not a sandbox; the host enforces only the protocol surface.
13. A subprocess mints a causal root only through ingress or a parentless `kv.commit` Emission of its own families; `event.accept` requires a parent in a configured scope.
14. Payload schemas `<base>.v<N>` declared per base with readable versions.
    The host gates reads deterministically (no-match, false, generic render).
    Writes must be current.
    Envelopes are never rewritten, and older versions are upcast in the extension.
15. A payload change requires new observation and delivery identities (include the schema version).
    Otherwise core's canonical-identity conflict applies.
16. `kv_version` with host-recorded migration and no downgrade.
    There are no rolling upgrades.
17. Executor re-adoption after an extension crash happens inside the host adapter, through the run's fenced persistence.
18. Fallbacks for the in-transaction calls that cannot fail a transaction: a dependency filter with no answer is asked again on a later pass (an extension's own refusal counts as false), and trigger selection falls back to the first input.
19. Reentrancy is detected by holding every callback while an in-transaction call to that extension is outstanding: an answered call releases it to be served, and an expired one refuses it with `reentrant_call`.
    Refusing every overlapping callback outright would fail unrelated toolbelt calls.
    A handler that hangs while an unrelated callback is held is reported as reentrant rather than as a timeout; both abort the transaction with a retryable error.

Packaging, SDK and certification: decisions 21–32 in [extension packaging](../extension-packaging/#provisional-decisions-for-user-review).
