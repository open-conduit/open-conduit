---
title: "Performance"
description: "What is known about Open Conduit's throughput, latency, contention, recovery and resource use, what has not been measured, and how each gap would be measured."
---

This page gathers the performance evidence for Open Conduit as it stands. Most of it is design bounds: defaults and limits set in code, and properties that follow from how the daemon is built. Less is measured: the extension transport, the calls the host makes to extensions inside its transaction, how the daemon's hot paths cost as history grows, and one full run of the load harness on a quiet host. Each section keeps the two apart, says plainly where nothing has been measured, and sets out the benchmark or load test that would produce the number.

Open Conduit is a single local daemon ([overview](../../start/overview/)). Its management API is served only on an owner-only Unix socket ([local transport](../config-management/#local-transport-discovery-and-authority)), and the [extension protocol](../extension-protocol/) has no consumers outside this project. The load it is built for is one operator's repositories, Slack threads and schedules, running at most four agent turns and four jobs at once by default ([capacity pools](../execution-scheduling/#capacity-pools)). It is not a multi-tenant service, and several pages state outright that they make no throughput claim: [storage contracts](../domain-storage/), [event ingress](../event-ingress/#bounded-scheduling-and-inspection) and [routing limits](../routing-lifecycle/#limits).

## What is measured

- **Cost against retained history.** [`history_bench_test.go`](https://github.com/open-conduit/open-conduit/blob/main/integration/history_bench_test.go) times the daemon's hot paths on real SQLite with 1,000, 10,000, 50,000 and 1,000,000 retained Events. One install took in about 20,000 Events in its first week, so 50,000 is a few weeks and a million a year or two. Routing, `Poll`, the live Work read and the capacity check are flat up to a million Events; the retention sweep and the full Work list grow with the Work ever made ([results](#history-growth)). Rerun it with (`OC_HISTORY_SIZES=1000,50000` picks sizes):

  ```sh
  make bench-history
  ```

- **Draining a backlog of unrouted Events.** [`backlog_drain_test.go`](https://github.com/open-conduit/open-conduit/blob/main/integration/backlog_drain_test.go) times the routing pass over 1,000 and 10,000 unrouted Events, the state an outage leaves ([results](#backlog-drain)). Rerun it with `make bench-backlog`.

- **The in-transaction extension calls, against a budget.** [`extension_budget_test.go`](https://github.com/open-conduit/open-conduit/blob/main/integration/extension_budget_test.go) times `work_kind.trigger`, `recurrence.next`, `dependency.filter` and `emit.commit`, the four calls the host makes to an extension process while it holds its coordination transaction, round trip through `extproc.Remote` to the notes example ([results](#in-transaction-extension-calls)). It is a gate, not just a number: `make check` runs it on its own after the integration shards, prints each round's numbers, and fails when a call's median or 95th percentile is over budget in three rounds running. Print the numbers without `-race` with:

  ```sh
  make bench-extension
  ```

- **Extension transport.** The transport's own figures come from the [transport prototype](https://github.com/open-conduit/open-conduit/tree/main/prototypes/transport), which ran one workload over JSON-RPC on stdio and over go-plugin/gRPC ([transport comparison](../extension-protocol/#transport-comparison)). For the chosen JSON-RPC transport: cold start 105 ms, warm restart 10 ms, version-mismatch refusal 6 ms, echo p50 32 µs and p99 61 µs, host callback 29 µs, a 16 MiB artifact in 64 KiB chunks at 143 MiB/s, cancellation seen by the extension in 173 µs, crash detected in 1.0 ms, and a 3.8 MiB binary. That is one representative run on darwin/arm64 with Go 1.27.3, without `-race`. Cold start varied between 100 and 350 ms across runs, and `-race` slowed everything by about 3×. It measures the transport alone, not the daemon. Rerun it with:

  ```sh
  make protocol-prototype
  ```

- **Upper bounds asserted by tests.** A few tests fail if something takes too long. They record pass or fail, not a duration:
  - [`TestPipelineNeverBlocksOnHungExporter`](https://github.com/open-conduit/open-conduit/blob/main/internal/telemetry/pipeline_test.go): 1,000 `Observe` calls behind a hung exporter, with a 4-record queue, finish in under 2 s.
  - [`TestExternalInTransactionTimeoutAndReentrancy`](https://github.com/open-conduit/open-conduit/blob/main/integration/extension_faults_test.go): a hung in-transaction extension call returns between 200 ms and 2 s (the deadline is 250 ms).
  - [`TestExternalIngressDurableAcceptanceAcrossCrash`](https://github.com/open-conduit/open-conduit/blob/main/integration/extension_faults_test.go): a push across an extension crash fails in under 5 s rather than hanging.
  - [`TestCommand`](https://github.com/open-conduit/open-conduit/blob/main/internal/config/secrets_test.go): a `cmd:` secret with a 200 ms timeout has its process group killed in under 3 s.
- **Volume in correctness tests, untimed.** [`TestSlackPushReconcileOverlapOneWork`](https://github.com/open-conduit/open-conduit/blob/main/integration/slack_test.go) pushes and reconciles 300 replies in one thread (150 under `-race`) and checks they become 301 distinct Events on one Work, each queued once. It shows correctness at that volume, not speed.
- **Informal observations.** Two code comments record timings that nobody measured systematically: the [Makefile](https://github.com/open-conduit/open-conduit/blob/main/Makefile) says the integration package takes about 8 minutes on hosted runners under `-race`, and [`slack_test.go`](https://github.com/open-conduit/open-conduit/blob/main/integration/slack_test.go) says the race-instrumented SQLite driver is about 30× slower per transaction.

- **The load harness.** [`load_scenarios_test.go`](https://github.com/open-conduit/open-conduit/blob/main/integration/load_scenarios_test.go) drives the composed daemon on real SQLite with fakes only, behind the `loadtest` build tag and outside `make check`. Each target appends its tables, headed with the host, Go version, commit and load average, to the file `OC_LOAD_REPORT` names:

  | Target | Measures | Sized by |
  | --- | --- | --- |
  | `make load-ingress` | Signed GitHub and Slack deliveries at fixed rates: acknowledged per second, and 2xx to `route.decided` | `OC_LOAD_RATES`, `OC_LOAD_DELIVERIES` |
  | `make load-scheduler` | Events at fixed rates over retained history: each lifecycle step, and the whole pass and its phases | `OC_LOAD_RATES`, `OC_LOAD_EVENTS`, `OC_LOAD_HISTORY` |
  | `make load-contention` | The TUI's refresh, a list loop and webhook pushes together, then the SQLite benchmarks | `OC_LOAD_DURATION` |
  | `make load-recovery` | A SIGKILL inside a route's transaction with attempts running, then an outage's backlog: time to first start, to drained and to every timer fired, and peak RSS | `OC_RECOVERY_EVENTS`, `_WORK`, `_TIMERS`, `_RUNNING` |
  | `make load-idle` | Start-up on retained history, idle CPU, memory across processes and disk by part | `OC_LOAD_HISTORY`, `OC_LOAD_DURATION` |
  | `make load-postgres` | N holders and N standbys, each pair in a schema of its own on one PostgreSQL server and each holder with an event archive in another, idle and then with Events arriving: the server's sessions (stores' and archives' apart), lease writes and transactions a second, its CPU, and each holder's write transactions' wait and hold | `OC_LOAD_DAEMONS`, `OC_LOAD_DURATION`, `OC_LOAD_SETTLE`, `OC_LOAD_BUSY_RATE` |
  | `make load-on-postgres` | `load-ingress`, `load-scheduler` and `load-recovery` with the daemon's state in a schema on a throwaway PostgreSQL server (`OC_LOAD_BACKEND=postgres`), to set beside their SQLite figures | as those targets, and `LOAD_POSTGRES_SCENARIOS` |
  | `make load-soak` | Full default capacity with signed webhook traffic: RSS, processes, goroutines, open files, CPU and the database, WAL and artifact sizes, with peak and slope | `OC_SOAK_DURATION`, `OC_SOAK_INTERVAL` |

  Every latency behind a table (each step, acknowledgement, route and read) and every soak sample is also written as CSV to the directory `OC_LOAD_RAW` names, by default beside the report (`load-report-raw/` for `load-report.md`). Each run's files carry its commit and start time in their names, and the report names them under the run's tables, so a table can be checked against its measurements however many runs a report holds. Beside them, each scenario's daemons keep their evidence, pass or fail, as `<scenario>-<commit>-<start>-daemon-<n>/`: the state's `logs/` (the lifecycle log and each package's log), the daemon's own output, and a doctor report taken before it stops, so a run on a host that is gone afterwards can still be read. The soak also fails, rather than passing on a peak, when a pool has ready Work and starts none of it for a minute while the host loop completes at least 20 passes, when the loop completes no pass for 2 minutes, or when the API answers none of its reads for 2 minutes. It checks every 10 s, and each of its reads gives up after 10 s, so a daemon that stops answering is reported rather than hanging the run. It then keeps a doctor report and stops the daemon with `SIGQUIT`, which writes every goroutine's stack to that output. A daemon that can't write starts no Work, which looks the same from outside, so the soak samples the free space on the state's filesystem and every stall names it. Each daemon's state goes under `OC_DRILL_ROOT`, by default `/tmp`. Keep it short (a run's sockets sit several levels down, and a Unix socket's path is limited to about 100 bytes), and on a host whose `/tmp` is a small disk point it at a bigger one: a 4 h soak filled what a 10 GB boot disk had free in 3 h 38 m. The soak's CPU figure includes the harness's own reads: the closed loop's four top-up reads a second, each sample's five, and the stall check's eight every 10 s. Run it on a quiet host: the figures describe the machine as much as the daemon, and a busy one measures its other work. `execution.queued` and `execution.started` are recorded by the same claim, so that step reads 0. The recovery drill crashes the daemon with the `faultinject` build and writes the outage's unrouted Events and due timers into the dead daemon's store. `make load-idle` reports context switches per second, which follow wake-ups without needing root but can overstate them. `make bench-history` also times a whole backup against retained history. These stay manual: a shared CI runner's timings are too noisy to gate on, and a soak takes hours.

  One full run is published in the sections below: a Google Compute Engine `c3-standard-8-lssd` in europe-west2 (Intel Xeon Platinum 8481C at 2.70 GHz, 8 dedicated vCPUs, 32 GB, Debian 12 on Linux 6.1, `TMPDIR` on the local NVMe SSD; each daemon's state directory was under `/tmp` on the 10 GB `pd-balanced` boot disk, which the harness used whatever `TMPDIR` said; the soak, run separately, had `/tmp` on the SSD and its own archive), Go 1.27.3, without `-race`, nothing else running, with a load average between 0.4 and 1.4 at the start of each step. It is the run's baseline, not a gate. Every report, step log, raw CSV and host note from it is in [the run's archive](https://github.com/open-conduit/open-conduit/blob/open-conduit-attachments/863/6c78e3049972-oc-load-863-results.tar.gz?raw=true) ([#863](https://github.com/open-conduit/open-conduit/issues/863)). Each table gives the commit it ran at; the harness changed between them only in what it records.

CI runs `make check` (split over parallel jobs), `make certify` and `make cross-build` ([`ci.yml`](https://github.com/open-conduit/open-conduit/blob/main/.github/workflows/ci.yml)). Apart from the in-transaction call budget, which `make check` enforces, all of them check correctness, and no CI job records a performance number.

## Event-ingress throughput

### Design bounds

- **Reconcile pages.** Defaults are 1,000 observations or direct Events per page, 10,000 staged items, 1,000 pages, 8 MiB per page and 32 MiB of staged bytes, with a 30 s page timeout and a 1-minute scan lease ([`NewIngress`](https://github.com/open-conduit/open-conduit/blob/main/internal/runtime/ingress.go); [bounded scheduling](../event-ingress/#bounded-scheduling-and-inspection)).
- **Reconcile pacing.** The daemon reads at most one page per due source at a time, on up to eight ingress workers at once (`ingressWorkers` in [`workers.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/bootstrap/workers.go)); a source still being read waits for a later pass. Failed or partial scans back off from 5 s, doubling up to the configured interval ([`retryDelay`](https://github.com/open-conduit/open-conduit/blob/main/internal/runtime/reconcile.go)). The default interval is `settings.reconcile_seconds`, 900 s ([configuration](../config-management/#version-1-schema-and-inheritance)).
- **Adapter pages.** A GitHub reconcile call stops after 25 detail reads or 10 s ([GitHub ingress](../github-extension/#ingress-and-canonical-identity)). A Slack call stops after 20 API calls or 10 s, and reads at most 50 pages of 200 replies per thread ([Slack reconcile](../slack-extension/#reconcile)).
- **Push bodies.** Management and schedule webhook bodies are capped at 1 MiB, except a toolbelt call to an extension operation at 14 MiB (`maxBody` and `bodyLimit` in [`server.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/management/server.go); [schedule webhooks](../schedule-extension/)). An extension protocol message is capped at 16 MiB (`MaxMessageBytes` in [`protocol.go`](https://github.com/open-conduit/open-conduit/blob/main/protocol/protocol.go)).
- **Causal limits.** Derived Events are limited to depth 32 and 128 per root per minute ([causal limits](../routing-lifecycle/#causal-limits); `normalizeCausalLimits` in [`causal.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/runtime/causal.go)).

### What the design implies

- Each push (one delivery, or one batch) commits in its own `BEGIN IMMEDIATE` transaction, and a webhook is answered only after that commit, so push throughput is bounded by serial SQLite commits at `synchronous=FULL` (see [SQLite contention](#sqlite-contention)).
- Acceptance, including derived acceptance, deduplicates through the `UNIQUE(source, delivery_id)` index ([`records.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/storage/sqlite/records.go)). Routing, `MarkRouted` and the routing pass read only unrouted Events, through a partial index on the unrouted backlog (`events_unrouted` in [`store.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/storage/sqlite/store.go)). Steps that need the latest sequence read it from the primary key.
- Event rows are never deleted. Retention removes artifact content and executor-private state, and keeps coordination history ([retention](../observability-history/#retention)). Retained history no longer changes the cost of routing an Event. Routing one Event reads only its Work's own unrouted input (`UnroutedInput`, through partial indexes on the backlog), so a backlog drains in time linear in its size ([backlog drain](#backlog-drain)).

### Measurements

Accepting and routing one Event that opens a new Work is flat against retained history: about 0.7 ms at 1,000, 10,000 and 50,000 Events. Before the unrouted index it took 31 ms, 283 ms and 1.35 s ([history growth](#history-growth)).

`make load-ingress` sends 400 signed deliveries at each rate, alternately a GitHub issue opening and a Slack message, each of which opens a Work, and times the 2xx and the time from it to the Event's `route.decided`. On the [load host](#what-is-measured), commit b08ddf5f, load average 2.2 at the start (the test binary had just been built):

| Offered/s | Acknowledged/s | Refused | Ack p50 | Ack p99 | 2xx → routed p50 | p95 | p99 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 10 | 10.0 | 0 | 4.0 ms | 8.9 ms | 3.5 ms | 5.0 ms | 7.7 ms |
| 50 | 50.1 | 0 | 5.3 ms | 16.8 ms | 761 ms | 2.33 s | 2.56 s |
| 200 | 199.2 | 0 | 5.4 ms | 29.5 ms | 1.99 s | 2.01 s | 2.01 s |

Acknowledgement keeps up at every rate, at most 30 ms at the 99th percentile, and nothing is refused, because a delivery is answered once its acceptance commits. Routing keeps up at 10/s. At 50/s and 200/s it falls behind acceptance by up to about 2 s while deliveries keep arriving, and catches up once they stop. A local check of the lifecycle log showed the delay between `event.accepted` and `route.decided` for GitHub and Slack Events alike, so it is the routing pass, not either adapter. Each delivery here opens a Work and starts an attempt; 50 a second is far above what one operator's repositories and threads send.

Two earlier runs at commits 49b320af and da318ee9 reported a p95 of 26 s at 10/s. That was the harness: it matched each Event to the first delivery whose key its delivery ID contained, so GitHub delivery 20 took the ack time of delivery 2. The run above matches exactly.

## Scheduler latency

### Design bounds

- **Loop cadence.** One host loop runs every `--poll-interval`, default 1 s ([`serve.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/cli/serve.go); [host loop](../daemon-core-gate/#host-loop)). Webhook acceptance, management requests, observed attempt ends and reloads nudge it to run at once (`poke` in [`daemon.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/bootstrap/daemon.go)). A nudge during a pass queues one more pass.
- **Per-pass limits.** `Scheduler.Poll` takes a limit of 1–200, and the daemon passes 100: at most 100 due timers, and at most 100 items in each of the retry/timeout Event, active Wait and expired-lease phases, rotated by a durable cursor ([`Poll`](https://github.com/open-conduit/open-conduit/blob/main/internal/runtime/timers_scheduler.go)). Pending Events are routed in pages of 200 until none are left.
- **Capacity.** `settings.concurrency` (default 4) bounds agent turns and `settings.job_concurrency` (default 4) bounds jobs ([capacity pools](../execution-scheduling/#capacity-pools); defaults in `settings` in [`config.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/config/config.go)). A scope's `limits.concurrency` caps the attempts running in it and its descendants, across both pools. `settings.admission_limit` and a scope's `limits.admission_limit`, where a config sets them (they have no default), cap the open Work a scope has admitted; Work beyond it is held until a place frees ([admission](../execution-scheduling/#admission)).
- **Leases.** Leases last `--lease-duration`, default 1 minute, and are renewed every third of that, about 20 s ([`loop.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/bootstrap/loop.go)). After a crash, running attempts are adopted only once their lease expires, so up to 1 minute later ([host loop](../daemon-core-gate/#host-loop)).
- **Retries.** Failures wait 300 s, then 600 s (`settings.retry_delays_seconds`). Usage-limit retries wait for the hold to end, 2 minutes past the reset, plus core's margin of up to 2 minutes, or 30 minutes if the reset is unknown ([Claude Code executor](../claude-code-executor/)).

### What the design implies

- The pass runs what only uses storage: routing, `Poll`, starting ready Work and subscription reconcile (up to a second of it a pass), one after another in one goroutine ([`loop`](https://github.com/open-conduit/open-conduit/blob/main/internal/bootstrap/loop.go)). They share the one writer connection, so running them side by side would gain nothing. The time from a webhook to a started attempt is therefore the rest of the current pass, plus routing, plus `Start`.
- What waits on another process runs on workers of its own ([host loop](../daemon-core-gate/#host-loop)): provider reconcile pages (up to eight sources at once), control dispatch (one worker per running Work, up to sixteen, each executor call bounded by half the lease, 30 s by default), package tasks, container and resource reconcile, stop follow-ups and backups. Housekeeping (retention, archiving, compaction and artifact collection) runs beside the loop too, in small pieces with a rest after each as long as the piece took. A slow provider page (up to its page budget, 10 s for GitHub and Slack, 30 s by default) or a hung inject therefore holds up neither the pass nor another source or Work. Twenty slow sources take three pages' time between them rather than holding the pass for over three minutes.
- The routing pass and `Poll`'s Event phase read only unrouted Events. `Poll`'s Wait and lease phases read only active Waits and unfinished attempts, its stop follow-up reads only the attempts whose resource exclusion is unconfirmed (and writes only for the finished ones), `startReady` and control dispatch read only unfinished Work, and the capacity check reads only unfinished attempts plus those whose resource exclusion is unconfirmed (a KV index the scheduler keeps, `core.scheduler.unexcluded`). So an idle pass follows the live set, not the Work and attempts ever made ([history growth](#history-growth)).
- An idle pass reads nothing. The phases that read storage run only while something is in flight, after a commit, when an obligation (a Timer, an ingress source's next read) comes due, or when the daemon nudges its loop; otherwise a pass would find what the last account of quiescence found ([host loop](../daemon-core-gate/#host-loop)). Work that arrives is still read on the next pass, so the time from a webhook to a started attempt is unchanged.
- Launches run off the pass: each claimed attempt is launched and observed by its own attendance (`attend` in [`loop.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/bootstrap/loop.go)), outside any transaction ([execution scheduling](../execution-scheduling/)), so a slow `claude -p` launch delays neither the pass nor any other Work, and holds no storage lock ([recovery](../recovery/)).

### Measurements

The parts of an idle pass that read history are measured against retained history ([history growth](#history-growth)): at a million Events the routing pass takes 18 µs, `Poll` 80 µs and the live Work read `startReady` and control dispatch each make 57 µs, about the same as at a thousand. Every `execution.started` and `execution.resumed` record carries `execution.start_latency_ms` from its trigger's acceptance (the `open_conduit.execution.start_latency` histogram, [metrics](../observability-history/)); no test measures it under load. The daemon times every pass and phase: doctor's `loop` check gives the latest 600 passes' median, 95th percentile and longest, for the pass and for each phase, and the OpenTelemetry meter records `open_conduit.host.pass.duration` and `open_conduit.host.phase.duration`.

`make load-scheduler` submits 200 Events through the management API at 5 and at 20 a second, each opening a Work bound to a shell job that exits at once, over 1,000, 50,000 and 1,000,000 retained Events, and reads each step from the lifecycle log. On the [load host](#what-is-measured), commit da318ee9 (`OC_LOAD_HISTORY=1000,50000,1000000`); `execution.queued` → `execution.started` reads 0 in every row, so it is left out:

| Retained Events | Events/s | Accepted → routed p50 / p95 / p99 | Routed → queued p50 / p95 / p99 | Started → launched p50 / p95 / p99 |
| ---: | ---: | --- | --- | --- |
| 1,000 | 5 | 2.8 / 3.5 / 6.5 ms | 44.8 / 45.5 / 46 ms | 27.2 / 32.2 / 38.7 ms |
| 1,000 | 20 | 4.0 / 8.2 / 11.5 ms | 10.1 / 15.4 / 18.5 ms | 27.2 / 31.7 / 32.9 ms |
| 50,000 | 5 | 2.9 / 3.4 / 6.1 ms | 41.1 / 41.7 / 42.2 ms | 27.7 / 32.0 / 33.9 ms |
| 50,000 | 20 | 6.6 / 45.2 / 200 ms | 11.3 / 503 / 1,220 ms | 27.8 / 93.7 / 311 ms |
| 1,000,000 | 5 | 3.0 / 3.6 / 6.5 ms | 25.5 / 26.4 / 26.6 ms | 27.1 / 31.8 / 32.9 ms |
| 1,000,000 | 20 | 3.5 / 8.9 / 13.8 ms | 6.9 / 13.9 / 17.3 ms | 30.9 / 37.3 / 40.2 ms |

The whole pass over the same runs (doctor, latest 600 passes):

| Retained Events | Events/s | Median | 95th percentile | Longest |
| ---: | ---: | ---: | ---: | ---: |
| 1,000 | 5 | 0.70 ms | 11.3 ms | 19.8 ms |
| 1,000 | 20 | 3.4 ms | 18.7 ms | 29.6 ms |
| 50,000 | 5 | 0.75 ms | 11.1 ms | 15.8 ms |
| 50,000 | 20 | 3.2 ms | 23.2 ms | 534 ms |
| 1,000,000 | 5 | 0.74 ms | 10.7 ms | 16.3 ms |
| 1,000,000 | 20 | 12.6 ms | 26.4 ms | 32.2 ms |

Retained history doesn't change the step latencies: a million Events cost the same as a thousand at either rate, and launching a shell job takes about 27 ms throughout. The pass is not quite flat. At 20/s its median at a million Events is 12.6 ms, against 3.4 ms at 1,000 and 3.2 ms at 50,000, and the phase that moves most is `Poll` (median 3.5 ms, against 0.6–0.7 ms). That doesn't follow history from run to run, though: in the earlier run at 49b320af, the 50,000-Event row at 20/s had the high median (11.9 ms) and the million-Event row didn't (3.9 ms). What sets it is unexplained. The 50,000-Event row at 20/s had one slow episode (a pass of 534 ms, with every phase's longest at 30–130 ms), which an earlier run of the same scenario at commit 49b320af, before the harness wrote raw CSVs, did not have: there routed → queued was 17 / 21.7 / 25.8 ms and the longest pass 37 ms. The table is the later run, since its raw measurements are kept. Routed → queued is slower at 5/s than at 20/s and moved between runs (17.9 ms and 44.8 ms at 1,000 Events), so load doesn't set it; nothing here measures what does. The pass and phase breakdown of every row is in the archive.

## SQLite contention

### Design bounds

- WAL mode and `synchronous=FULL` are required, not tuning options ([coordination backend](../sqlite-artifacts/#coordination-backend)).
- Each `Store` has one pooled connection for `Transact` (`SetMaxOpenConns(1)`) with a 5 s busy timeout (`busyTimeout` in [`store.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/storage/sqlite/store.go)). The daemon opens one `Store` on `conduit.db` ([`daemon.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/bootstrap/daemon.go)).
- Every `Transact` starts with `BEGIN IMMEDIATE`. No callback is retried ([`Transact`](https://github.com/open-conduit/open-conduit/blob/main/internal/storage/sqlite/store.go)). Management reads, and so the TUI's and the web view's, go through `View` instead: a deferred read transaction on one of up to four `query_only` reader connections (`readerConns`), which in WAL mode reads a committed snapshot without taking the writer's connection.
- Records are stored as JSON blobs. Indexes cover primary keys, correlation keys, the delivery key, Event sequence, unrouted Events, unfinished Work, unfinished Executions, active Waits, Executions by Work and the one-active-attempt rule. The unrouted, unfinished-Work and active-Wait indexes are partial indexes over a state in the JSON record, so they need no schema version change: they are created when the store opens, and a binary without them keeps them current. Waits by Work and Work by Scope are not indexed (the schema in [`store.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/storage/sqlite/store.go)). KV prefix listing compares a substring over the namespace rather than using a range ([`timers_kv.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/storage/sqlite/timers_kv.go)).
- Four extension callbacks run inside a transaction and are bounded at 250 ms (`InTransactionDeadlineMillis` in [`protocol.go`](https://github.com/open-conduit/open-conduit/blob/main/protocol/protocol.go); [in-transaction calls](../extension-protocol/#transactions-and-in-transaction-calls)). Every other host call to an extension or executor runs outside transactions.
- The TUI refreshes every 2 s (`interval` in [`tui.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/tui/tui.go)). Management lists take 1–200 items per page, default 50 ([API version 1](../config-management/#api-version-1)).

### What the design implies

- All coordination writes, and the runtime's own reads, are serialised through one connection in the daemon. There is no lock contention between SQLite connections in normal running; contention appears as goroutines queuing for the one connection. Operator reads don't queue there: up to four run at once on the reader connections, alongside whatever transaction holds the writer. The 5 s busy timeout matters only when another process opens the same file, and the daemon's exclusive state lock prevents that ([names and paths](../config-management/#names-paths-and-precedence)).
- So "SQLite contention" here means how long one transaction holds the connection. That time grows with the Work, Execution and Wait lists described above, and with the cost of a `synchronous=FULL` commit on the host's disk.
- A hung extension can hold the connection for at most 250 ms per in-transaction call.

### Measurements

`make load-contention` runs the TUI's 2 s refresh (its Work and Events reads), a management list loop and signed webhook pushes together for the default duration, through the management API. On the [load host](#what-is-measured), commit da318ee9:

| Reader | Reads | p50 | p95 | p99 |
| --- | ---: | ---: | ---: | ---: |
| TUI refresh (Work and Events) | 30 | 5.9 ms | 7.2 ms | 7.3 ms |
| Management list loop | 15,019 | 3.9 ms | 5.4 ms | 6.3 ms |

Alongside them 1,199 webhook deliveries were acknowledged. Over the latest 600 of 68,546 write transactions (doctor), a transaction waited a median 2.75 ms for the writer (p95 14.3 ms, longest 28.8 ms) and held it a median 0.63 ms (p95 2.6 ms, longest 14.1 ms). Reads on the reader connections stay in single milliseconds while the writer is busy, and no write waited as long as 30 ms.

`make load-writer` measures the writer on a large database: events of 8 KB, with archiving, retention, compaction, a backup, new dependencies on the whole history, webhook deliveries, toolbelt calls and finishing runs at once, over the runtime and SQLite without a daemon. It fails when a write holds the database for a second. Both sizes were run on an 8-CPU Mac already at a load average of about 30, and the first column is the code before [#1191](https://github.com/open-conduit/open-conduit/issues/1191), whose longest hold grows with the log:

| Longest | 200 MB, before | 200 MB | 1.7 GB |
| --- | --- | --- | --- |
| Hold of the writer | 4.8 s | 0.50 s | 0.50 s |
| Wait for the writer | 7.1 s | 2.3 s (compaction's) | 1.2 s |
| Toolbelt call | 7.1 s | 0.16 s | 0.33 s |
| Git sign-in | 12.0 s | 0.15 s | 0.29 s |
| Webhook delivery | 6.8 s | 0.48 s | 0.70 s |
| Finished run | 6.7 s | 0.28 s | 0.41 s |

The backup of the 1.7 GB database ran for all of its window and past it (92 s).

[`TestConcurrentFirstOpen`](https://github.com/open-conduit/open-conduit/blob/main/internal/storage/sqlite/store_test.go) (4 concurrent opens) and [`TestProductionSchedulerCapacityAcrossInstances`](https://github.com/open-conduit/open-conduit/blob/main/internal/runtime/scheduler_test.go) prove correctness under competing handles, not timing.

### To measure

- Go benchmarks in `internal/storage/sqlite`: `BenchmarkTransactEmpty` (the floor: `BEGIN IMMEDIATE` and `COMMIT` at `synchronous=FULL`), `BenchmarkAcceptEvent`, and `BenchmarkListEvents` at 10,000 and 100,000 rows. Run with `b.RunParallel` to show queueing on the single connection. Record ns/op and the p99 wait for the connection.
- The daemon times each write transaction, from requesting the connection to `BEGIN IMMEDIATE` succeeding and from there to `COMMIT` or rollback: the `open_conduit.storage.transaction.wait` and `.hold` histograms, and doctor's `transactions` check over the latest 600, which names those that held the writer for a second or longer. `make load-contention` reports them under mixed load (above).

## Large-queue recovery

### Design bounds

- After a crash, attempts are recovered once their 1-minute lease expires. After a graceful stop, leases are released and attempts are adopted at once ([host loop](../daemon-core-gate/#host-loop)).
- `Poll` recovers at most 100 expired attempts, fires at most 100 timers and handles at most 100 retry/timeout Events and Waits per pass, with a fair cursor. Pending Events are routed in full, in pages of 200, at the start of every pass ([`loop.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/bootstrap/loop.go)).
- Ready Work starts only as capacity allows: 4 agent turns and 4 jobs by default.
- Reconcile resumes from durable checkpoints, one page per source per poll, within the page limits above ([transactional snapshot generations](../event-ingress/#transactional-snapshot-generations)).
- A retention sweep runs every 10 minutes (`--retention-interval`) and expires at most 100 attempts per sweep. It keeps 20 per Work (`settings.kept_executions`), and none for Work finished more than 14 days ago (`settings.kept_finished_days`; [`retention.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/runtime/retention.go)). Without the age rule almost nothing expired: on one install after under a week, 203 Work had 787 runs, none had more than 20, and run directories and artifacts held about 400 MB.

### What the design implies

- A backlog of N due timers needs at least N/100 passes. Passes run back to back while nudges arrive, and otherwise one per poll interval, so at the default 1 s interval that is roughly N/100 seconds at best.
- A backlog of N unrouted Events is drained in the first pass. Each route reads its Work's own earlier input from storage's indexes, not the backlog, so the drain costs time linear in N (#705). Retained routed history adds nothing. Nothing new is routed until the pass has drained the backlog.
- No drill restarts the daemon with a large backlog. The [kill drills](../daemon-core-gate/#kill-drills) each use a handful of Work.

### Measurements

#### Backlog drain

[`backlog_drain_test.go`](https://github.com/open-conduit/open-conduit/blob/main/integration/backlog_drain_test.go) seeds real SQLite with N unrouted Events of about 1 KiB over N/10 interleaved threads, and times the routing pass that drains them: each thread's first Event opens its Work and the rest queue behind it. `TestBacklogDrainReadsEachWorksOwnInput` checks that no route reads more than 40 Event records from a backlog of 1,000, and that a store answering the read by scanning the backlog fails that bound. Before is the code as of #776, where each route read and decoded the whole backlog at least twice. After adds `UnroutedInput` and `UnroutedOfType` (#705). One run, darwin/arm64 (Apple M1 Pro), Go 1.27.3, without `-race`, 1 iteration before and 3 after:

| Events | Before | After | After, per Event |
| ---: | ---: | ---: | ---: |
| 1,000 | 7.0 s | 1.16 s | 1.16 ms |
| 10,000 | 709 s | 13.8 s | 1.38 ms |

Before, 10,000 Events took about 12 minutes, and 71 ms per Event on the daemon's only connection. Now each Event costs about the same at either size. Rerun it with (`OC_BACKLOG_SIZES=1000,50000` picks sizes):

```sh
make bench-backlog
```

#### Whole recovery

`make load-recovery` kills the daemon with SIGKILL inside a route's transaction (the `faultinject` build) while 100 attempts run, writes an outage's backlog into the dead daemon's store, 10,000 unrouted Events over 1,000 Work and 1,000 due timers, and starts it again once the attempts' leases have expired. On the [load host](#what-is-measured), commit da318ee9:

| Measure | Value |
| --- | ---: |
| Start to management API answering | 160 ms |
| Start to first `execution.started` | 17.5 s |
| Start to no unrouted Event | 18.3 s |
| Start to every due timer fired | 23.5 s |
| Peak daemon RSS | 90 MiB |
| Peak RSS, daemon and packages | 151 MiB |

The management API answers at once, but the first attempt starts only after the first pass has routed the backlog: that pass's route phase took 15.0 s, about 1.5 ms an Event, in line with the [backlog drain](#backlog-drain) benchmark. The 1,000 timers then fire at 100 a pass over the next five seconds. Doctor's breakdown of the nine passes after the drain is in the archive.

## Resource consumption under concurrent load

### Design bounds

- **Processes.** One daemon. One process per running attempt, up to `concurrency` + `job_concurrency` (8 by default); a Claude Code segment is one `claude -p` process ([Claude Code executor](../claude-code-executor/#a-segment)). One process per extension package something needs, bundled or installed, restarted with backoff from 100 ms to 30 s: the packages the config uses and those the host needs, not every package the release bundles ([running on demand](../extension-protocol/#loading)). Optionally one tunnel process ([operator setup](../operator-setup/)).
- **Goroutines.** One observer per running attempt, with a renewal ticker; one per telemetry exporter. The daemon composes the JSON log and OpenTelemetry exporters, the packages' exporters and, when usage reporting is on, the usage reporter ([`daemon.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/bootstrap/daemon.go)).
- **Memory bounds.** Each exporter queue holds 4,096 records and drops the oldest when full; batches are 128 records with a 10 s export timeout and 3 attempts ([export pipeline](../observability-history/#export-pipeline); [`pipeline.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/telemetry/pipeline.go)). The daemon flushes every 200 ms. An extension serves at most 64 requests at once, plus 16 reserved for stop and recovery calls, and refuses beyond that with `overloaded`; the `executor.wait` of a running attempt takes no slot; messages are capped at 16 MiB and artifact chunks at 256 KiB ([flow control](../extension-protocol/#flow-control)). Staged reconcile observations are capped at 32 MiB per scan. The daemon's per-subject diagnostic memory forgets an Event's, Work's or execution's code an hour after it was last reported.
- **Output and logs.** Extension stderr logs are truncated at 1 MiB ([`process.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/extproc/process.go)). Live run tails default to 64 KiB, at most 4 MiB ([`history.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/management/history.go)). A file moved through the toolbelt goes by reference, streamed into the artifact store, and is capped at 1 GiB (`runtime.DefaultMaxFileBytes`; [`toolbelt_files.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/runtime/toolbelt_files.go)); an extension reads it in 256 KiB chunks (`artifact.read`). A file an input carries inline as `content_base64` is capped at 10 MiB, what one protocol message carries once encoded (`MaxOperationFileBytes`). `cmd:` secrets get 10 s and 64 KiB ([secrets](../config-management/#secrets-and-process-environment)). Config files and request bodies are capped at 1 MiB.
- **Disk.** Workspaces are refused when a checkout would leave the disk more than 90% full, keeping at most 10 GiB free; a spare-workspace sweep runs every 6 hours ([disk safety](../workspaces/#disk-safety-and-the-spare-workspace-sweep)). Artifacts are kept for the newest 20 attempts of each Work.
- **Background intervals.** Resource reconcile every 5 s, executor maintenance every 30 s, retention every 10 minutes ([`daemon.go`](https://github.com/open-conduit/open-conduit/blob/main/internal/bootstrap/daemon.go)).

### What the design implies

- The large consumers are the executor processes, not the daemon: each agent turn is a full `claude` process with its own workspace checkout. Daemon memory has two parts: bounded buffers, and an unbounded part from the reads that still decode every record, which grows with the Work ever made. An idle pass reads only the live set ([scheduler latency](#scheduler-latency)); what still reads everything is `backup.Create` (every Execution) and the full Work and Execution lists that management reads. The retention sweep reads the live Work and what changed since its last run, artifact collection pages the artifact store, and Slack's `activeThreads` reads the live Work.
- `conduit.db` grows without bound unless `settings.archive_finished_days` is set, which moves finished Events to the [event archive](../domain-storage/#event-archive) and [returns the space](../domain-storage/#compaction). On a shared location Events [stay in the database](../domain-storage/#event-archive), so it keeps growing. Work, Executions and their metadata, and each Event's acceptance and route records in KV, are never deleted either way. Revoked and expired toolbelt tokens and finished executions' replay records are deleted a day later ([toolbelt](../toolbelt-management/)). On one install after under a week, Events held 36 MB of 115 MB (29,600 rows), KV 21 MB (93,000 rows, of which acceptance and route records were 57,000), and toolbelt tokens and replays about 2 MB. Each open runs `quick_check` rather than the full `integrity_check`, which also matches every index against its table, so startup grows more slowly with the database ([SQLite](../sqlite-artifacts/)). The store checkpoints beside its writer about every 1,000 pages ([SQLite](../sqlite-artifacts/)), and the WAL file cut back to 64 MiB when it is next reused (`journal_size_limit`), so one large transaction doesn't keep its disk space. Pending artifact streams left by a killed daemon and unreferenced artifacts stay on disk until removed by hand ([recovery and retention](../sqlite-artifacts/#recovery-and-retention)).

### Measurements

#### Idle daemon

`make load-idle` starts the daemon on 1,000, 50,000 and 1,000,000 retained Events and leaves it idle for the default window. On the [load host](#what-is-measured), commit da318ee9 (`OC_LOAD_HISTORY=1000,50000,1000000`):

| Retained Events | Start to API | Idle CPU | Daemon switches/s | Daemon RSS | Processes | RSS, all | `conduit.db` |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1,000 | 80 ms | 1.9% | 229 | 77 MiB | 2 | 128 MiB | 3 MiB |
| 50,000 | 318 ms | 1.9% | 231 | 74 MiB | 2 | 124 MiB | 118 MiB |
| 1,000,000 | 4.98 s | 2.0% | 223 | 77 MiB | 2 | 129 MiB | 2,379 MiB, WAL 8 MiB |

These figures are from before an idle daemon's passes stopped reading storage ([host loop](../daemon-core-gate/#host-loop)): each pass then read the live set. Idle CPU, wake-ups and memory don't follow retained history: an idle daemon reads only the live set. Start-up does, at about 5 ms per thousand Events, so a daemon on a million-Event store takes 5 s to answer. Switches are context switches a second from `/proc` over the idle window; they follow wake-ups but can overstate them. So an idle daemon costs about 2% of one core and 230 switches a second whatever its history.

#### Soak

`make load-soak` with `OC_SOAK_DURATION=4h` keeps 4 agent turns (a fake `claude` that streams output) and 4 jobs running, tops each scope up to 6 open Work as they finish, sends a signed webhook delivery every 2 s, and samples every 10 s. On the [load host](#what-is-measured) with `/tmp`, and so the daemon's state, bind-mounted on the local SSD, commit 593426ce (v7.2.0), load average 2.6 at the start, 1,440 samples over the full 4 h:

| Series | Start | Peak | End | Slope per hour |
| --- | ---: | ---: | ---: | ---: |
| Daemon RSS | 79 MiB | 345 MiB | 118 MiB | 16.0 MiB |
| RSS, daemon and descendants | 302 MiB | 850 MiB | 632 MiB | 77 MiB |
| Processes | 5 | 29 | 25 | -0.5 |
| Open Work | 0 | 16 | 11 | -0.2 |
| Goroutines | 37 | 68 | 60 | -0.6 |
| Open files | 45 | 59 | 55 | 0.2 |
| `conduit.db` | 0.1 MiB | 1,292 MiB | 1,292 MiB | 325 MiB |
| WAL | 0.9 MiB | 44 MiB | 44 MiB | 11.8 MiB |
| `artifacts/` | 0 MiB | 94 MiB | 94 MiB | 23.6 MiB |

The agent slots averaged 4.0 of 4 and the job slots 3.8 of 4 to the end, all 7,200 deliveries were acknowledged, and the daemon used 1.2 cores. Goroutines, open files and processes stay level, so nothing leaks a handle or a process at this rate. `conduit.db` grows by about 325 MiB an hour, because the soak finishes and replaces Work as fast as the fakes allow and Event rows and Work are never deleted (above). The daemon's RSS is the one series that drifts: its hourly median rose from 92 to 134 MiB, and in the fourth hour 34 of its 360 samples were above 250 MiB, up to 345 MiB, each spike falling back (118 MiB in the last sample). Doctor's last 600 passes had a median of 7.2 ms, a p95 of 330 ms and a longest of 2.8 s; of 5.66 million write transactions, the last 600 waited at most 173 ms for the writer and held it at most 434 ms. The report, raw samples, doctor report, disk usage every 10 minutes and the tail of the daemon's logs are in [the run's archive](https://github.com/open-conduit/open-conduit/blob/open-conduit-attachments/994/a42caa0fffc1-oc-994-soak-v7.2.0-ssd.tar.gz?raw=true).

Size the disk for more than the database. Besides `conduit.db`, the state's `executors/` directory grew by about 950 MiB an hour and reached 3.8 GiB, because the shell and Claude Code executors keep each finished run's directory until runtime retention expires its Execution, so a 4 h soak used about 6 GB of the state's filesystem in all. With the state on the 10 GB boot disk, earlier soaks at da318ee9 and at 593426ce filled it after 3 h 37 m and 3 h 38 m and stopped starting Work ([#994](https://github.com/open-conduit/open-conduit/issues/994)).

## History growth

Event rows are never deleted, so a daemon that runs for months carries every Event it has accepted. [`history_bench_test.go`](https://github.com/open-conduit/open-conduit/blob/main/integration/history_bench_test.go) seeds a real SQLite store with N Events of about 1 KiB, in threads of 25 Events. Every Event is routed to its thread's Work, and each thread's Work is finished by one attempt, so N/25 Work and Executions. Then it times:

- **Accept and route**: accept one Event for a new thread and route it, which opens its Work and queues the input.
- **Routing pass**: the host loop's `routePending` with nothing to route.
- **`Poll`**: one `Scheduler.Poll` pass with a limit of 100 and nothing due.
- **Work list**: the `ListWorks` read `startReady` makes each pass.

Before is the code as of #34, which read every Event in routing and in `Poll`. After adds the unrouted index and the lookups by delivery and latest sequence (#36). One run, darwin/arm64 (Apple M1 Pro), Go 1.27.3, without `-race`, 10 iterations before and 20 after:

| Pass | Events | Before | After |
| --- | ---: | ---: | ---: |
| Accept and route | 1,000 | 31 ms | 0.72 ms |
| | 10,000 | 283 ms | 0.72 ms |
| | 50,000 | 1.35 s | 0.70 ms |
| Routing pass | 1,000 | 6.1 ms | 23 µs |
| | 10,000 | 60 ms | 23 µs |
| | 50,000 | 303 ms | 27 µs |
| `Poll` | 1,000 | 6.1 ms | 0.23 ms |
| | 10,000 | 62 ms | 1.6 ms |
| | 50,000 | 299 ms | 7.2 ms |
| Work list | 1,000 | 0.11 ms | 0.10 ms |
| | 10,000 | 0.96 ms | 0.92 ms |
| | 50,000 | 4.8 ms | 4.7 ms |

Before, routing one Event at a year's history held the daemon's only connection for over a second, and an idle pass spent about 0.6 s reading Events, which also delayed management and TUI reads. Routing now allocates the same 81 KB at every size, where before it allocated 978 MB at 50,000 Events.

### Live reads at a million Events (#353)

Every seeded Work is finished, so the live set is the few Work the accept-and-route benchmark opens. Three more passes are timed:

- **Live Work**: the `LiveWorks` read `startReady` and control dispatch each make per pass, which replaced the full Work list.
- **Capacity**: `Scheduler.Capacity`, the read of the attempts holding a slot that `Start` makes for every claim.
- **Retention**: one `SweepRetention` with nothing to expire, every Work finished within `kept_finished_days`.

Before is the code as of #388, which read every Work, Execution and Wait in these paths. After adds the live reads, the unexcluded-attempts index and the retention markers. One run, darwin/arm64 (Apple M1 Pro), Go 1.27.3, without `-race`, 20 iterations:

| Pass | Events | Before | After |
| --- | ---: | ---: | ---: |
| Accept and route | 1,000 | 0.84 ms | 1.0 ms |
| | 50,000 | 0.77 ms | 0.82 ms |
| | 1,000,000 | 0.76 ms | 0.82 ms |
| Routing pass | 1,000,000 | | 18 µs |
| `Poll` | 1,000 | 0.20 ms | 88 µs |
| | 50,000 | 7.3 ms | 82 µs |
| | 1,000,000 | 171 ms | 80 µs |
| Work list (`startReady`, twice a pass) | 1,000 | 0.15 ms | 67 µs |
| | 50,000 | 4.7 ms | 59 µs |
| | 1,000,000 | 109 ms | 57 µs |
| Capacity (every claim) | 1,000 | 0.34 ms | 27 µs |
| | 50,000 | 17 ms | 27 µs |
| | 1,000,000 | 354 ms | 27 µs |
| Retention (every 10 minutes) | 1,000 | 0.45 ms | 0.19 ms |
| | 50,000 | 22 ms | 7.9 ms |
| | 1,000,000 | 502 ms | 190 ms |

Before, an idle pass at a million Events spent about 0.4 s of every second in `Poll` and the two Work lists, all holding the only connection, and each claim added a third of a second. After, the idle pass reads only what is live and costs the same at every size.

What still grew was the retention sweep, which read every Work record and its markers, and the projections, which read the full Work list; #707 below removed both.

### Retention and projections at a million Events (#707)

Two more passes, beside the retention sweep:

- **Projection reads**: what a settled projection pass reads of Work through the extension host, the scope's live Work and the finished Work changed since its cursor (two `state.works` queries), served in a View and encoded as the host sends them.
- **Projection full list**: the same pass before #707, every Work of the scope through `state.works`, encoded. The GitHub, tracker and Slack projections each made it every five seconds, holding the writer.

The retention sweep is timed as a running daemon makes it: an earlier sweep has counted the finished Work and the clock has moved on. One run, darwin/arm64 (Apple M1 Pro), Go 1.27.3, without `-race`, 20 iterations, on a machine busy with other work (so the smallest sizes are noisy):

| Pass | Events | Before | After |
| --- | ---: | ---: | ---: |
| Retention (every 10 minutes) | 1,000 | 0.19 ms | 7.1 ms |
| | 50,000 | 7.9 ms | 3.9 ms |
| | 1,000,000 | 190 ms | 2.1 ms |
| Projection (every 5 s, each projection) | 1,000 | 0.54 ms | 0.92 ms |
| | 50,000 | 20 ms | 0.77 ms |
| | 1,000,000 | 435 ms | 1.1 ms |

Before is the code as of #353 for retention and the full list for projections. Both now allocate the same at every size (41 KB a sweep, 40 KB a pass) where the full list allocated 183 MB at a million Events. The full `ListWorks` read alone, which retention and every projection made, took 167 ms at a million Events. `TestGitHubProjectionPassReadsTheLiveAndChanged` and `TestRetentionSweepReadsTheLiveChangedAndAged` bound the records each reads, against a store that answers every query from the whole list.

### On the load host, with backups (#863)

`make bench-history` on the [load host](#what-is-measured), commit da318ee9, 20 iterations (3 for backups). Every path is timed at 1,000, 10,000, 50,000 and 1,000,000 retained Events:

| Pass | 1,000 | 10,000 | 50,000 | 1,000,000 |
| --- | ---: | ---: | ---: | ---: |
| Accept and route | 3.0 ms | 2.7 ms | 3.0 ms | 2.9 ms |
| Routing pass | 46 µs | 44 µs | 45 µs | 43 µs |
| `Poll` | 196 µs | 182 µs | 183 µs | 181 µs |
| Live Work | 106 µs | 100 µs | 100 µs | 109 µs |
| Capacity | 49 µs | 47 µs | 48 µs | 50 µs |
| Retention | 2.2 ms | 2.2 ms | 2.3 ms | 2.3 ms |
| A Work's events | 343 µs | 363 µs | 389 µs | 397 µs |
| Usage feed | 792 µs | 796 µs | 814 µs | 795 µs |
| Projection reads | 1.15 ms | 1.13 ms | 1.26 ms | 1.16 ms |
| Full Work list | 241 µs | 1.52 ms | 7.1 ms | 159 ms |
| Projection full list (before #707) | 838 µs | 4.9 ms | 22.7 ms | 537 ms |
| Whole backup | 42 ms | 338 ms | 1.94 s | 41.4 s |

Every path the daemon takes on its own stays flat to a million Events. The full Work list, which only a management read of every Work makes now, and the old projection list still grow with history, as above. A whole backup grows linearly, at about 41 ms per thousand Events, so a million-Event store takes 41 s and allocates 170 MB; it runs on its own worker, not in the pass. The same paths take two to four times as long here as on the M1 Pro above (accept and route 2.9 ms against 0.8 ms, the routing pass 43 µs against 18 µs), so compare figures from the same host.

## Operator views (#523)

The web view's pages are management reads. Measured against a copy of one install's `conduit.db` (66,000 Events, most of them GitHub deliveries for no Work; 410 Work; 1,628 runs; 687 Waits), served by a daemon with that config's scopes but no extensions, so provider calls (actions and panels) cost nothing. Each page loaded 30 times in a row through `internal/web`'s handler, darwin/arm64 (Apple M1 Pro), on a machine busy with other agents, before and after the changes:

| Page | Before p50 | Before p90 | After p50 | After p90 |
| --- | ---: | ---: | ---: | ---: |
| Runs (`/`) | 1.47 s | 1.69 s | 77 ms | 112 ms |
| Needs you | 1.54 s | 1.76 s | 41 ms | 82 ms |
| Runs, closed group | 1.53 s | 1.62 s | 67 ms | 81 ms |
| A Work | 5.6 s | 6.0–7.9 s | 62–66 ms | 82–99 ms |
| A run's output | 45–55 ms | 72–78 ms | 43–47 ms | 68–72 ms |
| Config | 307 ms | 381 ms | 310 ms | 363 ms |

On a quiet machine the same pages took about 20 ms each after. What it took:

- **A Work's events** (`GET /v1/events?work_id=`) scanned the whole log: 3 s. `WorkEvents` reads them from two expression indexes, `events_work` and `events_routed_work`: 0.2 ms at 1,000 and at 50,000 Events in the history benchmark.
- **A scope's events** (an extension's `state.events`) read the whole log and worked out each Event's scope through Work, correlation and acceptance lookups: 3.7 s on a 73,392-Event store, 3.2 s of it the lookups. Each Event now records its scope at acceptance and `ScopeEvents` reads it from the `events_scope` expression index; `TestStateEventsFollowTheExtensionsScopes` bounds the Events the host reads, with a log-scanning store as the negative control.
- **Run lists** built every run's full record for each page of 200: 112 ms of storage work a page, nine pages to read them all. A page now builds only the runs it returns.
- **The world read** behind the Work and Needs you pages read every run on every load (6.6 MB of JSON, and only the oldest 1,000). It then read runs by Work, keeping a finished Work's in memory while its revision stood, so the first load after a restart read every Work's runs again, one request per Work, and could pass the view's 15 s call timeout ([#544](https://github.com/open-conduit/open-conduit/issues/544)). Now the world is the open Work alone, listed with its runs (`GET /v1/work?with=actions,panels,runs`, 50 a request), and a page asks for the closed Work it shows by its own query. The Work page's facets come from `GET /v1/work/facets`, cached for 30 seconds, and without a facet set they also give the Closed count. With a facet set, the count is the list's `total`. The Closed rows are one page of 50 with their runs, and "Show more" reads 50 more. So the default view reads no closed Work, warm or cold. The daemon answers each request through storage's Work queries (`QueryWorks`, `CountWorks`, `WorkFacets`, [#548](https://github.com/open-conduit/open-conduit/issues/548)): SQLite selects, orders and pages Work from expression indexes over the records (a page of Work in several states reads a page of each state and merges them), counts from the indexes without reading a record, and steps through the distinct scopes, sources and executors one index entry each. Each attempt records its executor, and storage keeps the latest one on its Work (`LatestExecutor`), so Work is selected by executor from an index range rather than by reading each candidate's attempts. `TestRunsPageReadsFollowTheirAnswer` bounds the Work records these requests read, with a store that reads every Work as the negative control.

`BenchmarkRunsPageReads` in `integration` times each request through the management API on SQLite. Each closed Work has four finished attempts, and 20 Work are open. One run, darwin/arm64 (Apple M1 Pro), 20 iterations, on a machine with a load average of about 90, so these are upper bounds. Before is the scan in process (#547), after is the index-backed queries:

| Request | 420 closed, before | 420 closed, after | 5,000 closed, before | 5,000 closed, after |
| --- | ---: | ---: | ---: | ---: |
| Open Work with runs (the world) | 7.3 ms | 5.3 ms | 49 ms | 2.7 ms |
| Facets (at most every 30 s) | 58 ms | 1.2 ms | 193 ms | 1.3 ms |
| Closed count with a facet | 4.9 ms | 5.6 ms | 54 ms | 7.5 ms |
| Closed page of 50 with runs | 45 ms | 37 ms | 110 ms | 27 ms |
| Closed search (`q`) | 79 ms | 117 ms | 668 ms | 564 ms |

The page's cost is now the 50 Work's runs, at either size. The search still grows with history: words are matched in process on every Work the other filters select, with each one's latest attempt for its outcome summary, because storage has no text index.
- **Reads queued on the writer.** Every read, the token check included, was a `BEGIN IMMEDIATE` transaction on the one connection, so a page's concurrent reads queued behind each other and the runtime. They now run as Views on reader connections.

- **Doctor** (#530), which the Config page runs on every load, read every attempt's state twice (for `resource_holds` and `pinned_executors`) and every retention record, all on the writer. It now reads the live attempts, the scheduler's index of attempts whose exclusion is unconfirmed and the retention ledger's pending list, through a View; only the storage probe still writes. Timed directly (`Diagnose` then `PinnedExecutorCheck`, 30 times in a row) on a fresh copy of the same install (1,684 runs, 67,680 Events), on a machine with a load average of 20–50: p50 435–504 ms and p90 0.77–5.5 s before, p50 5.2–5.4 ms and p90 26–409 ms after. The test `TestDoctorReadsOnlyOutstandingAttempts` seeds 300 finished, excluded attempts and fails if doctor reads their state.

Still slow or unmeasured:

- **Artifact content** finds an artifact's execution by reading every execution: about 18 ms per call.
- **Provider calls.** The list pages ask every open Work's action providers for actions and panels, within a 2 s provider timeout and a 4 s deadline. On the install measured, a third-party package's conversation panel read the whole event log on every call and hit the timeout, so the live pages took 4–5 s whatever the core costs. Management now remembers a call that timed out across requests and skips it until a probe off the request finds it answering ([#537](https://github.com/open-conduit/open-conduit/issues/537)), so only the first page after it starts timing out pays the timeout, and doctor names the provider.
- **Work annotations.** `GET /work/{id}` asked each annotating package for its annotations one after another, each bounded at 5 s, and remembered nothing, so on a loaded machine every read took 4–6 s, and the web view's world build made one such read for every ready or waiting Work. The annotators are now asked together under the view deadline, with provider health as above ([#545](https://github.com/open-conduit/open-conduit/issues/545)), and the world build reads with `annotations=runtime`, which asks no extension.

## In-transaction extension calls

Once every extension runs as a package ([#428](https://github.com/open-conduit/open-conduit/issues/428)), four of the host's calls into an extension happen while it holds its coordination transaction: `work_kind.trigger` on each routing pass with pending input for a kind with a trigger, `recurrence.next` on each timer firing, `dependency.filter` on each Wait match against a filtered dependency, and `emit.commit` on each committed emission (an operation's Event and the records written with it). The in-transaction deadline is 250 ms ([extension protocol](../extension-protocol/)), and the connection is the daemon's only one, so these calls are the hot path the transport adds.

The budget, per call, round trip from the host's adapter to the extension process and back, after 20 warm-up calls:

| | Median | 95th percentile |
| --- | ---: | ---: |
| Budget | 2 ms | 10 ms |
| Budget under `-race` (how `make check` runs) | 10 ms | 50 ms |

A round is 300 calls. A call over budget in three rounds running fails the test; one that answers wrongly (the trigger's fallback after an error, say) fails at once. The 99th percentile and the slowest call are logged, not gated: on a shared runner they belong to the scheduler and the garbage collector. `TestInTransactionRPCBudgetCatchesASlowCall` is the negative control. Each call's payload is realistic: the trigger is given four inputs of about 1 KiB of text, and each commit an annotation of about 240 bytes. A commit ID is used once, so each `emit.commit` call plans a fresh emission first (`operation.emit`, outside the transaction and the timing). `scripts/test-integration.sh` runs these tests alone once the four integration shards finish, so the daemon tests running beside a shard don't take the measurement.

One run, darwin/arm64 (Apple M1 Pro), Go 1.27.3, 300 calls, on a quiet machine. A reviewer's run on a busy machine under `-race` put the trigger's 95th percentile at 29 ms, more than half its 50 ms budget, which is why the tests run alone in CI:

| Call | Median | 95th percentile | Median, `-race` | 95th percentile, `-race` |
| --- | ---: | ---: | ---: | ---: |
| `work_kind.trigger` (4 inputs of 1 KiB) | 0.11 ms | 0.71 ms | 1.1 ms | 1.5 ms |
| `recurrence.next` | 0.10 ms | 1.4 ms | 0.43 ms | 0.55 ms |
| `dependency.filter` | 0.04 ms | 3.4 ms | 0.26 ms | 0.37 ms |
| `emit.commit` (one record) | 0.07 ms | 0.10 ms | 0.50 ms | 0.83 ms |

The trigger costs most because it carries the whole pending batch each way. Its first draft carried 1 KiB of NUL bytes per input, which JSON escapes to 6 KiB: that put its median at 0.8 ms and its 99th percentile at 28 ms. So a trigger's cost follows the size of its inputs' payloads, and a kind whose inputs are large pays for it on every pass.

## One daemon on PostgreSQL beside SQLite

`make load-on-postgres` runs the ingress, scheduler and recovery scenarios with the daemon's state in a schema on a `postgres:17` container. For a like-for-like comparison, the same scenarios were run on SQLite on the same host and commit straight afterwards. The host is darwin/arm64 (Apple M1 Pro, 8 CPUs, 32 GB, macOS 27.0), go1.27.3, without `-race`, at commit 64105090 ([#1019](https://github.com/open-conduit/open-conduit/issues/1019)). It is a laptop with the server on the same machine, and it was not quiet: other work held the load average between 6 and 50 across the runs. So set the two backends beside each other, not beside the [load host](#what-is-measured)'s figures. A managed server or a quiet separate host is still to measure.

### Scheduler

`make load-scheduler`'s 200 Events at each rate, over 1,000 and 50,000 retained Events (`queued → started` reads 0 on both):

| Retained | Events/s | Step | SQLite p50 | SQLite p99 | PostgreSQL p50 | PostgreSQL p99 |
| ---: | ---: | --- | ---: | ---: | ---: | ---: |
| 1,000 | 5 | accepted → routed | 1.4 ms | 5.5 ms | 24.6 ms | 391 ms |
| 1,000 | 5 | routed → queued | 7.9 ms | 10.9 ms | 38.7 ms | 10.1 s |
| 1,000 | 5 | started → launched | 47.7 ms | 119 ms | 148 ms | 1.3 s |
| 1,000 | 20 | accepted → routed | 15.6 ms | 50.4 ms | 205 ms | 511 ms |
| 1,000 | 20 | routed → queued | 1.14 s | 10.5 s | 15.6 s | 34.8 s |
| 1,000 | 20 | started → launched | 160 ms | 237 ms | 425 ms | 1.25 s |
| 50,000 | 5 | accepted → routed | 1.3 ms | 6.9 ms | 59.5 ms | 194 ms |
| 50,000 | 5 | routed → queued | 43.7 ms | 50.3 ms | 115 ms | 7.63 s |
| 50,000 | 5 | started → launched | 46 ms | 112 ms | 304 ms | 769 ms |
| 50,000 | 20 | accepted → routed | 16.4 ms | 49.8 ms | 139 ms | 416 ms |
| 50,000 | 20 | routed → queued | 1.07 s | 11.5 s | 15.5 s | 35.1 s |
| 50,000 | 20 | started → launched | 160 ms | 241 ms | 476 ms | 981 ms |

- The loop's median pass is about 1–2 ms on SQLite and 45–117 ms on PostgreSQL, with a p95 of up to 1 s and a longest of 8.6 s. Every phase costs more, because each read is a round trip to the server instead of a call into the process.
- At 5 a second both keep up at the median. PostgreSQL's 99th percentile reaches several seconds where SQLite's stays in milliseconds.
- At 20 a second both queue behind the four job slots. PostgreSQL waits about 15 s at the median to SQLite's 1 s: its slower passes start Work more slowly than Events arrive.
- Retained history changes little on either backend. The PostgreSQL run started at a load average of 50, so read its tails as an upper bound.

### Recovery

`make load-recovery`: a SIGKILL inside a route's transaction with 100 attempts running, then 10,000 unrouted Events over 1,000 Work and 1,000 due timers:

| Measure | SQLite | PostgreSQL |
| --- | ---: | ---: |
| Start to management API answering | 166 ms | 1.71 s |
| Start to first `execution.started` | 9.08 s | 1 m 49 s |
| Start to no unrouted Event | 9.2 s | 1 m 49 s |
| Start to every due timer fired | 13.5 s | 6 m 58 s |
| Peak daemon RSS | 95 MiB | 87 MiB |
| Peak RSS, daemon and packages | 175 MiB | 172 MiB |

On PostgreSQL the drain's passes took a median of 34 s and up to 1 m 48 s. Most of that was the poll phase (median 29 s) and the route phase (p95 1 m 22 s), so the backlog is worked through in a handful of very long passes. The first run on PostgreSQL failed: its 100 held attempts never all started, because launches kept losing the drill's 2 s execution lease (`lease lost while launching`). The run above is the second.

### Ingress

`make load-ingress` on SQLite, 400 deliveries at each rate:

| Offered/s | Acked/s | Refused | Ack p50 | Ack p99 | 2xx → routed p50 | p95 | p99 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 10 | 10.0 | 0 | 12.1 ms | 119 ms | 187 ms | 554 ms | 681 ms |
| 50 | 50.0 | 0 | 13.1 ms | 106 ms | 1.64 s | 3.36 s | 3.53 s |
| 200 | 191.9 | 0 | 27.1 ms | 237 ms | 2.83 s | 3.09 s | 3.11 s |

On PostgreSQL the scenario has no figures. In three runs every delivery was acknowledged and routed, but the daemon then failed to complete the harness's settling passes within 30 s: twice at 50 a second, and once at 10 a second with the load average near 30. The 10-a-second rate completed once, before the harness kept a finished rate's row when a later rate failed. That points to the same long passes as recovery: with a backlog of Work to start, a PostgreSQL pass takes seconds to tens of seconds ([#1033](https://github.com/open-conduit/open-conduit/issues/1033)).


## Daemons sharing one PostgreSQL server

### Design bounds

- Each daemon's state is a schema of its own on the shared server, and every lock and the instance lease are per schema ([PostgreSQL store](../domain-storage/#instance-lease)).
- A store opens at most `pool_max_conns` connections (eight by default), closes one unused for 30 s, and hands out the one used last. A holder renews its lease every 10 s; a standby asks for it every 5 s and closes its connections after each refusal ([what a daemon costs the server](../domain-storage/#instance-lease)).
- Transaction and statement poolers are refused at open, so the connection count is the daemons' own.

### What the design implies

- An idle holder keeps one session and a standby none between its attempts, so N installations with a standby each hold about N sessions while idle, not the 16N their pool bounds would allow.
- An idle holder's loop reads storage only after a commit, when an obligation comes due, or while something is in flight ([host loop](../daemon-core-gate/#host-loop)), so between its obligations it runs no transaction but its lease renewal: one every 10 s, and a standby's attempt every 5 s.

### Measurements

`make load-postgres` (`TestLoadPostgresDaemons`, in [`load_postgres_test.go`](https://github.com/open-conduit/open-conduit/blob/main/integration/load_postgres_test.go)) on darwin/arm64 (Apple M1 Pro, 8 CPUs), go1.27.3, without `-race`, with the daemons and a `postgres:17` container on the same host, on the change that added it. The host was not quiet (load average about 10), so take the CPU as an upper bound. Each window is 60 s, sampled each second, after a 75 s settle:

| Holders | Standbys | Holders' sessions | Per holder (most) | Standbys' sessions (most) | Lease writes/s | Transactions/s | Server CPU |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 10 | 10 | 10–10 | 1.00 | 0 | 1.0 | 157.0 | 5.0% |
| 25 | 25 | 25–31 | 1.24 | 0 | 2.6 | 390.6 | 9.3% |

- Sessions follow the stated footprint: one per idle holder, with a second for a moment when a renewal and a loop pass overlap, and none for a standby at any sample (an attempt holds its connection for a few milliseconds every 5 s).
- Lease writes are one renewal per holder every 10 s, as designed.
- Transactions are about 15.6 a second for each holder and its standby, nearly all the holder's idle loop (a standby's attempt is 0.2 a second). That, not connections, is what grows the server's CPU with the number of daemons: about 0.35% of one CPU per pair here.

The same scenario on the change that stopped an idle loop reading storage between its obligations ([host loop](../daemon-core-gate/#host-loop)), on the same host (load average about 9), over commit 34bbc58c:

| Holders | Standbys | Holders' sessions | Per holder (most) | Standbys' sessions (most) | Lease writes/s | Transactions/s | Server CPU |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 10 | 10 | 10–10 | 1.00 | 0 | 1.0 | 8.3 | 1.5% |
| 25 | 25 | 25–25 | 1.00 | 2 | 2.5 | 17.2 | 4.4% |

- Transactions are 0.83 and 0.69 a second for each holder and its standby, from 15.6: about twenty times fewer. What remains is the holders' renewals (0.1 a second each), the standbys' attempts and the harness's own sampling; the holders' loops read nothing while idle.
- The server's CPU fell from 5.0% to 1.5% for 10 pairs and from 9.3% to 4.4% for 25, so most of what an idle pair now costs it is the server's own background work and the standby's attempts.
- Sessions are unchanged: an idle holder keeps the one its renewals use. A standby was seen with two once, mid-attempt.

#### With work arriving, and an archive's pool

The same scenario with an event archive for each holder in a schema of its own, idle and then with work arriving ([#1019](https://github.com/open-conduit/open-conduit/issues/1019)). In the busy window every holder takes 1 Event a second, each opening a Work whose shell job finishes at once, while a reader lists its Events and Work every 2 s, as the TUI does. Every Event read is answered across the live log and the archive. The run was on the same laptop as the [comparison above](#one-daemon-on-postgresql-beside-sqlite), commit 64105090, load average about 9, with 60 s windows after a 75 s settle:

| Holders | Standbys | Holders' sessions | Per holder (most) | Archives' sessions (most) | Standbys' sessions (most) | Lease writes/s | Transactions/s | Server CPU |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 10 | 10 | 10–10 | 1.00 | 0 | 1 | 1.0 | 7.6 | 1.6% |
| 25 | 25 | 25–25 | 1.00 | 0 | 4 | 2.5 | 16.5 | 4.3% |

| Holders | Events/s each | Events accepted/s | Holders' sessions | Per holder (most) | Archives' sessions | Per archive (most) | Standbys' sessions (most) | Transactions/s | Server CPU |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 10 | 1 | 9.9 | 10–48 | 5 | 0–10 | 1 | 0 | 784.4 | 74.5% |
| 25 | 1 | 16.6 | 25–200 | 8 | 0–25 | 1 | 8 | 810.9 | 111.2% |

Write transactions in each holder's doctor `transactions` check at the end of the busy window (its latest 600, as `open_conduit.storage.transaction.wait` and `.hold` record them):

| Holders | Wait median (median holder) | Wait p95 (worst holder) | Wait longest | Hold median (median holder) | Hold p95 (worst holder) | Hold longest |
| --- | --- | --- | --- | --- | --- | --- |
| 10 | 1.8 ms | 30.7 ms | 85.8 ms | 2.9 ms | 33.8 ms | 120 ms |
| 25 | 95.7 ms | 269 ms | 610 ms | 19.9 ms | 112 ms | 425 ms |

- **Idle, an archive holds no session.** Its pool closes connections after the store's idle limit and nothing renews through it ([what a daemon costs the server](../domain-storage/#instance-lease)). The idle figures match the run above.
- **Busy, an archive holds one.** The reader's Event lists use at most one archive connection per holder, so an archive's busy footprint at this load is one session, well within its bound of four.
- **Busy, a holder's store uses up to its pool's bound.** At 10 pairs a holder held at most 5 sessions and the holders together 48. At 25 pairs every holder reached `pool_max_conns` (8), for 200 sessions in all. Size `max_connections` for `pool_max_conns` + 4 for each busy installation, not for the idle figure.
- **Transactions per Event are many.** At 10 pairs the server answered about 80 transactions for each Event accepted. Those were the loop's passes, which now read storage on every pass because something is in flight, plus the job's toolbelt calls and the reader. That, not connections, is what loads the server.
- **25 busy installations saturated this host.** The server used more than one CPU. Holders accepted 16.6 of the 25 Events a second offered, because each submission waited for the one before it. A write waited a median of 96 ms for the holder's writer, against 1.8 ms at 10 pairs. The figures describe this laptop with the daemons and the server sharing its CPUs, not a dedicated server.

### Round trips under the writer lock

[#1033](https://github.com/open-conduit/open-conduit/issues/1033) traced the long passes with `pg_stat_statements` and the server's statement log during the drain and the timer phase. No query is slow: every lookup takes 0.01–0.05 ms on the server, and no plan or index is at fault. The time goes on round trips made while the writer lock is held, about 0.3–1 ms each on this host, where SQLite's reads are calls in the process. A lease renewal took fifteen. The drill's 100 held attempts renew a 2 s lease about 150 times a second, which on PostgreSQL nearly saturates the one writer, so the loop's transactions queued behind them: in one 4 s window of the timer phase the writer committed 346 renewals and fired no timer. Writers waiting on the server's lock also held every connection of the pool, so reads waited too.

The store now queues its writers in the process, opens a transaction in one round trip, answers repeated lookups within a transaction from memory and writes an Execution in one statement ([PostgreSQL store](../domain-storage/)). A renewal takes seven round trips, and a routed Event's statements 22 where they took 38. `make load-recovery` on the same host, run on one afternoon with other work holding the load average between 10 and 30:

| Measure | PostgreSQL before | PostgreSQL after | SQLite |
| --- | ---: | ---: | ---: |
| Start to no unrouted Event | 1 m 44 s | 1 m 3 s | 6.43 s |
| Start to every due timer fired | 6 m 6 s | 4 m 54 s | 13.5 s |
| Poll phase, median pass | 29.2 s | 16.6 s | 519 ms |

`make load-scheduler` after the change has PostgreSQL's median pass at 24–35 ms, and `routed → queued` at 20 a second still at a median of 12.2 s. `make load-ingress` still fails its settling passes at 10 a second. What remains is passes that make a transaction, or a read under the writer lock, for each item of a backlog: starting Work reads every live Work and its pending input in one write transaction, the poll phase makes two transactions per due timer, and routing makes three per Event.

### The loop's reads and the renewals

The runtime then stopped making a transaction, or a read under the writer lock, for each item of a backlog ([#1033](https://github.com/open-conduit/open-conduit/issues/1033)):

- **Reads off the writer.** What the loop only reads to choose its work goes through a `View`: the start pass's choice of ready Work, `Claim`'s first read, the poll's and `Timers.Due`'s choice of items, and `Route`'s backoff, snapshot and earlier-input reads, each checked again by the transaction that writes ([daemon](../daemon-core-gate/), [routing](../routing-lifecycle/), [timers](../timers-waits/)).
- **One read where there was one per item.** The start pass reads the input queue once rather than once per Work, and capacity once rather than in every claim: with more ready Work than slots, each pass had claimed every one only for capacity to refuse it under the writer ([capacity](../execution-scheduling/#capacity-pools)). The poll's and the due timers' cursors are written once a round stops rather than after every item.
- **Renewals share a transaction.** Renewals that arrive while one is being written go in the next transaction together ([recovery and relaunch](../execution-scheduling/#recovery-and-relaunch)). The drill's 100 attempts had made about 76,000 of a recovery run's 119,000 write transactions.
- **Fewer reads per Event.** An Event's accepted scope comes from its record, and PostgreSQL keeps other KV entries' lookups across a KV write ([PostgreSQL store](../domain-storage/)). A routed Event now takes one `View` of about five statements and one write transaction of about nine round trips.

PostgreSQL now and SQLite were run on the same host and commit (8f738f90), with the load average between 3 and 8; the earlier PostgreSQL columns are the runs above:

| `make load-recovery` | PostgreSQL before #1033 | PostgreSQL after the store's fix | PostgreSQL now | SQLite |
| --- | ---: | ---: | ---: | ---: |
| Start to no unrouted Event | 1 m 44 s | 1 m 3 s | 38.1 s | 11.6 s |
| Start to every due timer fired | 6 m 6 s | 4 m 54 s | 1 m 4 s | 11.5 s |
| Poll phase, median pass | 29.2 s | 16.6 s | 3.15 s | 350 ms |

| `make load-ingress`, 400 deliveries | PostgreSQL acked/s | 2xx → routed p50 | p99 | SQLite acked/s | 2xx → routed p50 | p99 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 10/s | 10.0 | 351 ms | 895 ms | 10.0 | 1.7 ms | 8.9 ms |
| 50/s | 50.1 | 1.35 s | 2.61 s | 50.0 | 132 ms | 338 ms |
| 200/s | 176.4 | 2.99 s | 3.14 s | 198.7 | 507 ms | 722 ms |

`make load-scheduler`, `routed → queued` (median and p99) over 1,000 retained Events, and the loop's median pass:

| Events/s | PostgreSQL | SQLite |
| ---: | ---: | ---: |
| 5 | 46 ms, 55.5 ms | 23.2 ms, 25.4 ms |
| 20 | 6.16 s, 20.2 s | 143 ms, 11.3 s |
| Median pass | 13–18 ms | 1–2 ms |

All three scenarios now pass on PostgreSQL, ingress for the first time. Recovery is still about three times SQLite's for the drain and five and a half times for the timers. The writer is no longer the bottleneck there: during the drain it is busy about 0.4 s in each second. The time goes on the round trips of routing one Event, then firing one timer, after another, about 3.5 ms an Event where SQLite takes about 1 ms. Each Event's route still commits in a transaction of its own, and so does each timer's firing.

### A timer's firing

[#1037](https://github.com/open-conduit/open-conduit/issues/1037) traced one firing with the server's statement log. It took 26 round trips, BEGIN and COMMIT included, and two changes took nine of them away:

- **The firing reads its own Work's Waits, or none.** `Timers.Fire` read every Wait in the store, under the writer lock, to find one whose timeout was the timer. It now reads the Waits of the Work a `core.wait.timeout` timer's Event names, and none for any other timer ([timers and waits](../timers-waits/)). That was one round trip in the drill, which seeds no Waits, but on either backend its cost grew with the Waits ever made rather than the live set.
- **The store remembers the rows a transaction writes.** A lookup of an Event by its ID or its delivery, or of a timer, is answered from memory once the transaction has written that row, as a KV entry's already was. So acceptance doesn't read back the Event it inserted, the storage `FireTimer`'s check that its Event is accepted makes no round trip, and neither do the reads that follow the firing. A lookup of an Event that isn't there is one statement over the live Events and the tombstones where it was two. A firing whose Event is accepted already is the timer's delete alone, without a savepoint around it.

A firing is now 17 round trips. `make load-recovery` didn't move for it. On the same host and night, with the load average between 12 and 15:

| `make load-recovery` | PostgreSQL before (974f0a2e) | PostgreSQL after | SQLite after |
| --- | ---: | ---: | ---: |
| Start to no unrouted Event | 37.8 s | 43.7 s | 11.6 s |
| Start to every due timer fired | 1 m 25 s | 1 m 23 s | 11.5 s |
| Poll phase, median pass | 4.5 s | 4.05 s | 408 ms |

The statement log of a whole run shows why. From the first timer fired to the last, the 1,000 firings' transactions took about 13% of the time, 8.8 ms each with every statement logged. The largest share, about 42%, went to the drill's 100 held attempts renewing their 2 s lease: about three transactions a second of some 250 statements each, about 145 ms under the writer lock. Routing the Events the timers published took about 11%. So the drill's timer figure on PostgreSQL mostly measures renewals of a lease thirty times shorter than the default one minute, and a pass's other work between each hundred timers, not what a firing costs.

### All three scenarios after #1033 and #1037

`make load-on-postgres`, then `make load-ingress`, `make load-scheduler` and `make load-recovery` on SQLite straight afterwards, all on the same laptop and commit (593426ce), with the server in a `postgres:17` container beside the daemon ([#1035](https://github.com/open-conduit/open-conduit/issues/1035)). The load average was between 6 and 11 at the start of each scenario, except PostgreSQL's scheduler run, which started at 24. The report, its raw CSVs and the step log are in [the run's archive](https://github.com/open-conduit/open-conduit/blob/open-conduit-attachments/1035/e1b7947196f1-oc-load-1035-report.tar.gz?raw=true).

| `make load-recovery` | PostgreSQL | SQLite |
| --- | ---: | ---: |
| Start to management API answering | 1.14 s | 169 ms |
| Start to first `execution.started` | 40.4 s | 8.9 s |
| Start to no unrouted Event | 40.4 s | 8.95 s |
| Start to every due timer fired | 1 m 15 s | 12.6 s |
| Poll phase, median pass after the drain | 4.02 s | 425 ms |
| Peak RSS, daemon and packages | 188 MiB | 175 MiB |

| `make load-ingress`, 400 deliveries | PostgreSQL acked/s | Ack p99 | 2xx → routed p50 | p99 | SQLite acked/s | Ack p99 | 2xx → routed p50 | p99 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 10/s | 10.0 | 53 ms | 280 ms | 721 ms | 10.0 | 10.2 ms | 1.7 ms | 11.7 ms |
| 50/s | 50.1 | 40.9 ms | 1.09 s | 1.72 s | 50.1 | 34.1 ms | 144 ms | 327 ms |
| 200/s | 183.3 | 187 ms | 3.02 s | 3.53 s | 200.3 | 45.4 ms | 539 ms | 779 ms |

`make load-scheduler`, `routed → queued` (median and p99), and the loop's median and p95 pass:

| Retained | Events/s | PostgreSQL | SQLite |
| ---: | ---: | ---: | ---: |
| 1,000 | 5 | 33.1 ms, 67.5 ms | 26.9 ms, 30.1 ms |
| 1,000 | 20 | 8.41 s, 21.4 s | 140 ms, 12.0 s |
| 50,000 | 5 | 15 ms, 62.7 ms | 17 ms, 22.5 ms |
| 50,000 | 20 | 9.87 s, 23.9 s | 128 ms, 12.3 s |
| | Pass median, p95 | 13–18 ms, 37–368 ms | 1–3 ms, 16–89 ms |

- All three scenarios pass on PostgreSQL. Recovery is 4.5 times SQLite's for the drain and 6 times for the timers, about where [#1033](#the-loops-reads-and-the-renewals) and [#1037](#a-timers-firing) left it on this host.
- At 5 Events a second the two backends now start Work equally fast. At 20 a second both queue behind the four job slots, but PostgreSQL's median wait is about 9 s to SQLite's 0.14 s, because its passes start Work more slowly than Events arrive.
- Ingress acknowledges at the offered rate on both up to 50 a second. At 200 a second PostgreSQL acknowledges 183 and routes each delivery in about 3 s, against SQLite's 200 and 0.5 s.
- These are still a laptop's figures, with the server competing with the daemon for its CPUs. They show where PostgreSQL stands against SQLite on current code, not what a dedicated server costs.

`make load-postgres` ran straight afterwards at the same commit, [with work arriving](#with-work-arriving-and-an-archives-pool) as before. It started at a load average of 7, and the load average had reached 39 by the end of the 25-pair busy window. Idle, the figures match the earlier runs: 7.6 and 16.1 transactions a second, with the server's CPU at 2.1% and 4.9%. Busy:

| Holders | Events accepted/s | Holders' sessions | Per holder (most) | Transactions/s | Server CPU | Wait median (median holder) | Wait p95 (worst holder) | Hold median (median holder) |
| ---: | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 10 | 10.0 | 10–31 | 4 | 756.7 | 46.3% | 0.48 ms | 10.3 ms | 1.8 ms |
| 25 | 24.3 | 25–96 | 4 | 1130.8 | 100.4% | 85 ms | 222 ms | 26.7 ms |

- 25 busy holders now accept 24.3 of the 25 Events a second offered, where they accepted 16.6, and no holder used more than 4 of its 8 connections, so all of them together held 96 sessions rather than 200. The writer queue in the process keeps waiting writers from taking the pool.
- The server still uses about one CPU for 25 busy installations. Transactions per Event accepted fell from about 49 to 47 at 25 pairs and from 79 to 76 at 10.

### To measure

- A managed server (RDS, Aurora, Cloud SQL), or a self-hosted one on a separate quiet machine, so its CPU is the server's alone and the daemons don't compete with it. Every figure on this page so far has the server in a container on the daemons' own host. `make load-postgres` and `make load-on-postgres` run against any server once `OPEN_CONDUIT_TEST_POSTGRES` names it, though the server CPU figure needs `OC_LOAD_PG_CONTAINER`.

## Gaps

- On PostgreSQL, recovery from an outage's backlog takes four and a half to six times as long as on SQLite: 40 s to route 10,000 Events and 1 m 15 s to fire 1,000 timers, against 9 s and 12.6 s ([figures](#all-three-scenarios-after-1033-and-1037)). Work also waits longer for a slot at 20 Events a second, and an Event takes longer from delivery to routed. The cause is round trips, not slow queries: the store's share and the loop's per-item transactions are cut, and each routed Event and each fired timer still commits in a transaction of its own, one after another. A firing itself is 17 round trips, from 26, and is a small part of the timer figure: most of it is the drill's 100 held attempts renewing a 2 s lease, some 250 statements a batch ([a timer's firing](#a-timers-firing)). No run measures the timers with attempts on the default lease.
- No PostgreSQL figure comes from a managed server or a quiet host of its own. The server has always shared the daemons' host, and that host was a busy laptop.

- The [load harness](#what-is-measured) has one published run, on one Linux host, and no run on macOS or Arm to set beside it. The soak covers 4 h; nothing longer has run, and the daemon's RSS was still drifting up at its end ([soak](#soak)).
- An idle daemon reads storage only when something is in flight, has committed or comes due, so an idle holder and its standby cost a shared PostgreSQL server under one transaction a second ([figures](#daemons-sharing-one-postgresql-server)). A daemon that stays short of quiescent with nothing to do still reads storage on every pass, as before: one whose attempt's stop stays unconfirmed, one with an obligation overdue that it can't meet, or a dry run holding scheduled jobs' input. No run measures how many installations are like that.
- The harness runs by hand and no CI job runs it, so nothing catches a regression in these figures automatically.
- The admission pass reads every open Work in one transaction on each pass, as the start pass does, so its cost follows the open set.
- The SQLite file has no compaction or Event retention: Events and their acceptance and route records are kept for ever, and they are most of the file.
