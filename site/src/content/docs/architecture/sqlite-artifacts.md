---
title: "SQLite coordination and file artifacts"
description: "What Open Conduit guarantees about coordination state in SQLite and immutable file artifacts."
---

Coordination state lives by default in a SQLite database, `conduit.db`, and large content lives in a separate file store, `artifacts/`, both under the state directory.
Both sit behind the [B02 storage contract](../domain-storage/), so either can be replaced ([storage backends](../domain-storage/#backend-lifecycle)).

## Coordination backend

**Durability.**
SQLite runs in WAL mode with `synchronous=FULL`, which are requirements and not tuning options.
A change is acknowledged only after its transaction commits, and an error, a panic or a cancellation before that rolls all of it back.
Record, lease, event, KV and timer changes made together share one transaction.

**Concurrency.**
One write runs at a time, in the order writers ask, and background work such as retention lets others go first for up to 15 seconds.
Reads use a committed snapshot, so they neither wait for the writer nor hold it up.
Checkpoints and backups run beside the writer for the same reason.
A write that can't get the lock within 5 seconds has committed nothing and can be retried.

**Integrity.**
Every open runs SQLite's `quick_check` and the foreign key check, and refuses a database that fails either.
The full `integrity_check` costs more as the database grows, so it is left to snapshot verification, restore and the stopped-state `database` check ([recovery](../recovery/)).

**Compatibility.**
A database written by a newer binary is refused and left unchanged.
Migrations are ordered and transactional, so a failed one leaves the earlier schema and records in place ([schema compatibility](../domain-storage/#artifacts-and-local-state-compatibility)).

**Ownership.**
One process owns a database at a time, through a lock file beside it.
Inspecting a database reads a private copy, so it never changes the original.

**Copies.**
Copying a live `.db` file is not a backup, because it misses what the WAL holds.
A backup uses SQLite's online backup API and includes everything committed.
A restore needs a new, isolated destination and clears every lease before the state can be used.
That doesn't stop old external processes, and it doesn't let two daemons own the same external scope, so restore only while the daemon is stopped.

The database holds coordination and history.
Transcripts and large output belong in the artifact store.

## Artifact publication and integrity

A published artifact is immutable, has a random ID that is never reused, and carries its length and SHA-256.
A caller's path never selects a file.

- **Publication is all or nothing.**
  Content is streamed to a pending file, synced with its metadata, and renamed into place, and the reference is returned only once the directories are synced too.
  A failure or a cancellation before then yields no usable reference.
- **Reads are verified.**
  The digest is checked as the content is read, so a reader must read to the end and check the final error.
  Closing a partly read artifact is not an integrity check.
  Changed content is reported as corrupt, and missing content as not found.
- **The store is private.**
  Files are `0600` and directories `0700`, symlinks are refused, and one process owns the store at a time.
- **Nothing is redacted here.**
  An executor must redact before it publishes.

Losing an artifact's content doesn't change or invalidate the coordination history that refers to it.

Both stores rely on a local filesystem's locking, rename and sync, and on storage hardware that honours them.
The daemon therefore refuses a state directory on a network or FUSE filesystem, or on one it can't identify.
A backup bundle may be written to one, because nothing reads it until it is complete and its digests catch a bad copy.
Physical power loss hasn't been tested.

## Recovery and retention

After a crash, opening the store removes unpublished content and keeps everything committed.
An interrupted publication can leave an object that no record refers to, so retention never assumes that every object has a reference.

Retention records that an attempt's content has expired before it deletes the content, and the history stays.
Aged content that no attempt refers to and nothing else holds is collected separately ([retention](../observability-history/#retention)).

## Backup bundles

A bundle is a database snapshot, the artifacts that snapshot refers to, and a manifest published only once every copy is durable.
Retention is held off **before** the snapshot is taken, so nothing the snapshot refers to can be deleted while it is copied.
The hold lapses by itself if the backup dies.
Content that retention had already expired is listed in the manifest as omitted, and any other missing content fails the backup.

Verifying or restoring a bundle never changes it, so the binary that made it can still restore it.
[Backup bundles](../backup-bundles/) and [recovery](../recovery/) describe the operator commands.
