---
title: "Antigravity executor"
description: "What the Antigravity CLI executor guarantees about turns, conversations and injected input, how it runs in a sandbox or container, and how to configure it."
---

The Antigravity executor runs each agent turn in the headless mode of Google's Antigravity CLI (`agy`), on the Work's own conversation, and gives the agent its toolbelt over MCP.
It ships with the release as the `antigravity` package, and nothing in the daemon knows about Antigravity.
It supports interrupt, inject, resume, workspaces, process sandboxes and containers, but not attach.
[Run agents on Antigravity](../../guides/antigravity/) says how to set it up.

What this page says of the CLI was seen in version 1.6.4.

## How its capabilities map

Headless mode can run a turn, resume a conversation and be interrupted, but it can't take a message into a turn that is already running.
An injected Event therefore becomes a follow-up turn on the same conversation, as on [Codex](../codex-executor/).

Three things the CLI does quietly are failures here:

- **Signed out, it opens a browser and waits a minute** before it gives up.
  The executor asks `agy login --status` first, which costs nothing, and starts no turn when the answer is that it isn't signed in.
- **An action that nobody is there to approve ends the turn, and the CLI calls that a success.**
  The turn fails as `action_refused` instead, naming the action.
- **An MCP server that can't start is skipped without a word.**
  The executor looks for the toolbelt's `os` before the turn, and starts none without it.

## A segment

