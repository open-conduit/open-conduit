---
title: Watch and steer runs
description: Use the terminal UI, the web view and the command line to watch, claim, retry, hold and cancel work.
---

## The terminal UI

```sh
open-conduit tui
```

The TUI lists one row per issue or thread, with its latest turn and how many turns it has had. A turn is one stretch of an agent working, so Work that waited and carried on has had two. `g` lists every turn, and `enter` shows a turn's run with all of its Work's attempts.

<!-- generated: tui keys (go test ./integration -run TestDocsTUIKeys -update-docs) -->

| Key | Does |
| --- | --- |
| `↑/↓` | move in the list; in a detail or log, scroll (`pgup` and `pgdn` scroll a page) |
| `enter` | show a run with the agent's answer and all of its Work's attempts |
| `g` | switch between one row per issue or thread and one row per turn |
| `l` | the run's log |
| `t` | the agent's transcript; in a log, the run's next output |
| `f` | cycle the state filter (running, parked, failed, …) |
| `r` | refresh now |
| `esc` | in a detail or log, go back |
| `q` | quit from the list; in a detail or log, go back (`ctrl+c` quits from anywhere) |
| `c` | the scopes' actions, such as claiming an issue by hand |
| `1`–`9` | in a Work's detail, the actions its extensions offer now |
| `R` | run or retry, after asking, since it starts a new turn |
| `H` | hold, asking for a reason (`enter` to skip), or release |
| `S` | in a Work's detail, skip the first Event routing is stuck on, after asking |
| `E` | in a Work's detail, route the first stuck or failed Event again |
| `a` | attach to the agent's session |
| `i` | interrupt a running turn, after asking; the Work stays, and its next turn starts with the input queued for it |
| `x` | cancel a live run, after asking |
| `X` | cancel the whole Work, after asking |

<!-- end generated: tui keys -->

## The web view

```sh
open-conduit web
```

This serves the same view in a browser on this machine, at `http://open-conduit.localhost:7420`. It prints a sign-in URL; open it to start a session in that browser. Browsers resolve every `*.localhost` name to this machine without any setup. If yours doesn't, use the second URL it prints, which names `127.0.0.1`. Prefer the first: browsers don't keep cookies apart by port, so a browser signed in on `127.0.0.1` sends its session to every other server on that address, such as an agent's dev server.

To have the daemon serve the view itself, start it with `--web`, or install the service that way:

```sh
open-conduit serve --web
open-conduit service install --web
```

The sign-in URL lasts across restarts, so you can bookmark it, and `open-conduit web url` prints it at any time. Each sign-in starts a session of its own, which lasts across restarts too until the browser has been idle for 12 hours or signed in for 7 days; then open the URL again. **Sign out everywhere**, at the end of the status line (in the menu at the top on a narrow screen), ends every browser's session at once and leaves the URL working. To change the URL as well, delete `private/web.signin` in the state directory and restart the view.

The web view has these pages, with the daemon's state, the active generation and the agent and job slots in use along the bottom, kept up to date with the page.

