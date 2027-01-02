---
title: "Durable acceptance and reconciliation"
description: "What Open Conduit guarantees when it accepts, deduplicates and reconciles external input as durable Events."
---

Ingress is how external input becomes accepted Events.
It implements the acceptance parts of [B02](../domain-storage/), [B03](../extensions/) and [B04](../runtime-semantics/).
Accepting an Event never starts an executor or changes Work: accepted input waits, unrouted, for the [router](../routing-lifecycle/).

## One acceptance boundary

Every push, reconcile page, timer firing and toolbelt emission is accepted the same way.

- **An acknowledged Event is durable.**
  Acceptance is acknowledged only after it commits.
  If the acknowledgement is lost, the same delivery sent again returns the original record and adds nothing.
- **A delivery is accepted once.**
  Its identity is its source and delivery ID.
  The same identity with different content is refused.
- **An Event's Scope is fixed at acceptance.**
  The Work, Execution, correlation and Scope an Event names must agree, and a key that no Work owns doesn't agree with a Work named beside it.
  An Event whose names disagree is refused, and one already in the store is routed as `failed` with the reason.
  One that belongs to no Scope stays visible for diagnosis.
  Neither holds up other Events.

**Webhook delivery IDs are not signed.**
GitHub, Linear and Bitbucket send the delivery ID in a header their signature doesn't cover, so someone who captured a signed delivery can send it again under a fresh ID.
The harm is small, because a webhook only says what changed: the extension reads the issue, PR or comment back from the provider, so a replay reports the current state.
Where the provider signs a timestamp, the extension also refuses old deliveries: more than five minutes for Slack and ten for Linear.
GitHub, Jira and Bitbucket sign no timestamp, so only the read-back limits their replays.
A generic [webhook](../webhook-extension/#sender-signatures) hook that checks signatures can declare a signed timestamp and its tolerance.

**Freshness is judged at receipt.**
A signed timestamp is compared with when the delivery was received, not with when it is handled.
Behind a [forwarder](../operator-setup/#behind-a-forwarder) that held the delivery while the daemon was down, that is when the forwarder first received it, which the host verifies.
The forwarder attests only that and its own delivery ID; the sender's signature is still the extension's to check.

## Registration, canonical identities and push

**One owner for each source.**
A source is a namespace, such as one repository or Slack workspace, and one configuration entry in one Scope owns it at a time.
Its checkpoint and history belong to the namespace, not to the entry's name:

- Renaming an entry, or moving it to another Scope, carries on where it left off.
  Events accepted before the move stay in the old Scope.
- Pointing an entry at another account starts that account afresh.
  The old account's checkpoint is kept for whichever entry next declares it.
- A name or a namespace that another active entry still declares is refused.
  Two entries that swap namespaces in one apply are therefore both refused: remove one, apply, then add it back.

**An item stays with its Work.**
Work never changes Scope, and it goes on owning its keys once it has finished.
A source moved to another Scope therefore still reads items whose Work is in the old one.
Each of those is left out of the new Scope, and the rest are accepted.

- An item gets Work in the new Scope once its source starts a new generation of it, such as a reopened issue.
- **Unfinished Work the source started in the old Scope is ended**, in the transaction that hands the source over.
  It would hear nothing more of its item, and its agent couldn't answer: the old Scope no longer has the entry it reads and writes through.
  The Work's history says why, and the GitHub, Linear, Jira and Slack entries say so on the issue, pull request or thread.
  To carry on in the new Scope, reopen the issue or start a new thread.
  Work left behind by a version that didn't end it is ended when the daemon next starts.
- **You are told before you apply.**
  `open-conduit config check` lists the Work an apply to this machine's daemon would end, whether or not it is running.
  `open-conduit config validate` gives it as `ends_work`, for whichever daemon you have selected, and `open-conduit config apply` prints it and carries on.
  So does `open-conduit config include apply`, and a restore given a start config.
  A daemon that replaces a stored config it can't validate with its config file, as `serve --adopt-config` asks, logs it first.
  Each entry's extension says which sources the entry reads.
  An installed extension whose manifest doesn't declare [`sources`](../extension-protocol/#what-validate-answers) can't say, so its Work isn't listed.
- **Work that only follows something of the moved source goes on, and is told.**
  A Slack thread whose agent opened a pull request is one, and so is Work that waits for a pull request there.
  It stops hearing about that item, so it gets a `core.work.source_unheard` Event in its own Scope, once.
  The Event ends a wait for the item and is otherwise the Work's next input, so its agent can tell whoever is waiting.
  A scheduled job only has it in its history, and gets no extra run.
  Before you apply, this Work is listed as well, as `unheard_work`.
  Doctor warns of it as `work_in_other_scope` once the item changes.
  Moving the entry back delivers what the Work missed.
- A source that can't be read again, such as a webhook, ends no Work when it moves.
  The Work it started is told in the same way: a later delivery on its key is refused, but its agent can finish what it has.
- A pushed Event that can't be read again is refused rather than left out, so its sender knows.
- A [scheduled job](../schedule-extension/) has one Work for good.
  Once it has run, it runs in another Scope only if its entry has a new `namespace` there.

**Nothing is lost silently.**
Every kind of Event a source declares is either recoverable by reading the provider again or states what can be lost.
A pushed batch is accepted whole or not at all, apart from items left to Work in another Scope.

**One identity across push and reconcile.**
Both must give a change the same identity, so a change seen twice is one Event.
Versions are equality tokens and never ordered counters.
A provider must therefore give repeated changes (A, then B, then A) different versions, and a release that changes an Event's payload must use new versions and delivery IDs ([schema evolution](../extension-protocol/#event-payload-schema-evolution)).
A late push adds an Event but never rewinds what a complete scan established.

**An Event says whether its item is new to the host.**
The first version accepted of an item, under one correlation key, is unmarked, and any other version is marked as revising it.
The mark doesn't say which is newer: a late webhook can bring the original after its edit.

## Transactional snapshot generations

Reconcile reads a source page by page, and compares the whole result with what was last known.

- **Changes are published together.**
  Pages are staged, and nothing is published until the last one is in.
  The changes are then checked, and published in the order of their items, with what is absent after them and the checkpoint last.
  A scan with many changes takes several transactions, so that other writes get their turn in between.
  A crash keeps the pages already committed, and publishing that it cuts short is carried on from there without reading the source again, so a comparison is never left half published.
- **One reader at a time.**
  A page is accepted only from the holder of the scan's lease, so a stale answer is discarded.
- **Absence needs a complete read.**
  An item is reported absent only when a scan read the whole source.
  Absence is an Event for routes to interpret; it changes no Work by itself.
- **A moving source still delivers.**
  If an item changes while the source is read, or the provider can't read one item, the scan publishes its changes, reports nothing absent and is tried again.
- **A stuck page costs one scan, not the source.**
  A page the host refuses five times in a row, or one the provider has failed for an hour, abandons the scan, and the next starts from the last complete checkpoint.

Reconciliation isn't a full history of the provider: it can't recover a transition the provider no longer exposes.

## Bounded scheduling and inspection

Each due source is read by a worker of its own, one page at a time, so a slow provider holds up no other source.
Due times are durable, and failures back off from five seconds up to the source's interval.
A provider can say when it will answer, because of a rate limit for example; the scan then keeps its progress and waits.

A scan is limited in items, pages and bytes.
One that outgrows a limit fails as `scan_over_limit`, names the limit, and starts again an interval later.
To fix it, narrow what the source's config entry watches.

`open-conduit doctor` reports a failing or lagging source and why ([doctor](../observability-history/#doctor)).
It shows a provider's own message only when the extension authored it, since those hold no secrets.
Any other error's text stays in the extension's log.
