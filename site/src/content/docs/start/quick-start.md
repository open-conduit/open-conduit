---
title: Quick start
description: From nothing to a coding agent working one GitHub issue you chose, knowing beforehand what it can touch. Then the other ways to set Open Conduit up.
---

Follow these five steps and a coding agent works one issue you choose, in your own repository, and opens a pull request for it. No other issue is touched. It takes a few minutes, most of it the agent's own work.

## See it before you connect anything

To watch an agent do one real task first, you need only Open Conduit ([install it](/open-conduit/start/install/)) and Claude Code, the Codex CLI or the Antigravity CLI, signed in. There is no repository, token or config to give it:

```sh
open-conduit try
```

It says what the agent may do, and waits for you to press Enter. **The agent runs as you, with no sandbox, and doesn't ask before it runs a command**, in its folder or outside it. The run is a real one, on your own Claude or ChatGPT plan, and takes about a minute:

```text
Turn 1, started by the event core.work.created
  …
The agent's process has ended, and the Work waits until 12:50:56: an operator message, or 15 seconds to pass

Turn 2, started by the event core.wait.timeout
  …
Done after 47s. The wait timed out with no operator message; added a line to hello.md …
```

The task is **Work**, which Open Conduit keeps until it is done. The agent did a little, said what it was waiting for and stopped. Nothing ran while it waited, and when the time was up Open Conduit started it again where it had left off. An agent on a GitHub issue waits for checks and reviews in the same way. While `try` runs, it prints where to see the Work and its history, in a browser and in the terminal UI.

To have it do a task of yours, in a folder of yours:

```sh
open-conduit try "Say what this project is for, in three sentences" --dir ~/Code/web
```

`--with codex` or `--with agy` picks Codex or Antigravity when you have more than one. Nothing you have already set up is touched: the daemon, its config and its state are in a directory of their own, which `try` names and which Ctrl-C removes. A folder you name stays, with whatever the agent did in it.

## What you need

- macOS or Linux.
- [Claude Code](https://docs.anthropic.com/en/docs/claude-code), the [Codex CLI](https://developers.openai.com/codex/cli) or Google's [Antigravity CLI](https://antigravity.google/docs/cli/headless/), installed and signed in.
- The GitHub CLI, `gh`, signed in as someone who can push to the repository. (Another credential works too: give step 2 a `--token` [reference](/open-conduit/guides/configuration/).)
- A local clone of a GitHub repository, and an open issue in it that you'd like done. Pick a small one.

You don't need a GitHub App, a webhook, a tunnel, an API key or Docker. Open Conduit uses the `gh` and `claude` (or `codex`, or `agy`) logins you already have.

## 1. Install Open Conduit

```sh
brew install open-conduit/tap/open-conduit
```

Without Homebrew, use the [install script or a release archive](/open-conduit/start/install/). `open-conduit --version` then prints a version.

## 2. Add your repository

Give it your repository and where you cloned it:

```sh
open-conduit init github --repo acme/web --checkout ~/Code/web --require agent
```

`--require agent` means that only issues you label `agent` are picked up on their own. **Without it, the daemon starts an agent on every open issue that the repository's owner, members or collaborators opened, as soon as it runs.** The label doesn't have to exist yet. To run the agent on Codex, add `--executor codex`, and on Antigravity, `--executor antigravity`.

You should see what it saved:

```text
Saved /Users/you/.config/open-conduit/config.json

  scope      web
  repository acme/web
  credential github connection, token cmd:…
  workspace  /Users/you/Code/web (a worktree per issue)
  holds      false
  picks up   every open issue labelled agent opened by the repository's owner, members or collaborators
  agent      claude-code
```

A **scope** is one area of work in the config, here your repository. It is named after the repository, and some commands below take that name. Under it, `init` prints the same next steps as this page.

## 3. Start the daemon

The daemon is the background program that watches GitHub and starts agents. Before you start it, know what an agent can do. **It runs on your machine as you, with no sandbox, and doesn't ask before it runs a command** (Claude Code's `bypassPermissions` mode, Codex's `danger-full-access`, or Antigravity's `always-proceed`). It can read, change and run whatever you can, and its comments, labels, branches and pull requests go out under your GitHub name. It works on a branch in a copy of the repository (a Git worktree), not among the files in your clone. To limit what it can reach, see [Sandbox your agents](/open-conduit/guides/sandboxes/).

```sh
open-conduit service install
open-conduit doctor --check-secrets
```

`service install` returns once the daemon is running, and ends with a line that starts `started; follow it with tail -f`. The daemon starts again whenever you log in ([more about the service](/open-conduit/guides/background-service/)). **On Linux it stops when you log out**, so on a server you reach over SSH, run `sudo loginctl enable-linger "$USER"` once to keep it running.

The daemon sends anonymous usage reports by default; `service install` says what they hold and how to turn them off, and [Usage telemetry](/open-conduit/reference/telemetry/) has the full list.

`doctor` checks your GitHub login, the repository and the agent's CLI, and says how to fix what it finds. Its last line should be:

