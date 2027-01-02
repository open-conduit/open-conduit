---
title: "Observe extension"
description: "What Open Conduit guarantees when an executor reports items from an outside source: identity, de-duplication, trust and one Work for each thread."
---

The `observe` extension lets any executor report what it saw in an outside source, and turns each thread of that source into Work.
It suits a source Open Conduit has no extension for.
[Observed sources](../../workflows/observed-sources/) is the recipe.

## Three identities

| Identity | What it is | Who says so |
| --- | --- | --- |
| Source | The outside source, such as `slack-help` | The scope's `observe` entry |
| Item | The source's own ID for the item, and its revision | The executor, from the source |
| Reporter | The binding whose run recorded it | The host, never the caller |

**The reporter is never part of an item's identity.**
Two bindings reporting the same item of one source give one Event and one Work.
So an observer can be replaced, say an agent by a script, without starting threads again.

## Recording

An executor calls `observe.record {item, thread, text, revision?, source?}`.
`source` may be left out when the binding reports for only one (`source_required`).

- **A repeat adds nothing.**
  The same item and revision with the same thread and text answers `"duplicate": true` and spends no causal budget.
- **An edit needs a new revision.**
  The same item and revision with other content is refused `once_conflict`.
  Text isn't compared to spot an edit, because a change back to earlier text would then be lost.
- **Deletions aren't recorded.**
  An observer can't tell a deleted item from one it didn't see.

## Trust

- **The entry is the boundary.**
  A binding can record only for a source that lists it in `reporters`; otherwise it is refused `not_a_reporter`.
- **An item isn't a new causal root.**
  It derives from the run that saw it, and spends that run's per-minute budget ([runtime semantics](../runtime-semantics/)).
- **The text is untrusted.**
  It is stored on the Event and kept out of diagnostics and logs.

## Routing and Work

The `observe` route names one source.
A thread's first item starts `observe.thread` Work, and later items are that Work's input.
A thread key that other Work already owns is skipped.
Removing a source stops it at once, even for items recorded but not yet routed.

Between turns the thread's agent should wait for `observe.item.recorded`, with a timeout, for as long as the thread may continue.
Once the Work has finished, later items of the thread start nothing.

**The observer must skip the responder's own replies**, for example by a marker the responder adds.
If both use one account, the replies are read back as new items.
The causal limits can't stop that loop, because each read is a fresh run.

## Configuration

| Config | Fields |
| --- | --- |
| Entry (`type: observe`) | `sources`: `[{name, reporters}]`. A name is up to 64 lower case letters, digits, `.`, `_` and `-`. Each source lists at least one binding, and each must be one of the scope. The entry takes no secrets. |
| Route (`handler: observe`) | `source`: the source whose threads the route takes. |

Several entries in a scope may declare the same source, and their reporters are combined.
Without an entry in any enabled scope, `observe.record` isn't offered.
