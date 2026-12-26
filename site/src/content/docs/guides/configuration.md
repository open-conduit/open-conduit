---
title: Configuration and secrets
description: Where the config lives, what a scope holds, how to edit it and how credentials are referenced.
---

## Where the config lives

The config is one JSON file at `~/.config/open-conduit/config.json` (or `$XDG_CONFIG_HOME/open-conduit/config.json`). `open-conduit config path` prints where it is, and `--config` or `OPEN_CONDUIT_CONFIG` points elsewhere.

`open-conduit adapters [TYPE]` lists every integration and the fields it takes.

## What a scope holds

Each workflow is a **scope**. A scope always names what it may use:

- **`connections`** (top level) are the services Open Conduit talks to, such as GitHub or Slack, each with references to its credentials.
- **`authorization`** is the ceiling of connections and operations the scope may use.
- **`extensions`** are the integrations that turn what happens in a service into Events.
- **`routes`** send those Events to a binding, and choose what happens when one arrives while an attempt is running: `queue`, `inject`, `interrupt` or `drop`.
- **`bindings`** name an executor (`claude-code`, `codex`, `antigravity` or `shell`), the operations its runs may call, optionally a `resource` such as a Git checkout to work in, and optionally a `sandbox` or `container` that limits what its runs can reach.

The [workflow pages](/open-conduit/workflows/github/) each show a complete, minimal example.

## Make a workspace only when it's needed

A binding with a `resource` normally has its workspace made before each new piece of work starts.
When much of that work only answers a question or triages an issue, set `on_demand` and it starts without one:

```json
{
  "name": "agent",
  "executor": "claude-code",
  "operations": ["resource.acquire", "resource.refresh", "github.issue.view", "github.issue.comment", "github.file.view"],
  "resource": {"provider": "git", "on_demand": true, "config": {"checkout": "/home/me/code/project"}}
}
```

- **The agent asks for a workspace with `resource.acquire`.**
  Its turn ends, and it starts again in the workspace with the same conversation.
  The workspace is at the version of the project it has been reading, and is kept as any other is.
- **Until then it has the project's instructions and no other file.**
  It is given what it would read in a workspace as it starts: `CLAUDE.md`, `.claude/rules` and what they import for Claude Code, `AGENTS.md` for either, and the additions to its playbook.
  Skills, hooks and settings come with the workspace.
  Give it operations to read other files, such as `github.file.view`.
- **If the workspace can't be made**, the agent is told why and carries on without it, or asks again.
- **It needs `claude-code`, `codex` or `antigravity`**, or an installed executor that supports it.
  Add `resource.acquire` to the scope's `authorization.operations` as well as the binding's `operations`.

## Let a run make what it needs as it works

An installed package can offer things to make for a run that asks, such as a branch of a database.
Grant them to a binding by name in `resources`:

```json
{
  "name": "agent",
  "executor": "claude-code",
  "operations": ["resource.acquire", "github.issue.view", "github.issue.comment"],
  "resources": [
    {"name": "db", "provider": "branches", "access": ["connect"], "config": {"service": "/srv/branches"}}
  ]
}
```

- **The agent asks with `resource.acquire`**, giving the resource's name, and carries on in the same turn.
  Asking again gives it the same one, however many of its subagents ask.
- **`access` is all the run may do with it.**
  Each access is granted by name, and none implies another.
  `config check` lists what a provider offers if you name one it doesn't have.
- **`belongs_to` says who shares it, and whose end removes it**: the `work` (the default), one `execution`, or the `work_and_children`, where each child Work's binding needs the same grant.
- **`limit`** is how many of a kind the agent may have at once, by naming them.
  It is 1 unless you raise it.
- **`retain_failed_seconds`** keeps it for a while when the Work failed, so you can look at it.
- **`pass_env`** names variables of the daemon's that its provider may read.

`open-conduit doctor` says how many there are, and names any that can't be removed or whose provider can't say whether it was made.

## Edit it

```sh
open-conduit config show
open-conduit config get /scopes/0/name
open-conduit config set /settings/webhooks '{"addr": "127.0.0.1:8787", "tunnel": {"provider": "ngrok"}}'
open-conduit config unset /settings/webhooks
open-conduit config edit                             # a full-screen editor
open-conduit config check                            # validate offline
```

`get`, `set` and `unset` take a JSON pointer and validate before saving. A running daemon picks up a changed file only when you run `config apply FILE`, which applies over the daemon's current generation; `--generation N` applies only if N is still current, for scripts that must not overwrite a change made meanwhile. Restarting does not apply it: the daemon resumes its active stored generation and logs a warning at startup when the file differs.

## Config in a working folder

A folder can hold everything one workflow needs: its files, the agent's instructions (`CLAUDE.md`, `AGENTS.md`), its skills (`.claude/skills`) and its Open Conduit scopes in `.open-conduit/config.json`. The main config includes the folder beneath one of its own scopes:

```sh
cd ~/Code/web
open-conduit config include add --parent personal
```

