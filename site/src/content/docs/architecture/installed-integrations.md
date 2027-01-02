---
title: "Installed integrations: Linear, Jira, Bitbucket, PostHog and operator tools"
description: "What Open Conduit guarantees when it works Linear and Jira issues and Bitbucket pull requests, what it sends to PostHog, and the operator tools for every integration."
---

Besides GitHub, Open Conduit ships packages for Linear and Jira (issue trackers), Bitbucket Cloud (a code host for a tracker's scope) and PostHog (telemetry).
Each runs as its own process, built only on the public contracts.

[Linear and Jira](../../workflows/linear-jira/) walks through setup, and the [configuration reference](../../reference/config/#integration-fields) lists the fields.
Linear, with pull requests on GitHub, has been tried on real accounts, but without its webhooks.
The other integrations here have been tested against fakes and not real accounts.

## The shared tracker kit

Linear and Jira share one kit, so they behave alike.
Bitbucket uses parts of it.

**What is claimed.**
An open issue by an author the entry admits, with no skip label, a required label if you configured any, and no claimed label unless it was reopened.
In Linear it must also be in one of the entry's `states`.
A route's `match` narrows this by labels, status, team and other attributes.

**A claim by hand overrides the policy.**
`open-conduit claim ENG-12` starts Work for the issue whatever its labels, status and author, as long as it is in one of the entry's teams or projects.
Only the claim action does: a `<type>.claim.requested` Event posted any other way claims nothing.

**It starts an issue again** once its Work has ended, whether it was cancelled, failed or completed.
The new Work succeeds the old one under a key of its own, `issue/ENG-12/claim/2`, then `/claim/3` and on.
It hears the issue's news and, with the setup `init` writes, works on the same branch.
While any Work on the issue is alive a claim is refused, naming that Work, even if it is from before the issue was reopened or moved.
An issue whose Work ended in another scope is refused too: that scope keeps its news until it is reopened.

**Whom an entry admits.**
The team's own people, and the kinds of outside author `admit.authors` names.
When it comes to name another kind, the open issues of theirs that were left alone start Work at the next scan, if nothing else keeps them back.

- **The kind is the service's own word**: Jira's `accountType` (`customer`, `app`), and in Linear a guest user, an external user or an application.
  Linear's own automations count as the team's.
- **An author the service says nothing about is admitted**, as is every author on Jira Data Center, which has no account types.
- **The connection's own account is always admitted**, whatever its kind, and so is `agent_account`.

**What the Work hears.**
Closes, new comments by people the entry admits and other Works' agent comments.
When the entry's `transitions` close the issue for a state the agent reported, that close wakes it only if the state was `done`.
After any other state, such as `review`, it stays on the closed issue and hears its comments.
It doesn't hear edits of comments already seen or its own notes, and hears an app only when `admit.authors` names `app` or is `"*"`.
Anyone else's comment is kept in its history, starts no turn and ends no wait, and `issue.view` marks it `not_admitted`.
An agent's mark in an outside person's comment is ignored.

**Issues that move or reopen:**

- **A reopened issue is a new generation**, with Work of its own.
  One that the entry's own `transitions` closed and then reopened isn't: the Work that has it keeps it.
  A comment belongs to the generation current when it was written.
- **An issue moved to another team or project stays with the Work that owns it**, and none of its comments is delivered twice.
  One moved outside the entry's teams or projects is followed until that Work ends.
  If it is reopened there, it starts no Work here.

**What reconcile recovers.**
It reads open issues and those updated within `closed_horizon_hours`, with their comments.
`reconcile_seconds` can't be longer than that horizon, because a pass looks back only that far.
It also reads each issue that unfinished Work owns and that listing left out, one at a time, so a close older than the horizon still reaches its Work.

**What it writes back:**

- **Labels.**
  The claimed label, and at most one of help, review or done, with none of those three while an attempt runs.
  The claimed label comes off once the Work has completed and its issue is closed, or is still open with no status left to move it to.
  Failed and cancelled Work keep it.
  Help is also the label and the status of Work whose latest run failed with nothing due to try it again.
- **Workflow status**, only for the states the entry's `transitions` name.
- **Neither feeds back as input.**
  An issue's Event leaves out the labels and statuses the extension manages.

**Work that stopped for good gets one comment each time it does**, by the [same rules as on GitHub](../github-extension/#projections-and-marked-comments).

**A comment can restart Work whose retries are spent**, if its author is a person `admit.authors` admits ([retries](../execution-scheduling/#outcomes-handoff-and-retry)).
An agent's or an app's comment is input when it is heard, but waits for a manual retry.

**An issue still open when its Work completes gets one notice**, after any move its `transitions` give for `finished`: the agent has finished, a comment won't reach one, and claiming the issue by hand, or closing and reopening it, brings one back.
It is posted too when the service refuses that move, which is then tried again.

**Comments are posted once.**
Each is recorded before it is sent and carries a mark, so one whose answer was lost is looked for before it is posted again.

- **A refused tool call** tells the agent the service's reason, so it can correct the call and try again.
- **A refused outcome comment** is final when the content was refused (400, 413, 422 or Linear's invalid input).
  A refusal of access is tried again after a minute, doubling up to a day.
- **A rate limit or a refused credential** leaves the comment to a later pass.

**Any Work may use the issue operations** its binding is granted, on its own scope's entries or, with `project`, on another scope's.
Writing there needs that scope in the caller's `authorization.file_scopes`, and reading it `file_scopes` or `read_scopes`.

- `key_required`: Work with no issue of this tracker must name the one it means.
- `not_allowed` names the grant to add.
- `no_project`: no scope of that name has an entry of this tracker.
- `no_tracker`: the Work's own scope has none.

**An issue whose creation is in doubt is never created again.**
The call, and any identical one, is refused as `creation_uncertain`; list the issues to find it.

**Decision (provisional): only Linear, Jira and Bitbucket may import the kit**, and the kit imports no extension.
`make boundaries` enforces it.

### Webhooks

Each entry with a `webhook_secret` is served at `POST /<type>/<scope>/<entry>`.
Unsigned deliveries are refused, and reconcile recovers what they would have said.

With `manage_webhook`, the extension creates the service's webhook and keeps it pointed at the public URL.
It adopts a webhook already at that URL, even one made by hand, so a restart never adds a second.
A secret changed through Open Conduit, or by a config apply, reaches the webhook at once, and one changed elsewhere within an hour, or on a restart.
Linear and Jira need an administrator for this.
Doctor reports a webhook that couldn't be set, as `hook_permission_denied` when Jira refuses for lack of one.

### Doctor and dry run

- `linear`, `jira` and `bitbucket` report registration, rate limits, projection and webhooks.
  With `--check-secrets`, `linear-auth`, `jira-auth` and `bitbucket-auth` sign in.
- An entry that is removed, renamed, moved to another scope or given another `namespace` takes effect at the apply.
  Any other change to an entry reports `restart_required` until the daemon restarts.
- `serve --dry-run` makes these integrations write nothing, and report `dry_run`.

## Linear

- **Credentials.**
  `token` is a personal API key or an OAuth token (`lin_oauth_…`).
- **Marks are visible.**
  Linear drops hidden comments, so a comment ends with a line `*open-conduit work=… intent=…*`.
  Only an unquoted last line counts, so a person who quotes an agent's comment writes their own.
  With `agent_account` set, it counts only in that account's comments or an app's.
- **Replays.**
  A delivery signed more than ten minutes before or after receipt, or with no timestamp, is refused.
- **Webhooks are replaced, not edited.**
  Linear can't change a webhook's teams, so when the entry's teams change a new one is made and the old one deleted.
- **Labels** that are missing are created on first use.

## Jira

It works with Jira Cloud and Data Center.

- **Credentials.**
  `auth` is `basic` with an `email`, or `bearer`.
- **Closed** means a status in the done category or, when the issue shows no category, having a resolution.
  A `finished` or `done` transition to a done status therefore closes the issue.
- **Transitions** are matched by target status first, then by the transition's name.
- **An entry's `jql`** decides which issues are claimed, and holds for a pushed issue too.
  Jira is asked whether it selects the issue, since a delivery doesn't say.
  An issue that unfinished Work owns is followed whether or not the `jql` still selects it.
- **Labels** can't contain spaces.
- **Text** is converted between Markdown and Jira's wiki markup.

## Bitbucket Cloud

Bitbucket never creates Work.
It brings a tracker issue's pull requests to that issue's Work.

- **A PR belongs to an issue** named by its branch (`agent/issue/KEY` by default) first, then by a key in its title or description.
  By default it must come from a branch of the repository itself, and its author must be a member of the repository's workspace or the connection's own account.
  It stays with the issue generation current when it was created.
- **The Work hears** merges, closes, finished checks, and new comments by people the entry admits and by other agents, but not edits of comments already seen.
  Anyone else's comment is kept in its history, starts no turn and ends no wait, and `bitbucket.pr.view` marks it `not_admitted`.
- **Whom an entry admits:** `admit.authors` adds `external` (people who aren't members of the workspace) and `app` (apps, and access tokens other than the connection's own).
  `admit.forks` lets the PRs of admitted authors join from forks.
- **A token that can't read the workspace's members** can't tell a member from a stranger, so nobody's comments are heard, and only PRs the connection itself opened join an issue.
  Doctor reports `members_unreadable`, and the source shows the comments it left out.
  Comments made meanwhile on PRs that reconcile still reads are heard once it can.
- **An access token that can't ask who it is** is known by the author of what it writes.
  Until it has written something, a PR that an app or a token opened from an issue's own branch (`branch_pattern`) in the repository counts as its own.
- **Until reconcile has seen an issue's reopening**, a PR opened after it goes to the earlier generation.

## PostHog

A `posthog` connection holds the project key, and a `posthog` entry in a scope chooses what that scope sends.

- **`turns`** (on by default) sends an `agent_turn` event for each finished execution: its outcome, attempt, executor and binding, kind of Work, duration, tokens and cost.
  It also carries `status`, the state the turn ended in, and `trigger_type` and `trigger_at` for the Event that started it.
  The time from one turn's event to the next turn's `trigger_at`, for the same `work_id`, is how long the Work stayed in that state, such as how long a person took to answer a `help`.
- **`records`** (none by default) sends the [lifecycle records](../observability-history/#records) you name, as exact names (`work.transitioned`), families (`execution.*`) or `*`.
  `lease.renewed` and `ingress.scan_page` are frequent, so prefer families to `*`.
  Records are already redacted, and one sent twice counts once in PostHog.
- **`telemetry_events`** (on by default) sends the host's own events, such as reports and fixes.
  One about the machine and not a scope goes to every such entry, once for each project and `distinct_id`.

**A failing PostHog never delays the runtime.**
What it misses is lost and counted, and doctor reports `capture_failing`.
Doctor's `posthog-auth` checks only the key's form, because PostHog can't be asked about a key without sending an event.
A daemon dry run sends nothing.

## Operator tools

- **`open-conduit adapters [TYPE] [--json]`** lists each integration found and the config fields it takes.
  A package that is refused, for an invalid manifest for example, is named on stderr.
- **`open-conduit route KEY [--scope S]`** explains why a key's Events went where they did.
  It shows the decision recorded at the time and predicts nothing.
- **`open-conduit config edit [--file F]`** is a full-screen editor that lists each integration's fields.
  Secret references stay references, shown redacted, and only a document that validates is saved.
- **`runs log`, and the TUI's log view (`l`)**, show a Claude Code, Codex or Antigravity turn's activity, also while it runs (`--follow`).
  In the TUI, `t` switches to the raw transcript and stderr.

## Limitations

- **Deleted issues** aren't reported as closed.
- **Scopes that share a tracker** need route matches that don't overlap, or both can claim an issue that is reopened, or that finished Work left open.
- **Waiting on an issue or PR, and scheduled holds,** are GitHub-only.
  Tracker agents use the built-in `wait`.
- **Bitbucket comments** aren't sent again in the background.
  If one is refused for a rate limit or its answer is lost, the agent calls again.
