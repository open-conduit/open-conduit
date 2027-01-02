---
title: "Chat Completions executor"
description: "What the toolbelt-only executor guarantees about its tool calls, failures and stored conversations on any OpenAI-compatible endpoint, and how to configure it."
---

The Chat Completions executor runs each attempt as a tool loop against an OpenAI-compatible `/chat/completions` endpoint, such as OpenAI, OpenRouter, Ollama or LiteLLM.
It is for Work that needs judgement and toolbelt operations but no shell or files, such as triage, replies and summaries.
It ships with the release as the `chat-completions` package.
[Run toolbelt-only agents on any model](../../guides/chat-completions/) says how to set it up.

A run is HTTP requests from the package's own process, so a daemon can run many cheaply.
There is no process to confine, so a binding with a `sandbox` or `container` is refused, and a scope that [requires isolation](../sandboxes/#requiring-isolation) accepts its bindings without either.

## Tools are toolbelt operations

The model gets one function for each operation its run may call, and nothing else.
Authority, secrets, gates and the trail therefore stay at the host: every call is an ordinary toolbelt call, refused or recorded like any other.

- **The grant decides.**
  The tools are read from the run's grant at the start of each attempt.
  The binding config's `operations` can only narrow them, and `wait` and `declare_outcome` are always offered when granted.
- **Names are changed to suit providers.**
  `github.issue.comment` becomes `github_issue_comment`.
- **A refusal is something the model reads.**
  It gets the host's message as an error, and the turn goes on.
- **`wait` and `declare_outcome` take a turn status**, such as `help` or `review`, and `declare_outcome` a `result` for the Work that asked for this one.
  So a turn that asked something and waits can be told from one that answered and waits.

## A turn

The first message is built as [Codex's](../codex-executor/#prompt-inputs-and-injection) is, so a playbook reads the same message whichever agent runs it.
Later turns add the events since to the same conversation.
The system message, with the guidance of the granted operations, is written afresh for each attempt.

The model calls tools, one at a time and in order, until the turn ends:

| What happened | Outcome |
| --- | --- |
| It called `declare_outcome` | what it declared |
| It called `wait`, or any operation that parks the run, such as `github.wait` | waiting; the wake carries the conversation on |
| It replied without a call, and has no toolbelt | completed, with the reply as the summary |
| It replied without a call, and has a toolbelt | it is told that nobody has seen the reply and how to end the turn; answering that without a call too fails the attempt (`no_outcome`) |
| It wrote text in the same reply as `wait` or `declare_outcome` | the call is held back once and it is told that nobody has seen the text; the call made again ends the turn |
| It called `wait` or `declare_outcome` with no text, and no call has [answered](../extensions/#extension-operation-surface) the message the turn is on | the call is held back once and it is told that nobody has been answered, and with which call to; the call made again ends the turn |
| It made `max_rounds` requests without ending | failed (`max_rounds`) |

Calls in the same reply after the one that ended the turn aren't run, and the conversation says so.

Providers differ in how they send tool calls.
Missing or repeated call IDs, arguments sent as an object and an error inside a `200` reply are all accepted, and malformed arguments are answered as an error so the model can call again.

## Files

An operation such as `slack.file` or `github.attachment.get` hands back a file, which other agents save and open.
This executor has no disk, so it shows the model what is in the file:

| File | What the model gets |
| --- | --- |
| A PNG, JPEG, GIF or WebP image of up to 3.5 MiB | the image, in a `user` message after the tool results |
| UTF-8 text | the text, in the tool result; over 64 KiB, its first and last 32 KiB |
| Anything else, or a larger image | that it can't see the file, and why |

The type is read from the content, not the name.

- **An image lasts until the turn ends.**
  Each request of the turn carries it, up to 14 MiB of images with the latest first.
  It is never saved, so later turns don't pay for it, and the store and the transcript don't hold it.
  A later turn, or a retry of the same one, is told that it can call the operation again.
- **Text stays in the conversation**, as any tool result does.
- **A refused image doesn't fail the turn.**
  When the provider refuses a request with images in it, as for a model that takes none, the same request is made once more without them.
  A server error may pass, so after one the request is first tried again with them.
  If that is answered, the model is told that it can't see the image, with the provider's reason.
  A rate limit, a missing credit or a refused key isn't tried again this way.

## Failures and retries

A request that gets no usable reply ends the attempt, and the runtime decides when to try again, so a provider that is down or limiting holds no capacity.
The next attempt carries the open turn on from where it was.

**A call is never made twice by a retry.**
A call that was under way when an attempt ended may have taken effect.
The next attempt is told so and can check, because the host doesn't replay a request ID in a new execution.

| Reply | Reason | Retried |
| --- | --- | --- |
| `429` | `rate_limit` | yes |
| `5xx` or `408`, or no connection | `provider_unavailable` | [held until it answers](../execution-scheduling/#outages), spending no retry |
| No reply within `timeout_seconds` | `timeout` | yes |
| Not a Chat Completions object | `malformed_reply` | yes |
| A refusal naming the context length | `context_limit` | yes, on a fresh conversation from the last note |
| Any other `4xx`, or an error in a `200` reply that carries no HTTP code | `request_refused` | yes |
| `401` or `403` | `auth` | no: the key is wrong |
| `404` | `not_found` | no: the model or address is wrong |
| `402`, or a refusal naming quota, credit, billing or a spend limit set on the account | `no_credit` | no, except when it came as a `429`, since some providers word a per-minute quota that way |
| A `429` whose error code says the account is at its monthly spend cap (Anthropic's `enforced_spend_limit_reached`) | `no_credit` | no |
| A bad config, an unresolved key, or a header holding a selected secret | `invalid_config` | no |

An interrupt or a stop ends the attempt as `interrupted` or `stopped`, and keeps the conversation.
An error inside a `200` reply is read by the code it carries.

With `Retry-After` on a `429`, the retry comes shortly after that time.
Without it, the runtime's [retry delays](../execution-scheduling/#retry) apply.
Standing Work, such as a scheduled job, arms no retry for an ordinary failure, because its next trigger is its retry.

**A failure says what to do.**
The outcome's summary puts the reason in plain words, and its data keeps the `reason` code with `detail` and `remedy`.
Anything shaped like a credential is replaced with `[redacted]` in the detail, so a provider that quotes back the key it was given never has it kept.

The Codex, Claude Code and Antigravity executors classify a rate limit, no credit or a refused key by the same rules.

## Trail

Each result records every request's model and tokens, and its cost where the provider reports one, so [budgets](../../guides/budgets/) count them.
The conversation is a run artifact, `transcript`, and `artifact_error` says when the store would not take it.
Every tool call is on record, linked to the Work and the Execution.

**Prompt caching.**
Most providers cache a conversation's earlier messages by themselves.
OpenRouter does it for Claude models only when asked, so each request for one asks for it, with its five-minute cache.
A `cache_control` in the binding's `request` takes its place, such as `{"type": "ephemeral", "ttl": "1h"}`.

## Private continuity

A Work's conversation lives in the coordination store, in the package's own namespace, so it goes wherever the store goes, another host included.
Core never reads it.

- **It is saved after every message**, so an attempt that ends partway loses nothing it had saved.
- **One attempt writes at a time.**
  An attempt whose conversation a later one has taken over can't save, and fails as `state_unavailable`.
- **A turn's end and its result commit together.**
  A crash leaves either the turn open, for the next attempt, or a result to recover.
- **It never starts over by mistake.**
  A conversation that can't be read, or has a message missing, fails the attempt as `state_unavailable` before any request.
- **It goes with the Work.**
  It is removed once the Work has finished or is gone.
  Work whose scope is disabled, or no longer bound to the executor, keeps it, since that Work may run again.

Tool results are part of the conversation, so whatever an operation returned, other than an [image](#files), is in the store and its backups until the Work finishes or an operator clears it.

A turn starts a fresh conversation from the last turn's note, its declared summary or what it was waiting for, in two cases:

- **Size.**
  The last turn's final request carried more than `handoff_tokens` of prompt.
  Without a note, the conversation goes on.
- **Refusal.**
  The endpoint said the conversation is longer than the model's context.
  The fresh one is shown the open turn's inputs again, and says when there is no note.

### Seeing and clearing it

`open-conduit work continuity ID` (`GET /v1/work/{id}/continuity`) prints the conversation, its note and whether a turn is open.

`open-conduit work continuity ID --clear` (`POST /v1/work/{id}/clear-continuity`) deletes the messages and the note, so the next turn starts as a Work's first does.
It is refused while an attempt is pending or running, and recorded in the Work's history as `core.manual.clear_continuity`.
Transcripts of past runs stay.

## Injection

An Event injected into a running attempt joins the conversation before its next request.

- **The proof is an answered request that carried it.**
  The Event is then consumed with the attempt.
- **A final reply waits for it.**
  When the model replies without a call while an Event is waiting, the loop shows it the Event and goes on.
- **Nothing is lost.**
  An Event that arrives once the turn has ended is presented to the next attempt.

## Recovery and controls

- **A restarted package has no loop to adopt.**
  It returns a recorded result if there is one, on another host too.
  Otherwise the attempt is `ErrNotAdoptable`, and the next one carries the conversation on.
- **Stop** returns once the loop has ended.
- **Interrupt** cancels the request in flight and leaves the turn open.
- **A running attempt can be watched.**
  `GET /v1/runs/{id}/live` shows the conversation as last saved, with served secrets scrubbed.
- **The key can be checked.**
  `open-conduit doctor --check-secrets` makes one free request for each binding ([`chat-completions-auth`](../observability-history/#doctor)).
  It says `ok` only where a made-up key is refused, and `not_checked` where the provider answers any key.

## Binding config

The config is checked when it loads:

| Field | Meaning |
| --- | --- |
| `base_url` | Required. The API root, such as `https://openrouter.ai/api/v1`; requests go to `<base_url>/chat/completions`. `http` or `https`, with no credentials, query or fragment. |
| `model` | Required. |
| `models` | Models a Work may pick through `model` in its context. A Work that names none, or one not listed, uses `model`. |
| `api_key_secret` | A selected secret, sent as `Authorization: Bearer`. Unset sends none. |
| `headers` | Added to every request. They may not carry credentials: a name that looks like one is refused when the config loads, and a value holding a selected secret fails the attempt. |
| `playbook`, `plugin_dir`, `args` | As for [Codex](../codex-executor/#binding-config). |
| `operations` | Narrows which granted operations become tools: names, or `name.*` for a namespace. One with `!` before it is left out whatever else names it, and with only those every other granted operation is offered. It takes no toolsets, and grants nothing. |
| `asks` | Which statuses leave the Work with a person, and for what: `{status: words}` over `{"help": "an answer", "review": "a review"}`. An empty value asks for nothing. |
| `max_rounds` | The most requests one attempt makes (default 30, at most 500). |
| `timeout_seconds` | One request's time limit (default 300, at most 3600). |
| `handoff_tokens` | The prompt size above which the next turn starts afresh (default 100000; 0 turns it off). |
| `request` | Passed through in every request's body, such as `temperature`, `max_tokens` or provider routing. The fields the executor sets itself, such as `messages`, `tools` and `stream`, are refused. |

## Limitations

- **No streaming.**
  Each request waits for the whole reply, so the live view grows a message at a time and an interrupt cuts off a request, not a reply.
- **Reasoning content** that some providers return beside a reply isn't kept in the conversation.
- **One concurrency pool.**
  Its runs count against `settings.concurrency` like any other agent turn.
