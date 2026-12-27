---
title: Cap spend and attempts
description: Set budgets so unattended Work stops at a limit you choose, warns you before it gets there, and waits for you to raise the limit or let it go on.
---

Open Conduit can cap what Work consumes: how many attempts or turns one Work gets, how much one Work, one scope or everything together may spend in a day, a week or a month. The daemon checks the budgets before it starts each turn. When a budget is used up the Work is held with the reason instead of starting again, and it waits for you.

## Set budgets

Budgets go in `settings.budgets` in the config file:

```json
{
  "settings": {
    "budgets": [
      { "unit": "attempts", "per": "work", "max": 20 },
      { "unit": "usd", "per": "work", "max": 15 },
      { "unit": "usd", "per": "scope", "period": "day", "max": 40, "scope": "open-conduit" },
      { "unit": "usd", "per": "all", "period": "month", "max": 800, "warn_at": 0.9 }
    ]
  }
}
```

Each budget says:

| Field | Means |
| --- | --- |
| `unit` | what is counted (see below) |
| `per` | `work` (each Work has its own count), `scope` (each scope has one count for all its Work) or `all` (one count across every scope) |
| `period` | `day`, `week` (from Monday) or `month` (from the 1st), in UTC. Without it, the count never resets |
| `max` | the limit. A turn doesn't start once the count has reached it |
| `warn_at` | the fraction of `max` at which a warning fires (default `0.8`) |
| `scope` | with `per: work` or `per: scope`, only Work in this scope counts towards this budget, and only that Work is held by it |

Apply the change as usual with `open-conduit config apply FILE --generation N` ([configuration](../configuration/)). A count starts when its budget is first configured; usage from before then isn't counted.

## Units

The daemon counts three units itself, whatever the executor is:

- `attempts`: each new attempt at a Work, a retry included.
- `turns`: each time an attempt starts or resumes. Work that waits on events between turns, such as an issue whose agent wakes on each check result and comment, has one turn per wake.
- `active_seconds`: the time each turn held its lease, including a turn that dies without a result. Time parked waiting for an event doesn't count, and time across a daemon restart that adopts the attempt counts once. For ten hours of runner a day, use `{ "unit": "active_seconds", "per": "scope", "period": "day", "max": 36000 }`.

An executor can't report these three units: a result that does is refused.

Any other unit is what the executor reports. What counts as a cost is up to each executor:

- Claude Code reports its cost in `usd` and the input plus output `tokens`.
- Codex and Antigravity report the input plus output `tokens`.
- Input `tokens` include those read from or written to a prompt cache, whichever executor reports them, so a long conversation uses many more than its new text.
- The shell executor reports the command's wall time in `minutes`.
- An installed executor can report any unit it likes, such as `usd`, `tokens`, `minutes` or `builds`, on its result's usage.

A budget on a unit no executor reports never fills.

## See what was spent

`open-conduit spend` shows the tokens and cost of your agents' turns by model, then for each of the last 30 days. `--months 12` shows months instead, and `--json` gives a row for each day, scope, binding and model. The web view's **Spend** page shows the same. Days are in UTC.

Both also show each budget as it stands now: how much of it is used, what part of the limit that is and when it resets. A budget on each Work or each scope shows the ones that have used the most. You see only the scopes you may read, and what a `per: all` budget has used only if you may read every scope.

To see what was expensive, `open-conduit spend --top 10` lists the ten Work and the ten runs that cost the most in that time, with the ID of each. The Spend page lists them too, and each links to its transcript. To have an agent look into them each week and say what would cost less, set up the [weekly cost review](../../workflows/spend-review/).

A cost is the agent's own figure, not your provider's bill. **Pay as you go** is what turns on an API key cost. **Plan, at API prices** is what turns on a Claude or ChatGPT plan would have cost with a key. Nobody is charged that, so the two are never added together. Codex gives tokens and no cost. Turns that ran before you upgraded to a version with this command are under **Not known which**.

## On a Claude or ChatGPT plan

When your agents sign in with a plan rather than an API key, watch how much of the plan is used, not dollars. Nobody charges you the `usd` a turn reports: it is what the same turn would have cost at API prices, and a `usd` budget counts it all the same. What stops your agents is the plan's own limit, which you share with them if you use the plan too. `open-conduit plan-usage` shows the percentage used of each limit and when it resets. The figures come from the last turn that ended on the account, so check how long ago that was. An account whose provider gives no figures, such as an API key, isn't listed. Nothing is held as a limit gets near; at the limit, Work [waits until it lifts](../../architecture/execution-scheduling/#usage-limits).

## When a budget is used up

The next turn of each Work that the budget covers doesn't start. The Work is held with a reason such as:

> Over budget: 15.2 usd used of 15 usd per Work. Release the hold to let one more turn start, or raise the limit.

Held Work shows under **Held** in the web view's Needs you list and in the TUI, and `open-conduit doctor` lists it in its `budgets` check. Input keeps arriving while it is held, so the next turn sees everything that came in. The Work's history records the hold as a `core.budget.held` event.

You then have two choices:

- **Raise the limit** in the config and apply it, then release the hold. The Work and everything else the budget covers can run until the new limit.
- **Release the hold** without changing the config (`H` in the TUI, Release in the web view, or `open-conduit work release ID --revision N`). This lets the next turn start, whatever the budgets say then. If the budget is still used up, the turn after that is held again.

A budget hold doesn't lift when a new day, week or month begins. Release it when you're ready for the Work to go on.

A budget never ends a turn that is already running, so usage can pass `max`. `active_seconds` is charged when a turn ends or parks, so one long turn can run well past the limit before it counts. To limit how long one turn runs, set the binding's `timeout_seconds`.

## Time and machine size

Open Conduit records how long a run took and what size of container it ran in, and doesn't know what a machine costs. Each segment of a run in `GET /v1/runs` has its start and end, and a containerised segment's `container` shows the `cpus` and `memory` its binding planned (`limits` in the [container config](../../architecture/sandboxes/)). They are absent when the binding set no limit. To work out a cost, multiply them by your own price.

## Warnings

When a count crosses a budget's `warn_at`, the daemon accepts a `core.budget.warning` event in the Work's scope. When it reaches `max` it accepts a `core.budget.exceeded` event. Each fires once per budget, period and scope (a `per: all` budget notifies each scope whose Work crosses or meets it), and again if you change `max`. Their data (schema `core.budget.v1`) names the budget in words (`budget`), the `unit`, `max`, the amount `used`, the `window`, and the `work_id` and `scope_id` that crossed it.

The events aren't addressed to the Work, so they never wake it. A route in the scope can act on them, for example to post a message in Slack. Without one, they are kept in the event history and telemetry.
