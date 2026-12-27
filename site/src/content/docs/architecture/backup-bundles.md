---
title: "Local backup bundles"
description: "How Open Conduit captures, verifies and restores a complete local backup of its state directory."
---

A backup bundle is a complete, self-verifying copy of the coordination state and the artifacts it refers to.
It works the same over any [storage backend](../domain-storage/#backend-lifecycle).
This page covers what a bundle guarantees, how it is trusted, and where it can be kept.
[Recovery](../recovery/) has the runbooks.

## Creating a bundle

There are three ways a bundle is made:

- **On request, offline**: `open-conduit backup create DEST`, with the daemon stopped.
- **On a schedule**, by the running daemon.
  Every `--backup-interval` (24 hours by default) it publishes `conduit-<UTC time>` into `--backup-dir` and keeps the newest `--backups-kept` ([scheduled backups](../recovery/#scheduled-backups)).
- **Before an upgrade**, by the daemon's first start on a newer schema or record format, as `pre-upgrade-<UTC time>`, outside the rotation ([pre-upgrade bundle](../recovery/#the-bundle-taken-before-an-upgrade)).

Whichever way it is made:

- **It is one consistent state.**
  The bundle holds a snapshot and exactly the artifacts that snapshot refers to.
- **Retention can't delete what is being copied.**
  A hold commits before the snapshot is taken and is renewed during the copy.
  If a renewal fails the backup stops, and if the backup dies the hold lapses by itself.
  A pre-upgrade bundle needs no hold, because the sweep isn't running yet.
- **Missing content fails the backup.**
  The one exception is content that [retention](../observability-history/#retention) has already expired, which the manifest lists as omitted.
- **It is read back before it is published.**
  The code a restore uses checks the finished bundle: its signature, its database, every artifact and every archived Event.
  One that fails is not kept, so it never pushes an older bundle out of the rotation.
  This takes room for one more copy of the database, or almost none on a filesystem with copy-on-write clones.
- **It is published whole or not at all.**
  The bundle is built in a private directory beside the destination, flushed and renamed into place.
  The destination must not exist, and two backups must not share one.

A crash can leave a `.conduit-snapshot-*` directory, which is never a restore point.
Remove it only while no backup or restore is running.
If the last flush fails, the command reports an error although the bundle may be complete, so look at the destination before trying again.

**What a bundle leaves out.**
Secret values, installed packages and extensions' private directories are not in it.
Every committed config generation is, so a restored directory needs no config file ([what a bundle holds](../recovery/#backup-restore-and-credential-recovery)).

## Restoring a bundle

A restore writes a new directory (`--to DIR`) or the stopped daemon's own (`--in-place`).

- **Everything is checked before the restore is published.**
  Altered bytes, missing or changed references, and a manifest this binary doesn't understand are refused.
  An omission is accepted only for an attempt the restored state records as expired.
- **A newer bundle is refused from its manifest**, before anything is copied.
- **The bundle never changes**, so the binary that made it can still restore it.
  The bytes checked are the bytes restored, which takes room for one more copy of the database beside the destination.
- **It never writes over or mixes with existing state.**
  A named database, artifact store or archive must be empty.
- **Old authority ends.**
  Every lease is fenced, the bundle's operator credential is revoked, and a fresh `private/operator.token` is written.
- **A process that survived isn't adopted**, and a restore doesn't let two daemons own one Scope.

**Where the parts go.**
By default everything goes into the restored directory, and each part can go elsewhere, which the restored `storage.json` then records:

- `--database-location LOC` is required for a backend on a server.
- `--database-backend NAME` converts the state to another backend.
  Both backends must support conversion, or the restore is refused before anything is copied.
- `--artifacts NAME --artifacts-location LOC`, with `--artifacts-command` for a provider.
- `--archive NAME --archive-location LOC`.
- A [password source](../domain-storage/#password-sources) for the database or the archive.

**If it fails part way.**
A failed restore publishes no directory, and removes the artifacts it imported elsewhere.
It can't take back a database or an archive it wrote to a named location, and says so.
The archive is therefore written last, once the whole bundle has been checked and the database written.

**In place.**
What a restore replaces moves into `before-restore-*`.
The directory's own `archive/` always moves too, because a later archive could hold sequences the restored log will issue again.
If the swap is interrupted, the daemon and the other offline commands refuse the directory until the restore is run again, which finishes it.
A store that `storage.json` names outside the directory is never left behind unless you name its replacement.

**The config is checked and only reported.**
The restore validates the restored generation as the daemon will at start, and lists what is wrong under `config_problems`, such as a package that isn't installed.
Such a generation doesn't start: the daemon adopts a config file that validates over it, or refuses to start ([restoring](../recovery/#restoring-after-a-bad-release-or-lost-state)).

`backup verify` makes the same checks and keeps nothing.

## The event archive

The payload of a retired Event exists only in the [event archive](../domain-storage/#event-archive), so a bundle accounts for that too.
Copying all of history into every bundle would be wasteful, so a bundle names **segments**: immutable files of whole records, stored once beside the bundles as `event-segment-<sha256>`.

- **The manifest covers them.**
  It lists each segment's digest, so a signature covers every record.
- **A bundle writes only new records.**
  It reuses the last bundle's segments after comparing every record with the archive, because others may be able to write to the directory, and because sequences can be issued again after a restore to an earlier point.
  Small segments are merged, so their number stays low.
- **A gap fails the backup.**
  Every retired Event in the snapshot must have its record.
  Records from after the snapshot are left out, because a restored daemon will issue those sequences to new Events.
- **A missing segment fails the restore**, so part of history is never restored as if it were whole.

To move a bundle by hand, move the segments it names with it.

After each scheduled backup, segments and [objects](#shared-artifacts) that no bundle in the directory names are removed.
If any manifest there can't be read nothing is removed, since that bundle might need them.

## Shared artifacts

A scheduled bundle names its artifacts too, so a short interval costs the database and what is new.
Each is an **object**, an immutable file stored once beside the bundles as `artifact-object-<sha256>`, and the manifest lists its digest.

- **Only scheduled bundles share.**
  `backup create` and pre-upgrade bundles hold their own artifacts, because they are made to be carried elsewhere or restored by an older binary.
- **Reuse is checked.**
  One copy stands behind every kept bundle, so each backup hashes the object first, and replaces a damaged one from the live store.
  Content missing from the live store still fails the backup.
- **A lost object can cost every bundle that names it.**
  A missing or damaged one fails the restore, and if the live store has lost it too, none of those bundles can be restored.
  Keep a second copy at a [destination](#backup-destinations).

Objects are pruned, shipped and fetched as segments are.

## Signing and trust

Digests catch corruption, and a signature shows who made the bundle.
An Ed25519 signature over the manifest covers everything, since the manifest holds every digest.
It is a separate file, so an older binary can still read a signed bundle.

1. Run `open-conduit backup keygen FILE`.
   It writes a private key to a new owner-only file and prints the public key.
2. Keep the private key behind a secret reference outside the state directory, or it is lost with the disk.
3. Set `settings.backup.signing_key` to that reference and `settings.backup.trust_keys` to the public key.

**Trust never comes from the bundle.**
The keys are read from the operator's config file and from `--trust-key` (`--restore-trust-key` for `serve --restore`), which is how a host that has lost its config names one.
A config file that can't be parsed fails the command, so it can't turn the check off.

| Bundle | Trust keys configured | No trust keys |
| --- | --- | --- |
| Signed by a trusted key | `verified` | `unverified` |
| Signed by another key, or the signature is wrong | refused | `unverified` |
| No signature | refused, or `unsigned` with `--accept-unsigned` | `unsigned` |

The result is reported as `authenticity`.
`--accept-unsigned` never admits a signature that fails.
A `serve --restore` that finds its bundle already restored checks nothing, so it keeps serving after a key rotation.

**A lost key doesn't cost a scheduled backup.**
If the signing key can't be resolved the bundle is published unsigned, and the `backup_signing` diagnostic stays until signing works, because an unsigned bundle beats none when the disk goes.
`backup create` has an operator watching, so it fails unless given `--unsigned`.
It starts no packages, so a key behind a package's secret scheme works only for scheduled backups.

## Backup destinations

`settings.backup.destinations` lists places off the host that the daemon ships scheduled bundles to.
Each has a type from a package, and that type's config.
The bundled [`aws-s3`](../aws-extension/#backup-destination) type stores bundles in a bucket.

**Shipping never delays or fails a backup.**
It runs apart from the backup, and a destination that makes no progress for 15 minutes is given up on for that attempt.
A failure raises the `backup_destination` diagnostic, and the newest bundle is tried again after 15 minutes, or after the backup interval if that is shorter.
Each attempt emits `backup.shipped`.
`doctor`'s `backup_destinations` check shows each destination's latest outcome.
If the backup directory is lost while a shipment is owed, `doctor` reports that bundle as missing until a later shipment lands everywhere.

**A bundle at a destination is complete or not listed.**
Shared parts go first, then the bundle's data and signature, and `manifest.json` last.
The daemon then checks that every file is there at its size.
A file already held at its size isn't sent again, and a part the destination has lost is.

**Stored files never change**, so a destination can be write-once.
Make it so if you want to rule out a shared part being replaced, which would corrupt every bundle that names it.

**A destination is not trusted.**
`backup list DESTINATION` names its complete bundles, and `backup fetch DESTINATION BUNDLE DIR` downloads one, with the parts it names, for `backup restore`.
A fetch needs a trust key or `--accept-unsigned`, checks the manifest and signature before anything else, and verifies the whole bundle before it publishes the directory.

Encryption, versioning, locking and retention belong to the destination's owner.
A rule that expires files by age can expire a part a kept bundle still needs, and that bundle can't be fetched until it is shipped again.

**Writing one.**
A package declares `backup_destinations` and implements [`extension.BackupDestination`](https://github.com/open-conduit/open-conduit/blob/main/extension/backup.go), and `extension.BackupPruner` too if it declares `prune`.
Any package can do this as the bundled type does.
A file must become visible only once all of it is stored.
`conformance.RunBackup` checks an implementation.

### Pruning a destination

The daemon never deletes at a destination.
An operator does, offline, so the identity that may delete can be one the daemon doesn't have:

```sh
open-conduit backup prune DESTINATION --keep N [--keep-within DURATION] [--trust-key KEYS] [--accept-unsigned]
```

It keeps the newest N scheduled bundles, any made within `--keep-within`, and every complete bundle that isn't a scheduled one.
It removes the other scheduled bundles, manifest first, then the shared parts no kept bundle names and scheduled bundles cut short.
The type must be declared with `prune`.

**Someone who can write to the destination gains no say over what goes.**
Like a fetch, a prune needs a trust key or `--accept-unsigned`, and it checks every manifest before deleting anything:

- Only a bundle that passes counts, dated by its manifest and not its name.
- One that fails, or is dated in the future, is left where it is, listed under `untrusted`, and protects nothing.
- Copies of one manifest under several names count as one bundle.
- With `--accept-unsigned` an unsigned bundle passes, so a writer could plant one.

A trusted manifest this binary can't read might need any part, so the prune stops and removes nothing.

**A shipment in flight is left alone.**
A part no bundle names, or a bundle cut short, goes only once nothing has been stored under it for 24 hours.
In a rare case an older part that only the bundle in flight names again can still go, and the next shipment that names it puts it back.

A prune that is cut short can be run again.

## Limits

- **A manifest has no largest size.**
  It lists every artifact the state refers to, expired ones too, so it grows with the install.
  Each value in it is limited to 1 MiB and checked as it is read, so a file that isn't a manifest is refused at its first wrong value, but reading a genuine one takes memory in proportion to its size.
  Releases up to v11.4.0 refuse one over 16 MiB, about 60,000 artifacts.
- **A signature doesn't prove a bundle is the newest.**
  Someone who can write where bundles are kept can put back an older genuine one.
- **Bundles are not encrypted.**
  They hold private Work, Events, config and executor continuity, so keep them owner-only.
- **A destination can waste disk during a fetch**, because a file's size isn't covered by the signature until the bundle is verified.
- **A bundle on a network mount is only as durable as the mount.**
  It is allowed, because a bundle has one writer and digests that catch a bad copy, and `doctor`'s `filesystem` check warns about it.
  The live state must be on a local or block disk.
- **Surviving power loss depends on the filesystem and storage honouring flushes.**

## Operator commands

`backup create` and `backup restore --in-place` need the daemon stopped and take the state directory's lock.
`backup verify` and `backup restore --to` only read the bundle, so they don't.
`backup list`, `backup fetch` and `backup prune` only reach a destination.
`serve --restore BUNDLE` restores in place before serving, once for each bundle ([in a container](../recovery/#in-a-container)).
`POST /v1/backups` asks a running daemon for a scheduled bundle now.

The [command reference](../../reference/cli/#open-conduit-backup) lists every flag.
