---
title: "Execution scheduling, recovery and control"
description: "What Open Conduit guarantees when it starts, recovers, retries, limits and controls execution attempts, and what an operator sees when Work can't start."
---

The scheduler starts attempts for ready Work, recovers them after a crash, retries failures and delivers controls to running ones.
It implements the execution rules of [B04](../runtime-semantics/).
The [daemon](../daemon-core-gate/) drives it.

## Starting attempts

- **Work never runs twice at once.**
  A start is claimed in one transaction that checks the Work, its input, its Scope and the capacity again, so competing starts can't create two attempts or exceed a limit.
  The one exception is a takeover from [a holder that is cut off but still alive](../recovery/#an-old-holder-that-is-still-alive), whose local run carries on until that holder learns of it.
- **An attempt keeps what it started with.**
  Its config generation, binding, executor, capabilities and retry policy are pinned.
  After a config change, later attempts use the new config and a running one keeps its own.
  If the exact executor it was pinned to is gone, recovery and control are refused and no other executor stands in.
- **A slow launch loses nothing.**
  The attempt's lease is renewed from the claim until the attempt ends, so a long clone or image pull keeps it.
  If the lease is lost, the launch stops at once.
- **An executor can't block the scheduler.**
  Executor calls run outside storage transactions.
- **Secrets aren't stored with the attempt.**
  Neither are the environment values extensions contribute.
  If either can't be had, the attempt fails before its executor is called.

An extension can declare that its kind of Work is standing, or does everything in one attempt ([standing Work](../runtime-semantics/#pending-job-coalescing-and-standing-work)).

## Attempt segments

Run history divides an attempt into segments, the stretches in which it held a lease.
A segment begins with the first start, with each resume after a wake, and with each recovery.
It ends when the attempt parks, finishes or is recovered.

- **Active time includes a gap left by a crash.**
  Recovery continues the segment's deadline and leaves no gap, while parked time is in no segment.
  Segments show how long a lease was held, and don't prove that a process ran throughout.
- **A slow launch shows while it runs.**
  Each segment records the phases of its launch (toolbelt, secrets, environment, workspace, sandbox or container, executor) with how each went.
- **Long attempts are shortened, not lost.**
  Only the last 50 segments are listed.
  The count and active time of the older ones are kept.

## Recovery and relaunch

After a crash or a lost lease, the same attempt is recovered under a new lease epoch.
The old holder's results, renewals and tool calls are refused from then on.

- **A running process is adopted, never started again.**
  The executor must prove it has found the right process.
  If it can't, the attempt fails and the retry policy applies.
- **A lookup that fails doesn't end a run.**
  Adopting a process takes its toolbelt, secrets, resources and sandbox or container.
  If one can't be looked up, or a container's provider doesn't answer when the executor asks whether the container is still the run's, the process is left running and recovery tries again, after five seconds at first and then up to a lease apart, until the turn's [deadline](#deadlines).
  The same goes for an executor that can't read the host's processes just then, and for one whose extension crashes before it answers or restarts under the run.
  Doctor's `lease_recovery` names what is missing.
- **A launch that had started nothing is launched again.**
  This needs proof: its executor was never called, or a sandbox or container was bound first and held every process.
  It uses no retry.
  Any other launch may have started a process, so it is adopted or fails.
- **A declared wait or outcome survives.**
  What the turn declared before the crash still applies.
- **A slow store doesn't cost an attempt its lease.**
  A renewal is judged by when it was asked for, not by when it was written.
  A clock that steps back never shortens a lease.
- **Losing a lease doesn't kill a healthy process.**
  The daemon stops a process only once its attempt is no longer running.

**A replacement waits for proof that the old process stopped.**
Ending an attempt and stopping its process are separate.
Until the executor proves the stop, the attempt keeps its slot, new attempts of the Work are refused as `resource_held`, and the daemon goes on asking.
A timeout, a transport error or an accepted interrupt is no proof.

**Required isolation fails closed.**
If the Scope requires a sandbox or container and none was bound, or the host can't tell, the attempt fails before its executor is called.
An unconfined process from before a crash isn't adopted and is stopped ([requiring isolation](../sandboxes/#requiring-isolation)).

## Deadlines

A turn may run for its binding's `timeout_seconds`, or `settings.timeout_seconds` when the binding sets none (an hour by default).
The limit applies to each turn: a resume after a wait gets all of it.
[Budgets](#budgets) and `causal_max_depth` bound how many turns there are.

What happens at the deadline depends on the capabilities pinned for the attempt, whatever kind of executor it is:

- **It can be interrupted and resumed.**
  The turn is interrupted, and once its process has stopped the Work carries on in its next attempt.
  No retry is used.
  The next attempt starts with the deadline Event, so the agent can be told its last turn was cut off.
- **Anything else** fails as `execution timed out` under the retry policy.

The Event is `core.execution.timeout`, with payload `core.execution.timeout.v1`: the execution, the deadline and the limit in seconds.
Each deadline that ends a turn deepens the causal chain, so Work that always runs out its limit is stopped in the end.
If the causal limits refuse the Event, the attempt fails and automatic retry is held until an operator retries it.

## Outcomes, handoff and retry

**A result is never lost to late input.**
An attempt's result is recorded at once.
If input for the Work is still unrouted or unread, the Work stays ready.
Input that queues starts the next attempt, and if none of it was for the Work, the Work completes.

**A handoff leaves Work ready** for its next input, and nothing continues it before then.
Work of a kind that does everything in one attempt completes instead.

**A turn the host cut off is tried again.**
If the toolbelt stopped answering a run and its turn then ended as an undeclared handoff, the attempt fails as `toolbelt_unavailable` and is retried half a minute later.
A completed turn is taken at its word.
With no retry left, the handoff stands.

### Turn status

An outcome can declare how its turn ended with data of schema `core.turn.v1`:

| Field | Meaning |
| --- | --- |
| `status` | A word: a lower-case letter, then up to 63 lower-case letters, digits, `-` or `_`. The core gives no status a meaning. |
| `comment` | One comment to publish. |
| `asks` | What the turn needs from a person, in a few words that follow "needs", such as `an answer`. The Work is listed under Needs you until something new comes in for it. |
| `result` | What the turn hands back to whoever asked for the Work, as any JSON value. |

A declared status publishes a `core.execution.turn` Event (payload `core.execution.turn.v1`: `status`, `work`, `execution`) on each of the Work's keys, so other Work can wait for it.
It is never input, and never wakes the Work that published it.
If the causal limits refuse it, the outcome still stands.

### Retry

- **Default policy.**
  Work gets three tries in all, with waits of five and then ten minutes.
  `settings.retry_delays_seconds` changes the delays, up to 100 of them, and allows one more attempt than it has delays.
- **Rate limits set their own delay.**
  When the executor names a reset time, the retry comes a quarter of the wait after it, at least two seconds and at most two minutes.
  If the previous attempt failed too, that margin is always two minutes, so a provider that keeps naming a time too soon can't use up the retries in seconds.
  An unknown reset waits thirty minutes.
  An unusable hint falls back to the ordinary delays.
- **A permanent failure isn't retried.**
  An executor can say that trying again won't help, as for a misconfigured binding.
  The retries are then spent at once, with the reason `permanent_failure`.
  After fixing the cause, retry it by hand.
- **A retry has the input the failed attempt never took in**, in its order and before anything newer.
  That covers a launch that failed, on a refused secret or a workspace say, and a turn whose executor can't tell what it read.
  A [shell command](../shell-executor/#retries) always has it again.
  An agent that had read it carries on in its session, or is shown it again in a new one.
  Until the retry, `work get` and the Work's page count it as waiting.
- **Standing Work isn't retried**, because its next input is its next attempt.
  It still waits out a rate limit.
  A retry an operator asks for has the failed attempt's input; an attempt that new input starts doesn't.
- **A retry after an operator cancels a run** has that run's input, all of it again.
- **Ordinary input doesn't cut a delay short.**
- **A manual retry gives a fresh set of retries.**
  Attempt numbers carry on.

**Some input restarts Work whose retries are spent.**
The route decides which.
An operator's Event does, as do a message from a person the [Slack route](../slack-extension/#thread-execution-and-conversation-lifecycle) allows and a comment from a person the [`github` route](../github-extension/#route-policy) or the [`linear` or `jira` route](../installed-integrations/) admits.
Checks, merges, timers, webhooks and what agents and apps write don't, so they can't keep restarting Work that fails every time.
Nor does a comment on a Bitbucket pull request.
Only input accepted after the failure counts.
Held or cancelled Work stays as it is.

### Failure reasons

A failed outcome gives a stable code as `reason` in its data.
An executor uses codes of its own, such as `auth`, `no_credit` or `rate_limit`.
A failure the host records has schema `core.failure.v1` and one of these:

`secret_unavailable`, `toolbelt_unavailable`, `environment_unavailable`, `resource_unavailable`, `sandbox_unavailable`, `container_unavailable`, `isolation_required`, `executor_failed`, `timeout`.

An extension that shows failures to people should choose its words by the code.
A run's summary carries an executor's error only when the executor wrote it for a reader.
Any other text is left out, since it may contain provider output or credentials.

## Control dispatch

An inject or interrupt is recorded before it is sent, and goes only to the attempt it was meant for.
A newer attempt never receives it.

- **An accepted inject isn't a consumed one.**
  The input stays pending until the executor proves the turn took it in ([generic inject acknowledgement](../runtime-semantics/#generic-inject-acknowledgement)).
- **A call that hangs ends in time.**
  Each has a deadline.
  An ambiguous answer is tried again with the same identity, or takes the configured fallback, so an executor may see one Event twice.
- **Controls wait for a launch to finish.**
- **An interrupt takes authority first.**
  The attempt can no longer complete, and the Work is ready again, but nothing replaces it until its process is proved stopped.
  What the stopped turn wrote, such as its transcript, is still kept.
  Nothing else of its result is.

## Capacity pools

Jobs and agent turns have separate slots, so neither can hold the other back.

| Setting | Default | What it bounds |
| --- | --- | --- |
| `settings.concurrency` | 4 | Agent turns, scheduled ones included, and every executor that declares no pool |
| `settings.job_concurrency` | 4 | Executors in the `jobs` pool: `shell`, `github-hold` and installed executors that declare it |
| a scope's `limits.concurrency` | none | Every running attempt in the scope and its descendants, from both pools |
| a scope's `limits.finishing_slots` | none | How many more may run there when they only finish started Work ([finishing slots](#finishing-slots)) |

An attempt holds a slot while it is unfinished and not parked, and after it ends until its process is proved stopped.

### Start order

When Work has to wait for a slot, whichever has waited longest since its oldest unread input starts first.
New input joins behind, a reply to started Work included.
Work that a full pool or scope holds back doesn't delay Work behind it that has room.

`settings.start_first` puts some Work before the rest.
It is an ordered list of entries that each name a `scope` (with its descendants), a `binding`, or both:

```json
"start_first": [{"binding": "reviewer"}, {"scope": "incidents"}]
```

Work matching an earlier entry starts first, and within an entry the longest waiting does.
It only orders starts: it reserves no slot and stops no running turn.
A steady flow of the Work it names can keep the rest waiting, so cap that Work with its scope's `limits.concurrency` if that matters.
It is a daemon setting, so an included folder can't move its own Work forward.

### Finish first

A scope with `finish_first: true` finishes what it has started before it starts anything new.
It is off by default.

```json
{"id": "app", "name": "App", "finish_first": true}
```

While started Work in the scope has unread input that could run now, Work that has never had a turn doesn't start there.

- **What counts as started.**
  Work counts only while a full pool or scope is all that keeps it from running.
  Work that is held, over budget, waiting to retry, waiting on a condition or without unread input holds nothing up.
  A full child scope holds back only new Work in that child scope.
- **Descendants are included.**
  The setting covers the scope and its descendants together.
  A descendant can turn it on for itself and can't turn an ancestor's off.
- **Child Work** counts as started and never waits.
- **Jobs and standing Work** neither count nor wait.
  A job's attempt doesn't make Work started, so an issue whose hold has just ended is new until its first agent turn.
- **Nothing is stopped or lost.**
  Running turns carry on and input keeps queueing.
- **With other settings.**
  `start_first` orders the Work that may start.
  Work held by `admission_limit` neither counts nor waits.
  `limits.concurrency` still decides how much runs.

A steady flow of input to started Work can keep new Work waiting.
To start one anyway, run `open-conduit work release ID`, or choose **Start without waiting for started Work** in the web view.
It still needs a free slot and takes its turn, by its oldest unread input like any other Work.
That can put it ahead of started Work whose input is newer, such as a pull request with one short turn left.
Releasing an admission hold passes the setting too.

### Finishing slots

`limits.concurrency` counts a turn of ten seconds and one of forty minutes the same.
With every slot taken by long turns, a pull request that is approved and green waits for one of them to end, only for its agent to read the approval.
`limits.finishing_slots` lets such a turn start past the limit:

```json
{"id": "app", "name": "App", "limits": {"concurrency": 2, "finishing_slots": 1}}
```

Two turns of any kind may run in this scope, and a third only if all it has to do is finish.
There is no default: without it, `limits.concurrency` is the most that ever runs.

- **What a finishing turn is.**
  The Work's last attempt handed back, and every unread input it has is news that asks for no more work.
  The route that queues the input says so (`RouteDecision.Finishing`), because only an extension knows what its events mean.
  The `github` route says it of an approving review, and of passing checks for the agent that opened the pull request.
  An approval also settles the replies its reviewer had already closed: each in a thread they opened, wrote in before approving and which was resolved when the approval was first seen (`RouteDecision.Settles`).
  The `bitbucket` route says it of passing checks.
- **What it isn't.**
  New Work, a review that asks for changes, failed checks, an ordinary comment, a retry, or an approval that came with a new inline comment or a reply in a thread still open.
  These wait for the ordinary limit, however many finishing slots are free.
- **The most that runs** is the two settings together, however many turns have only to finish.
  A finishing turn counts towards `limits.concurrency` like any other, so nothing else starts until fewer than that are running.
- **Every other limit holds.**
  `settings.concurrency` is never passed, so leave room for the slots under it.
  Each scope's limit goes with its own slots: a child that sets `limits.concurrency` without them has none.
- **It is a forecast.**
  A turn that proves long keeps its place until it ends, and later finishing turns wait for it.

The run's `execution.started` record names the scope whose limit it passed in `execution.finishing_slot`.

### Waiting for a slot

`open-conduit doctor` has a `capacity` check that shows each pool's use and each Work held back.
The Work's detail in the CLI, the TUI and `GET /v1/work/{id}` says the same in a `waiting` annotation.
The daemon reports each start it holds back with one of these codes:

| Code | What the Work waits for |
| --- | --- |
| `capacity_concurrency` | `settings.concurrency` |
| `capacity_job_concurrency` | `settings.job_concurrency` |
| `capacity_scope` | a scope's `limits.concurrency`, and its `limits.finishing_slots` for a finishing turn |
| `finish_first` | started Work in its scope |

`limit reached` means the limit is full now, and `waiting for its turn` that there is room and a later pass will start it.

`GET /v1/capacity` gives each pool (`agents` and `jobs`) with its `limit` (0 is unbounded), `in_use` and `waiting`.
`waiting` is what the last pass of starts found, so it is 0 just after a restart and can briefly disagree with `in_use`.
It doesn't count Work held back by a scope's limit or by `finish_first`.

## Admission

Concurrency caps what runs at once.
Admission caps the open Work a scope has in flight, with `limits.admission_limit` on a scope or `settings.admission_limit` for every scope.
There is no default, so a config that sets neither caps nothing.

- **No Event is refused.**
  Work beyond the limit is still created and keeps queueing input, but is held before its first attempt.
- **A place is kept until the Work finishes**, whether it is ready, running or waiting for a reviewer.
  It counts against its scope and every ancestor.
- **The oldest goes first.**
  As places free, or a limit is raised or removed, held Work is let in by age.
- **Child Work and standing Work** aren't subject to admission and don't count.
- **An operator can let Work in early** by releasing its hold, past the limit.

Held Work appears in Needs you, the TUI and `GET /v1/work/{id}` with `hold.kind` `admission`, and a start refused before then is reported as `not_admitted`.
Its history records `core.admission.held` and `core.admission.released`.
An extension can read the hold to decide what it shows for the Work.

## Container capacity

When a container provider has no room, nothing ran and nothing is wrong, so the attempt spends no retry.
Its input goes back on the queue, its budget charge is returned and the Work is held with `hold.kind` `capacity`.

The launch is tried again at the time the provider names, kept between 5 seconds and an hour, or else after a delay that doubles from 30 seconds to 5 minutes.
Releasing the hold tries at once, and the Work is held again if there is still no room.

A provider can say that its containers in use are why it has no room.
Each time the daemon then removes one of that provider's containers, it tries the Work that has waited longest for one, without waiting for that time.

- Work that can't start, or whose launch fails without a container, leaves the room to the next.
- A try refused before its time neither lengthens the delay nor moves the time later.
- The time still stands, for room that comes free where the daemon can't see it.

A provider can also give a reason code and when the cause ends, such as a month's quota used up.
The hold keeps both, whole: the launch is still tried at least hourly, since something else may lift the cause sooner.
An extension that reads the hold can tell the person who asked, as [Slack does](../slack-extension/#replies-for-failed-runs).

`GET /v1/work/{id}` gives when the Work is next tried (`hold.until`), whose capacity it waits for (`hold.capacity`: `container`, or `executor` when the executor's own extension had no room), what that said of why (`hold.detail`) and when the cause ends (`hold.ends_at`), the last two only when it said so.
The Work starts by itself, so Needs you leaves it out.
The history records `core.capacity.held` and `core.capacity.released`.

The provider decides where a launch runs and when to scale.
The scheduler doesn't ask for its free capacity in advance.

## Usage limits

When a turn stops because the account it signed in with is at its usage limit, nothing is wrong and nothing it was sent is lost.
The attempt spends no retry, its budget charge is returned and the Work is held with `hold.kind` `usage_limit`.
When the hold ends it carries on in the same session.

- **The hold is the account's.**
  Other Work that signs in with it is held before it starts, and Work on any other credential runs.
  A limit on one model family holds only the Work on that family.
- **It ends by itself** two minutes after the reset the provider gave.
  With no known reset, or one more than eight days off, the Work is tried every 30 minutes for as long as it takes.
  A daemon that was stopped or asleep at that time carries the Work on when it wakes.
- **It ends sooner** when the credential is replaced, the binding signs in with another, any turn on the account gets an answer, or an operator releases the hold.
  A release tries the Work at once, and it is held again if the limit still stands.
- **It can carry on with another agent.**
  `hold.carry_on` lists the scope's enabled bindings on another account that is at no limit, and the Work page offers each.
  Rebinding the Work to one starts it there, without the conversation so far.

`GET /v1/work/{id}` gives when the Work is next tried (`hold.until`), the provider's reset if it gave one (`hold.resets_at`) and what the Work signs in with (`hold.account`).
The history records `core.limit.held` and `core.limit.released`.

An executor names the account ([`account`](../extension-protocol/#public-executor-controls)).
The host keeps an ID made from the credential with a key of its own, never the credential, part of it or a plain hash.

## Outages

When a turn stops because its model provider didn't answer, its workspace couldn't be made because the Git host didn't, or its container couldn't because the engine (Docker, say) didn't, nothing is wrong with the Work.
The attempt spends no retry, its budget charge is returned and the Work is held with `hold.kind` `outage`.
It carries on by itself once the service answers, in the same session.

An outage is a connection that couldn't be made or was cut off, an HTTP `408` or any `5xx`, or a container engine that gave no answer in time.
A service that refused what it was asked (a bad key, no credit, an unknown model, a repository or branch that isn't there, a Docker socket the daemon may not open) has answered, and the attempt fails as it always did.
An agent whose own command or tool call met some other service's outage hasn't met one either, and its turn goes on.

- **It is the account's, the Git host's or the engine's.**
  Other Work that signs in with the same account is held before it starts, and Work on any other runs.
  Whether Work needs a Git host is only known by trying, so each Work that needs it meets the outage once before it is held, and Work whose workspace is already there runs.
  Each Work that runs in a container meets its engine's outage once in the same way.
- **One Work at a time tries**, so an outage doesn't start a container for every Work at every try.
  The first try is a minute after the outage was met, then 5 and 15 minutes after the last, then every 30 minutes.
  The first answer releases everything else held for it.
- **After 24 hours it is an ordinary failure**, since by then it may be a wrong address that somebody has to fix.
  Everything held for it is released, and the [retry policy](#outcomes-handoff-and-retry) applies until the service answers.
- **It ends sooner** when the credential is replaced, the Work is moved to a binding on another account, or an operator releases the hold.
  A release tries that Work at once, and it is held again if there is still no answer.
- **A restart changes nothing.**
  The Work stays held and is tried at the time it had, or at once when that passed meanwhile.

`GET /v1/work/{id}` says what the Work waits for (`hold.reason`), when one of the Work held for the outage is next tried (`hold.until`) and, for an account's, what it signs in with (`hold.account`).
The history records `core.outage.held` and `core.outage.released`.

## Missing secrets

When a binding needs a secret that isn't stored yet, its Work waits for it, as on a new setup where the model's key comes last.
Nothing runs, no retry is spent, the budget charge is returned and the Work is held with `hold.kind` `secret`.
`hold.reason` names the secret as the config does, never its reference.

- **It starts by itself**, on everything it was sent, once every secret it needs resolves.
  That is at once when the secret is stored through the daemon or a config change is applied, and within about a minute when the value was put there some other way.
  A daemon that starts checks at once.
- **It waits as long as it takes.**
  Releasing the hold tries the Work at once, and it is held again if the secret is still missing.
  Moving it to a binding that has its secrets starts it there.
- **Only a secret nothing is stored for holds Work**: `stored_missing`, `file_missing`, `env_missing`, `empty` or a secret provider's `not_found`.
  Any other failure to resolve one, such as `denied` or `timeout`, fails the attempt as `secret_unavailable` under the [retry policy](#outcomes-handoff-and-retry).
  A secret its service refuses is an `auth` failure of the run.

`open-conduit work wait` goes on waiting and says which secret is missing, and `doctor` lists the Work under `missing_secrets`.
[Slack](../slack-extension/#replies-for-failed-runs), GitHub, Linear and Jira each tell the person who asked, once.
The history records `core.secret.held` and `core.secret.released`.

## Budgets

A budget caps what Work consumes: per Work, per scope, per person or across every scope, over the Work's life or a UTC day, week or calendar month.
The [budgets guide](../../guides/budgets/) covers setting one and what to do when it is used up.

- **Checked before a turn starts.**
  A budget never ends a running turn, so usage can pass the limit.
  The binding's timeout bounds a turn.
- **Usage is reported, not interpreted.**
  The host counts `turns`, `attempts` and `active_seconds`.
  Everything else, such as `usd`, `tokens` or `minutes`, is what the executor reports.
  An executor can't report the host's units.
  A turn that reports tokens and nothing in a budget's unit, such as no cost, adds nothing to it.
  The budget counts how many there were (`uncounted` in `GET /v1/usage`).
- **Charged once.**
  A crash or a repeated write doesn't charge usage twice.
  A launch refused for capacity or held for a secret is refunded, and so is a turn a usage limit or an outage stopped.
  A budget counts from when it is first configured.
- **Over budget holds the Work**, with `hold.kind` `budget`.
  Releasing the hold allows exactly one more turn.
- **A person is whoever asked for the Work**, its `requested_by`: a `kind:id` that is set when the Work is created and never changes.
  Work it hands on, and Work that succeeds it, has the same one.
  Work with none, such as a schedule's, counts against no person.
  The core only compares names, ignoring case, so one human known to two services is two people.
- **The daemon's policy can't be passed.**
  At a limit the [daemon policy](../config-management/#daemon-policy) sets, a release is refused (`409 policy_denied`).
- **Notices.**
  Crossing `warn_at` or `max` accepts a `core.budget.warning` or `core.budget.exceeded` Event (`core.budget.v1`) in the Work's scope, once for each period and limit.
  Routes can act on it.
  It is never the Work's own input.

**The usage record.**
With or without budgets, each result that used something publishes a `core.execution.usage` Event (`core.execution.usage.v1`) in the transaction that stores the result, so an attempt's records add up to its usage.
It carries the Work, execution, scope, binding, executor, segment and its times, any container, the amounts in each unit and the executor's own attribution, such as the model.
[Usage in the history](../observability-history/) covers how to collect it.

- `tokens` is input plus output.
  `input_tokens` includes tokens read from or written to a cache, and `cached_tokens` is the part read from one.
- A turn killed before it returned a result writes no record.
  Its active time is still in run history.
- The causal limits never refuse a record.
  One at the depth limit starts nothing, so a route on usage records can't feed itself.

## Start gates

An extension can hold Work before its first attempt with a start gate, such as an [approval](../../workflows/human-decisions/#approval-gates).
The gates are asked in turn until one holds the Work, and only once there is room for the start, because asking may send a request to a person.
Later attempts aren't asked about.

- **It may start.**
  The start goes on to its remaining checks.
- **It is held**, with `hold.kind` `gate`, the gate's name and its reason.
  Input keeps queueing, and the gate isn't asked again.
- **The gate can't decide.**
  The start is refused and asked again on the next pass, so a broken gate lets nothing through.

Only the extension that placed the hold can settle it, by letting one start through or by cancelling the Work.
An operator can't release it, and can cancel the Work instead.
If a budget holds the approved start, the approval is kept for the start that follows.
The Work's history records `core.gate.held`, `core.gate.released` and `core.gate.refused`.

## Quiescence

Any of these keeps the daemon from being [quiescent](../timers-waits/#when-the-daemon-next-needs-to-be-awake): a pending or running attempt, a stop not yet proved, ready Work with unread input and no hold, an undelivered control, usage not yet charged, or a [resource](../extension-protocol/#resources-made-while-a-run-keeps-going) being made or removed for a run.
A parked attempt doesn't, and nor does Work a budget holds.

A scheduled backup that is overdue when the daemon starts waits for the first request the daemon serves, other than health and quiescence reads, or for ten minutes.
The ten minutes count from the first start that put it off, so short runs can't postpone it for ever.
When that time has already passed, the backup runs at once and the log says why.
