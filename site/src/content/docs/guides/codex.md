---
title: Run agents on Codex
description: Have Open Conduit's agents work your issues on the OpenAI Codex CLI instead of Claude Code.
---

Open Conduit's agents run on Claude Code by default. They can run on the [Codex CLI](https://developers.openai.com/codex/cli) instead. The playbooks, the toolbelt and the way an issue is worked stay the same. Only the agent binding's executor changes.

## What you need

- **The Codex CLI**, installed and signed in on the machine the daemon runs on: `codex login`, or an API key you store as a secret (see [the API key](#use-an-api-key)).
- **The Codex package.** Homebrew, the release archives and the install script bundle it in `extensions/codex/`, so there's nothing to install. Check it's there with `open-conduit extension list`. A source build brings no packages: run `make packages` and then `open-conduit extension install dist/packages/codex`, beside the other packages you use ([install](/open-conduit/start/install/#from-source)).

## Set it up

Set the whole thing up with Codex, which opens a Codex session on Open Conduit's setup guide:

```sh
open-conduit init --with codex
```

Codex asks you before each command that changes anything outside the checkout, the config included. Tell it you want the agents on Codex too.

Or add a repository by hand:

```sh
open-conduit init github --repo acme/web --checkout ~/Code/web --executor codex --require agent
```

With `--require agent`, agents take only the issues labelled `agent`. Without it, they take every open issue the repository's owner, members and collaborators have opened, so a backlog starts all at once ([what gets picked up](/open-conduit/workflows/github/#what-gets-picked-up)).

`--executor codex` puts the agent binding on `codex`. The rest of the scope is the same as `init github` writes without it. For a scope you already have, change its agent binding's executor, then check the config:

```sh
open-conduit config set /scopes/web/bindings/agent/executor '"codex"'
open-conduit config check
```

Settings only Claude Code reads, such as `permission_mode` or `builtin_tools`, are refused on a Codex binding. Remove them, then use the settings below.

## Settings

All of these are optional and go in the binding's `config`:

| Setting | What it does |
| --- | --- |
| `model` | The Codex model, for example `gpt-5-codex`. Unset, Codex uses its own default. |
| `sandbox` | What the agent's commands may touch: `danger-full-access` (the default: it pushes branches and calls the network), `workspace-write` or `read-only`. Codex never stops to ask for approval, because nobody is there to answer. |
| `binary` | The Codex CLI, if it isn't `codex` on the daemon's `PATH`. |
| `extra_args` | More `codex exec` arguments, such as `["--search"]` for web search. |
| `timeout_seconds` | Ends a turn sooner than the binding's own `timeout_seconds`, beside `config`, which is the setting for how long a turn may run (an hour by default). |
| `handoff_minutes`, `cold_turns` | As for Claude Code: a turn more than `handoff_minutes` (55) after the last starts a new thread from the agent's handoff note, unless `cold_turns` is `resume`. |
| `handoff_tokens` | Once a turn ends with more context than this, the next turn starts a new thread from the agent's handoff note instead of resuming (default 200000; 0 always resumes). |
| `auto_compact_tokens` | Where Codex compacts a thread in the middle of a turn (default 250000; 0 leaves Codex's own threshold). |
| `provider` | A model provider other than OpenAI, such as OpenRouter, LiteLLM or Ollama. It must speak the Responses API. See [use models from other providers](/open-conduit/guides/third-party-models/#codex). |

`playbook`, `branch`, `args`, `workspace_mode`, `dir`, `env` and `secret_env` work as they do for Claude Code. The [Codex executor](/open-conduit/architecture/codex-executor/#binding-config) page lists every field.

Codex runs with a clean environment of its own. For it to see variables from the daemon's environment, such as a proxy or a `CODEX_HOME` that keeps its login somewhere other than `~/.codex`, name them in the binding's own `pass_env`, beside `config` rather than inside it:

```sh
open-conduit config set /scopes/web/bindings/agent/pass_env '["CODEX_HOME", "HTTPS_PROXY"]'
```

### Use an API key

Codex otherwise uses your `codex login`. To use an OpenAI API key instead, store it, select it on the binding and map it to `CODEX_API_KEY`, the variable `codex exec` signs in with (it doesn't read `OPENAI_API_KEY` without a login):

```sh
open-conduit secret set openai
```

```json
"secret_names": ["openai"],
"config": { "playbook": "work-issue", "secret_env": { "openai": "CODEX_API_KEY" } }
```

The scope's `secret_refs` names `openai`, as for any secret ([configuration and secrets](/open-conduit/guides/configuration/)).

`open-conduit doctor --check-secrets` checks the key: `codex-auth` lists OpenAI's models with it (or the provider's, for a binding with a `provider`) and says `ok` or `unauthorised` for each binding. A binding that signs in with your `codex login` shows `not_checked`, because a ChatGPT sign-in has no free request to try; `codex login status` shows whether you're signed in.

### Run Codex in a container

A binding with a `container` runs each turn in a container, so the agent can reach only what the container's config grants: not your home, your own Codex login, or Open Conduit's state. [Process sandboxes and containers](/open-conduit/architecture/sandboxes/#containers) describes the config and the Docker provider.

- **The image** needs Codex on its `PATH` (or at the binding's `binary`) and `/bin/sh`, `sed` and `head`. `open-conduit doctor` runs `codex --version` in it and fails if Codex isn't there.
- **Sign in with a secret.** Your `codex login` stays on the host. Select an API key and map it to `CODEX_API_KEY` as [above](#use-an-api-key), or use a `provider` with its `api_key_secret`. Codex's sessions live in the Work's own home, so its next turn resumes the thread in a new container.
- **Allow the model's API.** The container's `network.allow` must hold `api.openai.com`, or the provider's host, or the turn is refused before it starts. Add the hosts the work needs as well, such as `github.com`.
- **Leave `sandbox` at its default**, `danger-full-access`: the container is the boundary, and Codex's own sandboxes may not work inside one.

### Run Codex in a process sandbox

A binding with a `sandbox` runs each turn inside a process sandbox on the host, such as srt, so the agent can reach only what the sandbox's policy grants: not your home's secrets, your own Codex login, or Open Conduit's state. [Process sandboxes](/open-conduit/architecture/sandboxes/) describes the policy and the srt provider.

- **Give Codex a home of its own.** Set `CODEX_HOME` in the binding's `env` to an absolute directory no host-side Codex uses, and grant it in the sandbox's `write` list. Codex keeps its sessions and config there, so the next turn resumes the thread. A binding without one, or with your own `~/.codex`, is refused before anything runs, and your `~/.codex` is out of the sandbox's reach whatever the policy says.
- **Sign in there.** Your `codex login` stays outside. Select an API key and map it to `CODEX_API_KEY` as [above](#use-an-api-key), use a `provider` with its `api_key_secret`, or sign in once with `CODEX_HOME=<that directory> codex login`. `doctor --check-secrets` can't try a login, so for a sandboxed binding without a key it shows `not_checked` and points you at `CODEX_HOME=<that directory> codex login status`.
- **Allow the model's API.** The policy's `network.allow` must hold `api.openai.com`, or the provider's host, or the turn is refused before it starts. Add the hosts the work needs as well, such as `github.com`.
- **On macOS, leave `sandbox` at its default**, `danger-full-access`. macOS doesn't let Codex start its own sandbox inside another, so a sandboxed binding with `workspace-write` or `read-only` is refused there. On Linux the setting is passed to Codex as it is, but whether its own sandbox starts inside the process sandbox hasn't been verified yet, so `danger-full-access` is the safe choice there too.

## What's different from Claude Code

An agent on Codex works an issue in the same turns: it starts on the issue, ends each turn with a status, and picks the thread up again when a comment, a check result or a merge arrives. A comment that arrives while it's working is taken in at the end of that turn, before it reports. These things differ:

- **No attach.** `open-conduit work attach` can't take over a Codex session yet. Run `codex resume` in the workspace if you need to look inside one.
- **Plainer messages.** The agent gets each event's type, author, title, link and text, but not the reply hints Claude Code gets, such as which operation answers an inline review comment. It finds those with the GitHub tools itself.
- **Usage limits** name a reset time only when Codex has written one in its session file. The Work is held until then, or tried every 30 minutes when there is none, and carries on in the same thread. On Claude Code the reset nearly always comes with the limit.

`open-conduit runs log ID` shows what the agent said and did, and `--follow` shows it as it happens. `--transcript` prints Codex's own events instead.