```text
overall: ok
```

No agent is running yet, unless an open issue already has the label `agent`.

## 4. Give it one issue

Use the number of the issue you picked:

```sh
open-conduit claim 12
```

It prints a record of the claim, which ends:

```text
  "message": "claimed acme/web#12"
```

The agent starts within seconds, and the issue gets the label `agent-in-progress`. A claim skips the checks on the issue's labels and on who opened it, so read an issue from outside the project before you claim it. Once you have added several repositories, say which one you mean: `open-conduit claim web#12`.

## 5. Watch it work

```sh
open-conduit tui
```

This opens a list with one row per issue. `enter` opens a row, `t` shows what the agent is saying and doing, and `q` leaves. `open-conduit web` shows the same in a browser, and `open-conduit runs list` prints it:

```text
STATE      ATT BINDING      EXECUTOR     WORK KIND            TRIGGER                STARTED        DURATION   OUTCOME
running    1   agent        claude-code  github.issue         github.claim.requested 12-25 09:42:39 8s…
```

The agent reads the issue, works on the branch `agent/issue-12`, opens a pull request and comments on the issue. Then its run ends, with the state `handoff`, and nothing runs while it waits for news. When the pull request's checks finish, or you comment on it or on the issue, Open Conduit starts the agent again to deal with that.

**News can take about a minute.** Without webhooks, Open Conduit reads GitHub every minute, which it calls a **reconcile**. To have it look now, give it the scope's name:

```sh
open-conduit scopes reconcile web
```

## Let it pick up more

Label an issue `agent` and it is picked up at the next reconcile, or at once after `scopes reconcile`. Create the label the first time:

```sh
gh label create agent --repo acme/web
gh issue edit 15 --repo acme/web --add-label agent
open-conduit scopes reconcile web
```

Two agents work at a time, and the other issues wait their turn (`settings.concurrency` changes that).

To have it take every open issue from the repository's owner, members and collaborators, remove the required label and apply the config:

```sh
open-conduit config unset /scopes/web/extensions/web/config/labels
open-conduit config apply "$(open-conduit config path)"
```

