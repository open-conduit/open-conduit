---
title: "Installed integrations: Linear, Jira, Bitbucket, PostHog and operator tools"
---

Besides GitHub, Open Conduit ships adapters for Linear and Jira (trackers), Bitbucket Cloud (a code host for a tracker scope) and PostHog (telemetry), plus operator tools that work across every integration. The trackers share the kit in [`extensions/tracker`](https://github.com/open-conduit/open-conduit/tree/main/extensions/tracker); each adapter is its own extension under [`extensions/`](https://github.com/open-conduit/open-conduit/tree/main/extensions), and [`internal/bootstrap`](https://github.com/open-conduit/open-conduit/tree/main/internal/bootstrap) composes them. The tests run them against fakes (`lineartest`, `jiratest`, `bitbuckettest` and a PostHog capture fake); they have not been checked against real accounts (see [Limitations](#limitations)).

## The shared tracker kit

[`extensions/tracker`](https://github.com/open-conduit/open-conduit/tree/main/extensions/tracker) is the code every non-GitHub tracker shares. It imports only public contracts. A tracker supplies a `Service` (its API client and webhook format), and the kit supplies:

- **Ingress.** Push and reconcile share one normalizer, so equal state has an equal delivery ID from either transport.
  - Families are `<type>.issue.open|closed`, `<type>.comment.human|bot|agent` and the one-shot `<type>.delivery`.
  - An issue is keyed `issue/KEY`, or `issue/KEY/generation/reopen-<unix>` after a reopening. The generation is derived from the service's immutable reopen history, read to its end. A comment joins the generation current when it was written.
  - An issue moved to another team or project gets a new key there, but keeps the one its Work owns here. The service says which keys an issue had (Linear's `previousIdentifiers`, the `Key` changes in Jira's changelog), and the normalizer uses whichever of them a Work owns, a live one first, else the current key. Its comments keep the payload they had, so none is handed over twice, and the issue payload's `key` is the current one. An issue moved outside the entry's teams or projects is no longer listed, so each reconcile ends by reading the issues live Work owns that the listing left out, and goes on observing those that moved away until their Work ends. Deliveries about such an issue are accepted once a reconcile has seen the move, where the service still sends them, and only while that Work is live. If the issue is reopened outside the entry, the new generation is not observed, so it starts no Work here.
  - The issue payload omits update times, status labels and any workflow status the entry's `transitions` manage, so projection never feeds back as input.
  - Reconcile lists open issues and issues updated within `closed_horizon_hours` in creation order, plus each listed issue's comments. Pages are bounded by detail reads and wall time. Failures are errors, so no absence is inferred.
  - An entry's `reconcile_seconds` sets its own interval (default `settings.reconcile_seconds`), from 1 up to `closed_horizon_hours`, because a pass looks back only that far. A longer interval lengthens how long a lost delivery stays lost. Reconcile can't recover, at any interval, a close older than the horizon. Bitbucket entries take the same field with the same bound.
  - Push re-reads exactly the issue or comment a verified delivery reports.
- **Route** (handler = type). The opt-in/skip claim policy:
  - The issue must be open and not *waiting*: outside Linear's claim states.
  - It must have no skip label, and a required label when any are configured.
  - It must not carry the claimed label, unless it is a reopened generation.
  - An optional route `match` on attributes (labels, status, title, team, project, priority, assignee, components, custom fields) selects issues per route.
  - Input: closes, human comments and other Works' agent comments; never edits of comments already seen (one edited before it was first seen is new), bot comments or the Work's own notes.
  - An operator's `<type>.claim.requested` overrides the policy. For GitHub this is the entry's `claim` action, accepted under `core.action`.
- **Projector.** It is level-triggered from durable Work state:
  - Labels: claimed while owned, plus at most one of the help, review or done labels, none while an attempt runs. The claimed label comes off once completed Work's issue is closed: admission never claims a closed issue, and a reopening starts a new generation, which is claimed again. Failed and cancelled Work keep it.
  - It re-reads the issue when desired state changes, and at `verify_seconds` for nonterminal Work and for completed Work whose issue is still open, until the issue closes. After it moves a completed Work's issue (a `finished` transition that may close it), the next pass re-reads it at once.
  - A pass reads the scope's live Work, the finished Work changed since its change cursor, and the completed Work on its watch list (those whose issue was still open), not every Work ever made (#707). The cursor passes finished Work once it is settled, as GitHub's does, and a completed Work stays on the watch list until its issue closes.
  - Workflow status: claimed, then the declared status (`core.turn.v1` `{status, comment}`), done or help for completed or failed Work. It is moved only when the entry names a status for that state.
  - Each outcome comment goes through the `Outbox`: pending → attempted (recorded before the write) → posted, with mark search after a lost answer, so nothing is posted twice across a crash. A delivery that finds another caller took the item up first (a pass and a tool call can meet) answers with the item's state, not an error. A comment the service refused (a 4xx, or a Linear error that says the request was turned down) was not made: a tool call's item is forgotten and the agent told the service's reason, and an outcome's is kept as `refused`. That is final when the service refused what was written (400, 413, 422, or Linear's invalid input); a refusal for lack of access (403, 404, or Linear's forbidden, feature or usage limit errors) is tried again after a minute, then after twice as long each time, up to a day. A rate limit, a credential failure or a failed lookup before the write returns the item to `pending`.
- **Tools.** `<type>.context`, `.issue.view`, `.issue.comment` (a durable intent, idempotent per request), `.issue.list` and `.issue.create`. A creation whose answer was lost is never repeated: that call and any identical one are refused `creation_uncertain`. One the service refused, or that was never sent, is forgotten, so it can be called again. A refusal carries the service's own error message, made printable and cut to 300 characters, and nothing else of its answer.

The runtime holds no tracker vocabulary. Labels and transitions exist only in the kit's projector, and the same SQLite runtime cases run for both trackers (`TestTrackerReconcileClaimProjectAndRecover`).

**Boundary decision (provisional).** `extensions/linear`, `extensions/jira` and `extensions/bitbucket` may import the public-only kit. No other extension may, and the kit reaches no extension. The boundary checker and its cases enforce this.

## Linear

[`extensions/linear`](https://github.com/open-conduit/open-conduit/tree/main/extensions/linear) works one or more teams over the GraphQL API.

- **Connection.** `api_url` and `agent_account`. The secret is `token`: a personal key, or `lin_oauth_…` sent as a bearer token.
- **Entry.** `teams` and `states` (claim-from state types or names; default unstarted, started), plus the kit's fields.
- **Rate limits and credentials.** A `RATELIMITED` answer pauses the client until `X-RateLimit-Requests-Reset`. A 401 re-resolves the token once.
- **Marks.** Linear drops HTML comments, so a comment carries a visible line `*open-conduit work=… intent=…*`. The line is visible in Linear: a provisional decision, not yet checked against how Linear renders it. Only the comment's last line counts, and only unquoted, so a person who quotes an agent's comment writes their own. With `agent_account` set, it counts only in that account's comments or an app's.
- **Webhooks.** `Linear-Signature` (hex HMAC-SHA256), a ten-minute replay window on the signed `webhookTimestamp` (a delivery without one, or dated more than ten minutes ahead, is refused) and `Linear-Delivery` as the identity. `manage_webhook` creates a team's hook, or an all-public-teams hook for several teams. That needs a workspace admin. Linear cannot change a hook's teams once it is made, so a hook at the entry's URL scoped otherwise (a team was added, or one was made by hand for another team) is replaced: the right one is made, then the other deleted.
- **Labels.** A missing managed label is created on first use.

## Jira

[`extensions/jira`](https://github.com/open-conduit/open-conduit/tree/main/extensions/jira) works Cloud or Data Center projects over REST API v2.

- **Connection.** `base_url`, `auth` (basic with `email`, or bearer) and `agent_account`. The secret is `token`.
- **Entry.** `projects`, `jql` and `fields` (custom fields routes can match), plus the kit's fields. Labels cannot contain spaces.
- **Bodies.** Wiki markup is converted to and from Markdown.
- **Listing.** The enhanced search (`/search/jql`, token pages) falls back to the classic search on a 404.
- **Closed.** An issue is closed once its status is in the done category or, when the issue carries no category, once it has a resolution. A `finished` or `done` transition to a done-category status therefore closes it, and completed Work then loses the claimed label.
- **Reopens.** They come from the changelog against status categories, or from a cleared resolution when the categories are unreadable.
- **Marks.** Comments carry the `open-conduit` entity property (`work` and `intent`). The key Open Conduit wrote before, `open-supervisor`, is still read, so the comments it posted then stay its own and an intent attempted across the change is found rather than posted again.
- **Transitions.** Matched by target status first, then by transition name.
- **Webhooks.** `X-Hub-Signature` HMAC through the admin API (needs an administrator, refusal code `hook_permission_denied`). **Intentional difference:** unsigned deliveries are refused rather than accepted with a log line; reconcile recovers what they would have said.

## Bitbucket Cloud

[`extensions/bitbucket`](https://github.com/open-conduit/open-conduit/tree/main/extensions/bitbucket) is the code host for a tracker scope.

- **Families.** `bitbucket.pull_request.open|closed|merged`, `bitbucket.comment.*`, `bitbucket.checks.pending|passed|failed` (commit statuses, with the preview URL from `preview_pattern`) and the one-shot `bitbucket.delivery`.
- **Correlation.** A PR is keyed to its tracker issue in the tracker entry's namespace (`tracker {namespace, keys}`). The issue comes from the branch (`agent/issue/KEY`, the claude-code `agent/{key}` branch) first, then from a key in the title or description, and the key uses the issue generation current at the PR's creation. The generation comes from the reopened generations' Work the tracker keeps in the scope (`bitbucket.StoreGenerations`, below). Otherwise the PR keeps `pr/N`.
- **Route** (`bitbucket`). It never creates Work. Input: merges, closes, finished checks, human comments and other agents' comments, edits of comments already seen excepted. A comment marked as the Work's own is kept in its history (`GET /v1/events?work_id=…`) and is never input.
- **Tools.** `bitbucket.context`, `.pr.list`, `.pr.view`, `.pr.create` (idempotent by state: an open PR from the branch is the answer; the body gets the issue reference `issue_ref`), `.pr.comment` and `.pr.reply`. `.pr.list` and `.checks` without a number keep only PRs the correlation above gives this Work's issue, since Bitbucket's text search for `PROJ-1` also finds a mention of `PROJ-12`. The comment tools use the outbox with an invisible Markdown mark. `.checks` completes the set.
- **Webhooks.** `X-Hub-Signature` HMAC, `X-Event-Key`, and `X-Request-UUID` as the identity. Pagination never follows a link off the configured API.

## PostHog

[`extensions/posthog`](https://github.com/open-conduit/open-conduit/tree/main/extensions/posthog) runs as its own process: a package bundled with the release that `open-conduit extension-run posthog` serves through `protocol/sdk/inprocsdk` (#428), so its exporter receives batches over `telemetry.export` and its sink the host's telemetry events over `telemetry.sink`. It is configured by a `posthog` connection (`host`, `distinct_id`, secret `token` = `phc_…`) and a non-ingress `posthog` entry in a scope (`turns`, `telemetry_events`, both default true, and `records`, default none).

- **Exporter.** It is on the observability pipeline. It sends `agent_turn` for each finished execution of the entry's scope: outcome, attempt, executor and `executor_binding` (the configured binding, so two setups of one executor stay apart), work kind, duration, tokens and cost, plus `status` (the state the turn ended in, such as the `work-issue` playbook's `building`, `review`, `help`, `done` or `finished`), `started_at`, and `trigger_type` and `trigger_at` for the event that started the turn. Time in a state is the gap from a turn's event to the next turn's `trigger_at` for the same `work_id`: the time after a `review` or `help` turn is how long a person took to answer. A comment's `trigger_type` says who wrote it: `<source>.comment.human`, `.bot` or `.agent`. A failing PostHog loses telemetry (counted, reported as doctor `capture_failing`) and never delays the runtime.
- **Lifecycle records.** `records` selects lifecycle records of the entry's scope ([records](../observability-history/#records)) to send as events named after them: exact names (`work.transitioned`), families (`execution.*`) or `*` for all. Each event carries `record`, `trace_id`, `event_id`, `work_id`, `execution_id`, `executor_binding`, `from` and `to` when present, every attribute under its record name (integers as numbers) and the usage fields of `agent_turn`. The pipeline has already redacted them. Each exported batch goes to PostHog's `/batch/` endpoint as one request per entry. Its `uuid` derives from the scope, record name and `record_id`, so PostHog keeps one copy of a redelivered record. `lease.renewed` and `ingress.scan_page` are frequent, so name families rather than `*` unless you want them.
- **Host telemetry events.** The host writes its telemetry events (reports, fixes, host readings) to its JSON log, then hands each one to every extension implementing `inproc.Sink`: `Capture(ctx, scope, name, at, props)`. `scope` is the event's scope, or `""` for one about the machine, and `props` never carry it. PostHog sends a scoped event to that scope's entries that set `telemetry_events`, and an unscoped one to every such entry, once per project and `distinct_id` when several scopes' entries share a connection. It adds the scope as the `scope` property.
- **Dry run.** A daemon dry run sends nothing.

## Composition, doctor, setup and dry run

Linear, Jira and Bitbucket are written against the public [`extension/inproc`](https://github.com/open-conduit/open-conduit/blob/main/extension/inproc/inproc.go) contract and run as packages bundled with the release, each its own process served by `open-conduit extension-run NAME` through `protocol/sdk/inprocsdk` (#428): the trackers through the kit's package entry point (`extensions/tracker/pkg`), Bitbucket through `extensions/bitbucket/pkg`. Each certifies with a fixture of its own fake service. Linear and Jira are the kit's extension ([`extensions/tracker/extension.go`](https://github.com/open-conduit/open-conduit/blob/main/extensions/tracker/extension.go)) given each tracker's validators and client, and Bitbucket has its own ([`extensions/bitbucket/extension.go`](https://github.com/open-conduit/open-conduit/blob/main/extensions/bitbucket/extension.go)). Through the contract each registers its types and route-config validators, its tools on every generation, its ingress sources at configure, and the webhook routes `POST /<type>/<scope>/<entry>` on the listener. Each also runs its own `manage_webhook` re-pointing, retried after a minute, and the trackers a background projection pass. The hook's id is kept only in memory, so after a restart (or once the known hook is deleted) each client looks for a hook already at the entry's URL and updates that one, creating a hook only when none is there; a restart never adds a second hook, and a hook someone made by hand at that URL is adopted. A Bitbucket entry keys a reopened issue's pull requests from the Work its tracker keeps in the scope (`bitbucket.StoreGenerations`): each reopened generation's Work is keyed `issue/<KEY>/generation/reopen-<unix>` in the tracker's namespace, so the generation current when the pull request was opened is the latest such reopen at or before it. It reads through the public store, so the tracker can run in another process. A pull request opened before the tracker has seen the reopen keys the earlier generation until reconcile sees it again.

- **Doctor.** `linear`, `jira` and `bitbucket` (registration, rate limit, projection, the entry's webhook route and hook, dry run), `linear-auth`, `jira-auth` and `bitbucket-auth` (check_secrets: sign-in; a bundled package's check names begin with its own), `posthog` and `posthog-auth` (key form, a bundled package's check names begin with its own; PostHog cannot be asked about a key without sending an event). Reconcile health is the host's `reconcile_lag` check.
- **Setup.** `init linear --teams ENG[,OPS]` and `init jira --site … --projects …`. Both take `--bitbucket WORKSPACE/SLUG --bitbucket-username … --bitbucket-token REF` and an optional `--checkout`. They write a claude-code binding on the `work-tracker-issue` playbook (`args {key}`, branch `agent/{key}`) and validate offline. The playbook is the kit's and, like the kit, names no other extension: it refers to the tracker's operations as `<tracker>.*` and the code host's as `<host>.*`, whichever the toolbelt lists. It leaves house workflow (how to sort issues, what a report says) to the project's rules. Scopes stay workspace-free unless a checkout is given.
- **Dry run.** `serve --dry-run` makes every tracker client write nothing. Projection, tools and webhook management report `dry_run`.

## Operator tools

- **`open-conduit adapters [TYPE] [--json]`** lists the config types of every package installed beside the config or bundled with the release, and the connection, secret, entry, route, binding, resource and tunnel fields each takes, as each package's manifest describes them (`fields`, `bootstrap.Adapters`). Only the core's own webhook listener (`tunnel`) is described by the core, and it lists the tunnel types the found packages declare. A package discovery refuses (an invalid manifest, or one from a newer Open Conduit) is missing from the list, and `adapters` says so on stderr, one line per package.
- **`open-conduit route KEY [--scope S]`** explains how a key's Events were routed: the owning Work, and for each correlated Event its disposition and the router's durable decision (route, binding, generation, policy, reason). It reads them through `GET /v1/events/{id}/route`, so the explanation is what execution used. The decision is recorded, not predicted.
- **`open-conduit config edit [--file F]`** is the full-screen editor. It shows the config tree and the catalog's documented fields for the selected connection, entry, route, binding or resource, marking those present. It makes the same pointer edits as `config set/unset`, shows secret references redacted (and they must stay references), and saves only a document that validates offline.
- **Rendered activity.** The Claude Code executor writes each turn's `activity.txt` (agent text, tool calls, tool results, the turn's end) as the first run artifact. The TUI's log view and `runs log` show it; `t` cycles to the raw transcript and stderr. While a turn runs, the executor's `Live` renders the same activity from the segment's `out.jsonl` so far and returns it with the transcript and stderr, so `l`, `t` and `runs log --follow` work before the artifacts are published. The executor owns the transcript format, so the TUI stays free of executor branches.

## Evidence

- **Unit and contract tests.** Each extension's tests include the shared ingress conformance, cases (wiki conversion, marks, pagination and fallback, transitions, reopens, webhooks and admin refusals, rate limits and credentials) and the kit's route, generation and config cases.
- **SQLite.** [`integration/tracker_test.go`](https://github.com/open-conduit/open-conduit/blob/main/integration/tracker_test.go) runs for both trackers: claim policy, input, labels and status convergence without feedback, a lost comment answer recovered after a restart, close and reopen generations, the tools, and Bitbucket PR, checks, comment and merge input to the tracker Work.
- **Daemon drill.** `TestDaemonTrackersAndPostHog` (in `make drill`) runs Linear and Jira scopes, Bitbucket and PostHog on fakes. It covers `os call` tools, projection, PostHog `agent_turn`, doctor, `route` and `adapters`, and a restart that posts nothing again.
- **Setup.** `TestTrackerSetupScopesValidateOffline`.
- **Editor.** `TestConfigEditor`.

## Limitations

- **No live evidence.** Real accounts, webhooks, rate limits and admin hooks for Linear, Jira, Bitbucket and PostHog are untested; all evidence uses fixtures and fakes.
- **Deleted issues.** A deleted issue ages out as absence; it is not delivered as a close.
- **Multi-scope routing.** One entry per scope with a route `match`, kept single-owner by the claimed label. Overlapping matches can double-claim a reopened generation, so keep matches disjoint.
- **Tracker waits and holds.** `issue:`/`pr:` waits and scheduled holds are GitHub-only. Tracker agents use the builtin `wait`.
- **Bitbucket comment tools.** An ambiguous answer is confirmed by calling again; there is no background redrive, so a rate-limited comment is also refused, to be called again once the limit lifts.
- **Comment detection.** Linear comments on issues that are not listed are read only while the issue is listed: open, or updated within the horizon.

## History

:::note
These notes record how this part was built and the evidence gathered at each stage. They describe the code at the time; the sections above describe current behaviour.
:::

- Ticket 06-01 delivered the shared tracker kit, the Linear, Jira, Bitbucket and PostHog adapters, `init linear` and `init jira`, and the operator tools (`adapters`, `route`, `config edit`, rendered activity). `GET /v1/events/{id}/route` was added for `route`.
- All 06-01 evidence used fixtures and fakes. No real service was called; checks against configured accounts were left as live-operation evidence for the deferred tickets 03-07, 03-09 and 06-04, and the Linear mark's rendering check was deferred to live use.
- Issue #357 moved Linear, Jira and Bitbucket off their bespoke bootstrap wiring (`internal/bootstrap/trackers.go`) onto `extension/inproc`. The one `trackers` doctor check became one per type, with each entry's webhook route and hook in it rather than in `webhooks`, and reconcile health left to `reconcile_lag`.
