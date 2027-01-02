---
title: Linear and Jira
description: Claim Linear or Jira issues, work each with Claude Code, and open pull requests on GitHub or Bitbucket Cloud.
---

Open Conduit works Linear and Jira issues the way it works GitHub ones: it claims each open issue, starts an agent on it, follows the issue's comments and status, and resumes the agent when there is news. With GitHub or Bitbucket Cloud as the code host, the agent works on its own branch, opens a pull request and hears its checks, comments and merge.

:::caution
Linear issues with pull requests on GitHub have been worked on real accounts, but without Linear's webhooks. Those, and everything with Jira or Bitbucket, are tested against fakes of each service, not real accounts. Expect rough edges, and [tell us](../../reference/help/) what you hit.
:::

## Set it up

Linear needs a personal API key (Settings → Security & access → Personal API keys); Jira needs an API token. `init` asks for the key on a terminal and stores it in the keyring, or takes a reference with `--token`.

With your code on GitHub, name the repository with `--github`:

```sh
open-conduit init linear --teams ENG --checkout ~/Code/web --github acme/web
open-conduit config check
```

```sh
open-conduit init jira --site https://acme.atlassian.net --projects WEB --email me@acme.com --checkout ~/Code/web --github acme/web
open-conduit config check
```

With your code on Bitbucket Cloud, name it with `--bitbucket` instead, and say where its token is:

```sh
open-conduit init linear --teams ENG --checkout ~/Code/web \
  --bitbucket acme/web --bitbucket-username me@acme.com --bitbucket-token env:BITBUCKET_TOKEN
```

- `--teams` (Linear) and `--projects` (Jira) take a comma-separated list. Jira's `--jql` narrows the issues further, and `--auth bearer` uses a Data Center personal access token instead of an email and API token.
- The Bitbucket token needs to read and write pull requests, and to read repositories, your account and the workspace's members. Members are how Open Conduit tells your team from everyone else, so without them it hears nobody's comments there. For an API token those last two scopes are `read:user:bitbucket` and `read:workspace:bitbucket`. A workspace access token works without `--bitbucket-username` if it can read the account. A repository or project access token can't read members.
- `--github` uses your `gh` login, or the token `--github-token` names. If your config already has a GitHub connection, it is used as it is; `--github-connection` picks one that isn't called `github`. The repository's own issues are left alone.
- Without `--github` or `--bitbucket` the agent can comment on the issue and change its checkout, but has no pull request tools and hears nothing from a code host.
- `--checkout DIR` gives each issue its own worktree of that checkout, on a branch named after the issue (`agent/issue/ENG-12`). `--no-workspace` writes a scope whose turns need no checkout.
- `--executor codex` runs the agent on the Codex CLI instead of Claude Code ([run agents on Codex](/open-conduit/guides/codex/)), and `--executor antigravity` runs it on Google's Antigravity CLI ([run agents on Antigravity](/open-conduit/guides/antigravity/)).
- `open-conduit init linear --help` and `open-conduit init jira --help` explain every flag.

The scope's agent runs the `work-tracker-issue` playbook. It refers to the tracker's and the code host's operations by whatever the toolbelt lists, and leaves your house rules (how to report, what must pass before a PR) to the repository's `CLAUDE.md` or `AGENTS.md`.

## What gets picked up

An issue is claimed when all of these hold:

- **It is open and ready.** For Linear, its status is one of the claim states, `unstarted` or `started` by default (`init linear --states` changes them). For Jira, it is in one of the projects and matches the `jql` if you set one, whether a scan or a webhook brings it.
- **Its author is one of your team, as far as the service says.** In Jira, an issue reported by a service desk customer or an app isn't picked up. In Linear, one by a guest, an external requester or an integration isn't. An issue your agent files is.
- **It has no skip label.** `backlog`, `human` and `milestone` keep an issue back. The entry's `labels.skip` changes the list.
- **It has a required label, if you set one.** With `labels.require`, only issues carrying one of those labels are picked up.
- **No one else has claimed it.** An issue already labelled `agent-in-progress` belongs to another owner.

A Jira entry's `jql` only chooses what is picked up. An issue already picked up is followed until its work finishes, so its agent still gets comments and the close after the issue stops matching, for example because `transitions` moved it to In Progress.

To work other people's issues too, name their kinds in the entry's `admit`, for example `"admit": {"authors": ["atlassian", "customer"]}` for a Jira service desk:

| Service | Your own team | Others you can add |
| --- | --- | --- |
| Jira | `atlassian` | `customer`, `app` |
| Linear | `member` | `guest`, `external`, `app` |

`["*"]` admits everyone. Adding a kind also picks up the issues those people already have open, if they meet the rest of the conditions above. What outsiders write is untrusted text, so run the binding in a [sandbox or container](../../guides/sandboxes/); `open-conduit doctor --check-secrets` warns when it has neither. The route trace says why an issue wasn't picked up.

To start one that wasn't, or start one again after its work ended, claim it by hand: `open-conduit claim ENG-12`. That skips the checks on its labels, its status and who wrote it, so read an outsider's issue before you claim it.

To split a team's or project's issues between scopes, give each scope's route a `match`, for example `{"match": {"team": ["ENG"], "priority": ["High", "Urgent"]}}`. Every attribute it names must have one of its values. Keep the matches from overlapping. Besides `labels`, `status` and `title`, a match takes:

| Service | Attributes |
| --- | --- |
| Linear | `team`, `project`, `priority`, `assignee`, `creator`, `statetype`, `cycle`, `estimate`, `parent` |
| Jira | `project`, `issuetype`, `priority`, `assignee`, `components`, `fixversions`, `parent`, and any field the entry's `fields` lists by its ID, such as `customfield_10010` |

Any other name is refused. `config check` warns when a match needs a field, a team or a project that no entry of the scope reads.

### Whose pull requests and review comments count

The code host's entry has an `admit` of its own, because it is a different service with different accounts. By default a Bitbucket entry hears only members of the repository's workspace, and a pull request joins an issue only when one of them or your agent opened it from a branch of the repository itself. Naming the issue in its branch, title or description isn't enough.

To let others in, set `admit` on the `bitbucket` entry:

```json
"admit": { "authors": ["member", "external"], "forks": true }
```

- **`authors`** takes `member`, `external` (people outside the workspace) and `app` (apps and other access tokens), or `["*"]` for everyone. `member` is required.
- **`forks`** lets pull requests from forks join too, if `authors` admits whoever opened them. A member's own fork needs it as well.

On GitHub, the `github` entry's [`admit`](../github/#whose-comments-the-agent-hears) does this.

## How a turn goes

1. The agent starts on a newly claimed issue, does the work, pushes and opens a pull request when there is a code host, and ends its turn. The pull request names the issue in the form its tracker links by (`Closes ENG-12` for Linear, `WEB-12` for Jira), unless the agent already named it in its own words.
2. A comment on the issue, the pull request's checks finishing, a review comment or the merge resumes it. A comment that arrives while it works is injected into the running session. Only your own people are heard, and anyone else the entry's `admit` lets in: the tracker's for comments on the issue, and the [code host's](#whose-pull-requests-and-review-comments-count) for those on the pull request. Anyone else's comment stays in the Work's history, and the agent sees it, marked as not admitted, the next time it reads the issue or pull request.
3. The issue's labels follow the state the agent reports at the end of each turn: `ready-for-review`, `agent-needs-help` or `might-be-done`. An issue also gets `agent-needs-help` when its agent's run failed and nothing will try it again.
4. To move the issue through your workflow as well, set the entry's `transitions`, mapping each state (`claimed`, `building`, `review`, `help`, `done`, `finished`) to the status to move it to, for example `{"claimed": "In Progress", "review": "In Review"}`. A state you leave out leaves the status alone. So does an issue someone has closed: it stays as they left it unless it is reopened. If you map `review` to a status that closes the issue, the agent stays on the closed issue and still answers comments there.
5. When the pull request merges and the issue is still open, the agent stays on it and hears its comments until someone closes it. If `transitions` maps `finished`, the agent finishes at the merge instead, which moves the issue to that status. An issue still open after that gets one comment saying that no agent is listening any more.

When a run fails and nothing is due to try it again, the issue moves to the status `transitions` gives for `help`, if any, and gets one comment: "I stopped before I finished this, and I won't try again by myself. Someone who runs me can see why. To have me try again, comment here." It never says what failed. Fix the cause and comment on the issue: a comment from anyone whose issues would be picked up starts it again, and one from an agent or an app doesn't. You can also [retry the Work](../../guides/operating/). To use words of your own, set the entry's `failure_comment`, for example `{"text": "I'm stuck. Ask in #web."}`, which replaces the whole comment. `reasons` gives other words by the failure's [reason code](../../architecture/execution-scheduling/#outcomes-handoff-and-retry), for example `{"text": "I'm stuck. Ask in #web.", "reasons": {"auth": "The model key was refused. Ask in #platform."}}`. `{"disabled": true}` leaves no comment. An agent whose key isn't stored yet hasn't stopped: one comment names the missing secret as your config does, or says what `reasons` has for `secret_unavailable`, and it starts by itself once the key is there.

An agent can park its issue until a time comes with the toolbelt's `wait`. Waiting on another issue or pull request, and holding a new issue until something happens, are GitHub-only for now.

## Issues from other work

Work that no Linear or Jira issue started, such as a Slack thread, a scheduled job or a GitHub issue, can use the tracker too. Grant its binding the operations it needs: `linear.issue.list`, `linear.issue.view`, `linear.issue.comment` and `linear.issue.create`, or the same with `jira`. It names the issue it means with `key`, and uses the tracker of its own scope.

To use another scope's tracker, the agent names that scope with `project`. The scope the agent runs in must allow it, in its `authorization`: `file_scopes` to open issues there, comment on them and read them, or `read_scopes` only to read them. It needs no Linear or Jira entry or connection of its own, because the call uses the other scope's:

```json
"authorization": {"connections": [], "operations": ["linear.issue.list", "linear.issue.create"], "read_scopes": [], "file_scopes": ["web"]}
```

An issue an agent opens is picked up like one of your team's, by the [rules above](#what-gets-picked-up) in the scope it was opened in. A comment an agent leaves on an issue another agent is working on reaches that agent.

In a scope with several entries of one tracker, listing and opening issues use the first by name, or the issue's own entry for work that has an issue.

## Webhooks

Without webhooks the daemon reconciles with Linear, Jira and the code host on an interval, so nothing is lost. For news within seconds, set up a [webhook listener and tunnel](../../guides/configuration/#webhooks), give the entry a `webhook_secret` and set `manage_webhook` so Open Conduit creates the hook. That needs admin rights in Linear or Jira; `open-conduit doctor` says when they are missing.

For the details of each integration, see [installed integrations](../../architecture/installed-integrations/).
