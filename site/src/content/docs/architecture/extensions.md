---
title: "Extension, execution and observability contracts"
description: "Decision B03: the public contracts for ingress, executors, the toolbelt and lifecycle telemetry."
---

This page records decision B03: the public Go contracts that extensions and executors implement and the core relies on.
They cover ingress, route handlers, executors, the execution toolbelt and lifecycle telemetry, and supplement [B02](../domain-storage/).
They live in [`extension`](https://github.com/open-conduit/open-conduit/tree/main/extension) and [`observability`](https://github.com/open-conduit/open-conduit/tree/main/observability), and the shared suites in [`conformance`](https://github.com/open-conduit/open-conduit/tree/main/conformance) are their executable form.
They are in-process Go contracts, which the [extension subprocess protocol](../extension-protocol/) (B08) carries over the wire.

Observability is a **required fifth cross-cutting contract**, alongside ingress, executor, toolbelt and storage.
It is not a sixth primitive.
The contract defines the correlation and reporting boundary without depending on an SDK.
The OpenTelemetry mapping and export pipeline are described in [lifecycle telemetry](../observability-history/).

## Ingress identity, observations and recovery

**Push and reconcile.**
An ingress implements both `Push` and `Reconcile`, even if its only family can't be re-derived.
The runtime never reconciles a source with no recoverable family, so its `Reconcile` may return an empty complete snapshot.

- Its registration declares each event family as recoverable or gives a concrete loss limitation, and every family it emits must be declared.
- A one-shot POST with no readable history behind it is not recoverable.
- Each recoverable family must establish its own readable history, permissions, retention and recovery horizon.
  A claim that a whole service is recoverable is insufficient.

**Source identity.**
`Source.Namespace` is a stable, configured namespace for an account or resource, and trusted configuration supplies the Scope.
Account identifiers determine identity and credentials don't, so changing credentials cannot generate new logical events.
Two Scopes watching the same external source must coordinate ownership, and must not silently duplicate it by changing its identity.
B02's correlation ownership stays global within the namespace.

**Observations.**
An observation holds an opaque item ID, a version token used only for equality, and its canonical Event.

- Adapters normalise payloads, timestamps, event family and `(source, delivery_id)` identically for push and reconcile.
- The version must distinguish recurring transitions such as A → B → A.
  A content hash alone can't tell the two occurrences apart.
- Occurrence time is external time.
  Receipt time is when the input was actually received, and may differ between transports.
- The internal Event ID and receipt time are not deduplication identity: on overlap, B02 returns the first accepted envelope.
- Several distinct events in one delivery get distinct, stable delivery IDs, for example delivery/item/change.
  Thread correlation never serves as event identity.

**Acceptance belongs to core.**
Recoverable push deliveries yield observations.
Families that can't be re-derived yield direct Events and state explicitly what is lost before acceptance.
Push normalisation and reconciliation perform no coordination writes, and their return values do not acknowledge acceptance.
Core validates the envelope and declarations, accepts durably, and only then acknowledges the delivery.
Transport authentication and HTTP response mapping belong to service implementations and not to these payload contracts.

**Complete scans.**
`Scan` carries the source, generation, page cursor and last durably stored checkpoint.
`Snapshot.ScanID` identifies one consistent generation, in which no duplicate item carries conflicting versions.

- A provider must use a service snapshot token or an equivalent complete scan and revalidation strategy.
- If it cannot prove coverage (permissions, rate limit, retention, truncation, failed pagination or a changing dataset), it returns an error or an incomplete scan.
- An empty page is not itself completion.
- `Complete=true` is permitted only on the last page, with no next cursor, and certifies coverage of the entire configured source across all pages.
- The exception is an item the provider came to and could not read.
  A page names it in `Unread` instead of failing, and the host then takes the scan as covering everything else, with nothing absent ([event ingress](../event-ingress/)).

**Absence.**
Core compares opaque item and version pairs and never examines service payload fields.
It stages incomplete generations apart from the authoritative previous snapshot.
No absence is inferred and no authoritative snapshot is replaced until a generation is complete.

- A complete scan yields the changed canonical Events and the IDs of observations now absent.
- Absence is a generic observation change, **not permission to delete or finish Work**.
  Domain routes decide what it means.
- The runtime represents it as `core.ingress.absent`, carrying the source, item and last version, with a delivery identity derived from the scan generation and item.
- The envelope keeps the last canonical observation's correlation key, and its explicit Work ID when present, so it reaches the same objective even when item identity differs from correlation identity.
  It does not attribute the absence to an earlier Execution.
- Where the exact external deletion history matters, adapters expose a canonical tombstone observation or event instead, because absence cannot invent the external deletion time.
  Tombstones stay discoverable for the provider's declared replay horizon.

**Generations and crashes.**
Staging, checkpoint advancement, acceptance of the resulting Events and publication of observations use B02 transactions and KV.

- Core may durably stage pages and their cursors before completion, but incomplete staging cannot trigger absence.
- If an item turns up on two pages with different versions, core keeps the later page's, accepts the generation's changes, and withholds absence and the checkpoint until a generation isn't overlapped by a change.
- Failed pages cannot advance a checkpoint.
  A page that keeps failing costs its generation, and core starts a new one.
- After a crash core resumes the saved generation if it is valid, or discards only the staging and starts a new one.
- Generations are serialised per source and Scope.
- Push events can be accepted during a scan but cannot rewrite its staged snapshot.
  A later reconcile resolves newer external state, and delivery deduplication prevents duplicate Events from the overlap.
- Reconcile is not a total order of external history, and cannot recover transitions the provider no longer exposes.

### Adapter rules from the real ingresses

These points hold for every adapter:

- An adapter may derive the version from the whole normalised envelope, as long as content that marks an occurrence distinguishes lifecycle recurrences (for GitHub, `closed_at` and the reopen generation).
  Recurrences of attributes alone, and the adapter's own projection writes, are then deliberately not separate observations.
- The runtime publishes a generation's changes in lexical item order, so adapters nest dependent items (comments) under the item that may create Work.
- Transport authentication wraps delivery metadata carried in headers into the Delivery body at the webhook boundary.
  The payload contract is unchanged.
- A push transport whose authentication boundary is its authenticated connection and not a signature (Slack Socket Mode) acknowledges envelopes only after durable acceptance, exactly as an HTTP status is.
- A family that can't be re-derived and never accompanies an observation in one delivery (Slack's push-only deletions) is tested through the optional `OneShot` delivery of `conformance.IngressFixture`.
  The canonical delivery must then yield exactly the canonical observation and no direct Event, and the one-shot family is checked from `OneShot`.

