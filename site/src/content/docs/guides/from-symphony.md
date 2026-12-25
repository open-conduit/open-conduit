---
title: Coming from Symphony
description: Move a working Symphony setup to Open Conduit, with the commands to start with, where each part of your WORKFLOW.md goes and what doesn't carry over.
---

Open Conduit does the job you use [Symphony](https://github.com/openai/symphony) for: it takes issues from your tracker, gives each one its own workspace and runs Codex on it. This guide is for someone with a working `WORKFLOW.md`. What it says about Symphony comes from its [spec](https://github.com/openai/symphony/blob/main/SPEC.md), its [Elixir implementation](https://github.com/openai/symphony/blob/main/elixir/README.md) and its [sample workflow](https://github.com/openai/symphony/blob/main/elixir/WORKFLOW.md), as of 25 December 2026.

## Set it up

For GitHub issues, install Open Conduit and add your repository:

```sh
brew install open-conduit/tap/open-conduit
open-conduit init github --repo acme/web --checkout ~/Code/web --executor codex --require agent
open-conduit config check
```

It runs Codex under the `codex login` you already have, and uses your `gh` login for GitHub. `--require agent` takes only the issues you label `agent`.

Stop Symphony, or have it take a different label, so that both don't work the same issue. Then start the daemon:

```sh
open-conduit serve --dry-run     # a trial run: no GitHub writes
open-conduit service install     # runs it in the background
```

For Linear, `init` asks for your API key and sets the agent up on Claude Code, so change its executor to Codex:

```sh
open-conduit init linear --teams ENG --checkout ~/Code/web --states "Todo,In Progress"
open-conduit config set /scopes/eng/bindings/agent/executor '"codex"'
open-conduit config check
```

Jira works the same way with `init jira` ([Linear and Jira](/open-conduit/workflows/linear-jira/)). Read [what doesn't carry over](#what-doesnt-carry-over) first: neither sets up pull requests on GitHub yet.

## Where each setting goes

| In `WORKFLOW.md` | Here |
| --- | --- |
| `tracker.kind: github` | `init github` |
| `tracker.kind: linear` or `jira` | `init linear` or `init jira` |
| `tracker.provider.project_slug` (Linear) | `init linear --teams` takes whole teams. To take one project, give the scope's route a `match` on `project` with the project's name, not its slug |
| `tracker.required_labels` | the entry's `labels.require`, which `init github --require` sets. An issue needs one of the labels you list, where Symphony wants all of them |
| `tracker.active_states` | for Linear, `init linear --states`; for Jira, `init jira --jql`. A GitHub issue is open or closed |
| `polling.interval_ms` | nothing with [webhooks](/open-conduit/guides/configuration/#webhooks). Without them, GitHub is read every minute and Linear or Jira every 15 minutes. `settings.reconcile_seconds` sets one interval for all of them |
| `hooks.after_create` | the Git workspace's [`copy` and `setup`](/open-conduit/reference/config/#git-workspaces-git). You don't clone: each issue gets a worktree of your checkout |
| `agent.max_concurrent_agents` (10) | `settings.concurrency`. `init` writes 2 in a new config, and it is 4 if you leave it out |
| `agent.max_turns` | nothing. An agent that ends its turn isn't started again until there is news. To cap an issue, set a [budget](/open-conduit/guides/budgets/) |
| the model in `codex.command` | the Codex binding's `model`; other `codex exec` arguments go in `extra_args` ([settings](/open-conduit/guides/codex/#settings)) |
| `codex.thread_sandbox` | the Codex binding's `sandbox`. The default here is `danger-full-access`, where Symphony's Elixir implementation uses `workspace-write`. To fence the agent in, [sandbox it](/open-conduit/guides/sandboxes/) |
| `codex.approval_policy` | nothing. Codex never stops to ask for approval |
| the prompt under the front matter | your repository's `AGENTS.md`, and `.open-conduit/playbooks/work-issue.md` for how you want issues worked (`work-tracker-issue.md` for Linear and Jira) |
| Human Review, Rework and Merging | no status to move. A review or a comment wakes the agent, and so does the merge |

Most of a Symphony prompt describes the loop itself: which status to move to, when to look for review comments, how to hand over. Leave that behind. The [playbook](/open-conduit/start/glossary/) Open Conduit starts the agent on already covers it, so bring only what is particular to your project.

In Symphony's sample workflow, moving a ticket to Merging has the agent land the pull request. Here you merge it yourself, or let GitHub's auto-merge do it.

## What doesn't carry over

- **Linear or Jira tickets with pull requests on GitHub.** `init linear` and `init jira` set up pull requests on Bitbucket Cloud only. GitHub is a [planned addition](https://github.com/open-conduit/open-conduit/issues/1372). Until then, use GitHub issues for work that should end in a pull request there.
- **Asana and GitLab** as trackers.
- **Blocked tickets.** Symphony doesn't start a new Linear or Jira ticket while another one blocks it. Open Conduit doesn't read Linear's or Jira's blocking links, so keep a blocked ticket in a status it doesn't take, or give it the `backlog` label.
- **`before_run`, `after_run` and `before_remove`.** `setup` is the only command that runs around a workspace. It runs when the workspace is new, and again when the command or a file you name in `setup_when` changes.
- **A concurrency limit for each status** (`agent.max_concurrent_agents_by_state`). A scope can have its own `limits.concurrency`.
