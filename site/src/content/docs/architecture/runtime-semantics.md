---
title: "Routing, waits and recovery semantics"
description: "Decision B04: how the runtime routes Events, applies active policies, arbitrates waits, recovers leases, retries and bounds causal chains."
---

This page records decision B04: the rules for routing and ownership, active-event policies, waits, lease recovery, retry, cancellation and causal limits.
It settles the runtime choices [B02](../domain-storage/) and [B03](../extensions/) left open.
Every runtime implementation must follow it, and the shared runtime suite in [`conformance`](https://github.com/open-conduit/open-conduit/tree/main/conformance) is its executable form.

[Routing](../routing-lifecycle/), [timers and waits](../timers-waits/) and [execution scheduling](../execution-scheduling/) describe what users and operators can rely on as a result.

## Routing and ownership

1. **Acceptance comes before routing.**
   Accepting an Event stores it as an immutable, durable record and gives it its sequence before the sender is acknowledged.
   Routing is a separate checkpoint.
   A duplicate `(source, delivery_id)` returns the original Event and repeats no committed effect.
   A correlation key never stands in for delivery identity.
2. **Trusted configuration selects one Scope.**
   An explicit Work ID selects that Work and its fixed Scope, and any correlation key supplied with it must resolve to the same Work.
   Contradictory identity or scope is refused, never overridden.
   A source namespace includes the account or resource identity, and `(source, external_id)` is unique across Scopes, finished Work included.
   Matching a route can't grant authority over another Scope.
3. **The first match wins.**
   Effective routes resolve from root to leaf.
   Within a Scope, route names are unique and declaration order matters.
   A descendant's route of the same name replaces the whole ancestor route in its original slot, and new names append.
   Evaluation stops at the first match, including one that chooses drop.
   A handler error stops processing without trying later routes.
   No match commits `unmatched` and keeps the Event.
   One its source marked as [only a route's to take](../extension-protocol/#work-display-and-wait-descriptions) is kept in its Work's history as `attach` instead, so no Wait takes it.
   An Event is never broadcast to every matching handler.
4. **Handlers decide and do nothing else.**
   They see detached snapshots of the Event, the Scope and any Work, compute locally and deterministically, and return a decision.
   They never call services or write coordination state while matching.
   Only the Work's [display](../extension-protocol/#work-display-and-wait-descriptions), which decides nothing, may also draw on what the extension already holds.
   A revision conflict requires reading and evaluating again, with stable proposed IDs.
   The runtime checks ownership again and applies the creation, keys, context, queue, intents and route checkpoint atomically.
   No executor launch or remote action runs in that transaction.
5. **One key has at most one owner.**
   Concurrent Events for one key create at most one Work.
   Events for different keys of one Work take effect in **acceptance order**, whatever their occurrence time or the order handlers finish.
   Attaching keys and the route checkpoint commit together.
   Attaching adds keys and never removes or transfers one: a key another Work owns aborts every effect and leaves the Event unrouted, to be diagnosed or retried.
   Guards on several keys or Work are taken in canonical order, or replaced by equivalent transactional conflict handling.
6. **A new key brings its waiting input.**
   Earlier accepted Events for the key that are still unrouted join the Work's ordered backlog.
   Events already checkpointed `unmatched`, `drop` or `terminal` stay so, and attaching a key never silently revives them.
   An operator can emit a distinct, causally linked replay-request Event.
   Events that were unresolved gain no retroactive dependency on unrelated Work.
7. **Work progresses independently.**
   Ordering applies to each Work and not globally.
   A blocked handler, execution, wait or retry for one Work must let the routing and scheduling of others progress.
   Short serialisable commits may queue for storage, but no global lock may span handler or executor I/O, or an execution's lifetime.
   Scope capacity may defer starts, but not unrelated acceptance or routing.
8. **An Event without a key guesses nothing.**
   It can name existing Work, or a first-match handler can create fresh Work with a stable ID and optional keys.
   Otherwise it is `unmatched`.
   A missing key never means "whichever Work is running".
   Several keys on one Work are independent external identities with one lifecycle.
9. **Finished Work never changes.**
   A late Event for its keys gets `terminal`, with its association and audit intact, unless a route asks for a successor.
   Reopening is an extension's policy that produces a **successor** with a new Work ID and a distinct generation-qualified key, such as `resource/42/generation/reopen-7`.
   There are two ways:
   - **The adapter maps generations.**
     When the source itself says a new generation began, the adapter gives that generation's deliveries its key, so the first of them creates the successor as new Work.
   - **A route opens it.**
     When only the finished Work says the old generation ended, routes are consulted for the late Event with the finished Work as `RouteInput.Work`.
     A first match with `RouteDecision.Successor` opens the successor, with `CreateID`, `Kind`, `Display`, `Context` and `Grants` as for created Work and `AttachKeys` as its own keys, the first being its generation key.
     The late Event is its first input.
     From then on, an Event that names the finished Work only through one of its keys routes to the successor, and through a chain of successors to the last.
     Waits, the completion guard and route traces resolve the owner the same way.
     To a successor's Waits, which subscribe on keys it owns, such an Event carries the successor's generation key.
     A match without `Successor`, or no match, leaves the Event `terminal`.
     An Event that names Work explicitly, by Work or Execution ID, is never redirected.

   Either way, a causally linked `core.work.created` Event records the relation between predecessor and successor as opaque payload, and `ParentID` still means child.
   The old keys stay on the old Work.
   Without a reopen policy there is no automatic successor.
   Failed Work follows this rule too.
10. **A match says how the Event is delivered** (`RouteDecision.Deliver`), once its keys are attached.
    An unknown delivery fails the route as `handler_invalid`.
    - **By default** it is input on the route's binding.
    - **`none`** makes it no input at all.
      The keys are attached and the Event is recorded in the Work's history with the `attach` disposition.
      It starts no turn, and waiting Work keeps its Wait untouched.
      With no Work to attach to, it creates none and is `unmatched`.
      It never opens a successor, since a successor's first input is the Event.
      An extension uses it to correlate a thread or resource it opened on the Work's behalf.
    - **`current`** queues it on the binding the Work runs on next, so a reply reaches whoever is already doing the Work.
      That is the binding of its queued input, of its retry, or the newer of its last rebind's and its latest attempt's.
      A successor that has not run yet takes it on the binding its predecessor ran on (or the nearest earlier generation that ran), since it carries on that Work, and so does the route trace.
      Other Work that has not run yet takes it on the route's binding.

**Inheritance.**
Bindings are inherited by name, and the nearest definition replaces the whole binding.
Inherited routes resolve against the effective bindings of their target Scope.
Child Work inherits its parent's Scope, though an explicitly authorised management create may select another.
A subscription across Scopes needs explicit authorisation to read or alias, and inherits no write authority.
Core replaces opaque extension config at its named entry and never merges it recursively.
[B05](../config-management/) supplies the config schema, secret references, authorisation ceilings, disabling entries and reload snapshots, and preserves route order and fixed Work Scope.
Each decision and attempt pins a validated config generation.
Replay uses a committed decision when there is one, and otherwise the current validated generation, recorded with the checkpoint.

## Active-event policies and acknowledgements

An active policy applies when the selected Work has a running attempt.

- **Waiting Work** evaluates its active Wait first.
  Ordinary Events that don't match accumulate as context without bypassing it.
  A match with `RouteDecision.Wake` is the exception: its Event wakes the Work from any Wait, in acceptance order with the input the Wait matches, and so does one queued during the turn that then registered the Wait.
  An Event a `none` match only attached never wakes a Wait, even one it matches.
- **Ready Work** queues eligible input.
- **One nonterminal attempt** exists per Work, counting pending and parked ones.
  Scope concurrency and retry eligibility are checked before the claim, because the storage claim doesn't implement those policies.

| Policy | What commits | Dispatch, replay and completion |
| --- | --- | --- |
| queue | The Event's association, ordered pending input and the route checkpoint, together. No immediate second attempt. | The next eligible attempt takes pending input in acceptance order. Consumed input stays in the history, so replay cannot enqueue it again. |
| inject | An intent tied to the Event, target attempt and lease epoch, with the route checkpoint. This is distinct from the executor's acknowledgement. | `Inject` is called outside the transaction. Success means accepted for delivery, **not consumed**. The input is kept for a later attempt or wake unless a result of that execution proves consumption (`Result.ConsumedInputs` on any outcome; see [generic inject acknowledgement](#generic-inject-acknowledgement)). `ErrNotAccepting` settles the intent as not delivered: no retry, input kept. Unproved input is explicitly presented again. An ambiguous send is recovered with the same Event identity. Exactly-once external delivery is not claimed. |
| interrupt | Pending input and an interrupt intent with the target attempt and epoch, before `Interrupt` is called. | The old attempt is fenced before any replacement: it is cancelled, its authority released under policy and its pending input kept. Cancelling an attempt to interrupt it leaves the Work ready, while cancelling Work is terminal. Process resources must not overlap until the stop or adoption is established. A replayed control targets the same old attempt, never a new one. |
| drop | `drop` with the Event, association, selected route, config generation and reason. | Nothing is queued, injected or started from the Event. Its envelope and checkpoint are kept for audit, and replay is a no-op. The sender is still acknowledged only after durable acceptance. |

**An operator's interrupt.**
An operator can interrupt one running attempt without changing a route (`POST /work/{id}/interrupt`, [operator controls](../operator-setup/#operator-controls)).
It commits a `core.manual.interrupt` Event, which is a control and no input, and an interrupt intent against the running attempt and epoch.
The same dispatch fences the attempt and keeps the Work ready with its pending input.
The call is refused unless the attempt was pinned with the `interrupt` capability and its executor implements it.
A failed dispatch never takes an error fallback.
Whichever path fenced it, the attempt records the Event whose interrupt ended it (`interrupt_event_id` in run history).

**Capabilities.**
An inject or interrupt route must bind to an executor that advertises and implements the capability.
Otherwise the binding is refused before scheduling, unless an explicit `queue` or `drop` fallback is configured, and then the reason and the effective policy are recorded.
An unknown policy, `coalesce`, a fallback cycle and a missing implementation are validation errors.
Queue is never inferred for an unsupported control.
A failed or ambiguous result from a supported control is retried with a stable intent identity or takes an explicitly configured error fallback, and is never treated as an unsupported capability.
An old intent never targets another attempt after completion.

**Completion and routing** are serialised against the Work's revision and authority.

- Before Work becomes terminal, any accepted, unrouted input that already resolves to it must be settled.
  The attempt's result is recorded at once and never waits for that input, some of which can only be routed once the attempt ends.
  The Work stays ready, and completes once the input is routed and none of it was for the Work.
- If routing input wins, unconfirmed injected or queued input keeps the Work ready after the attempt completes, and starts the next one.
- If terminal completion wins, a later Event gets `terminal`, and a successor needs the generation policy above.
- If completion races an `Inject` in flight, the Event is kept until consumption is proved.
  A successful return alone can't erase it.
- Work may complete only when no eligible input is pending.

Queue is lossless and ordered, and never replaces older Events.
Keeping only the newest pending job, replacing timers and leaving out a busy job are extension behaviour built on these rules ([pending-job coalescing](#pending-job-coalescing-and-standing-work)).
This decision deliberately adds no coalesce option.

## Wait registration, observation and exactly one wake

**What matches.**
A Wait is a durable subscription on its Work's keys, with a list of types (empty means any), an exclusive `AfterSequence` and an optional one-shot timeout.
An Event matches only when its sequence is above the boundary, its key is in the Wait, its type passes and the Work's own executions didn't publish it (an Event carrying the Work's ID and an execution ID).
Work is never news to itself.
Types and keys are OR within each set and AND between the sets.
The target Work or authorised alias must agree.
Core doesn't judge occurrence times or payloads.
An attempt has at most one active Wait, and an extension translates several prerequisites into a suitable Event, so core has no condition language.

**No gap at registration.**
`AfterSequence` is what the execution has acknowledged seeing, not the sequence at registration, and a caller can't claim more than accepted history.
Core scans accepted matches strictly after it **in the registration transaction**, including Events already routed while the attempt ran.
That transaction also holds the park or terminal-wait outcome, the lease release, the Work's waiting state, and the timeout and subscription records.
A match may wake the Work in the same transaction, and the old executor's authority is still gone.
A match at or below the boundary is not reused.
When an external condition was already met before the boundary, the adapter observes it and emits a fresh Event or alias.
It must not lower the boundary or wake the Work directly.

**Depending on another Work.**
The prerequisite's key is never attached to the waiting Work.

- The extension stores an authorised subscription in its own KV: a stable subscription ID, the dependent Work and Wait, the external key and type translation, and the last delivery it accepted.
  Registration installs it and scans existing observations atomically.
  A provider read made outside the transaction needs a reconcile after registration to close the gap.
- The adapter turns each matching source Event into an **alias Event** with the dependent Work's ID, one key that Work owns, the original Event as its cause, and the stable delivery identity `(subscription ID, original Event ID)`.
  Accepting the alias and advancing the subscription are atomic.
  Many dependents can have distinct aliases without sharing ownership.
- Aliases across Scopes need explicit policy and carry a minimal payload.
  A cancelled or completed subscription emits no new runnable activity.
- What a state change, merge, check or job means stays in the adapter, which supplies the source key, the types and an opaque filter.
  Core never matches payloads itself, learns a kind of condition, or knows the words a turn's status uses ([engineering tools](../engineering-tools/), [turn status](../execution-scheduling/#outcomes-handoff-and-retry)).

**Timeouts.**
A timeout's Event template derives from the registration's trigger and carries the Wait's identity and a stable firing identity.
Generated timeout and retry Events go through normal durable acceptance and the causal limits.
The timer must exist **when the Wait is registered**, and not at later transitions, because it may have fired and been deleted before the wake is processed.
The runtime keeps enough identity to recognise that accepted timeout.
`TimeoutTimerID` stays in history and need not name a live timer.

**One wake.**
Wake arbitration is serialisable per Wait and Work:

- The matching accepted Event with the **lowest acceptance sequence** wins, an accepted timeout for this Wait included.
  A timeout accepted first wins even when the other Event happened earlier outside.
- A timer is due at `Now == FireAt`.
  A match already accepted while the timeout is not wins even at the deadline.
  Otherwise the due timeout is accepted and wakes the Work in one transaction, or in a later one if the Work's earlier input isn't routed yet.
  If a scheduler accepts the due timeout first, the durable sequence decides.
  A clock alone never wakes Work without an accepted Event.
- A wake holds until the winner and the Work's earlier input are routed, because only a route says whether an Event is input or was merely attached.
  No route decides a Wait's own timeout or a dependency's alias, so neither waits for its own routing, and an Event whose route has failed doesn't hold a wake.
- One atomic change makes the Wait woken with the winner's ID, uses up or cancels the timeout, ends the subscription and moves the Work to ready.
  The wake input is queued once.
  Replaying the winner, a loser, an old timer or a scan can't wake it again.
  The Wait's history is kept.
- Cancelled first, the Wait is cancelled, pending timers and subscriptions are deleted, and the attempts and the Work end together.
  Later matches are for audit only.
  Woken first, its history is kept, and a later cancellation still fences the pending or resumed attempt and prevents further starts.
  Neither rewrites the other.
- An executor that can resume stays parked until the scheduler claims the **same attempt** at a higher epoch with a new token.
  Its original `TriggerID` never changes, the winner is the resume's trigger, and the link to the wake is recorded separately.
  Without resume, the waiting attempt has ended and the wake creates the **next attempt**, triggered by the same Event.
  No executor callback, poll result or clock bypasses Event acceptance.

**Continuing after a wake.**

- **Causal authority.**
  It is kept apart from the resume's trigger.
  A `core.wait.woken` Event has the winner as its parent and records the Wait and the winner.
  A wake on an independent external root therefore starts shallow, and one the attempt's own output caused stays on its chain and deepens it.
  A wake brought by the Wait's timeout adds no depth.
  If the per-minute budget refuses the wake, it is tried again when the minute turns.
  Any other refusal stops that continuation with a durable diagnostic and holds the Work with the reason until an operator releases it.
- **Input.**
  Accumulated input is passed in order as `RunRequest.Inputs`, and recovery reproduces the pinned batch.
- **Time.**
  The timeout limits each turn on its own.
  A resume gets the binding's full timeout and waiting is never charged.
  Budgets and causal depth bound the number of turns.
  A turn past its deadline, on an attempt pinned with interrupt and resume, is interrupted and not failed: the Work carries on in its next attempt with the deadline Event as input, using no retry ([deadlines](../execution-scheduling/#deadlines)).

### Gated calls

A toolbelt gate (`extension.Registration.Gate`, [toolbelt gates](../toolbelt-management/#gates)) can turn an extension operation call into a Wait before the operation runs.
It is declared like a translated wait, with the same fence, boundary, release of authority and registration, so everything above holds for it.
Its timeout is an ordinary wait timeout, and exactly one wake resumes it.
The gated operation never ran, so resuming is no retry by the runtime: the caller makes the call again and the gate decides again.
Whether it then lets the call through is up to the gating extension.
A gate's refusal is the call's result and changes no runtime state.

### Gated starts

A start gate (`extension.Registration.StartGate`, [start gates](../execution-scheduling/#start-gates)) can hold Work before its first attempt starts, the way a budget holds a turn.
This is a scheduling hold and no Wait: there is no execution to park, input keeps queueing and nothing polls.
The holding extension settles it later from whatever it observes, either letting the next start through once or cancelling the Work.
Why a gate holds Work is the extension's business.

## Lease recovery, retry and cancellation

**Leases.**
Expiry is exclusive: at `Now == ExpiresAt` authority is lost.
Expiry or release makes the same running attempt recoverable, and is no permission to launch another.
Whoever claims an attempt holds and renews its lease from the claim, through launch and observation, until the attempt completes, parks, is stopped or loses it.
Losing it stops the launch.
A live lease can't be stolen, and competing recoverers can't both hold a live epoch.

**Recovery.**
Recovery claims the attempt with a higher epoch, records that recovery is in progress and calls `Recover` outside the transaction with the executor's opaque metadata.

- **Relaunch is the one exception.**
  It applies to a launch that lost its lease before it started anything: still launching, nothing pinned with its segment, and either recorded as never handed to its executor or bound to a sandbox or container that holds every process until pinned.
  Recovery launches that same attempt again under the new epoch.
  Nothing ran, so the attempt isn't failed and no retry is spent.
  A segment that records neither is adopted.
- **Adoption must be proved.**
  It succeeds only when the executor verifies the existing process or finished handle and replaces the old credentials before allowing mutations.
  It never calls `Run`.
  A finished detached result commits under the recovered lease.
- **Unknown, dead or unverifiable metadata returns `ErrNotAdoptable`.**
  Core records the attempt as failed under the new fence and applies retry policy.
  "Unverifiable" doesn't show that a process stopped, so exclusion or a confirmed stop is still needed before a replacement launches.
- **An executor that couldn't tell returns `ErrAdoptionUnavailable`**, and nothing is decided.
  The attempt stays running and is recovered again after a growing wait, until its deadline, as when the host can't look up what adopting it takes.
  An error that is `ErrNotAdoptable` as well is a refusal.
- **A crash during recovery** repeats recovery of the same attempt after expiry, with another epoch.
  Stale results, tool calls, emissions and renewals fail even if owner names or process IDs are reused.

Continuing a parked attempt uses `Resume`, and is separate from adopting a detached one.

**Retry.**
A failure atomically ends the attempt, leaves the Work ready, records eligibility and arms the retry timer.

- **Default budget.**
  There are **three failed attempts in total**, with waits of 5 minutes after the first and 10 after the second.
  Automatic retries then stop and the Work stays nonterminal.
  An explicit budget of four waits 15 minutes after the third.
  There is no jitter.
- **Counting.**
  The failure count is policy state, separate from `Execution.Attempt`, which is never reset.
  A successful continuation or an explicit manual retry resets the budget by configured policy.
- **What isn't a failure.**
  A launch refused for capacity or for want of a secret that isn't stored, a turn stopped at its account's usage limit and an attempt stopped by an outage spend no retry.
  An outage is a service the attempt can't do without that didn't answer: its account's (`Result.Outage`), one its resource provider needs, or its container provider's engine (`OutageError`).
  Ending the attempt puts all its input back in the queue, leaves the failure count alone and holds the Work, in one transaction, and a durable timer has it tried again.
  A hold for a secret has no timer: it ends once the secret is found stored.
  An attempt that had already declared a wait or an outcome ends as it declared.
- **Outages are tried by one Work at a time.**
  An outage is kept for the account, or for the service or engine a resource or container provider names, and all the Work held for it shares one timer.
  When that fires, only the Work held longest is let go, and the first answer releases the rest.
  A try that fails some other way, or brings no news in ten minutes, passes to the next Work.
  An outage that has lasted 24 hours stops holding Work, and meeting it is then a failure like any other until the service answers.
- **Hints.**
  An executor's rate-limit classification can choose a generic retry-after hint: a known reset plus a margin scaled to the wait, up to 2 minutes, or otherwise 30 minutes.
  Core has no provider fields or branches.
  Repeated failures must stay bounded, and an invalid or excessive hint is rejected and never causes an immediate retry.
- **Coming due.**
  The end of the backoff emits `core.retry.due` with the failed trigger's ancestry, and doesn't claim directly.
  It makes the Work eligible only if its failure is still the current one, the Work is nonterminal and no live attempt or Wait blocks it.
  Events queued during a backoff don't clear it.
- **Input.**
  A failure puts the attempt's claimed input back in the queue, in its place, in the transaction that records it, less what `Result.ConsumedInputs` names ([failures](#generic-inject-acknowledgement)).
  An operator's cancellation of a running attempt puts all of it back, since nothing says what the turn read; a parked attempt has dealt with its input.
  A retry Event isn't put back, because the attempt it started has answered it.
  The attempt's recorded trigger is the retry, and the trigger its executor is given is the failed attempt's when that was put back.
  Standing Work arms no retry unless its executor says when to try again, and queued input would start one, so without that its input is kept with the failure for an operator's retry.
  A turn whose time limit passes during its launch puts its input back too.
- **Renewal by input.**
  Once automatic retries are spent, by running out or by a permanent failure, nothing is due to start the Work again.
  Input accepted after the failure whose route asks for it (`RouteDecision.Renew`) gives a fresh budget and starts the next attempt.
  The route decides which input that is: a message from someone it lets start the Work, and not automated news, which would restart Work that fails every time.
  Renewal never shortens a backoff, and a hold, an operator's cancellation or a causal refusal still keeps the Work back.
- **Manual retry.**
  An accepted `core.retry.requested` Event can clear a backoff or exhaustion, cancel the old timer and request the next attempt.
  A duplicate or stale retry Event can't clear a later failure's backoff.
  The claim is still subject to capacity, binding and resource checks.
- **Terminal on exhaustion.**
  An explicit policy can fail the Work, and trying again then needs a successor.

**The runtime's own controls.**
`core.retry.due`, `core.retry.requested`, `core.manual.retry`, `core.capacity.due`, `core.limit.due`, `core.outage.due` and `core.execution.timeout` are accepted in one transaction and applied in another.
In between, one exists only as an accepted, unrouted Event, and the daemon may stop there.
So only the scheduler settles them.
Routing passes them over, whoever routes and whenever: they are never offered to a route, marked `unmatched` or joined to a Wait's context, and an attempt's result doesn't wait for one.
The scheduler applies every one still unrouted, whichever daemon accepted it.
A manual retry that finds an attempt already live or parked has what it asked for, and is settled as stale.

**Cancellation.**
Cancelling commits the cancellation of active, pending and parked attempts, Waits, timers and queue eligibility before the Work becomes terminal.
Tokens lose authority at that commit.
Interrupt and cleanup come afterwards and can't restore it.
Each race has one answer:

- **Retry, then cancel.**
  The accepted due Event stays as history, and its eligibility and attempt are removed or cancelled.
- **Cancel, then retry.**
  Processing the due Event can't arm or claim anything.
- **Recovery, then cancel.**
  The new epoch is fenced too.
- **Completion, then cancel.**
  The completed record stays.
  Cancellation never rewrites terminal Work.

The order is that of trusted transaction admission time and revisions, whatever the timing of messages between processes.

## Budgets

Retry bounds failures, and budgets bound everything else Work consumes.
The host checks them where it admits a turn, so no prompt or playbook is relied on.

- Each executor reports its usage in named units on its result (`usd`, `tokens`, `minutes` or its own).
  Core counts `turns` and `attempts` itself.
  [B11](../active-time-budget/) later added active time to what it counts.
  It adds the amounts up per Work, per Scope and across every Scope, over the Work's life or a UTC day or week, and never decides what counts as a cost.
- No turn starts once a ledger has reached its limit.
  The Work is held with the reason and stays nonterminal, with input queueing, until an operator releases the hold (one more turn) or raises the limit.
- Crossing a warning threshold or a limit accepts a root `core.budget.warning` or `core.budget.exceeded` Event in the Scope.
  Routes can act on it, and it never becomes the Work's input.

[Execution scheduling](../execution-scheduling/#budgets) has the details.

## Causal bounds and rejection evidence

**Who may start a chain.**
Only trusted external ingress, an independently configured schedule and an operator create roots.
Executors, activity derived from routes, extension operations, subscription aliases, child creation and timers an executor creates **must** have trusted causal ancestry.
Core takes the immediate parent from the accepted trigger or authority.
A client can't select a root, cut ancestry through a child, invent a missing parent or emit a privileged core family.
Creating a child and its `core.work.created` Event are atomic.
A timer an execution arms inherits its arming trigger even if it fires days later, and a recurrence an execution creates stays on its original chain.
Recovery and resume keep the root.
A wake on independent external input is charged to that input's root instead ([timers and waits](../timers-waits/#resume-and-continuation)).

**The limits.**
A root has depth 0.
The defaults are a maximum derived depth of **32** and **128 new derived Events per root per fixed UTC minute** (`floor(trusted Unix seconds / 60)`).

- At the cap the next new Event is refused.
  The next minute restores the rate, and never resets depth.
- Siblings, aliases to other Scopes, child Work, built-in Events and timers share the root's budget.
- The fixed window permits up to twice the minute's allowance across a boundary.
  It is deliberately no promise of a rolling window.
- Configuration accepts only positive, bounded limits ([B05 settings](../config-management/#version-1-schema-and-inheritance)), and a child can't raise the limits pinned for its root.

**Charging.**

- Deduplication comes before charging.
  Counters, the accepted Event and its child, route or timer effects commit atomically, and a refusal rolls all the effects back.
- Root, depth and counts are stored or rebuilt from kept ancestry, because counters held only in memory would not survive a restart.
  Compaction must keep enough of them to enforce the pinned limits.
- The limits are checked at **every derived acceptance**, a timer's firing and an extension's translated emission included, and not only when an execution emits.
  An extension that reports on its own reports is stopped without its cooperation.
  Arming a timer need not spend budget before it fires, but can't discard ancestry.
- What a clock produces (a Wait's timeout, the wake it brings, an automatic retry) takes its parent's depth and not one more, so only the per-minute budget bounds it.
- A one-shot timer over that budget is put off to the next minute.
  Any other firing over a limit records the rejection and is disabled.
  There is no tight retry loop, no wake without an Event, and no Work left with nothing to wake it: what can't be tried again holds the Work.
- Cancellation and lease fencing must work without needing another derived Event.

**Evidence of a refusal.**
A refused derived input leaves a durable, redacted diagnostic keyed by the attempted delivery and parent.
It gives the reason, root, depth, budget and the relevant Work, Execution and trace, without payloads or secrets.
It is not routed as an Event and spends nothing from the chain.
A call from an execution fails explicitly, and a timer or route stops the refused branch, while independent roots continue.
A crash between the refusal and its diagnostic must be recoverable through the durable intent or timer it came from.

## Generic inject acknowledgement

This section settles how an executor acknowledges injected input, and how completion races with injection.

- **`Inject` has three answers.**
  - `nil` means accepted for delivery, never consumed.
  - `extension.ErrNotAccepting` means definitely not delivered: the process finished, was adopted without an input channel, or isn't held by this executor instance.
    Core records `not_accepting` and stops dispatching the intent.
    The input never left the Work's pending input, so the next attempt or wake presents it.
    This neither infers `queue` nor drops anything.
  - Any other error is ambiguous.
    The same intent and Event identity are retried, or the configured error fallback applies ([active policies](#active-event-policies-and-acknowledgements)).
    An executor given one Event twice must not report it consumed twice.
- **One proof serves every outcome.**
  `Result.ConsumedInputs` names the injected Events the process took in, and is applied atomically with a completed, handoff, waiting or failed result.
  Core consumes an input only when it holds an inject intent for that execution (any lease epoch) whose dispatch was attempted, its status is neither `not_accepting` nor already `consumed`, and the input is still pending.
  Anything else is ignored, so the proof grants no authority.
  The intent becomes `consumed`.
- **Completion races.**
  - **A proof while the dispatch acknowledgement is in flight** still consumes.
    The late acknowledgement keeps `consumed`, and replay is a no-op.
  - **An injection accepted too late to be taken in** has no proof, stays pending, and starts the next attempt or is the next wake's input.
    This is the explicit repeat presentation.
  - **Input that arrives after the turn declared** a wait or an outcome is not injected, because the toolbelt refuses the turn's every call by then and it couldn't act on it.
    The intent goes `stale` (`target_declared_input_retained`) and the input stays pending: it wakes the Wait it matches, or starts the next attempt.
  - **An injection dispatched before the declaration and taken in after it** isn't consumed either.
    As the turn declares, the host asks the executor what it has taken in so far (`extension.IntakeExecutor`, bounded to 5 seconds) and records the answer with the declaration in one transaction.
    Whatever the answer names came first, by the order the host did things in and without comparing clocks.
    A turn that declared consumes only that input.
    The rest stays pending (`not_shown_taken_in_before_declaration_input_retained`), as does all of it when the executor doesn't answer: presenting input twice is recoverable and losing it is not.
  - **Completion before any dispatch** leaves the input pending.
    The old intent then goes `stale` and never targets the next attempt.
- **Waits.**
  A waiting result's proof is applied before the registration scan, and the wake scan skips input the Work has already consumed.
  So a parked turn is never woken by, or handed again, what it took in before it declared the wait.
  The next new message wakes it, and only that message is the input.
- **Failures.**
  A failed attempt's proved injections are consumed, so a retry doesn't see them again.
  Unproved ones remain for it.
  The same holds for the input the attempt was started with (`RunRequest.Inputs`): an executor names what the turn took in and the Work's next attempt will still have, and core gives the retry the rest.
  One that can't tell, that failed before its turn was given anything, or that starts each attempt afresh names none of it.
- **Resume, the next attempt and tokens** follow the wait rules above.
  The old token is refused after a resume, and the executor replaces any credential file before acknowledging.
  A binding without resume ends its waiting attempt and starts the next with the winner and the accumulated context (`RunRequest.Inputs`).
  No service-specific runtime code is involved.

`conformance.CheckInjectExecutor` checks an executor against these rules, and `conformance.CheckRetryInput` that a failed attempt loses no input.

## Pending-job coalescing and standing Work

One pending rerun is permitted while a job runs.
A delivery takes the place of a waiting timer request, and the newest delivery takes the place of older ones.

- **No core coalesce option.**
  The queue stays lossless and ordered, and `coalesce` remains a validation error.
  One pending run follows from the rules above: a job is one Work, with one nonterminal attempt that takes every pending input.
  So any number of triggers accepted while it runs become exactly one next run, and every trigger stays in that attempt's history.
- **The extension selects the trigger.**
  It can register a pure function for its Work kind that picks which input of the batch triggers the attempt.
  An answer out of range selects the first.
  A wake's winner always takes precedence.
  The schedule extension picks the newest delivery, else the earliest request.
- **Standing Work** outlives its attempts.
  A completed attempt leaves it ready and idle.
  A failed attempt arms no automatic retry, because its next routed input is its next attempt.
  Only cancellation makes it terminal, and later input is then `terminal` as for any Work.
- **Run-once Work** does all its work in one attempt, and nothing arrives to continue a turn it hands back.
  So a handoff settles as completed: the Work completes when it has no pending input or, if it is also standing, waits idle for its next one.
- **A handler sees its route's config** (`extension.RouteInput.Route`), so one handler can serve several routes deterministically.
- **Busy jobs.**
  Leaving out deliveries while a job is busy is a `drop` route selected by trigger kind.
  Retrying a `busy` status is an executor's retry hint, which standing Work honours while its failure budget stays off.
  Job runs are announced as `schedule.run.*` Events for `job:` waits ([scheduled jobs](../schedule-extension/)).

## Cited causation

A translated emission (`extension.EmitPlan`) may cite a cause (`EmitPlan.Cause`) other than the attempt's trigger.
A fix requested by the daily triage needs this: it must trace back to the report it fixes, while the triage's own trigger is a timer.
Breaking loops stays a property of the core that needs no extension's cooperation:

- **Eligible causes.**
  An accepted Event in the emitting Work's Scope whose correlation key lies in the registration's own source namespace.
  Citing the trigger is the default.
  Any other Event, a missing one included, is refused before anything commits.
- **Chain position.**
  The new Event's cause and root are the cited cause and its root.
  Its depth is `max(depth(cause), depth(trigger)) + 1`, checked against the stricter of the two roots' `causal_max_depth`.
  Every emission is still deeper than the attempt's trigger, so any cycle of execution and emission grows in depth and stops at the limit, whatever it cites.
- **Budgets.**
  The Event is charged to the minute's budget of both the cause's root and the trigger's root, and refused when either is full.
  A burst can't spread across cited chains to escape the trigger's.
- **Evidence.**
  A refusal writes the same durable diagnostic (`depth_limit` or `rate_limit`, with the cited parent).
