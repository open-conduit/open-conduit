---
title: "Codex executor"
description: "What the Codex CLI executor guarantees about turns, threads and injected input, how it runs in a sandbox or container, and how to configure it."
---

The Codex executor runs each agent turn as `codex exec` on the Work's own Codex thread, and gives the agent its toolbelt over MCP.
It ships with the release as the `codex` package, and nothing in the daemon knows about Codex.
It supports interrupt, inject, resume, workspaces, process sandboxes and containers, but not attach.
[Run agents on Codex](../../guides/codex/) says how to set it up.

## Why Codex, and how its capabilities map

`codex exec` can run a turn, resume a thread and be interrupted, but it can't take a message into a turn that is already running.
Codex's app server can, through a protocol that is marked experimental and changes between releases.
The executor uses only what is stable, so an injected Event becomes a follow-up turn on the same thread.

## A segment

A segment is one detached process group that runs a turn and any follow-up turns.

- **A turn outlives the daemon.**
  What is needed to find it is stored before it starts.
  A restarted daemon adopts the running segment or returns its recorded result, and recovery never launches a second one.
- **Only a proven process is signalled.**
  Its identity rests on a nonce as well as the PID, and an epoch that a newer one has superseded can't stop it.
- **What can't be proved isn't adopted.**
  A dead process with no recorded exit, or metadata that doesn't match, is `ErrNotAdoptable`.
