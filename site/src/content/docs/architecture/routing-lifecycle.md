---
title: "Durable routing and Work lifecycle"
description: "What Open Conduit guarantees when it routes Events to Work, and how it bounds child Work and derived Events."
---

The router turns accepted Events into Work: it matches each Event against its Scope's routes, creates or finds Work, and queues input for it.
This page and [B04](../runtime-semantics/) describe what that guarantees.
Routing never launches or controls an executor itself; the [scheduler](../execution-scheduling/) does that from what routing recorded.

## Routing

- **The first match wins.**
  Routes are tried from the root Scope down, and a child Scope can override a named route.
- **Input is taken in the order it was accepted.**
  Each Work's input is ordered, and different Work is routed independently, so a slow handler holds up only its own.
  An Event on a key no Work owns yet waits until the earlier ones on that key are routed, because one of them may start the Work it is for.
- **A decision commits with its effects.**
  What a handler saw is checked again when its decision is written, and a change in between makes the router decide again.
  Routing an Event twice has no further effect.
- **Work keeps its Scope and its keys.**
  A route can add correlation keys to Work, but a key never moves from one Work to another.
  Earlier input waiting on a new key joins the Work in order.
  An Event routed before the Work owned its key was never decided for that Work, so no Wait takes it.
  If a Wait asks for it, a copy is accepted and routed instead.
- **Every decision is on record.**
  An Event no route takes keeps each route's reason for declining it, which `open-conduit events get` shows.

A route can attach an Event's keys without giving the Work any input, or deliver input on the binding the Work already runs on.

**Input can name its Work.**
An operator's Event that names Work, or news from child Work, reaches that Work even when no route takes it.
A message a person writes on a Work's page also wakes it, whatever it is waiting for.

**Finished Work stays finished.**
Late input is recorded and changes nothing, unless a route asks for a successor: new Work that takes over the finished Work's keys from then on.

**A trace is a dry run.**
Tracing a hypothetical Event asks the same handlers and uses the same decisions as routing, and writes nothing.
A handler must therefore have no side effects.

### Route failures

One Event whose route fails must not hold its Work for ever.

A failure that trying again can't mend gives up at once: the route's handler or binding is gone, its policy isn't supported, or the handler panicked or called the input malformed.
Any other failure, such as an extension restarting or a handler that took too long, is retried with a growing wait.
Routing gives up on one of those only after at least five failures over at least fifteen minutes, so a short outage loses no input.
A new configuration is tried at once.

An Event for a route whose package failed to start is kept until the package runs, however long that takes, and is then routed.

An Event routing gives up on is recorded as `failed` in its Work's history, and the Work takes its later input.
The Work is never given that Event, because no route said that it may have it.
Its next turn is told instead, with a `core.work.input.failed` Event that has the failed Event's `type`, its `sequence` and the `reason`, the code the route failed with.
It has nothing the failed Event carried.
A Wait that the failed Event matches ends with that `core.work.input.failed` Event, so Work never waits for good for something that won't come, such as the end of child Work.

While Work is waiting, a failing route holds up nothing else.
The Event is recorded as `unanswered` in the Work's history, and later input, the Wait's timeout and its dependencies carry on without it.
It wakes nothing until every route has answered, on the terms above, because only the routes say whether it is input.
The failure delays what happens to the Event and never changes it:

- An Event a route accepts is then matched against the Wait the Work is in, even one that began after the Event arrived.
- An Event no route takes still ends a Wait it matches. If something else ended that Wait meanwhile, the Event is the Work's next input. One that no Wait asked for stays in the history, and so does one its source marked as only a route's to take, such as a comment by someone its entry doesn't admit.
- An Event a route only attaches stays in the history and wakes nothing, even if the Wait matches it.

News of the Work's own children and resources is the exception: no route can refuse it, so it wakes a Wait that matches it at once.

`open-conduit doctor` warns about Events that stay unrouted (`routing`), and names those routing gave up on in the last seven days for Work that is still open, with the route that failed (`failed_routes`).
To act on one:

- `open-conduit events skip ID` settles an unrouted Event without asking its routes again.
- `open-conduit events reroute ID` tries an unrouted Event now, or accepts a copy of one that failed or was skipped.

Input that a running attempt can't take isn't a failure: it waits until the attempt ends.

## Work lifecycle

An attempt completes its Work only while it holds current authority, and only when no input is left unread; otherwise the Work stays ready.
Cancelling Work ends its attempts, waits, timers and queued input together, and its processes are stopped afterwards.
A finished Work's record never changes.

### Child Work

An execution can ask for child Work with `create_work` and later wait for its answer.

- **Authority.**
  The Scope's `authorization.work_kinds` is the ceiling, and a binding's `work_kinds` is the grant.
  A run may ask only for the kinds granted, and the current configuration is checked on every call.
  Child Work stays in its parent's Scope.
  Configuration that grants a kind no route runs is refused.
- **Route.**
  A `work` route takes child Work of the kinds it lists, and its description of a kind is what the asking agent reads.
- **End.**
  When a child ends, the parent that asked for it always hears, with the child's state and result.
  This is recorded whatever the causal limits say, because refusing it would leave the parent waiting for an answer that never comes.
- **Report.**
  A turn that returns a result but leaves the child open is reported to the parent too, at most once for each turn.
- **Failure.**
  A child whose run failed, with no retry to come unless somebody steps in, stays open, and the parent is told once for each such run.
  That ends any Wait for the child's end or report, because neither may ever come.
- **No empty success.**
  A child that would complete without a result fails its attempt instead, so the parent never gets an empty answer.
- **Cancel.**
  A run may cancel only its own Work's children, with `cancel_work`.
  The child's history records who cancelled it and why.
  The child's own children are not cancelled with it.
- **Delivery.**
  A parent that is waiting is woken if its Wait matches the news.
  One that isn't waiting gets it as input.

## Causal limits

An Event that Open Conduit derives from another records what caused it, so activity that feeds itself can be stopped.
Two limits apply to each chain: its depth (32 by default) and the number of derived Events each minute (128 by default).

- An execution can't choose its own parent, so it can't escape its chain.
- A chain keeps the limits it started with, whatever the configuration later says.
- A refusal leaves a diagnostic, accepts no Event and uses no budget.
  The minute's budget comes back by itself; the depth limit doesn't.

[Timers and waits](../timers-waits/#resume-and-continuation) says what a refusal does to waiting Work.

## Limits

These rules establish correctness, not a throughput figure; see [performance](../performance/).
