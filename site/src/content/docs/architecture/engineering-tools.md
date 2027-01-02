---
title: "Engineering tools, waits and playbooks"
description: "What the GitHub operations guarantee an agent and its operator: which repositories they reach, how work lands, what a wait means, scheduled holds, checks and playbooks."
---

An agent working on GitHub uses operations on its toolbelt: it reads and writes issues and PRs, waits on other work, and follows a playbook.
This page says what those operations guarantee, what they refuse and what an operator can change.
They are built on public extension points, and nothing about issues, PRs or labels is in the core.

An agent calls an operation through the MCP `call` tool or with `os call <operation> --data <json>`.

## Tool operations

- **Authority is checked where the call is served.**
  No prompt, playbook or PR text can widen what an operation does.
  The Work a call serves is read from stored state, never from the caller.
- **A post is made once.**
  Comments, replies, reviews and new issues are recorded before they are sent and carry a hidden marker.
  A retry, a lost response or a restart finds the post by its marker rather than posting again.
  Until then the call answers `pending`, as it does under a rate limit, and a later pass finishes it.
  A post GitHub refuses leaves nothing behind, and the refusal gives GitHub's reason (`github_unprocessable`, `github_forbidden`, `not_found` or `github_refused`).
- **An agent doesn't hear itself.**
  Posts carry the Work's marker, so its own comments and reviews never come back as news.
- **A permission refusal names what is missing.**
  `github_forbidden` says which permission GitHub, or the App's installation, lacks.
- **Dry run covers posts, edits, merges, workflow starts, check reruns and pushes.**
  With `projection.dry_run`, comments and their edits, reviews, issues, labels, PR creation and edits, resolving threads, uploads, merges, branch updates, workflow starts and check reruns report `dry_run` and change nothing.
  `git push` over `https` fails and says it is a dry run, while clone and fetch still work.
  Open Conduit can't stop a push that doesn't go through it: one over SSH with your own key, or one from an agent that holds your git credentials and changes the run's git settings.

