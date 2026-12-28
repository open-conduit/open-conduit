---
title: Add tools from MCP servers
description: Give every agent the tools of an MCP server, local or remote, as toolbelt operations, and let them wait on its events, with the server sandboxed, its secrets kept from the model and every call in run history.
---

An MCP server is the quickest way to give agents a tool of your own, such as looking up a customer in your CRM, without writing an extension. The `mcp` package runs the server, or reaches it over HTTP, and turns each tool you list into a toolbelt operation such as `mcp.crm.lookup_customer`. Every executor that reaches the toolbelt gets it: Claude Code, Codex, Antigravity, the [Chat Completions executor](../chat-completions/) and shell scripts. Grants, gates and run history apply as they do to any other operation, and the server's secrets reach the server, never the model.

[The MCP bridge](../../architecture/mcp-bridge/) is the design record.

## What you need

- **The package.** Homebrew, the release archives and the install script bundle it in `extensions/mcp/`. Check it's there with `open-conduit extension list`. A source build brings no packages: run `make packages` and then `open-conduit extension install dist/packages/mcp` ([install](/open-conduit/start/install/#from-source)).
- **For a local server, a sandbox.** A server you run as a command runs in a process sandbox. Set up `srt` as [Sandbox your agents](../sandboxes/) describes; `open-conduit doctor` says whether it can isolate here.
- **For a remote server, its URL, and usually a token or a [sign-in](#sign-in-to-a-server)** for a server that takes only OAuth.

You list each tool you take, with its description and input schema exactly as the server gives them. Open Conduit [lists them for you](#list-what-a-remote-server-offers).

## List what a remote server offers

Store the server's token, if it takes one, and have the daemon ask the server what it offers:

```sh
open-conduit secret set crm_token
open-conduit extension probe mcp.server url=https://mcp.acme-crm.com/mcp \
  bearer_secret=crm_token --secret crm_token=stored:crm_token
```

It prints JSON, calls none of the tools and never prints the token:

- **`tools`** and **`events`** are what an entry's `tools` and `events` take. Read each description, since agents will read it as instructions, and copy the ones you want [into an entry](#a-remote-server) as they are. A tool whose name can't be an operation's, such as `lookupCustomer`, comes with an `operation` that can.
- **`unusable`** names any tool or event that an entry can't take, and why.

A server that wants another header takes `secret_headers='{"X-Api-Key":"crm_token"}'`, and plain ones `headers='{"X-Org":"acme"}'`. If the server can't be listed, the error's code says what to do:

| Code | What to do |
| --- | --- |
| `no_answer` | The server couldn't be reached, didn't answer or failed. Check the URL, then try again. |
| `token_refused` | It refused the token. Check its value and what it may do. |
| `token_needed` | It wants a token, and was sent none. |
| `needs_oauth` | It asks for an OAuth sign-in. [Sign in to it](#sign-in-to-a-server), then probe it again with `oauth_secret`. Some services' servers take a token too, such as GitHub's with a personal access token. |
| `sign_in_needed` | The sign-in it was given has ended. [Sign in again](#when-a-sign-in-ends). |
| `not_mcp` | Something else answers at that URL. Check the path, often `/mcp`. |
| `redirected` | The URL redirects, and redirects aren't followed. Use the URL it leads to. |
| `address_refused` | The URL leads to a private address. The probe reaches only public ones, and this machine as `localhost` or `127.0.0.1`. |

For a server on a private address, or one you run as a command, the first listing has to come from elsewhere, such as the [MCP Inspector](https://modelcontextprotocol.io/docs/tools/inspector). Once it has an entry, `open-conduit extension probe mcp.server scope=SCOPE entry=ENTRY` lists what it offers.

## A local server

Store the server's credentials as a secret:

```sh
open-conduit secret set crm_token
```

Name the secret in the scope's `secret_refs`, with the reference `secret set` printed, and add an entry to the scope's `extensions`:

```json
{
  "name": "crm",
  "type": "mcp-stdio",
  "secret_names": ["crm_token"],
  "config": {
    "command": ["npx", "-y", "@acme/crm-mcp"],
    "secret_env": { "CRM_TOKEN": "crm_token" },
    "tools": [
      {
        "name": "lookup_customer",
        "description": "Look up a customer by ID. Returns their name, plan and account owner.",
        "input_schema": {
          "type": "object",
          "properties": { "id": { "type": "string" } },
          "required": ["id"]
        },
        "retry_safe": true
      }
    ]
  },
  "sandbox": {
    "provider": "srt",
    "config": {
      "write": ["~/.npm"],
      "network": { "allow": ["registry.npmjs.org", "api.acme-crm.com"] }
    }
  }
}
```

- **`command`** is the server's argv. It runs in a fresh directory of its own, which the policy's `{workspace}` and `{run}` both name and which is always writable.
- **`secret_env`** sets a variable from a secret the entry selects. `env` sets plain ones. The server also sees `PATH`, `HOME`, `LANG` and `LC_ALL`, and nothing else of the daemon's environment.
- **`sandbox`** is the policy, as a binding's is ([the policy](../sandboxes/#process-sandboxes)). Allow only the hosts the server needs: here npm, to fetch the package, and the CRM's API. A server that tries to reach anything else is refused by srt's proxy.

The server starts on the first call and is kept running for later ones. It is restarted when you change its entry and stopped when you remove it.

## A remote server

A server you reach over HTTP needs no sandbox, since nothing runs on your machine:

```json
{
  "name": "crm",
  "type": "mcp-http",
  "secret_names": ["crm_token"],
  "config": {
    "url": "https://mcp.acme-crm.com/mcp",
    "bearer_secret": "crm_token",
    "tools": [ … ]
  }
}
```

`bearer_secret` sends a secret as `Authorization: Bearer …`. A server that wants another header takes `secret_headers`, a map from header name to secret name, and plain ones take `headers`. The URL must be `https`.

## Sign in to a server

Some servers, such as Linear's or Notion's, take a person's OAuth sign-in and no token. Sign in to one with the CLI:

```sh
open-conduit extension sign-in linear mcp.server url=https://mcp.linear.app/mcp
```

It opens the service's page in your browser and prints the address too. If your browser is on another machine, sign in there and paste the address it ends at, which won't load, into the terminal.

The sign-in is kept as the stored secret `linear`. Give it to the probe as `oauth_secret`, to list the server's tools:

```sh
open-conduit extension probe mcp.server url=https://mcp.linear.app/mcp \
  oauth_secret=linear --secret linear=stored:linear
```

Then use it in an entry, with `"linear": "stored:linear"` in the scope's `secret_refs`:

```json
{
  "name": "linear",
  "type": "mcp-http",
  "secret_names": ["linear"],
  "config": {
    "url": "https://mcp.linear.app/mcp",
    "oauth_secret": "linear",
    "tools": [ … ]
  }
}
```

- **Every agent granted the entry's tools acts as whoever signed in**, with what the service lets them do. Sign in with an account made for this if that's more than agents should have.
- **It stays fresh by itself.** The daemon renews it before it runs out, and when the server turns it away. Neither the model nor a log sees a token.
- **The URL must be the entry's.** A sign-in is for one server, and is sent to no other.
- **It stays until you disconnect it.** Taking an entry out of the config leaves its sign-in, so another entry, in any scope, can use it without anyone signing in again. To disconnect, take out the entries that use it and run `open-conduit extension sign-out linear`, which revokes it where the service allows that and forgets it.
- **One left unused goes after 28 days.** When no entry has named a sign-in for that long, the daemon disconnects it for you. An entry in the config keeps its sign-in however rarely agents call it.

Most services need nothing else. One that answers `needs_client` wants a client registered with it first: register one with the redirect address `http://127.0.0.1:8765/callback`, then add `client_id=ID --port 8765`. For a client with a secret, store that too, and add `client_secret=linear_client --secret linear_client=stored:linear_client`. `scopes="read write"` asks for other scopes than those the server names.

An application of your own can have people sign in at its own web address, through the [management API](../../reference/http-api/#sign-in-to-a-service).

### When a sign-in ends

A sign-in ends when someone revokes it at the service, or the service won't renew it. Calls then fail with `sign_in_needed`, and `open-conduit doctor` names the entry (the `mcp-sign-ins` check). `open-conduit extension sign-ins` lists each sign-in, who made it and when. Sign in again under the same name, and calls work at once, with no change to the config:

```sh
open-conduit extension sign-in linear
```

## Which MCP revision

You don't choose one. The bridge asks each server, local or remote, which revisions it speaks, and uses MCP 2026-07-28 when the server offers it and 2025-06-18 or the server's own older revision when it doesn't. Servers on either work the same way: pinning, retries, secrets and the sandbox don't change. [Revisions](../../architecture/mcp-bridge/#revisions) has the detail.

## Grant the tools

Each tool is the operation `mcp.<entry>.<operation>`: here `mcp.crm.lookup_customer`. Grant it by name, or grant every tool of the entry with the toolset `@mcp.crm.tools`, in the scope's `authorization.operations` and the binding's `operations`:

```json
"operations": ["read_context", "wait", "declare_outcome", "@mcp.crm.tools"]
```

`open-conduit config check` resolves the grant from the entry's tool list without starting the server.

A tool whose server name isn't a valid operation name, such as `lookupCustomer`, takes `"operation": "lookup_customer"`. A tool can join a toolset of its own with `"toolset": "read"`, granted as `@mcp.crm.read`, instead of `tools`.

## Wait on a server's events

A server on MCP 2026-07-28 that offers the events extension can tell an agent when something happens: an email arriving, an incident opening. List each event type you take in the entry's `events`, with its description and schemas exactly as the server's `events/list` gives them:

```json
"events": [
  {
    "name": "email.received",
    "description": "Fires when a new email arrives in the inbox",
    "input_schema": {
      "type": "object",
      "properties": { "from": { "type": "string" } }
    },
    "payload_schema": {
      "type": "object",
      "properties": { "subject": { "type": "string" }, "from": { "type": "string" } }
    }
  }
]
```

Each becomes a wait, `mcp.<entry>.<operation>_wait`: here `mcp.mail.email_received_wait`. Grant them all with `@mcp.mail.events`. An agent calls it with a `reason`, the event's `arguments` and optionally `until`, ends its turn, and is resumed with the event when it comes. It never handles a subscription, a cursor or a secret. An entry can list events without any tools.

How the events arrive is the bridge's choice:

- **Webhook**, for an `mcp-http` entry when the server offers it and Open Conduit has an `https` public URL (`settings.webhooks.public_url`, or a tunnel's). The bridge makes a signing secret, gives the server a callback beneath `/mcp/events/`, and checks every delivery's signature and time before accepting it.
- **Poll** otherwise, as for every `mcp-stdio` server, at the interval the server asks for.

Limit an event to one with `"delivery": ["poll"]` or `["webhook"]`. The subscription is refreshed only while an agent waits on it, or a standing subscription holds it, and let go once neither does.

The agent is also resumed, rather than left waiting, when the server says it may have skipped events (it is told to check with the server's tools), and when the subscription ends: the server ended it, or changed or dropped the event. An event the server changes is refused as `drifted`, as a tool is, until you re-apply its description and schemas.

## Start Work from a server's events

A wait is for an agent already working. To have each occurrence start Work, as a webhook does, subscribe on a standing basis in the entry's `subscriptions`, and add an `mcp-event` route:

```json
"subscriptions": [
  { "event": "email.received", "arguments": { "from": "ops@example.com" }, "correlation_key": "/thread_id" }
]
```

```json
{ "name": "ops-mail", "handler": "mcp-event", "binding": "triage", "config": { "entries": ["mail"] } }
```

`event` names one of the entry's `events`, and its `arguments` are checked against the event's input schema when you check the config. The subscription opens when you apply the config, is kept open for as long as it stays there, and is let go when you remove it. Without `correlation_key`, each occurrence is Work of its own. With it, a JSON pointer into the occurrence's data, occurrences with the same value (the same email thread here) reach the same Work, and once that Work has finished the next one starts a successor. The route's `entries` and `events` limit what it takes; leave them out to take every standing subscription in the scope.

If the server ends the subscription, or changes or drops the event, it stays ended rather than being retried. `open-conduit doctor` reports it with the reason (the `mcp-subscriptions` check), and `doctor --check-secrets` also asks the server whether each event still matches what you pinned (`mcp-subscriptions-drift`). Review the change, update the event's description and schemas, and apply the config to open it again. A subscription on an inherited entry is opened in each scope that inherits it.

## Long-running tools

A tool that takes minutes, such as a deploy or a build, would otherwise hold the agent's call for up to `timeout_seconds` or fail. If the server is on MCP 2026-07-28 and offers the tasks extension, mark the tool `"task": true`:

```json
{
  "name": "deploy",
  "description": "Deploy a commit to production.",
  "input_schema": { "type": "object", "properties": { "sha": { "type": "string" } } },
  "task": true
}
```

The server can then run a call as a task. When it does, the call returns at once, saying the tool is running. The tool also gains a wait, `mcp.<entry>.<operation>_wait` (here `mcp.ci.deploy_wait`), in the same toolset, so `@mcp.ci.tools` grants both. When the agent needs the result, it calls the wait with a `reason`, the `task` the call answered with (which can be left out when only one is running), and optionally `until`, and ends its turn. The bridge checks the task at the interval the server suggests and resumes the agent with the tool's result once the task ends. If the task fails, the agent gets the server's error instead.

- A server that answers the call straight away, or doesn't offer tasks, answers it as any other call is answered.
- If the agent's Work ends first, for example because it is cancelled or times out, the bridge asks the server to cancel the task.
- The bridge can't answer a task that asks for input. It cancels that task and tells the agent why.
- A retry follows the same rules as any other call: a task tool that isn't `retry_safe` never starts a second task for the same request.

## When the server changes a tool

The tool's description and schema in your config are what you approved. Before every call, the bridge checks that the server still offers the tool with exactly that description and schema. If the server has rewritten the description, changed the schema or dropped the tool, the call is refused as `drifted` and the server isn't called. That matters because a description is text the agent reads as instructions.

You needn't wait for an agent to be refused. While the daemon runs, it asks each remote server what it offers about once an hour, and `open-conduit doctor` reports what it last found (the `mcp-tools` check). `doctor --check-secrets` asks every server now, local ones included (`mcp-tools-drift`).

To see a change, probe the entry:

```sh
open-conduit extension probe mcp.server scope=support entry=crm
```

`changes` has each tool the server has added, removed or reworded, with the wording you approved and the server's own now. To accept it, copy the tool from `tools`, which keeps your entry's other settings for it, into the entry and apply the config. A tool the server adds is never offered until you list it.

## Retries

A call can be cut off after the server got it and before its answer was recorded. By default the bridge never sends such a call again: a retry with the same request is refused as `unknown_outcome`, and the agent is told to check before asking again. A retry that comes after the answer was recorded gets the same answer without reaching the server. Mark a tool `"retry_safe": true` when sending it twice does no harm, such as a lookup or a search, and it is sent every time. A call that became a [task](#long-running-tools) answers a retry that it is running, without starting a second task.

## If you load MCP servers into Claude Code

Unless a binding sets `strict_mcp`, Claude Code also loads the MCP servers in your own Claude settings. Those calls don't go through the toolbelt: Open Conduit doesn't see them, check them or record them, and the server's credentials sit in the agent's config. Move the server to an `mcp-stdio` or `mcp-http` entry instead, and set `"strict_mcp": true` on the binding so it loads only the toolbelt.

## When a call fails

| Error | What to do |
| --- | --- |
| `drifted` | Review the server's change and re-apply it ([above](#when-the-server-changes-a-tool)). |
| `sign_in_needed` | The entry's OAuth sign-in has ended, or was never made. [Sign in again](#when-a-sign-in-ends). |
| `sandbox_refused` | The policy refused the launch: the message names what. Check `open-conduit doctor` and the policy. |
| `server_unavailable` | The server didn't start or answer. Run its command, or reach its URL, by hand to see why. A secret it needs may have no value in the scope. |
| `tool_error`, `tool_failed` | The tool or the server refused the call, or the server asked for input the bridge can't give. The message says which. |
| `invalid_tool` | The server's schema for the tool marks an argument as an HTTP header in a way MCP 2026-07-28 doesn't allow. The server has to fix its schema; until it does the tool can't be called over HTTP. |
| `unsupported` | A wait on a server that doesn't offer events, or on an event that can't be delivered here: one the server offers only by webhook, from a stdio entry or without an `https` public URL. |
| `invalid_arguments` | The wait's arguments don't match the event's input schema, or the server refused them. |
| `no_task` | A tool's wait was called with no task to wait on: the Work hasn't called the tool, the server answered at once with the result, or `task` names a task none of its calls started. |
| `ambiguous_task` | The Work has several of the tool's tasks running, so the wait has to name one with `task`. |