## Executor lifecycle and continuity

**Outcomes.**
`Run` starts one attempt and returns a `RunHandle`, whose `Wait` observes its structured `Result`.
Four outcomes are valid: completed, failed, waiting and handoff.
An executor's transport or process error is distinct from a declared failed outcome, and neither silently completes Work.
B02 defines how state is persisted, and [B04](../runtime-semantics/) decides retries and wakes.
Shell exit status and agent result parsing must translate into this common surface.
Usage has optional token counters and an optional finite, nonnegative cost with a currency.
A missing measurement stays absent and never becomes a false zero.

**Inputs.**
`RunRequest.Inputs` is the batch presented to this attempt in acceptance order, including ordinary context before a wake.
`Trigger` remains the selected Event, which on Resume is the wake winner, and recovery restores the same durable batch.
The immutable `Execution.TriggerID` records the attempt's original trigger.
The runtime keeps separate causal ancestry when a parked attempt resumes.

**Retry hints and permanent failures.**
An executor's error may implement the optional `RetryHintProvider`, which returns `RetryHint{ResetAt}` and needs `extension` alone.

- A nil reset means a limit whose end is unknown, and waits thirty minutes.
  A passing refusal that names no time should carry no hint, so the configured retry delays apply.
- Core validates the timestamp, applies generic backoff and keeps a bounded failure budget.
  The callback runs outside coordination transactions.
