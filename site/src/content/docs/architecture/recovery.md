---
title: "Backup, restore and state recovery"
description: "Runbooks for backing up, restoring, moving and diagnosing an Open Conduit daemon's state, and what each one guarantees."
---

This page holds the runbooks for a daemon's state: what to do when one input is stuck, how to back up and restore, how to move to another machine, and how to diagnose damaged state.
The [backups guide](../../guides/backups/) covers day-to-day use, and [backup bundles](../backup-bundles/) covers what a bundle guarantees.

## A stuck Event or a wedged dependency

One bad input can't stop the daemon:

- **A route that keeps failing** is retried with a growing wait and then given up on, so the Work takes its later input ([route failures](../routing-lifecycle/#route-failures)).
  Once the cause is fixed, `open-conduit events reroute ID` accepts the Event again as a copy.
- **An Event stuck for another reason** appears in doctor's `routing` check after ten minutes.
  `open-conduit events skip ID --reason …` lets its Work move on.
  The web view's Work page and the TUI's run detail offer the same control.
- **A hung extension or container runtime** can't stop routing, timers, wakes, recovery or new starts.
  A route's decision has a deadline (`serve --call-timeout`, 5 seconds by default), and so has each read of Docker (30 seconds).
- **A clock step or a sleep past the lease** doesn't end a healthy attempt.
  A clock set back never shortens a lease, and an attempt still running when its lease lapsed is adopted by recovery.
  The daemon logs `lease lost; leaving the running attempt for recovery to adopt`.
- **A slow launch** keeps its lease and holds up no other Work.
  One that does lose its lease before anything has started is launched again and uses no retry.
  Each launch step and its duration are on the run page.
- **A panic in extension code** fails only the call it was serving, such as an Event's route, an agent's operation or a background pass, and is logged with its stack.
  One on a goroutine the extension started for itself ends that extension's process, and the daemon starts it again.

## Backup, restore and credential recovery

```sh
open-conduit backup create ~/backups/oc-2026-10-26        # to a path that doesn't exist yet
open-conduit backup verify ~/backups/oc-2026-10-26        # checks every digest and reference in a private temporary directory
open-conduit backup restore ~/backups/oc-2026-10-26 --in-place       # into the daemon's own state directory
open-conduit backup restore ~/backups/oc-2026-10-26 --to ~/oc-copy   # or into a new directory, to inspect or move it
open-conduit auth recover                                 # a lost operator token: revokes every operator credential, writes a fresh one
```

`backup create`, `backup restore --in-place`, `auth recover` and `state check` need the daemon stopped, and refuse a state directory a daemon owns.
Use `doctor` while it runs.

**A bundle holds** the database and the artifacts it refers to.
The database carries every config generation, extensions' stored data, and what executors need to carry on, so a restored daemon starts without a config file.
Keep bundles owner-only, because all of that is private.
If the config file is lost, doctor reports `disk_missing` and `open-conduit config export` writes the active generation out again.

**A bundle does not hold:**

- **Secret values:** keyring entries, `secrets.json` beside the config file, and whatever `env:`, `cmd:` and provider references read.
  Doctor's `secrets` check shows the references that don't resolve.
- **Installed packages,** which live beside the config file.
- **Folders an `includes` entry names.**
  The restored generation doesn't need them, but `config export` writes the entries back and a later `config apply` of that file reads them.
- **The rest of the state directory:** agents' logins and sessions, run directories, workspaces, extensions' caches and logs.
  [Moving a daemon](#moving-a-daemon-to-another-machine) says which are worth carrying.

**What a restore guarantees:**

- **Old credentials stop working.**
  Every backed-up lease is fenced, so an old run can't commit.
  The bundle's operator credentials are revoked and a fresh `private/operator.token` is written.
- **No process is adopted.**
  An attempt that was running at backup time recovers or retries.
  Draining before you take a bundle avoids this.
- **The config is checked.**
  The report gives the restored generation (`config_generation`) and every reason it wouldn't validate against the packages installed here (`config_problems`).
  Install the packages it names, or fix the other problems, before starting the daemon.
- **Retired Events come back.**
  Their records are restored from the bundle's [event archive](../backup-bundles/#the-event-archive), and a bundle missing any of them is refused.

:::caution
Never run the old installation and the restored one at once.
They share a [container host label](../sandboxes/#the-host-label), so on a shared container runtime each removes the other's live runs as ones it doesn't know.
:::

After `--to`, run `git worktree prune` in each checkout once the old state directory is gone.

## Scheduled backups

A running daemon publishes a bundle of its own state on a schedule, while runs go on:

| `serve` or `service install` flag | Default | Meaning |
| --- | --- | --- |
| `--backup-interval` | `24h` | how often; `0` turns scheduled backups off |
| `--backup-dir` | `<data-dir>/backups` | where bundles go |
| `--backups-kept` | `7` | how many scheduled bundles are kept |

- **Only `conduit-<UTC time>` bundles are counted and pruned.**
  Anything else in the directory is left alone.
- **To carry a bundle to another machine, use `backup create` or `backup fetch`.**
  Scheduled bundles share one copy of their [artifacts](../backup-bundles/#shared-artifacts), stored beside them, so copying one bundle's directory leaves its artifacts behind.
- **The default directory is on the same disk as the state.**
  To survive losing the disk, point `--backup-dir` elsewhere or ship bundles to a [destination](../backup-bundles/#backup-destinations).
- **Plan the disk.**
  Seven bundles take about seven times the database, plus one copy of the artifacts they refer to.
  The daemon logs each bundle's size as it publishes it.
- **The schedule survives a restart,** even if the backup directory starts empty.
  A backup already overdue at a start waits for the daemon's first request, for up to ten minutes.
  If a bundle still owed to a [destination](../backup-bundles/#backup-destinations) was lost with the directory, the next backup is due at once, after the same wait.
- **A failed backup is tried again 15 minutes later,** and raises the `backup` diagnostic.
  A bundle that was made but couldn't be read back is a failed one (`backup_unreadable`): it isn't kept, and earlier bundles stay.

To take a bundle now, ask the daemon with `POST /v1/backups` and follow it with `GET /v1/backups/{bundle}` ([HTTP API](../../reference/http-api/#requests-that-change-something)).
A request joins a bundle already being taken or first shipped, and the next scheduled one is then due an interval later.
The daemon remembers the last 50 bundles until it restarts.
After that, a bundle it was still taking is gone and answers `404`.

## The bundle taken before an upgrade

A newer release may raise the format the database is stored in, and an older binary then refuses it (`records_newer` or `schema_newer`).
So before a daemon raises the format, it takes a bundle of the database exactly as the older binary left it.
Upgrading therefore needs no backup step.

- **The bundle is verified before it counts.**
  It is published as `pre-upgrade-<UTC time>` in `--backup-dir` only after everything a restore reads has been checked.
  The check needs room for one more copy of the database, or almost none on a filesystem with copy-on-write clones (APFS, Btrfs, XFS).
- **Without one, the daemon doesn't start.**
  The error says why, and the database is unchanged.
  Fix the backup directory, or run `open-conduit serve --no-upgrade-bundle` once to go ahead with no way back.
  `service install` refuses that flag, because it would skip the bundle on every later upgrade.
- **It takes a while, so don't restart the daemon.**
  The next start would begin the bundle again.
  The log reports progress, and every request to the management socket gets `503 starting` with what the daemon is doing.
  `service status` shows it too.
  A 2.2 GB database with 5,000 artifacts takes about 40 seconds on a laptop, and several times that on a busy machine.
  A standby on shared state opens no socket until it is the one to upgrade the state.
- **Stopping it part way is safe.**
  The database is unchanged until the bundle is kept, and the next start clears what was left.
- **You are told before you upgrade.**
  `open-conduit upgrade`, `upgrade --check` and the web view's Update page say when the first start will take a bundle, about how big it is and roughly how long it takes, if the release publishes its formats.
- **The scheduled rotation never touches it.**
  The daemon keeps the newest `--upgrade-bundles-kept` (default 3) and removes any older than `--upgrade-bundles-max-age` (default no limit) at each start.
  The newest always stays.
  Each is a full copy, so allow for them on the disk.
- **It says what it is.**
  `backup verify` reports `pre_upgrade` with the `record_format`, `schema` and `from_build` it holds.
- **It may be unsigned.**
  If `settings.backup.signing_key` can't be resolved without starting packages, the log says so, and a restore with trust keys needs `--accept-unsigned`.

Offline commands don't raise the format either.
`backup create` from the newer binary bundles the database as it stands.
`auth recover` refuses until the daemon has started once on the new binary, so until then run it with the older one.

## Draining a daemon

A drain stops the daemon starting attempts, so its state can be moved or backed up with nothing running.
Attempts already running finish or park.
Events, timers, Waits and input are still recorded, and wait for whichever daemon next runs on the state.

```sh
open-conduit drain --reason "moving to a new host"   # begin; exits 1 until it is safe to move
open-conduit drain status                            # the same report, changing nothing
open-conduit drain end                               # start attempts again
```

The report (`GET /v1/drain`) gives `safe_to_move`, what is still `blocking` it, and what is `carried` in the state for the next daemon.
A parked attempt holds no process, so it doesn't block a move and resumes on the new daemon.

**A drain lasts until you run `drain end`,** across a restart, a move and a takeover on [shared state](../domain-storage/#instance-lease).
A copy of the state can't tell that the daemon it came from has stopped, so starting one never ends the drain by itself.
Restoring a bundle does end it, because the restore is itself the deliberate step.
Restoring a [replica](#restoring-from-a-replica) starts one.

To stop a daemon that has nothing in flight and learn when to start it again, use [stopping while quiescent](../timers-waits/#stopping-only-while-quiescent) instead.

## Moving a daemon to another machine

1. **Ask what won't travel.**
   `open-conduit portability` (admin) lists what is tied to this machine, and exits 1 until nothing is and the daemon is drained:
   - `secrets`: references that don't resolve from the secrets file, by location and scheme.
     Keychain entries and `cmd:` programs don't exist elsewhere.
   - `paths`: absolute paths in the active config.
   - `workspaces`: workspaces with uncommitted or unpushed work, and under `unchecked`, those whose provider can't say.
   - `packages`: installed packages.
   - `directories`: what is in the state directory that a bundle leaves out.
     These are for information and don't affect the exit code.
   - `drain`: the [drain report](#draining-a-daemon).
2. **Drain, and push what's unsaved.**
   Run `open-conduit drain` until it exits 0.
3. **Write a config for the new machine,** with its paths and with secrets it can resolve.
   Carry `secrets.json` if the config uses it.
4. **Install the packages** the report named, beside the new config.
5. **Stop the daemon and carry the state,** in one of two ways:
   - **A bundle.**
     Run `backup create`, then on the new machine `backup restore BUNDLE --to DIR --start-config FILE` (or `--in-place`).
     A config that doesn't validate, or that drops a scope with open Work, publishes nothing.
     Without `--start-config` the daemon resumes the bundle's config, whatever paths it holds.
   - **The whole directory.**
     Change its owner to the new user first (`chown -R`), because the daemon refuses a state directory it doesn't own.
     If the active config's paths are wrong here, start the daemon, which is still drained, and apply a corrected config.

   To change paths and also keep what a bundle leaves out, restore with `--start-config`, then copy the directories you want from the table below into the restored directory before the first start.
6. **Start the daemon on the new machine, and never run the old one again.**
   A carried directory is still drained, so run `drain end` once you've checked it and the old daemon is stopped for good.
   A restored bundle has already ended its drain.
   If the state path is so deep that the socket's path passes 100 bytes, give a shorter one with `--socket`.

Parked Work resumes on its wake, and each timer fires once, including one that came due during the move.

What a bundle leaves out, and what is lost without it:

| Directory | Without it |
| --- | --- |
| `homes/` | A containerised agent's next turn starts from its handoff note, unless its session is in an artifact store [other hosts reach](#what-a-successor-has). Carried, the session resumes, and a Claude Code one does even at a new path |
| `executors/` | Attempts recover or retry |
| `resources/` | Workspaces are made again from the remote, so unpushed work is lost. Carried, a clone is picked up where it lands and a worktree is [reattached or set aside](../workspaces/#a-workspace-that-moved-with-its-state-directory) |
| `extensions/` | Packages rebuild their caches |

A Claude Code, Codex or Antigravity session outside a container is kept by that tool, outside the state directory, so its next turn starts from the handoff note either way.

## Restoring after a bad release or lost state

```sh
open-conduit service stop                          # or stop serve
ls ~/.local/state/open-conduit/backups              # pick the newest bundle from before the problem
open-conduit backup verify ~/.local/state/open-conduit/backups/conduit-20261102T090000Z
open-conduit backup restore ~/.local/state/open-conduit/backups/conduit-20261102T090000Z --in-place
open-conduit service start
```

**To go back a release, install the older binary first** and run these commands with it, on the `pre-upgrade-<time>` bundle.
A restore raises what it restores to the format of the binary doing it, so a restore run by the newer binary leaves a database the older one refuses.
A scheduled bundle the newer binary took may be refused too (`records_newer`).
Releases up to v11.4.0 also refuse a bundle whose `manifest.json` is over 16 MiB, so with one that large there is no going back to them.
The daemon logs a warning when it takes such a `pre-upgrade` bundle.

**Which config the daemon starts from.**
The restored generation wins while it validates, whatever the config file says, and doctor reports the file as out of step (`pending_edit`).
Applying the file replaces the restored generation, so check the diff first.
If the restore listed `config_problems`, the daemon publishes the config file over the restored generation when the file validates, and otherwise refuses to start.
Fix the problems before starting to keep the restored config.

**What `--in-place` does.**
It works on the daemon's own state directory (`--data-dir`, or the default):

- It verifies the bundle and prepares the restored state before it touches anything, so a bundle that fails leaves the daemon's state as it was.
- It moves what it replaces into `before-restore-<UTC time>/`: the database, `artifacts/`, `archive/`, `storage.json` and the operator token.
- It ends with `state check`, and exits 1 if that finds problems.
- It needs disk for a second copy of the state.

**Storage outside the directory.**
It never moves the daemon off a store that `storage.json` names elsewhere unless you name the new one, and leaves the replaced store where it is:

| `storage.json` names | Give an empty location | Or move it into the directory |
| --- | --- | --- |
| a database | `--database-location LOC` | |
| an artifact store | `--artifacts NAME --artifacts-location LOC` | `--artifacts files` |
| an event archive | `--archive NAME --archive-location LOC` | `--archive sqlite` |

The [backups guide](../../guides/backups/#restore) covers the password options for a store on a server.

**If the restore stops part way** (a crash, a full disk), the daemon and the other offline commands refuse the directory.
Run the same `backup restore BUNDLE --in-place` again to finish it.
A restore to a `--database-location` that stopped after writing there is refused instead.
The message says that location is safe to clear, unless you have put state there since: clear it and run the restore again.

**What stays from after the bundle** is listed under `later_timeline` and never deleted by the restore:

- `executors/`: when the daemon starts, the shell, Claude Code, Codex and Antigravity executors remove the run directories of executions the restored database doesn't know, except one whose process still runs.
  Doctor's `executor_state` check says what was kept and why.
  Another executor's directories stay until you remove them.
- `resources/`: the git provider removes a workspace the database doesn't know once it is idle, and keeps one with unpushed or uncommitted work, which doctor reports.
- `containers/`: the container provider removes the containers of executions the database doesn't know.
- `extensions/`, `homes/` and `logs/` stay as they are.

**Afterwards,** clients must read the new `operator.token`.
Keep `before-restore-*/` until the restored daemon has run for a while, then delete it.

### What a restore to an earlier point loses

Everything committed after the bundle is gone from the database.
Reconcile brings back what an outside service still holds, such as issues, pull requests and comments.
It can't bring back:

- one-shot deliveries: `github.delivery`, `schedule.webhook` and the Slack Events that only arrive by push
- what operators and people entered: manual Events, actions and decisions
- child Work an agent created
- credentials issued with `auth add`
- what executors and extensions stored since the bundle

Work that finished after the bundle runs again.
An outside effect is repeated unless its extension guards against that, as [GitHub comments](../github-extension/) are.

### In a container

When the daemon is the container's process, there is no shell to stop it from.
Give `serve` the bundle instead, from a mounted volume:

```sh
open-conduit serve --restore /backups/conduit-20261102T090000Z
```

- It restores in place as `backup restore --in-place` does, prints the report to stderr, and then serves.
  A restore that fails, or whose state check finds problems, stops the start.
- **It restores a given bundle once,** so the container can keep the flag across restarts.
- `serve` takes the storage and signing options of `backup restore` with a `--restore-` prefix, such as `--restore-artifacts NAME --restore-artifacts-location LOC`.
- `--restore-start-config FILE` starts on a config for this machine.
  It applies only when the bundle is restored, so a restart never puts it back over a later config.
- `service install` refuses `--restore` and `--restore-replica`.
  Stop the service and run the `--in-place` command.

A container that lost its volume can start from a [replica](#restoring-from-a-replica):

```sh
open-conduit serve --restore-replica /recovered/conduit.db \
  --restore-artifacts-from /recovered/artifacts --restore-archive-from /recovered/archive
```

It restores only into a state directory that holds no database, so a restart serves what is there even if the replica has since changed or gone.
The directory must be owner-only (`0700`).
The daemon starts drained, so run `drain end` once the old host is stopped for good.

## Continuous replication

A deployment that can't afford to lose a day should run both bundles and write-ahead log (WAL) replication:

- **Replication keeps the recovery point to seconds.**
  It is the only protection between bundles for [what has no outside source](#what-a-restore-to-an-earlier-point-loses).
- **Bundles are verified points to go back to.**
  A replica copies a bad write as faithfully as a good one.

Open Conduit doesn't ship a replicator.
[Litestream](https://litestream.io) is the supported one, tested at v0.5.18.
Run it beside the daemon on `conduit.db`:

```yaml
dbs:
  - path: /var/lib/open-conduit/conduit.db
    truncate-page-n: 0
    replica:
      url: s3://my-bucket/open-conduit
```

- **Keep `truncate-page-n: 0`.**
  Otherwise Litestream can force a blocking checkpoint, and a write that waits longer than 5 seconds fails.
- **Start them in either order.**
- **Replicate the rest separately.**
  Litestream covers only the database.
  Keep artifacts in an object-store [artifact backend](../domain-storage/#backend-lifecycle), or copy `artifacts/` on a schedule, and copy `archive/` if `archive_finished_days` is set.
- **Watch Litestream with its own metrics.**
  Doctor's `recovery_point` check says `replication_unobserved` with or without it, because SQLite can't see a replicator.
- **Stop Litestream before `backup restore --in-place`,** and give it an empty replica path afterwards, because the restored database is a new history.

To recover from a lost host:

```sh
litestream restore -config litestream.yml -o /recovered/conduit.db /var/lib/open-conduit/conduit.db
open-conduit backup restore-replica /recovered/conduit.db --to /var/lib/open-conduit-restored \
  --artifacts-from /recovered/artifacts --archive-from /recovered/archive
open-conduit --data-dir /var/lib/open-conduit-restored serve
open-conduit --data-dir /var/lib/open-conduit-restored drain end    # once the old host is stopped for good
```

`make drill-replication` runs this against a real daemon and Litestream.

## Restoring from a replica

`backup restore-replica DATABASE` turns a copy of the database that another system kept into a state directory.
Give `--to DIR` for a new directory, or `--in-place` for the daemon's own, which must hold no database.

- **The replica is not changed.**
  A WAL beside it is applied to a private copy.
- **It is verified and fenced.**
  A file that isn't a database, fails its integrity check or was written by a newer binary is refused, and nothing is published.
  Every lease is fenced, and a fresh operator token replaces the old one.
- **The result is always drained.**
  Nothing in a replica shows that its host has stopped, so no attempt starts until you run `drain end`.
- **Artifacts and archived Events come separately.**
  `--artifacts-from DIR` copies a surviving file store and `--archive-from DIR` a surviving event archive.
  With `--in-place`, `artifacts/` and `archive/` already in the directory are used unless you name others.
  `--artifacts NAME --artifacts-location LOC` keeps using a store outside the host.
- **What's missing is reported, and isn't fatal.**
  `missing_artifacts` and `missing_events` name it, and the database records it as lost, so later backups work without it.
  An artifact store that can't be reached fails the restore instead, since an outage isn't a loss.
- **The config is checked as for a bundle,** and `--start-config FILE` starts on a config for this machine.
- **An `--in-place` restore that stops part way** is finished by running it again.

## Taking over on another host

A standby on another host can take over by itself only when the hosts share their state.
With the `postgres` backend, give every host's state directory the same `storage.json`, naming one schema on one server.
The daemon that holds the [instance lease](../domain-storage/#instance-lease) serves, and the others wait as standbys.

| Backend | Automatic takeover | After losing the host | Recovery point in doctor |
| --- | --- | --- | --- |
| `sqlite` | No | Promote a [replica](#restoring-from-a-replica) or restore a bundle, losing what the copy hadn't received | `replication_unobserved` |
| `postgres` | Yes, once the holder's lease is released or has expired by the server's clock | A standby carries on from the last commit | `observed` when a streaming standby shows its lag, otherwise `unobserved` |

Losing the database server is the server's own recovery.
Fail over to its standby or restore its backup, then point the hosts at it, or restore a bundle into an empty schema with `backup restore --database-location`.
How much that can lose depends on the server's replication and backups: the instance lease stops two writers and says nothing about it.

**Upgrading with a standby.**
A newer binary waits as a standby rather than raise the format under a live holder.
Once it has taken over and raised the format, the older binary is refused the state.

### What a successor has

Each host has its own state directory on a local filesystem.
Only what is in a shared store moves with the lease.

| What | At a takeover |
| --- | --- |
| Work, Events, timers, config, audit ledger, extensions' stored data, a drain | **Shared** |
| Artifacts | **Shared only if the artifact store is.** The default is on one host, and doctor warns with `artifacts_on_this_host`. The [S3-compatible store](../aws-extension/#s3-compatible-artifact-store) is shared |
| Archived Events | **Shared only if the archive is.** Over an archive on one host nothing is archived, and doctor warns with `archive_off_on_shared_state`. The [PostgreSQL archive](../domain-storage/#event-archive) is shared |
| Policy file, installed packages, config file, `secrets.json`, keychain entries and `cmd:` programs | **You provide them on each host.** A daemon whose policy differs from the recorded one, or that can't validate the stored config, [doesn't serve](../domain-storage/#instance-lease) |
| Operator token | **Made again** on each host. Named operators are in the store and keep working |
| Local bundles | **Lost with the host** unless shipped to a [destination](../backup-bundles/#backup-destinations) |
| Local processes and run directories | **Lost.** Their attempts are fenced and retried, while an old holder that is still alive [may go on running them](#an-old-holder-that-is-still-alive) |
| A run off the host, such as over [SSH](../sandboxes/#the-ssh-provider) | **Carries on** if its provider can [reattach](../sandboxes/#reattach) and the successor can prove the run alive (shell, Claude Code, Codex and Antigravity). One whose workspace was on the old host, or that is behind an egress gateway, is retried |
| A containerised agent's session | **Shared only if the artifact store is,** as of its last ended turn. Otherwise the next turn starts from the handoff note |
| A coding agent's session outside a container | **Lost.** The next turn starts from the handoff note |
| Workspaces | **Lost.** They are made again from the remote, so unpushed work is gone, and the agent [is told so](../workspaces/#a-workspace-that-was-lost) |

A holder cut off from the server in the middle of a transaction would keep the lock its successor needs, so the server ends such a session after ten seconds.
A successor waits at most that, plus the lease, before it writes.

### An old holder that is still alive

A holder that is paused or cut off from the server doesn't know it was superseded, so its local runs carry on.
The successor can't see or stop them, and retries their Work.
**Until the old holder reaches the server again, two agents can be working on the same Work.**

Once it learns it was superseded, the old holder stops its local runs, logs each one, and exits.
It logs an error for a run it can't show has stopped, and you should stop that process yourself.
It leaves a run that the successor can [reattach](../sandboxes/#reattach) to alone.

A failed renewal alone stops nothing, because the server may only be down.
To end the overlap sooner, stop the old host, or its daemon and the runs it started.

### What the drills prove

`make test-postgres` runs two real daemons over one schema, each with its own state directory and its own network path to the server:

- **A killed holder.**
  The standby takes over once the lease has expired, and the attempt fails and retries under it.
- **A paused or partitioned holder.**
  The standby takes over and retries the attempt.
  The old holder, once back, finds it was fenced, stops its agent and then itself, and changes nothing.
  Only the successor's agent is left.
- **An upgrade from the previous release.**
  The newer binary waits, takes over and carries on.
  If it raised the format, the previous release is then refused the state.

Other drills, on a SQLite stand-in for shared state and a fake remote, prove that a shell, Claude Code or Codex run off the host carries on under the successor, and that one it can't prove alive is retried.
An old holder that was only paused leaves such a run alone.
They also prove that a Claude Code session resumes when the artifact store is shared.

### What hasn't been proved

- **Two separate machines, or a managed database's own failover.**
  The drills run on one machine against one server.
- **A real tunnel moving between hosts.**
  The drills prove only that a standby opens no webhook listener until it takes over.
- **Adopting a run on a real remote.**
  The remote in the drills is a fake.
- **Upgrades that skip releases.**
  The takeover drill covers the previous release only.

## A stored config the daemon refuses

A daemon starts on the config generation its state holds.
When that no longer validates, because a newer release is stricter or a package it uses isn't on this host, a daemon on [shared state](../domain-storage/#instance-lease) doesn't serve.
One on SQLite publishes its config file instead, and doesn't serve if it can't.
If installing the package isn't the answer, change the stored config with the daemon stopped:

```sh
open-conduit service stop
open-conduit config export --offline stored.json                  # the stored generation, whole
# edit stored.json: remove or correct what the daemon's error names
open-conduit config apply --offline stored.json --generation 7    # the generation the error names
open-conduit service start
```

- **The export holds every scope,** including those that came from an included folder or a submitted include, so it can be edited on a host that has neither.
  It holds secret references, never values, and is written owner-only.
- **The apply follows the rules of any apply.**
  The whole document validates or nothing changes, a scope with open Work can't be dropped, and the audit ledger records it as `core.config.applied_offline` with the generation it replaced.
- **It takes a config file too.**
  A submitted include that the file gives no scopes for keeps its stored ones, so remove the include as well to drop them.
- **It checks against this host:** the packages installed beside the daemon's config file (`--config`), and the policy `OPEN_CONDUIT_POLICY` names.
  Shared state records the policy it last ran under, and the apply refuses any other.
- **It refuses while another daemon holds the state.**
  After a crash on another host, wait for the 30-second lease to run out.
- **It doesn't write the config file.**
  Once the daemon serves, `config export` writes the new generation to a file.

With no state directory to hand, name the store: `--database-location LOC --database-backend postgres`, with the [password flags](/open-conduit/guides/postgres/#short-lived-passwords) a restore takes.
That counts as [a takeover](#taking-over-on-another-host), so attempts the last holder left running are retried.

Straight after an upgrade, the apply may say that an older binary wrote the database.
That binary still serves the config, so start it, correct the config with `config apply`, and then upgrade.

## SQLite migration recovery

A schema migration is one transaction, so a failed one leaves the database as it was.
Opening the state refuses these cases before it changes anything:

| Symptom | Cause | Recovery |
| --- | --- | --- |
| `stored schema is newer than this binary supports` (`schema_newer`), or `stored records are newer than this binary writes` (`records_newer`) | An older binary was started on a database a newer one wrote. It would lose what it doesn't know | Run the newer binary again. To go back, use the older binary to [restore the bundle taken before the upgrade](#restoring-after-a-bad-release-or-lost-state). Never edit `user_version` or `record_format` |
| `unversioned nonempty database; explicit migration required` or `schema metadata mismatch` (`schema_unrecognized`) | The file isn't an Open Conduit database, or was altered by hand | Point `--data-dir` at the right directory, or restore the latest bundle |
| a `storage.json` error, such as `no backend "NAME" is built into this binary` (`storage_unavailable`) | The [storage choice](../domain-storage/#backend-lifecycle) is malformed or names a backend this binary lacks | Run a binary built with that backend, or fix `storage.json`. Nothing falls back to SQLite |
| a `storage.json: artifacts` error (`artifacts_unavailable`) | The artifact choice is malformed, or names a backend this binary lacks or a provider that won't start | Run a binary built with that backend, install the provider, or fix `storage.json`. Nothing falls back to the file store |
| `coordination state is in use by another owner` (`in_use`) | Another daemon or offline command owns the database, possibly through another state directory | Stop that owner first. Two state directories should never name the same database |
| `migration rolled back: …` | The upgrade failed part way (disk full, I/O) | Fix the cause and start again. If it keeps failing, restore the pre-upgrade bundle and report the defect |

Keep the old binary until you are sure of the upgrade.

## Corrupted-state diagnosis

Run `open-conduit state check [--json]` with the daemon stopped.
It never changes the state, and exits 1 when a check fails.
If a replicator keeps changing the database while it is read, the check refuses rather than report corruption, so stop the replicator and run it again.

| Check | Meaning |
| --- | --- |
| `lock` | Fails with `in_use_or_unsafe` when a daemon owns the directory or its permissions aren't owner-only |
| `socket` | A leftover socket from an unclean stop. The next start removes it |
| `database` | `schema_1` when the full integrity check passes. Otherwise `corrupt`, `open_failed` or a code from the table above, with the remedy |
| `artifacts` | Warns when referenced artifacts are missing, not counting what retention released on purpose |
| `timers` | The number of durable timers that resume on start |

For each scope it also gives Work by state, live executions, active waits, and whether the scope is `drained`, meaning that no attempt is in flight.

To recover:

1. Copy the whole state directory aside, with the daemon stopped.
2. If `database` fails, restore the newest bundle that `backup verify` accepts with `backup restore BUNDLE --in-place`, and start.
   You lose [what was committed after the bundle](#what-a-restore-to-an-earlier-point-loses) and no outside service still holds.
3. If only artifacts are missing, the coordination state is sound, and only those runs' content is lost.
   Every backup is refused while content is missing, so put the files back from a copy of `artifacts/`, or restore the latest bundle and lose what came after it.
4. A stale socket or lock needs nothing.
   Start the daemon.