A segment is one detached process group that runs a turn and any follow-up turns.
What it guarantees about restarts, signals, adoption and a container that outlives its host is what a [Codex segment](../codex-executor/#a-segment) does.

## Prompt, inputs and injection

The prompt, its arguments and its body are the same as [Codex's](../codex-executor/#prompt-inputs-and-injection), so a playbook reads the same message whichever agent runs it.
As there, a conversation is given its playbook once, and again when it has changed or the CLI has compacted the conversation.
The CLI doesn't say when it compacts, so the executor goes by its token counts: a model call that reads much less than the one before it left.
A project's additions in `.open-conduit/playbooks/<playbook>.md` are appended, by the same rule.
The CLI reads the project's `AGENTS.md` and `GEMINI.md` itself.

**Injection.**
When the running turn ends, a follow-up turn starts with whatever has arrived, under `## Arrived during this turn`.
At most 20 follow-ups run in one segment.

- **Accepted isn't read.**
  The proof is that the follow-up turn carrying the Event ended well, or that the CLI said it had saved its message in the conversation.
  The Event is then consumed with the turn and starts no further attempt.
- **Nothing is lost.**
  An Event that no follow-up carried stays pending for the next attempt.
- **A declared end holds.**
  When an earlier turn of the segment had already declared a wait or an outcome, core keeps the later Events, because the follow-up could make no calls.

See the [generic inject acknowledgement](../runtime-semantics/#generic-inject-acknowledgement).

## Outcomes

By default a turn ends with a structured status, whose states mean what [Claude Code's](../claude-code-executor/#outcomes) do.
The segment's last turn decides:

| Turn ended | Outcome |
| --- | --- |
| `finished` | completed |
| `building`, `review`, `help`, `done` | handoff |
| The agent called `wait` | waiting; the wake resumes the conversation |
| No status, or an unknown one | failed (`no_status`) |
| The CLI refused an action because nobody was there to approve it | failed (`action_refused`) |
| A toolbelt call was still unanswered | failed (`unanswered_call`), retried at once; the next turn is told which call |
| An error or a non-zero exit | failed (`error`) |
| The CLI, or the toolbelt's `os`, isn't there | failed (`start_failed`) |
| The CLI isn't signed in, or its key was refused | failed (`auth`), not retried |
| The sandbox's proxy blocked the model's address | failed (`endpoint_blocked`), not retried |
| A plan that is used up | failed (`usage_limit`), spending no retry; the Work is [held until the limit lifts](../execution-scheduling/#usage-limits) and then resumes the conversation |
| The provider didn't answer: a connection that failed or was cut off, a `408` or a `5xx` | failed (`provider_unavailable`), spending no retry; the Work is [held until it answers](../execution-scheduling/#outages) and then resumes the conversation |
| A brief rate limit | failed (`rate_limit`), retried on the runtime's retry delays |
| No credit or quota left | failed (`no_credit`), not retried |
| The CLI killed by a signal | failed (`signal`) |
| An interrupt or a timeout | failed (`interrupted`, `timeout`) |

A provider's refusal carries `detail` and `remedy`, by the rules the [Chat Completions executor](../chat-completions-executor/#failures-and-retries) uses.
With `structured: false`, a turn completes with the agent's last message as its summary.

Usage is what the turn itself added, not the conversation's running total.
What the agent said and did, the CLI's own events and its stderr are run artifacts, and `artifact_error` says when the store [would not take one](../shell-executor/#output-the-store-wont-take).

## Private continuity

A Work's conversation, handoff note and context size live in the coordination store, in the package's own namespace, and follow the rules [Codex's](../codex-executor/#private-continuity) do.

The next turn resumes the conversation, except that:

- **A large conversation**, whose last model call read and wrote more than `handoff_tokens`, is left for a new one from the note.
- **A cold conversation**, whose last turn ended more than `handoff_minutes` ago, is left for a new one too, unless `cold_turns` is `resume`.
- **A missing conversation**, whose file has gone from the CLI's home, or which the CLI says it doesn't have, starts again from the note, or from the beginning without one.

Without a note, a large or cold conversation is resumed, unless its last turn ended `done` or `finished`: nothing was pending, so there is nothing to resume it for.
The result's `handoff_reason` says which applied: `size`, `cold` or `missing`.

## Toolbelt over MCP

The toolbelt is the MCP server `open-conduit`, with the same tools and names as in [Claude Code](../claude-code-executor/#toolbelt-over-mcp), so playbooks need no change.
The CLI has no option for an MCP server, so each run gets a workspace folder of its own that holds the toolbelt's configuration (`--add-dir`).
The project's folder and the CLI's home are left alone, and the MCP servers they name still load.
The token stays in a private file, never in the CLI's arguments, environment or configuration.

## Permissions

`always-proceed`, the default, approves everything but what a `deny` rule names.
`accept-edits` and `auto` are the CLI's own modes.
With either, the binding's `allow` rules and the toolbelt's take the place of the `allow` rules in the CLI's own `settings.json`.

The binding's `deny` rules hold in every mode, and so do those in the `settings.json` of the home the run has.
That home is the operator's own unless the binding's `env` sets `HOME`, as a [sandboxed one](#in-a-process-sandbox) must.
A container's has no such file, so there only the binding's rules hold.

The host passes the rules with each turn, so an agent that can write its home can't take the binding's away.
The CLI would put them in place of the file's, so the executor reads that file and passes its `deny` rules as well.
A binding with `deny` rules whose home has a `settings.json` that isn't plain JSON is refused as `invalid_config` with nothing run.

The CLI ignores a rule it can't read and doesn't say so, so `config check` refuses an `allow` or `deny` rule that isn't one of its actions and a target.

## In a container

With a `container` ([the contract](../sandboxes/#containers)), each segment runs in a container the host makes for it.

- **The image** needs glibc, CA certificates, `/bin/sh`, `sed`, `head`, `tee` and `agy`.
  `doctor` runs `agy --version` in it and fails when it isn't there.
- **Conversations persist in the Work's home**, so the conversation resumes in the next container, and [on another host](../sandboxes/#the-works-home) when the artifact store is one that host can reach.
  The operator's own `~/.gemini` is never mounted.
- **Sign in with a selected secret**, mapped to `GEMINI_API_KEY` with `secret_env`.
- **Credentials stay out of the container's environment** and its inspect output.
  That covers selected secrets and any variable named like a credential (`*_TOKEN`, `*_API_KEY`, `*_SECRET`, `*_PASSWORD`).
- **The grant must allow the model's API**, `generativelanguage.googleapis.com` or the host of `GOOGLE_GEMINI_BASE_URL`.
  Without it `config check` reports `container_grant`, and a launch is refused as `sandbox_denied` with nothing run.
  With Google Cloud's credentials (`AGY_ADC_AUTH`) the hosts depend on the project, so the grant must name them and nothing checks that it does.

## In a process sandbox

With a `sandbox` ([process sandboxes](../sandboxes/)), each segment runs inside the host's process sandbox.

- **The CLI needs a home of its own.**
  Set `HOME` in the binding's `env` to an absolute directory and grant it for writing.
  A home the operator's CLI also reads would let the agent plant an MCP server or hook that runs outside the sandbox, and holds the operator's sign-in.
  A binding without its own, or with one that is or holds the operator's or the daemon's home, or sits inside its `~/.gemini`, is refused as `sandbox_denied` with nothing run.
  This is checked at launch, not when the config loads.
- **Sign in inside it**, with a selected secret as for a container.
- **The policy must grant** that home and the model's API host.
  One that grants the operator's `~/.gemini` is refused.
- **On macOS the policy must also grant [`terminal` and `network.loopback`](../sandboxes/#the-policy).**
  The CLI doesn't start unless it can listen on a loopback port, which it talks to itself over.
  It runs every command in a terminal, and without one each command fails while the turn still ends well.
  A launch without either grant is refused as `sandbox_denied`.
  Both let the agent out further than the other executors' sandboxes do, so read what they open first.
  On Linux neither needs a grant, since a sandboxed process has its own.

## Workspace and environment

These are as [Codex's](../codex-executor/#workspace-and-environment), with the variables of this CLI.
A Gemini API key in the daemon's environment is dropped unless the binding's `pass_env` names it.
When a run has `GEMINI_API_KEY`, the executor tells the CLI to use the Gemini API, which it otherwise does only when its settings say so.

## Binding config

The config is checked when it loads.
Every field is optional:

| Field | Meaning |
| --- | --- |
| `binary` | The Antigravity CLI (default `agy`). |
| `model`, `effort` | Passed as `--model` and `--effort`. Unset keeps the CLI's own default. The CLI refuses one it doesn't know. |
| `permission_mode` | `always-proceed` (default, since the agent pushes and calls the network), `accept-edits` or `auto`. |
| `allow` | The CLI's permission rules for `accept-edits` and `auto`. Refused with `always-proceed`, which asks about nothing. |
| `deny` | The CLI's permission rules for what the agent may never do, in any mode ([permissions](#permissions)). |
| `playbook`, `plugin_dir`, `args` | As for [Codex](../codex-executor/#binding-config). |
| `structured` | Whether a turn ends with a status (default true). |
| `asks` | Which statuses leave the Work with a person, and for what: `{status: words}` over `{"help": "an answer", "review": "a review"}`. An empty value asks for nothing. |
| `branch`, `workspace_mode` | The workspace request. |
| `dir` | An absolute folder a binding without a resource runs in. |
| `env`, `secret_env` | Extra variables, and the variable each selected secret is given in (its name in capitals by default). |
| `pass_env` | Variables of the executor's own process only, with a `config check` warning. Name the daemon's variables in the binding's `pass_env`, outside `config`. |
| `extra_args` | More `agy` arguments. They may not set the prompt, conversation, output, permissions, settings or model, or start a server or a remote agent. |
| `timeout_seconds` | A segment's deadline, which survives a restart. |
| `handoff_minutes`, `cold_turns` | When a conversation counts as cold (default 55), and what a cold turn does: `handoff` (default) or `resume`. |
| `handoff_tokens` | The context above which the next turn starts a new conversation (default 200000; 0 turns it off). |

These settings of the other agent executors are refused, each with why and what to do instead: `sandbox`, `provider`, `auto_compact_tokens`, `usage`, `builtin_tools`, `models`, `reply` and `status_schema`.

`open-conduit doctor` runs `agy --version` for each binding's CLI on this host, and `agy login --status` for each binding with no key ([operator setup](../operator-setup/#doctor)).
With `--check-secrets` it tries each binding's key too ([`antigravity-auth`](../observability-history/#doctor)).

## Setup

`open-conduit init --with agy` starts the CLI on the setup guide, and `init github --executor antigravity` writes the agent binding on Antigravity ([operator setup](../operator-setup/)).
The executor doesn't pass on the commands the host would allow without asking, so the CLI may ask about those too.

## Limitations

- **No attach.**
  `open-conduit work attach` can't take over an Antigravity conversation.
- **Usage limits are recognised by their words**, which come from the CLI itself and haven't been seen on a real account.
  One worded differently fails the turn as `error` or `rate_limit`, and is retried on the runtime's delays.
  The CLI gives no reset time in a form the executor can use, so a Work held by a limit is tried every 30 minutes.
- **The sign-in's account isn't read.**
  Google's terms keep the CLI's tokens to the CLI, so signing the same home in as someone else looks like the same account.
