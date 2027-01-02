---
title: "Operator setup, doctor and engineering controls"
description: "How an operator sets up, checks and controls Open Conduit: init and config commands, secrets, doctor checks, Work controls, webhooks and tunnels, and dry run."
---

This page covers what an operator does to set up, check and control a daemon, and what each step guarantees.
Everything here goes through public surfaces: the management API ([B05](../config-management/)) and the extension contracts.
For day-to-day use see the [operating guide](../../guides/operating/) and the [CLI reference](../../reference/cli/).

## Setup from nothing

```sh
open-conduit init github --repo acme/web --scope web --checkout ~/Code/web   # or --no-workspace; --holds; --token REF
open-conduit secret set github-token                                   # only when the token is not cmd:gh auth token
open-conduit config set /connections/github/secret_refs/token '"keyring:github-token"'
open-conduit config check
open-conduit serve                                                     # settings.webhooks for webhooks, --dry-run to watch
open-conduit doctor --check-secrets
open-conduit tui
```

- **`init`** lists the setups the extensions offer, and **`init <type>`** runs one ([extension-owned setup](#extension-owned-setup)).
  It merges into an existing config and never replaces a scope without `--force`.
  `--dry-run` prints the result and writes nothing.
- **`init github`** detects the current directory's GitHub remote and adds one scope for a repository.
  - The token defaults to `cmd:gh auth token`.
    `--token` takes only a reference and refuses a literal.
  - `--no-workspace` writes a scope with no checkout, whose turns run in a private directory.
    With a checkout, the binding also gets `github.git.credential`, so its pushes can go out as a bot when the connection is set to do that.
  - `--holds` adds the binding and route for scheduled holds.
  - `--executor codex` or `antigravity` uses the [Codex](../codex-executor/) or [Antigravity](../antigravity-executor/) executor instead of `claude-code`, with the same playbook, tools, branch and workspace.
- **`config path|show|get|set|unset|check`** work on JSON pointers, which address array elements by `id` or `name`, such as `/scopes/web/bindings/agent/config/model`.
  - Edits keep your key order and any text they don't touch.
    `show` and `get` redact `secret_refs`, and `set` refuses a value there that isn't a reference.
  - Every edit is validated offline before it is saved, without a daemon or resolving a secret, and an invalid edit leaves the file unchanged.
    An installed package checks its own entries' config.
  - A running daemon changes only through `config apply`, never because the file did.
- **`config include add [FOLDER] --parent SCOPE`** and **`config include remove [FOLDER]`** add or remove an [included folder](../config-management/#included-folders).
  FOLDER defaults to the current directory and is written as an absolute path.
- **`config edit`** opens a full-screen editor with the adapters' documented fields, validated before saving ([installed integrations](../installed-integrations/)).
- **`secret set NAME`** reads the value from stdin, with no echo on a terminal, and never takes it as an argument.
  It prints only the reference.
  - It stores the value where `settings.secret_store` says.
    A provider's store, such as `aws-sm`, is written through the running daemon.
    With no daemon running, the command says so and stores nothing anywhere else.
  - Without that setting it uses the platform keyring and, if that refuses, says so and falls back to the owner-only `secrets.json` beside the config.
    `--store keyring|file|SCHEME` picks the store instead.

### Setup with a coding agent

**`init --with EXECUTOR`** starts an executor's own CLI on the [setup playbook](https://github.com/open-conduit/extension-setup/blob/main/playbooks/setup.md) in your terminal.
It takes any installed or bundled executor that offers an interactive launch, by name or by a launch name it declares.
[Claude Code](../claude-code-executor/#interactive-launch) (`--with claude`), [Codex](../codex-executor/#setup) and [Antigravity](../antigravity-executor/#setup) (`--with agy`) are bundled, and an unknown name lists the executors that offer one.

- **The host decides what the session may do.**
  Without asking, it may run only `open-conduit config`, `doctor`, `health`, `secret path` and `init TYPE --dry-run`.
  The executor only expresses that in its CLI's terms, and a CLI with no such list asks instead.
- **The session gets no toolbelt credentials.**
  Its environment is yours without them, with `OPEN_CONDUIT_CONFIG` set and any variables the executor adds.
  The executor never sees your environment, and a launch that would set `OS_*` or `OPEN_CONDUIT_CONFIG` is refused.

The same playbook runs in the browser as a [setup session](../setup-sessions/), where the agent only proposes changes.

## Doctor

`open-conduit doctor [--check-secrets]` (`GET /v1/doctor`) runs the [core checks](../observability-history/#doctor) and each extension's own, listed under its name.
An installed package's checks appear the same way as a bundled one's.
Details carry codes, identifiers and counts, never references or secret values.

The `extensions` check reports the packages' own health.
It fails for each ingress source the runtime refused to register (`ingress_namespace_owned`, `ingress_name_taken`, `not_own`), and names the scope, the source in the way and the fix.
A refused source takes no Events.

| Check | Status and codes |
| --- | --- |
| `github` | For each entry: registration failures (`fail`, such as `github_connection_required`), a change to it that waits for a restart of the daemon (`restart_required`, as `warn`), rate-limit pauses, dry run, the state of its last scan (`reconcile_failing`), writes to GitHub that fail (`projection_failing`, with the write's `stage:code`, `store_failed` or a read's code), logins the config names that now belong to another GitHub account or to none ([`login_moved`](../github-extension/#named-logins), as `warn`), and each webhook route with its managed hook: whether it is set (`ok`, `dry_run`, `hook_permission_denied`) and how its last delivery went (`hook_delivery_failing` as `warn`, with GitHub's status and message). It also counts the [failed deliveries sent again](../github-extension/#push), or says why none are. It makes no service calls. |
| `github-allowance` | How much of each hourly GitHub allowance is used, by connection, and how many of those requests this daemon made: what they were for (webhooks, scans, agents' tools and so on) and the endpoints that took the most. The rest is whatever else uses the same credential. `allowance_low` (`warn`) from 80%. It goes by the answers the daemon has already had, so it makes no service calls, and the daemon's own count starts again with the daemon. |
| `github-auth` | Only with `--check-secrets`. Signs in as each entry's credentials and reads the repository ([codes](#github-auth-codes)). |
| `github-access` | For each binding that reaches GitHub, the repositories its runs may use and where each comes from ([which repositories a Work may use](../engineering-tools/#which-repositories-a-work-may-use)). `resource_other_host` (`warn`) when its `git` resource is on another host than its connection's. `resource_no_connection` (`warn`) when it clones a GitHub repository with no `github` connection and no entry for it, so it gets no GitHub access to it. For a binding with `access.github`, what that lists, and `resource_not_allowed` (`warn`) when the binding clones a repository that git may not use. |
| `github-capability` | Valid configuration that still stops GitHub work: no `github` route, a route whose binding has no toolbelt, a claude-code binding without `github.context` or `declare_outcome`, a hold route that doesn't bind `github-hold` or comes after `github`, and (info) scheduled issues not claimed for want of a hold route. |
| `github-git-bot` | For each git workspace whose connection has `git` `bot`: `git_credential_not_granted` (`warn`) when the binding lacks `github.git.credential`, so every push is refused; `ssh_remote` (`warn`) when the push remote is SSH, whose pushes use the operator's own key; `not_configured` (info) without one. For each binding granted `github.git.read` and not `github.git.credential`, whatever its connection's `git`: `not_read_only` (`warn`) when git wouldn't sign in with a token that can only read, so its runs don't start, and `ssh_remote` when its remote is an SSH address the host doesn't sign in to. `access_not_held` (`warn`) for a binding with `access.github` and a git operation whose connection's `git` isn't `bot`, so its runs don't start. |
| `git` | For each binding whose workspace comes from a checkout, the folder its runs use. `checkout_missing` (`fail`) when the folder doesn't exist, `checkout_not_a_clone` (`fail`) when it isn't the root of a git clone, and `checkout_unreadable` when git can't use it (`fail`) or didn't answer in time (`warn`). `config check` accepts such a config, because it may be written for another machine. |
| `grants` | Bindings whose playbook uses operations that they or their scope don't grant, and operation lists that name an earlier version of a toolset instead of the toolset, with the `config set` that adopts it ([toolsets](../toolbelt-management/#toolsets)). `granted` or `drift` (`warn`). |
| `<extension>-config`, such as `github-config` or `slack-config` | Settings that are valid and can't do what they say: a route with no entry to take from, one of two settings that need each other, a name that matches nothing. `ok`, or `no_effect` (`warn`) with an item for each, which says what to change. `config check` gives the same warnings. |
| `budgets` | Budgets in a unit that no turn has reported in the last 30 days, such as a misspelt one. `ok`, or `unit_not_reported` (`warn`). Needs a daemon. |
| `sandboxes` | What a sandbox provider says should change in a policy it accepts, such as a `write` path that is a symbolic link, with the real path to use ([sandboxes](../sandboxes/#the-filesystem-policy-survives-symlinks-aliases-and-mounts)). `ok`, `policy_warnings` (`warn`), or `unchecked` (`warn`) when the provider fails or doesn't answer. |
| `webhooks` | `reconcile_only` (info) with no listener. Otherwise the bound address, the tunnel and public URL, where each setting came from, forwarded and refused requests, and when a delivery last arrived. `tunnel_down` while there is no URL yet; `tunnel_failed` while a stopped run restarts; `tunnel_unreachable` (`warn`) when the public URL stopped answering; `tunnel_invalid` or `tunnel_unavailable` (`fail`) when the provider refused the config or no package provides the type; `restart_required` when `settings.webhooks` changed since `serve` started. |
| `ngrok`, `cloudflared` | The configured provider's version, or `tunnel_unavailable` (`fail`) when it doesn't run. `not_configured` (info) when the tunnel is another type. |
| `srt` | When a binding declares an srt sandbox: its version and path, `untested_version` (`warn`), or `srt_unavailable`, `userns_unavailable`, `seccomp_unavailable` or `preflight_failed` (`fail`), when sandboxed bindings run nothing ([B09](../sandboxes/#doctor)). |
| `docker` | When a binding runs in a docker container, each as `fail`: `docker_unreachable`, `docker_too_old` (Engine 28 or later is needed), `shared_path_failed`, `gateway_unset`, `gateway_unpinned`, `gateway_missing`, `preflight_failed` and `ipv6_gateway`, when those bindings run nothing, and `probe_failed` when the executor's CLI doesn't run in the binding's image. `gateway_missing` is a `warn` instead when the daemon pulls the image itself before the next run ([containers](../sandboxes/#the-docker-provider)). |
| `ssh` | When a binding runs on a remote, each as `fail`: `remote_unreachable`, `remote_missing_tool` and `remote_unwritable` ([the SSH provider](../sandboxes/#the-ssh-provider)). |
| `claude-code` | The version of each claude-code binding's binary on the host (`installed`, or `claude_missing` as `fail`), and dry run. `in_container` (info) when every binding runs in a container, so the host needs no `claude`. A binding with `usage: true` also reads the subscription's 5-hour and 7-day usage and warns at 90%. That is opt-in because it reads the login token, and a failed read is "usage unknown", never a fault. |
| `codex` | The version of each codex binding's binary on the host (`installed`, or `codex_missing` as `fail`). `in_container` (info) when every binding runs in a container. |
| `antigravity` | The version of each antigravity binding's binary on the host (`installed`, or `agy_missing` as `fail`), and whether the CLI says it is signed in for a binding with no key: `signed_out` (`fail`), or `sign_in_not_seen` (`warn`) when it can't say, when a Linux keyring may hold the sign-in, and for a sandboxed binding, which can't reach the operator's. `in_container` (info) when every binding runs in a container. |

`git`, `github-access`, `github-capability`, `github-git-bot`, `grants`, `references`, `sandboxes`, `ngrok`, `cloudflared`, `srt`, `claude-code`, `codex`, `antigravity` and the `<extension>-config` checks also run with no daemon.

### `github-auth` codes

The check signs in with the client the running entry uses, and with each other `github` connection that a binding in the entry's scope names.
`verified` means it worked.
`installation_unreadable` means GitHub didn't answer for an App's installation.
Protections that GitHub won't let the check read raise no warning.

| Code | What it means |
| --- | --- |
| `credential_unavailable`, `credential_rejected`, `repo_unreachable`, `rate_limited` | `fail`: the credential doesn't resolve, or GitHub refused it or the repository. |
| `restart_required` | The current config changes who writes go out as, or whether git works as the bot, and the running entry doesn't have it yet. |
| `read_only` | The token's user can't push, and projections are live. |
| `hook_admin_missing` | `manage_webhook` is on and the credential can't administer hooks. |
| `permission_missing` | A GitHub App's installation lacks a permission that a configured feature, or an operation granted to a binding, needs on that repository. The permission is named. |
| `git_permission_missing` | The App that git's token is minted from lacks a permission that the binding's operations or the connection's `git_permissions` add. The token goes without it, so a pushed closing keyword, for example, doesn't close its issue. |
| `read_repo_unavailable` | `read_repos` lists a repository that the App runs read it as isn't installed on, or can't read. |
| `access_repo_unavailable` | A binding's `access.github` lists a repository that the App its runs sign in as isn't installed on, or can't read. |
| `no_connection`, `writer_unavailable` | A binding's `access.github` lists a repository that there is no one GitHub connection to reach on, or whose connection can't be used. |
| `read_repos_unused` | The entry has `read_repos`, and a connection its runs use doesn't have `git` `bot`. Git there signs in with a token or login of its own, whose access decides what it can read. The operations that read files, commits and branches still use the list if the entry's connection has an App. |
| `base_unprotected` | The base branch has neither branch protection nor a ruleset rule. `github.git.credential` gives write access to contents, so nothing on GitHub would stop a push to it. |
| `public_unconfined` | The repository is public, the entry sets no `labels.require`, and a binding a `github` route starts runs with no sandbox or container. |
| `workflows_unguarded` | A binding can push workflow changes, and the repository lacks a protection GitHub offers for them, each named: an owner for `.github/workflows` in CODEOWNERS, a code owner's review and approval of the most recent push on the base branch, and no Actions secrets open to every workflow. None is required to turn the setting on. |

A token connection's permissions aren't checked one by one, because GitHub doesn't report them.
The check shows `pull`, `push` and `admin` for it instead.

## Operator controls

Each control is a management call with an operator credential and an `Idempotency-Key`.
[B05](../config-management/#api-version-1) lists the requests.

- **It leaves a trail.**
  The control commits a `core.manual.*` Event in the same transaction as its state change, so history, `events chain` and telemetry explain it.
- **It never launches an executor or forces a wake.**
- **A key belongs to its first target.**
  The same key on the same target returns the first answer.
  The same control under that key on another Work, execution, Event or scope is refused as `409 state_conflict` and does nothing, so a script that reuses one key in a loop is told.
- **`expected_revision` is optional.**
  Given, the control acts only if the record is still at that revision (`409 revision_conflict`).
  Omitted, it acts on the current one.
  The Event records which it was.

| Control | What to rely on |
| --- | --- |
| `work cancel` | Ends the Work. |
| `POST /executions/{id}/cancel` | Ends one attempt and holds the Work for an explicit retry. |
| `work rebind` | Moves every queued input, and the retry state, to another enabled binding of the Work's scope. Only for ready Work with no live or parked attempt. It takes effect at the next scheduling decision and never moves scope. For Work held at a [usage limit](../execution-scheduling/#usage-limits) it also ends the hold. |
| `work hold`, `work release` | While held, no attempt starts or resumes, but input keeps queueing and Waits keep resolving. The next attempt after a release sees everything that arrived. A release also lets new Work start past [`finish_first`](../execution-scheduling/#finish-first). Only for nonterminal Work with no pending or running attempt. |
| `work interrupt` | Stops the running attempt and keeps the Work ready with its queued input, which the next attempt takes. With none queued, the Work waits for its next input. An attempt whose executor can't be interrupted is refused as `interrupt_unsupported` and nothing is stopped: it never turns into a cancel. The run records the Event that ended it as `interrupt_event_id`. |
| `work attach` | Holds the Work, runs the executor's own session command in your terminal, and releases the hold it placed (`--keep-held` keeps it). Your shell supplies the environment. Refused as `attach_unsupported` or `nothing_to_attach`, and as `attach_sandboxed` for Work that ran in a [process sandbox](../sandboxes/#attach), because the command would run outside it. Work that ran in a container is attached in [a new container](../sandboxes/#attach-in-a-container) under the binding's current policy (`not_contained`, `container_unavailable`). |
| `work attach --stream`, or the web view's **Attach to session** | The same from any machine; see [terminals](#terminals). |
| `work continuity`, with `--clear` | Shows what the executor keeps for the Work between attempts, or discards it so the next attempt starts as the first did (`continuity_unsupported`, `no_continuity`). Clearing is refused while an attempt is pending or running. |
| `work erase` | Removes what the daemon holds for ended Work and keeps its records ([erasing](../observability-history/#erasing-one-piece-of-work)). It needs `admin`, and commits an audit record in place of an Event. There is no undo. |
| `scopes reconcile` | Makes every source of the scope due now, except those that can't be read back (a schedule's, a generic webhook's). A scan already under way finishes, and a fresh one always starts after the request. |

The TUI and the web view offer the same controls, except `work erase`; the [operating guide](../../guides/operating/) lists the keys.

### Terminals

`GET /v1/work/{id}/terminal` streams a Work's session over a WebSocket.
It needs the `operate` role, although it is a GET.
Binary messages are the terminal's bytes, and text messages are control: `resize` from the client, and `exit` with the code from the host.

- **One writer at a time.**
  While a terminal is open, no attempt of the Work starts, whatever happens to its hold.
  A release, a local attach and a second terminal are refused (`terminal_open`).
- **It cleans up after itself.**
  The session ends when the process exits, the client closes or a ping goes unanswered.
  The host then ends the process, removes any attach container, and releases only a hold the terminal placed.
  After a daemon restart it does the same for every terminal on record.
- **A container it can't remove keeps the Work back.**
  The terminal is recorded as `core.manual.terminal_stranded`, and the host retries until the container is gone.
- **The daemon's credentials stay out.**
  The process gets a short allowlist of the daemon's environment.
- **The web view acts as you.**
  The daemon checks your role and records you.
  The view requires an `Origin` naming its own host and the session's form token, because a browser lets any page open a WebSocket with a site's cookies.

### Extension actions

An extension can offer actions on a scope or a Work, such as claiming an issue or answering a question.
`open-conduit actions list` and `actions run` use them from the command line.
`GET /v1/scopes/{id}/actions` and `GET /v1/work/{id}/actions` list them, and `POST …/actions/{provider}/{action}` invokes one.

- **The provider decides who may act.**
  It refuses with its own code and message and leaves no Event, or returns the one Event the host accepts.
- **An action's authority can't be forged.**
  Only this path gives an Event the source `core.action`, so posting one like it through `POST /v1/events` grants nothing.
- **A slow provider costs little.**
  One that fails or times out is left out of the list ([provider calls](../config-management/#provider-calls)).
- **Needs you means a person is needed.**
  Work appears there when it waits for an action its provider marks as awaited, or when its last turn asked something of a person and nothing has come in since.
  Work that offers only standing actions stays under Waiting.

**Acting for people on other surfaces.**
An extension whose surface has real identities, such as a GitHub repository or a Slack workspace, can invoke an action for a person it identified there.
A package needs the `action.submit` [permission](../extension-protocol/#permissions).

- **It vouches only for its own people.**
  The host always names the caller `<extension>:<id>`, such as `github:<login>`.
  Nothing can act as the local operator this way.
- **The provider authorises that caller** as it would any other.
- **A repeated key returns the first Event** without asking the provider again, so a retried answer is the same answer.
- **An action nobody offers is refused** (`no_action`), and so is one two providers offer when the request names neither (`ambiguous`).

An extension can also list the requests Work is waiting on, with who may answer each and how it ended, so a surface can show one it can't answer.
[Human decisions](../../workflows/human-decisions/) covers the questions and approvals the `human` extension asks this way.

**Claiming by hand.**
`open-conduit claim [SCOPE#]ITEM [--entry NAME]` starts Work for a GitHub issue (`12`) or a Linear or Jira one (`ENG-12`) whatever its labels.
SCOPE may be left out when only one enabled scope the caller may operate offers a claim that takes such an item; with several, the error names them and nothing is claimed.
In a scope with several `github` entries, a number goes to the only repository whose entry tracks what it names.
When it names something in two of them, the claim is refused, and `acme/tracker#12` says which you mean.
Only an operator may, and an issue is refused while Work on it is still alive.
Once that Work has ended, the issue can be claimed again.

**Panels.**
An action provider may also show a panel: a title and sections of text, fields, a table, links and buttons.
The host leaves out a panel that breaks the size and content limits, and drops a button whose action isn't offered now.
The web view and the TUI draw the same document, so no extension code runs in the browser.

## Webhooks, tunnels and reconcile-only operation

Webhooks only make things faster.
Reconcile always runs, so with no listener the daemon is **reconcile-only** and loses only latency.
It then reads GitHub every minute and any other source every 15 minutes, unless `settings.reconcile_seconds` or an entry's own interval says otherwise.
`serve --no-tunnel` forces this.

```json
"settings": {"webhooks": {"addr": "127.0.0.1:8787", "tunnel": {"provider": "ngrok", "config": {"domain": "hooks.example.ngrok.app"}}}}
```

- **`addr`** is required, and any free local port works.
  `serve` exits with the reason if it can't bind.
- **`tunnel`** names a type that a bundled (`ngrok`, `cloudflared`) or installed package provides.
  `config` is that package's own, and `open-conduit adapters <type>` lists its fields.
  `config check` and `config apply` refuse a type no package declares (`unknown_registration`) and a config the package refuses (`invalid_config`).
- **`public_url`**, in place of `tunnel`, is a URL you already route to the listener, such as a reverse proxy's.
  It is an http(s) URL with no credentials.
- **`probe: false`** turns off the host's probe of a `public_url`.
  It is refused with a `tunnel`, whose probe is how the host notices a dead URL.
- **`forwarder`** names a [forwarder](#behind-a-forwarder) in front of the listener.
- **For one run**, `serve --webhook-addr`, `--tunnel TYPE` with `--tunnel-config '<JSON object>'`, and `--public-url` override it.
  The address and the tunnel override separately, and a tunnel flag replaces the whole stored tunnel.
- **Changes take effect at the next restart.**
  Doctor reports `restart_required` until then.

Fields and flags from earlier releases are refused with their replacement (`moved_field`).

### The listener

The listener is a separate HTTP server that serves only the routes registered entries name.
Anything else is 404, including `/v1`.
It never sees management credentials.

| Path | For |
| --- | --- |
| `POST /github/<scope>/<entry>` | a GitHub entry with a `webhook_secret` |
| `POST /github/<connection>` | a GitHub connection with one: an App's or organisation's [single webhook](../github-extension/#one-webhook-for-a-connection) |
| `POST /slack/<scope>/<entry>` | a Slack entry with `receiver: http` and a `signing_secret`. The default receiver, Socket Mode, needs no listener. |
| `POST /slack/<connection>` | a Slack connection with one: an app's [single Request URL](../slack-extension/#one-request-url-for-a-connection) |
| `POST /linear/…`, `/jira/…`, `/bitbucket/<scope>/<entry>` | [tracker and code-host entries](../installed-integrations/) |
| `POST /schedule/<scope>/<entry>/<job>/<token>` | a [scheduled job's](../schedule-extension/) signed URL |
| paths a package registers | [installed extensions](../extension-packaging/) |

Each request is verified by its extension against the current secret before anything is accepted.
A GitHub or Slack delivery is answered like this:

| Answer | Meaning |
| --- | --- |
| 202 | every entry it is for durably accepted it |
| 401 | bad signature |
| 421 | no configured entry matches it. The sender's delivery log shows the misroute, and the extension's check counts it. |
| 422 | it can never be accepted |
| 503 | not accepted now. The sender may redeliver, and reconcile recovers the state either way. |

### Tunnels

- **The host keeps the listener** and decides what it serves.
  The tunnel package only forwards to it, and sees only a minimal environment.
  Grant it a variable such as `NGROK_AUTHTOKEN` with `settings.extensions.ngrok.pass_env` ([process environment](../extension-packaging/#process-environment)).
- **A stopped tunnel restarts** after a growing wait, from 5 seconds to 5 minutes.
  A config the provider refuses, or a type no package provides, isn't tried again.
- **The host checks the whole path.**
  A tunnel can keep running while its URL answers nothing, so once a minute the host requests a path only its own listener answers through the public URL.
  After three failures in a row the URL is unreachable (`tunnel_unreachable`, and the telemetry event `webhooks.public_url_unreachable`), unless a delivery arrived meanwhile, which proves the path works.
  The host restarts a provider's tunnel.
  A `public_url` is yours to fix, and `webhooks.public_url_answering` records its recovery.
- **The probe leaves from the daemon's machine**, so a `public_url` that resolves only from outside it shows as unreachable even while deliveries arrive.

### Managed hooks

With `"manage_webhook": true`, an entry's repository webhook is created, and re-pointed when the public URL changes.
The entry needs a `webhook_secret`, on a connection that names none of its own.
The extension also reads each hook's last delivery back from GitHub about every five minutes and reports one that didn't get through (`hook_delivery_failing`).
That catches what the probe can't, such as a secret that no longer matches.
Without `manage_webhook`, add the webhook by hand.

### Minimum GitHub permissions

The connection's identity needs these on each repository:

| Credential | Grants |
| --- | --- |
| Fine-grained token | Issues, Pull requests, Contents and Actions read/write; Commit statuses and Metadata read; Webhooks read/write for `manage_webhook`. It can't be granted Checks, so CI is read from Actions workflow runs and commit statuses, and doctor says so. |
| GitHub App | The same, plus Checks read. |
| Classic token | `repo`, plus `admin:repo_hook` for `manage_webhook`. |
| Bot App (`bot_app_id`) | Only the write permissions, because it performs the writes. |
| Reviewer App (a binding's own `github` connection) | Issues and Pull requests read/write on each repository it reviews, and Contents read/write to resolve review threads with `github.pr.resolve`. |

A review is submitted as the writer, which can't be the account that opened the PR if it is to approve it or request changes ([whose review it is](../engineering-tools/#whose-review-it-is)).

### Behind a forwarder

A forwarder is something you put in front of the listener, such as a queue or an API gateway, that stores deliveries and forwards them once the daemon is up.
It matters most for what reconcile can't recover: `github.delivery`, generic webhook and schedule POSTs, and Slack deletions and button presses.
The listener answers 2xx only once a delivery is durably accepted, so the forwarder retries anything else.

```json
"webhooks": {"addr": "127.0.0.1:8787", "public_url": "https://hooks.example.com", "probe": false,
             "forwarder": {"name": "edge", "secret": "keyring:webhook-forwarder", "max_age_seconds": 86400}}
```

With `forwarder` set, the listener serves only requests the forwarder signed, apart from the host's own probe.
`max_age_seconds` defaults to 86400 and takes 60 to 2592000.
Each request carries three headers:

| Header | Value |
| --- | --- |
| `X-Open-Conduit-Forwarded-At` | the RFC 3339 time the forwarder first received the delivery |
| `X-Open-Conduit-Forward-Id` | its own ID for the delivery, the same on every retry: letters, digits, `.`, `_`, `:` and `-`, at most 128 |
| `X-Open-Conduit-Forward-Signature` | `v1=` and the hex HMAC-SHA256, keyed with the secret, of `v1`, the method, the path and query as the listener receives them, the two header values and the body, each of the first five followed by a newline |

- **A refused request reaches no package.**
  The answer is 401 for a missing or bad signature, a malformed time or ID, or a time more than `max_age_seconds` ago or 5 minutes ahead.
  It is 503 when the secret doesn't resolve, so the forwarder keeps the delivery.
  Doctor counts refusals and names the last reason, and at most one a minute is logged and recorded (`webhooks.forward_refused`).
- **The sender's own signature is still checked.**
  The forwarder attests when it received the delivery and that it forwarded it, not what the sender said.
- **A held delivery stays fresh.**
  A sender's signed timestamp is judged against the time the forwarder received it.
- **A retry is one Event.**
  A generic hook or schedule job with no delivery key of its own takes the forwarder's ID as the delivery's identity.
- **Without a forwarder configured**, these headers are ignored and removed.

A forwarder that holds the sender's secret needs none of this.
It can verify the sender and re-sign the request in the sender's own scheme, at the time it forwards, with a secret it shares with the daemon.
That is then the entry's `webhook_secret` or `signing_secret`.

## Dry run

`serve --dry-run` lets you watch what would happen:

- GitHub gets no labels, comments, reactions, reviews, issues, PRs, merges, branch updates or workflow starts, which report `dry_run`, and managed hooks are only reported.
  A `git push` over `https` is refused, while clone and fetch still work.
  A push with your own SSH key [doesn't go through Open Conduit](../engineering-tools/#tool-operations), so it still reaches GitHub.
- Claude Code turns run as stubs on a cheap model, told to do nothing and call no tools.
- Shell executions still run, because they are your own commands.
  Jobs follow [their own rules](../schedule-extension/#dry-run).

Continuity, outcomes and history behave as usual.
Doctor reports dry run on `github` and `claude-code`.

## Extension-owned setup

Setup belongs to extensions, so an installed package can offer an `init <type>` the core knows nothing about.
GitHub, Slack, Linear, Jira and setup itself are bundled.
The contract is [`extension.Setup`](https://github.com/open-conduit/open-conduit/blob/main/extension/setup.go); a package declares `setup` in its manifest and serves [`setup.run`](../extension-protocol/).

- **The extension proposes** connections, one scope, summary lines and next steps.
- **The host owns the terminal, the secrets and the file.**
  It asks the questions, stores secrets as `secret set` does and gives the extension only the reference.
  It keeps an existing connection with the same ID, validates the result offline and saves it.
- **Its own flags** are `--config`, `--force`, `--dry-run` and `--with`.
  Every other argument goes to the extension.
- **A refusal reaches you** in the extension's words, and a usage error exits 2.
  Any other failure keeps its text in the package's log.

`init setup [--scope ID]` writes the scope a [setup session](../setup-sessions/) runs in.
With `--base-url URL --models M1,M2 [--api-key-secret NAME | --no-api-key]`, its agent runs on [`chat-completions`](../chat-completions-executor/) at that endpoint.
[Slack](../slack-extension/#setup-init-slack), [Linear and Jira](../installed-integrations/) describe their own setups.

Offline recovery (`backup`, `state check` and `auth recover`) is described in [recovery](../recovery/).

## Limitations

- **Root command.**
  A bare `open-conduit` prints help.
  It doesn't choose between the daemon and the TUI.
- **No admission cap by default.**
  `init` doesn't write `settings.admission_limit`, so a new config caps no scope's open Work ([admission](../execution-scheduling/#admission)).
