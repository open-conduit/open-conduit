---
title: Cap spend and attempts
description: Set budgets so unattended Work stops at a limit you choose, for each person if you like, warns you before it gets there, and waits for you to raise the limit or let it go on.
---

Open Conduit can cap what Work consumes: how many attempts or turns one Work gets, how much one Work, one scope, one person or everything together may spend in a day, a week or a month. The daemon checks the budgets before it starts each turn. When a budget is used up the Work is held with the reason instead of starting again, and it waits for you.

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
| `per` | `work` (each Work has its own count), `scope` (each scope has one count for all its Work), `person` (each person has one count for all the Work they ask for, see [below](#give-each-person-a-limit)) or `all` (one count across every scope) |
| `period` | `day`, `week` (from Monday) or `month` (from the 1st), in UTC. Without it, the count never resets |
| `max` | the limit. A turn doesn't start once the count has reached it |
| `warn_at` | the fraction of `max` at which a warning fires (default `0.8`) |
| `scope` | with `per: work`, `per: scope` or `per: person`, only Work in this scope counts towards this budget, and only that Work is held by it. Work in the scopes below it doesn't |
| `include_children` | with `scope`, `true` counts Work in every scope below it too. With `per: scope` that is one count for all of them together |
| `binding` | only turns this [binding](../configuration/) runs count towards this budget, and only they are held by it |
| `person` | with `per: person`, whose limit this is, in place of the one for each person |

Apply the change as usual with `open-conduit config apply FILE --generation N` ([configuration](../configuration/)). A count starts when its budget is first configured; usage from before then isn't counted.

## Limit one agent, or a whole part of the tree

To stop a reviewer without stopping the agent that writes the code, name its binding. To share one limit between a scope and everything below it, add `include_children`:

```json
{
  "settings": {
    "budgets": [
      { "unit": "usd", "per": "all", "period": "day", "max": 10, "binding": "reviewer" },
      { "unit": "usd", "per": "scope", "period": "month", "max": 500, "scope": "acme", "include_children": true }
    ]
  }
}
```

A binding is matched by its name, so a child scope's own `reviewer` counts too. Work that has used up a binding's budget is held when its next turn would run on that binding.

## Give each person a limit

A budget with `per: person` gives everyone who asks for Work the same limit, each with their own count. Add another that names a `person` to give them a different one:

```json
{
  "settings": {
    "budgets": [
      { "unit": "usd", "per": "person", "period": "month", "max": 50 },
      { "unit": "usd", "per": "person", "period": "month", "max": 200, "person": "github:octocat" }
    ]
  }
}
```

Here octocat has $200 a month and everyone else has $50. A budget that names a person replaces the one for each person with the same `unit`, `period`, `scope` and `binding`. On its own, it limits that person and nobody else. With `scope`, a person's use in that scope is a count of its own.

One person reaching their limit holds only the Work they asked for. With no `per: person` budget, nobody has a limit of their own.

### Who a person is

A person is whoever asked for the Work, named by where they asked:

| They asked in | `person` | Who that is |
| --- | --- | --- |
| Slack | `slack:U0123ABCD` | the member ID of whoever wrote the message that began the conversation |
| GitHub | `github:octocat` | the login of whoever opened the issue or the pull request |
| Email | `email:ana@example.com` | the address of whoever wrote the email that began the conversation |
| Linear, Jira | `linear:<ID>`, `jira:<ID>` | the user ID or account ID of whoever opened the issue |
| The command line, the TUI, the web view or the API | `operator:alice` | the operator who started the Work or claimed the issue. Without [credentials of their own](../team/#3-a-credential-and-a-role-for-each-person), everyone is `operator:local` |

`open-conduit spend --json` and the Spend page show the ones who have used something. Capitals make no difference.

- **Nothing links one person's names.** Someone who asks in Slack and on GitHub is two people here, each with a count and a limit. Give each name a budget if they need to come to less together. Someone who renames their GitHub account starts a new count, and the old one goes to whoever takes the old login.
- **Whoever asked first is who it counts against.** Somebody else's comment or reply on the same Work counts against the person who began it.
- **Work handed on is theirs too.** What an agent hands to another agent counts against the person who asked for the first Work.
- **Work nobody asked for has no person.** A schedule, an alert, a webhook, and an issue or pull request opened by a bot or by an agent count against no person's limit, and no person's limit holds them. The other budgets still count them. If a person [claims](../operating/) such an issue by hand, it is theirs.
- **Work from before you upgraded** to a version with `per: person` has no person either.

### When someone reaches their limit

Their Work is held as for [any budget](#when-a-budget-is-used-up), and the reason names them:

> Over budget: 50.4 usd used by github:octocat of 50 usd per person per month. Release the hold to let one more turn start, or raise the limit.

They are also told where they asked:

- **On a GitHub, Linear or Jira issue, or a pull request,** by a comment that says they have reached their limit. It leaves out how much that is, because others can read it, and it isn't repeated in the same period. The entry's `failure_comment` with `{"disabled": true}` turns it off.
- **In the Slack thread,** by a reply to them for each message that waits, which says what the limit is and when the count starts again.
- **By email,** in the thread, with the same. Somebody else whose message is waiting is told only that it is on hold.

Slack and email say so even without `failure_replies`. With it on, `person_budget` in its `reasons` replaces the words. When the Work was handed on by an agent, they are told on the issue or in the thread where they asked for the first.

### Who can change a limit

Only someone who can apply the config, because that is where every limit is. Open Conduit can't yet tell which operator a Slack, GitHub or email person is, so nobody can lower their own limit: ask an admin to add a budget with their `person`.

To set a ceiling that the config can't pass, put a `per: person` budget in the [daemon policy](../../architecture/config-management/#daemon-policy). It covers everyone, whoever the config names.

## Units

The daemon counts three units itself, whatever the executor is:

- `attempts`: each new attempt at a Work, a retry included.
- `turns`: each time an attempt starts or resumes. Work that waits on events between turns, such as an issue whose agent wakes on each check result and comment, has one turn per wake.
- `active_seconds`: the time each turn held its lease, including a turn that dies without a result. Time parked waiting for an event doesn't count, and time across a daemon restart that adopts the attempt counts once. For ten hours of runner a day, use `{ "unit": "active_seconds", "per": "scope", "period": "day", "max": 36000 }`.

An executor can't report these three units: a result that does is refused.

Any other unit is what the executor reports. What counts as a cost is up to each executor:

- Claude Code reports the input plus output `tokens`, and its cost in `usd` when the model has a price it can be worked out from ([other providers' models](../third-party-models/#what-a-turn-costs)).
- Codex and Antigravity report the input plus output `tokens`.
- Input `tokens` include those read from or written to a prompt cache, whichever executor reports them, so a long conversation uses many more than its new text.
- The shell executor reports the command's wall time in `minutes`.
- An installed executor can report any unit it likes, such as `usd`, `tokens`, `minutes` or `builds`, on its result's usage.

A budget on a unit no executor reports never fills. `open-conduit doctor` names one that no turn has reported in the last 30 days.

### Turns with no cost

Some turns give their tokens and no cost: every Codex and Antigravity turn, and a Claude Code turn on a model nobody lists a price for. A budget in `usd` adds nothing for them, so they never use it up. It doesn't hide them: `open-conduit spend` and the Spend page show how many **turns with no cost** each budget in dollars has had, beside what it has used.

To limit those turns, add a budget in `tokens` or `turns` for the same Work.

## See what was spent

`open-conduit spend` shows the tokens and cost of your agents' turns by model, then for each of the last 30 days. `--months 12` shows months instead, and `--json` gives a row for each day, scope, binding and model. The web view's **Spend** page shows the same. Days are in UTC.

Both also show each budget as it stands now: how much of it is used, what part of the limit that is and when it resets. A budget on each Work, scope or person shows the ones that have used the most. You see only the scopes you may read, and what a `per: all` budget, or a `per: person` one with no `scope`, has used only if you may read every scope. What one with `include_children` has used is shown if you may read every scope it counts.

To see what one person has used of each limit they have, run `open-conduit spend --person github:octocat`, or choose their name on the Spend page.

To see what was expensive, `open-conduit spend --top 10` lists the ten Work and the ten runs that cost the most in that time, with the ID of each. The Spend page lists them too, and each links to its transcript. To have an agent look into them each week and say what would cost less, set up the [weekly cost review](../../workflows/spend-review/).

A cost isn't your provider's bill. It is the agent's own figure or, for Claude Code on another provider's model, the turn's tokens at the prices that provider lists. **Pay as you go** is what turns on an API key cost. **Plan, at API prices** is what turns on a Claude or ChatGPT plan would have cost with a key. Nobody is charged that, so the two are never added together. Codex gives tokens and no cost. Turns that ran before you upgraded to a version with this command are under **Not known which**.

**Claude Code's guesses are left out.** Open Conduit used to take Claude Code's own figure for every turn, and for a model it didn't know, that was worked out at another model's prices, sometimes many times too high. `spend` leaves out the cost of any such turn it finds in your history and says which days are affected. Those turns can't be priced now, because nothing recorded which provider ran them or what it charged then. A budget in `usd` that counted one keeps it until it resets, so if it is holding Work, release the hold or raise the limit until then.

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

When a count crosses a budget's `warn_at`, the daemon accepts a `core.budget.warning` event in the Work's scope. When it reaches `max` it accepts a `core.budget.exceeded` event. Each fires once per budget, period and scope or person (a `per: all` or `per: person` budget notifies each scope whose Work crosses or meets it), and again if you change `max`. Their data (schema `core.budget.v1`) names the budget in words (`budget`), the `unit`, `max`, the amount `used`, the `window`, and the `work_id` and `scope_id` that crossed it. For a `per: person` budget they don't say who.

The events aren't addressed to the Work, so they never wake it. A route in the scope can act on them, for example to post a message in Slack. Without one, they are kept in the event history and telemetry.
