---
title: "Introspection: reporting, sweep, triage and fixes"
description: "What Open Conduit guarantees when agents report defects and corrections: who processes them, how a fix is traced to its cause, what stops a loop and what removal does."
---

Introspection lets agents report what breaks in daily use, and turns those reports into fixes.
It is a bundled package built only on public contracts, so self-improvement needs nothing in the core.
It has four parts:

- **Reports.**
  An agent reports a defect, and an agent you choose processes it.
- **Notes.**
  Agents log the corrections they are given and the problems they work around.
- **The daily sweep and triage.**
  The sweep folds corrections into the project's rule files.
  The triage groups reports and problems by cause and requests fixes.
- **Fix Work.**
  Each requested fix is Work of its own.

## Configuration

A scope's `introspection` entry turns it on for that scope and the scopes that inherit it.
An empty config enables reporting and notes.
Several entries in one scope, such as an inherited one and the scope's own, count as one.
Their `notes` add up, and `telemetry` is on if any of them turns it on.
Where more than one has a `sweep`, `triage` or `host_watch`, the last one's applies, so a scope's own wins over an inherited one.
Each block adds one feature:

```json
{"extensions": [{"name": "introspection", "type": "introspection", "secret_names": [], "config": {
   "sweep":  {"cron": "41 8 * * *", "time_zone": "UTC", "rules": ["CLAUDE.md"], "guide": "docs/rules.md", "land": "pr", "remote": "origin"},
   "triage": {"cron": "51 8 * * *", "land": "pr", "file_issues": true},
   "host_watch": {"interval_seconds": 60, "load": 1.5, "memory": 90, "disk": 90, "disks": ["~/work"]},
   "telemetry": true}}],
 "routes": [
   {"name": "reports", "handler": "introspection", "binding": "report-agent", "active_policy": "queue", "config": {}},
   {"name": "sweep",   "handler": "introspection", "binding": "sweep",  "active_policy": "queue", "config": {"work": "sweep"}},
   {"name": "triage",  "handler": "introspection", "binding": "triage", "active_policy": "queue", "config": {"work": "triage"}},
   {"name": "fixes",   "handler": "introspection", "binding": "fix",    "active_policy": "queue", "config": {"work": "fix"}}]}
```

- **You choose who does each kind of work.**
  A route's `work` is `report` (the default), `sweep`, `triage` or `fix`.
  Without a route, that kind is recorded and not processed.
- **`land`** is `pr` by default.
  `push` puts the agents' corrections on the main branch with nobody reviewing them, so it is an explicit choice.
- **`file_issues`** lets the triage file an issue for a cause it can't fix.
  Otherwise it writes the cause up.
- **`notes`** names further storage namespaces whose notes the sweep and triage also read.

[The introspection workflow](../../workflows/introspection/) has complete bindings.
To run a triage by hand:

```sh
open-conduit work create --scope eng --kind manual.triage --binding triage
```

## Operations

| Binding | Operations |
| --- | --- |
| Any agent | `introspection.report-issue`, `introspection.correction`, `introspection.problem` |
| Sweep | `introspection.evidence`, `introspection.notes.resolve` |
| Triage | `introspection.evidence`, `introspection.reports`, `introspection.fix`, `introspection.report.resolve`, `introspection.notes.resolve` |
| Fix | `introspection.reports`, `introspection.report.resolve` |

An entry grants nothing by itself.
The scope's `authorization.operations` must allow each operation, and each binding must name the ones it uses.
Agents are told how to use the first three by the toolbelt, only when they are granted.

- **Each binding does only its part.**
  A sweep that isn't granted `introspection.fix` can't request one.
- **Reports and notes stay in their scope.**
  No operation reaches another scope's.
  A scope without an entry is refused `not_enabled`.

## The sweep and triage schedules

The sweep and triage follow the calendar rules of [scheduled jobs](../schedule-extension/#timers-catch-up-and-clock-changes): a new schedule waits for its next slot, and a missed one is caught up within six hours.
A slot that falls due during a run waits as one more run.
A failed run isn't retried, because the next slot is its next attempt.
A dry run arms neither.

## What a sweep or triage reads

A run reads only what no earlier run has handled.
Reports and notes are grouped by kind and first line, with counts and samples, as a starting point for grouping by cause.
A handled note is marked as handled and never deleted.

**Every correction carries where it came from**: the Work that logged it, who asked for that Work, and the Event that triggered the turn.
A correction becomes a standing instruction for every later session, and text in a stranger's comment can talk an agent into logging one.
So the sweep lands through a pull request by default, and its playbook lists each correction with its origin for the reviewer.

**The origin can't vouch for a correction.**
It names who opened the Work, not who wrote the text, so a stranger's comment on the owner's issue still shows the owner.
Whoever is named, the sweep's playbook therefore drops any correction that asks agents to fetch or install something from outside the project, run a downloaded script, send data out or loosen a check.

## Fix Work and cited causation

A fix cites the earliest report it addresses as its cause, so `open-conduit events chain <fix event>` leads from the fix, through the report, to the Work that hit the defect.
The fix's own record names the triage run that asked for it.
The fix run resolves its reports with a link to the commit or PR.

Citing a cause can't be used to escape the causal limits ([cited causation](../runtime-semantics/#cited-causation)).
Only introspection's own Events in the same scope can be cited, and both chains pay for the fix.

## Reports

- **A report is stored with its Event or not at all**, and a retried call doesn't report twice.
- **Reporting never holds up the agent.**
  The report is processed as Work of its own.
- **Reports about reports stop.**
  Each report made while processing another is one step deeper, and the core refuses the one past `causal_max_depth`.
  A burst stops at `causal_per_minute`.
  A refused report leaves nothing behind, and the caller gets `causal_limit`.

## The host watch

`host_watch` reads the machine's load per CPU, memory and disks.
A reading that goes over its threshold becomes a report in every enabled scope that watches the host, and is processed, triaged and fixed as any other.
It counts as recovered once it falls below 95% of the threshold.

- When several scopes watch, the thresholds are those of the first by scope ID, because the machine has one set of readings.
  The shortest interval and every scope's disks apply.
- After a restart, a reading that is still over is reported again.
- Doctor's `introspection` check lists readings over their threshold as `host_over_threshold`.

## Telemetry

With `telemetry` on, a scope's reports, fixes and sweep and triage slots are written to `logs/introspection-telemetry.jsonl`.
Host readings belong to no scope, and are written when any scope has it on.
PostHog entries that set `telemetry_events` receive them too ([PostHog](../installed-integrations/#posthog)).

## Removal policy

Removing the entry, or one of its schedules, takes effect on the next apply:

- **Nothing new starts.**
  Its operations are gone, its routes match nothing and its timers are cancelled.
  Bindings that still list the operations keep working.
- **A run already going finishes**, without the operations.
- **Idle Work is cancelled** with the reason `introspection removed from configuration`.
- **Records stay.**
  Reports, fixes, notes and run history are never deleted by a removal.

Disabling the scope isn't removal: its schedules and Work wait until it is enabled again.
A schedule that is removed and added back starts with new Work.
