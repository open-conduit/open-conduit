---
title: "Performance"
description: "Open Conduit's measured throughput, latency, recovery and growth, what limits them, what an operator can tune, and what has not been measured."
---

Open Conduit is a daemon for one operator's repositories, threads and schedules, running four agent turns and four jobs at once by default.
It is not a multi-tenant service.
These figures describe the machines they were measured on as much as the daemon, so compare figures only from the same host.
None of them is a promise.

## What is measured

Unless a section says otherwise, figures come from the **load host** on SQLite, in late November 2026, shortly before v7.2.0:

- a Google Compute Engine `c3-standard-8-lssd` (Intel Xeon Platinum 8481C, 8 dedicated vCPUs, 32 GB) with Debian 12 and Go 1.27.3
- the daemon's state on a 10 GB `pd-balanced` disk
- fakes in place of outside services and agents, and nothing else running

The [raw results](https://github.com/open-conduit/open-conduit/blob/open-conduit-attachments/863/6c78e3049972-oc-load-863-results.tar.gz?raw=true) are archived.

In short, on that host:

- A webhook delivery is acknowledged within 30 ms at the 99th percentile, at up to 200 a second.
- Routing keeps up at 10 deliveries a second, and trails by up to about 2.5 seconds at 50 and 200.
- Retained history doesn't slow routing or starting Work, up to a million Events.
- After a crash with 10,000 unrouted Events waiting, Work starts again in about 18 seconds.

## What limits throughput

- **One writer.**
  Every coordination write goes through one connection, one transaction at a time, and each waits for its commit to reach the disk.
  Disk sync time therefore sets the ceiling.
  Management reads, and so the web view and TUI, use separate connections and don't wait for the writer.
- **One host loop.**
  Routing, timers and starting Work run one after another in a pass.
  Whatever waits on another process (provider pages, launches, control requests, backups) runs beside it, so a slow provider doesn't hold up the pass.
- **At most 100 due timers a pass.**
  A large backlog of timers takes several passes.
  Unrouted Events are all routed in one pass, so nothing starts until a backlog of them is drained.
- **Extension calls inside a transaction.**
  Four calls hold the writer while an extension answers, for at most 250 ms each ([budget](#in-transaction-extension-calls)).
- **Slots.**
  Ready Work waits for a free agent or job slot.
- **The agents.**
  Each running agent turn is a process of its own, usually with its own workspace, and uses far more of a machine than the daemon does.

## What an operator can tune

| Setting | Default | Effect |
| --- | --- | --- |
| `settings.concurrency`, `settings.job_concurrency` | 4, 4 | agent turns and jobs at once ([capacity pools](../execution-scheduling/#capacity-pools)); a scope's `limits.concurrency` caps its share |
| `settings.reconcile_seconds` | unset | how often sources are read again: every 15 minutes when unset, and GitHub every minute if there is no webhook listener |
| `serve --poll-interval` | 1s | the longest gap between passes; new input starts one at once |
| `serve --lease-duration` | 1m | how long after a crash a running attempt waits to be recovered |
| `settings.kept_executions`, `settings.kept_finished_days` | 20, 14 | how much run content stays on disk |
| `settings.archive_finished_days` | off | moves finished Events out of the database ([event archive](../domain-storage/#event-archive)) |
| `serve --backup-interval`, `--backups-kept` | 24h, 7 | disk and read load of [scheduled backups](../recovery/#scheduled-backups) |
| `pool_max_conns` in a PostgreSQL location | 8 | the most connections a daemon's store opens |

The state directory belongs on a fast local disk.
Doctor's `loop` check gives the latest passes' median, 95th percentile and longest, and its `transactions` check gives how long writes waited for the writer and held it.
OpenTelemetry records both, along with the time from an Event to its attempt's start ([metrics](../observability-history/)).

## Event-ingress throughput

`make load-ingress` sends 400 signed GitHub and Slack deliveries at each rate, each opening a Work.
A delivery is acknowledged only once it is committed, and none was refused:

| Offered/s | Acknowledged/s | Acknowledged, p99 | Then routed, p50 | Then routed, p99 |
| ---: | ---: | ---: | ---: | ---: |
| 10 | 10.0 | 8.9 ms | 3.5 ms | 7.7 ms |
| 50 | 50.1 | 16.8 ms | 761 ms | 2.56 s |
| 200 | 199.2 | 29.5 ms | 1.99 s | 2.01 s |

## Scheduler latency

`make load-scheduler` submits 200 Events at 5 and at 20 a second, each starting a shell job that exits at once, over 1,000, 50,000 and 1,000,000 retained Events:

- An Event is routed in a median of 3 to 7 ms, and its Work's attempt is queued 7 to 45 ms after that.
- Launching the shell job takes about 30 ms.
- A pass takes a median of under 1 ms at 5 Events a second, and 3 to 13 ms at 20.
- The tail is worse.
  One run at 20 a second had a pass of 534 ms, and some Work waited over a second.

## SQLite contention

`make load-contention` runs the TUI's refresh, a loop of list requests and webhook deliveries together for a minute:

- Reads took a median of 4 to 6 ms, and at most 7.3 ms at the 99th percentile.
- A write waited a median of 2.8 ms for the writer (longest 29 ms) and held it for 0.6 ms (longest 14 ms).

`make load-writer` runs archiving, retention, compaction, a backup, deliveries, a source's scans, toolbelt calls and finishing runs at once on a large database, and fails if one write holds the database for a second.
On a busy 8-CPU Mac (load average about 30) in December 2026, with a 1.7 GB database, the longest:

- hold of the writer was 0.50 s
- wait for the writer was 1.2 s
- webhook delivery was 0.70 s
- toolbelt call was 0.33 s

## Large-queue recovery

`make load-recovery` kills the daemon with 100 attempts running, adds an outage's backlog of 10,000 unrouted Events over 1,000 Work and 1,000 due timers, and starts it once the attempts' leases have expired:

| From the start to | Time |
| --- | ---: |
| management API answering | 160 ms |
| first attempt started | 17.5 s |
| no unrouted Event left | 18.3 s |
| every due timer fired | 23.5 s |

Memory peaked at 151 MiB for the daemon and its packages.
Routing a backlog takes about 1.5 ms an Event, and the time grows in line with the backlog (`make bench-backlog`, measured to 10,000).
Add up to the lease duration (a minute by default) before attempts that were running are recovered after a crash.
After a graceful stop they are adopted at once.

## Resource consumption under concurrent load

**Idle** (`make load-idle`).
The daemon and its packages use about 130 MiB, whatever the history.
It used about 2% of one core, measured before idle passes stopped reading storage and not since.
Start-up grows with history: 80 ms with 1,000 Events and 5 s with a million.

**Full load** (`make load-soak`).
v7.2.0 ran 4 agent turns and 4 jobs for 4 hours, with a delivery every 2 seconds and the state on a local SSD ([raw results](https://github.com/open-conduit/open-conduit/blob/open-conduit-attachments/994/a42caa0fffc1-oc-994-soak-v7.2.0-ssd.tar.gz?raw=true)):

- Every delivery was acknowledged and the slots stayed full.
- The daemon used 1.2 cores and ended at 118 MiB, with a peak of 345 MiB.
  Its hourly median memory rose from 92 to 134 MiB.
- The daemon, its packages and the fake agents together peaked at 850 MiB.
  Real agents use much more.
- Processes, goroutines and open files stayed level.
- The database grew by 325 MiB an hour and run directories by about 950 MiB an hour, because the fakes finish Work far faster than real agents do.
  The state used about 6 GB in all.

**Size the disk for more than the database.**
Allow for run directories, artifacts, workspaces and [scheduled backups](../recovery/#scheduled-backups).
A daemon whose disk is full stops starting Work.

## History growth

The daemon keeps every Work, execution and Event for good, unless `settings.archive_finished_days` moves finished Events to the [event archive](../domain-storage/#event-archive).
Archiving also [returns their space](../domain-storage/#compaction).
Work, executions and each Event's acceptance record are kept either way.
Retention removes only [run content](../observability-history/#retention).

As a guide to size, one install took in about 20,000 Events in its first week.
50,000 Events of about 1 KiB make a database of 118 MiB, and a million make 2.4 GB.

`make bench-history` times the daemon's regular work against retained Events:

| | 1,000 Events | 50,000 | 1,000,000 |
| --- | ---: | ---: | ---: |
| Accept and route one Event | 3.0 ms | 3.0 ms | 2.9 ms |
| Look for unrouted Events, with none | 46 µs | 45 µs | 43 µs |
| Look for due timers and waits, with none | 196 µs | 183 µs | 181 µs |
| Retention sweep | 2.2 ms | 2.3 ms | 2.3 ms |
| List one Work's Events | 343 µs | 389 µs | 397 µs |
| List every Work | 241 µs | 7.1 ms | 159 ms |
| Make a backup, before it is read back | 42 ms | 1.94 s | 41.4 s |

What the daemon does on every pass follows the Work that is open, not the Work ever made.
These grow with history:

- **A backup,** at about 41 ms for each thousand Events, and about as long again to read it back.
  It runs beside the loop.
- **Start-up,** at about 5 ms for each thousand Events.
- **Listing or searching all Work.**
- **The bundle taken [before an upgrade](../recovery/#the-bundle-taken-before-an-upgrade).**
  `make bench-upgrade` measures it: about 40 seconds for a 2.2 GB database with 5,000 artifacts on a laptop.

## Operator views

The web view reads open Work, and closed Work a page of 50 at a time, so the cost of a page doesn't follow the closed Work ever made.
On an Apple M1 Pro in November 2026, with 5,000 closed Work and the machine heavily loaded, the open Work took 2.7 ms to read and a page of closed Work 27 ms.
A text search of closed Work took 564 ms, and grows with history because there is no text index.

A package that adds actions or panels is asked as a page loads, and a slow one delays the page.
Doctor names a package that keeps timing out.

## In-transaction extension calls

Four calls reach an extension while the host holds its transaction, so their speed is a budget that `make check` enforces:

| Budget for each call | Median | 95th percentile |
| --- | ---: | ---: |
| `make bench-extension` | 2 ms | 10 ms |
| `make check`, with the race detector | 10 ms | 50 ms |

A call over budget in three rounds running fails the test.
On a quiet Apple M1 Pro every median was at most 0.11 ms, and the slowest 95th percentile was 3.4 ms:

- `work_kind.trigger`, for input to a kind that has a trigger.
  Its cost follows the size of the pending input.
- `recurrence.next`, for a timer that recurs
- `dependency.filter`, for an Event a filtered dependency might want
- `emit.commit`, for each committed emission

`make protocol-prototype` measures the [extension transport](../extension-protocol/#transport-comparison) alone.

## One daemon on PostgreSQL beside SQLite

PostgreSQL is slower than SQLite for one daemon, because each read is a round trip to the server rather than a call in the process.
Choose it for [takeover](../recovery/#taking-over-on-another-host), not for speed.

`make load-on-postgres` runs the ingress, scheduler and recovery scenarios with the state in a `postgres:17` container.
Both backends ran on one laptop (Apple M1 Pro, 8 CPUs, 32 GB) in December 2026, at the code of v7.2.0, with the server on the same machine and other work running ([raw results](https://github.com/open-conduit/open-conduit/blob/open-conduit-attachments/1035/e1b7947196f1-oc-load-1035-report.tar.gz?raw=true)):

| | PostgreSQL | SQLite |
| --- | ---: | ---: |
| Recovery: 10,000 Events routed | 40.4 s | 8.95 s |
| Recovery: 1,000 timers fired | 1 m 15 s | 12.6 s |
| 50 deliveries a second: acknowledged | 50.1/s | 50.1/s |
| 50 deliveries a second: then routed, p50 | 1.09 s | 144 ms |
| 200 deliveries a second: acknowledged | 183/s | 200/s |
| 200 deliveries a second: then routed, p50 | 3.02 s | 539 ms |
| 5 Events a second: routed to queued, p50 | 33 ms | 27 ms |
| 20 Events a second: routed to queued, p50 | 8.41 s | 140 ms |
| Median pass | 13–18 ms | 1–3 ms |

The timer figure overstates the cost of a timer.
Most of it is the test's 100 running attempts renewing a 2-second lease, where the default is a minute.

## Daemons sharing one PostgreSQL server

Each daemon keeps its state in a schema of its own, and may have a standby.
`make load-postgres` runs pairs of a holder and a standby, idle and then with one Event a second for each holder.
On the same laptop and code, with the server sharing its CPUs:

| Pairs | | Events accepted/s | Holders' sessions, in all | Transactions/s | Server CPU |
| ---: | --- | ---: | ---: | ---: | ---: |
| 10 | idle | | 10 | 7.6 | 2.1% |
| 25 | idle | | 25 | 16.1 | 4.9% |
| 10 | busy | 10.0 | 10–31 | 757 | 46% |
| 25 | busy | 24.3 | 25–96 | 1,131 | 100% |

- **An idle holder keeps one session and a standby almost none.**
  A standby connects briefly every 5 seconds to ask for the lease.
- **Size `max_connections` for busy daemons,** at `pool_max_conns` plus 4 for the event archive, for each installation.
- **Transactions, not connections, load the server.**
  At 25 busy pairs a write waited a median of 85 ms for its turn, against 0.5 ms at 10.

## Running the measurements

The load targets drive the real daemon with fakes.
Run them on a quiet host, by hand.
Every release, and every dry run of one, runs two of them first: `make load-scale` and `make load-scale-postgres`.
They take the daemon through an upgrade's first day on a store of 500,000 Events, and the release stops if a step goes over its limit.
Each step's time, and the most memory used, are in the release run's summary.

| Target | Measures | Sized by |
| --- | --- | --- |
| `make load-ingress` | webhook deliveries at fixed rates | `OC_LOAD_RATES`, `OC_LOAD_DELIVERIES` |
| `make load-scheduler` | each step from an Event to a launched attempt | `OC_LOAD_RATES`, `OC_LOAD_EVENTS`, `OC_LOAD_HISTORY` |
| `make load-contention` | reads and deliveries together, then SQLite benchmarks | `OC_LOAD_DURATION` |
| `make load-writer` | the longest holds of the writer on a large database | `OC_LOAD_MB`, `OC_LOAD_SECONDS`, `OC_LOAD_ATTEMPTS`, `OC_LOAD_ITEMS` |
| `make load-recovery` | a crash and an outage's backlog | `OC_RECOVERY_EVENTS`, `OC_RECOVERY_WORK`, `OC_RECOVERY_TIMERS`, `OC_RECOVERY_RUNNING` |
| `make load-idle` | start-up, idle CPU and memory | `OC_LOAD_HISTORY`, `OC_LOAD_DURATION` |
| `make load-soak` | full load over time | `OC_SOAK_DURATION`, `OC_SOAK_INTERVAL` |
| `make load-scale`, `make load-scale-postgres` | what an operator does on the day of an upgrade, on a large store, each step with a limit | `OC_SCALE_PERCENT` |
| `make load-on-postgres` | ingress, scheduler and recovery on PostgreSQL | as those, and `LOAD_POSTGRES_SCENARIOS` |
| `make load-postgres` | many daemons on one PostgreSQL server | `OC_LOAD_DAEMONS`, `OC_LOAD_DURATION`, `OC_LOAD_SETTLE`, `OC_LOAD_BUSY_RATE` |
| `make bench-history` | regular work against retained history | `OC_HISTORY_SIZES` |
| `make bench-backlog` | draining unrouted Events | `OC_BACKLOG_SIZES` |
| `make bench-upgrade` | the bundle taken before an upgrade | `UPGRADE_BENCH_MB`, `UPGRADE_BENCH_ARTIFACTS`, `UPGRADE_BENCH_STATE` |
| `make bench-extension` | the in-transaction calls | |
| `make protocol-prototype` | the extension transport | |

The page reads behind the web view have no target: run `go test -run '^$' -bench BenchmarkRunsPageReads ./integration`, sized by `OC_WORK_SIZES`.

- **Reports.**
  The load targets append their tables to the file `OC_LOAD_REPORT` names.
  Raw measurements go to `OC_LOAD_RAW`, by default a directory beside the report.
- **State.**
  Each daemon's state goes under `OC_DRILL_ROOT`, `/tmp` by default.
  Keep that path short, because a Unix socket's path is limited to about 100 bytes, and give a long soak several gigabytes.
- **The soak fails** if the daemon stops starting ready Work, stops making passes or stops answering, and keeps its goroutine stacks and a doctor report.

## What has not been measured

- **Regressions.**
  On a pull request, only the extension-call budget runs, because a shared runner's timings are too noisy for the rest.
  A release also has the scale check above, whose limits are several times what a step takes, so it finds a step that has stopped scaling and not one that is a little slower.
- **Current code on the load host.**
  Its figures predate later changes to idle passes, start order and housekeeping.
- **Another quiet host.**
  The full set has run on one Linux machine, and never on a quiet Mac or on Arm Linux.
- **More than four hours.**
  The daemon's memory was still rising slowly at the end of the soak.
- **PostgreSQL on a server of its own,** managed or not.
  In every run the server shared a busy laptop with the daemons.
  Both PostgreSQL targets can use another server by running their tests with `OPEN_CONDUIT_TEST_POSTGRES` naming it, though its CPU is read only from a container `OC_LOAD_PG_CONTAINER` names.
- **PostgreSQL timer recovery with the default lease.**
- **Very many open Work at once.**
  Each pass reads all open Work, so its cost follows that number.
- **Real agents.**
  Every run uses fakes, so it says nothing about what agents cost a machine.
