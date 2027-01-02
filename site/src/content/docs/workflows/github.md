---
title: GitHub engineering
description: Claim GitHub issues, work each on its own branch with Claude Code, open a pull request and answer checks and review comments.
---

Open Conduit claims open issues, works each one on its own branch and checkout with Claude Code, opens a pull request and waits on checks and review comments. A comment that arrives while the agent is working is injected into the running session.

## Set it up

The [quick start](/open-conduit/start/quick-start/) goes from nothing to an agent working one issue you chose. To have Claude Code find your checkouts, ask which repositories to watch and write the scopes for you, run `open-conduit init --with claude` ([more](/open-conduit/start/quick-start/#set-it-up-with-claude)).

To write a scope yourself:

```sh
open-conduit init github --repo acme/web --checkout ~/Code/web
open-conduit config check
```

- `init github --require agent` picks up only the issues you label `agent` (see below).
- `init github --holds` adds a hold route that parks issues until you claim them by hand.
- `init github --no-workspace` writes a scope whose turns need no checkout.
- `init github --executor codex` runs the agent on the Codex CLI instead of Claude Code ([run agents on Codex](/open-conduit/guides/codex/)), and `--executor antigravity` runs it on Google's Antigravity CLI ([run agents on Antigravity](/open-conduit/guides/antigravity/)).
- `open-conduit init github --help` explains every flag.

## What gets picked up

Once the daemon runs, it starts an agent on each open issue that passes all of these:

- **Its author is trusted.** By default that is the repository's owner, its organisation's members and its collaborators (GitHub's `OWNER`, `MEMBER` and `COLLABORATOR`). Anyone who can push to the repository counts as a collaborator, so a member who keeps their org membership private is trusted too. An issue anyone else opens is left alone, so a stranger on a public repository can't put instructions in front of an agent that runs with your access. Issues your own agents file for follow-up work are picked up too.
- **It has no skip label.** `backlog`, `human` and `milestone` keep an issue back, and so does `scheduled` while it waits for its hold. The entry's `labels.skip` changes the list. An agent that orchestrates the work takes an issue off the backlog with `github.issue.release`, which removes the `backlog` label and leaves the others to you.
- **It has a required label, if you set one.** With `labels.require` (for example `["agent"]`), only issues carrying one of those labels are picked up. On a repository with a backlog, set it before the first run, or the daemon picks up every open issue at once.
- **No one else has claimed it.** An issue already labelled `agent-in-progress` with no Work here belongs to another owner.

A route that claims pull requests applies the same author rule, and never picks up a PR from a fork.

To trust more people, widen the entry's `admit`, for example `"admit": {"authors": ["OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR"]}` (`["*"]` for anyone), and `"admit": {"forks": true}` for PRs from forks. To trust one bot, such as an error tracker, without trusting strangers, add a `github` route whose config names it: `{"authors": ["some-tracker[bot]"]}`. Claiming an issue by hand starts it whatever its author or labels, on the route without `authors`.

## Whose comments the agent hears

A comment or review starts a turn, or wakes an agent that is waiting, only when its author is someone whose issues would be picked up, or another agent of yours. Anyone else's stays in the Work's history. The agent sees it the next time it reads the issue or PR, marked as from someone who isn't admitted, and weighs it as information rather than as an instruction.

To hear more people, name them in the entry's `admit.commenters`, for example `"admit": {"commenters": ["octocat", "coverage[bot]"]}`. That is also how you hear an agent that another Open Conduit runs. `"admit": {"commenters": ["*"]}` hears every person who comments. It doesn't let them start Work with an issue of their own.

A login you name here, or in a route's `authors`, means the account that has it when you apply the config. If that account is renamed and someone else takes the login, they aren't admitted, and `open-conduit doctor` names the login (`login_moved`). To accept the login's new account, take it out of the config, apply, and put it back.

A pull request from a fork that names an issue belongs to that issue's agent only when its author is one of the people it hears, or `admit.forks` is on.

To see what would be picked up before anything happens, run `open-conduit serve --dry-run`: it makes no GitHub writes and runs agents as stubs. Each event's route trace says why an issue was or wasn't picked up, such as "the issue's author mallory is NONE on the repository".

`open-conduit doctor --check-secrets` warns when the repository is public, sets no `labels.require` and runs its agent without a sandbox, and when the branch PRs target has no branch protection or ruleset, since nothing on GitHub would then stop a push straight to it.

## How a turn goes

1. A new issue is claimed and the agent starts in its own Git worktree on a branch such as `agent/issue-12`.
2. It reads the issue, does the work, pushes and opens a pull request, then ends its turn.
3. When the checks finish, a comment or review arrives, or the PR merges, Open Conduit resumes the agent with what happened. It never polls.
4. An agent can park an issue until another PR merges, another issue closes or a time comes, and Open Conduit wakes it when that happens.

If the agent keeps failing until its retries run out (a refused model key, say), fix the cause and comment on the issue or its PR: a comment from someone whose issues would be picked up starts it again. A comment from anyone you added with `admit.commenters` waits until you retry the Work.

With holds on, an issue carrying the `scheduled` label waits for whatever its marker names (a time, a PR merging) before its agent starts. To start a held issue early, take the `scheduled` label off it: the agent starts at once, and Open Conduit doesn't put the label back.

The issue's status labels follow the state the agent reports at the end of each turn. `agent-needs-help` is there when the agent asked for help, and also when its run failed and nothing will try it again.

### How people know an agent wrote it

What an agent posts, and the description of a pull request it opens, ends with a line that says so, even when it goes out under your own login:

> <sub>Written by an agent running on [Open Conduit](https://openconduit.net/written-by-an-agent/)</sub>

To leave the line out, set `"attribution": false` in the `github` connection's `config`.

### When the agent stops for good

When a run fails and nothing is due to try it again, the issue gets `agent-needs-help` beside `agent-in-progress`, and one comment:

> I stopped before I finished this, and I won't try again by myself. Someone who runs me can see why. To have me try again, comment here.

It never says what failed, since the repository may be public; the Work's page in the web view does. The last sentence is left out where a comment wouldn't start the agent again. A pull request with an agent of its own gets the comment, and no label.

To use words of your own, set the entry's `failure_comment`, for example `{"text": "I'm stuck. Ask in #web."}`, which replaces the whole comment. `reasons` gives other words by the failure's [reason code](../../architecture/execution-scheduling/#outcomes-handoff-and-retry), for example `{"text": "I'm stuck. Ask in #web.", "reasons": {"auth": "The model key was refused. Ask in #platform."}}`. `{"disabled": true}` leaves the label and no comment.

An agent whose key isn't stored yet hasn't stopped: it starts by itself once the key is there. Until then the issue or pull request has one comment that names the missing secret as your config does, which `{"disabled": true}` also turns off. So does the comment that tells someone they have reached [their own limit](/open-conduit/guides/budgets/#give-each-person-a-limit).

## Example config

Each workflow is a scope in the config. The example below is a complete, minimal config that passes `open-conduit config check`; see [configuration and secrets](/open-conduit/guides/configuration/) for what each part means.

```json
{
  "version": 1,
  "settings": {},
  "connections": [
    {"id": "github", "type": "github", "config": {}, "secret_refs": {"token": "cmd:gh auth token"}}
  ],
  "scopes": [
    {
      "id": "web",
      "name": "acme/web",
      "secret_refs": {},
      "authorization": {
        "connections": ["github"],
        "operations": ["@github.author"],
        "read_scopes": []
      },
      "extensions": [
        {"name": "web", "type": "github", "connection": "github", "secret_names": [],
         "config": {"namespace": "github/github.com/acme/web", "scope": "web", "repo": "acme/web"}}
      ],
      "routes": [
        {"name": "issues", "handler": "github", "binding": "agent", "active_policy": "inject", "config": {}}
      ],
      "bindings": [
        {
          "name": "agent",
          "executor": "claude-code",
          "connection": "github",
          "requires": {"toolbelt": "mcp", "inject": true, "resume": true, "workspace": true},
          "operations": ["@github.author"],
          "secret_names": [],
          "config": {"playbook": "work-issue", "branch": "agent/issue-{number}"},
          "resource": {"provider": "git", "config": {"checkout": "/path/to/web", "mode": "work"}}
        }
      ]
    }
  ]
}
```

Leave out `resource` (and set `workspace` to `false`) for a scope whose turns need no checkout.

The operations appear twice on purpose. The scope's `authorization.operations` is the most any binding in the scope, or in a scope beneath it, may ever be given; it grants nothing by itself. Each binding's `operations` is exactly what its runs get, and must sit within that ceiling. With one binding the two lists match, but a scope with a second binding, such as a reviewer that may review and never open PRs, gives each binding only what it needs.

`@github.author` is a toolset: every operation an agent working an issue needs, as the running release defines it. Granting the toolset rather than listing its operations means an upgrade that gives that role a new operation gives it to your scope too, with no config change. To keep one back, add it with a `!`: `["@github.author", "!github.pr.edit"]`. `open-conduit doctor` warns when a binding isn't granted an operation its playbook uses, and when a list names an older version of a toolset's operations one by one. The [toolbelt operations reference](../../reference/operations/#toolsets) lists the toolsets.

## Pull request review

To have an agent review every pull request as well, see [pull request review](../review-bot/).

## Linear, Jira and Bitbucket

Linear and Jira issues, with GitHub or Bitbucket Cloud as the code host, have their own setups (`init linear`, `init jira`). See [Linear and Jira](../linear-jira/).