[What gets picked up](/open-conduit/workflows/github/#what-gets-picked-up) has the whole rule, including the labels that keep an issue back. To hear of news in seconds rather than minutes, [set up webhooks](/open-conduit/guides/configuration/#webhooks).

## If nothing happens

- **Check the setup.** `open-conduit doctor --check-secrets` looks at the daemon, your GitHub login, the repository and the agent's CLI, and says what to fix.
- **Ask why an issue wasn't picked up.** `open-conduit route '#12'` shows what was decided about issue 12 and why. For an issue without the label, the reason is `the issue carries none of agent`. If it says `no Work or Event carries that key`, the issue hasn't been read yet: run `open-conduit scopes reconcile web`, then ask again.
- **Read the log.** `open-conduit service status` prints where it is.

## Other ways to set it up

The rest of this page is for when the steps above don't suit you: an agent can write the config with you, in a terminal or in the browser.

### Set it up with Claude

To set up several repositories, Slack, Linear or Jira, or rules of your own, talk it through with Claude:

```sh
open-conduit init --with claude
```

It opens a Claude Code session with Open Conduit's setup guide, and the two of you set it up together:

- Claude looks around first: your checkouts and their GitHub remotes, the `claude` and `gh` CLIs, and any config or daemon you already have. An existing config is built on, never replaced.
- It asks a few concrete questions: which repositories to watch, how issues map to scopes, the model and permission mode for the agent, whether to hold scheduled issues, webhooks, and how many runs to allow at once.
- It writes the config with `open-conduit config`, validates every edit, and checks the result with `open-conduit doctor`.
- Secrets never pass through the chat. Credentials go in the config as references, such as `cmd:gh auth token` or a `stored:` reference to a value you store yourself on the Secrets page or with `open-conduit secret set`, which keep it wherever this installation stores secrets (`settings.secret_store`).
- It ends with the commands to start the daemon, which you run yourself: `serve --dry-run` to watch safely first, then `service install` to run it in the background.

Using another coding agent, or one you already have open? Give it [Point your agent here](/open-conduit/start/agents/), which installs Open Conduit and follows the same guide.

Claude Code must be installed and signed in. The session can run only `open-conduit config`, `doctor`, `health`, `secret path` and each setup's `init TYPE --dry-run` (such as `init github --dry-run`) without asking you. `--config PATH` sets up a config other than the default.

**On Codex.** `open-conduit init --with codex` opens a Codex session on the same guide instead. Codex has no list of commands to allow ahead of time, so it asks you before each command that changes anything outside the checkout, the config included. To have the agents themselves run on Codex, see [run agents on Codex](/open-conduit/guides/codex/).

**On Antigravity.** `open-conduit init --with agy` opens an Antigravity session on the same guide. It asks you before each command its own settings don't already allow. To have the agents themselves run on it, see [run agents on Antigravity](/open-conduit/guides/antigravity/).

### Set it up in the browser

The web view has a **Setup** page where you start a session with a setup assistant and talk to it in the browser. It needs a scope with a `setup` entry:

- **A fresh install has one already.** With no config file and nothing stored yet, the daemon (`open-conduit serve`, or the service) starts on a default `setup` scope. It doesn't write the file; the first `config apply` does.
- **With a config, add it** with `open-conduit init setup` (`--scope ID` names it, `setup` by default; `--dry-run` prints it instead). Before the daemon has ever run, that's all. Once it has, it keeps running the configuration it last applied, so have it take up the file with `open-conduit config apply FILE`. (Each version it takes up is a **generation**, numbered from 1.) `open-conduit config path` prints the file's path.

Then run `open-conduit web`, open the Setup page and start a session, choosing the model. You can also give that one session a shell, so it can look around your machine itself, or your own MCP servers and claude.ai connectors; both are off by default, and it still proposes config changes for you to apply. `open-conduit actions run setup start --scope setup --input "opus +shell"` starts one from a terminal.

**What a session can do.** The assistant has no shell and no file access. It looks around through named probes (whether Claude Code is signed in, your folders, your `gh` logins and repositories, what `init` would write) and never sees a secret. It never edits the config either: it proposes each change with its reason, and the page shows you each one's before and after. Approve or reject them one at a time, or approve all, validate, then apply. Apply is yours alone; the assistant hears when you have, and checks the result with you. When it needs a credential, the page asks you for it in a password field (or a file picker, for a key file) and the assistant proposes only the reference.

**The model it runs on.** A session needs a model credential before it can do anything. On a machine where Claude Code is signed in, it uses that login. Without one, store your Anthropic API key as `anthropic-api-key` on the Secrets page and turn on the `model` grant when you start the session. (A **grant** is something extra a session may use, off until you tick it.) You store it once: the assistant reuses it for the project it sets up rather than asking again.

**Which agents can run it.** The assistant must have no shell, so the setup scope's **binding**, which says what runs its agent and what that may do, names Claude Code with its built-in tools off (as `init setup` writes it) or an executor that runs no process, such as the [Chat Completions executor](/open-conduit/guides/chat-completions/) on an OpenAI-compatible endpoint. Any other binding, Codex's included, is refused when the config is validated. To run setup on an endpoint, write the scope with `open-conduit init setup --base-url URL --models M1,M2` (for example `--base-url https://openrouter.ai/api/v1 --models anthropic/claude-opus-5.5,anthropic/claude-sonnet-5.5`; the first model is the default, and you choose one per session). Store the endpoint's key as `model-api-key` on the Secrets page or with `open-conduit secret set` before the first session; `--api-key-secret NAME` names another secret, and `--no-api-key` is for an endpoint that takes none, such as a local LiteLLM.

**Try it straight away.** Once you've applied the changes, you don't have to wait for a real issue or message (a GitHub issue waits up to a minute for the next reconcile, unless webhooks are set up). Use **Start Work** on the Work page: pick the scope and binding setup made, give it a title and a task, and watch it run. On a daemon you share, you need the `operate` [role](/open-conduit/guides/team/) in that scope, which lets a person start and steer work.

### Add a Slack support channel

```sh
open-conduit init slack                                    # creates the Slack app, asks for its tokens, picks a channel
open-conduit config apply "$(open-conduit config path)"    # when the daemon is already running
```

See [Slack support](/open-conduit/workflows/slack/).

### Take work by email

```sh
open-conduit init email                                    # asks for an address, its app password and whose mail to act on
open-conduit config apply "$(open-conduit config path)"    # when the daemon is already running
```

See [Email](/open-conduit/workflows/email/), which says what your mail provider must allow.

## Useful to know

- `init TYPE` adds one scope to the config and never replaces an existing scope without `--force`. `--dry-run` prints the result instead of saving it, `open-conduit init` lists the setups, and `open-conduit init TYPE --help` explains a setup's flags.
- A running daemon keeps the config it last applied, so follow each change to the file with `open-conduit config apply`.
- `open-conduit serve` runs the same daemon in the foreground, which is handy for watching its output. `serve --dry-run` makes no external writes and runs agents as cheap stubs, a safe way to watch a new setup before it touches anything.
- The [glossary](/open-conduit/start/glossary/) has the terms the rest of the docs use.

## Next steps

- Pick a workflow: [GitHub engineering](/open-conduit/workflows/github/), [Linear and Jira](/open-conduit/workflows/linear-jira/), [pull request review](/open-conduit/workflows/review-bot/), [Slack support](/open-conduit/workflows/slack/), [email](/open-conduit/workflows/email/), [scheduled jobs](/open-conduit/workflows/scheduled-jobs/) or [introspection](/open-conduit/workflows/introspection/).
- Or combine them: [fix red CI on main](/open-conduit/workflows/red-ci/), [Slack to PR](/open-conduit/workflows/slack-to-pr/), [dependency upgrades](/open-conduit/workflows/dependency-upgrades/) and [multi-repo changes](/open-conduit/workflows/multi-repo/).
- Learn how [configuration and secrets](/open-conduit/guides/configuration/) work.