The [toolsets](../toolbelt-management/#toolsets) `@github.author`, `@github.pulls`, `@github.reviewer`, `@github.workspace` and `@github.holds` grant what each role needs.
`@github.pulls` is for Work tracked outside GitHub, such as a Linear or Jira issue: the PR operations, and none on issues.
None includes `github.issue.close`, `github.pr.merge`, `github.pr.dequeue`, `github.pr.update-branch`, `github.workflow.run` or `github.pr.search`: grant those by name.

### Which Work may call what

Most operations serve any Work in the scope, so a Slack thread, a job or a triage can review a PR or file an issue.

| Operations | Which Work | Which repository |
| --- | --- | --- |
| `github.pr.view`, `.diff`, `.search`, `.comment`, `.reply`, `.resolve`, `.review`, `.merge`, `.dequeue`, `.update-branch`, `github.file.view`, `.list`, `.search`, `github.commit.list`, `.view`, `.compare`, `github.branch.list`, `github.checks`, `github.checks.log`, `github.workflow.run`, and `github.pr.list` with `open` (every open PR) | any | `repo`, else the Work's own, else the scope's only one, else the binding's |
| `github.context`, `github.wait` | any | as above |
| `github.issue.list`, `.view`, `.comment`, `.create`, `.release` | any, but an acknowledgement can't call `.release` | the Work's own tracker, else the scope's first, or another scope's with `project`, or with `repo` one that [`access.github`](#which-repositories-a-work-may-use) lists |
| `github.pr.create`, `.edit`, `.list`, `github.checks.rerun` | an issue's Work, or [Work without an issue](#code-work-without-an-issue); a PR's own Work only with `access.github` | the issue's own; for other Work, or with `access.github`, `repo` |
| `github.comment.edit` | the Work that posted the comment, on its own issue or PR, or a PR it opened | its own, or `repo` |
| `github.attachment.get` | Work with an issue or PR | see [files](#files-and-logs) |
| `github.issue.close`, `github.attachment.upload`, holds | an issue's Work | the issue's |

The refusals say which rule applied:

- `repo_required`: the scope registers several repositories, and the call must name one.
- `unregistered_repo`: neither the scope nor the binding allows that repository (for an issue operation, only `access.github` does), or for a [read](#reading-a-repository), `read_repos` doesn't list it either.
- `read_repo_unavailable`: `read_repos` lists it, but the App isn't installed on it or can't read its contents.
- `other_repo`: an issue's Work named a repository other than its own for its PR, and its binding has no `access.github`.
- `number_required`: Work without an issue must name the one it means.
- `no_issue`: the operation needs an issue's Work.
- `acknowledgement`: [acknowledgement Work](../github-extension/#acknowledgement-work) can't open or edit PRs, upload files, or hold, release or close an issue.
- `pull_request_work`: a PR's [own Work](../github-extension/#pull-request-work) opens PRs only when its binding has `access.github`.
- `no_repository`: the scope registers no repository and the binding grants none, or the binding's `access.github` allows the operation in none.
- `operation_not_allowed`: the binding's `access.github` lists the repository without this operation.
- `no_connection`: the binding has `access.github`, names no `github` connection, and its scope has no one connection to use instead.

**Another PR stays its owner's.**
Commenting on or reviewing a PR never attaches it to the calling Work.
The Work that owns it hears the post as another agent's.

**Another scope's issues need a grant.**
`project` names a scope by ID or name.
Creating, commenting or releasing needs that scope in the caller's `authorization.file_scopes`; listing and viewing accept `file_scopes` or `read_scopes`.
`not_allowed` names the grant to add, and `no_project` means there is no such scope or it has no tracker.
The call uses the other scope's connection, and an issue created there can't be held (`hold_unsupported`), because that scope's own routes decide when it starts.

### Which repositories a Work may use

Which events start Work and which repositories an agent may use are separate decisions, and both are the operator's, in config:

- **An entry** registers its repository and brings that repository's events to the scope.
- **A binding** that names a `github` connection and a `git` resource whose `repository` is on that connection's host may use that repository with no entry in the scope.
  It acts as the binding's connection.

The allowed set is both together.
A prompt can only name one of them.
A repository only a binding grants brings no events, so waiting on its PRs or issues is refused (`not_registered`).
Nothing works its issues either, so one opened there can't be held or backlogged (`hold_unsupported`, `backlog_unsupported`).

**A binding with `access.github` has what that lists, in place of both.**
It lists repositories, each with the operations allowed there ([give one agent its own repositories](../../guides/github-bot/#give-one-agent-its-own-repositories)).
The entries' `read_repos` don't count for it either, and no other binding has what it lists.
A call that names no `repo` acts on the Work's own repository, else the only one listed with that operation, else, of those, the one its `git` resource clones.
The list is read at each call, so a change holds for runs already going.

### What works in a second repository

`access.github` can list any operation for any repository, and most then work there, whatever started the Work.
The exceptions act only on the Work's own issue, or need an entry in the scope for the repository.

| Operation | In a second repository |
| --- | --- |
| `github.git.read`, `github.git.credential`, `github.pr.view`, `.diff`, `.search`, `.comment`, `.reply`, `.resolve`, `.review`, `.merge`, `.dequeue`, `.update-branch`, `github.pr.list` with `open`, `github.checks`, `github.checks.log`, and the [reads without a checkout](#reading-a-repository) | Any Work. |
| `github.attachment.get` | Work with an issue or PR, for a link under that repository. |
| `github.pr.create` | Any Work, [from a branch it names](#pull-requests-from-another-branch). |
| `github.pr.edit`, `github.checks.rerun`, `github.comment.edit`, `github.pr.list` without `open` | Any Work, for the PRs it opened in a repository that an entry in its scope registers. |
| `github.wait` | Any Work, on PRs in a repository that an entry in its scope registers. |
| `github.workflow.run` | Any Work, where the binding's `access.github` lists the workflow for the repository, or an entry in its scope does. |
| `github.issue.view`, `.comment`, `.list`, `.create`, `.release` | Any Work, naming it with `repo`. An issue opened there can't be held. |
| `github.issue.close`, `github.attachment.upload`, `github.hold`, `github.hold.status` | None: they act on the Work's own issue. |

**Listing a repository is enough to file there, even when another scope works its issues.**
`file_scopes` isn't needed as well.
Both are written in the calling scope's own config, so asking for both would only have its operator say the same thing twice, and neither asks the other scope.
List `github.issue.create` or `.comment` with that in mind: the other scope's routes treat the issue or comment like any other by that account, and may start an agent on it.
What keeps them from it is their own config, such as `admit.authors` or a required label, or `backlog: true` on the issue, which adds that scope's label.
Naming the scope with `project` still goes by `file_scopes` and `read_scopes`, and acts on that scope's connection rather than the run's.

### Reading a repository

An agent can read a repository without a checkout: its files, commits and branches, what changed between two commits, and where some text appears.

- **`github.file.view`, `.list` and `.search` read one commit,** and every answer names it.
  A call can name the commit.
  One that doesn't reads the version the Work's checkout is based on.
  Work with no version of that repository reads the head of the PR it is for, or else of the base branch.
- **Commits and branches are read as they are now,** whatever version the Work is at.
- **`github.file.search` downloads the commit's files to search them.**
  That takes a few seconds, or longer for a large repository, and one over 256 MiB compressed is refused (`repository_too_large`).
  It covers any commit, not only the default branch, and names the files it couldn't search.

- **`repo` can also be one that `read_repos` lists** for the Work's repository ([other private repositories](../../guides/github-bot/#let-agents-read-other-private-repositories)).
  Only these operations take it.
  They read it as the entry's connection, with a token for that repository alone that has Contents read.
  Without a GitHub App there is no such token, and the call is refused `github_static_token`.

### Issues

- **`github.issue.create`** opens follow-up work.
  `wait` or `until` holds it ([scheduled holds](#scheduled-holds)).
  `backlog: true` adds the project's backlog skip label, so no route claims it.
  The two can't be combined, and a project with no skip labels refuses `backlog_unsupported`.
- **`github.issue.release`** takes an issue off the backlog.
  It removes only that label, since any other skip label is a person's to remove.
  `kept_back` in the answer says what else still keeps the issue from starting, and `not_on_backlog` means there was nothing to remove.
- **`github.issue.close`** closes the Work's own issue and no other.
  Grant it by name to let an agent close its issue when someone asks; without it, the playbook has the agent leave the close to them.
  `reason` is `completed` or `not_planned`.
  An issue reopened since the Work claimed it is refused `issue_reopened`.

### Editing a comment

`github.comment.edit` replaces the text of a comment the Work posted, in this turn or an earlier one, so an agent can keep one report up to date.
It takes the comment's ID, from the call that posted it or from `github.issue.view` and `github.pr.view`, and the whole new text.
It edits conversation comments and replies in review threads, not reviews.

The record of the post proves whose a comment is, since anyone can copy the marker.
The edit keeps the marker, so it is not news to any agent.

| Refusal | What it means |
| --- | --- |
| `not_own_comment` | A person, another Work or Open Conduit itself wrote it. The message says which. |
| `other_item` | The Work posted it, but not on the issue or PR it is working. |
| `wait_comment` | It records what the Work waits for, which only `github.wait` changes. |
| `comment_not_found` | It was deleted. Post a new one. |
| `no_item` | The Work has no issue or PR of its own. |

### Pull requests

- **`github.pr.create`** closes the issue on merge (`Closes #N`) when the PR is from the issue's branch, or only refers to it with `closes_issue: false`, which suits every PR but the last of several.
  A retried create returns the open PR.
- **`github.pr.edit`** changes only a PR the Work opened.
  The marker in the PR's body isn't proof, because whoever opens a PR writes its body.
  In its issue's repository, an issue's Work also needs the PR to be from its own branch in the repository itself, which only someone who can push could make.
  Anywhere else, and for other Work, it must be a PR the Work was given when it opened it.
  Any other PR is refused `not_own_pull_request`.
  Whether the merge closes the issue changes only through `closes_issue`, whatever keyword a new body uses.
- **`github.pr.diff`** leaves nothing out silently.
  Results come in pages: `complete` is true only when no page is left and GitHub listed every file, and a file without a patch says why.
  A page asked for after the PR has changed is refused `diff_moved`.
  `since` shows what changed since a commit.
- **`github.pr.resolve`** may resolve any thread on a PR the Work can reach, if GitHub allows the connection to.
  `no_thread` means the comment isn't in a review thread.
  There is no unresolve: say so in a new comment.
- **`github.pr.search`** finds the repository's PRs whoever opened them.
  It reads at most a thousand, and `more` says when it may have missed some.

#### Whose review it is

GitHub records a review as the connection's writer: the bot App (`bot_app_id`) when there is one, otherwise the token's account.
It is never the person who asked for it.

- GitHub doesn't let the account that opened a PR approve it or request changes.
  An agent reviewing a PR opened by the same connection is refused `own_pull_request`, and can only comment.
- Whether an approval satisfies branch protection is GitHub's rule.
  An App can't be a code owner, so where code-owner review is required a person still has to approve.

**A reviewer's own writer.**
Give the reviewing binding another `github` connection, such as `"connection": "github-reviewer"`, typically a second App.
Its comments, replies, reviews, wait notes, thread resolutions, backlog releases and git pushes then go out as that connection, so it can approve PRs the builder's binding opened.
Reads, labels and opening issues and PRs stay with the entry's connection.

The connection must have the same `api_url` as the entry's.
If it doesn't, or the connection has gone, the call is refused `github_writer`.
A binding that names no `github` connection writes as the entry's.
`open-conduit doctor --check-secrets` signs in as each such connection and reports it under `github-auth`.

### Files and logs

- **Uploads** go to an `open-conduit-attachments` branch in the repository, up to 100 MiB each.
- **`github.attachment.get` fetches only what the Work may read.**
  That is a link under its own repositories, another its scope registers, or one registered by a scope in its `read_scopes` or `file_scopes`.
  Otherwise a link could reach any repository the connection's token happens to see.
  Any other link on GitHub is refused `not_allowed`, one on another host `foreign_link`, and an `http` one `not_https` unless the connection's own `api_url` is `http`.
  A comment attachment's link doesn't name its repository, so name the `project` when it isn't the Work's own.
- **`github.checks.log` reads only GitHub Actions logs**, on a PR's head or in a workflow run named by ID or link, in a repository the Work may use.
  It returns the failed step's part, at most 64 KiB, and `save_to` saves up to the last 10 MiB.
- **No token reaches the run.**
  With a GitHub App, each fetch signs in with a read-only token for just those repositories, revoked afterwards.
  A redirect away from GitHub is followed without it.

### Git sign-in

The host signs git in through the toolbelt's [git transport](../toolbelt-management/#git-transport), using `github.git.credential`.
Grant that operation (or `@github.workspace`) to a binding that pushes, with `git` set to `bot` on its connection ([git as the bot](../github-extension/#git-as-the-bot)).
Grant `github.git.read` instead to one that only reads: its token has Contents read alone.

- **The agent never holds the token.**
  Only the host can ask for it; an agent's own call is refused `capability_only`.
- **The token carries no more than the grants.**
  It covers one repository, with Contents write, the issue or PR write that the execution's granted operations already allow, and any `git_permissions` the connection adds.
  What the App's installation doesn't hold is left out, and doctor warns `git_permission_missing`.
  A repository that `read_repos` lists on the code repository's entry gets a token of its own, with Contents read alone.
  For a binding with `access.github`, each repository's token goes by the operations listed for that repository.
- **It is revoked** when the execution's segment ends.
- **It needs a GitHub App.**
  A token connection is refused `github_static_token`.
  `git_token_unaccepted` means GitHub's git service still refused a newly made token, and the next request tries again.

With Issues write, a pushed commit's closing keyword (`Closes #12`) closes the issue as the bot.

### Running failed checks again

`github.checks.rerun` runs the failed GitHub Actions jobs on a PR's head again, or only the one `check` names, at the same commit.
An approval of that head stands, which a push to restart the checks could dismiss.

- **Only the Work's own open PR.**
  That is one from its issue's branch, or [another it opened](#pull-requests-from-another-branch); any other is refused `not_own_pull_request`.
- **Open Conduit sets no limit on reruns.**
  GitHub has its own, and its refusal is passed on as `rerun_refused`.
  The answer gives each run's `attempt`, and GitHub keeps every attempt's result.
- **It needs Actions write.**
  Without it the call is refused `github_forbidden`, and doctor warns `permission_missing`.

### Starting a workflow

`github.workflow.run` starts only a workflow file listed in `workflows`, in the repository's entry or, in its place, for the repository in the binding's `access.github`; any other is refused `workflow_not_allowed`.
A retried call doesn't start a second run: it looks first for the run an earlier attempt may have started.
It needs Actions write.

### Code work without an issue

Work that owns no GitHub issue (a Slack thread, a job, a webhook delivery, child Work) can open and keep PRs of its own.
This suits teams that track work elsewhere and keep only code on GitHub.
There is no issue to label, so the PR and run history are the trace.

[Approval gates](../toolbelt-management/#gates) apply as they do for an issue's Work.
A held sign-in fails git with `os: no git sign-in yet:`, and the agent runs the same git command again once it is approved.

### Pull requests from another branch

These rules cover every PR that isn't from the branch of the Work's issue: all those of Work without an issue, and with `access.github`, those an issue's Work opens in a second repository and those a PR's own Work opens anywhere.

- **It names its branch.**
  `head` is a branch the agent pushed (`head_required`).
  It must be in the repository itself (`invalid_head`) and not an issue's branch (`issue_branch`).
- **It links an issue only once the PR is open.**
  `github.pr.create` refuses a closing or reference keyword in the body (`issue_link`), because the PR's first news would go to that issue's Work.
  Afterwards the agent, with `github.pr.edit`, or a person can add one, and the PR stays the Work's own.
- **It never closes the issue the Work is on.**
  `closes_issue` is refused `no_issue`, though an issue's Work may pass `false`.
  A keyword that would close that issue from another repository (`Closes owner/name#12`) is changed to `Refs`.
- **The PR becomes the Work's own.**
  Its merge, close, conflicts, leaving a merge queue, finished checks, human comments and other agents' comments reach the Work as input.
  Only the operation that opened the PR can give it to the Work, so no executor can claim one.
  An open PR on that branch that isn't the Work's is refused `head_taken`.
  Work that succeeds finished Work, such as an issue claimed again, has the PRs that Work opened.
  Once the Work has finished, as an issue's does when its own PR closes it, nobody hears the news of one still open.
- **When no news can come, the call says so.**
  A PR in a repository that no entry in the scope registers is opened, but its `note` says its news won't arrive, and the Work can't edit it afterwards.

## Landing work

`github.pr.merge` merges a PR at the head the caller read.
Whether a PR may merge is the repository's policy, which GitHub enforces through branch protection and rulesets.
Open Conduit keeps no copy of those rules.
It adds only what GitHub can't know, and checks in this order:

1. **The PR is as the caller read it.**
   It is open (`pull_request_closed`) and at the same head (`head_moved`), so a push during the caller's check can't slip in.
2. **Nobody is still working on it** (`work_active`).
   Every other live Work on the PR, in any scope, must have handed back: the issue's agent, the PR's own Work and Work that opened it.
   Handed back means no turn is running, its newest attempt ended in a turn declared `review` or `done`, and it has no unread input it may act on.
   Passing checks don't count as such input.
   Nor do other check results or conflicts while the agent waits with an `ignore` that leaves them out: GitHub's rules still hold the PR for those.
   A cancelled or failed attempt hasn't handed back, because what it read is unanswered.
   If such Work is in a scope the caller may not read, the merge is refused `not_allowed` and names the scope to add to `read_scopes`.
3. **GitHub reports it mergeable** under the repository's rules.
   The merge call alone isn't enough, because GitHub lets an identity that may bypass the rules merge straight through.
   What lands mustn't depend on how far the connection reaches.

The `work_active` refusal names the conditions to wait on, such as `issue:eng/12:review`.
A hand-back that lands between the refusal and the wait still wakes the waiter.
So does an agent that turns out to have handed back already, with no further turn from it.

GitHub's own refusals are passed on with its reason:

| Code | What to do |
| --- | --- |
| `mergeability_unknown` | GitHub is still working it out. Wait a minute and try again. |
| `out_of_date` | The repository requires branches to be up to date. Call `github.pr.update-branch`, then wait for the new head's checks. |
| `conflicts`, `draft` | The PR's author resolves these. Wait for the PR to change. |
| `blocked` | A required review or check is missing, or a change request stands. `github.pr.view` and `github.checks` show which. |
| `method_not_allowed` | The repository doesn't allow that merge method. The default is `squash`. |
| `not_mergeable` | Any other refusal, with GitHub's reason. |

**Where the base branch has a merge queue**, `github.pr.merge` makes the same checks, then adds the PR to the queue and answers `queued`; GitHub merges it later, by the queue's own method.
The PR's agents, and a `pr:N:merged` wait by the Work that queued it, wake when it merges or leaves the queue without merging, and `github.pr.view` then gives GitHub's reason.
Until it merges, `github.pr.dequeue` takes it out again.

**A repository with no rules merges anything nobody is working on**, reviewed and green or not.
If a project wants approval or checks first, require them on GitHub.

`github.pr.update-branch` makes the same checks for the head, drafts, conflicts and other agents, because it pushes to a branch an agent may be using.
It answers `up_to_date` when there is nothing to bring in, and `update_refused` when GitHub won't do it.
All three need Pull requests and Contents write.

## Waits

`github.wait {conditions, until, reason}` parks the Work until any one condition is met or the time comes.
It is the last call of a turn.
Waiting then uses no process ([waits](../timers-waits/#waits)).

| Condition | Met by |
| --- | --- |
| `pr:N`, `pr:N:merged`, `pr:N:closed` | the PR merging or closing, whichever comes first; for the Work that put it in a [merge queue](#landing-work), its leaving the queue too |
| `pr:N:commented` | the next new comment or review by someone the waiting Work [hears](../github-extension/#who-is-heard), other than itself |
| `pr:N:pushed` | the next new head, or a merge or close |
| `pr:N:checks` | the current head's checks finishing, or a push, merge or close |
| `issue:N`, `issue:N:closed` | the issue closing |
| `issue:N:<status>`, `pr:N:<status>` | the next turn of the issue's agent, or the PR's own, that ends in that status, such as `review`; the waiting Work's own turns don't count |
| `job:<name>` | the [job's next run](../schedule-extension/#job-waits) ending, in any way |

A `<project>/` prefix, as in `issue:web/12:closed`, names another scope, which the waiting scope must list in `authorization.read_scopes`.

- **What has already happened is refused** as `already_met`, so the agent carries on.
  Something that happens while the wait is being registered isn't missed.
- **A wait that can't be met is refused** before anything is posted: a project the scope may not read (`not_allowed`), an unknown job (`no_job`), a past time (`time_past`) or nothing to wait for (`nothing_to_wait_for`).
- **A misspelt status waits for ever.**
  `pr:9:merge` waits for a turn status nobody declares.
  Give such a wait an `until`.
- **News wakes it too.**
  An issue's agent is also woken by comments, check results, merges and closes on its issue and PRs.
  A PR's own Work can wait with no condition and is woken by any news of its PR, a push included.
  Work without an issue is woken by the news of PRs it opened.
- **`ignore` leaves out `conflicts` or `checks`**, so a role is woken only by what it acts on.
  A reviewer ignores conflicts, which are the author's to resolve.
  The ignored news still arrives with whatever wakes the Work.
  Anything else is refused `invalid_ignore`.
- **One wake ends the wait.**
  If the condition is still pending, the agent waits again.
  An issue that was held keeps its earlier conditions when its agent waits, so waiting never drops what it was held for.
- **The reason is posted on the issue**, so people see what is awaited.
  Work without an issue has nowhere on GitHub to put it, so the agent tells its own conversation.

The text an agent wakes to says what happened, never what to do about it, because the same text reaches every Work on the item.
What to do is in each role's playbook.

## Scheduled holds

A held issue isn't started until a condition is met or a time comes.
It carries the `scheduled` label and a hidden marker saying what it waits for, which `github.issue.create` writes.

To enable holds, add a `github-hold` route ahead of the scope's `github` route, on a binding with the `github-hold` executor, the `sdk` toolbelt and the `@github.holds` operations.
Without one, `github.issue.create` refuses `wait` and `until` (`hold_unsupported`), because nothing would ever start the issue.

Where the entry sets `labels.require`, a held issue needs one of those labels as well as `scheduled`.
`github.issue.create` adds it; on an issue you hold by hand, add both.

- **No process waits.**
  The hold is a core wait, so it survives restarts.
- **The first turn is told why it started**, for example that PR #61 merged.
- **Taking the `scheduled` label off starts the issue at once**, whatever the marker says.
  Open Conduit never puts the label back on held Work.
- **The time can be moved** by editing the marker in the issue's body or posting a new one in a comment.
  It is read when the old time comes.
  Editing the conditions doesn't change what the issue is waiting for: it still starts when an original condition is met.
  New conditions count only once the old time comes, and only if the edit moves or removes that time as well.
- **Only trusted markers count**: the issue's body, and comments by people `admit.authors` admits or by Open Conduit's own connection.
  Otherwise any commenter could release or move a hold.
- **A hold nobody can meet doesn't hold for ever.**
  A condition that names an unknown job or an unreadable project is left out, and the rest still count.
  With no other condition and no time, the issue starts at once and its first turn says why.

## Checks timing

- **Checks without the Checks permission.**
  A fine-grained personal access token can't be granted Checks.
  Open Conduit then reads the head's Actions workflow runs, and if those are refused too, only commit statuses.
  A head it can't read is reported as `unknown`, never as having no checks.
  Doctor's `github-auth` warns `checks_unreadable`.
  A GitHub App reads everything.
- **A check that ran more than once.**
  Only its newest run counts, and while a newer run of its workflow is going the check is pending.
  Runs are of the same check when their name, workflow and triggering event match.
  This needs Actions read: without it, every run of a GitHub Actions check counts, so an older failure stands.
- **No checks.**
  A head with no runs or statuses is reported as such only once its commit is older than `no_checks_minutes` (default 10; `-1` turns this off).
- **Required checks.**
  The names come from the base branch's protection and rulesets, so there is nothing to configure.
  A head that is otherwise green but lacks one is held back rather than reported as passed.
  After `no_checks_minutes` the agent hears which required checks never reported.
- **When required checks can't be read**, reconciling carries on and says so.
  A refused source (403 or 404) is skipped and noted, and doctor warns `required_checks_unreadable` when branch protection is refused.
  If check runs themselves are refused, required checks aren't verified, because workflow runs carry different names.
  A rate limit or failed read is an error, so a missing requirement is never inferred from one.
- **An early pass is possible.**
  Results aren't delayed to see whether more follow.
  A check suite that starts after the others have finished can arrive after a `passed`, unless the branch requires it.

## Playbooks and setup

- **The `work-issue` playbook** covers only what the GitHub extension owns: its operations, events, waits and end states.
  `@github.author` grants every operation it names but `github.issue.close`, which it uses only where you grant it, and doctor's `grants` check reports a binding that lacks one of the rest.
  Operations from other extensions bring their own guidance.
- **House workflow is the project's.**
  Put it in `.open-conduit/playbooks/<playbook>.md` in the repository, and it is added to the playbook at each turn.
  It must be a regular file inside the workspace of at most 128 KiB.
  A larger one isn't loaded, and the turn says so.
- **The plugin** holding the playbooks is written to `<state>/playbooks/plugin` at every start.
  A `claude-code` binding without `plugin_dir` uses it.
- **The setup guide** comes with the [setup package](https://github.com/open-conduit/extension-setup).
  `open-conduit init --with claude` starts Claude Code with it ([operator setup](../operator-setup/#setup-from-nothing)), and [Point your agent here](/open-conduit/start/agents/) gives it to any other coding agent.
