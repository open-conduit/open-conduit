---
title: "Primitive and storage contract"
description: "Decision B02: the public records for the five primitives and the transactional guarantees every storage backend keeps."
---

This page records decision B02: the public records for the five primitives, and the contract every storage backend keeps.
It also covers how an operator chooses, shares and moves between backends.
The records are the Go types in [`domain`](https://github.com/open-conduit/open-conduit/blob/main/domain/types.go), and the contract is [`storage`](https://github.com/open-conduit/open-conduit/blob/main/storage/storage.go), whose comments define each call.
Routing, waits, retry and causation sit above this boundary, in [B04](../runtime-semantics/).

## Records and identity

There are five primitives: Work, Event, Execution, Timer/Wait and Scope.
IDs, revisions, bindings, outcomes, leases, matches and artifact references are supporting values and not further primitives.

- **IDs.**
  An ID is an opaque, nonempty string the caller allocates before the transaction.
  Work and Execution IDs are never reused.
- **Revisions and timestamps belong to the backend.**
  A write names the exact revision it replaces, or zero to create the record if it is absent.
  Revisions and timestamps a caller supplies carry no authority, and returned values are detached copies.
- **Work changes are stamped in order.**
  A Work's update time is never earlier than one already committed, even if the clock steps back, so a reader that follows changes by time misses none.
- **The core doesn't read domain content.**
  Work kinds and Event types are opaque dotted names.
  A payload is valid JSON under a namespaced schema identifier, and may be absent.
  How payload schemas change is defined in [the extension protocol](../extension-protocol/#event-payload-schema-evolution).
- **A correlation key has one owner.**
  A key is a source and an external ID, and the source names the external account or resource and not just the service.
  At most one Work owns a key, across Scopes and after the Work has finished.
  Work can add keys but never remove or transfer them, and a conflicting create or attach changes nothing.
  Correlation is not Event identity, and a [dependency](../runtime-semantics/#wait-registration-observation-and-exactly-one-wake) never takes another Work's key.
- **Work's kind, Scope and parent are fixed when it is created.**
  The parent must already exist, so parent links can't form a cycle.
- **Finished Work keeps its keys.**
  A replayed Event therefore can't create a second objective under an old key.
  Reopening external work needs an explicit extension policy and [successor Work](../runtime-semantics/#routing-and-ownership) with an identity and keys of its own.
- **An Event's envelope never changes.**
  A second delivery with the same source and delivery ID returns the stored Event, whatever other ID or correlation the retry uses.
  An Event ID already used by another delivery conflicts.
  Different deliveries that share a correlation key are all kept.
  A derived Event names a cause that already exists, so causation can't dangle or form a cycle.
- **Only the host says who caused an Event.**
  It records an actor, and the client that acted for them, on Events from operators and actions, and drops both from any other source.
  An Event may also carry a valid W3C `traceparent` from any source, since that grants nothing.
  An invalid one is dropped.
  Only the runtime marks an Event as [revising an item](../event-ingress/#registration-canonical-identities-and-push) already seen.
- **An Event's Scope is recorded once, when the runtime accepts it.**
  Recording the same Scope again changes nothing, and another Scope conflicts.
  An empty one is invalid.
  The Scope survives routing and comes back on a duplicate delivery.
- **An Execution keeps every artifact it published.**
  When a later turn's result replaces the artifacts of an earlier one, the earlier ones stay on the record, so collection, backup and retention still see them.
- **An attempt's executor is recorded once.**
  Storage keeps the latest attempt's executor on its Work, and ignores a writer's value for it.
- **Work's source doesn't change during its life.**
  It is the source of the first key that isn't the one naming the Work itself, and otherwise the Work's kind.
- **A Scope needs no workspace.**
  It holds a parent, routes, bindings, opaque config and secret references.
  Its parent must exist, and updates can't form a cycle.
  Inheritance, reload and secret resolution belong to [B05](../config-management/), and route order and binding lookup to [B04](../runtime-semantics/).
  Bindings state mechanical requirements only, and never claim an executor is suited to a task.

## Work and Execution lifecycle

Work that hasn't finished can be updated without changing state, and the update still checks and advances the revision.
Finished records are immutable, except that a finished attempt can take the artifacts of the turn it was stopped during, once that turn's process has written them.
That applies whatever state its Work is in.
It adds references and changes no state or outcome, and offering the same references again changes nothing.

| From Work state | Allowed next states |
| --- | --- |
| ready | running, completed, failed, cancelled |
| running | ready, waiting, completed, failed, cancelled |
| waiting | ready, running, failed, cancelled |
| completed / failed / cancelled | none |

Ready Work completes without another attempt only when its last attempt completed it while input was still unrouted, and none of that input turned out to be for it ([outcomes](../execution-scheduling/#outcomes-handoff-and-retry)).

| From Execution state | Allowed next states |
| --- | --- |
| pending | running (by a claim only), cancelled |
| running | parked, completed, failed, waiting, handoff, cancelled |
| parked | running (by a claim only), failed, cancelled |
| completed / failed / waiting / handoff / cancelled | none |

- **Outcomes match states.**
  The outcomes are completed, failed, waiting and handoff, and each needs the matching state.
  A pending, running or cancelled Execution has no outcome.
- **Attempts are numbered from 1 with no gaps**, and one Work has at most one unfinished attempt.
- **Waiting releases authority.**
  An executor that can resume, which is checked when its binding is validated, parks its attempt with a waiting outcome.
  For any other, waiting ends the attempt.
  A wake is an accepted Event: it resumes a parked attempt through a new claim, or creates the next attempt.
- **A failed attempt doesn't fail its Work.**
  The Work returns to ready with a backoff timer while automatic retries remain.
  When they run out, the default leaves the Work unfinished so an operator can ask for another attempt, and an explicit policy may fail it instead.
  The runtime commits that choice with the failed attempt and the routing progress in one transaction.
  Which attempts are retried, and when, is [runtime policy](../runtime-semantics/#lease-recovery-retry-and-cancellation).
- **Work that has explicitly failed is not reopened.**
  It needs successor Work, under a distinct key.
- **Handoff ends an attempt and not the Work**, which returns to ready under policy.
  Continuity data stays in the executor's own KV namespace or in opaque outcomes.
- **Cancellation takes authority away at once.**
  One transaction cancels the attempt, its waits and its timers, and then the Work.
  Any process is interrupted after that commit, and a late completion can't reverse it.
- **Every kind of executor uses the same record**, with the same trace, outcome and artifact references.
  A resumed attempt keeps its original start time, and has no finish time until it ends.

## Transactions and checkpoints

A transaction is the only way to change coordination state.

- **All or nothing, and durable.**
  Transactions are serializable, and one is acknowledged only after its commit is durable.
  An error, a panic or a cancellation before the commit leaves no writes.
  A callback must return the errors its operations give it.
- **Nothing external happens inside one.**
  A callback makes only short local computations: no network call, external write or executor launch.
  A rollback can't undo an effect on another service.
  A transaction must not outlive its callback, be nested or be shared between goroutines.
- **One transaction can cover everything that belongs together**: accepting an Event, creating or updating Work, routing progress, claims, waits, timers and KV.

### Conflicts and retries

Two refusals mean different things.
`ErrConflict` is a clash over records, such as a stale revision or a key another Work owns, and running the same logic again can't cure it.
A lease renewal refused that way ends the attempt's hold.
`ErrTransient` says nothing about the records: the transaction lost to another or couldn't take a lock in time.
A backend returns it only when nothing committed, so one that can't tell whether a commit took effect must return something else.

The backend runs a callback once.
Retrying is the host's: it wraps the store in `storage.Retry`, which runs a transient failure again, up to five times in all by default.
A callback may therefore run more than once.
It must set what it hands back and never accumulate into it, and decide any later effect from its last run alone.
`make test-rerun` finds a callback that breaks this.
The SDK's store for extensions works the same way: a commit refused because a key it read has changed applies nothing and can be run again.
A lease renewal that fails with `ErrTransient` is tried again at the next tick and is never taken as a lost lease.

### Acceptance and processing

1. **Acceptance.**
   An Event is committed before it is acknowledged or routed.
2. **Processing.**
   A later transaction commits the effects of routing together with the Event's routed mark.
   Repeating the same mark is harmless, and changing it conflicts.
   Dropped and unmatched Events keep their disposition for audit.

A crash after acceptance leaves an unrouted Event to route again.
A crash during processing leaves every effect or none.

**Sequences become visible in order.**
A reader that sees sequence *n* already sees every Event below *n* that will ever commit, so a cursor or a Wait's boundary never skips one.
There can be gaps.
A backend that allocates sequences before commit must hold readers back until every lower allocation has settled.

The sequence orders replay and doesn't serialise routing.
Work receives its own input in acceptance order, and independent Work doesn't wait for it ([ordering](../runtime-semantics/#routing-and-ownership)).

### Reads

- **A snapshot read waits for no writer.**
  A backend may offer reads of committed state outside transactions.
  They refuse every write, run beside an open transaction and never see its changes.
  Management reads use them, so an operator's view never queues behind the runtime on a backend that has them.
- **Recovery needs no private index.**
  Every Scope, Work, attempt, timer and wait can be listed, in ID order, and Events in sequence order.
- **Cost follows what is asked for.**
  Reads of live Work, unrouted input and one Work's Events don't scale with retained history.
  A backend may add indexes and pagination without weakening these guarantees.
  Every read returns the backend's errors.
- **An idle host doesn't poll the store.**
  A backend may say when its state has changed, and must then cover every commit made while its process holds the state.
  It may wake a reader for nothing, but never for a read, a rollback or the instance lease's own renewal.
  Without it the host reads on every pass.

## Lease authority and recovery

- **Time is the runtime's.**
  Each transaction uses one trusted time, which executors can't supply.
  It is fixed when the transaction is admitted, and the runtime supplies a UTC clock that never decreases.
  A backend must keep that order of admission and commit under competing connections.
  A lease has already expired at the instant it names.
- **A claim gives one owner authority.**
  It moves the Work and the attempt to running, and gives the attempt a strictly higher epoch.
  A live lease refuses another claim.
  A released or expired one lets the same attempt be claimed again, even by the same owner, under a higher epoch.
- **A claim doesn't prove an old process has stopped or can be adopted.**
  The runtime and the executor decide that ([executor lifecycle](../extensions/#executor-lifecycle-and-continuity), [recovery](../runtime-semantics/#lease-recovery-retry-and-cancellation)).
  Storage never reads session or process metadata.
- **Every executor's write is fenced.**
  Before anything can change, the store checks that the Work is unfinished, the attempt is running, the owner and epoch match and the lease hasn't expired.
  This covers context, emissions, outcomes, timers and KV.
  Updating an Execution can't change its epoch, owner or expiry.
- **Renewing and releasing need the same authority.**
  Renewing never shortens a lease or revives an expired one.
  Releasing, parking or finishing clears the owner and expiry and keeps the epoch.
- **A write that names no lease is the trusted control plane's.**
  It is never the default for an executor's toolbelt.
  Token and Scope authorisation is a layer above ([toolbelt](../extensions/#toolbelt-authority-and-registration), [B05](../config-management/)).

## Timers, waits, reconciliation and KV

**Timers.**
A timer holds a time and an Event template.
Firing it accepts the Event and removes or rearms the timer in one transaction.
A rearmed timer keeps its ID, fires later than before and has a new Event identity; its next time may already be overdue.
The Event's occurrence time is the time the timer was due, and its receipt time is the trusted clock's.
Firing early or with an old revision fails, and deleting a timer requires its current revision.
Revisions keep rising even when a timer is deleted and its ID is used again, so an old fire request can't act on the replacement.
Compacting what records those revisions must keep that guarantee.
A template can't reuse the identity of an Event already accepted.
Recurrence belongs to extensions, and firing due timers to the runtime ([timers and waits](../timers-waits/)).

**Waits.**
Registering a Wait joins the transaction that parks or ends the attempt, releases its authority and marks the Work waiting.
A Wait's keys belong to its Work, and its timeout timer must exist when it is registered.
What it matches, its boundary, timeout, description and owner are then fixed.
It changes state once, to woken by an existing Event or to cancelled.
Until then only its progress line can change, and only if it has an owner.
The waking transaction records the winning Event, consumes the timeout and updates the Work and the attempt together.
[B04](../runtime-semantics/#wait-registration-observation-and-exactly-one-wake) defines matching, races and ties.
A finished Wait stays inspectable.

**KV.**
Entries live under a nonempty namespace and key, and deleting an absent key is safe.
Keys compare and sort as bytes, so no character in a prefix is a wildcard and case never folds.
KV is for coordination: continuity, observations, cursors and small extension state.
Logs, indexes and artifact bytes don't belong there, and an external store is an explicit extension connection.

**Reconciliation.**
Observations and cursors commit with the Events they led to.
So does a recurrence's cursor, which can't be committed without its Event.
A page's cursor advances only once its changes are durably accepted, and only a complete snapshot shows that something is absent ([B03](../extensions/#ingress-identity-observations-and-recovery)).

## Identifier and payload limits

Every backend refuses the same input with `ErrInvalid`, before it reaches the database, so the transaction can carry on.

- **Identifiers and KV namespaces are UTF-8 with no NUL byte.**
  A read by any other text finds nothing.
  Names, display text, descriptions, payloads, audit records and KV keys and values may hold any byte.
- **An identifier or a KV key is at most 1,024 bytes**, and a Work ID at most 896, because the runtime adds to it to make other IDs.
- **A payload nests at most 512 arrays and objects.**

These come from what the narrowest backend can index and parse.
The management API and webhook routes answer such input with 422, so the sender doesn't retry it.
An attempt whose result is nested too deeply ends as failed and says so.
A stored record that already exceeds a limit stays usable: it can still be updated, finished or cancelled.

## Audit ledger

Audit records commit in the caller's transaction.
Storage numbers them from 1 with no gaps, stamps them with the transaction's time, and chains each to the hash of the one before.
A writer's own values for those fields are ignored, and records are never changed or removed.
A record with no action or no outcome is refused.
An extension reads the ledger through the management API and can't write to it.
[Observability and history](../observability-history/#audit-ledger) lists what the host records.

## Retired Events

An Event can leave the live log once it has been routed.
A tombstone stays behind: its envelope and routing, without the payload.

- **Its identity stays taken.**
  A redelivery is still a duplicate, and other records can still cite the Event.
- **Lists skip it**, as a gap in the sequence, and the latest sequence never goes back.
- **Its routing and Scope stay fixed.**
- **Tombstones can be listed in sequence order**, so a backup can prove the archive holds what each stands for.
- **Extensions see it marked `retired`**, so a released payload can be told from an empty one.

## Event archive

The archive holds the whole records of retired Events, so the live database can stay small without losing history.

**Archiving is off by default.**
Turn it on with `settings.archive_finished_days`, which moves the Events of Work that finished that long ago.
`settings.archive_unmatched_days` is the age for Events that opened no Work, and defaults to the same value.
It is the operator's choice, so an upgrade never moves history out by itself.

**Nothing is lost on the way.**
An Event is durable in the archive before it leaves the live log, so a crash leaves it in one or both, and the next pass finishes the job.
A record that conflicts with the archive's copy stays live and is counted, and doesn't hold up the others.

**Events the system may still need stay live:**

- those an operator can still route again (`failed` or `skipped`);
- operator controls and actions, a Work's creation Event and once-only emissions, because a repeat is compared with or answered from them;
- those of unfinished Work and its attempts;
- those an active Wait or dependency has yet to scan;
- those whose Scope isn't recorded, since recording a scope later would change the record the archive holds.

**Reads cross both.**
The management API and extensions' state reads page the live log and the archive as one.
A failed archive read is an error and never a silent gap.
If the archive has no record of a retired Event, the read answers with its tombstone, marked retired.
A tombstone's recorded scope stands over the archived copy's, because authority is decided on it.
An Event in both is answered once, and a sequence that disagrees is an error.
The runtime decides from the live log alone, so no write waits on the archive.
A dependency that asks about the past reads the archive too.
It is registered first, which keeps every Event it has yet to scan in the live log.
If it can't read the archive, it stops where it is and asks again.

**What an archive must do.**

- A stored batch is durable when the call returns.
- Storing a record it already holds changes nothing, and records are compared by value and not by their encoding.
- A different record under an ID or sequence it holds is refused with `ErrConflict`, and a tombstone or an unrouted Event with `ErrInvalid`.
  Neither stores any of the batch.
- Reads are in sequence order, however the archive is divided.

**On shared state the archive must be shared too.**
Otherwise a successor on another host couldn't read what was archived, so nothing is archived, Events stay in the database, and `doctor` reports `archive_off_on_shared_state`.
The PostgreSQL archive is shared, and the built-in one is not.
An archive that doesn't say counts as not shared.

`doctor`'s `event_archive` check says how many Events have moved and why others stayed, and each pass emits `events.archived`.

There are two built-in archives:

- `sqlite`, the default, keeps a private file for each month under `archive/` in the state directory.
- `postgres` keeps one table in a schema of its own.
  It refuses a schema that holds anything else, and the state refuses an archive's:

```json
{"backend": "postgres", "location": "postgres://oc@db.example:5432/conduit?search_path=oc",
 "archive": {"backend": "postgres", "location": "postgres://oc@db.example:5432/conduit?search_path=oc_archive"}}
```

### Compaction

Archiving frees space inside the SQLite file, which SQLite reuses before the file grows.
While `settings.archive_finished_days` is set, each retention pass also returns up to 64 MiB to the disk, and keeps the larger of 16 MiB and 5% of the file free for reuse.

A database created before this was possible must be rewritten once.
That happens at a daemon start, before any package runs, when at least 64 MiB and a quarter of the file are free.
It holds up every write and needs room for a copy.
The attempt is recorded first.
If it fails or the process dies during it, the start goes on, `doctor` shows the cause under `event_archive`, and no start tries again for seven days.
Watch for `database.compacted` and `database.compaction_failed` in telemetry.

Compaction runs outside a transaction, so the [instance lease](#instance-lease)'s epoch check doesn't cover it, and `Compactor` methods must change no record.
On a shared location the holder proves its tenure immediately before each `Reclaim`, and a superseded one stops without touching the file.
A holder paused just after that proof can still move free pages, which changes no record.

On shared state the rewrite is never attempted, because it would stop the holder renewing its lease and hand healthy state to a standby.
`doctor` reports `rebuild_not_attempted_on_shared_state`, and the free space stays in the file for reuse.

## Artifacts and local state compatibility

### Artifacts

Artifacts are stored apart from the coordination transaction.

- **Publish first, then attach.**
  Content is published whole and then referenced from an Execution in a transaction.
  A crash between the two leaves an orphan, which is collected once it is old enough.
- **Every publication gets a new ID**, even for identical bytes, because content is released by ID.
- **A reference carries its own check**: the size, media type and SHA-256.
  Opening content with a reference that doesn't match is refused, and a reader that reaches the end of changed content gets `ErrCorrupt`.
  Deleting is refused in the same way, and deleting absent content is safe.
  References recorded before digests existed have none, and a store must still open them.
- **Failed or partial content is never readable.**
  Closing a writer without a commit aborts it, and a second commit or a write after closing is an error.
  A failed or ambiguous publication returns no usable reference.
  A backend clears up an unfinished write that a dead process left, and never lists it.
  A crash while streaming may lose what wasn't committed, so a log that can't lose much publishes in chunks.
- **An import publishes exactly the reference it was given, or nothing.**
  An ID already there is refused.
- **Nothing depends on a lock within one process.**
  A backend may let several hosts open one location or refuse a second owner, and collection and backup work over either.
- **A reference grants no authority to change Work.**
- **Lost content doesn't invalidate history.**
  It is reported as an artifact error.
- **Content goes only when nothing needs it.**
  Retention deletes content only after policy has released its references or recorded that they expired.
  Two attempts may hold one reference, so every holder must have expired.
  Run metadata stays, and content still being written is never deleted.

A backend must state what it flushes, and whether a power failure can lose a recent publication ([the file store's guarantees](../sqlite-artifacts/#artifact-publication-and-integrity)).

### Versions and upgrades

The stored state has a schema version, recorded when it is created and separate from the Go API, and a record format.
Every backend reports the versions its state is at.

- **An older binary refuses newer state and changes nothing.**
  Records are rewritten whole, so it would otherwise drop the fields it doesn't know.
  `state check` reports `records_newer`.
- **Any change to a stored field raises the record format.**
- **Schema upgrades are explicit, ordered and transactional.**
  There is no automatic downgrade and no destructive reset.
  Each needs tests that open state from before it.
- **Going back a release means restoring a bundle** from before the upgrade, which the daemon [takes by itself](../recovery/#the-bundle-taken-before-an-upgrade).

### Backup and restore

A backup is a snapshot the backend takes and the artifacts it refers to, held from retention before the snapshot is taken, checked, and then published with a manifest.
Copying live files is not a backup, and a partial backup is not a restore point.
Artifacts that retention has explicitly expired may be left out if the backup records it.
Any other missing content fails the backup.
A restore goes into stopped, isolated state, is validated, and fences every old lease before any executor can commit.
Never run both the old and the restored runtime as owners of one Scope.
[Backup bundles](../backup-bundles/) and [recovery](../recovery/) give the commands.

## Backend lifecycle

### Choosing a backend

`storage.json` in the state directory chooses where state lives.
It is there and not in the config file because the config is itself stored in the state, and because the offline commands have only the directory to go on.
Without the file, a directory uses SQLite, the file store and the built-in archive, all inside it.

```json
{"backend": "sqlite", "location": "/srv/open-conduit/conduit.db",
 "artifacts": {"backend": "files", "location": "/srv/open-conduit/artifacts"},
 "archive": {"backend": "sqlite", "location": "/srv/open-conduit/archive"}}
```

| Key | Built-in backends | Default |
| --- | --- | --- |
| `backend`, `location` | `sqlite`, `postgres` | `sqlite` at `<state>/conduit.db` |
| `artifacts` | `files`, or a provider's `command` | `files` at `<state>/artifacts` |
| `archive` | `sqlite`, `postgres` | `sqlite` at `<state>/archive` |

A location is in the backend's own terms and is passed through unread.
It must mean the same from every process, so a relative path is refused.

**Nothing falls back to a default.**
An unknown backend, an unknown field or a missing name stops the daemon and the commands that open that store, because a fallback would start empty state beside the real one.

**A named archive must hold the history.**
The daemon refuses to start on one that would cut off Events already archived: when the directory's own archive still holds Events, or the named one lacks the earliest Event the database has retired (other than one a replica restore recorded as lost).
Move the records into it, or remove the choice.

To move existing state, take a bundle and restore it with the new backend or location ([restoring a bundle](../backup-bundles/#restoring-a-bundle)).
The [PostgreSQL guide](/open-conduit/guides/postgres/#move-sqlite-state-onto-postgresql) has the steps for SQLite to PostgreSQL.

### Password sources

`password` says where a backend that connects to a server gets its password, and `archive` takes one of its own.
The source is asked each time a connection opens, so a short-lived or rotated password works with no restart.
It replaces any password in the environment.

```json
{"backend": "postgres", "location": "postgres://oc@db.example:5432/conduit?search_path=oc&sslmode=verify-full",
 "password": {"command": "/usr/local/bin/open-conduit",
              "args": ["extension-run", "aws", "rds-token", "--host", "db.example", "--port", "5432", "--user", "oc"]}}
```

- `command` is an absolute path, run with `args` and the daemon's environment.
  What it prints, less one trailing newline, is the password.
  It has 10 seconds and 64 KiB, and its standard error is discarded.
- `file` is an absolute path, read the same way on every connection.

Name exactly one.
A backend that takes no password refuses the setting.
Errors name the source and what went wrong, and never what it printed.

Storage opens before the config and packages do, so a config secret reference can't be a source.
The source is the operator's, so the policy's secret schemes don't limit it, and a bundle never carries one.
A command that asks the secrets manager can.
The example prints an [RDS IAM token](../aws-extension/#rds-iam-authentication-tokens) and needs no AWS CLI.

A restore to a new location takes that location's source from the command line, and never from the `storage.json` it replaces, because a password for one server must not be sent to another.

### Artifact providers

An artifact store can run as its own process, so S3 or any other store can be added without rebuilding Open Conduit:

```json
{"backend": "sqlite", "artifacts": {"backend": "s3", "command": "/usr/local/bin/oc-s3", "location": "s3://bucket/prefix"}}
```

`command` is an absolute path with optional `args`, `location` is required, and the name can't be a built-in backend's.
The daemon and each offline command that opens the store start the provider themselves.
It runs with the host's privileges and environment, so only the operator names one: a bundle never carries a command.
The host checks the size and digest of everything that crosses the boundary.
A provider that dies is started again on the next call, and only its open streams fail.
[The protocol](../artifact-providers/) can be implemented in any language, and the release includes an [S3-compatible store](../aws-extension/#s3-compatible-artifact-store).

### One installation per location

An artifact store and an archive each belong to one installation.
Two installations sharing one, through a copied `storage.json` for example, would delete each other's artifacts as orphans or mix their Events.

- The installation is a random ID kept in the coordination state, so a standby that takes over, or a restored bundle, is the same installation.
- The daemon claims the archive and then the artifact store before using either, and won't start if another installation has claimed one.
- A location inside a claimed one, or around it, is refused where locations can nest.
- A store too old to keep a claim is still used, with a warning.
- Opening a location changes nothing another installation could own, so a backend clears up after dead writers only once it has claimed the location.
- `doctor`'s `storage_ownership` check looks at both again on every run.
  With the daemon stopped, `doctor` and `state check` say which location was refused.

`backup restore` claims a named location before importing into it.
`--take-over-storage` replaces another installation's claim on that location, and never a nested one's.
A bundle from before installations had IDs claims nothing, and is refused any claimed location.
A restore that fails after claiming leaves its claim, which a retry of the same bundle passes.

### Writing a backend

A coordination backend is a Go package compiled into the binary.
It isn't an out-of-process provider, because every read in every transaction would then cost a round trip.
It registers itself by name when its package is imported, reaches the host only through the public contract, and keeps any third-party modules to itself.
The bundled backends have no other privileges.

The contract asks this of a backend's lifecycle:

- **Look without touching.**
  Checking for state, or inspecting it, creates and changes nothing.
- **Refuse newer state before changing anything**, so the newer binary or a restore can still use it.
- **Own what you open.**
  A second owner is refused with `ErrInUse`, in any process and through any state directory.
  A [shared location](#instance-lease) is the exception.
- **Snapshot consistently.**
  A snapshot is a complete, verified copy, and what a backup reads from it is exactly what it holds.
- **Restore only into an absent location**, with every Execution lease fenced and any instance's tenure ended before the state can be opened.
- **Fence open state on request.**
  That clears every Execution lease's owner and expiry and keeps its epoch.
  It is refused while an instance holds the state, so a superseded one can't use it against its successor.
- **State the recovery point, and only what the backend can see.**
  It says that the state can't be continuously copied, that it can but the backend can't see whether it is, or that the backend sees a copy, with its lag.
- **Check a snapshot without publishing it**, because a database on a server can't be taken back.
- **Preserve older state before raising it**, unchanged and under the same ownership.
- **Check the whole of the stored state on request**, beyond what opening it checks.

Optional interfaces add more, and are separate so that a new one breaks no existing backend:

| Interface | What it adds |
| --- | --- |
| `Viewer` | Reads that don't wait for writers |
| `CommitNotifier` | Lets an idle host wait for a change |
| `InstanceLeaser`, `PriorRaiser` | The instance lease, and an upgrade that can't miss a write. The lifecycle suite requires both |
| `SharedBackend` | Takeover by another host |
| `RecoveryStater` | The recovery point, which `doctor` reports as `recovery_point`. The lifecycle suite requires it |
| `CredentialBackend` | Password sources |
| `Compactor` | Giving free space back to the disk |
| `ReplicaRestorer` | [Restoring from a replica](../recovery/#restoring-from-a-replica) |
| `Dumper`, `Importer` | Converting state from and to other backends |

A conversion carries every record exactly as stored: revisions, timestamps, sequences with their gaps, tombstones, timer versions, audit hashes and every KV namespace.
Records come in dependency order, so none names a later one.
An import reads the whole stream before it writes, refuses any record it can't store as it stands, and publishes all or nothing at an absent location with old leases fenced.

**Prove it with the shared suites** in `conformance`: `RunStorage`, `RunLifecycle`, `RunArtifacts`, `RunEventArchive` and `RunConversion`.
They cover the contract and not a backend's own crash durability or competing connections, which need tests of its own.
Run the bundled backends' suites with `go test -race ./...`, and PostgreSQL's with `make test-postgres`, which starts a throwaway server.

### Instance lease

The instance lease keeps one active daemon over state that several hosts can reach.
The [PostgreSQL guide](/open-conduit/guides/postgres/) covers setting that up, and [recovery](../recovery/#taking-over-on-another-host) what a successor has and what is unproven.

- **Safety doesn't depend on a clock.**
  Each tenure has a strictly higher epoch, and every write names its own.
  The backend compares them inside the transaction, so a paused daemon that wakes after a takeover commits nothing.
  A write that names no holder while one is recorded is refused too.
  Reads are not fenced.
  A backend without the lease refuses a write that names a holder, and never ignores it.
- **Expiry only decides when a successor may acquire.**
  The backend judges it by its own clock, so a clock error can delay a takeover or start one early, and can't let two daemons commit.
- **A takeover fences every Execution lease**, because what proved those attempts went with the old host.
- **Renewing never shortens the lease, and releasing it lets a successor in without waiting.**
  A superseded holder is refused both.
- **A restart on the same host takes over at once**, superseding its earlier tenure, and keeps its attempts to adopt.
  A state directory copied to another host counts as a different owner.
- **A restore ends the tenure its snapshot recorded.**

The holder renews every 10 seconds on a 30-second lease.
Another daemon waits as a cold standby and asks every 5 seconds.
It starts no package, and only its [probe listener](../config-management/#probes) answers, as alive and `standby`.
A transient storage failure leaves it waiting, and is logged apart from a live holder.
A daemon that learns it was superseded stops, and from then on answers webhooks with 503, so it acknowledges nothing it can't persist.
An offline command that opens the state, such as `backup create` or `auth recover`, holds the lease while it runs, and refuses state another instance holds.

Shared state is refused if its backend has no lease.
SQLite is not shared: its one owner needs no lease, and a [replica](../recovery/#restoring-from-a-replica) is a recovery point that an operator promotes.

#### Upgrades wait for the holder

Raising the record format, creating a missing index, trigger or table, or dropping an index no longer wanted happens only when no instance holds a live lease, and ends an expired holder's tenure in the same transaction.
Otherwise a holder could go on writing records it doesn't expect.
An existing object is never replaced, so a changed definition needs a new name.
A newer standby therefore waits, and an older one can't take over upgraded state.
The bundle taken before the upgrade can't miss a write: the state is raised only if nothing has committed since, and otherwise a new bundle is taken.
A daemon restarted onto a newer binary after a crash waits out its own lease.

#### What a takeover carries

- **A drain** stays in force until `drain end`.
- **List cursors** keep working, because the key that signs them is in the store.
- **Artifacts** follow only if their store is shared.
  `doctor` warns `artifacts_on_this_host` for the default file store, and the daemon still starts.
- **The operator token.**
  The store holds only digests, so a successor whose token file is missing, or holds a credential a later takeover retired, issues itself an owner credential.
  That retires the one the previous takeover issued, and the records of the last ten retired this way are kept.
  Every other credential stays valid, so a client that must survive takeovers should use a named operator credential.
  A token file that is unreadable, or holds an expired or unknown credential or one an operator revoked, is left alone and logged, and `auth recover` replaces it.

**Config is never replaced from one host's file.**
A successor may only lack a package the others have.
A daemon that can't validate the stored generation doesn't serve, and changes nothing.
Install what it names, which means installing a package on the standbys before a config that uses it.
A package that is installed but refused is reported as refused and not as missing, because the fix is on this host.
To change the config for every host on purpose, [edit the stored one with no daemon running](../recovery/#a-stored-config-the-daemon-refuses), or replace it with this host's config file by starting with `serve --adopt-config GENERATION`.
The first is audited as `core.config.applied_offline` and the second as `core.config.adopted`.

**Policy is never lowered unnoticed.**
The policy file is on each host, so the holder records the digest of the policy it enforces.
A daemon with a different policy, or none, doesn't serve until it is started with `serve --accept-policy sha256:DIGEST` or `--accept-policy none`.
The flag names one policy, so it accepts no later change.
Adding a policy to state recorded as having none needs no flag, because it can only narrow what is allowed.
State that has run with no record, such as SQLite state that has just moved, needs the flag once.
Every change is audited as `core.policy.changed`.
A restore brings back the record its bundle holds.
This puts the authority limit before availability: a failover to a host without its policy waits until that host is fixed.

**Shared state is never swapped out of a directory.**
Another instance may be running on it, so an in-place restore needs an empty `--database-location`, and a replica restore is refused.

#### PostgreSQL

The shared backend is PostgreSQL, 13 or later, managed or self-run.
A transaction must read and then decide what to write, and check the lease's epoch, all in one serializable step.
PostgreSQL does that, every cloud offers it, and operators know how to back it up and replicate it.
The alternatives considered:

- **Distributed SQL that speaks PostgreSQL** survives losing a zone or region, but costs more, aborts more transactions and has compatibility gaps, for resilience one writer doesn't need.
  It could follow as a variant.
- **Replicated SQLite** fails on one point each: rqlite has no interactive transactions, LiteFS replicates after the commit and can't fence the old host, dqlite needs cgo and three nodes, and Turso is one vendor's service.
- **Key-value stores** would mean rebuilding every query, and etcd and DynamoDB cap the size of a transaction.
- **SQLite on a network filesystem** is refused, because its locking isn't reliable there.

A location names one schema in one database, and nothing that identifies it may come from the environment or a host's own files.
A location that holds a password is refused, because it is stored and shown.
The [guide](/open-conduit/guides/postgres/#point-each-host-at-the-database) lists the rules.

**Partitions.**
Writers commit one at a time, and expiry is judged by the server's clock.
The server ends any session idle in a transaction for 10 seconds, so a host cut off mid-write doesn't keep its lock from the successor.
A backup's read-only snapshot is exempt, and blocks no writer.
A holder that can still reach the server keeps the lease.

**Grants.**
A role that may create schemas needs `CREATE` on the database.
Otherwise create the state's schema and the archive's yourself, and grant the role `USAGE, CREATE` on each and `CONNECT` on the database.
A role with only `USAGE` is refused at the first open with `permission denied`.

**What a daemon costs the server.**
Locks and the lease are per schema, so many daemons can share a server.

| | Connections |
| --- | --- |
| Busy | At most `pool_max_conns` (8 by default, at least 2), and 4 more for a PostgreSQL archive |
| Idle holder | 1, which renews the lease |
| Idle archive | None |
| Standby | None between attempts, and 1 while it asks |
| Opening | 2 for a moment |

An unused connection closes after 30 seconds.
An idle holder runs nothing but its renewal until something is due.
[Performance](../performance/#daemons-sharing-one-postgresql-server) has measurements.

**Poolers.**
The store keeps settings and locks in its sessions, so it needs a server session for each connection.
Under transaction or statement pooling it could read and write another schema's tables, so each open checks and refuses such a pooler.

| Pooler | Result | Why |
| --- | --- | --- |
| PgBouncer, any mode, default settings | Refused | It refuses the `idle_in_transaction_session_timeout` startup parameter |
| PgBouncer, transaction or statement mode, that parameter in `ignore_startup_parameters` | Refused | Two connections share one server session |
| PgBouncer, session mode, that parameter ignored | Refused | The session doesn't have the store's idle limit |
| RDS Proxy | Refused while it multiplexes; works only while it pins every connection, which saves nothing | The store needs one session for each connection. Not tested against RDS Proxy itself |
| A session pooler that passes startup parameters through | Works | Each connection keeps a session of its own |

**Limits.**
How much a lost server costs is the server's own recovery point: nothing committed with a synchronous standby, and otherwise what its last backup or replica didn't have.
`doctor` reports what the server shows of it.
The integrity check doesn't see damage beneath the rows, such as a corrupt page or index, which data checksums or the `amcheck` extension find.
Checking a PostgreSQL bundle needs no server, and uses memory that grows with the number of rows and not their size.
