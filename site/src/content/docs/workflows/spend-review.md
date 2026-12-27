---
title: Weekly cost review
description: Have an agent look at what cost the most each week, say why, and suggest what would cost less.
---

Once a week, an agent reads what your agents spent, opens the few pieces of Work that cost the most, and sends you one short report: what was dear, why, and what would cost less. It only reports. It files nothing and changes no setting, and it is off until you add the job below.

It reads figures, never transcripts: tokens, cost, model, what woke each turn and how each run ended. So it can see a long history sent again with every request, a failure paid for five times or an agent woken for news that needed nothing done. It can't see whether the work was any good, or whether a smaller model would have managed, and it says so.

To look for yourself, use [`open-conduit spend --top 10`](../../guides/budgets/#see-what-was-spent) or the web view's Spend page.

## Turn it on

Add a scope with a weekly [scheduled job](../scheduled-jobs/), a route and a binding whose playbook is `review-spend`. This one comments on a GitHub issue every Monday:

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
        "operations": ["@github.author", "usage.report", "usage.work"],
        "read_scopes": []
      },
      "extensions": [
        {"name": "web", "type": "github", "connection": "github", "secret_names": [],
         "config": {"namespace": "github/github.com/acme/web", "scope": "web", "repo": "acme/web"}},
        {"name": "jobs", "type": "schedule", "secret_names": [],
         "config": {"namespace": "schedule/web", "scope": "web", "jobs": [
           {"name": "review-spend", "cron": "0 8 * * 1", "time_zone": "Europe/London"}
         ]}}
      ],
      "routes": [
        {"name": "review-spend", "handler": "schedule", "binding": "review-spend", "active_policy": "queue", "config": {"jobs": ["review-spend"]}},
        {"name": "issues", "handler": "github", "binding": "agent", "active_policy": "inject", "config": {}}
      ],
      "bindings": [
        {
          "name": "review-spend",
          "executor": "claude-code",
          "connection": "github",
          "requires": {"toolbelt": "mcp", "workspace": false},
          "operations": ["read_context", "declare_outcome", "usage.report", "usage.work", "github.issue.comment"],
          "secret_names": [],
          "config": {"playbook": "review-spend", "args": "comment on issue 57", "model": "sonnet", "builtin_tools": [], "strict_mcp": true}
        },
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

To get a first report now, run the job by hand:

```sh
open-conduit events emit --scope web --type schedule.run --delivery-id review-1 --key-source schedule/web --key-external-id job/review-spend
```

To turn it off, take the job out again.

## Choose where the report goes

Say where in the binding's `args`, in your own words, and grant the binding the one operation that sends it there. Any other is refused.

| Where | `args` | Operation | Also needed |
| --- | --- | --- | --- |
| A GitHub issue | `comment on issue 57` | `github.issue.comment` | An issue your agents leave alone, such as one labelled `backlog`. A comment on an issue that has an agent wakes it |
| A Slack channel | `post in Slack channel C0123456789` | `slack.post` | A `post` grant for the binding in the [Slack entry](../slack/) |
| An email | `email ana@example.com` | `email.send` | A `send` grant for the binding in the [email entry](../email/#let-an-agent-write-first) |
| The run's own history | leave `args` out | none | Nothing: read it with the job's Work in the web view |

## Choose what it reads

It reads its own scope. To cover others, list them in the scope's `read_scopes`. A scope that isn't listed is refused, and the report never mentions it.

The report names Work by its title, so whoever can read the report sees titles from every scope it covers. Don't send one that covers a private project to a public issue.

## What it costs

About $0.25 a week on Claude Sonnet. We ran it three times over the week below, which had 317 pieces of Work and 1,445 runs, and it cost $0.23, $0.28 and $0.28 at API prices, in one turn of up to three minutes. More Work costs it little more, because it reads totals and opens at most five pieces of Work.

A review's own cost is recorded like any other turn's. It counts in the week it ran in, so the next report includes it and gives it on its last line.

## A real report

This is for the daemon that works Open Conduit's own issues, as the agent wrote it. We ran the playbook by hand over a copy of that daemon's records, before the release that has the job. The numbers in backticks are issues in [this repository](https://github.com/open-conduit/open-conduit/issues).

> **20–26 December cost $2,041.87 (1,488 turns), against $14.77 (4 turns) the week before.** It isn't known whether this was charged or on a plan.
>
> The money is spread out: 317 Works averaging $6.44, with the ten dearest only 16%. The `agent` binding, mostly on Opus 5.6, was 99%.
>
> **What was dear** (the top five, 11% of the week)
> - `#1298` Workspaces on demand: $81.14, 32 runs, 35 turns. Five long turns made up $48.
> - `#1252` Shrink architecture docs: $51.37, 17 runs, 17 turns. Two turns made up $42, one of them $28 after a merged pull request.
> - `#1771` Antigravity CLI: $34.00, 7 runs, 7 turns. The first turn was $23, probably just a lot of work.
> - `#1294` Container spike: $25.87, 10 runs, 11 turns. Spread out; the largest turn was $7.41.
> - `#1299` Reuse repository objects: $25.51, 11 runs, 11 turns. One turn after a time-out was $14.
>
> **What would cost less** (the figures give no saving for either)
> 1. Lower `auto_compact_tokens` on `agent`, to shorten history within very long turns (`#1252`, `#1298`).
> 2. Lower `handoff_tokens` on `agent`, so later turns start fresh. In `#1298`, even a turn with 1,600 tokens of output took 556,000 of input.
>
> **What you can't tell**
> - Whether Sonnet would manage this work. If you try it, start with a small share.
> - How large the history was on each request, so test either setting before relying on it.

No review had run in that week, so the report has no last line about its own cost.

## Limits

- **It needs figures to read.** An agent that reports no cost, such as Codex, is compared by its tokens. In a week with no use at all, the report is one line that says so.
- **A saving is an estimate at best.** The figures show what was spent, not what another model or setting would have spent. Try a suggestion on one binding, and compare the next report.
- **It opens at most five pieces of Work.** When cost is spread thinly over hundreds, as above, look at what those five have in common rather than at each.