- Classification and error text specific to a provider stay in the executor.
- A failed result whose account is at its usage limit says so in `Result.Limit`, with the reset and the model family it is on when known.
  Core then [holds the Work](../execution-scheduling/#usage-limits) and every other on that account, and applies no retry or hint.
  It needs the executor to name the account (`AccountExecutor`); without that, only the Work itself is held.
- A failed result whose account's service didn't answer says so in `Result.Outage`, with what to call the service.
  Core [holds the Work](../execution-scheduling/#outages) in the same way, with every other on that account, and tries again until it answers.
  Never report what the agent's own commands and tool calls met.
  `RunRequest.Answered` tells core at the first answer that the service is back, so that other Work needn't wait for the turn to end.
- A resource provider that failed because a service it needs didn't answer returns an `OutageError` naming that service, and core holds the Work until it does.
  A container provider whose engine didn't answer does the same.
- Any result can say in `Result.Plan` how much of the account's plan the provider told the turn is used, and when.
  Core keeps the latest reading for each account that the executor names, and shows it in `GET /v1/plan-usage`.
  Leave out what the provider didn't say, and never report it as 0%.
- A structured *failed* result can carry a hint in `Result.RetryHint`.
  Core applies it like a `RetryHintProvider` error, but the observed result also establishes that the attempt finished, so no uncertain hold remains.
- A failed result can instead be `Permanent` (`permanent` on the wire): the binding, its resource or the executor's own config is wrong, and the next attempt would fail the same way.
  Core then arms no retry and spends the Work's failure budget at once ([outcomes and retry](../execution-scheduling/#outcomes-handoff-and-retry)).
- `ValidateResult` rejects a hint or `Permanent` on any other outcome, and the two together.

**Explaining a failure.**
A failed outcome's summary should say in a person's words what went wrong.
Its data may also carry the strings `detail` (what happened) and `remedy` (what the operator can do next).
The web view shows all three as given, on the Work page and on an extension's page wherever the turn's failure appears.
Core never reads an executor's own reason codes, so the wording, and keeping credentials out of it, is the executor's.

**What it ran in.**
`Result.Workspace` lets every executor report the resource it ran in for history, and `Resource.Summary` is a provider's one-line description of it.
`domain.Binding.TimeoutSeconds` carries a binding's deadline.

**Capabilities.**
Capabilities advertise mechanical interrupt, inject, resume, workspace and exactly one toolbelt transport (`mcp`, `cli`, `sdk` or `none`).

- `ValidateBinding` rejects unavailable requirements, unknown transports and advertised controls lacking their optional Go interfaces before any execution is scheduled.
- An empty required transport means no transport constraint, and `none` explicitly requires none.
  A reporting route must require its selected transport.
- An active inject or interrupt policy implies the corresponding capability, or an explicit fallback ([B04](../runtime-semantics/#active-event-policies-and-acknowledgements)).
- There is no inferred fallback and no semantic "coding ability" label.

**Run context.**
It contains a snapshot of the Scope's configuration, the secrets resolved for this execution, the toolbelt endpoint and token, and two optional brokers bound by the host.
`ResourceBroker` is nil when the binding has no resource, and `SandboxBroker` is nil when it has no sandbox.

- No workspace is required.
  [B07](../workspaces/) owns how resources are acquired, set up and cleaned up: `ResourceProvider` gives idempotent acquisition per owner, recorded before creation, `Lookup` without creation, and `Reconcile` driven by the host from durable owner state (terminal plus confirmed exclusion).
  Core only passes the broker through.
- A sandbox is a launch wrapper ([B09](../sandboxes/)).
  An executor advertising `Capabilities.Sandbox` hands the argv it would run to `extension.WrapLaunch` with its needs, and proves a recovered segment with `extension.AdoptSandboxed`.
  Core passes the broker and records only the plan's digest and summary with the segment.
- Shell presents `OS_ENDPOINT`, `OS_TOKEN` (with a replaceable `OS_TOKEN_FILE`) and `os` on PATH.
  MCP and SDK present the same operations and authority.
  `none` receives no usable toolbelt credentials.
- Context secrets, tokens and resource internals must never enter logs or lifecycle attributes.

**Continuity.**
Executor continuity is private, keyed by Work ID, and must be separated by executor and connection namespace.
The executor owns resume versus fresh, session identifiers and the economics of handoff.

- Core persists small, opaque recovery metadata through the fenced `PersistRecovery` callback.
  This must succeed before a launched handle is acknowledged, and a callback failure cannot return a successful launch.
- Executors must close any crash window between launch and persistence: by recording intent before launch, using a deterministic, discoverable handle, or cleaning up an unacknowledged launch.
- Large transcripts use artifacts.
- An executor never leaves output out of a result without saying so.
  `Result.OutputError` is one line for people on what the attempt wrote that `Artifacts` lacks, and why.
  It is recorded on the turn's segment whatever the outcome and whoever declared it.

**Recovery.**
`Recover` receives the same Work and Execution identity, the executor's own metadata and newly claimed authority.
It adopts an existing detached attempt, or returns its already finished result through a handle.

- Unknown, dead or unverifiable metadata returns `ErrNotAdoptable`.
  Core then decides on retry or failure, and new attempts use `Run`.
- When it couldn't find out, because the container's provider didn't answer, say, it returns `ErrAdoptionUnavailable` and changes nothing.
  Core leaves the attempt running and calls `Recover` again.
  `AdoptionError` makes the right one of the two from what a sandbox or container broker answered.
- It **never launches a replacement**, and core never interprets the metadata.
- The executor must replace the old process credentials with the new token before allowing further mutations.
  Old credentials stay fenced even if an old process lives.
- Adopting requires acknowledging the identical metadata again under the new lease (`PersistRecovery`).
  The scheduler fails an adopted handle that wasn't, and the shared executor case rejects such an executor.
  Replacement metadata is rejected.

**Resume and cancellation.**
The `resume` capability is about continuing a parked wait, and is independent of adopting a detached attempt.
`Resume` has the accepted wake Event as its trigger, the same attempt, and a new lease and token.
A wait by an executor that can't resume ends the attempt, and the wake creates attempt N+1.
Cancelling `Wait` only cancels observation.
Explicit interruption or cancellation policy controls the process.

**Injection.**
`Inject` has three answers: `nil` (accepted for delivery), `extension.ErrNotAccepting` (definitely not delivered) and any other error (ambiguous).
Success must not be treated as proof of consumption.

- A finished result carries that proof in `Result.ConsumedInputs`, the Events the running process demonstrably took in, on every outcome.
- Core consumes each named input, as it records the result, only if it holds an accepted inject intent for that execution and the input is still pending.
  Other IDs are ignored, so the field grants no authority.
- An attempt that declared a wait or an outcome consumes only what it had taken in by then, which the optional `extension.IntakeExecutor` answers as it declares.
  An executor without it has all its injected input presented again after such an attempt.
- An executor whose next attempt may start without the conversation that took an input in keeps that input itself and shows it to the new conversation (`extension.MergeInputs`), since core presents it no more.

[Generic inject acknowledgement](../runtime-semantics/#generic-inject-acknowledgement) settles races between acknowledgement and completion.

**Stop and attach.**
Two further optional interfaces are public: `StopExecutor`, which gives evidence of a physical stop before `ConfirmStopped`, and `AttachExecutor`, the operator's attach control.
With nothing to attach to, it returns `ErrNothingToAttach`, which is `nothing_to_attach` on the management API.

## Toolbelt authority and registration

`Toolbelt.Call(token, call)` is the one surface executions face.
`TokenIssuer` and `Registrar` are trusted registration and runtime interfaces.

**Registration.**

- Registrations declare the in-process `ContractVersion=1`, never a storage-capability flag.
  `protocol.Version` versions the subprocess wire separately.
- Registration is atomic: names and event types are declared before binding, and duplicate owners and reserved builtin names fail without a partial registration.
- An extension operation requires a registered handler, an explicit token operation allowlist and a route and executor the user bound.
  Registering an operation grants no privilege.
- Handlers receive validated authority and opaque input, never the raw token, and domain behaviour stays in them.
- Any Events they emit must pass the same checks on declared family, authority and causation as the builtin emit.
  No handler gets trusted control-plane authority by virtue of registration.
- Remote side effects run outside storage transactions, use adapter markers for ambiguous writes and reconcile their results.
  An operation performing external writes must revalidate authority for each later coordination mutation, because a successful initial check cannot grant authority that is valid indefinitely.

**Tokens.**
They are unpredictable, issued per execution and lease epoch, bounded in lifetime, revocable, and never logged or persisted as plaintext coordination payloads.

- A fresh token is issued after claim, recovery or resume.
  Expiry is exclusive.
- Scope, Work, Execution, operation allowlist, revocation and the B02 lease are validated on **every call, including reads**.
  Token validity alone is insufficient.
- Park, termination, cancellation, lease release or expiry, and supersession invalidate access immediately.
- Optional request IDs are assertions that narrow the token's target and cannot switch it.
- A token grants neither neighbouring Work in the same Scope nor another Scope.
- No unauthenticated request becomes a nil storage Guard.
  Transport and local endpoint authentication are [B05](../config-management/#local-transport-discovery-and-authority).

| Operation | Required behaviour |
| --- | --- |
| `emit` | Only declared and allowed event types. Preserves the client's idempotency delivery key. Trusted execution source, Work, Execution and trigger causation. Rejects forged parents or targets and unowned correlations. Commits before acknowledgement. Root Events cannot be submitted through execution authority. |
| `create_work` | Creates a child with the current Work as its immutable parent, in the current Scope. Rejects a foreign Scope or parent, conflicting keys and a kind the authority's `WorkKinds` doesn't grant. Refuses a correlation key in an extension's or the core's namespace with `OperationError` code `key_not_yours`, because the child would take the news that arrives on it. Preserves causation through an accompanying accepted `core.work.created` Event in the same transaction. IDs are allocated before commit for retry safety. The parent hears the child's end as `core.work.child.ended`, a result the child hands back while it stays open as `core.work.child.reported`, and a failed run that nothing will retry by itself as `core.work.child.failed` ([child Work](../routing-lifecycle/#child-work)). |
| `cancel_work` | Cancels child Work whose parent is the current Work, in the current Scope, that hasn't ended. Refuses any other as unauthorised, and an ended child with `OperationError` code `work_ended`. Records the cancel on the child as a `core.work.child.cancel` Event, from a source no execution can emit from and with the trigger's causation, in the transaction that cancels it, so the parent hears `core.work.child.ended` in state `cancelled` ([child Work](../routing-lifecycle/#child-work)). |
| `wait` | Current Work and Execution only. B02 match and timeout registration and the release of state and authority are atomic. An executor that can resume parks, and others end waiting. Races between Events and wakes, and subscriptions across Work, are [B04](../runtime-semantics/#wait-registration-observation-and-exactly-one-wake). |
| `declare_outcome` | Validates the structured outcome, fences persistence and releases the attempt's authority. Work completion and retry are runtime policy. Waiting requires the `wait` operation's predicate and timeout, and cannot be declared without registration. |
| `read_context` | Returns only accumulated context authorised for this Work, never neighbouring Work, raw secrets, tokens or executor continuity metadata. |

The production [toolbelt](../toolbelt-management/) records `wait` and `declare_outcome` as fenced declarations per epoch that release toolbelt authority immediately.
The registration or outcome is applied when the trusted host observes the segment finish or suspend, because a client's request alone is not exclusion proof.
The declared exclusive watermark ensures that registration scans back over everything accepted in between.

Core derives causation from the current trusted trigger, never from roots the client selects, and child creation and timeout Events carry that ancestry.
Emission does not bypass core's limits on chain depth and per-chain rate ([B04](../runtime-semantics/#causal-bounds-and-rejection-evidence)).
Production implementations join all coordination changes in the fenced B02 transaction.

### Extension operation surface

Extensions extend the toolbelt through contract pieces that know no domain, and none adds a domain type ([engineering tools](../engineering-tools/)):

- **`Operation.Wait`** is an operation whose handler returns a `WaitPlan`, declared like the builtin wait.
  Its `Dependency` is a B04 dependency subscription with an opaque filter and `FromNow`, and `Registration.DependencyFilter` is a pure filter core evaluates inside the reconcile transaction.
- **`CallRequestID(ctx)`** is the caller's request identity, for stable intent IDs.
- **`OperationError`** is a safe refusal the handler wrote (a code and a message), returned verbatim instead of a generic failure.
- **`Operation.Serves`** names a capability a handler answers ([below](#served-capabilities)).
- **`Operation.SecretOutput`** names the top-level fields of a handler's output whose string values are secrets ([below](#secret-outputs)).
- **`Operation.Answers`** names the Event types a call answers, as `slack.reply` does `slack.message.human`.
  An executor can then tell its agent before a turn ends that nobody has been answered.
- **`Operation.Guidance`** is optional Markdown, at most 4 KiB, telling an agent when and how to use the operation.
  An extension describes its own operations this way, so a playbook never has to describe another extension's.
- **`Operation.Summary` and `Operation.Input`** are one line, at most 200 bytes, on what the operation does, and the JSON Schema of its input's data, an object.
  The toolbelt does not check calls against `Input`, and each handler still decodes its own input.
  An installed package declares them in its manifest.
  The generated [operations reference](../../reference/operations/) renders them for every bundled extension and package.

`GET /v1/toolbelt/guidance` answers the guidance, summary, input and `answers` of the operations the caller's token is granted and current config still enables.
`os mcp` gives them to the agent through its `guide` tool, a page at a time.
Its MCP `instructions` carry them too when they fit in 4,096 bytes, and otherwise name the operations and say to call `guide`: a client may cut instructions short without saying so, as Claude Code does.

#### Served capabilities

An operation that serves a capability is routed by the capability's name and not by its extension.
The one capability so far is `git.credential`: git's credential request `{protocol, host, path?}` in, and `{username, password, expires_at?, url?, push_refused?}` out for a remote the extension owns, or `{no_credential?}` for any other.
With `push_refused`, a reason in words, the host signs in fetches and refuses pushes, and git prints the reason.
`no_credential` is a reason too, which git prints only if it can't reach the remote without one.
`protocol` is `https`, or `ssh` for an address the extension sends through the transport with `GitTransportSSHLayer`: the host signs in over `https`, so the answer must then give the remote's `https` address as `url`.
The host asks for it when a run's git opens a session for a remote, so GitHub, another code host or an installed package can each serve git for its own remotes.

- **An operation can say that what it answers only reads** (`read_only`), such as a git sign-in that can't push.
  When that holds of every such operation a run is granted, the host tells the run's resource provider (`provider.acquire`'s `read_only`), which then doesn't keep the workspace for what the run left in it, or report it lost.
  It is a statement, not a check: the credential itself must be unable to write.
- **The host alone may call it.**
  For [git's transport](../toolbelt-management/#git-transport) the host calls each operation that serves the capability, the token is granted and current config still enables, in grant order, until one answers, and each call is authorised as usual.
  The host says it is calling for the capability (`ToolCall.Capability`, set only by the host), and the toolbelt serves such an operation only to such a call.
- **Every other call is refused `capability_only`**, with what to do instead, before any gate.
  So is any `POST /v1/toolbelt/call` that names a `capability`.
- **No request from the run gets a capability's answer**, and the run's git never holds the credential: the host signs git's requests in itself.
  This is an authority boundary, put at the host.
- **Agents never see it.**
  The operation's summary, input and guidance aren't served to agents, and its result is never kept for replay.
  Gates are told the capability (`GateCall.Capability`), so they can speak to the agent in its own terms.
- **An installed extension takes part the same way.**
  Its operation declares `serves: git.credential`, and its run layer sets the transport's three git config entries.
  A TypeScript extension writes the `GIT_CONFIG_*` entries itself.

`GET /v1/toolbelt/serving?capability=` answers which operations the caller's token is granted, and current config still enables, serve a capability, in grant order.

### Translated emissions

`Operation.Emit` is a **translated emission**, set instead of `Handler` or `Wait`.
The handler returns an `EmitPlan`: an Event giving only type, delivery identity, optional occurrence time, key and data, plus a pure `Commit` callback.
The toolbelt accepts that Event exactly like the builtin `emit`:

- a family the same registration declared, which the token allows;
- trusted `execution/<id>` source and trigger causation;
- the limits on chain depth and per-chain rate.

In the same transaction it writes the commit's `Record`s, only when the Event is newly added.
They must stay in namespaces equal to the registration name or under `name.`.
It returns the commit's output.

A key the current Work does not own must lie in the registration's own source namespace (`name` or `name/…`).
The Event is then addressed to that key and not to the emitting Work, so the registration's own route can give it Work, while source and causation still record the emitter.
Presetting identity, source, causation or target is refused, and nothing a refused plan names is committed.

**Cited causation.**
`EmitPlan.Cause` may name an accepted Event the emission derives from, instead of the attempt's trigger.

- The cited Event must be in the emitting Work's Scope and have a key in the registration's own source namespace.
  Anything else, a missing Event included, is refused (`ErrUnauthorized`).
- The new Event's causation is the cause, and it joins the cause's chain.
  Its depth is one more than the deeper of the cause and the trigger, checked against the stricter limit, and it is charged to both chains' per-minute budgets.
- Citing therefore never shortens a chain or escapes the trigger's limits ([runtime semantics](../runtime-semantics/#cited-causation)).

**Identity across executions.**
`EmitPlan.Once` names the emission's identity across executions, in at most 1024 bytes.
A translated emission's own identity includes the execution, so without `Once` the same thing emitted by two executions is two Events.

- The toolbelt records it, per registration and Scope, with the Event it first accepts under it, in the accepting transaction.
- A later plan with the same `Once` and the same Event (type, key and payload) is that first Event again: nothing is accepted, no causal budget is spent, no records are written, and `Commit` sees `Added` false.
- A plan with the same `Once` and a different Event is refused with code `once_conflict`.
- `Once` therefore names a revision and not something that changes, and content is never hashed to tell edits apart.
  An extension recording edits puts the revision in `Once`.

### Secret outputs

An operation whose answer is a secret the run needs, such as short-lived cloud credentials, declares which of its output's fields are secret (`Operation.SecretOutput`).
The run gets the answer, and the host keeps it out of everything the run publishes:

- **No replay.**
  The toolbelt never keeps the result for replay, so a retried request ID runs the handler again, as for an operation that serves a capability.
- **A record of what was served.**
  Before the answer goes back, the host records the declared fields' string values under the calling execution, in memory only.
  An answer whose data is not a JSON object, or a host without the record, is refused `secret_output_unscrubbable`, and nothing is handed over.
- **Scrubbing.**
  Every value served to an execution is replaced with `[REDACTED]` in what it publishes: its result's outcome summary and data, its workspace record, its live output, and each artifact the result names, such as the transcript, activity and output files.
  This happens before anything records the attempt's result, so a completed turn, a parked turn and a stopped turn's late result are all covered.
  A handle that gives the same result again gets the same scrubbed result.
- **Artifacts.**
  One that holds a value is replaced by a scrubbed copy, the plaintext is deleted, and an outcome that names the artifact by ID names the copy.
  One the host can't read or rewrite is not published, and is deleted.
- **What the run sends back.**
  Before the toolbelt checks or stores a call, it scrubs every value served to the calling execution from it: a declared outcome, an emitted Event, a child Work, a wait and any operation's input.
  This includes an extension operation that passes its input on, such as a PR comment, so a secret can't leave through the toolbelt either.
  Only the operation's name and the capability are kept as given.
- **Matching.**
  A value matches as it is, and, inside artifacts and payloads, also in its JSON-escaped form.
- **Telemetry.**
  The pipeline redacts the values of every execution still recorded.
- **Lifetime.**
  An execution's values are kept while the scheduler still holds it, so they outlive a park and a stop that isn't confirmed yet.
  Once it no longer holds it, they are forgotten.

The limits:

- **Restarts.**
  The record doesn't survive a daemon restart.
  A process adopted after a restart publishes what it printed before as it is.
- **The executor's own files.**
  An executor's working files on the host, such as Claude Code's records of a run, keep what the process printed until retention removes them.
- **The model.**
  The model saw the value when the agent printed it, and it can derive or transform it in ways a literal match won't catch.
  Scrubbing keeps the secret out of the record, not out of the run.

## Route handlers

`RouteInput.Route` carries the route being evaluated, including its opaque handler config, so one handler can serve several routes, one per binding.
`RouteInput.Scope` carries the effective routes, inherited ones included, and `Work.Route` names the one that created the Work, so a handler can tell whose Work it is handed.
A registered handler can validate that config when it is loaded and applied (`config.Registry.HandlerConfig`).

A handler can also check the binding each of its routes binds (its executor and the capabilities it declares, operations and executor config), so it can refuse an agent it must not run.
The refusal is the diagnostic `binding_refused` with the handler's fixed reason.

An extension can answer another's named wait target, such as `job:<name>`, through the host's wait targets, without either importing the other.

## Setup hook

The optional `extension.Setup` hook lets an extension own its setup.
`SetupInfo` names a type and says what each of its flags does, and `Setup(ctx, SetupHost, args)` returns connections plus one Scope.
`open-conduit init <type>` hosts it with prompts, a browser opener, the secret store, a helper-command runner, offline validation and the merge, and never interprets service details ([operator setup](../operator-setup/#extension-owned-setup)).

## Required lifecycle telemetry

**Coverage.**
The required hooks cover:

- acceptance, deduplication and rejection;
- reconcile start, page, complete, partial and failure;
- route and binding decisions, including drop;
- Work transitions;
- Execution queued, start, park, resume, outcome and cancel;
- lease renewal, loss, recovery and adoption;
- wait register, wake and cancel, and timer arm, fire and cancel;
- toolbelt calls, emissions and rejections.

Every actual transition emits a record after its durable commit, with retries and duplicate exporter delivery identifiable.
Logs, metrics and traces must not imply that a rolled-back transition happened.
The runtime takes each committed transition's record from the durable writes themselves and exports it through a pipeline that never blocks and accounts for what it drops.

**Correlation.**
Every record includes its name, a trusted timestamp, Scope, causal Event and trace.

- Once associated with Work, it includes the Work ID.
- Every `execution.*` record also requires the Work and Execution IDs and the executor binding.
  Related route, emission, wait and timer records keep these fields whenever an attempt exists.
- Before association those IDs are legitimately absent, and the system must not fabricate them.
- An ingress scan or a rejection before acceptance uses a trusted ingress or control trigger Event to anchor the trace.
  Records of scans the host polls (`ingress.` prefix) have no trigger Event, so their source attribute and a trace derived from the scan anchor them.
  `Validate` accepts that anchor only for these records.
- `From` and `To` describe generic lifecycle states, and attributes explain a route's choice and reason and safe diagnostics.
- The runtime supplies correlation, never an executor's unverified payload.
- Recovery keeps the original trace and attempt and records the new lease epoch.
  Accepted wake and emission Events link the chain.
- High-cardinality IDs belong in logs and traces, not in metric labels.

**Usage and quality.**
Executors report usage and cost on that same execution correlation, and the shared `Measurement` carries the optional counters and currency.
Outcome quality and per-turn telemetry are extension metrics, which core does not interpret.

**Redaction.**
Opaque payloads, recovery state, request bodies, secret config and bearer tokens are excluded from telemetry.

- `Redact` copies attributes, filters sensitive keys and replaces known secret values before any exporter sees them.
- Identifiers and state names must be free of secrets at their source, because redaction cannot repair an identity without breaking correlation.
- Errors must be sanitised before becoming attributes.
- Artifact streams need their own redaction policy, from their producer.

**Exporters.**
The Observer contract is required even with no exporter configured.
Exporters are optional and must support shutdown.
Export failures produce safe diagnostics and cannot roll back durable transitions, stop scheduling or change execution outcomes.
Passing the reference observer proves validation and redaction only, not OpenTelemetry coverage.

## Subprocess extensions

**Every extension runs as a package, out of the daemon's process.**
The host adapts each supervised process back onto these same contracts ([trust model](../extension-protocol/#trust-model)), and composes every package, bundled or installed, one way.
It reads each surface from the package's manifest and process, and names no extension.
Nothing registers an extension in process, and `make boundaries` refuses an import of an extension in the composition code, and of `extension/inproc` anywhere but the extensions, `protocol/sdk` and the integration tests.
Each package runs only while the configuration or the host needs it ([running on demand](../extension-protocol/#loading)).

**The protocol.**
The [subprocess protocol](../extension-protocol/) (B08, provisional) is JSON-RPC 2.0 over stdio, with a validated manifest that declares mechanical capabilities and mandatory namespaced KV.
The in-process `ContractVersion` and the wire `protocol.Version` are versioned separately.

**No surface is private to first-party extensions.**
Most of them are Go libraries on `extension/inproc`, which [`inprocsdk`](../extension-packaging/#serving-an-in-process-extension) serves as packages.
Each surface of that contract is an optional interface and a manifest declaration with its protocol methods ([manifest](../extension-protocol/#manifest)), so a package written on `protocol/sdk` has each of them too.
Among them:

- It can declare the lifecycle of its own Work kinds, its timer recurrences, and [toolsets](../toolbelt-management/#toolsets) that grant its operations by role.
  A `Timed` kind runs on a clock, and a dry run never starts one.
- Its toolbelt registration can join only the generations that have one of its entries.
- It can register executors, each with the capacity pool it counts against.
- It can register ingress sources after each configure, and serve webhook paths under `/<name>/` on the webhook listener.
  The host takes only sources named after the extension that produce its own Event families.
- `Configure` also carries its entries in disabled Scopes, so it can keep what it holds for them.
- It can contribute a page to the web view, which core draws from its panels and actions ([pages](../extension-protocol/#pages)).

**What the host gives it.**
The store, clock, logger, diagnostics and secrets it gets are scoped to its own entries and connections (B05).

- **Acceptance.**
  It can accept root Events of its own families (types named `<name>.*`) inside its own transaction.
  It can derive them from a parent Event in the same Scope, under the generation's causal limits.
  It can deliver to its own ingress sources.
- **Work.**
  It can cancel Work of its own kinds and arm timers of its own recurrence kinds.
  It is told when a container segment it issued something for ends.
- **Rendering.**
  An Event is rendered by the extension that owns its family.
  An executor that shows Events to an agent has them in those words from `extension.RenderInputs`, given its run's `RunRequest.Render` (`render` on a TypeScript run).
- **Across Scopes.**
  A read or filing in another Scope needs the operator's authorisation.
- **Configuration.**
  The [config host](../extension-protocol/#the-config-host) keeps the config file's text behind handles and hands out only redacted copies.
  It edits a candidate by pointer, keeping the file's order as `config set` does, and validates it and traces routes against it, but never applies one.
  An extension whose Work proposes configuration implements `extension.ConfigCandidate`, and `GET /work/{id}/config-candidate` serves the operator the changes, the extension's actions that decide each and, to an admin, the text to apply.
- **Setup probes.**
  An extension can run the probes other extensions and executors offer through `extension.SetupProbes` ([setup sessions](../setup-sessions/)).
  Each is a named, read-only check with declared arguments that takes no command line or reference.
  The host adds three of its own: `open-conduit.init`, a dry run of a setup that never prompts, stores nothing and runs nothing, for every setup but the first-run one; `open-conduit.doctor`, doctor's checks that need no secret; and `open-conduit.runs`, how recent runs ended.
  Those three are named after the host and not after the extension that runs them.

[Extension packaging, SDK and certification](../extension-packaging/) (provisional) covers writing, installing and certifying a package.

## Related decisions

- [B04 runtime semantics](../runtime-semantics/) resolves route order and first match, explicit fallback for active policies, completion and inject races, wait arbitration, adoption, causal bounds and generic consumption acknowledgement.
- [B05 configuration, secrets and local management](../config-management/) specifies inheritance and tombstones, pinned generations with current authorisation ceilings, secret resolution, and bearer authentication on local HTTP over a Unix socket.