- **An adopted segment still takes input**, because its inbox is on disk.
- **A container can outlive its host.**
  Where the provider can [reattach](../sandboxes/#reattach), a segment still running in its container carries on after its wrapper dies or another host [takes over](../recovery/#taking-over-on-another-host).
  After a takeover its timeout starts again, and an Event injected into it can't reach the run.

## Prompt, inputs and injection

Codex has no plugin skills to start a turn on, so a thread's first message opens with the playbook's own text, then `ARGUMENTS: <args>` and the body.
Later turns leave the playbook out, since the thread has it.
A turn gives it again when it has changed, when Codex has compacted the thread since, or when Codex's session file isn't there to say.
The arguments and body are the same as [Claude Code's](../claude-code-executor/#prompt-inputs-and-injection), so a playbook reads the same message whichever agent runs it:

| Turn | Arguments | Body |
| --- | --- | --- |
| A Work's first | `<args>` | `## Already waiting` and the inputs |
| A later one on the thread | `<args> events` | `## Since your last turn` and the inputs |
| A new thread after a handoff | `<args> handoff` | `## Handoff from your last session`, the note, then `## Since your last turn` and the inputs |

A project's additions in `.open-conduit/playbooks/<playbook>.md` are appended, by the same rule as the playbook.

**Injection.**
When the running turn ends, a follow-up turn starts with whatever has arrived, under `## Arrived during this turn`.
At most 20 follow-ups run in one segment.

- **Accepted isn't read.**
  The proof is that the follow-up turn carrying the Event ended well, that the model answered in it, or that Codex saved its message in the thread.
  The Event is then consumed with the turn and starts no further attempt.
- **Nothing is lost.**
  An Event that no follow-up carried stays pending for the next attempt.
  A follow-up that fails before Codex has saved its message, as when Codex is signed out, proves nothing.
- **A declared end holds.**
  When an earlier turn of the segment had already declared a wait or an outcome, core keeps the later Events, because the follow-up could make no calls.

See the [generic inject acknowledgement](../runtime-semantics/#generic-inject-acknowledgement).

## Outcomes

By default a turn ends with a structured status, whose states mean what [Claude Code's](../claude-code-executor/#outcomes) do.
The turn's message asks for it, as the agent's last message.
A turn that ends without one is followed by a short turn on the same thread that asks for the status alone.

The segment's last turn decides:

| Turn ended | Outcome |
| --- | --- |
| `finished` | completed |
| `building`, `review`, `help`, `done` | handoff |
| The agent called `wait` | waiting; the wake resumes the thread |
| No status, or an unknown one, when asked for it too | failed (`no_status`) |
| A toolbelt call was still unanswered | failed (`unanswered_call`), retried at once; the next turn is told which call |
| An error or a non-zero exit | failed (`error`) |
| Codex couldn't be started | failed (`start_failed`) |
| A usage limit | failed (`usage_limit`), spending no retry; the Work is [held until the limit lifts](../execution-scheduling/#usage-limits) and then resumes the thread |
| The provider didn't answer: a connection that failed or was cut off, a `408` or a `5xx` | failed (`provider_unavailable`), spending no retry; the Work is [held until it answers](../execution-scheduling/#outages) and then resumes the thread |
| Codex killed by a signal | failed (`signal`) |
| A brief rate limit | failed (`rate_limit`), retried on the runtime's retry delays |
| No credit or quota left | failed (`no_credit`), not retried |
| A refused key or login | failed (`auth`), not retried |
| The sandbox's proxy blocked the model's address | failed (`endpoint_blocked`), not retried |
| An interrupt or a timeout | failed (`interrupted`, `timeout`) |

Codex waits without end for a provider it can't connect to, so a turn that has waited two minutes is ended as `provider_unavailable`.
A provider's refusal carries `detail` and `remedy`, by the rules the [Chat Completions executor](../chat-completions-executor/#failures-and-retries) uses.
With `structured: false`, a turn completes with Codex's last message as its summary.

Usage is what the turn itself added, not the thread's running total.
What the agent said and did, Codex's own events and its stderr are run artifacts, and `artifact_error` says when the store [would not take one](../shell-executor/#output-the-store-wont-take).

## Private continuity

A Work's thread, handoff note and context size live in the coordination store, in the package's own namespace.
Core never reads them.
They outlive the state directory, so a daemon on another host carries the Work on.

- **An old turn can't overwrite a newer one.**
  Records are ordered by attempt and lease epoch, so a superseded turn that ends late changes nothing.
- **Failed turns lose no input.**
  A new thread is shown again any input that a failed turn took in, because core doesn't present it a second time.
- **They go with the Work.**
  Records are removed once the Work has finished or is gone.
  Work whose scope is disabled, or no longer bound to the executor, keeps its record, since it may run again.

The next turn resumes the thread, except that:

- **A large thread** is left for a new one from the note.
  It is one whose last turn ended with more than `handoff_tokens` of context, because one cache fill of a small context soon costs less than reading a large one on every call.
- **A cold thread**, whose last turn ended more than `handoff_minutes` ago, is left for a new one too, unless `cold_turns` is `resume`.
- **A missing thread**, whose session file has gone from Codex's home or was never saved there, starts again from the note, or from the beginning without one.

Without a note, a large or cold thread is resumed, unless its last turn ended `done` or `finished`: nothing was pending, so there is nothing to resume it for.
The result's `handoff_reason` says which applied: `size`, `cold` or `missing`.
The sizes come from Codex's own session file, which is not a stable interface; when it can't be read the context counts as 0.
The file also says whether a turn that failed before the model answered had its message.
When it doesn't, the retry is given the message again.

## Toolbelt over MCP

The toolbelt is the MCP server `open-conduit`, with the same tools and names as in [Claude Code](../claude-code-executor/#toolbelt-over-mcp), so playbooks need no change.
The token stays in a private file, never in Codex's arguments or environment.

## In a container

With a `container` ([the contract](../sandboxes/#containers)), each segment runs in a container the host makes for it.

- **The image** needs `/bin/sh`, `sed`, `head` and Codex.
  `doctor` runs `codex --version` in it and fails when Codex isn't there.
- **Sessions persist in the Work's home.**
  `CODEX_HOME` is `.codex` in it, so the thread resumes in the next container, and [on another host](../sandboxes/#the-works-home) when the artifact store is one that host can reach.
  The operator's own `~/.codex` is never mounted.
- **Sign in with a selected secret.**
  Map an API key to `CODEX_API_KEY` with `secret_env` (`codex exec` doesn't read `OPENAI_API_KEY`), or use a `provider`'s `api_key_secret`.
- **Credentials stay out of the container's environment** and its inspect output.
  That covers selected secrets, the provider's key and any variable named like a credential (`*_TOKEN`, `*_API_KEY`, `*_SECRET`, `*_PASSWORD`).
- **The grant must allow the model's API**, `api.openai.com` or the provider's host.
  Without it `config check` reports `container_grant`, and a launch is refused as `sandbox_denied` with nothing run.
  Hosts the work itself needs, such as a package registry, are the grant's to allow.
- **Leave `sandbox` at `danger-full-access`.**
  The container is the boundary, and Codex's own sandboxes rely on kernel features it may not have there.

## In a process sandbox

With a `sandbox` ([process sandboxes](../sandboxes/)), each segment runs inside the host's process sandbox.

- **Codex needs a home of its own.**
  Set `CODEX_HOME` in the binding's `env` to an absolute directory and grant it for writing.
  A home the operator's Codex also reads would let the agent plant an MCP server or hook that runs outside the sandbox, and holds the operator's login.
  A binding without its own, or with one that is, holds or sits inside `~/.codex` or the daemon's `CODEX_HOME`, is refused as `sandbox_denied` with nothing run.
  This is checked at launch, not when the config loads.
- **Sign in inside it.**
  Use a selected secret as for a container, or run `codex login` with `CODEX_HOME` set to that directory.
- **The policy must grant** the `CODEX_HOME` and the model's API host.
  One that grants the operator's Codex home is refused.
- **On macOS, `sandbox` must be `danger-full-access`**, or the turn is refused as `invalid_config`, because macOS can't apply one sandbox inside another.
  On Linux it is passed through, but whether Codex's own sandbox works there hasn't been verified.

## Workspace and environment

With a binding resource, a turn runs in the workspace it acquires, in mode `work` unless `workspace_mode` says otherwise.
Without one it runs in the binding's `dir`, which must exist, or in a private folder that stays the same for the Work.
A workspace that can't be had fails the turn with nothing run.
A binding with both a resource and a `dir` fails as `invalid_config`, which isn't retried.

Later environment layers win:

1. A sanitized baseline, with the daemon's variables that the binding's own `pass_env` names, such as a proxy or `CODEX_HOME`.
   Any other credential in the environment, such as `OPENAI_API_KEY`, is dropped.
2. The workspace provider's variables.
3. The extensions' run environment.
   A run that has one can also call the toolbelt through `os`.
4. The binding config's `env`.
5. Selected secrets, which is where an API key belongs, and the `provider`'s key.
   A Codex login comes from `CODEX_HOME`.
6. The run's identity (`OS_SCOPE_ID`, `OS_WORK_ID`, `OS_EXECUTION_ID` and `OS_ATTEMPT`).

## Binding config

The config is checked when it loads.
Every field is optional:

| Field | Meaning |
| --- | --- |
| `binary` | The Codex CLI (default `codex`). |
| `model` | Unset keeps Codex's own default. |
| `sandbox` | Codex's `sandbox_mode`: `read-only`, `workspace-write` or `danger-full-access` (default, since the agent pushes and calls the network). Approvals are always `never`, because nobody is there to answer. |
| `playbook`, `plugin_dir`, `args` | The playbook turns start on (`-` or unset for none), where the playbooks are (`skills/<name>/SKILL.md`; the host's by default), and its arguments (default `{number}`). |
| `structured` | Whether a turn ends with a status (default true). |
| `asks` | Which statuses leave the Work with a person, and for what: `{status: words}` over `{"help": "an answer", "review": "a review"}`. An empty value asks for nothing. |
| `branch`, `workspace_mode` | The workspace request. |
| `dir` | An absolute folder a binding without a resource runs in. |
| `env`, `secret_env` | Extra variables, and the variable each selected secret is given in (its name in capitals by default). |
| `pass_env` | Variables of the executor's own process only, with a `config check` warning. Name the daemon's variables in the binding's `pass_env`, outside `config`. |
| `extra_args` | More `codex exec` arguments. They may not set the session, output, sandbox, approvals, model or toolbelt server, by flag or by `-c`. |
| `provider` | A model provider other than Codex's default ([third-party models](../../guides/third-party-models/#codex)). `id` names it (lower-case letters, digits, `-` and `_`), and may not be `openai`, `ollama` or `lmstudio`, which Codex builds in. `base_url` is the API's root, without `/responses` or `/chat/completions`. `api_key_secret` is a selected secret sent as the key. |
| `timeout_seconds` | A segment's deadline, which survives a restart. |
| `handoff_minutes`, `cold_turns` | When a thread counts as cold (default 55), and what a cold turn does: `handoff` (default) or `resume`. |
| `handoff_tokens` | The context above which the next turn starts a new thread (default 200000; 0 turns it off). |
| `auto_compact_tokens` | Where Codex compacts in the middle of a turn (default 250000; 0 leaves its own threshold). |

A provider must speak the Responses API, the only one Codex supports.
A `wire_api` of `chat` is refused, so a provider that only has Chat Completions needs a translating proxy such as LiteLLM.

`open-conduit doctor --check-secrets` tries each binding's key ([`codex-auth`](../observability-history/#doctor)).
It reports `not_checked` for a binding that signs in with `codex login`, and `not_configured` for a container binding with no key.

## Setup

`open-conduit init --with codex` starts Codex on the setup guide, and `init github --executor codex` writes the agent binding on Codex ([operator setup](../operator-setup/)).
Codex can't be given a list of allowed commands ahead of time, so it asks before any command that writes outside the working directory, the config included.

## Limitations

- **No attach.**
  `open-conduit work attach` can't take over a Codex thread.
- **The reset time is read from Codex's own session file.**
  Codex's error doesn't say when the limit resets in a form the executor can use, but the file has the plan's windows.
  When it doesn't, the Work is tried every 30 minutes.
