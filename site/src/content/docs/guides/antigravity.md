---
title: Run agents on Antigravity
description: Have Open Conduit's agents work your issues on Google's Antigravity CLI instead of Claude Code.
---

Open Conduit's agents run on Claude Code by default. They can run on Google's [Antigravity CLI](https://antigravity.google/docs/cli/headless/) (`agy`) instead. The playbooks, the toolbelt and the way an issue is worked stay the same. Only the agent binding's executor changes.

## What you need

- **The Antigravity CLI**, installed and signed in on the machine the daemon runs on: `agy login`, or a Gemini API key you store as a secret (see [the API key](#use-an-api-key)). Google builds it for macOS and for Linux with glibc, so it doesn't run on Alpine.
- **The Antigravity package.** Homebrew, the release archives and the install script bundle it in `extensions/antigravity/`, so there's nothing to install. Check it's there with `open-conduit extension list`. A source build brings no packages: run `make packages` and then `open-conduit extension install dist/packages/antigravity`, beside the other packages you use ([install](/open-conduit/start/install/#from-source)).

**Whose sign-in it is.** [Google's terms](https://antigravity.google/docs/faq) allow the CLI to be run this way by another program, but not one person's plan to be shared or pooled between several. If your agents work for a team, read them before you sign the daemon in with your own account.

## Set it up

Set the whole thing up with Antigravity, which opens an Antigravity session on Open Conduit's setup guide:

```sh
open-conduit init --with agy
```

It asks you before each command its own settings don't already allow. Tell it you want the agents on Antigravity too.

Or add a repository by hand:

```sh
open-conduit init github --repo acme/web --checkout ~/Code/web --executor antigravity --require agent
```

With `--require agent`, agents take only the issues labelled `agent`. Without it, they take every open issue the repository's owner, members and collaborators have opened, so a backlog starts all at once ([what gets picked up](/open-conduit/workflows/github/#what-gets-picked-up)).

`--executor antigravity` puts the agent binding on `antigravity`. The rest of the scope is the same as `init github` writes without it. For a scope you already have, change its agent binding's executor, then check the config:

```sh
open-conduit config set /scopes/web/bindings/agent/executor '"antigravity"'
open-conduit config check
```

A setting that the Antigravity CLI can't honour, such as `builtin_tools` or `provider`, is refused with what to do instead. Remove it, then use the settings below.

`open-conduit doctor` says whether the CLI is there and signed in. It asks the CLI itself, which costs nothing.

## Settings

All of these are optional and go in the binding's `config`:

| Setting | What it does |
| --- | --- |
| `model` | A model that `agy models` lists, for example `gemini-4-neon-high`. Unset, the CLI uses its own default. |
| `effort` | The reasoning effort, for a model whose name doesn't say its own. |
| `permission_mode` | What the agent may do unasked: `always-proceed` (the default: it pushes branches and calls the network), or the CLI's `accept-edits` or `auto` mode. Nobody is there to approve anything else, so the CLI refuses it and the turn fails, naming what was refused. |
| `allow` | Rules for what `accept-edits` and `auto` would ask about, such as `["command(git)"]`. They take the place of the `allow` rules in the CLI's own settings. |
| `deny` | Rules for what the agent may never do, such as `["command(git push)"]`, whatever the `permission_mode`. |
| `binary` | The Antigravity CLI, if it isn't `agy` on the daemon's `PATH`. |
| `extra_args` | More `agy` arguments, such as `["--add-dir", "/srv/docs"]`. |
| `timeout_seconds` | Ends a turn sooner than the binding's own `timeout_seconds`, beside `config`, which is the setting for how long a turn may run (an hour by default). |
| `handoff_minutes`, `cold_turns` | As for Claude Code: a turn more than `handoff_minutes` (55) after the last starts a new conversation from the agent's handoff note, unless `cold_turns` is `resume`. |
| `handoff_tokens` | Once a turn ends with more context than this, the next turn starts a new conversation from the agent's handoff note instead of resuming (default 200000; 0 always resumes). |

`playbook`, `branch`, `args`, `workspace_mode`, `dir`, `env` and `secret_env` work as they do for Claude Code. The [Antigravity executor](/open-conduit/architecture/antigravity-executor/#binding-config) page lists every field.

**To forbid something**, add a `deny` rule. A rule is one of the CLI's actions and its target, not Claude Code's `Bash(git push:*)`:

```sh
open-conduit config set /scopes/web/bindings/agent/config/deny '["command(git push)", "write_file(/etc)"]'
```

The agent is told it was refused, and the turn goes on. The `deny` rules in the CLI's own `~/.gemini/antigravity-cli/settings.json` hold too, unless the binding runs in a container or has a `HOME` of its own, where that file isn't read.

The CLI runs with a clean environment of its own. For it to see variables from the daemon's environment, such as a proxy, name them in the binding's own `pass_env`, beside `config` rather than inside it:

```sh
open-conduit config set /scopes/web/bindings/agent/pass_env '["HTTPS_PROXY"]'
```

On a Linux desktop the CLI may keep its sign-in in the keyring, which it reaches over the session bus. If a run or `doctor` says it isn't signed in and `agy login --status` in your own terminal says it is, add `DBUS_SESSION_BUS_ADDRESS` to that list.

### Use an API key

The CLI otherwise uses your `agy login`. To use a Gemini API key instead, store it, select it on the binding and map it to `GEMINI_API_KEY` (the CLI doesn't read `GOOGLE_API_KEY`):

```sh
open-conduit secret set gemini
```

```json
"secret_names": ["gemini"],
"config": { "playbook": "work-issue", "secret_env": { "gemini": "GEMINI_API_KEY" } }
```

The scope's `secret_refs` names `gemini`, as for any secret ([configuration and secrets](/open-conduit/guides/configuration/)).

To send its requests to another endpoint that speaks the Gemini API, set `GOOGLE_GEMINI_BASE_URL` in the binding's `env`. Antigravity speaks no other provider's API.

`open-conduit doctor --check-secrets` checks the key: `antigravity-auth` lists the endpoint's models with it and says `ok` or `unauthorised` for each binding.

### Run Antigravity in a container

A binding with a `container` runs each turn in a container, so the agent can reach only what the container's config grants: not your home, your own Antigravity sign-in, or Open Conduit's state. [Process sandboxes and containers](/open-conduit/architecture/sandboxes/#containers) describes the config and the Docker provider.

- **The image** needs glibc, CA certificates (Debian's `ca-certificates`), `agy` on its `PATH` (or at the binding's `binary`) and `/bin/sh`, `sed`, `head` and `tee`. `open-conduit doctor` runs `agy --version` in it and fails if it isn't there.
- **Sign in with a secret.** Your `agy login` stays on the host. Select a Gemini API key and map it to `GEMINI_API_KEY` as [above](#use-an-api-key). The CLI's conversations live in the Work's own home, so its next turn resumes the conversation in a new container.
- **Allow the model's API.** The container's `network.allow` must hold `generativelanguage.googleapis.com`, or the host of `GOOGLE_GEMINI_BASE_URL`, or the turn is refused before it starts. Add the hosts the work needs as well, such as `github.com`.

### Run Antigravity in a process sandbox

A binding with a `sandbox` runs each turn inside a process sandbox on the host, such as srt, so the agent can reach only what the sandbox's policy grants: not your home's secrets, your own Antigravity sign-in, or Open Conduit's state. [Process sandboxes](/open-conduit/architecture/sandboxes/) describes the policy and the srt provider.

- **Give it a home of its own.** Set `HOME` in the binding's `env` to an absolute directory that nothing else uses, and grant it in the sandbox's `write` list. The CLI keeps its conversations and settings there, so the next turn resumes the conversation. A binding without one, or with your own home, is refused before anything runs.
- **Sign in with a secret.** The sandbox hides your own sign-in. Select a Gemini API key and map it to `GEMINI_API_KEY` as [above](#use-an-api-key).
- **On macOS, grant it terminals and loopback.** The CLI runs every command in a terminal and talks to itself over a loopback port, so set `"terminal": true` and `"loopback": true` (in `network`) in the policy. Without them the turn is refused before it starts. macOS can't tell the agent's own from yours, so with them the agent can also use any terminal you have open and any service listening on your machine's loopback. If that is too much, use a container.
- **Allow the model's API.** The policy's `network.allow` must hold `generativelanguage.googleapis.com`, or the host of `GOOGLE_GEMINI_BASE_URL`, or the turn is refused before it starts. Add the hosts the work needs as well, such as `github.com`.

The CLI has a sandbox of its own (`--sandbox`), which a binding can't turn on: where the machine can't run it, the CLI goes on without it and doesn't say so.

## What's different from Claude Code

An agent on Antigravity works an issue in the same turns: it starts on the issue, ends each turn with a status, and picks the conversation up again when a comment, a check result or a merge arrives. A comment that arrives while it's working is taken in at the end of that turn, before it reports. These things differ:

- **It reads `AGENTS.md` and `GEMINI.md`**, not `CLAUDE.md`. If your project's rules are only in `CLAUDE.md`, give it one of the others too.
- **No attach.** `open-conduit work attach` can't take over an Antigravity session yet. Run `agy --conversation <id>` in the workspace if you need to look inside one. The ID is in the first line of the run's transcript.
- **Plainer messages.** The agent gets each event's type, author, title, link and text, but not the reply hints Claude Code gets, such as which operation answers an inline review comment. It finds those with the GitHub tools itself.
- **No reset time for usage limits.** When your plan is used up the Work is tried every 30 minutes, and carries on in the same conversation. `agy usage` shows what is left. `open-conduit plan-usage` doesn't list it.

`open-conduit runs log ID` shows what the agent said and did, and `--follow` shows it as it happens. `--transcript` prints the CLI's own events instead.
