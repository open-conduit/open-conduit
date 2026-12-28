---
title: "The MCP bridge"
description: "What the mcp package guarantees when it turns an MCP server's tools and events into toolbelt operations and waits: pinning, retries, secrets, event subscriptions and long-running tasks."
---

:::tip
To add an MCP server's tools, see [Add tools from MCP servers](../../guides/mcp-servers/).
This page is the design record.
:::

The MCP bridge gives agents an operator's own tools without an extension being written.
An entry names an MCP server and lists the tools to take from it, and each becomes a toolbelt operation such as `mcp.crm.lookup_customer`.
Every executor that reaches the toolbelt gets them.

The alternative is loading MCP servers straight into Claude Code.
Those calls are invisible to Open Conduit and unchecked by it, the server's secrets sit in the agent's config, and other executors don't get the tools.

The bridge is a bundled package that uses only public contracts, and nothing in the core knows about MCP.

## Entry types

| Type | Server | Sandbox |
| --- | --- | --- |
| `mcp-stdio` | `command`, run as a local process | required (`sandbox_required`) |
| `mcp-http` | `url`, a remote server over MCP's streamable HTTP transport | refused (`unsupported_sandbox`), since nothing runs locally |

`url` must be `https`, or `http` to a loopback address, because the server may be sent the entry's secrets.
`timeout_seconds` (default 60) bounds a call, and the server's start.

## Tools become operations

- **Only listed tools exist.**
  A tool the server offers but the entry doesn't list is never an operation, so a server that adds a tool grants nothing.
- **Grants resolve without starting the server.**
  Operations are read from the config alone.
  `@mcp.<entry>.tools` grants every tool that keeps the default toolset.

A tool's config takes `name`, `description` and `input_schema`, copied from the server, and optionally:

| Field | Meaning |
| --- | --- |
| `operation` | The operation's name in the entry, when the server's name isn't a valid one. |
| `summary` | Its one-line summary. Default: the description's first line. |
| `toolset` | The toolset it joins. Default `tools`. |
| `retry_safe` | A call may be sent again when its outcome wasn't recorded. Default `false`. |
| `task` | The server may run a call as a [task](#tasks). Default `false`. |

## Pin what was approved

The entry's config records what the operator approved: each tool's description and input schema.
A description is text the agent reads as guidance, so a server that rewrites one quietly could steer the agent.

The bridge therefore lists the server's tools before every call and compares.
If the description or schema has changed, or the tool has gone, the call is refused as `drifted` and never sent.
It stays refused until the operator reviews the change and applies the new text.
Listing each time costs one round trip, and catches a change whether or not the server announces it.

A call finds a change only once an agent makes it, so the bridge also looks by itself:

- **While the daemon runs**, it lists each remote server's tools and events within the hour, and when the config changes, and doctor's `mcp-tools` check reports what it last saw.
  A local server is looked at only while it is running anyway.
  A stopped daemon isn't started to look.
- **`open-conduit doctor --check-secrets`** asks every server now, starting the local ones (`mcp-tools-drift`).

Both fail when a tool or event an entry takes has been reworded or removed, and only mention what a server has added.

## Listing a server

The `mcp.server` [probe](../extension-protocol/#setup-probes) lists what a server offers, as an entry's `tools` and `events` take it, before any entry names it ([how to use it](../../guides/mcp-servers/#list-what-a-remote-server-offers)).
For an applied entry it also says what has changed since it was approved.

- **A typed URL reaches only public addresses.**
  Every address its name resolves to is checked, one that is loopback, link-local, private or shared refuses it, and the addresses dialled are those checked.
  A URL that names this machine (`localhost` or a loopback address) reaches only loopback.
  An applied entry's server is reached as its calls reach it, since an operator approved that URL.
- **No redirect is followed**, so none can lead past that check or take a secret with it.
- **Only an operator's own run can give it a secret.**
  A setup session's agent chooses the URL, so it can list a server that takes no credential, or an applied entry's.
- **The secret isn't in the answer.**
  A list that repeats the secret the server was sent is refused.

## Retries

The toolbelt can't make another system idempotent, so each tool declares whether a call may be sent twice.
By default it may not:

- **A repeat of a finished call** gets the recorded answer without reaching the server.
  An answer over 256 KiB isn't kept, so its repeat is refused `already_done`.
- **A repeat of a call that never got an answer** is refused `unknown_outcome`.
  The agent is told to check the system the tool acts on before asking again.
- **The same request ID with other input** is refused `request_id_reused`.

This rests on the request ID, so a call without one isn't protected.
The record of a call is kept for seven days.
A tool marked `retry_safe` is sent every time.

## Revisions

The bridge speaks MCP 2026-07-28 to a server that offers it.
Otherwise it asks for 2025-06-18, or takes the older revision the server answers with.
It finds out when it opens a session, so there is nothing to configure.
A server that ignores the question is treated as an older one after five seconds.
A server that supports only later revisions fails as `server_unavailable`, with its revisions named.

[Events](#events) and [tasks](#tasks) need 2026-07-28 and a server that offers those extensions.
Everything else on this page is the same in both.

## The stdio server and its sandbox

An `mcp-stdio` server is somebody else's code on the operator's machine.

- **It runs in the sandbox its entry names**, planned by the host from the operator's policy and never by the package ([entry processes](../sandboxes/#entry-processes)).
  Its network is what that policy allows.
- **It sees little of the daemon's environment**: `PATH`, `HOME`, `LANG` and `LC_ALL`, then the entry's `env` and `secret_env`.
- **Secrets reach the server, never the model or the agent's process.**
  They are read on every call.
  A rotated secret restarts the server with the new value, and a revoked one stops the calls.
- **It doesn't outlive the package.**
  The server's whole process group is killed when it is stopped, and when the package dies, however it dies.
- **Its stderr isn't kept**, since it may print what it was given.

One server runs for each entry in each scope.
It starts on the first call, restarts when the entry changes and stops when the entry goes.

## Remote servers

- **A redirect is never followed.**
  It would send the entry's secrets on, perhaps to another host.
  The call fails as `server_unavailable`.
- **An error never includes the URL or the headers.**
- **A server error leaves the outcome unknown.**
  A 5xx may come partway through a call, so a call that isn't safe to retry isn't sent again.
- **Arguments the schema marks with `x-mcp-header`** are also sent as headers on 2026-07-28.
  A schema that breaks the revision's rules for those marks is refused `invalid_tool`.

## Sign-ins

An `mcp-http` entry whose server takes only OAuth names a [sign-in](../extension-protocol/#sign-ins) in `oauth_secret` ([how to make one](../../guides/mcp-servers/#sign-in-to-a-server)).
The bridge follows the authorization part of MCP 2026-07-28.

- **A sign-in is a stored secret.**
  The tokens, and the client they were issued to, are one secret in the daemon's store that the bridge keeps.
  An entry selects it as it does any other, so scopes, includes and the policy apply to it unchanged.
  A record without a secret in it says who signed in, when, and why one ended.
- **The client** is the one given, else Open Conduit's [client metadata document](https://open-conduit.github.io/open-conduit/oauth/client.json) where the service takes one and the browser comes back to this machine, else one registered there and then.
- **One renewal at a time.**
  Many services end a sign-in whose refresh token is used twice.
  Calls that need a new token share one renewal, and a lease in the record keeps another process from starting its own.
  A caller that leaves doesn't stop it.
- **Only the service's own refusal ends a sign-in.**
  A renewal that fails another way (no answer, a 5xx, a rate limit) fails the call as `server_unavailable`, and the next call tries again.
- **A call the server turned away with a 401 never ran**, so it is sent again once the token is renewed.
- **A sign-in goes to its own server alone.**
  The tokens are sent only to the URL signed in to and the authorization server that issued them, and a sign-in for another URL is refused.
  Starting one reaches public addresses only, as [listing a server](#listing-a-server) does, unless an applied entry names that URL.
- **A sign-in outlives its entry.**
  Taking an entry out of the config disconnects nobody.
  A sign-in is revoked and forgotten when an operator asks, or once no entry has named it for 28 days.
- **A server that repeats a token** has it taken out of the answer.

## Events

An agent can ask to be woken when something happens on a server, through MCP's [events extension](https://github.com/modelcontextprotocol/ext-events).
It never sees a cursor, a webhook or a secret, because the bridge holds the subscription.

### Pin approved event types

An entry's `events` pins each event type's `description`, `input_schema` and `payload_schema`, as `tools` does.
Each becomes the wait `mcp.<entry>.<operation>_wait`, in `@mcp.<entry>.events`, where a dot in the event's name becomes an underscore.
An event type that isn't listed is never subscribed to.
A change is refused as `drifted`, and ends an open webhook subscription when it is next refreshed.

### The wait

A wait takes `reason`, `arguments` and optionally `until`.

- **An occurrence from before the wait doesn't wake it.**
  Waits on the same event and arguments share one subscription, and each is told apart.
  When a wait joins a subscription that is already being polled, occurrences are judged by the server's timestamp, with five seconds' allowance for its clock.
  One without a readable time is delivered.
- **A wait isn't left parked for ever.**
  When the subscription ends, because the server ended it, the event drifted or the entry dropped it, the Work wakes with the reason.
- **Possible gaps are reported.**
  If the server says it may have skipped events, the Work wakes and is told to check with the server's tools.

### Delivery

The bridge picks how events arrive.
`delivery` limits an event to `webhook` or `poll`.

- **Webhook** is the first choice, for an `mcp-http` entry when the server offers it and Open Conduit has an `https` public URL.
  Each subscription has its own signing secret.
  A delivery is accepted only if its signature is right and its timestamp is within five minutes of when it was received; otherwise it is answered 401.
  One the host couldn't accept is answered 503, so the server tries again.
- **Poll** is used otherwise, at the interval the server asks for and at most once a second, except while the server says it has more.

### Identity and loss

An occurrence delivered twice to the same wait is one Event.
Events can still be lost: one sent while the bridge can't accept it is gone unless the server replays it.

An occurrence's data is shown to the agent marked as the server's, to treat as data and not as instructions.

### Teardown through the TTL

A webhook subscription is granted for a limited time and refreshed only while something holds it.
When a Work wakes, is cancelled or times out, the subscription is let go.
If the server can't be told, it lapses when its grant ends.

### Standing subscriptions

An entry's `subscriptions` stay open whether or not an agent is waiting, and the `mcp-event` route turns their occurrences into Work ([how to set one up](../../guides/mcp-servers/#start-work-from-a-servers-events)).

- **One Work for each occurrence, or for each value.**
  Without `correlation_key`, each occurrence is Work of its own.
  With it, occurrences with the same value reach the same Work.
  Once that Work has finished, the next one opens a successor.
  An occurrence without the value is Work of its own.
- **Open for as long as the config lists it.**
  An unreachable server is tried again, more slowly each time.
  Disabling the scope lets the subscription go, and enabling it starts again from then.
- **An ended one stays ended.**
  If the server ends it, or the event drifts, it isn't retried until the operator changes what it pins or its arguments, or removes it and adds it back.
- **An inherited entry's subscriptions** open in each scope that inherits it.

Doctor's `mcp-subscriptions` check shows each one as open, opening or ended with the reason, and fails when one has ended.
`open-conduit doctor --check-secrets` adds `mcp-subscriptions-drift`, which asks each server whether its events still match.

## Tasks

A tool marked `task: true` may take longer than a call should block for.
If the server offers MCP's [tasks extension](https://github.com/modelcontextprotocol/ext-tasks), it can answer a call with a task.
The call then returns at once, and the agent waits for the result with `mcp.<entry>.<operation>_wait`.
The server decides, so a call may still be answered straight away.

- **Each result can be waited for separately.**
  The call's answer names its task, and the agent passes that as `task`.
  It may be left out when the Work has only one; otherwise the wait is refused `ambiguous_task`.
  A task none of the Work's calls started is refused `no_task`.
- **A result isn't missed.**
  A task that ended before the agent waited wakes it at once.
- **A retry follows the same rules as any call** ([retries](#retries)), so one that isn't `retry_safe` never starts a second task for the same request ID.
- **`failed` means the task isn't running.**
  That covers an error from the tool or the server, a result over 256 KiB, a task that outlived its time limit and one the bridge cancelled.
  The exception is an entry that has been removed, whose server can't be reached to cancel the task.
  The reason says so.
- **A task that asks for input is cancelled**, because the bridge can't answer and it would otherwise wait for ever.
- **A Work that ends cancels its task.**
  The server may finish it anyway.
  A wait whose `until` passes doesn't cancel the task, so the agent can wait again.

The bridge checks a task at the interval the server suggests, or every 30 seconds.

## What a call returns

A successful call returns schema `mcp.result.v1`: `content`, the tool's content blocks, and `structured_content` when it gave any.
A call that became a task returns `mcp.task.v1`.
Refusals have these codes:

| Code | Meaning |
| --- | --- |
| `undeclared` | The entry's config doesn't declare the operation. |
| `drifted` | The server no longer offers the tool or event as pinned. |
| `sign_in_needed` | The entry's [sign-in](#sign-ins) has ended, or was never made, and nothing ran. |
| `tool_error` | The tool reported an error; the message is its text. |
| `tool_failed` | The server refused the call, or asked for input the bridge can't give. |
| `invalid_tool`, `invalid_event` | The schema marks an argument as a header in a way MCP 2026-07-28 doesn't allow. |
| `server_unavailable` | The server didn't start, list its tools or answer. A call it didn't answer may or may not have run. |
| `sandbox_refused` | The sandbox refused the launch, and nothing ran. |
| `unknown_outcome`, `already_done`, `request_id_reused` | A repeat of a call that isn't safe to retry ([retries](#retries)). |
| `invalid_input`, `invalid_arguments` | A wait's own fields are wrong, or the event's schema or the server refused its arguments. |
| `unsupported` | The server doesn't offer events, or the event can't be delivered here. |
| `forbidden`, `subscribe_refused` | The server wouldn't subscribe. |
| `no_task`, `ambiguous_task` | A task wait named no task, or didn't say which ([tasks](#tasks)). |

Calls, waits and refusals appear in run history as any toolbelt operation does.
Deliveries, subscription steps and task status are Events, linked to the Work they wake.

## Limitations

- **Pinning is by hand.**
  The operator copies each description and schema from the server, and copies them again to approve a change.
- **Tools and events only.**
  MCP resources and prompts aren't bridged, and a server's requests to the client (sampling, elicitation, roots) are refused.
- **Nothing is pushed over a held connection.**
  Neither `events/stream` nor `notifications/tasks` is used.
- **Only process sandboxes.**
  An `mcp-stdio` server can't yet run in a container provider such as Docker.
- **The webhook secret is in the bridge's own storage**, not the daemon's secret store.
  It never appears in an Event, a plan or a log.
- **Arguments are checked against a subset of JSON Schema** before an event wait is sent.
  The server checks them in full.
- **A description over 4096 bytes is refused** at config check.
