---
title: "Scheduled jobs: definitions, catch-up, the one-pending-run rule and job runs"
description: "What Open Conduit guarantees about scheduled jobs: when they run, what is caught up after downtime, how triggers join into one run, and what can be lost."
---

A scheduled job runs like any other Work.
Something triggers it, the trigger is an accepted Event, the `schedule` route gives it to the job's one standing Work, and the job's binding runs it.
There is no separate job scheduler or job history.
[Scheduled jobs](../../workflows/scheduled-jobs/) has a complete example.

## Configuration

A scope's `schedule` entry says when each job runs.
What a job runs is the binding of the `schedule` route that selects it.

```json
{"name": "jobs", "type": "schedule", "secret_names": ["hook"], "config": {
  "namespace": "schedule/eng", "scope": "eng", "webhook_secret": "hook",
  "jobs": [
    {"name": "report", "cron": "0 9,13,18 * * *", "time_zone": "Europe/London"},
    {"name": "refresh", "at": ["05:17"], "time_zone": "Europe/London"},
    {"name": "tick", "every_minutes": 60},
    {"name": "post", "on": {"events": ["push"], "branches": ["main"], "paths": ["data/reels/*.json", "!data/reels/posted.json"]}},
    {"name": "red-main", "on": {"events": ["check_suite.completed"], "branches": ["main"], "conclusions": ["failure", "timed_out"]}},
    {"name": "poke", "on": {"webhook": true}},
    {"name": "by-hand"}
  ]}}
```

- **`namespace`** identifies the jobs' history.
  Don't change it while they have any.
- **`cron`** is a standard five-field cron, read in `time_zone` (UTC by default).
  An interval goes in `every_minutes`, not `@every`.
- **`at`** lists times of day, read in `time_zone` (UTC by default).
- **`on.events`** names code-host events, optionally with an action, such as `release.published`.
- **`on.branches` and `on.paths`** follow GitHub Actions' pattern rules: `*` within a folder, `**` across folders, `!` to take a match back.
- **`on.conclusions`** limits finished check suites and runs to those ending one of these ways.
  Other events have no conclusion, so they never match a job that lists any.
- **`webhook_secret`** signs the job webhook URLs, and is required when a job takes webhooks.

A job with no timing and no `on` runs only by hand.
`open-conduit config check` reports each problem at its field and never shows the configured value.
Editing jobs takes effect on apply, without a restart.

A route's `jobs` and `triggers` (`timer`, `webhook`, `event`, `manual`) limit what it takes, and leaving either out takes all.
One route per binding gives each job its own command:

```json
{"name": "jobs-report", "handler": "schedule", "binding": "report-cmd", "active_policy": "queue", "config": {"jobs": ["report"]}}
```

Put a `schedule` route before a `manual` route in the same scope, or a run started by hand becomes ordinary manual Work.

## Triggers

- **On time.**
  `every_minutes`, `at` and `cron` use a durable timer.
- **By webhook.**
  `POST /schedule/<scope>/<entry>/<job>/<token>` answers 202 only once the trigger is stored.
  A wrong token, an unknown job and a job without webhooks all answer 404.
  The body can be up to 1 MiB.
  A sender's `Idempotency-Key` or `X-Request-Id` makes a retried POST one trigger.
- **On a code-host event.**
  The GitHub extension records each verified delivery, and each job whose `on` matches is triggered by it.
  A job starts from the deliveries that arrive after it was added, or put back, and never runs on earlier ones.
- **By hand.**

  ```sh
  open-conduit events emit --scope S --type schedule.run --delivery-id D --key-source <namespace> --key-external-id job/<name>
  ```

**A job's webhook token** stays the same across restarts, and rotating the entry's webhook secret revokes it.
`open-conduit doctor --check-secrets` prints the full URLs under `schedule-webhooks`.
POSTs join into one run, so when each should be a task of its own, use a [webhook entry](../webhook-extension/).

**Some events must be added to the repository's webhook.**
The webhook Open Conduit manages covers check suites and runs.
It doesn't cover pushes, releases or workflow runs, so add those yourself for a job that needs them.

**A branch filter can't be satisfied by a fork.**
GitHub names a check's branch as the head repository does, so a check on a fork's own `main` would read as `main`.
The branch counts only when the commit is in that branch's history in this repository.
If GitHub can't be asked, no branch-filtered job runs.

**A path filter runs the job when in doubt.**
If the list of changed files is missing or may be cut short, the job runs rather than being skipped.
Path filters apply to pushes, and a push that deletes a branch never matches one.

## Timers, catch-up and clock changes

- **A missed time is caught up within six hours.**
  For `at` and `cron`, the latest missed slot runs if it is less than six hours late.
  Earlier ones, and anything later than that, are skipped.
- **An interval job runs once after an outage**, then every N minutes from there.
  A restart alone doesn't run it.
