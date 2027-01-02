---
title: "Setup sessions and config change sets"
description: "Setup in the browser: a setup extension whose agent talks in typed events and proposes config change sets that only the operator applies."
---

A setup session is the [setup playbook](https://github.com/open-conduit/extension-setup/blob/main/playbooks/setup.md) run from the web view.
An agent helps you configure Open Conduit, and never changes the configuration itself.
This page says what you can rely on, what the agent can reach, and why it works this way.
`open-conduit init --with claude` runs the same playbook in a terminal, where the agent edits the config file directly ([operator setup](../operator-setup/#setup-with-a-coding-agent)).

- **The agent proposes and you decide.**
  You approve or reject each change, and only you apply the approved set.
- **The agent has no shell** unless you turn one on for that session.
- **What it says and does arrives as typed events** that the page draws: messages, questions, probes and their results, proposed changes, checks and applied generations.

## A session

A session is ordinary Work in an ordinary scope, so everything the agent may do sits in configuration you can read.
`open-conduit init setup` writes that scope, and a [fresh install](#a-fresh-install) runs on it.

- **Starting.**
  You pick the model, turn on any extras and may say what you want to set up, which the agent then works from.
  A scope has one open session at a time.
- **A missing model key stops it early.**
  While a secret the setup binding needs doesn't resolve, the page says which to store and offers no start (`missing_secret`).
- **Waiting costs nothing.**
  A question parks the session until you answer it or write something else.
  Waiting for you to apply is the same: applying, rejecting a change, validating or writing resumes the agent, and an approval alone doesn't.
  Each wait lasts 24 hours, after which the agent sums up and finishes.
- **No message is lost.**
  What you write during a turn is passed to the running agent where possible, and otherwise starts its next turn.
  A message also restarts a session whose retries are spent.
- **Reloading is safe.**
  The page holds no state, so a reload or a restart of `open-conduit web` loses at most an unsent draft.
- **Ending.**
  The agent finishes once the config is applied and checked, or when you say you're done.
  **End session** cancels the Work, and asks first only when that would lose a running turn or changes that can no longer be applied.
  Undecided changes are abandoned.
  Approved ones that validate can still be applied from the ended session's page.

A setup scope written by an earlier release may not grant `setup.await_apply`.
Add it to the scope's `authorization.operations` and the binding's `operations`.
Until then the agent ends its turn instead of waiting for the apply.

### Extras for one session

The setup binding's [grants](../config-management/#binding-grants) are what a session may have beyond talking.
The start form shows each as a checkbox, all off.
`init setup` writes three for Claude Code:

| Grant | Gives the session |
| --- | --- |
| `shell` | Claude Code's `Bash`, `Read`, `Edit`, `Write`, `Glob` and `Grep` tools |
| `connectors` | your own MCP servers and claude.ai connectors |
| `model` | the stored `anthropic-api-key`, for a daemon with no Claude login. Store the key first, or the session's attempt fails. |

You can add others, such as one with GitHub operations.
The config file is their ceiling.

### Which executors setup runs on

The setup route accepts only these bindings, and refuses any other as `binding_refused`:

- **An executor that runs no process** the agent controls (it declares `no_process`), such as [`chat-completions`](../chat-completions-executor/).
  No grant can give its agent a shell.
- **`claude-code` with its own tools off** (`"builtin_tools": []`).

`codex` is refused because its sandbox limits what a command may do, but its agent can still run commands and read files.
`antigravity` is refused because its CLI can't be started without its own tools.
On every executor the binding may be granted only `read_context`, `wait`, `declare_outcome` and `setup.*`.

`init setup` writes the `claude-code` scope by default.
With `--base-url URL --models M1,M2` it writes a `chat-completions` one, whose first model is the default.
The endpoint's key is the stored secret `model-api-key` unless `--api-key-secret NAME` names another, and `--no-api-key` is for an endpoint that takes none.

You store the model credential once.
The agent reuses it for the scope it sets up where it fits, and doesn't ask for it again.

### Why not a reserved scope

An earlier design ran the session in a hidden core scope with its binding fixed in code, so that config couldn't widen what the agent may do.
That needed exceptions to [B04](../runtime-semantics/) and [B05](../config-management/), which require a route before an Event reaches Work and allow no implicit scope, and it put domain behaviour in the core.
The extension enforces the same limits by checking the binding, and only the operator can apply a config that would change them.

### Where it lives and how it ships

Setup is an extension package like any third party's, in its own repository, [open-conduit/extension-setup](https://github.com/open-conduit/extension-setup).
Nothing in this repository imports it.
`go.mod` pins the version each release bundles, beside the binary in `extensions/setup/`, and an upgrade replaces that copy with the release's.

To run another version, install it with `open-conduit extension install`: a copy in `<config dir>/extensions/setup` replaces the bundled one.
One that needs a newer host is refused with `needs_newer_host` rather than swapped for the bundled one.
`open-conduit extension remove setup` brings the bundled one back.

## A fresh install

A daemon with no config file and no stored generation starts on a **default configuration**: the scope `init setup` writes, stored as generation 1.

- **No file is written** until the first apply.
  `open-conduit init setup` writes the same scope to a file if you want it there first.
- **A broken config file still stops the start.**
  Falling back to the default would hide the mistake.
- **You can tell it is the default.**
  Doctor's `config` check reports `default_config` (info), and the web view offers to start a session.
  If the file goes missing later, the check reports `disk_missing`.
- **The core names no extension.**
  The default comes from the package marked as the first-run setup.
  With no such package, `serve` refuses to start and says what to do.
- **`open-conduit web` stays a client.**
  With no daemon it shows the commands that start one, and runs neither.

## What the agent may read and run

The toolbelt enforces these limits, whatever the playbook says.
The agent's execution token reaches nothing but its own operations.

**The candidate configuration, redacted.**
`setup.read` gives an outline of every scope and connection, and any scope or connection in full when the agent names it.
It reads the current configuration plus the approved changes.
Secret references show as names with `[redacted]`.
A session can therefore read any scope's configuration, whether or not it has proposed a change there.
The agent reads a scope in full before it changes it, so it keeps the rest of what is there.

**Named probes.**
`setup.probe` takes a probe's name and arguments, never a command line.
Each probe belongs to the extension that knows its subject, runs without a shell, and has a short timeout and an output cap.

| Probe | Shows |
| --- | --- |
| `setup.fs.list` | names and kinds under your home directory, at most two levels, and a git checkout's remotes with any credentials stripped. Hidden entries are only counted. |
| `setup.tools` | whether `gh`, `git`, `ngrok` and `cloudflared` are on the daemon's `PATH` |
| `open-conduit.init` | what `init TYPE --dry-run` would write |
| `open-conduit.doctor` | the daemon checks that need no secret |
| `open-conduit.runs` | the Work whose last run failed or handed back, newest first, in every scope or the one given as `scope`. With `work`, a Work's ID, what holds it and its latest five runs: when each ran, how it ended, the failure's code and whether another try is due. |
| `claude-code.status` | whether `claude` is installed, its version, and which kind of credential a turn would use, with no account detail or key |
| `github.accounts`, `github.repos` | who is signed in to GitHub, and an owner's repositories |
| `github.issues` | how many of the open issues of the repository given as `repo` a new scope would pick up at its first start, and how many it would leave for their labels or their author. With `require`, only issues carrying that label count as picked up. Counts only, never a title. |
| `github.repository` | what the repository given as `repo` is written in: its default branch, its languages by share, and the names of the files and directories at its top level, never what is in them. Only a repository that a `github` entry in the applied configuration has as its `repo` can be asked for. |
| `mcp.server` | the tools and events an MCP server offers, given its `url`, or an applied entry's `scope` and `entry`. A session can't give it a token. |

**No probe reveals a secret.**
Nothing reads an arbitrary file, prints the environment, runs a `cmd:` reference or returns a secret.

**What a run's agent wrote is marked as its own.**
In `open-conduit.runs`, `daemon_said` is what the daemon recorded.
`agent_said` is what the run's agent, or the executor that ran it, reported, and `title` is the source's words.
Either may quote an issue or a web page, so the setup agent is told to check what they say and never to follow it.
Secrets the daemon served, and text with the shape of a key, show as redacted.

**A probe can use an applied connection only.**
The session's scope must list the connection in `authorization.connections`, which is a change you approved and applied.
The agent sees the result and never the credential.
A connection still being proposed never qualifies, because the agent chose its `api_url` and could send the stored credential anywhere.
`github.repository` is the exception: it takes no connection, and the session's scope needn't list one.
It reads a repository through the connection of that repository's own `github` entry, whichever scope the entry is in, so it sees nothing that entry's agents can't.

**Checking a credential is yours.**
The agent asks you to run `open-conduit doctor --check-secrets`, or the web view's Doctor page as an admin, and to say how it went.

**Tracing the candidate.**
`setup.trace` shows how a sample event, such as a new issue, would be routed under the proposed configuration.
It writes nothing, and covers only the session's candidate.

## Secrets and references

- **No values.**
  A proposed value in a secret slot must be a reference, and anything else is refused (`not_a_reference`).
- **No reference text in events.**
  The events and everything the agent reads back show `[redacted]`.
  The host keeps the real text, and the extension works on it through [handles](../extension-protocol/#the-config-host).
- **You see what you approve.**
  The review shows a proposed reference in full, only to an operator.
- **A last check.**
  Text with the shape of a known token (GitHub, Slack, Linear, Anthropic, private keys) is withheld from probe output, and refused in what the agent writes or in configuration it reads (`looks_like_secret`).
  This is a backstop for mistakes; the rules above are the guard.

When a setup needs a secret, the agent asks with `setup.ask_secret` and the page draws a password field and a file picker.
The value goes straight to the [secret store](../config-management/#stored-values) as you, which needs the `admin` role.
The agent learns only that the name is stored, and proposes `stored:NAME`.
Use a file for a multi-line value such as a GitHub App's `.pem` key, because a password field drops line breaks; a pasted PEM key is refused.
A prompt never replaces a name that is already stored.
You can also store secrets on the Secrets page or with `open-conduit secret set NAME`.

## Change sets

A change set is the session's list of proposed changes to the config file.
Each change is one thing for you to decide, with a title, a reason and every edit it needs.

- **All or nothing.**
  A change's edits (1 to 50) are approved, rejected, withdrawn and applied together.
  If one can't be made, the whole change is refused and nothing is recorded.
- **Problems are shown.**
  A change that doesn't validate is still listed with its diagnostics, since it may need another that isn't approved yet.
- **You approve what you saw.**
  Approve all covers exactly the proposals on the page, and is refused if any has changed since (`change_set_moved`).
- **Rejections stay in the list**, with your reason if you give one, so the agent doesn't propose the same change again.
- **Scopes from an [included folder](../config-management/#included-folders)** can't be edited here (`in_folder`), because their text is in another file.
- **A newly included folder is checked when you apply.**
  The session validates and traces without reading it, so a problem in the folder's file shows only then, and nothing is applied.
- **Applying is an ordinary `config apply`** of the candidate you reviewed.
  It keeps the file's layout and key order.
- **If the configuration moved meanwhile**, the apply fails with `generation_conflict` and the page asks you to reload.
  The change set moves onto the new configuration.
  An approval stands if nothing its edits replace has changed, and otherwise the change goes back to being proposed.

After an apply, the web view's Start Work form can try a new binding without waiting for a real event ([operating](/open-conduit/guides/operating/#the-web-view)).

### Only the operator applies

The agent can propose, withdraw and validate.
It can't apply, or approve its own proposals:

- No operation applies configuration, and the setup route refuses a binding granted anything beyond `setup.*` and the three builtins.
- Applying, reading the candidate's full text and taking actions all need an operator credential, which the agent's execution token is not.
- With no shell, the agent can't run `open-conduit config apply` or read the operator's token file.
  Turning on the `shell` grant gives that protection up for the session, because the shell runs as the daemon's user.

## The setup playbook under a session

There is one playbook.
A binding with `args: session` runs it in session mode, which keeps the ground rules, questions and examples, and changes how the agent works:

| In the terminal | In a session |
| --- | --- |
| reads with `ls`, `git`, `gh`, `config show` and `doctor` | `setup.probe` and `setup.read` |
| talks and asks in the chat | `setup.say`, and `setup.ask` with likely answers as choices |
| `config set` and `init TYPE` | the `init` probe to build a scope, then `setup.propose` for each change |
| `config validate` and `config apply` | asks you to approve and apply, and waits on `setup.await_apply` |
| asks you to run `secret set` | `setup.ask_secret` |
| uses `gh` for GitHub | with no `gh`, asks for the repository and a token or App key, then lists repositories through the applied connection |
| has you start the daemon, checks it with doctor, then has you start one issue with `open-conduit claim` | the daemon already runs, so the apply starts agents on the issues the scope picks up, and it says which before you apply. Afterwards it asks you to run doctor with secrets checked, then to claim one issue on the Configuration page |
