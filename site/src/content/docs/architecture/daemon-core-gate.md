---
title: "Daemon composition and the core gate"
description: "What open-conduit serve guarantees across restarts, reloads and crashes, how its host loop behaves, and the kill drills that prove it."
---

`open-conduit serve` is the long-running daemon.
It runs everything in one process: storage, routing, scheduling, timers, the toolbelt, extensions and the management API.
Its progress is all in storage, so it can be killed at any point and started again on the same state.

## Composition

`serve` finds its files in this order: a flag, then the environment, then the default.

| What | Flag | Environment | Default |
| --- | --- | --- | --- |
| Config file | `--config` | `OPEN_CONDUIT_CONFIG` | `${XDG_CONFIG_HOME:-$HOME/.config}/open-conduit/config.json` |
| State directory | `--data-dir` | `OPEN_CONDUIT_DATA_DIR` | `${XDG_STATE_HOME:-$HOME/.local/state}/open-conduit` |
| Management socket | `--socket` | `OPEN_CONDUIT_SOCKET` | `<state>/management.sock` |

`open-conduit serve --help` lists every other flag.
`--data-dir` and `--socket` go before `serve`.

- **One daemon per state directory.**
  The daemon takes an exclusive lock on the directory before it touches the database or the socket.
- **A config change needs no restart.**
  Work started after `config apply` returns uses the new config.
  Running attempts keep the config they started with, but a permission the new config takes away is gone at once.
- **An upgrade doesn't break a running turn.**
  Runs use a copy of `os` in `<state>/toolbelt`, which outlives the install it came from.
  When the install the daemon runs from is removed, as a package manager's upgrade does, the daemon stops so that its service manager can start the new version.
  If the copy can't be made or run, as on a `noexec` mount, runs use the install's own directory and the daemon logs a warning.
- **The lifecycle log** is `<state>/logs/lifecycle.jsonl`, readable only by its owner.
  It rotates at 10 MB and keeps the newest five old files.
- **Secrets stay out of telemetry.**
  Sensitive attributes are redacted, and so are the values an operation with a [secret output](../extensions/#secret-outputs) served.
  Lifecycle records never carry an executor's environment or payloads.

### The manual route handler

The `manual` handler routes what an operator sends, and only that.
An execution's emission, a timer's Event or a core Event can't create Work through it.

- An Event for existing Work, named by its ID or one of its keys, becomes that Work's input.
- An Event with a key no Work owns creates `manual.work` Work that owns the key.

To send one with a key, use `open-conduit events emit` with `--key-source` and `--key-external-id`.

### Host loop

One loop routes Events, fires timers, recovers attempts, starts Work and hands other duties on.
It runs every `--poll-interval` (1 second by default), and at once when something finishes or a new config is applied.
Repeating a pass is safe.

- **A slow provider or executor holds up only itself.**
  Whatever waits on another process runs beside the loop: launches, provider reads, controls, stops, package tasks and backups.
  At most eight sources are read at once, and controls go to at most sixteen Work at once.
- **Housekeeping gives way.**
  Retention, archiving, compaction and clean-up run beside the loop every `--retention-interval` (10 minutes by default), in small pieces with a rest after each.
  On a busy host it is housekeeping that slows down.
- **An idle daemon leaves storage alone.**
  When nothing is in flight, the loop reads storage only after a change or when something falls due, so many idle daemons can share one PostgreSQL server ([figures](../performance/#daemons-sharing-one-postgresql-server)).
  This delays nothing.
- **A slow pass shows.**
  `open-conduit doctor` has a `loop` check that warns when a pass took 5 seconds or longer and names the slowest part.
  Each pass is also measured as `open_conduit.host.pass.duration` and `open_conduit.host.phase.duration`.
- **A refused start is reported once**, not on every pass, with a code that says why ([waiting for a slot](../execution-scheduling/#waiting-for-a-slot)).

**Stopping.**
SIGINT and SIGTERM stop the daemon and leave running processes alone.
Their leases are released, so the next daemon adopts them at once.

**After a crash**, the dead daemon's leases last until they expire (`--lease-duration`, 1 minute by default), and only then are its attempts recovered.
Storage deliberately has no way to override a live lease.

**Proving a process stopped.**
When a run is cancelled, times out or can't be observed, the daemon has its executor stop the process and prove it ([recovery](../execution-scheduling/#recovery-and-relaunch)).
It keeps what the stopped turn wrote.
If the proof fails, the daemon logs a `stop` diagnostic and asks again after 30 seconds, then at growing intervals of up to 30 minutes, across restarts.
The Work can't start again until then, and is reported as `resource_held`.
A run in a sandbox or container is ended meanwhile, by [the host itself](../sandboxes/#host-side-lifecycle).

| `stop` code | What it means |
| --- | --- |
| `stop_unverified` | The executor couldn't show that the process stopped |
| `container_stop_unverified` | The container couldn't be shown to have stopped |
| `executor_cannot_prove_stop` | The executor has no way to prove a stop |

## Waits and declarations across recovery

- **A wait can name types alone.**
  A toolbelt `wait` with no keys covers every key its Work owns.
  Work that owns no key is given one of its own.
- **A crash doesn't lose a declaration.**
  A wait or outcome the turn declared is carried over when the attempt is recovered, and applied when it ends.

## Kill drills

`make drill` runs a real daemon and kills it with SIGKILL just before and just after each of its critical writes commits: accepting an Event, routing it, claiming an attempt, registering a wait, recording an outcome and firing a timer.
It also kills the daemon while a detached process runs.
Each time, a daemon restarted on the same state must reach the right end:

- The Event is accepted once and reaches one Work.
- No Work ever has two live attempts, and none is left live at the end.
- A process that was running is adopted, not launched again.
- Run history lists every attempt, and each one's telemetry stays in one trace across the restart.

Telemetry is held in memory, so records waiting when a daemon is killed can be lost.
Run history isn't.

The faults exist only in a build with the `faultinject` tag.
There, `OPEN_CONDUIT_FAULT=<boundary>:<before|after>[:<event type>]` arms one.
A drill's daemon is built with the race detector when the tests are, and a reported race fails the drill.

## All four workflows on one daemon

One drill runs issue work, a Slack conversation, scheduled jobs and issue reporting together on one daemon, with fakes in place of the outside services, and kills it twice.
It shows that:

- Work in different scopes progresses side by side, and Events and keys stay in their own scope.
- Waiting Work is still waiting after a restart, and wakes exactly once.
- With webhooks off, reconciling still finds a comment or a reply.
- A report about a report is stopped by the causal depth limit, without the extension's help.
- One retention rule and one run history cover every executor.
- No secret appears in any file the daemon writes, or in what the API returns for runs, Events and Work.
