---
title: "GitHub ingress, routing policy and projections"
description: "How the GitHub extension observes issues, pull requests, comments and checks, claims issues and pull requests as Work and projects status back to GitHub."
---

The GitHub extension observes a repository's issues, pull requests, comments, reviews and checks, claims the issues and PRs you admit as Work, and shows each issue's Work on GitHub as labels, comments and reactions.
It is a package bundled with the release, built only on the public contracts.

[Engineering tools, waits and playbooks](../engineering-tools/) covers what agents call, and [operator setup](../operator-setup/) the webhook listener, tunnels and doctor.

## Configuration

The [configuration reference](../../reference/config/#github-github) lists most of the connection's and entry's fields.
This section covers what it leaves out.

**Credentials** come only from the connection's `secret_refs`.
They are read when needed and again after GitHub refuses one, so a rotated secret needs no restart.
A failure never shows the reference or its value.
A private key is the App's PEM; hex-encoded, or with its line breaks written as `\n`, works too, because that is how macOS Keychain and environment variables often hold it.
Writes go out as the bot App when the connection has one, and reads as the sign-in identity.
A binding whose `connection` is another `github` connection writes as that one, so a reviewer can have its own App.

**Changing config.**
A change to how the connection signs in (`auth`, the App IDs, `app_api_url`, `git` or its `secret_refs`) applies in place.
An entry that is removed, renamed, moved to another scope or given another `namespace` takes effect at the apply too.
So does a change to its `track_pull_requests`, `labels` or `reconcile_seconds`.
Any other change to an entry, its move to another connection, or a new `api_url` reports `restart_required` until the daemon restarts.
Routes read the current config, so a change takes effect there at once.
All of `admit` does so everywhere: it applies to what is observed after the change, and a comment already accepted stays as it was judged.
`read_repos` takes effect at each run's next git command or read, though a repository's SSH addresses are signed in only in runs that start after it is listed.

**Who may start Work, and what else is read:**

| Field | Meaning |
| --- | --- |
| `admit` | Who may start Work, and whose comments it hears. `authors[]` lists GitHub author associations (`OWNER`, `MEMBER`, `COLLABORATOR`, `CONTRIBUTOR` and so on), or `"*"` for anyone. The default is `OWNER`, `MEMBER` and `COLLABORATOR`, and an empty list is refused. `forks` (default false) lets a `pull_requests` route claim PRs from forks, and any fork's PR join the issue it names. `commenters[]` (default none) lists logins, bots included, whose comments are heard too, or `"*"` for anyone's ([who is heard](#who-is-heard)). A login means [the account that had it](#named-logins). |
| `track_pull_requests` | Default false. Also observes every PR under a key of its own, for [pull request Work](#pull-request-work). |
| `acknowledge_issues` | Default false. Also observes each new issue's opening under a key of its own, for [acknowledgement Work](#acknowledgement-work). Needs `track_issues`. |

A few listed fields need more than a line:

- **`tracker`** `{repo, namespace}` names a shared tracker whose issues this repository's PRs reference as `owner/repo#N`.
- **`reconcile_seconds`** is how often the repository is read.
  Without it, `settings.reconcile_seconds` applies.
  With neither set, that is every 15 minutes when the daemon has a webhook listener, as a safety net for lost deliveries, and every minute when it has none.
  - **Reading a quiet repository costs almost nothing**, because GitHub doesn't count an unchanged answer against a token's hourly allowance.
    It counts what changed since the last pass, so a very busy repository costs more.
  - **To slow it down** for a token near its limit, set `900` here, or in `settings.reconcile_seconds` for every source.
- **`no_checks_minutes`** is how long a PR head without checks waits before `github.checks.none`, and one missing a check the base branch requires before `github.checks.missing`.
  With `-1` such a head stays pending.

**A route** uses the handler `github` and takes this `config`:

| Field | Meaning |
| --- | --- |
| `claim` | `issues` (the default), `pull_requests` or `acknowledgements`. |
| `drafts` | With `pull_requests`, `true` claims draft PRs too. |
| `authors` | With `issues` or `pull_requests`, claims only what these logins opened, such as `dependabot[bot]`. Anyone else's falls through to the next route. The first route that admits an author takes what they open, so to give someone `admit` already admits a route of their own, put it before the one without `authors`. Naming a login admits [the account that had it](#named-logins) in place of `admit.authors`; the labels and `admit.forks` still hold. An issue claimed by hand or held by `github-hold` goes to a route without `authors`. |
| `match` | With `issues` or `pull_requests`, `{"labels": ["docs"]}` claims only what carries one of these labels, compared without case. The rest falls through to the next route, so put the route without `match` last. It admits nobody and nothing by itself: the entry's `labels` and `admit` still hold. A label added later counts while nothing has claimed the issue. An issue held by `github-hold` goes to a route without `match`. |

### A brokered App

Whoever holds an App's private key can mint a token for every installation of the App.
When several daemons share one App, or its key can't leave an HSM or KMS, a daemon shouldn't hold it.
`app_api_url` names a broker you run that does.

The daemon sends the calls that authenticate as the App to the broker, in GitHub's shape and at the same paths, and everything else to GitHub:

- `GET /repos/<owner>/<repo>/installation`
- `POST /app/installations/<id>/access_tokens`, always naming `repositories`, and sometimes `permissions`
- `GET /app`

`app_private_key` and `bot_private_key` are then the daemon's own keys, which the broker has registered, and `app_id` and `bot_app_id` the IDs it knows the daemon by, which needn't be numeric.
They go in the `iss` of an RS256 JWT.
GitHub would refuse that JWT, so the daemon's key on its own reaches nothing.

The broker must:

- verify the JWT against the key it registered;
- refuse a repository or installation the daemon may not use;
- refuse a token request that names no `repositories`, or any outside the daemon's set, because the App's installation may cover other teams' repositories;
- make each call it allows with the App's own key, and answer as GitHub does.

It refuses as GitHub does for a repository the App isn't installed on (404 or 403), which the connection test reports as `repo_unreachable`.
`init github --broker URL --broker-id ID --broker-key REF` writes such a connection.

**Decision: the broker emulates GitHub.**
A token protocol of our own would have needed its own versioning, and a second path for scoping, caching, doctor and the bot's identity.
The cost is that the broker must answer these endpoints as GitHub does.

## Rate limits

- **An unchanged poll is free.**
  Reads are conditional, and GitHub doesn't count an unchanged answer against the limit.
  The cache is in memory, so a restart starts cold.
- **A limit pauses only its own budget.**
  A budget is an App's installation, across all its tokens, or a plain token.
  Calls on it fail locally until the limit lifts, except a token's own revocation.
  GitHub can count one budget's requests on more than one counter.
  When one is spent, requests known to be on another still go out.
- **The last fifth of an hour's allowance is for webhooks and agents.**
  Reconciling slows down once less is left, and doctor says the source is `paced by the provider until` a time.
  How much is kept back shrinks as the hour runs out, so reconciling goes on unless something else spends the rest.
- **An unfinished listing is an error**, never a short success.

## Git as the bot

A connection's `git` says who git works as in runs on its repositories: `owner` (the default) is you, with your own credentials and identity, and `bot` is the App, which `bot` therefore needs.
A binding's own `github` connection decides, else the repository entry's.

With `git` `bot`:

- **The token never enters the run.**
  Git's `https` remotes go through the toolbelt's [git transport](../toolbelt-management/#git-transport), where the host signs requests in.
  Your credential helpers are cleared, so git can't use your own login instead.
- **A token is narrow and short-lived.**
  It covers one repository, with `contents: write`, what the run's granted operations need and any `git_permissions` you add, and is revoked when the segment ends.
  It is handed out once GitHub's git service accepts it for push, because a new token can be refused for a few seconds.
- **`github.git.read` is the grant for an agent that only reads**, in place of `github.git.credential`.
  Its token has `contents: read` alone, so GitHub refuses a push, and the host refuses it as well.
  A run granted it whose git wouldn't sign in with that token (`git` isn't `bot`, or the Work is for no single repository) fails before it starts, rather than using a login that may push.
  A binding granted both operations can push.
- **Other repositories are read only if the repository's entry lists them.**
  `read_repos` (`["acme/shared"]`) lets any Work of the entry fetch a private submodule or dependency, by its `https` or SSH address.
  Without an issue or PR of its own, Work may read what any entry in its scope lists.
  For a repository [only its binding grants](../engineering-tools/#which-repositories-a-work-may-use), it may read what the entries that register that repository on the binding's connection list, in whichever scope they are.
  - The token is for that one repository, with `contents: read` whatever else the run's own has, and the host refuses pushes as well.
    The App must be installed on each repository, and a broker must allow it.
  - It is empty by default, because someone who can start an agent here may not be allowed to see the other repository, and the agent could show them its code.
  - The Work's own repository keeps its write access if it is listed too.
  - The operations that [read a repository without a checkout](../engineering-tools/#reading-a-repository) take a listed one too, whatever `git` is.
- **A binding can have a list of its own instead.**
  Its `access.github` names every repository its runs may use and the operations allowed in each ([which repositories a Work may use](../engineering-tools/#which-repositories-a-work-may-use)).
  git gets a token for each by those operations, and a run whose git wouldn't sign in with one fails before it starts.
- **Commits are the App's.**
  Its bot user is author and committer, and signing is off, because your signing key isn't the bot's.

Otherwise the run gets a helper that offers git its `GH_TOKEN`, else `GITHUB_TOKEN`.
Git asks your own helpers first, so on the host it is a fallback, and in a container it is how a personal access token reaches the repository.

A run whose git identity can't be looked up fails before it starts (`run environment unavailable`).
Doctor's `github-git-bot` warns when a git workspace binding isn't granted `github.git.credential`, or pushes over SSH, which skips the transport, and when a binding's `github.git.read` can't be held to reading.
`init github` grants it.

## Ingress and canonical identity

Push and reconcile normalize the same way, so a change seen by both is [one Event](../event-ingress/).

| Events | Keyed to |
| --- | --- |
| `github.issue.open`, `.closed` | The issue, `issue/N`, or its generation after a reopening |
| `github.pull_request.open`, `.closed`, `.merged`, `.conflicts`, `.dequeued` (left the merge queue without merging) | The tracker issue the PR belongs to, else `pr/N` |
| `github.comment.human`, `.bot`, `.agent` (conversation, inline and review) | Their issue's or PR's key |
| `github.checks.pending`, `.passed`, `.failed`, `.none`, `.missing` | The PR's key |
| `github.delivery` | The raw webhook delivery, for webhook jobs. A scan can't bring it, so one missed is lost unless GitHub [sends it again](#push). |

- **An event type names a state, not a webhook action**, because reconcile sees only states.
- **Projection never feeds back.**
  An issue's Event leaves out comment counts, update times and status labels.
- **A PR belongs to one issue.**
  It is found from the branch (`branch_pattern`) first, then from a closing or reference keyword in the PR's body.
  A shared tracker accepts only `owner/repo#N`.
  A reference to a missing or transferred issue leaves the PR under its own key.
- **A PR that [Work without an issue opened](#prs-that-work-without-an-issue-opened) stays with that Work**, whatever issue its description names later.
  The issue's Work hears only that the merge closed the issue.
- **A PR from a fork joins the issue it names only when its author is [heard](#who-is-heard)** or `admit.forks` is on, since anyone can name an issue.
  Otherwise it stays under its own key, and `github.pr.list` marks it `someone_elses`.
- **A reopened issue is a new generation**, with Work of its own that is linked to the old.
  If the earlier generation's Work is still active, it hears the close and winds down.
  A PR stays with the generation current when it was created.
- **A push doesn't make old feedback new.**
  An inline comment is observed on the commit it was made on, and a review carries no commit, because GitHub moves both when the PR's head moves.
- **A review is news once.**
  An edited review is marked as such and not delivered again, and a dismissed one isn't observed.
- **An approval counts without any text.**
  It ends a wait on `pr:N:commented`.
  For the Work that owns the PR or its issue it is history, not input, so it starts no turn and holds up no merge.
  Any other review without text isn't observed, since GitHub wraps every inline comment in one.
- **One conflicting head is one Event**, however often its base moves.
  A PR that is only behind its base isn't reported.

`track_pull_requests` and `acknowledge_issues` observe a second copy of a PR, or of an issue's opening, under a separate key, so that Work can own the copy without taking the original's key from other Work.
An opening is not copied when it is more than 72 hours old, so turning acknowledgements on doesn't thank the authors of old issues, or when its author's permission couldn't be read, so a private member isn't taken for an outsider.

### Push

The signature is verified before the body is parsed.
Without a webhook the daemon runs on reconcile alone, which costs latency, and raw deliveries.

| Answer | When |
| --- | --- |
| 202 | Every entry the delivery is for has durably accepted it. The body is `{"entries": n, "duplicate": bool}`. |
| 400 | It isn't a well-formed GitHub delivery. |
| 401 | The signature is wrong. |
| 413 | The delivery is over 10 MiB. |
| 421 | No entry is for the delivery's repository. |
| 422 | The delivery is invalid and always would be. |
| 503 | An entry didn't accept it, or the secret is unavailable. |

**A managed webhook.**
With `manage_webhook`, the entry's repository hook is written when the daemon starts, then compared every five minutes and rewritten if it was disabled or its URL, events, settings or secret differ.
A secret changed through Open Conduit, or by a config apply, reaches GitHub at once, and one changed elsewhere within about five minutes, or on a restart.

**A webhook that didn't get through.**
GitHub doesn't send one again by itself, but it keeps each delivery of a repository webhook for three days.
The extension looks for those that failed and has GitHub send each again, once.

- **For a managed webhook** that is every five minutes, and half a minute after a start.
  For one you added yourself it is about once an hour, and after a start too, if the daemon has a public URL to know it by.
- **It needs the grants of `manage_webhook`**: Webhooks read/write, or `admin:repo_hook`.
  Without them nothing is sent again, and the `github` check says so.
- **After a long outage** it takes a while.
  Each webhook is read back 1,000 deliveries a minute, then those that failed are sent 30 a minute, oldest first.
  One still waiting after three days is lost, and the extension's log warns of it.

### One webhook for a connection

A GitHub App or an organisation has one webhook for all its repositories.
Point it at `POST /github/<connection>`, which is served when the connection's `secret_refs` name a `webhook_secret`.
The entries then need no secret of their own.

- **Each delivery goes to every entry of the connection for its repository.**
  If one entry fails, the rest are still tried and the answer is 503.
  GitHub doesn't redeliver on its own, and the extension asks it to only for a repository's webhook; redeliver by hand or through the API, and entries that had accepted it ignore the repeat.
- **The config stays the only list of repositories.**
  A delivery for another repository, or an App event without one such as `installation`, is answered 421.
  The `github` check counts them, and the extension's log has each as `github delivery for no configured entry`.
  The App's own ping is acknowledged.
- **`manage_webhook` does nothing here.**
  The `github` check warns `manage_webhook_ignored`.

### Reconcile

A scan reads open issues and PRs, those closed within the horizon, and recent comments, so its cost follows recent activity and not the repository's history.

- **The horizon reaches back over failed scans.**
  It is `closed_horizon_hours`, or back to the start of the last complete scan when that is earlier, up to 168 hours (or two `reconcile_seconds`, when longer).
- **One unreadable item doesn't stop the scan.**
  The rest is published and the source reports what it is missing.
  A PR whose issue can't be read is left out, because observing it under its own key would part it from its issue's Work.
- **Anything wider fails the page**, so nothing is wrongly reported absent.
  Doctor shows `rate_limited` or `http_<status>` with GitHub's message.
- **Some things are out of reach**: what GitHub no longer lists, what closed before the horizon, and raw deliveries.

## Route policy

**An issue is claimed** when all of these hold:

- It is open, has no skip label, and has a required label if you configured any.
- It doesn't carry the claimed label, unless it was reopened.
  A claimed issue with no Work here belongs to another Open Conduit.
- Its author is admitted.

**An author is admitted** when any of these holds:

- Their association is one `admit.authors` names.
- They can write to the repository and `admit.authors` names `COLLABORATOR`.
  GitHub reports a member whose org membership is private as `CONTRIBUTOR` to a connection that can't see it, so the extension reads their permission.
- They are the bot this connection writes as, which is how issues an agent files are worked.

Any other bot needs `admit.authors`, or a route's `authors`, to let it in, whatever its text says, because release notes and workflow output carry outside text.
An identity or permission that can't be read never admits its author.
Scheduled issues are claimed by the [`github-hold` route](../engineering-tools/#scheduled-holds) instead.

**Work that owns an issue hears** new comments and reviews with a body by [admitted people and agents](#who-is-heard), closes, merges, finished checks, merge conflicts and a PR leaving the merge queue without merging.
It doesn't hear edits of comments already seen, its own notes, pending checks or updates to something still open.
A comment edited before Open Conduit first saw it is a new comment.

**Its own comments, and its PR's opening, stay in its history** without being input.
A marker can be copied, so a comment is shown as the Work's only when the Work's own record says it posted it.

### Who is heard

A comment or review starts a turn, or ends a wait, only when its author is one of these:

- someone `admit.authors` admits;
- a login named by `admit.commenters`, or by the `authors` of the route that claimed the Work;
- the account any GitHub connection of this daemon writes as, so a reviewer with its own App reaches the builder.

From that follows:

- **Nothing is lost.**
  Anyone else's comment is attached to the Work's history without being input, and the route trace says why and names the setting.
  `github.issue.view` and `github.pr.view` mark it `not_admitted`, by who is admitted when the thread is read.
- **A bot's comment without an agent's marker is heard only when `admit.commenters` names the bot.**
  Most are another tool's output, so `"*"` doesn't bring them in.
- **A marker counts only with its author.**
  A comment is an agent's when it carries one and its author is heard, and the Work's own only when one of this daemon's connections posted it.
  Otherwise it is its author's.
- **What people wrote is quoted** in the events an agent is sent, so no line of it reads as a heading or an event.
- **A comment is judged once**, when it is first observed, and its Event says what its author was then (`author_standing`).
  So the route and every wait answer alike about it, whatever its author or the config becomes later.
- **An author GitHub can't tell us about for now** isn't taken for a stranger.
  Their comment is left for the next scan.
  The two views mark them `not_admitted` meanwhile, since a thread can be read again.

**A comment can restart Work whose retries are spent**, if its author is a person `admit.authors` admits ([retries](../execution-scheduling/#outcomes-handoff-and-retry)).
A comment by anyone else who is heard is input, but waits for a manual retry.

**Labels decide only this claim.**
Work's lifecycle never reads them.

**A claim by hand starts an issue again** once its Work has ended, whether it was cancelled, failed or completed.
The new Work succeeds the old one under a key of its own, `issue/N/claim/2`, then `/claim/3` and on, and the issue's news goes to it.
Conditions the issue was waiting for before the claim don't count for it.
A reopened issue is claimed in its current generation, and Work left from an earlier one must end first.
An issue whose Work ended in another scope, before its entry moved or because it did, is refused: that scope keeps its news until it is reopened.

### Named logins

A login in `admit.commenters` or a route's `authors` names the account that has it when the entry first sees it there.
The entry looks the account up and keeps its ID, and from then on the login admits that account alone.

- **When another account has the login**, or none had it to begin with, it admits nobody.
  The route trace says so, and the `github` check names the login (`login_moved`), which it looks up again about hourly.
- **To accept the new account**, take the login out of the config everywhere the entry's scope names it, apply, and put it back.
  Disabling the scope doesn't forget the account.
- **While GitHub can't be asked**, a login not yet looked up admits whoever has it, and the lookup is tried again.
- **`Copilot` is never tied to an account.**
  GitHub shows that login for two bots of its own and looks up neither by it.

### Pull request Work

A route with `{"claim": "pull_requests"}` gives each open PR `github.pull_request` Work of its own, which owns `pull_request/N`.
What it does is up to the binding and its playbook; a [review bot](../../guides/github-bot/#a-review-bot-for-every-pr) is one use.
It needs an entry with `track_pull_requests`, and the route trace says so when it is missing.

- **Claimed:** an open PR that isn't a draft (unless `drafts`), isn't from a fork (unless `admit.forks`), and whose author the route's `authors` names or, when it has none, `admit` admits.
  A draft is claimed once it is ready for review.
  A PR whose issue has Work is claimed all the same.
- **Claimed by hand:** `open-conduit claim 34` gives a PR that is already open the Work the route would have started, by the same rules.
  Unlike an issue's claim it overrides none of them, so a refusal gives the route's reason.
  As with an issue, it can be claimed again once its Work has ended, under `pull_request/N/claim/2` and on.
- **Heard:** what an issue's Work hears of its PRs, and also pushes and changes of title, body or draft state.
- **Waiting:** between passes the agent calls `github.wait`, with no condition needed.
  Its `ignore` drops news its role doesn't act on.
- **Not claimed again by itself:** a PR reopened after its Work completed, because the completed Work keeps the key.
  Claim it by hand.

The PR operations default to the Work's PR, and nothing labels it.

### PRs that Work without an issue opened

Work that owns no issue, such as a Slack thread's or a job's, can open a PR with `github.pr.create` ([code work without an issue](../engineering-tools/#code-work-without-an-issue)).
The PR becomes that Work's, and its merge, close, conflicts, leaving a merge queue, finished checks and new comments reach the agent that opened it, on the binding it already runs on.

- The scope needs a `github` entry for the repository and at least one `github` route, whatever it claims.
  Set `track_issues: false` when the repository's issues aren't used.
- An issue's or a PR's own Work is given the PRs it opens with `access.github` in the same way ([pull requests from another branch](../engineering-tools/#pull-requests-from-another-branch)).
- No executor can claim a PR this way itself, because only the tools can publish the Event that assigns it.
- A PR that belongs to a tracker issue goes to that issue's Work, so `github.pr.create` refuses an issue's branch or link here.
  Once the PR is open, anyone can link it to an issue and its news still reaches the agent that opened it.

### Acknowledgement Work

A route with `{"claim": "acknowledgements"}` claims the opening of a new issue whose author `admit.authors` does **not** admit, as `github.issue.ack` Work.
Use it to thank outside authors ([recipe](../../workflows/acknowledge-issues/)).
It needs an entry with `acknowledge_issues`.

- **Never for bots**, and labels don't matter.
  The route trace gives the reason for each issue skipped.
- **Once per issue.**
  The Work takes no further input, and a reopened issue isn't acknowledged again.
- **The issue stays free.**
  The Work doesn't own the issue or touch its labels, so the issue can still be claimed later.
- **It can read and comment on the issue.**
  Operations that do an issue's work are refused with `acknowledgement`.

### Which scope routes an entry's events

An entry's Events are routed only in the entry's own scope, by that scope's routes and those it inherits from its parents.
A route in any other scope, including one from an [included folder](../config-management/#included-folders), never sees them.

To claim the same repository's PRs from another scope, give that scope its own entry for the repository, with its own `namespace`, `track_issues: false` and `track_pull_requests: true`.
It polls the repository again, which is cheap, and needs its own webhook or runs on reconcile alone.
Where the binding may live in the repository's scope, a second route there is simpler.

## Projections and marked comments

**Labels** follow the Work's state, and only the managed ones are touched.
They are set again when the state changes, and every `verify_seconds` while the Work is live, which repairs drift.

- The **claimed** label is on while the Work owns the issue.
  It comes off when the Work completes, because nobody is listening any more.
  Failed Work keeps it, as does Work cancelled after it was admitted.
- An issue held by `settings.admission_limit` has Work but no claimed label until a place frees ([admission](../execution-scheduling/#admission)).
  Another Open Conduit on the same repository has only the label to go on, so it can claim an issue held here.
- **Status** labels come from what the agent declared at the end of its turn, else `done` for completed Work, and `help` for failed Work or Work whose latest run failed with nothing due to try it again (`state.retry`).
  None is shown while an attempt runs, and Work waiting on something carries `scheduled` instead.

**Comments are posted once.**
Each is recorded before it is sent and carries a hidden marker.
If GitHub's answer is lost, the extension looks for the marker before it posts again.

- **A refused comment** was not posted.
  An agent is told GitHub's reason and can correct it.
  With nobody to correct it, the pass reports the code, such as `comment:http_422`.
  A refusal of the content (400, 413 or 422) is final, and a refusal of access is tried again after a minute, doubling up to a day.
- **A rate limit or a refused credential** leaves the comment to a later pass.
- **The same request with different text** is refused as `intent_conflict`.

**An issue still open when its Work completes gets one notice**: the agent has finished, a comment won't reach one, and claiming the issue by hand, or closing and reopening it, brings one back.

**Work that stopped for good gets one comment each time it does**, on its issue or its own PR, in the entry's `failure_comment` words if it has any.

- It never repeats the error.
- It isn't posted if the agent declared a status or a comment before it failed, or once the Work has started again.
- Held Work's issue is left as it is until the hold is off, but for two holds that get one comment each, in words of their own, or in those `failure_comment`'s `reasons` has for `secret_unavailable` or `person_budget`.
  `failure_comment`'s `disabled` turns them off too.
  - Held for a [missing secret](../execution-scheduling/#missing-secrets): the comment names the secret as the config does, and isn't repeated for the same one.
  - Held for the [budget of the person who asked](../../guides/budgets/#give-each-person-a-limit): the comment mentions them and leaves out the limit, since the repository may be public.
    It isn't repeated for the same limit in the same period, and Work the issue's agent handed on is told of on the issue.
- A failure from before the first pass that could comment gets the label alone, so an upgrade, or turning the comment back on, is silent about old issues.

**Reactions** acknowledge what was heard: `+1` for each human comment delivered to Work.

**A comment can answer a question.**
When its first line is `/<action>` or `/<action> <input>`, such as `/answer approve`, the action is asked for as the comment's author, and its provider decides whether they may.
`+1` means it was taken and `confused` that it was refused.
An edited comment asks for nothing, because someone other than its author may have edited it.

## Setup probes

A [setup session](../setup-sessions/) can ask which accounts and repositories GitHub offers, through `gh` or through a connection its scope is authorized for.
The answer never includes a token or GitHub's own error text.
A connection the host didn't grant is refused, because falling back to `gh` would answer as another account.
An App behind a broker can't list repositories, so name them.

It can also ask what a repository is written in, by name, when an applied entry has it as its `repo`.
That is read through the entry's own connection, which the session's scope needn't be authorized for.