- **Work** lists one row per Work, grouped by what it needs from you: first what needs a person (a decision an extension offers, such as answering an agent's question; a turn that ended asking something of a person, such as an answer or a review; or a repair, such as a run that failed with no retry to come), then running, queued, waiting, idle and held, with finished Work under its own tab. Queued is Work with input waiting for a turn, and says so when a concurrency limit is holding it back. The longest waiting starts first; to put some Work before the rest, such as reviews before new issues, list it in [`settings.start_first`](../../architecture/execution-scheduling/#start-order). To make a scope act on replies, reviews and failed checks before it starts new issues, set [`finish_first`](../../architecture/execution-scheduling/#finish-first) on it: new Work then says how many started Work it is waiting for, and its menu can start it anyway. Waiting is Work with a Wait, which an event, a time or a wake event you send can end. Work that ended its turn without one and asked nobody for anything, such as an answered question in a thread, is idle: it needs nothing, and its next event starts a run. It is not queued, so raising `settings.concurrency` never leaves it behind. Each row says what the Work is doing now in its source's words (what a Wait is for, such as "checks on PR #137"), and draws its life to scale: filled where an agent ran, a line where it waited, with how long it has been open and how long agents ran. The tab, search, filters, grouping and sort are all in the URL, and the page keeps itself up to date. Select rows to hold or release several at once; running Work is skipped and the result says how many.
- **Start Work**, from the Work page, gives a binding a task by hand, so you can try one without waiting for an issue, a thread or a schedule to fire. Pick the scope and binding, give a kind (`manual.task` unless you want another label; a kind has a namespace before its dot), a title and the task, and you land on the new Work's page watching its first turn. It is the call `open-conduit work create --scope eng --binding claude --title "…" --text "…"` makes, as you: the daemon checks that you may `operate` the scope, so the form lists only the enabled scopes it says you may, and a person with only `view` isn't offered it. The task reaches the turn as the Work's creation, with its title and text. Submitting the form twice starts one Work.
- **A Work's page** opens with what was asked, what came of it (the agent's latest answer or report, with links to what it made) and what happens next: what it is waiting for and what would start it again, or what it needs from you, such as an open question with its options, or what the agent asked in a thread with a link to answer it there. Below is the conversation, oldest first: what people wrote, what the agent replied and made, each run, and the waits between. A run that failed says whether it was tried again and how that went. What an event says comes from the extension that sent it; one its extension doesn't describe goes by its type. What people and agents wrote is text from outside, shown with who wrote it and never as markup. **View activity** opens what the agent did in a run: its and people's messages, what it sent elsewhere with its text, and tool calls as quiet rows you can expand, followed live while it runs. The Events tab lists every Event with how it was routed. Beside them are how long agents ran of the time it has been open, the Work's links, related Work, and its IDs, routing and cost.
- **Send a message**, below the conversation, writes to the Work: it starts a run, whatever the Work is waiting for, or is read when the current run ends. It is an `operator.message` event sent as you, so it needs the `operate` role. The box isn't shown where nothing would read it (finished or held Work), or where the Work asks a question, whose own form takes the answer.
- **Needs you** gathers what waits on a person (an action its extension says the Work is waiting for, not one you may take at any time, or something its last turn asked of a person, such as an answer or a review, until something new comes in for the Work), what stopped and needs a repair (a scheduled job whose last run failed stays here until a later run succeeds; Work that will be retried by itself is Queued, and comes here only once its retries run out), what an operator holds, and what has waited a long time with no time set for the wait to end (idle Work never counts), with the changes you made in this session. To clear one you won't answer, choose **Finish without an answer** (or whatever it asked for), which cancels the Work. Which turn statuses ask is the binding's `asks`: by default `help` asks for an answer and `review` for a review.
- **Configuration** draws each scope's routing as a flow chart: the sources that bring events in, the routes tried in order with what each does while its Work is busy, and the binding and executor each route hands its Work to. Pick a sample event to trace how it would route now, without sending it. It is read-only; change the configuration with `open-conduit config set` or `config edit`, or set up with `open-conduit init --with claude`.
- **Setup** runs a setup session in the browser, in a scope with a `setup` entry. A daemon started with no config file runs a default `setup` scope; otherwise `open-conduit init setup` adds one, applied as a new generation with `config validate` and `config apply` once the daemon has run (see [set it up in the browser](/open-conduit/start/quick-start/#set-it-up-in-the-browser)). Start one (choosing the model, when the binding offers more than one, and ticking any grants the binding offers for that session only: the default scope offers a shell and your own connectors), then read what the assistant says, answer its questions with a button per choice and send it messages. A message sent while it waits on a question reaches it with the answer. The assistant has no shell: it runs on Claude Code with its built-in tools off, or on an executor that runs no process such as `chat-completions`, and any other binding is refused. It looks around through probes and proposes config changes, each with its reason. The Changes section shows each proposal's before and after, with Approve and Reject, Approve all and Validate; Apply applies the approved changes as the next generation, with the generation the page read, and shows doctor's checks afterwards. Nothing in a session changes the configuration until you apply. `open-conduit actions run setup start --scope setup --input "MODEL +shell"` starts a session from a terminal. The conversation follows the newest message while you are at the bottom, and the message box takes several lines (Shift+Enter). End a session by cancelling it. Without a setup scope, the page points to `open-conduit init --with claude` in a terminal.

When a newer release is out than the daemon runs, the status line says so (on a narrow screen, the menu at the top does). Its link opens the Update page, which shows the running and latest versions with a link to the release notes, and installs the new release as `open-conduit upgrade` does, then restarts the background service and waits, on the same page, until the daemon answers on the new version. When the release's first start will take a backup first, the page says so and roughly how long. Installing needs the admin role: the daemon refuses anyone else, and records each install in the operator trail. Without a running service it says to restart `open-conduit serve`; for a Homebrew install it gives the `brew upgrade` command instead. The view checks GitHub for the latest release at most every six hours. For a binary a package manager, an image or a fleet manages, `serve --no-updates` (or `web --no-updates` for a view of its own) turns updates off: the view has no Update page or notice, and the daemon installs nothing.

Every change (run again, rebind, send a wake event, hold, release, interrupt or cancel a turn, cancel the Work, and the actions extensions offer) asks first, says what it will do, and sends the Work's current revision; the confirmation names the call and shows the event the daemon accepted. The Work list, a Work's page and Needs you need JavaScript; the other pages work without it. `⌘K` jumps to any Work, scope or page, `g` then `r`, `a` or `c` goes to a page, `/` searches, `j`/`k` move through rows, `x` selects, `e` jumps to the first failure, and `?` lists the keys. To attach to an agent's session, use the terminal.

- `--addr HOST:PORT` (or `OPEN_CONDUIT_WEB_ADDR`) changes where it listens. Only a loopback address is accepted, so the view is never reachable from another machine on its own. To reach it from elsewhere, put it behind a reverse proxy with your own sign-in (see [share it with a team](../team/#4-the-web-view-behind-your-own-sign-in)).
- `--host NAME` (or `OPEN_CONDUIT_WEB_HOST`) changes the name it answers to.
- With `serve`, the same choices are `--web-addr` and `--web-host`. Either one also turns the view on. Pass the same values to `web url`.

`open-conduit web` runs the view as its own process, a client of the daemon like the TUI; stop it with Ctrl-C. With `serve --web` it runs inside the daemon and stops with it, but it is still a client of the management socket. Either way it holds the operator token itself and never gives it to the browser. If the view can't start (its port is taken, say), the daemon logs why and keeps running without it.

## The same controls on the command line

```sh
open-conduit claim 12                                # start work on issue #12 by hand (web#12 when several scopes offer a claim)
open-conduit claim 34                                # hand over open PR #34 the same way, for a review say
open-conduit claim ENG-12                            # start work on a Linear or Jira issue by hand
open-conduit work create --scope eng --binding claude --title "Check the build" --text "Run make check on main and say what fails."   # give a binding a task by hand
open-conduit actions list --work ID                  # what extensions offer on a Work now
open-conduit work list --state waiting
open-conduit work retry ID
open-conduit work hold ID --reason "needs a decision"
open-conduit work interrupt ID --reason "read my message"   # stop the running turn; its queued input starts the next
open-conduit events emit --scope eng --work-id ID --type operator.reply --delivery-id reply-1 --schema operator.reply.v1 --data '{"text":"try again"}'   # send a Work input
open-conduit work attach ID                          # hold, attach to the agent's session, release on exit (or Attach to session in the web view)
open-conduit work continuity ID                      # what the executor keeps for the Work between turns, such as its stored conversation
open-conduit work continuity ID --clear              # discard it, so the next turn starts afresh
open-conduit work erase ID                           # remove every word and file the daemon holds for ended Work, for good (admin)
open-conduit runs list
open-conduit runs log ID --follow                    # follow a running turn
open-conduit route issue/12                          # explain how an issue's Events were routed
open-conduit route --samples --scope eng             # sample Events to trace
open-conduit route --trace issue-opened --scope eng  # how a new issue would be routed now (records nothing)
open-conduit events chain ID
open-conduit events skip ID --reason "bad payload"   # route an Event routing is stuck on as skipped
open-conduit events reroute ID                       # route a failed or skipped Event again
```

- `claim` takes an issue whatever its labels and whoever opened it. It takes a PR that is already open where a `pull_requests` route would take it, and the PR's later pushes, reviews and comments then go to the Work it starts. Otherwise it says why not: the PR is a draft, closed, merged or from a fork, its author isn't admitted, or Work that is still alive has it. The refusal names that Work and how to look at it or cancel it. Once an issue's or PR's Work has ended (cancelled, failed or completed), you can claim it again: the new Work starts afresh, without what the old one was waiting for, and hears the news from then on.
- `work retry|hold|release|interrupt|cancel` act on the Work's current revision. Pass `--revision N` (from `work get ID`) to act only if nothing has changed it since.
- `events emit --work-id ID` sends the Work input, whether or not a route would take it: Work you made with `work create` has no route to take its follow-up. With no route matching, the Event queues for the Work's next turn on the binding the Work runs on next (the one `work rebind` last moved it to, else its latest attempt's), and the route record's reason is `addressed`. A route that matches still decides, as for any input. Ready Work starts its next turn from it, which continues the session where the executor can; running Work takes it next; waiting Work keeps it as context and its wait still decides. Finished Work records it as `terminal`.
- `work interrupt` stops a running turn without ending the Work: input queued for it (messages the turn couldn't read during a long tool call, say) starts the next turn, which continues the session where the executor can. It is refused, with nothing stopped, when the turn's executor can't be interrupted; cancel the turn instead.
- `work erase ID` is for a password pasted into a thread, or a person who asks for their words to be deleted. The Work stays listed with its times and usage. [What it doesn't reach](../../architecture/observability-history/#what-erasing-doesnt-reach) lists the copies to deal with elsewhere.
- Lists print a table; `--json` prints the records. `--scope` filters by scope everywhere.
- `runs log ID` shows a run's output; `--transcript` shows the agent's transcript.
- `events chain ID` shows the chain of Events that led to something.
- An Event whose route keeps failing is retried with a growing backoff and, after five failures over at least 15 minutes (or at once when retrying can't help, such as a route whose extension is gone), routed as `failed`. Doctor's `routing` check lists Events still unrouted after ten minutes. `events skip` lets the Work behind one move on; `events reroute` tries an unrouted one now, or accepts a failed or skipped one again as a copy.
- `doctor --check-secrets` checks connections, credentials, webhooks, bindings and the executors' CLIs.

## Wait for Work in CI

A CI step can pass or fail with the Work it ran, without parsing output:

```sh
open-conduit work create --scope eng --kind ci.review --binding claude --idempotency-key "ci-$RUN_ID" --wait --timeout 30m --cancel-on-timeout
open-conduit work wait ID --timeout 30m      # the same, for Work that already exists
```

`--idempotency-key` (or `--key`) makes a retried step create the Work once. `work wait` prints `{result, work, latest_run}` when it ends, and its exit code says how:

| Code | Meaning |
| --- | --- |
| 0 | completed (or handed back, with `--accept-handoff`). Also when the latest run of standing Work, such as a scheduled job's, completed and it has no input to read: that Work is never completed itself |
| 1 | failed: the Work failed, or its latest attempt failed and its retries are exhausted or blocked with none due (`--fail-fast`: the first failed attempt). Also when an operator cancelled its latest run: the Work stays open, but only a retry starts it again. And when its latest run was interrupted, or failed with no retry to come (standing Work), and it has no input to read, so nothing runs until more arrives |
| 2 | the Work was cancelled |
| 3 | `--timeout` passed first (`--cancel-on-timeout` cancels the Work before exiting) |
| 4 | handed back: the latest run's outcome is `handoff` and the Work is `ready` with no input to read, so nothing runs until more arrives |
| 5 | the daemon refused the request or config as invalid |
| 6 | conflict (a stale revision, an idempotency key reused for another request) |
| 7 | daemon unavailable (an unreachable daemon is ridden out for two minutes first) |
| 8 | credential missing or refused |
| 9 | not found |
| 10 | any other error |
| 64 | usage |

The codes are never renumbered. A Work that is ready with a retry due or input to read, or waiting on an event, is still in progress, so the wait goes on. To interrupt a turn and have the wait go on to the next one, send the Work its input first: a wait ends as soon as it finds an interrupted turn with nothing queued.

## Archive old Events

Every Event stays in the live database until you choose otherwise. To move finished history out of it, set a horizon and apply the config:

```json
"settings": {"archive_finished_days": 30, "archive_unmatched_days": 7}
```

Once a Work has been finished for `archive_finished_days`, its Events move to the event archive, `archive/` in the state directory (or the archive `storage.json` names, such as [PostgreSQL's](../postgres/)). An Event that opened no Work moves after `archive_unmatched_days`, which defaults to the same and can't be longer. Archived Events stay readable everywhere history is shown (`events get`, `events chain`, the web view) and are carried in backups. Events a Wait still needs stay live. The pass runs with the retention pass, a few pages at a time, and gives the freed space back to the disk as it goes. `doctor`'s `event_archive` check reports how many Events have moved and why the rest stayed. Unset, nothing is archived.

## More than one operator

By default there is one operator: you, with the token the daemon writes to `private/operator.token` in its state directory. Everything you do is recorded as `operator:local`. To let someone else run controls under their own name, issue them a credential of their own:

```sh
open-conduit auth add alice --out /path/to/alice.token   # an owner-only token file for alice, role operate
open-conduit auth add alice --ttl 8h --out alice.token   # one that stops working 8 hours from now
open-conduit auth operators                              # every operator credential, active or revoked
open-conduit auth revoke TOKEN_ID                        # revoke one (the IDs are in auth operators)
```

Alice then points the CLI at her file with `--token-file` or `OPEN_CONDUIT_TOKEN_FILE`, on a machine that can reach the management socket. Everything she does (an Event she sends, a hold, a cancel, a rebind, an action such as answering an approval) is recorded as `operator:alice`. The web view's **Events** tab shows who sent each Event, and `events get` and `--json` lists show it as `actor`. An Event a person sent from Slack or GitHub shows their identity there, such as `github:octocat`. **By default only you (`operator:local`) may answer asks and approvals.** To let others answer, add `operator:alice`, or a bare `operator` for any operator, to the `human` entry's `responders`.

- A name is lower case letters, digits and dashes, up to 32 characters. A name has at most one active credential without an expiry; revoke it before you issue another.
- `--ttl` (a duration such as `30m`, `8h` or `720h`) makes a credential expire: after that it is refused as `unauthenticated`, as a revoked one is, and `auth operators` shows its `expires_at`. A name can hold any number of expiring credentials at once, beside its one that never expires, so each of alice's machines or sessions can have its own. They are all `operator:alice`: the same actor, and the same `Idempotency-Key`s. A day after an expiring credential expires, the daemon forgets it and it drops out of `auth operators`. A broker that already checks your identity provider can call `POST /v1/auth/operators` with a `ttl` to hand out short-lived credentials.
- `--for-host` marks a credential made for the machine or service that hosts the daemon rather than for a person. The web view lists it apart; it changes nothing the credential may do.
- `auth rotate` replaces the caller's own credential and keeps its name, role and expiry.
- Each credential has a role, set with `--role` when you add it (default `operate`). To change a role, revoke the credential and add it again.

  | Role | May |
  | --- | --- |
  | `view` | read everything: Work, Events, runs and their logs, config, doctor (without `--check-secrets`); trace a route and validate config, which change nothing |
  | `operate` | also send Events and run every control and action: create, cancel, retry, wake, hold, release, rebind and attach Work, cancel executions, skip and reroute Events, reconcile scopes, answer asks; rotate and revoke their own credential |
  | `admin` | also apply config, list and add operators, revoke other operators' credentials, and list and trust identity provider issuers; store, list and remove secrets, be shown a webhook URL that is itself a secret, and run `doctor --check-secrets`, which resolves every secret reference (running each `cmd:` one) |

  You are always `admin`. A call the role doesn't allow is refused with `forbidden_role` before it does anything. A credential added before roles existed is `view`. Revoke it and add it again with `--role` to restore its controls.
- `--grants support=operate,billing=view` gives a role at a scope instead, covering that scope and every scope beneath it, with `--role` or without it. Lists then show only those scopes, and anything aimed elsewhere is refused with `forbidden_scope`. A grant is `view` or `operate`; `admin`, and routes about the whole daemon such as `config` and `doctor`, stay daemon-wide. See [a role in one team's scopes only](../team/#a-role-in-one-teams-scopes-only).
- No one but you can revoke your own credential, not even an `admin`. `auth recover` (with the daemon stopped) revokes every operator credential, named ones included, and writes you a fresh one.
- The web view still signs browsers in with its one sign-in URL, and every browser acts as the one credential the view was started with. `serve --web` and `service install --web` read your token, so they act as `operator:local`, and `open-conduit web --token-file alice.token` acts as alice, with her role. With `--web-subject-header` and `--web-token-file` they act for each person a sign-in proxy passes instead, and the proxy is the only sign-in ([let each person act as themselves](../team/#or-let-each-person-act-as-themselves)).
- To reach the daemon from another machine, see [share it with a team](../team/#3-a-credential-and-a-role-for-each-person). To let your identity provider decide who may, see [let your identity provider decide](../team/#or-let-your-identity-provider-decide).
