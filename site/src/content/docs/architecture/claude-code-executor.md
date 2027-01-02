---
title: "Claude Code executor and private continuity"
description: "What the Claude Code executor guarantees about turns, sessions and injected input, how it ends a turn, and how to configure it."
---

The Claude Code executor runs each agent turn as a `claude -p` process on the Work's own session, and gives the agent its toolbelt over MCP.
It implements the [B03 executor contract](../extensions/) and ships with the release as the `claude-code` package.
It supports interrupt, inject, resume, attach, workspaces, process sandboxes and containers.

## A segment

A segment is one `claude -p` process, and one attempt can have several: a wake from a wait starts a new one on the same session.

- **A turn outlives the daemon.**
  claude runs as a detached process group, and what is needed to find it is stored before it starts.
  A restarted daemon adopts the running turn or returns its recorded result, and recovery never launches a second one.
- **Only a proven process is signalled.**
  Its identity rests on a nonce as well as the PID, so a reused PID is never signalled.
- **A superseded epoch has no control.**
  Once a newer lease epoch has adopted a segment, an older one can't stop it.
- **What can't be proved isn't adopted.**
  A dead process with no recorded exit, or metadata that doesn't match, is refused as `ErrNotAdoptable`, and the runtime decides on a retry.
- **A container can outlive its host.**
  Where the provider can [reattach](../sandboxes/#reattach), a turn still running in its container carries on after its wrapper dies or another host [takes over](../recovery/#taking-over-on-another-host).

An adopted or reattached turn finishes normally, but its stdin went with the daemon that started it.
It takes no injected input and is never asked for a missing reply.

## Prompt, inputs and injection

A turn starts on the binding's playbook, or on the arguments and inputs alone when it names none.
What follows tells the agent which kind of turn it is:

| Turn | Arguments | Body |
| --- | --- | --- |
| A session's first | `<args>` | `## Already waiting` and the inputs |
| A later one on the session | `<args> events` | `## Since your last turn` and the inputs |
| A fresh session after a handoff | `<args> handoff` | `## Handoff from your last session`, the note, then `## Since your last turn` and the inputs |

`args` and `branch` are templates of `{key}` (the Work's first correlation key), `{number}` (the first number in it, or the whole key without one) and `{work}` (the Work ID).
In `branch`, `{key}` is the `item` the [Work's context](../extension-protocol/#work-display-and-wait-descriptions) names, if it names one, so all Work on a reopened or reclaimed Linear or Jira issue shares the issue's branch.
A project adds to a playbook with `.open-conduit/playbooks/<playbook>.md` in the turn's workspace.
A session's first message has the additions, and a later one gives them again when they have changed, when Claude Code has compacted the conversation or when someone has attached to it.

**The playbook.**
A session has its playbook in Claude Code's system prompt, so later turns don't repeat it and compacting the conversation doesn't cut it.
A turn gives it in its message instead, as the skill `/open-conduit:<playbook>`, in two cases:

- **The session may not have it.**
  The playbook has changed since the session was given it, someone has attached to the session, or an earlier version of Open Conduit started it.
  The next turn goes back to the events alone.
- **It can't go in the system prompt.**
  Every turn gives it when the skill uses `$ARGUMENTS` or another substitution, runs a command as it loads, or sets a field that changes the turn, such as `allowed-tools` or `model`, and when the binding's `extra_args` set the system prompt.

Inputs come in the order they were accepted.
The extension that owns an Event renders it, so GitHub's carry hints on how to reply.
An Event no renderer knows still shows its data, clipped at 2,000 bytes.

**Injection.**
An Event injected into a running turn is a message claude takes in before its next model call.

- **Accepted isn't read.**
  The proof is claude's echo of the message.
  An echoed Event is consumed with the turn, whatever the turn's outcome, and starts no further attempt.
- **Nothing is lost.**
  An Event that was never echoed is presented to the next attempt or wake.
  So is one echoed only after the turn had declared its wait or outcome.
- **Nothing is written twice.**
  Sending the same Event to the turn again doesn't repeat it.

See the [generic inject acknowledgement](../runtime-semantics/#generic-inject-acknowledgement).

## Outcomes

By default a turn ends with a structured status: a state, a summary, and optionally a handoff note, a report and a result.
When a person started the Work by hand, the turn is asked for the result too: it is the answer they read on the Work's page.
A state means only what Open Conduit does next.
What it means for a kind of Work, such as that `building` follows a push, belongs to its playbook.

| Turn ended | Outcome | Work afterwards |
| --- | --- | --- |
| `finished` | completed | completed |
| `building`, `review`, `help`, `done` | handoff (completed for a run-once kind of Work) | ready for the next input |
| The agent called `wait` | waiting | parked; the wake resumes the session |
| An error, no result, an interrupt or a brief rate limit (`rate_limit`) | failed | the retry policy applies |
| No credit or a spend limit reached (`no_credit`), a refused key, login or cloud permission (`auth`), a model the cloud doesn't offer the account (`model_unavailable`), or a model address the sandbox's proxy blocked (`endpoint_blocked`) | failed for good | no retry, because a person has to fix it |
| A usage limit (`usage_limit`) | failed, spending no retry | [held until the limit lifts](../execution-scheduling/#usage-limits), then resumed in the same session |
| The provider didn't answer: a connection that failed or was cut off, a `408` or a `5xx` (`provider_unavailable`) | failed, spending no retry | [held until it answers](../execution-scheduling/#outages), then resumed in the same session |

- **A usage limit is the account's.**
  It holds the Work of every binding that signs in with the same credential, and no other: the secret or variable claude would use, at the endpoint it would send it to, else the Claude login on the daemon's machine.
  A weekly limit on Opus or Sonnet alone holds only bindings on that model.
  Other refusals hold no other turn.
- **The turn after a limit or an outage resumes the session**, however long that lasted and however large the session is, because the last handoff note is from before the turn it stopped.
- **A refusal is explained.**
  The outcome says what happened in plain words, with `detail` and `remedy`, by the rules the [Chat Completions executor](../chat-completions-executor/#failures-and-retries) uses.
- **A child's answer is kept whole.**
  The status's `result` goes to the Work that asked for this one ([child Work](../routing-lifecycle/#child-work)).
  An unstructured turn of child Work gives its final text.
- **The final text is on the outcome.**
  It is what the agent wrote after its last tool call, which a client shows as the reply.
  With `reply: text`, a turn that ends cleanly without any is asked for it once (`reply_asked`).
  If that follow-up fails, the turn keeps the status it had already given, and `reply_failed` says why.

The outcome never carries the session or the handoff note.
Usage is what the turn itself added, not the session's running total.
The turn's activity, transcript and stderr are run artifacts, and `artifact_error` says when the store [would not take one](../shell-executor/#output-the-store-wont-take).

## Private continuity

A Work's session, handoff note and context size live in the coordination store, in the package's own namespace.
Core never reads them and no runtime API carries them.

- **A decision survives a crash.**
  Whether to resume or start afresh is recorded before launch, and a retry after a crash follows the recorded decision.
- **A turn counts once.**
  Applying a finished turn again changes nothing.
- **An old turn can't overwrite a newer one.**
  Records are ordered by attempt and lease epoch.
  A turn the host stopped still records its end, unless a later one has recorded its own.

The next turn resumes the session, except that:

- **A large session** starts afresh from the handoff note.
  It is one whose last turn ended with more than `handoff_tokens` of context, because one cache write of a small context soon costs less than reading a large one on every call.
- **A cold session** starts afresh from the note, or resumes with `cold_turns: resume`.
  It is one whose last turn ended more than `handoff_minutes` ago, so its prompt cache has expired.
- **A session whose transcript is missing, or has no message in it,** starts afresh, from the note when there is one.

Without a note, a large or cold session is resumed, unless its last turn ended `done` or `finished`: nothing was pending, so there is nothing to resume it for.

A fresh session is shown again any input that a failed turn took in, because core doesn't present consumed input a second time.

**Attach.**
`open-conduit work attach` resumes the session in the workspace for a person ([operator controls](../operator-setup/#operator-controls)).
It clears the note, so the next turn resumes what they did even when the session is cold.

**Release.**
Continuity is removed once its Work has finished or is gone.
Work whose scope is disabled, or no longer bound to the executor, keeps it, since that Work may run again.

Each turn writes an `agent_turn` record to `logs/claude-code.jsonl` under `<state>/extensions/claude-code`, with its context size and why it handed off (`size`, `cold` or `missing`).
A kill can lose a record but never repeats one.

## Toolbelt over MCP

The agent's toolbelt is an MCP server named `open-conduit`, run by `os mcp`.
Its tools are `read_context`, `emit`, `create_work`, `cancel_work`, `wait`, `declare_outcome`, `call`, which reaches the operations extensions register, and `guide`, which lists those the run is granted, with their inputs and guidance, so a playbook need not repeat them.

- **One authority path.**
  Each call is checked by the host exactly as the CLI's calls are, and a refusal reaches the agent as a tool error.
- **The token stays in a private file.**
  It is never in the MCP configuration or claude's environment.
  Adoption replaces the file, and it is read again on every call.
- **Slow isn't down.**
  A call has 60 seconds.
  One that runs out says the operation may still finish, and a retry with the same `request_id` never repeats it.
  Only a management socket with nothing listening is reported as unreachable.

## Background tasks

Whatever an agent leaves running in the background is stopped when its turn ends.
Work that should outlive the turn runs as a *task*: the executor starts it and the runtime does the waiting.

| Operation | Input | Does |
| --- | --- | --- |
| `claude-code.task.start` | `command`, `name`?, `timeout_minutes`? | starts the command as a task of the Work |
| `claude-code.task.list` | | lists the Work's tasks, with state, exit code, last line and log |
| `claude-code.task.stop` | `task` (ID or name) | stops a running task |
| `claude-code.task.wait` | `tasks`?, `until`? | parks the Work until one of the tasks ends (by default any running one), or until a time |

The toolset `@claude-code.tasks` grants all four.

- **A task has no toolbelt.**
  It outlives the turn's authority, so it runs in the turn's directory and environment without the toolbelt's variables.
  Git's fetch and push fail in a task, with that reason, when they go through the toolbelt: fetch before starting one, and push after the wait.
- **A start is refused where it can't be honoured.**
  `not_supported` covers a container or sandboxed binding, a `fresh` or `shared` workspace, a turn a restarted daemon adopted, and a turn that has ended.
  A ninth running task, or the name of a running one, is refused too.
- **A start isn't repeated.**
  The same `request_id` returns the same task.
- **A task always ends.**
  It is stopped after `timeout_minutes` (240 by default, 1,440 at most) or when its Work finishes.
  Its outcome is `succeeded`, `failed`, `stopped`, `timed_out`, or `lost` when nothing recorded how it ended.
- **Disabling a scope doesn't stop its tasks.**
  A task there, or in a scope no longer bound to the executor, runs on until it ends or reaches its time limit, even if its Work is cancelled meanwhile.
  Its log is kept, and its end wakes its Work once the scope is enabled or bound again.
- **Its end is an Event.**
  `claude-code.task.ended` (schema `claude-code.task.v1`) wakes a Work parked on the task, at once if the task has already ended.
  Other input doesn't wake it early and is there when it wakes.
- **Loops are bounded.**
  The Event is derived from the attempt that started the task, so a loop of tasks and wakes stops at the [causal limits](../routing-lifecycle/#causal-limits).
- **A forgotten task is flagged.**
  A turn that ends with tasks running and no wait on them reports `tasks_unwatched`, because nothing will tell the Work when they end.

## Interactive launch

`open-conduit init --with claude` starts the setup playbook in Claude Code as the only skill of its own plugin.
The commands the host allows are passed as `--allowedTools`, so anything else still asks ([operator setup](../operator-setup/)).

## Workspace and environment

With a binding resource, a turn runs in the workspace it acquires, in mode `work` unless `workspace_mode` says otherwise.
That request wins over the resource's own `mode`, and `config check` warns when they differ ([modes](../workspaces/#modes-from-the-real-github-needs)).
The default suits sessions: a session is tied to its working directory, so a folder per run would break resuming.
A wake looks up the parked turn's workspace.

Without a resource, a turn runs in the binding's `dir`, shared by all its Work, or else in a private folder that stays the same for the Work.
A workspace or `dir` that isn't there fails the turn as `workspace_unavailable` with nothing run.
A binding with both a resource and a `dir` fails as `invalid_config`, which isn't retried.

**In a process sandbox.**
A [sandboxed](../sandboxes/#executors) claude needs a config directory of its own: set `CLAUDE_CONFIG_DIR` in the binding's `env` and grant it.
The operator's own is denied, because a hook, MCP server or plugin the agent left there would run outside the sandbox.
The policy must also grant the workspace and the model's API host, which is `api.anthropic.com`, the `provider`'s or the cloud's.

- On Bedrock that is `bedrock-runtime.<AWS_REGION>.amazonaws.com`, and on Vertex AI `<CLOUD_ML_REGION>-aiplatform.googleapis.com` (`aiplatform.googleapis.com` for `global`), or the host of `ANTHROPIC_BEDROCK_BASE_URL` or `ANTHROPIC_VERTEX_BASE_URL`.
- When the binding's variables don't say which, as when only the AWS profile names the region, none is asked for.
- A grant that lists `api.anthropic.com` for a cloud binding, which was asked for before, still launches.

A refusal is `sandbox_denied` or `sandbox_unavailable`, with nothing run.

**In a container.**
claude's config lives in the Work's own home, so the session resumes in the next container and [on another host](../sandboxes/#the-works-home).
Credentials are passed as the launch's secrets, which the provider keeps out of the container's environment.
That covers the sign-in, every selected secret and any variable named like one (`*_TOKEN`, `*_API_KEY`, `*_SECRET`, `*_PASSWORD`).
A grant without the model's API host is refused by `config check` as `container_grant`, or at launch as `sandbox_denied` for a binding on a cloud.
See [Claude Code in a container](../sandboxes/#claude-code-in-a-container).

**Environment.**
Later layers win:

1. A sanitized baseline, with the daemon's variables that the binding's own `pass_env` names.
   Any other credential in the environment, such as `ANTHROPIC_API_KEY`, is dropped, and so are `CLAUDECODE` and `CLAUDE_CODE_*`.
2. The workspace provider's variables.
3. The extensions' [run environment](../extension-protocol/).
   A run that has one can also call the toolbelt through `os`.
4. The binding config's `env`.
5. Selected secrets, which is where an API key belongs.
6. The `provider`'s endpoint and token.
   They replace any API key or Claude login, so neither is sent to another endpoint.
7. The run's identity (`OS_SCOPE_ID`, `OS_WORK_ID`, `OS_EXECUTION_ID` and `OS_ATTEMPT`).

No configured layer can set an `OS_*` name.

## Binding config

The config is checked when it loads.
A refusal names each wrong field as a [config diagnostic](../extension-protocol/#config-diagnostics) and never repeats its value.
Every field is optional:

| Field | Meaning |
| --- | --- |
| `binary` | The Claude Code CLI (default `claude`). |
| `model` | The model (default `opus`). |
| `models` | Models a Work may pick through `model` in its context. A Work that names none, or one not listed, uses `model`. |
| `permission_mode` | Default `bypassPermissions`. |
| `playbook`, `plugin_dir`, `args` | The skill turns work to (`-` or unset for none), where the skills are, and its arguments (default `{number}`). |
| `structured` | Whether a turn ends with a status (default true). |
| `status_schema` | The outcome data's schema (default `core.turn.v1`). |
| `asks` | Which statuses leave the Work with a person, and for what: `{status: words}` over `{"help": "an answer", "review": "a review"}`. An empty value asks for nothing. |
| `reply` | `text` makes a turn's final text its reply ([outcomes](#outcomes)). |
| `branch`, `workspace_mode` | The workspace request. `clone` gives a git clone that shares nothing writable with the checkout. |
| `dir` | An absolute folder a binding without a resource runs in, used as it is. In an [included folder](../config-management/#included-folders) it defaults to that folder, and a relative `dir` or `plugin_dir` resolves against it. |
| `handoff_minutes`, `cold_turns` | When a session counts as cold (default 55), and what a cold turn does: `handoff` (default) or `resume`. |
| `handoff_tokens` | The context above which the next turn starts afresh (default 400000; 0 turns it off). |
| `auto_compact_tokens` | Where Claude Code compacts in the middle of a turn (default 600000; 0 leaves its own threshold). Setting `CLAUDE_CODE_AUTO_COMPACT_WINDOW` in `env` overrides it. |
| `env`, `secret_env` | Extra variables, and the variable each selected secret is given in (its name in capitals by default). |
| `pass_env` | Variables of the executor's own process only. Name the daemon's variables in the binding's `pass_env`, outside `config`. |
| `extra_args` | More `claude` arguments. They may not set `-p`, the session or the MCP config, nor `--tools` beside `builtin_tools`. |
| `builtin_tools` | The only built-in tools offered. `[]` leaves the agent its MCP tools alone: no shell, files or web. Attaching keeps the limit. |
| `strict_mcp` | `true` makes the toolbelt the only MCP server, so none of the operator's, a project's or claude.ai's load. Attaching keeps it. Default `false`. |
| `provider` | An Anthropic-compatible endpoint other than Anthropic's ([third-party models](../../guides/third-party-models/)): `base_url`, and `auth_token_secret`, a selected secret sent as the bearer token. `env` and `secret_env` may then not set its variables (`provider_env`). |
| `usage` | `true` lets `doctor` read the subscription's 5-hour and 7-day usage and warn at 90%. Off by default, because it reads the login token. It doesn't apply with a `provider`. |
| `home_seed` | For a container binding, an absolute directory copied into the Work's home on first use, without its `.credentials.json`. Use plain files: a symbolic link to a host path dangles in the container. |

## Setup probe

`claude-code.status` tells a [setup session](../setup-sessions/) whether `claude` is installed, and which credential a turn would use: `secret`, `api_key`, `subscription` or `provider`.
A credential in the daemon's environment that the binding doesn't pass doesn't count, because it never reaches a turn.
The probe never returns the token or account detail, and starts no session.

To try a binding's credential against its endpoint, run `open-conduit doctor --check-secrets` ([`claude-code-auth`](../observability-history/#doctor)).

## Limitations

- **Tasks need a host turn.**
  A task can't yet join a sandbox or container.
- **Tasks don't join tracker waits.**
  A Work waits on a task with `claude-code.task.wait`, not as a condition of a wait such as `github.wait`.
  Other news queues until a task ends or `until` comes.
- **An in-process Workflow can't be a task.**
  Run it headless with `claude -p` as a task instead.