- **Clock changes don't double a run.**
  A local time the clocks skip has no run, and one that is repeated runs once.
- **A firing isn't lost or repeated in a crash**, because the trigger and the next firing are stored together.

On an apply:

- A new timed job waits for its next slot, since someone may already have run this one.
  A new interval job runs at once.
- Changing a job's timing runs an interval job at once.
  A timed job runs its latest slot if that is less than six hours old and hasn't run, and otherwise waits.
  Changing its other triggers leaves the timer alone.
- Moving an entry to another scope under its `namespace` takes along the jobs that have never run, each with its next slot.
- Removing a job cancels its timer.
  A run already going carries on, and late triggers run nothing.
- A disabled scope's timers are kept, and what is due runs when it is enabled again.

## The one-pending-run rule (coalescing decision)

However many triggers arrive while a job runs, one more run follows.
That run receives all of them, so nothing disappears from history.

The run is for the newest webhook or code-host trigger.
Without one, it is for the earliest request, so a later timer slot never displaces one that is waiting.

**Decision: the core has no option to join or drop queued input.**
Its queue stays lossless and ordered.
The rule comes from giving each job one standing Work, which runs one attempt at a time and takes all its waiting input at once.

A job's Work never finishes by itself: only cancelling ends it, and its later triggers then run nothing.

## Recoverability of trigger families (X04)

| Trigger | What can be lost |
| --- | --- |
| Timed | Nothing within the six-hour catch-up. It needs no webhook. |
| By hand | Nothing once accepted. |
| Job webhook | A POST sent while the listener or tunnel is down. The sender sees the failure. |
| Code-host event | A delivery missed while the listener or tunnel is down. |

A missed code-host event isn't reconstructed.
Reading branch heads instead would run a job for a push nobody described, without its files or the commit before it.
For anything that mustn't be missed, give the job a time as well.

Running without webhooks (`--no-tunnel`, no listener) affects only the last two.

## Operation

Doctor's `schedule` check lists each job's next slot and its event and webhook triggers, and warns when a timer or trigger fails.
`job_work_in_other_scope` means the entry moved to another scope after the job had run.
The job's Work holds its history and stays in the old scope, so nothing runs the job in the new one.
Give the entry a new `namespace` there, and its jobs start afresh.
`causal_rejected` means the [causal limits](../runtime-semantics/#causal-bounds-and-rejection-evidence) refused a trigger.

## Job runs

### Bindings

| Job | Binding |
| --- | --- |
| A command in your own checkout | `shell` with `resource: {"provider": "git", "config": {"checkout": …, "mode": "shared"}}`. The checkout is brought up to date when nothing else is using it; otherwise the run is told how far behind it is. |
| A command in a fresh checkout | The same with `"mode": "fresh"`: a worktree at the remote head, removed after success and kept for `retain_failed_seconds` (one day by default) after a failure. |
| A command with no checkout | `shell` with no resource. |
| An agent turn | Any agent binding, such as `claude-code`. |

[Workspaces](../workspaces/) describes the modes, and the [shell executor](../shell-executor/) what a command receives.

### Timeouts: one deadline model

A run has the same deadline as any turn: `settings.timeout_seconds` (3600 by default), or the binding's own `timeout_seconds`.
Give a long job a binding deadline above its longest run.
A shell job can't be interrupted and resumed, so its deadline fails the run ([deadlines](../execution-scheduling/#deadlines)).
The shell's own `config.timeout_seconds` also limits the command.

### Kept runs: one retention policy

The log, outputs and payload of a job's newest runs are kept, as many as `settings.kept_executions` says (20 by default).
When each run happened, what triggered it and how it ended are never deleted.

### Retry

A failed job isn't retried automatically, because a job is often not safe to repeat (posting, deploying).
Its next trigger is its retry.
The exceptions are an executor that says when to try again, and a run stopped at its account's [usage limit](../execution-scheduling/#usage-limits) or by an [outage](../execution-scheduling/#outages), which carries on once that is over.
Triggers that arrive meanwhile join that run.

### Detached long-running jobs

A shell job survives a daemon restart and is picked up again without being relaunched.
To let a slot that falls due during a long run wait, but ignore deliveries and manual runs, use two `schedule` routes to the same binding.
The first selects `"triggers": ["timer"]` with `"active_policy": "queue"`, and the second takes the rest with `"active_policy": "drop"`.

### `job:` waits

An agent can wait on `job:<name>`, or `<project>/job:<name>` in another scope that its scope may read.
The job's next run wakes it however that run ends, and it is told how.
An earlier run never does.
A new job's first run can be announced up to a minute late.
An unknown job is refused `no_job`.

### Dry run

A dry run arms no job timers and starts no jobs.
Webhook, code-host and manual triggers are still accepted, and run as one run after a normal start.
