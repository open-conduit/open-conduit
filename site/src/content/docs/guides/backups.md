---
title: Backups and recovery
description: Back up the state directory, verify a backup and diagnose state.
---

Back up before every upgrade:

```sh
open-conduit service stop
open-conduit backup create ~/backups/open-conduit-2026-10-26   # with the daemon stopped
open-conduit backup verify ~/backups/open-conduit-2026-10-26
open-conduit state check                                       # diagnose the state directory
open-conduit service start
```

`backup create` and `state check` need the daemon stopped. A running daemon takes a bundle every `--backup-interval` (a day by default), and [on request](#take-one-now). A backup is a verified bundle of the state directory; `backup verify` checks it without restoring anything.

Every bundle is read back as a restore reads it before it is kept. If that fails there is no bundle: `backup create` says why, and for one the daemon was taking, `open-conduit doctor` lists `backup_unreadable` under `runtime_diagnostics` until a backup works.

## Check a bundle with a newer release

If the installed release can't read a bundle, a newer one may. Releases up to v11.4.0, for example, refuse a bundle whose `manifest.json` is over 16 MiB, though they go on making them. You can check with the newer release before you upgrade. Put it in a directory of its own, and what is installed and running stays as it is:

```sh
curl -fsSL https://raw.githubusercontent.com/open-conduit/open-conduit/main/install.sh \
  | INSTALL_DIR=/tmp/oc-newer BIN_DIR=/tmp/oc-newer/bin sh     # the latest release, its checksum verified
/tmp/oc-newer/open-conduit backup verify ~/.local/state/open-conduit/backups/conduit-20261102T090000Z
rm -r /tmp/oc-newer
```

`backup verify` only reads the bundle, so the daemon can keep running and the older release can still restore the bundle if it could before. It works in the temporary directory, which needs room for two copies of the database and one of the artifacts: set `TMPDIR` to use another disk.

Don't restore with the newer release unless you mean to move to it. A restore raises the database to the format of the release doing it, which an older one may refuse ([going back a release](../../architecture/recovery/#restoring-after-a-bad-release-or-lost-state)).

## Restore

Restore a bundle into the daemon's own state directory with the daemon stopped:

```sh
open-conduit service stop
open-conduit backup verify ~/backups/open-conduit-2026-10-26
open-conduit backup restore ~/backups/open-conduit-2026-10-26 --in-place
open-conduit service start
```

`--in-place` moves the database, artifacts and operator token it replaces into a `before-restore-<time>/` directory in the state directory, puts the bundle's in their place, writes a fresh operator token and ends with `state check`. It reports what it moved aside and what stays from after the bundle (executor run directories, workspaces, extensions' caches), which it never deletes. Delete `before-restore-*` once the restored daemon has run for a while. The [recovery runbook](../../architecture/recovery/#restoring-after-a-bad-release-or-lost-state) has each step, and what to do if the restore stops part way.

In a container, where the daemon is the container's process, start it with `serve --restore BUNDLE` and a mounted bundle: it restores in place before serving, once per bundle ([in a container](../../architecture/recovery/#in-a-container)).

The artifacts go to the state directory's own `artifacts/`. To put them in another artifact store the binary is built with, name it and an empty location, and the restored `storage.json` records it:

```sh
open-conduit backup restore BUNDLE --in-place --artifacts files --artifacts-location /srv/open-conduit/artifacts
```

When `storage.json` names an artifact store outside the state directory, `--in-place` refuses until you name one of these: it never moves the daemon onto the directory's own store unasked. Name `--artifacts files` alone to move the artifacts into the state directory on purpose.

When `storage.json` names a database outside the state directory, such as one on a database server, name an empty location for the restore with `--database-location LOC`, in the backend's own terms. The restored `storage.json` records it. For a database whose password comes from a [password source](../postgres/#short-lived-passwords), name the new location's with `--database-password-command PATH [--database-password-arg ARG]...` or `--database-password-file PATH`; the restore connects with it and records it too. A location that already holds state is refused, and a bundle that fails its checks writes nothing there.

When `storage.json` names an event archive outside the state directory, such as a PostgreSQL archive, name an empty one for the bundle's archived Events with `--archive NAME --archive-location LOC`, or `--archive sqlite` to put them in the restored directory's own archive, with `--archive-password-command` or `--archive-password-file` for its password source. The restored `storage.json` records it. An archive that already holds Events is refused.

`backup restore BUNDLE --to DIR` writes a new directory instead, never over an existing one, to inspect a bundle or to restore on a new host (below). To move an install to another machine, follow [Moving a daemon](../../architecture/recovery/#moving-a-daemon-to-another-machine), which drains it first and starts it on a config for the new machine (`--start-config FILE`).

## Sign your bundles

Sign bundles if they leave this machine, so a restore can tell yours from one someone planted:

```sh
open-conduit backup keygen ./backup-signing.key   # prints the public key
open-conduit secret set backup-signing < ./backup-signing.key   # prints the reference
rm ./backup-signing.key
```

`secret set` prints the reference to use. Put it and the public key in the config, and keep a copy of the private key somewhere that isn't this disk:

```json
{ "settings": { "backup": { "signing_key": "keyring:backup-signing", "trust_keys": ["ed25519:..."] } } }
```

With trust keys set, `backup verify` and `backup restore` refuse a bundle that a trusted key didn't sign. Pass `--accept-unsigned` to take one with no signature, such as a bundle from before you turned signing on. On a host that has lost its config, name the key with `--trust-key ed25519:...`.

## Ship bundles off this machine

Name a destination in the config, and the daemon uploads each scheduled bundle to it. The bundled `aws-s3` type uses the daemon's own AWS identity, so grant the package the variables that give it one:

```json
{ "settings": {
  "extensions": { "aws": { "pass_env": ["AWS_REGION", "AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE"] } },
  "backup": { "destinations": [
    { "name": "offsite", "type": "aws-s3", "config": { "bucket": "acme-conduit-backups", "region": "eu-west-2", "prefix": "prod" } }
  ] }
} }
```

Bundles hold private Work and config, so turn on default encryption for the bucket. `open-conduit doctor` shows whether the latest bundle landed.

The daemon never deletes anything at a destination, so prune it yourself, with an identity that may delete (`s3:ListBucket` and `s3:DeleteObject` on the prefix for `aws-s3`):

```sh
open-conduit backup prune offsite --keep 14 --keep-within 720h --trust-key ed25519:...
```

This keeps the newest 14 bundles, and any from the last 30 days, and removes the rest along with the artifacts and archived Events no kept bundle needs. Like a fetch, it needs your trust keys (from the config or `--trust-key`), or `--accept-unsigned` if you don't sign bundles: anyone who can write to the bucket could otherwise plant bundles that decide what the prune deletes. A bundle that fails the check is left in place and listed as `untrusted`. Don't expire objects with an age-based lifecycle rule instead: bundles share those artifacts and archived Events, so expiring an old one can break every newer bundle that still needs it. In a versioned bucket a prune leaves noncurrent versions, which the bucket's own noncurrent-version rules can expire. It is safe to run while the daemon ships, since anything stored in the last 24 hours that no complete bundle names yet is left for the next prune.

To restore on a new host:

```sh
open-conduit backup list offsite
open-conduit backup fetch offsite conduit-20261102T090000Z ./bundle --trust-key ed25519:...
open-conduit backup restore ./bundle --in-place --trust-key ed25519:...
```

A fetch needs a trust key, because anyone who can write to the bucket can put a bundle there. `--accept-unsigned` takes a bundle with no signature instead.

## Take one now

To have a running daemon take a bundle now and ship it, such as for an export, ask it over the [management API](/open-conduit/reference/http-api/) with an admin credential:

```sh
curl --unix-socket ~/.local/state/open-conduit/management.sock -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{}' http://localhost/v1/backups
# {"data":{"bundle":"conduit-20261102T090000Z","state":"taking","destinations":[]}}
```

It answers at once with the bundle's name. Ask `GET /v1/backups/{bundle}` until its `state` is `landed`, when every destination holds it, or one that says why it hasn't. Asking again before then joins the same bundle. A bundle asked for counts towards `--backups-kept`, so many requests in a day push out older days' bundles on this machine (never at a destination).

## Replicate continuously

A bundle is a point to go back to, at most a day old with the default schedule. To keep the recovery point to seconds on SQLite, also run [Litestream](https://litestream.io) beside the daemon on `conduit.db` (tested at v0.5.18, with `truncate-page-n: 0`). Litestream copies only the database, so keep artifacts in an object-store artifact backend or copy `artifacts/` (and `archive/`) on a schedule.

After losing the host, restore the replica and turn it into a state directory:

```sh
litestream restore -config litestream.yml -o /recovered/conduit.db /var/lib/open-conduit/conduit.db
open-conduit backup restore-replica /recovered/conduit.db --to ~/oc-restored \
  --artifacts-from /recovered/artifacts --archive-from /recovered/archive
open-conduit --data-dir ~/oc-restored serve
open-conduit --data-dir ~/oc-restored drain end    # once the old host is stopped for good
```

A replica restore starts drained, because nothing in it shows the old host has stopped, and reports any artifacts and archived Events it couldn't bring back. In a container, `serve --restore-replica DATABASE` does the same before serving. [Continuous replication](/open-conduit/architecture/recovery/#continuous-replication) has the Litestream config and the rest of the detail. For a standby that takes over by itself, keep the state in [PostgreSQL](../postgres/) instead.

## Move to a new host

The bundle carries the config: the database holds every config generation, secret references included, and the daemon starts from the active one. It doesn't carry what the references point at (keyring entries, `secrets.json`, environment variables) or the packages you installed, so set those up on the new host first.

```sh
open-conduit service stop                                      # on the old host
open-conduit backup create ~/backups/open-conduit-move
# copy ~/backups/open-conduit-move to the new host, set up the secrets and
# install the same packages (open-conduit extension install), then there:
open-conduit backup verify ~/backups/open-conduit-move
open-conduit backup restore ~/backups/open-conduit-move --to ~/.local/state/open-conduit   # a directory that does not exist yet
open-conduit service start
open-conduit config export                                     # writes the config file from the restored generation
open-conduit doctor                                            # secrets shows any reference that doesn't resolve
```

The restore lists any `config_problems`: why the restored config wouldn't validate here, such as a type no installed package provides. Fix those before starting: otherwise the daemon starts from a config file at its path instead, or doesn't start.

The bundle holds every Work, its waits and what each integration recorded, so conversations waiting on a reply carry on where they were. Don't run both daemons against the same tracker or workspace at once.

A new host started with an empty state directory doesn't continue anything the old one held. For Slack, an entry claims only threads begun after the new daemon first registers it (`claim_from`, [Slack](../../architecture/slack-extension/#moving-to-a-new-host)), so old threads get no late replies, and a person's reply in a conversation the old daemon was holding reaches nobody. Doctor's `slack` check counts the threads whose replies carry an earlier daemon's marker. If the old state is gone for good, [say when that daemon stopped](../../architecture/slack-extension/#when-the-old-state-is-gone) and the app can be asked in those threads again.

## Lost operator credentials

The operator client talks to the daemon with a token. If it is lost, stop the daemon and run `open-conduit auth recover`, which revokes every operator credential and writes a fresh token file. `auth rotate` replaces the token while the daemon runs.