The folder's file holds only scopes, in the same shape as the main config's:

```json
{
  "version": 1,
  "scopes": [{
    "id": "web", "name": "Web",
    "bindings": [{"name": "agent", "executor": "claude-code", "requires": {"toolbelt": "mcp"}, "operations": ["emit", "read_context", "declare_outcome"], "secret_names": [], "config": {}}],
    "routes": [{"name": "incoming", "handler": "manual", "binding": "agent", "active_policy": "queue", "config": {}}]
  }]
}
```

- **Beneath the parent.** A scope without a `parent` sits under the include's parent. It inherits that scope's authorization and secrets, and can only narrow them.
- **No credentials.** A folder can't define connections, settings or secret references. It selects the secret names its parent already has, so a cloned repository can't run a `cmd:` reference of its own.
- **Runs in the folder.** A `claude-code` binding without a resource or `dir` runs in the folder, and a relative `dir` or `plugin_dir` is resolved against it.
- **Read-only to confined runs.** A run in a sandbox or container can't change an included folder's `.open-conduit` directory, or the playbooks its bindings name unless the binding's `write` names that exact directory.
- **Safe to delete.** If the folder or its file goes, the configuration still applies. Its scopes stay as last applied, but disabled, until the folder is back. `config check` warns about it, and until the folder is back or the include removed, a sandboxed or contained run that could write there doesn't start. To drop them for good, run `open-conduit config include remove FOLDER`.

As with the main file, edits to a folder's config take effect on `config apply`.

## Sandboxes

Without a sandbox, an agent runs as you: it can read anything your account can, including Open Conduit's own operator token, and reach any host. A binding's `sandbox` runs its executor in a process sandbox (srt), and its `container` runs it in a Docker container, so a run reaches only its workspace, the hosts you list and its own toolbelt. [Sandbox your agents](../sandboxes/) covers choosing one, setting it up and what each protects.

## Secrets

The config never holds a credential, only a reference to one:

| Reference | Reads the secret from |
| --- | --- |
| `env:NAME` | an environment variable |
| `file:NAME` | a file |
| `stored:NAME` | the value the daemon's secret store holds under this name, in whichever store that is. It can be set before the value exists, and fails until then |
| `keyring:NAME` | the OS keyring |
| `cmd:COMMAND` | a command's output |

By default GitHub uses `cmd:gh auth token`. To store a token instead, enter it with `secret set` (it is read from stdin and never shown) and point the connection at the reference it prints:

```sh
open-conduit secret set github-token
open-conduit config set /connections/github/secret_refs/token '"keyring:github-token"'
```

A secret you change with `secret set`, on the **Secrets** page or by applying a config takes effect at once. The daemon holds a secret that checks incoming webhooks for up to a minute, so one you change somewhere else, such as in Keychain Access, starts checking them within a minute. A run gets its secrets as they are when it starts.

`secret set` reads a whole file piped into it, which is how a multi-line secret such as a GitHub App's private key goes in. In the browser, the web view's **Secrets** page (admin role) stores a value under a name for a `stored:` reference, typed or, for a multi-line value, chosen as a file of up to 64 KB. The value goes straight to the daemon's secret store and is never shown again. To have agents write to GitHub as a bot rather than as you, see [give agents their own GitHub account](../github-bot/).

Secrets go to the macOS Keychain or, on Linux, the Secret Service through `secret-tool`. Without either, `secret set` falls back to an owner-only `secrets.json` beside the config and says so. When `settings.secret_store` names a secrets manager such as `aws-sm`, `secret set` and the Secrets page store there instead, through the running daemon.

## Webhooks

Without webhooks the daemon reconciles with each service on an interval, so nothing is lost. For lower latency, store a listener and tunnel in `settings.webhooks`, for example `{"addr": "127.0.0.1:8787", "tunnel": {"provider": "ngrok", "config": {"domain": "hooks.example.ngrok.app"}}}`. Any free local port works. `provider` is any tunnel type a bundled or installed package provides (`ngrok` and `cloudflared` are bundled), and `config` is that package's own. `open-conduit adapters ngrok` lists its fields. If a URL already reaches the listener, give `{"addr": …, "public_url": "https://…"}` instead. `serve --webhook-addr … --tunnel TYPE --tunnel-config '{…}'` overrides it for one run.

The tunnel runs from its package, which sees only a minimal environment. ngrok and cloudflared still read their own config files (`ngrok config add-authtoken` writes one). If yours reads a variable instead, such as `NGROK_AUTHTOKEN`, grant it to the package:

```sh
open-conduit config set /settings/extensions/ngrok '{"pass_env": ["NGROK_AUTHTOKEN"]}'
```

Every field, its default and when a change takes effect is in [the configuration reference](../../reference/config/), and the operations `authorization.operations` can grant are in [the toolbelt operations reference](../../reference/operations/). For the full contract, see [configuration, secrets and local management](../../architecture/config-management/) and [the configuration schema](https://github.com/open-conduit/open-conduit/blob/main/docs/architecture/config.schema.json).
