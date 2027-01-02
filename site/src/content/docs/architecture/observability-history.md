---
title: "Lifecycle telemetry, unified run history and doctor"
description: "What Open Conduit records about its work, how long it keeps it, and how to see what is wrong."
---

Open Conduit keeps one history for every executor, reports each lifecycle change as telemetry, and checks its own health.
This implements the [B03 observability contract](../extensions/#required-lifecycle-telemetry).

There are three records, and they promise different things:

- **Coordination history** is what happened.
  It is durable, and its records are never deleted.
  What one piece of Work's records say can be [erased](#erasing-one-piece-of-work).
- **The audit ledger** is who administered the daemon.
  It is durable, never deleted, and shows if a copy of it was altered.
- **Telemetry** is for watching.
  It can lose records and never holds work up.

## Instrumentation

- **Nothing changes state unreported.**
  Records are derived from the committed writes themselves, so no part of the runtime can change Work without one.
- **Only what committed is reported.**
  A transaction that rolls back reports nothing.
- **Telemetry can't fail the work it describes.**
  A record that can't be made is dropped, with a diagnostic.
- **A record never invents its cause.**
  One that can't be tied to a trusted Event is dropped as `uncorrelated_record`.

### Audit ledger

The ledger records administrative calls: who made each, what it acted on and how it ended.

- **A change and its record commit together.**
  This holds for controls, actions, configuration, credentials and trusted issuers.
  A change made outside the store, such as a secret in the keyring or a release's binaries, is recorded once it is made; if that write fails, the daemon logs `audit_unrecorded`.
- **Refusals are recorded too.**
  Every request refused for an operator's role, Scope or person is there, reads included, and so is every administrative call that fails.
- **Strangers can't fill it.**
  Refused credentials are recorded at most ten times a minute for each client and 100 times a minute in all, because the ledger is never deleted.
  Past 100, one `core.auth.refusals` record says how many more there were.
  The record names a credential the daemon issued by its ID, never by its token.
- **It holds no secrets.**
- **A copy shows tampering.**
  Records are numbered without gaps, and each carries the hash of the one before.
  Someone with the daemon's own user can rewrite the local database, but a copy kept elsewhere then no longer matches.

An admin reads it with `GET /v1/audit?after=N`, and an exporter carries on from the last sequence it holds ([HTTP API](../../reference/http-api/#audit-ledger)).
Each record also goes out as `audit.recorded` telemetry, which can be lost; the ledger is the complete trail.

It doesn't record successful reads, route traces, configuration checks or an execution's toolbelt calls, which telemetry reports.
It also misses reads of run output and artifacts, and what the CLI does without the daemon: `auth recover`, and installing, updating or removing an extension.

### Records

Exporters receive these records.
Each has a `record_id`, which is the same when a record is sent again.

| Record | Reports |
| --- | --- |
| `event.accepted`, `event.duplicate` | An Event accepted, or delivered again. `event.actor` and `event.via` say who caused it, when the host knows. |
| `route.decided` | How an Event was routed. For one no route took, `route.refusals` gives each route's reason; for a failure, `route.error` gives the error. |
| `causal.rejected` | An Event refused by the [causal limits](../routing-lifecycle/#causal-limits). |
| `work.created`, `work.transitioned` | Work, and its change of state. |
| `execution.queued`, `.started`, `.resumed`, `.recovered` | An attempt created, then given to an executor. |
| `execution.launch_phase`, `.launched` | Each step of a launch with its outcome and duration, and the launch itself. |
| `execution.adoption_pending` | A running process couldn't be adopted yet, by a recovery or after its extension restarted, with what was missing (`adoption.missing`) and how many tries have failed. |
| `execution.parked`, `.completed`, `.failed`, `.waiting`, `.handoff`, `.cancelled` | How a turn ended, with its duration, trigger and usage. |
| `execution.stop_confirmed` | The process is known to have stopped. |
| `execution.retention_expired`, `.artifacts_dropped` | Content expired, or a result named content that had already gone. |
| `lease.renewed`, `lease.released` | The execution's lease. |
| `retry.scheduled`, `.unblocked`, `.blocked` | Whether failed Work will be tried again, and when. |
| `timer.armed`, `.fired`, `.cancelled` | Timers. |
| `wait.registered`, `.woken`, `.cancelled` | Waits, and the Event that woke one. |
| `toolbelt.called`, `.rejected`, `.declared` | An execution's toolbelt calls. `toolbelt.refusal` says why one was refused ([refusals](../toolbelt-management/#refusals)). |
| `resource.asked` | An agent asked for a resource. For its workspace, `resource.result` says whether its run `parked` for it, or was refused: it was `already_made`, or the binding has `no_resource`. For [one made while it keeps going](../extension-protocol/#resources-made-while-a-run-keeps-going), it is `new`, `existing`, or `joined` while it was being made, or the code of the refusal, with `resource.name`, `.access` and `.instance`. |
| `resource.settled` | A resource an agent asked for was `made`, or `failed` with a `resource.code`, or whether it was made is `unknown` and is asked again. `duration_ms` is the time since the ask, and `resource.provider_ms` the provider's part of it. |
| `resource.released` | A resource made while a run kept going is to be removed: what it belongs to `ended`, it was `lost`, or the time it was kept for has `expired`. With `retained`, it is kept for now. |
| `resource.removed` | It was `removed`, or that `failed` and is tried again. `duration_ms` is how long it lasted. |
| `resource.refreshed` | An agent asked for its resource's latest version. `resource.result` says whether its Work `moved` to it, was already at the `latest`, is `behind`, or the latest is `unknown`. |
| `ingress.scan_started`, `.scan_page`, `.scan_completed`, `.scan_partial`, `.scan_failed` | A source being read, with the error when it fails. |
| `provider.timing_out`, `provider.answering` | An extension that views ask stopped answering in time, or answers again. |
| `secret.resolved`, `secret.refused` | A secret asked of a package. It never holds the value, and the reference appears only as part of a digest. |
| `auth.credential_verified`, `auth.credential_refused` | A trusted issuer's verifier was asked about a token, and why it refused. The token never appears. |
| `operator.secret_stored`, `.secret_removed`, `.secret_refreshed`, `.secrets_listed`, `.issuer_set`, `.issuer_removed`, `.include_applied`, `.release_installed` | A daemon-wide administrative call, refused or not. |
| `audit.recorded` | A new record in the [audit ledger](#audit-ledger). |

A toolbelt call without a genuine token has nothing to correlate it with, so it makes no toolbelt record; the ledger has the refusal.

### Correlation and traces

- **Correlation comes from the runtime, never from what an executor says.**
- **An attempt keeps one trace**, across parking, recovery and a restart of the daemon.
- **An attempt's record names the trace of the Event that triggered it**, so a chain can be followed into the run it started.
- **A record that no Event caused names its origin instead**, such as the source, provider, issuer or operator.

**A caller's trace links to the run.**
A management call that makes an Event, or a delivery to the `webhook` package, may carry a W3C `traceparent`.
Every record of what it started then links to the caller's span, while the run keeps its own trace.
The header grants nothing, so it is taken from any authenticated caller.

## Export pipeline

- **An exporter never delays work.**
  Each has its own bounded queue; when that is full the oldest record is dropped and counted.
  A failing or hung exporter affects no other.
- **Delivery is best-effort.**
  A batch that fails three times is dropped, and records still queued in a crash are lost.
  A graceful stop sends what it can first.
- **Known secrets are removed** before a record reaches any exporter.
- **Failures are reported by safe code**, never with the exporter's own text.

The daemon writes the records to its own JSON log too, so no collector is needed.
Other exporters are packages.

Each record becomes an OpenTelemetry span.
The numbers below are collected every minute, but only while a package takes metrics:

| Metric | Measures |
| --- | --- |
| `open_conduit.lifecycle.records` | Records, by name and state. |
| `open_conduit.execution.duration`, `.start_latency` | How long an attempt ran, and how long it waited to start, in seconds. |
| `open_conduit.execution.tokens`, `.cost` | What executors reported using, by binding. |
| `open_conduit.host.pass.duration`, `.host.phase.duration`, `.host.last_pass_age` | The [host loop](../daemon-core-gate/#host-loop), in seconds. |
| `open_conduit.storage.transaction.wait`, `.hold` | How long writes waited for the store's writer, and held it. |
| `open_conduit.capacity.limit`, `.in_use`, `.waiting` | Slots, by pool. |
| `open_conduit.events.unrouted`, `.unrouted.oldest_age` | Events not yet routed. The count stops at 1,000. |
| `open_conduit.reconcile.lag`, `.reconcile.sources` | The longest since a complete read of a source, and sources by state. |
| `open_conduit.leases.held` | Leases this daemon renews. |
| `open_conduit.resources.instances` | Resources made while a run kept going, by provider and state. |
| `open_conduit.telemetry.records`, `.export_failures` | The pipeline itself. |

Metrics never carry an identifier, so their number of series stays small.
Spans do carry them, for every Scope.
A package therefore needs a permission for each: `telemetry.metrics` or `telemetry.traces`.
A failed export of metrics loses only that collection, because the next carries the totals.

**The `otlp` package sends both over OTLP/HTTP** ([configuration](../../reference/config/#opentelemetry-otlp-otlp)).

- Spans are sent only when an entry asks for them, because of the identifiers.
- Plain `http://` to another machine needs `insecure`, and one that breaks this rule is refused before a secret is read or anything is sent.
- Headers come only from the entry's secrets, so `OTEL_EXPORTER_OTLP_HEADERS` is not used.
- A collector may receive the same data twice, because a request whose connection failed is sent again.
- A failure is reported as a fixed reason, such as a timeout or a status code, never in the collector's words.
  Doctor shows it.

**To count usage, read the usage feed and not telemetry.**
`GET /v1/events?type=core.execution.usage&after_sequence=N` gives a durable record for each result that used something, with the size of the container it ran in, if any ([HTTP API](../../reference/http-api/#lists)).
It says what was used and on what; what that costs, and who pays, is the operator's business.
`cost` is the executor's own figure and may not be what anyone is billed.

A release build also sends anonymous counts to the project unless that is turned off ([usage telemetry](../../reference/telemetry/)).

## Unified run history and TUI

**Every executor has the same history.**
A shell job, an agent's turn and any other attempt make one kind of record, and nothing in it depends on what the executor says inside its results.
It holds what triggered the attempt, who ran it under which configuration, its outcome and artifacts, its usage, its waits, any retry to come, and the workspace and sandbox it used.
`GET /v1/runs` and `GET /v1/runs/{id}` serve it.

- **Active time is what the attempt ran, not how long it was open.**
  Each stretch it runs is a segment, from a start, a wake or a recovery until it parks, is recovered again or ends.
  `active_ms` adds them up, while `duration_ms` spans start to finish.
  The latest 50 segments are kept, and older ones still count in the total.
- **Each turn keeps what it published**, not only the last one.
  A turn that is stopped keeps what it had written up to then.
  Its segment says `artifacts_pending` while that may still arrive.
- **Missing output is said to be missing.**
  `output_error` names what a turn wrote that could not be kept, `dropped_artifacts` what had already been released, and `losses` work that went with a workspace's machine.
- **A turn that reaches its time limit isn't shown as a failure** when the Work carries on.

To read it:

- `open-conduit runs list` and `runs get ID` give the records.
- `open-conduit runs log ID` prints the log, and `--follow` keeps printing while it runs.
  `--transcript` gives the agent's transcript instead.
  An executor may not offer its output while it runs.
- `open-conduit events chain ID` follows an Event to its root.
- `open-conduit tui` and `open-conduit web` show it to a person ([watch and steer runs](../../guides/operating/)).

**The TUI and the web view have no authority of their own.**
Both are clients of the management API, and the daemon checks every call they make.
A package that installs its own page in the web view works the same way: each button is one of its actions, and the daemon checks it.

- **Secrets go in, never out.**
  The web view's Secrets page stores, replaces and removes values for an admin.
  A value goes only to the secret store, and no page shows it again.
- **A new credential's token is shown once**, on the page that issues it.
- **What a proposed configuration change does is shown before it is approved.**
  The page works that out from the edits, never from the proposal's own description.
  Applying it is refused if the configuration has moved on since.
- **Submitting the Start Work form twice makes one Work.**
- **An update installs only the latest release, signed.**
  It needs an `admin`, and `serve --no-updates` turns it off for a binary that something else manages.

The web view listens only on loopback.
[SECURITY.md](https://github.com/open-conduit/open-conduit/blob/main/SECURITY.md) describes its sign-in, and the [team guide](../../guides/team/#4-the-web-view-behind-your-own-sign-in) how to share it.

## Retention

One policy covers every executor, and expires an attempt's content by two rules:

- **By count.**
  Each Work's newest `kept_executions` attempts (20 by default) keep their content.
- **By age.**
  Once Work has been finished for `kept_finished_days` (14 by default), all its attempts expire.
  Work still in progress never expires this way.

What goes is artifact content, such as logs and transcripts, and what the executor kept for the attempt.
What stays is everything else: the runs, outcomes, usage, artifact names and the audit ledger, and the Events with the messages that came in.
To remove those too, [erase the Work](#erasing-one-piece-of-work).
An expired run says so, and asking for its content is `404 artifact_expired`.

- **Nothing in use is released.**
  An attempt expires only once it has ended and its process is known to have stopped.
  Content that another attempt also holds stays until the last of them expires.
- **A crash can't leave history pointing at content that silently went.**
  The expiry is recorded before anything is deleted, and a later pass finishes the job.
- **A late result can't attach content that is going.**
  The run lists it under `dropped_artifacts`.
- **A backup's content waits for it.**
  While a backup copies, nothing its snapshot names is deleted.
  If the backup crashes, its hold lapses and retention carries on.
- **Unattached content is collected after 24 hours**, unless a running execution or saved home still holds it.

Retention runs every ten minutes; `serve --retention-interval` changes that.

## Erasing one piece of Work

`open-conduit work erase ID` (`POST /v1/work/{id}/erase`) removes every word and file the daemon holds for one piece of Work, for good and at once.
Use it when someone pastes a password into a thread, or asks for their words to be deleted.
A password that was pasted should still be changed: erasing can't reach every copy.

It needs the `admin` role on the Work's scope.
The Work must have ended, because a running agent holds the words in its own memory; `open-conduit work cancel ID` ends it.

| | |
| --- | --- |
| **Goes** | What its Events say, in the live log and the event archive, and who outside sent them. The same for Events about its issue, pull request or thread that no Work took. Its title, links and context. Who asked for it, whom a [budget for each person](../../guides/budgets/#give-each-person-a-limit) then names only once they use something more. Its runs' summaries and data. What its waits, timers and holds say. Its questions and answers. The copies kept to replay a request. Its artifacts, saved home and workspace. What its executors keep to resume it, what extensions keep about it, and what their log files and the daemon's say of it. |
| **Stays** | IDs, keys, kinds, times and states, how each run ended with its failure's code, and usage. Counts, budgets and the order of Events still add up. Every view lists the Work and its Events as before, with "Erased by … on …" where the words were. |

- **It is recorded first, and finishes by itself.**
  The audit ledger keeps who erased which Work and when, and none of what was there.
  A later pass completes an erasure that a crash, a running backup or an attempt still stopping held up.
- **It says whether it is done.**
  The answer and `open-conduit work get ID` give its `state`, `erasing` or `erased`, and what it is `waiting` for:

  | `waiting` | Held up by |
  | --- | --- |
  | `attempt_not_stopped` | An attempt whose process isn't known to have stopped. |
  | `event_not_routed` | An Event of the Work's that is still to be routed. |
  | `content_held` | A file that a running backup holds, or that couldn't be deleted. |
  | `database_in_use` | Something still reading an older state of the database, such as a backup. |
  | `archive_failed`, `executor_failed`, `host_failed` | The event archive, an executor or the host couldn't remove what it keeps. The daemon's log says why. |
  | `package_failed:NAME` | That extension couldn't remove what it keeps. |

- **The first erasure on a SQLite database made by a version without `work erase` rewrites the file**, once, because old text can be in its unused space.
  Every write waits until the rewrite is done, so choose a quiet time for a database of several gigabytes.
  It needs free disk space for up to twice the database's size.
  If it fails, the state stays `erasing`, `doctor` shows that it failed and the daemon's log says why, and it is tried again after an hour or when the daemon next starts.
- **Events that other Work also holds are erased only with `--shared`.**
  Without it the request is refused as `events_shared`, names the other Work, and erases nothing.
- **The same message doesn't come back.**
  A delivery sent again, or a scan that reads the item again, is still a duplicate.
  A new version of the item is a new message, so edit or delete it at its source too.
- **Every running extension is told.**
  The answer's `not_asked` names those that don't say they [erase what they keep](../extension-protocol/).
- **An event archive that can't erase is a refusal**, `archive_cannot_erase`, before anything changes.
  Both bundled archives can.

### What erasing doesn't reach

- **Copies outside the daemon:** backups already taken, telemetry and logs already exported, and what the chat, tracker, Git host or model provider holds.
- **Commits.**
  What the Work committed stays in the project's checkout and on its remote.
- **Other Work.**
  Work that this one started, or that its report went to, holds its own copy: erase it as well.
- **What an agent's own CLI keeps besides the session**, such as its prompt history and logs.
- **Agent sessions of Work that ended before the daemon was updated to a version with `work erase`.**
  Open Conduit hadn't recorded where they were.
- **What PostgreSQL hasn't cleared yet.**
  The rows are rewritten, but their old versions stay in the server's files, WAL and snapshots until its own vacuum and schedules remove them.
  On SQLite nothing is left in the database's files once the state is `erased`.

## Doctor

`open-conduit doctor` (`GET /v1/doctor`) reports each check as `ok`, `info`, `warn` or `fail`, with a stable code.
The command exits 1 when a check fails.
It shows codes and identifiers, never a secret or a provider's own error text, unless an extension wrote that text to be shown.

It needs the `view` role.
`--check-secrets` needs `admin`, because it resolves every secret the configuration names, which runs `cmd:` references and reads the keyring.

The core checks include:

| Check | Reports |
| --- | --- |
| `storage` | Whether the store takes a write. |
| `lease_recovery` | Attempts whose lease lapsed, waiting to be recovered, and running ones that can't be [adopted](../execution-scheduling/#recovery-and-relaunch) yet, each with what couldn't be looked up. |
| `resource_holds` | Ended attempts not known to have stopped, and the Work each blocks. |
| `retention` | Expired attempts with something left to release. |
| `routing` | Events unrouted for over ten minutes ([route failures](../routing-lifecycle/#route-failures)). |
| `failed_routes` | Events that never reached open Work in the last seven days because their route failed, each with its type and the route ([route failures](../routing-lifecycle/#route-failures)). |
| `waits` | Open Work that nothing can carry on ([timers and waits](../timers-waits/#resume-and-continuation)). |
| `budgets` | Work held over its budget. |
| `usage_limits` | Work held because its account is at its [usage limit](../execution-scheduling/#usage-limits), and when each is next tried. |
| `outages` | Work held because its model provider, Git host or container engine [isn't answering](../execution-scheduling/#outages), and when it is next tried. |
| `missing_secrets` | Work held for a [secret that isn't stored yet](../execution-scheduling/#missing-secrets), and which. |
| `disabled_scopes` | Work that would start if its scope weren't [disabled](../config-management/). |
| `reconcile_lag` | Sources that fail to be read, or are overdue, and why. Also changed items [left to Work in another scope](../event-ingress/#registration-canonical-identities-and-push). |
| `non_rederivable` | Deliveries that can't be recovered if they are lost. |
| `config` | Whether the file matches the active generation. |
| `grants` | Bindings that lack operations their playbook uses ([toolsets](../toolbelt-management/#toolsets)). |
| `sandboxes` | Sandbox policies their provider says should change ([doctor](../operator-setup/#doctor)). |
| `bindings`, `connections` | Whether each has a registered executor or type that fits it. |
| `pinned_executors` | Attempts whose executor or configuration generation is no longer installed. |
| `secrets` | Whether each secret resolves, only with `--check-secrets`. |
| `providers` | Extensions that views skip because they keep timing out. |
| `executor_state` | What each executor released, and kept, in its last sweep ([executor controls](../extension-protocol/#public-executor-controls)). |
| `loop` | How long the host loop's passes take. It warns at five seconds, because no Work starts until a pass ends, and names the slowest phase. |
| `transactions` | How long writes wait for the store and hold it. It warns when one held it for a second in the last hour, and names the longest. |
| `host_memory` | Whether the machine is short of memory, which slows everything on it. |
| `telemetry`, `metrics` | Exports that were dropped or failed. |
| `runtime_diagnostics` | What the daemon is trying to do and still failing at: what, since when, in which Scope and with which code. |

A diagnostic leaves `runtime_diagnostics` when the thing next succeeds, or after an hour for one about a single Work, execution, Wait or Event.
The error itself is only in the daemon's log, which may quote anything.
Work that is only waiting its turn isn't listed there.

Extensions add checks of their own ([operator setup](../operator-setup/#doctor)).

**With no daemon running**, doctor runs what it can: the configuration, `grants`, `references`, `sandboxes` and the extensions' offline checks.
It names the checks it skipped.

### Model credentials

With `--check-secrets`, each bundled agent executor tries every binding's model credential, so a wrong key shows up here and not in the first turn.
It makes a free request, with the credential the binding's runs would use, to the endpoint they would reach.

| Check | Request |
| --- | --- |
| `claude-code-auth` | Lists the endpoint's models, or reads the subscription's usage for a Claude login or OAuth token. Bedrock, Vertex and Foundry are not checked: for Bedrock, `aws-models` [calls the models an AWS role lists](../aws-extension/#doctor). |
| `codex-auth` | Lists the endpoint's models. A `codex login` is not checked. |
| `antigravity-auth` | Lists the endpoint's models. A Google sign-in is left to the [`antigravity`](../operator-setup/#doctor) check. |
| `chat-completions-auth` | Lists the endpoint's models, or asks OpenRouter about the key. |

| Code | Meaning |
| --- | --- |
| `ok` | The endpoint accepted the credential. |
| `unauthorised`, `not_configured`, `secret_unresolved` | It was refused, there is none, or its secret doesn't resolve. |
| `unreachable`, `rate_limited`, `unexpected_status` | The endpoint gave no clear answer. |
| `not_checked` | There is no free way to check it. |

`not_configured` is only information when no binding uses the executor.
An endpoint that also accepts a made-up key can't vouch for a real one, so `chat-completions-auth` reports `not_checked` there, never `ok`.
Another package's executor can contribute the same kind of check.
