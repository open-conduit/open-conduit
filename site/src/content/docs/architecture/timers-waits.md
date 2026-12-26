---
title: "Durable timers and event-based waits"
description: "What Open Conduit guarantees about timers, waits and dependencies, and how to stop a daemon that has nothing to do."
---

Open Conduit keeps time for Work, so nothing has to stay running in order to wait.
This page describes the guarantees of timers, waits and dependencies, which implement [B04](../runtime-semantics/), and how to stop a daemon that has nothing to do.

## Timers

- **A timer fires once.**
  Accepting its Event and removing or rearming the timer are one transaction, so a crash neither loses a firing nor repeats it.
  A cancelled or replaced timer can't fire from an old request.
- **An execution's timer stays in its causal chain.**
  Only a configured schedule or an operator starts a new one.
- **One bad timer doesn't starve the others.**
  Due timers take turns.

Calendars, time zones and catch-up belong to the [schedule extension](../schedule-extension/), through a recurrence hook any extension can use.
A recurrence decides what a firing publishes and when the next one is, inside the same transaction.

## Polling and execution deadlines

The daemon makes short passes over due timers, waits and expired leases, and each pass starts where the last one stopped, so everything gets a turn.

Each turn of an attempt has its own deadline.
If the attempt can be interrupted and resumed, the deadline ends the turn and the Work carries on in its next attempt, using no retry.
Any other attempt fails under its retry policy ([deadlines](../execution-scheduling/#deadlines)).
A deadline always takes away the attempt's authority, even when the causal limits refuse its Event.

## Waits

A Wait names Events on keys its Work owns, optionally by type, with an optional timeout.

- **No wake is missed.**
  Registering a Wait also checks the Events accepted since the turn last looked, in the same transaction.
- **One Event wakes it.**
  The earliest accepted match wins.
  A match accepted before the timeout wins over it, even past the deadline.
- **Work never wakes itself.**
  Events its own executions published don't match its Waits.
- **Other input isn't lost.**
  Input that doesn't wake the Work reaches its next turn as context, if a route passes it to the Work.
- **Cancelling is final.**
  Work cancelled before the wake never wakes.

A wait asked for through the toolbelt is only a request.
It takes effect when the host sees the executor finish or suspend its turn, because the request can't prove that a process stopped.
Waiting then uses no process, capacity or running time, and the turn after a wake gets the binding's full timeout.

## Resume and continuation

An executor that can resume carries on the same attempt; any other starts the next attempt.
Either way it receives the Event that woke it and the input that arrived meanwhile.

One Wait can name child Work's news and the Work's own input, and wakes on whichever comes first ([child Work](../routing-lifecycle/#child-work)).
A Wait only for child Work that can never report is refused, so an agent that waits before it asks isn't parked for good.

**A wake is charged to what caused it.**
Outside input starts a new causal chain, so Work can wait on it any number of times.
A loop with no outside input keeps deepening and stops at `causal_max_depth`.

**A clock adds no causal depth.**
A timeout, the wake it brings and an automatic retry are as deep as their parent, because the depth limit stops activity that feeds itself and a clock doesn't.
They still use the chain's budget for the minute, which bounds a tight loop of short waits.

**The causal limits never leave Work parked with nothing able to wake it.**
What the minute's budget refused is tried again when the minute turns.
Any other refusal holds the Work and shows the reason, and releasing the hold tries again.
`open-conduit doctor` lists open Work that nothing can carry on ([doctor](../observability-history/#doctor)).

The [budgets](../../guides/budgets/) guide covers limiting what many turns cost.

## Subscriptions

A dependency lets Work wait for something on another Work's key, such as a pull request merging, without taking the key over.

- **What already happened counts.**
  A new dependency checks accepted history from the point it names.
- **A one-time occurrence isn't passed by.**
  While an extension that judges it can't be reached, or the causal limits refuse it, the dependency stops there and asks again.
  Only an extension that keeps failing on that one Event makes the dependency pass it by, and that is recorded.
- **Another Scope needs permission.**
  The configuration must allow the Work's Scope to read the other, and that is checked again as the dependency is followed.
- **A dependency that can never be met is reported.**
  It appears in the Work's history and in doctor, and the Work is held if nothing else can wake it.

## When the daemon next needs to be awake

`open-conduit quiescence` (`GET /v1/quiescence`) says whether anything is in flight and, if not, when the daemon next has something to do.
The answer comes from storage, so it doesn't depend on what the process remembers.

The daemon is **not quiescent** while anything needs it now: a live attempt, a process not yet known to have stopped, input not yet routed or read, a wait or dependency behind the log, a resource being made or removed for a run, or a duty that is due.
The answer gives each reason with a count.
Parked Work, and Work a budget holds, are not reasons.

Otherwise it is **quiescent until T**, the earliest time that a timer, a source, a host duty or a sleeping package task needs it.
If the process is stopped and started again by T, or earlier for a delivery, durable state carries on.

Some things don't count towards T:

- **A package task on a bare interval.**
  The answer lists it with its pace, and it runs after the next start.
- **Slack Socket Mode.**
  A connection receives nothing while the daemon is stopped, whatever its task says.
- **Retention.**
  It may run up to six hours late, so its pace doesn't wake a stopped daemon.

Whatever wakes a stopped daemon must hold deliveries until `/readyz` answers, because a webhook delivery can't always be derived again.

### Stopping only while quiescent

A read can be out of date by the time the process stops.
So ask the daemon itself to stop: `open-conduit quiescence stop` (`POST /v1/quiescence/stop`) exits 0 only when the daemon is stopping.

The daemon turns new work away, lets what is being written finish, and decides with nothing else able to commit.
If it isn't quiescent it carries on and gives the reasons.
If it is, it records the stop and T, and refuses every later write, so a late delivery stays with its sender for the next start.
A stop therefore never records a T that is already out of date.
Reading first and then stopping separately has no such guarantee.

#### Staying stopped

By default a stopped daemon exits 0.
That is right under a service manager that restarts only on failure, as the launchd and systemd units Open Conduit installs do.

Other managers replace any copy that exits: an ECS service, a Kubernetes Deployment, a Nomad service job or a machine with restart policy `always`.
For those, use `serve --after-stop park`.
The process then stays up but holds nothing, neither the store, the lease nor any listener but the probe listener, so it never blocks a successor.

A parked daemon stays stopped even if the manager replaces it, because the stop is in the store: a start that finds it parks too, and writes nothing.
Only an operator's release ends the stop.
To wake the daemon at T:

1. Run `open-conduit quiescence release`, and go on when it exits 0.
2. Have the manager restart, redeploy or scale up a copy.
   A process that is already parked never reads the store, so the release takes effect at the next start.

On the probe listener (`--probe-addr`), a parked daemon is alive (`/livez` answers `200`) and not ready (`/readyz` answers `503 parked`), and `/stopped` serves the record of its stop.
Point the manager's health check at `/livez`, or it will replace the parked copy.

#### Upgrading a parked daemon

A new version may write a newer record format, and only a start raises the stored one, because it keeps a bundle of the state first and waits for a live holder.
Until one has, the new version's `quiescence release` is refused and exits 1.
On shared state, such as PostgreSQL, a start that parks doesn't raise it either.

So release the stop as part of the start: roll out the new version with `--release-stop INSTANCE` beside `--after-stop park`.
`INSTANCE` is the stop's `instance`, which `quiescence last-stop`, `/stopped` and the refusal all give.
That start raises the format, records the release and runs.

The flag names one stop, so it can stay in the deployment: the daemon still parks after its next one.
It works at the same format too, so a waker can use it in place of `quiescence release` every time.

#### Reading the last stop

The record is in the store, so a waker can read it with the daemon stopped or parked.
`open-conduit quiescence last-stop` reads it offline.
Each start records itself in the store before anything else writes, so a start that dies before its first pass still makes the old record out of date.
When a start has come since, the command says `started_after` and exits 1, after which only a new stop's record says when the daemon is next due.
A started daemon's `GET /v1/quiescence` carries the record as `last_stop`.

There are two ways to name the store:

- With no flags, the command reads through the state directory: the store its `storage.json` names, under the daemon lock.
- With `--database-location LOC`, it reads the store alone, with no state directory and no lock.
  This suits a waker that is a small function or a scheduler job.
  `--database-backend` names the backend (`sqlite` by default, or `postgres`).
  `--database-password-command PATH` (with `--database-password-arg`) or `--database-password-file PATH` names where a server's password comes from, as in `storage.json`.
  A shared backend such as PostgreSQL reads alongside a live holder.
  SQLite reads only with no daemon holding the file.

Either way the command prints one JSON document, versioned as `open-conduit.last-stop.v1`.
A change that would break a reader of it takes a new version:

| Field | Meaning |
| --- | --- |
| `schema` | `open-conduit.last-stop.v1` |
| `state_dir` | the state directory it was read through; absent when read from the store alone |
| `stop` | the latest stop while quiescent, or `null` when there has been none: `stopped_at`, `instance`, `until` (T; absent when nothing is due), `next` (the obligation behind T), `obligations` (`duty`, `due`, `latest`) and `package_tasks` (`task`, `every_seconds`) |
| `started_after` | the time of the latest start, when one came after the stop; absent otherwise |
| `released_at` | when an operator released the stop (`quiescence release` or `serve --release-stop`), if one has; absent otherwise |
| `no_state` | `true` when the location holds no state at all yet (no daemon has opened it), so `stop` is `null`; absent otherwise |

Both commands print the document whenever they could read the store, and print nothing to stdout when they fail (the store unreachable, the password refused), with the reason on stderr and exit 1.
`last-stop` exits 0 only when there is a stop and no start since, and 1 with the document otherwise.
`release` prints the same document, with `released_at` set when it released the stop, and exits 0 whenever the next start will run: once the stop is released, and when there is nothing to release (no state, no stop, or a start since).
So a waker runs `release` before each start and goes ahead on exit 0, and retries or alerts on anything else.
When it fails because an upgrade raises the record format, [release the stop as part of the start](#upgrading-a-parked-daemon) instead.
A `no_state` it didn't expect usually means the location names the wrong store.
The store's own layout (`core.host.stop`) is not part of the contract: read the document, not the store.
