---
title: Toolbelt operations
description: "Every operation an execution can call through the toolbelt, the extension that serves it, its input and the authority it needs."
---

This page is generated from the operation registry (the core's builtin operations, the bundled extensions' registrations and the installable packages' manifests) by `make docs-gen`; `make docs-check` fails when it falls behind. Edit the source, not this page.

An execution reaches Open Conduit through its toolbelt: the `os` CLI, or the MCP server it serves a coding agent (`os mcp`). The builtin operations are tools of their own; every other operation is called through `call` with its `operation` name and `input` object, and `guide` tells the agent which of them it is granted and how to use them.

## Authority

The host checks every call where it serves it, from the execution's token, and refuses what the token does not grant:

- The scope's `authorization.operations` lists the operations its executions may call. A child scope's list can only narrow its parent's.
- A binding's `operations` is the exact list its executions get, within the scope's. A Work whose route opts into one of the binding's `grants` also gets that grant's operations, still within the scope's.
- Either list can name a [toolset](#toolsets) as `@<name>`: every operation the toolset has in the running release, so an install granting it gets what a later release adds to the role. `!<operation>` (or `!@<toolset>`) takes one back out. A toolset a binding names is narrowed to what the scope grants, and a name that isn't registered fails the config.
- An operation a `human` extension entry lists in `gates` waits at the host for a person's approval before it runs, whoever calls it (see [configuration](../config/#human-decisions-human)).
- A call acts on the execution's own Work, and only while its lease is current. Waiting on another scope's Events needs that scope in `read_scopes`; filing an issue in, or commenting on, another scope's tracker needs it in `file_scopes`, unless the call names the repository with `repo` and the binding's `access.github` lists the operation there.

See [configuration](../config/#authorization) for the fields and [toolbelt authority](../../architecture/toolbelt-management/) for the design.

## Builtin operations

Served by the core for every execution whose grant lists them.

### `read_context`

Read this Work's accumulated context.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `request_id` | string |  | Optional idempotency key: retrying with the same ID never repeats the effect. |

### `emit`

Emit a declared event for this Work.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `correlation_key` | object |  |  |
| `data` | object |  | A payload: {schema, data}. |
| `delivery_id` | string | yes | Your stable identity for this event; emitting it again is deduplicated. |
| `occurred_at` | string |  | RFC 3339. |
| `request_id` | string |  | Optional idempotency key: retrying with the same ID never repeats the effect. |
| `type` | string | yes |  |

### `create_work`

Hand a task to another agent as child Work in this scope, of a kind your grant lists. When it ends you receive a core.work.child.ended event with its result, and when it answers but keeps working, a core.work.child.reported event with its result; if it fails and won't be tried again by itself, a wait for either ends with a core.work.child.failed event. Wait for them after this call, never before.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `context` | object |  | The task, as a payload: {schema, data}, for example {"schema": "<kind>.v1", "data": {"task": "…"}}. |
| `correlation_keys` | array of object |  | Keys of your own for the child, each held by one Work. A key whose source belongs to an extension, such as an issue's or a PR's, is refused. Usually left out. |
| `id` | string |  |  |
| `kind` | string | yes | A kind of child Work your toolbelt guidance lists; the host refuses any other. |
| `request_id` | string |  | Optional idempotency key: retrying with the same ID never repeats the effect. |

### `cancel_work`

Cancel child Work you asked for with create_work that hasn't ended yet, when you no longer need its answer. You still receive its core.work.child.ended event, in state cancelled.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `reason` | string |  | Why you no longer need it, in a few words; recorded on the child's history. |
| `request_id` | string |  | Optional idempotency key: retrying with the same ID never repeats the effect. |
| `work_id` | string | yes | The child Work's ID, as create_work returned it. |

### `wait`

Suspend this Work until an event matching the types and/or correlation keys arrives, or the timeout passes, whichever comes first. To wait for a time alone, give timeout_seconds and leave match out; with neither, the call is refused. wait is the last call of a turn: after it, every other call is refused, so finish your turn. To hand a task over, call create_work first, then wait; a wait only for core.work.child.ended or core.work.child.reported with no child in progress is refused.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `after_sequence` | string |  |  |
| `description` | string |  | What you are waiting for, in a few words ("a reply in the thread"). Shown to operators; its first line is kept, cut to 200 bytes. |
| `match` | object |  | The events that end the wait. Leave it out to wait for a time alone. |
| `request_id` | string |  | Optional idempotency key: retrying with the same ID never repeats the effect. |
| `timeout_seconds` | integer |  | End the wait after this many seconds if no event has ended it. Enough by itself, without match. |

### `declare_outcome`

Declare how this attempt ends (completed, failed or handoff); it applies when your turn finishes.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `data` | object |  | What you hand back, as a payload: {schema, data}. Give an answer to whoever asked for this Work as {"schema": "core.turn.v1", "data": {"result": "…"}}. Any other schema must be a name like that one, with a namespace before a dot and no spaces: text/plain is refused. Leave data out to keep what your turn reports by itself. |
| `kind` | one of `completed`, `failed`, `handoff` | yes |  |
| `request_id` | string |  | Optional idempotency key: retrying with the same ID never repeats the effect. |
| `summary` | string |  |  |

## Resource operations

Served by the host itself, for a binding with a `resource`. A list grants them by name, and they are called through `call`.

### `resource.refresh`

Find the latest version of this Work's resource, such as its repository, and move to it once its files hold it.

Takes no input.

### `resource.acquire`

Have a resource you are granted made, and be told how to reach it. With no input, have this Work's workspace made: the turn ends, and the run starts again in it.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `access` | string |  | how you want to reach it, one of the ways you are granted; may be left out when there is only one |
| `name` | string |  | a name of your choice, for a second one where you may have several |
| `resource` | string |  | the resource you are granted, by its name; leave it out for your workspace |

## Plan operations

Served by the host itself, for an agent that decides what to start next. It sees the accounts of the bindings in its own scope and those in `read_scopes`. A list grants them by name, and they are called through `call`.

### `plan.usage`

See how much of each plan your project's agents run on is used, and when it resets.

Takes no input.

## Usage operations

Served by the host itself, for an agent that looks into what turns cost. They cover the agent's own scope and those in `read_scopes`, and give figures and IDs, never a transcript's text. A list grants them by name, and they are called through `call`.

### `usage.report`

See what your project's agents used over some days: tokens and cost by model and binding, and the Work and runs that cost the most.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `by_day` | boolean |  | also give each day's use, by scope, binding and model |
| `from` | string |  | the first day, YYYY-MM-DD in UTC; default 29 days before to |
| `scope` | string |  | only this scope, by its ID: your own or one you may read; default all of them |
| `to` | string |  | the last day, YYYY-MM-DD in UTC; default today |
| `top` | integer |  | how much of the dearest Work, and how many of the dearest runs, to list, 1 to 15; default 10 |

### `usage.work`

See what one piece of Work used, run by run and turn by turn: tokens, cost, model, what woke each turn and how each run ended.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `from` | string |  | the first day, YYYY-MM-DD in UTC; default 29 days before to |
| `run` | string |  | only this run of it, by its ID (run_id) |
| `to` | string |  | the last day, YYYY-MM-DD in UTC; default today |
| `work` | string | yes | the Work's ID, as usage.report gives it (work_id) |

## Toolsets

The operations an extension's agents need for a role, granted together as `@<name>`. Each operation joined its toolset in the version shown; a toolset only gains operations. `open-conduit doctor` reports a list that names an earlier version's operations one by one, with the `config set` that grants the toolset instead.

### `@claude-code.tasks`

Run commands that outlive the turn, and be woken when they end.

| Operation | Since version |
| --- | --- |
| `claude-code.task.start` | 1 |
| `claude-code.task.list` | 1 |
| `claude-code.task.stop` | 1 |
| `claude-code.task.wait` | 1 |

### `@github.author`

Work a GitHub issue: read it, comment, open and edit its PRs, answer their reviews and wait on them.

| Operation | Since version |
| --- | --- |
| `read_context` | 1 |
| `wait` | 1 |
| `declare_outcome` | 1 |
| `github.context` | 1 |
| `github.issue.view` | 1 |
| `github.issue.comment` | 1 |
| `github.issue.list` | 1 |
| `github.issue.create` | 1 |
| `github.pr.list` | 1 |
| `github.pr.view` | 1 |
| `github.pr.create` | 1 |
| `github.pr.comment` | 1 |
| `github.pr.reply` | 1 |
| `github.checks` | 1 |
| `github.attachment.upload` | 1 |
| `github.attachment.get` | 1 |
| `github.wait` | 1 |
| `github.pr.review` | 2 |
| `github.pr.resolve` | 3 |
| `github.pr.edit` | 4 |
| `github.checks.log` | 5 |
| `github.issue.release` | 6 |
| `github.pr.diff` | 7 |
| `github.file.view` | 7 |
| `github.file.list` | 8 |
| `github.file.search` | 8 |
| `github.commit.list` | 8 |
| `github.commit.view` | 8 |
| `github.commit.compare` | 8 |
| `github.branch.list` | 8 |
| `github.checks.rerun` | 9 |
| `github.comment.edit` | 10 |

### `@github.holds`

Run held issues: read and settle holds.

| Operation | Since version |
| --- | --- |
| `emit` | 1 |
| `github.hold.status` | 1 |
| `github.hold` | 1 |

### `@github.pulls`

Open PRs for Work tracked outside GitHub: open and edit them, answer their reviews, read their checks and run failed ones again.

| Operation | Since version |
| --- | --- |
| `read_context` | 1 |
| `wait` | 1 |
| `declare_outcome` | 1 |
| `github.context` | 1 |
| `github.pr.list` | 1 |
| `github.pr.view` | 1 |
| `github.pr.diff` | 1 |
| `github.pr.create` | 1 |
| `github.pr.edit` | 1 |
| `github.pr.comment` | 1 |
| `github.pr.reply` | 1 |
| `github.pr.resolve` | 1 |
| `github.checks` | 1 |
| `github.checks.log` | 1 |
| `github.checks.rerun` | 2 |
| `github.comment.edit` | 3 |

### `@github.reviewer`

Review GitHub PRs: read them, their changes and their checks, comment, reply in and resolve threads, and submit reviews.

| Operation | Since version |
| --- | --- |
| `read_context` | 1 |
| `wait` | 1 |
| `declare_outcome` | 1 |
| `github.context` | 1 |
| `github.issue.view` | 1 |
| `github.pr.list` | 1 |
| `github.pr.view` | 1 |
| `github.pr.comment` | 1 |
| `github.pr.reply` | 1 |
| `github.pr.resolve` | 1 |
| `github.pr.review` | 1 |
| `github.checks` | 1 |
| `github.attachment.upload` | 1 |
| `github.attachment.get` | 1 |
| `github.wait` | 1 |
| `github.checks.log` | 2 |
| `github.pr.diff` | 3 |
| `github.file.view` | 3 |
| `github.file.list` | 4 |
| `github.file.search` | 4 |
| `github.commit.list` | 4 |
| `github.commit.view` | 4 |
| `github.commit.compare` | 4 |
| `github.branch.list` | 4 |
| `github.comment.edit` | 5 |

### `@github.workspace`

Push from a git workspace: git signs in through Open Conduit with a short-lived token it never sees.

| Operation | Since version |
| --- | --- |
| `github.git.credential` | 1 |

## Bundled extensions

The extensions built into the daemon register these operations, each with the input it takes; `open-conduit adapters TYPE` lists them too.

### AWS (`aws`)

Short-lived AWS credentials for a named IAM role, issued by the host to a run when it asks, with the run named in CloudTrail, and secrets read from AWS Secrets Manager.

#### `aws.credentials`

Short-lived AWS credentials for one of the roles this run may use, in credential_process format.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `role` | string | yes | the AWS role to use: a profile name from aws configure list-profiles, such as read |

### Bitbucket Cloud (`bitbucket`)

Works Bitbucket Cloud pull requests: ingests pull requests, comments and build statuses, and correlates each with its tracker issue's Work. `open-conduit init linear` or `init jira` adds it with --bitbucket.

#### `bitbucket.checks`

Show every check on a pull request's head commit, with its state and link.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `number` | integer |  | the number of one of this Work's pull requests; defaults to its open pull request |

#### `bitbucket.context`

Show the Bitbucket repository, this Work's issue and branch, how a PR refers to the issue and the base branch.

Takes no input.

#### `bitbucket.pr.comment`

Comment on one of this Work's pull requests; a retried call never posts twice.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes | the comment, in Markdown; must not be empty |
| `number` | integer | yes | the number of one of this Work's pull requests |

#### `bitbucket.pr.create`

Open a pull request from this Work's branch that refers to its issue, or return the one already open.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `base` | string |  | the branch to merge into; defaults to the configured base branch, else the repository's default branch |
| `body` | string |  | the pull request's description, in Markdown; a line referring to the issue is added when it does not name the issue |
| `draft` | boolean |  | open the pull request as a draft; defaults to false |
| `title` | string | yes | the pull request's title; must not be empty |

#### `bitbucket.pr.list`

List this Work's pull requests in any state: those from its branch or whose description names its issue.

Takes no input.

#### `bitbucket.pr.reply`

Reply to a comment on one of this Work's pull requests; a retried call never posts twice.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes | the reply, in Markdown; must not be empty |
| `comment_id` | integer | yes | the id of the comment to reply to, as pr.view shows it |
| `number` | integer | yes | the number of one of this Work's pull requests |

#### `bitbucket.pr.view`

Read a pull request with its description and every comment, inline comments included.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `number` | integer | yes | the pull request's number |

### Claude Code (`claude-code`)

Runs Claude Code turns with sessions, handoff, attach and the MCP toolbelt.

#### `claude-code.task.list`

List this Work's tasks: each one's state, exit code, last line of output and log.

Takes no input.

#### `claude-code.task.start`

Start a command that keeps running after your turn ends, with its output in a log; claude-code.task.wait wakes you when it ends.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `command` | string | yes | the shell command, run with /bin/sh -c in your working directory, at most 8 KiB |
| `name` | string |  | a short name to refer to it by: lower case letters, digits, '.', '_' and '-', at most 40 |
| `timeout_minutes` | integer |  | stop it as timed_out after this many minutes (default 240, at most 1440) |

#### `claude-code.task.stop`

Stop one of this Work's running tasks.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `task` | string | yes | the task's id or name |

#### `claude-code.task.wait`

End your turn until one of the tasks ends (or until a time), then be resumed with how it ended.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `tasks` | array of string |  | the tasks' ids or names; omit for every task still running |
| `until` | string |  | a future ISO time with Z or an offset: you are resumed then if no task has ended |

### Email (`email`)

Works the mail sent to an address, each thread its own Work, answered in the thread, over IMAP and SMTP or a hosted platform's mail service.

#### `email.context`

Show the email thread this Work serves and how to read it, reply in it and wait for the next message.

Takes no input.

#### `email.file`

Save a file attached to an email (a PDF, a screenshot) to a path you choose, to open it.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `file_id` | string | yes | the file's ID, as the message gives it; "text" is the whole text of a message too long to show |
| `message` | string | yes | the message the file is attached to (m-…) |
| `save_to` | string |  | the path the os client saves the file to; without it the file isn't saved |

#### `email.list`

List the mail that arrived for this scope's email addresses since a time, whoever sent it and whichever thread it is in.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `address` | string |  | list only mail to this one of the scope's addresses |
| `limit` | integer |  | how many messages to return, 1 to 200; default (and any value outside that range) 50 |
| `next` | string |  | the next an earlier list gave, to go on from where it ended |
| `since` | string |  | list what arrived from this time on, RFC 3339 with an offset or Z; default a day ago |

#### `email.read`

Read one message that email.list gave, with how to save the files attached to it.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `message` | string | yes | the message (m-…), as email.list gives it |

#### `email.reply`

Answer a message in this Work's email thread, to its sender and everyone else on it; a retried call sends it once.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `message` | string |  | the message to answer (m-…), one of this thread's that was heard and that a person wrote; default the one that led to this turn, or the latest |
| `text` | string | yes | the answer, not blank and at most 40000 bytes, in Markdown; the message it answers is quoted below it for you |

#### `email.send`

Write a new email to somebody your binding may write to; a retried call sends it once.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `subject` | string | yes | the subject, one line of at most 200 characters |
| `text` | string | yes | what it says, not blank and at most 40000 bytes, in Markdown |
| `to` | array of string | yes | who it goes to: plain email addresses, each one your binding may write to |

#### `email.thread`

Read the messages of this Work's email thread, oldest first, saying which weren't heard and how to read the files attached.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `limit` | integer |  | how many of the latest messages to return, 1 to 200; default (and any value outside that range) 50 |

### GitHub (`github`)

Issues, pull requests, comments, reviews and checks of a repository; the engineering tools.

#### `github.attachment.get`

Download a file of up to 100 MiB a comment or link points to on GitHub, signed in, to a path you choose.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `project` | string |  | the project (its ID or name) whose issue or PR the attachment was posted on, when it isn't this Work's |
| `save_to` | string |  | the path the os client saves the file to; without it the file isn't saved |
| `url` | string | yes | the link to download: a comment attachment, or a file in a repository this project may read |

#### `github.attachment.upload`

Upload a file of up to 100 MiB to this Work's issue tracker and get a link to put in a comment.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `content_base64` | string |  | the file's content, base64, up to 10 MiB, instead of file |
| `file` | object |  | the file, up to 100 MiB, as the host holds it; pass file_path instead and the os client sends the file and fills this in |
| `name` | string |  | the file's name, shown in the link; file_path's base name when the os client sends it |

#### `github.branch.list`

List the branches of the repository, or of another in read_repos, each with the commit it is at now.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `match` | string |  | only branches whose name contains this |
| `next` | string |  | the next value of the page before, with the same match, to read on |
| `repo` | string |  | the repository (owner/name), which may be another that read_repos lists; defaults to this Work's own, else this project's only one |

#### `github.checks`

Show the state of every check on a PR's head commit, with links to failing ones.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `number` | integer |  | the PR whose checks to read; defaults to the open PR of this Work's issue, and is required for any other |
| `repo` | string |  | the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one |

#### `github.checks.log`

Read the failing part of a GitHub Actions job's log, on a PR's head or in a workflow run you name, or save the whole log to a file.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `check` | string |  | the failed check's name as github.checks shows it (the job's name, with run); may be left out when exactly one GitHub Actions job failed |
| `number` | integer |  | the PR whose check to read; defaults to the open PR of this Work's issue, and is required for any other unless run is given |
| `repo` | string |  | the repository (owner/name) the PR or run is in; defaults to the one a run's link names, else this Work's own, else this project's only one |
| `run` | string |  | a GitHub Actions workflow run to read instead of a PR's checks, such as a deploy or scheduled run on the default branch: its ID, or its link or a link to one of its jobs; an ID alone means the run's latest attempt, and a link to a job or an attempt (ending /attempts/<n>) reads that one, even while the run is being run again |
| `save_to` | string |  | a path the os client saves the whole log to (its last 10 MiB), instead of returning the failing part |

#### `github.checks.rerun`

Run the failed GitHub Actions jobs on the head of this Work's own PR again, all or one, at the same commit, when the failure isn't the change's.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `check` | string |  | the one failed check to run again, by its name as github.checks shows it; left out, every GitHub Actions job that failed on the PR's head runs again |
| `number` | integer |  | the PR whose failed checks to run again, one of this Work's own; defaults to the open PR of this Work's issue, and is required without one |
| `repo` | string |  | the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one |

#### `github.comment.edit`

Replace the text of a comment this Work posted on its own issue or PR, such as a report it keeps up to date.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes | the whole new text, in Markdown, which replaces the old; must not be empty |
| `comment_id` | any | yes | the ID (a number, or a string of digits) of a comment or inline reply this Work posted, as the call that posted it answered or github.issue.view and github.pr.view show it |
| `repo` | string |  | the repository (owner/name) the comment is in; defaults to this Work's own |

#### `github.commit.compare`

Read what changed between two branches or commits of the repository, or of another in read_repos, with or without a PR: each file's patch, a page at a time.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `base` | string |  | the branch, or commit's SHA, they are changes from; the base branch if omitted |
| `head` | string | yes | the branch, or commit's SHA, whose changes to read |
| `next` | string |  | the next value of the page before, with the same other inputs, to read on |
| `paths` | array of string |  | only these files, or the files under these directories; every changed file if omitted |
| `repo` | string |  | the repository (owner/name) both are in, which may be another that read_repos lists; defaults to this Work's own, else this project's only one |

#### `github.commit.list`

List a branch's latest commits, newest first, or those that changed a path, in the repository or another in read_repos.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `branch` | string |  | the branch whose commits to list; the base branch if omitted |
| `commit` | string |  | list back from this commit's SHA instead of a branch's head |
| `limit` | integer |  | the most commits to return, 1 to 100 (default 30) |
| `next` | string |  | the next value of the page before, with the same other inputs, to read on |
| `path` | string |  | only commits that changed this file, or a file under this directory |
| `repo` | string |  | the repository (owner/name), which may be another that read_repos lists; defaults to this Work's own, else this project's only one |

#### `github.commit.view`

Read a commit's message and what it changed, in the repository or another in read_repos: each file's patch, a page at a time.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `commit` | string | yes | the commit's SHA, as github.commit.list gives it |
| `next` | string |  | the next value of the page before, with the same other inputs, to read on |
| `paths` | array of string |  | only these files, or the files under these directories; every changed file if omitted |
| `repo` | string |  | the repository (owner/name) the commit is in, which may be another that read_repos lists; defaults to this Work's own, else this project's only one |

#### `github.context`

Show this Work's repository, issue or PR, branch, base branch and where the project's rules are.

Takes no input.

#### `github.file.list`

List what a directory of the repository, or of another in read_repos, holds, or every file beneath it, at this Work's version or a commit you name.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `commit` | string |  | the SHA of the commit to list it at; if omitted, this Work's version of the repository, or when it has none the head of the PR it is for, else of the base branch |
| `next` | string |  | the next value of the page before, with the same other inputs, to read on |
| `path` | string |  | the directory to list, from the repository's root; the root if omitted |
| `recursive` | boolean |  | list every file beneath the directory, not only what is directly in it |
| `repo` | string |  | the repository (owner/name), which may be another that read_repos lists; defaults to this Work's own, else this project's only one |

#### `github.file.search`

Find text or a regular expression in the files of the repository, or of another in read_repos, at this Work's version or a commit you name: each matching line with its file and number.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `commit` | string |  | the SHA of the commit to search; if omitted, this Work's version of the repository, or when it has none the head of the PR it is for, else of the base branch |
| `ignore_case` | boolean |  | match upper and lower case alike |
| `next` | string |  | the next value of the page before, with the same other inputs, to read on |
| `paths` | array of string |  | only these files, or the files under these directories; every file if omitted |
| `regexp` | boolean |  | take text as a regular expression (RE2 syntax), such as \bparse\w*\( |
| `repo` | string |  | the repository (owner/name), which may be another that read_repos lists; defaults to this Work's own, else this project's only one |
| `text` | string | yes | what to find, within a line: exact text, or with regexp a regular expression |

#### `github.file.view`

Read a text file of the repository, or of another in read_repos, whole or by line range, at this Work's version or a commit you name, such as the code around a PR's change.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `commit` | string |  | the SHA of the commit to read it at, such as a PR's head for the new file or its merge_base for the old, as github.pr.diff gives them; if omitted, this Work's version of the repository, or when it has none the head of the PR it is for, else of the base branch |
| `end` | integer |  | the last line to read; as much as fits if omitted |
| `path` | string | yes | the file's path in the repository |
| `repo` | string |  | the repository (owner/name) the file is in, which may be another that read_repos lists; defaults to this Work's own, else this project's only one |
| `start` | integer |  | the first line to read; 1 if omitted |

#### `github.git.credential`

Answer git's credential request with a short-lived token for this Work's code repository.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `host` | string | yes | the host git asks for; only the code repository's GitHub host gets a credential |
| `path` | string |  | the repository path git asks for, when it sends one; only the code repository's and those read_repos lists get a credential |
| `protocol` | string | yes | the protocol git asks for: https, or ssh for a repository read_repos lists |

#### `github.git.read`

Answer git's credential request with a short-lived token that can read this Work's code repository and not push to it.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `host` | string | yes | the host git asks for; only the code repository's GitHub host gets a credential |
| `path` | string |  | the repository path git asks for, when it sends one; only the code repository's and those read_repos lists get a credential |
| `protocol` | string | yes | the protocol git asks for: https, or ssh for a repository read_repos lists |

#### `github.hold`

Keep this held issue waiting until what it was opened to wait for happens.

Takes no input.

#### `github.hold.status`

Report whether this held issue still has something to wait for before it is worked.

Takes no input.

#### `github.issue.close`

Close this Work's own issue, when someone whose comments you act on asks you to.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `reason` | string |  | completed (the default), or not_planned when the issue is closed without being done |

#### `github.issue.comment`

Comment on this Work's issue, or another issue by number, there or in another repository.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes | the comment, in Markdown; must not be empty |
| `number` | integer |  | the issue to comment on; defaults to this Work's issue, and is required with project |
| `project` | string |  | another project (its ID or name) whose issue to comment on; this project must be allowed to file there |
| `repo` | string |  | instead of project, the repository (owner/name) the issue is in, one github.context shows this run has access to; number is then required |

#### `github.issue.create`

Open a new issue, here or in another repository, optionally held until conditions are met or a time comes, or put on the backlog.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `backlog` | boolean |  | put the issue on the backlog, so it isn't worked until it is taken off (github.issue.release); not with wait or until |
| `body` | string | yes | the issue's description, in Markdown; must not be empty |
| `project` | string |  | another project (its ID or name) to open the issue in; this project must be allowed to file there, and the issue can't then be held |
| `repo` | string |  | instead of project, the repository (owner/name) to open the issue in, one github.context shows this run has access to; the issue can't then be held |
| `title` | string | yes | the issue's title; must not be empty |
| `until` | string |  | a future ISO time (e.g. 2026-10-25T09:00Z) to hold the issue until; with wait, whichever comes first |
| `wait` | array of string |  | conditions to hold the issue for before it is worked, any one of which starts it: pr:<n>[:merged\|closed\|commented\|pushed\|checks\|<state>], issue:<n>[:closed\|<state>] or job:<name>, with <project>/<n> or <project>/<name> for another project's |

#### `github.issue.list`

List the open issues of this project's repository, or of another project's or repository's.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `project` | string |  | another project (its ID or name) whose open issues to list; this Work's project if omitted |
| `repo` | string |  | instead of project, the repository (owner/name) whose open issues to list, one github.context shows this run has access to |

#### `github.issue.release`

Take an issue off the backlog, so it is worked unless something else still keeps it back.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `number` | integer | yes | the issue to take off the backlog |
| `project` | string |  | another project (its ID or name) whose issue to release; this project must be allowed to file there |
| `repo` | string |  | instead of project, the repository (owner/name) the issue is in, one github.context shows this run has access to |

#### `github.issue.view`

Read this Work's issue, or another by number, here or in another repository, with every comment and why its agent hasn't started; a long thread comes in parts, newest comments first.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `next` | string |  | the next value of the reply before, with the same number and project or repo, to read on in a thread too long for one reply |
| `number` | integer |  | the issue to read; defaults to this Work's issue, and is required with project |
| `project` | string |  | another project (its ID or name) whose issue to read; this Work's project if omitted |
| `repo` | string |  | instead of project, the repository (owner/name) the issue is in, one github.context shows this run has access to; number is then required |

#### `github.pr.comment`

Comment on a PR's conversation.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes | the comment, in Markdown; must not be empty |
| `number` | integer | yes | the PR to comment on |
| `repo` | string |  | the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one |

#### `github.pr.create`

Open a PR from this issue's branch, linked to the issue so its merge closes it unless told otherwise; without an issue, or in another repository, from the branch you name.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `base` | string |  | the branch to merge into; defaults to the repository's base branch |
| `body` | string | yes | what the PR changes, in Markdown; must not be empty, and a link to this Work's issue, wherever that is tracked, is added when the body has none, except in another repository than the issue's |
| `closes_issue` | boolean |  | whether merging the PR closes the issue (default true); false on every PR but the last of an issue that takes several; one in another repository never does |
| `draft` | boolean |  | open the PR as a draft |
| `head` | string |  | the branch to open the PR from; defaults to the issue's branch, and a PR from another branch isn't linked to the issue; required when this Work owns no GitHub issue, and in another repository |
| `repo` | string |  | the repository (owner/name) to open the PR in, which for an issue's or a PR's Work is its own or one github.context shows it has access to; defaults to this Work's own, else this project's only one |
| `title` | string | yes | the PR's title; must not be empty |

#### `github.pr.dequeue`

Take a PR out of its base branch's merge queue, so GitHub doesn't merge it; it stays open.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `number` | integer | yes | the PR to take out of the merge queue |
| `repo` | string |  | the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one |

#### `github.pr.diff`

Read what a PR changes, or what changed since a commit: each file's patch, its lines numbered as github.pr.review takes them, a page at a time.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `next` | string |  | the next value of the page before, with the same paths and since, to read on |
| `number` | integer | yes | the PR whose changes to read |
| `paths` | array of string |  | only these files, or the files under these directories; every changed file if omitted |
| `repo` | string |  | the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one |
| `since` | string |  | a commit's SHA, such as the head you last reviewed: only what changed from it to the PR's head |

#### `github.pr.edit`

Change the title, description or draft state of an open PR this Work opened, or whether its merge closes the issue; an edit keeps the closing line unless closes_issue is false.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string |  | the new description, in Markdown; not empty, and the link to this Work's issue, wherever that is tracked, is kept as the PR has it |
| `closes_issue` | boolean |  | whether merging the PR closes this Work's issue: false takes the closing line out and later edits keep it out, true puts it back; left out, the PR stays as it is |
| `draft` | boolean |  | true to mark the PR as a draft, false to mark it ready for review |
| `number` | integer | yes | the PR to edit: an open one this Work opened |
| `repo` | string |  | the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one |
| `title` | string |  | the new title; not empty |

#### `github.pr.list`

List the PRs of this Work's issue and any others this Work opened, open or not; with open, every open PR in the repository.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `open` | boolean |  | every open PR in the repository, whoever opened it, drafts included, instead of this Work's own |
| `repo` | string |  | only the PRs in this repository (owner/name); without open, defaults to every one this Work opened PRs in |

#### `github.pr.merge`

Merge a PR at the head you read, once nobody on it is still working and GitHub's own rules allow it, else refused with its reason; a base branch with a merge queue queues it (state queued).

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `head` | string | yes | the head commit you read the PR at (github.pr.view's head); it merges only at that commit |
| `method` | string |  | squash (the default), merge or rebase; no effect where the base branch has a merge queue, which merges by its own |
| `number` | integer | yes | the PR to merge |
| `repo` | string |  | the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one |

#### `github.pr.reply`

Reply in the inline review thread a PR comment is in.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes | the reply, in Markdown; must not be empty |
| `comment_id` | any | yes | the ID (a number, or a string of digits) of an inline review comment in the thread, as github.pr.view shows it |
| `number` | integer | yes | the PR the review thread is on |
| `repo` | string |  | the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one |

#### `github.pr.resolve`

Resolve the inline review thread a PR comment is in, once its point is addressed.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `comment_id` | any | yes | the ID (a number, or a string of digits) of an inline review comment in the thread to resolve, not a review's or a conversation comment's |
| `number` | integer | yes | the PR the review thread is on |
| `repo` | string |  | the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one |

#### `github.pr.review`

Submit one review of a PR: approve, request changes or comment, with optional inline comments.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string |  | the review's summary, in Markdown; required unless event is approve |
| `comments` | array of object |  | inline comments on lines of the PR's diff, submitted with the review |
| `event` | string | yes | the verdict: approve, request_changes or comment |
| `number` | integer | yes | the PR to review |
| `repo` | string |  | the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one |

#### `github.pr.search`

Search the repository's PRs, whoever opened them, by state, author, head and base branch, newest first, without their bodies; github.issue.list lists its open issues.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `author` | string |  | only PRs this GitHub login opened |
| `base` | string |  | only PRs into this branch |
| `head` | string |  | only PRs from this branch; owner:branch for a fork's |
| `limit` | integer |  | the most PRs to return, 1 to 100 (default 30); more is true when there are others |
| `repo` | string |  | the repository (owner/name); defaults to this Work's own, else this project's only one |
| `sort` | string |  | created (default) or updated; newest first |
| `state` | string |  | open (default), closed (without merging), merged, or all |

#### `github.pr.update-branch`

Bring a PR's branch up to date with its base, from the head you read, while no agent on it is working.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `head` | string | yes | the head commit you read the PR at (github.pr.view's head); it updates only from that commit |
| `number` | integer | yes | the PR whose branch to bring up to date with its base |
| `repo` | string |  | the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one |

#### `github.pr.view`

Read a PR with every comment, inline review comment and review on it, a long thread in parts with the newest first, and the names of the files it changes; github.pr.diff reads the changes.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `next` | string |  | the next value of the reply before, with the same number and repo, to read on in a thread too long for one reply |
| `number` | integer | yes | the PR to read |
| `repo` | string |  | the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one |

#### `github.wait`

Park this Work until a PR, issue or job condition is met or a time comes; end the turn after calling it.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `conditions` | array of string |  | what to wait for, any one of which wakes you: pr:<n>[:merged\|closed\|commented\|pushed\|checks\|<state>], issue:<n>[:closed\|<state>] or job:<name>, with <project>/<n> or <project>/<name> for another project's; give conditions, until or both (a PR's own Work may give neither) |
| `ignore` | array of string |  | news of this Work's own issue or PR that shouldn't wake you, for news your role doesn't act on: conflicts (the PR no longer merges with its base) or checks (check results); it is handed to you with whatever does wake you |
| `reason` | string | yes | what you're waiting for and why; posted on this Work's issue when it has one |
| `repo` | string |  | the repository (owner/name) conditions in this project refer to; defaults to this Work's own, else this project's only one |
| `until` | string |  | a future ISO time (e.g. 2026-10-25T09:00Z) to wake at if nothing else has |

#### `github.workflow.run`

Start a workflow the repository's entry allows on a branch, with inputs; a retried call starts no second run.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `inputs` | object |  | the workflow's workflow_dispatch inputs by name: strings, numbers or booleans |
| `ref` | string |  | the branch or tag to run it on; defaults to the repository's base branch |
| `repo` | string |  | the repository (owner/name) the workflow is in; defaults to this Work's own, else this project's only one |
| `workflow` | string | yes | the workflow file to start, such as release.yml; only the ones an operator listed in workflows, for the repository or for this run's binding |

### Human (`human`)

Lets an agent ask a person a question, or ask approval for a call or a start, parks its Work until they answer, and announces each request so the people who decide can be told.

#### `human.ask`

Ask the person the project has set up to answer for a decision, then end your turn until they answer.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `context` | string |  | what the person needs to know to answer, at most 4000 bytes |
| `deadline` | string |  | a future ISO time with Z or an offset, such as 2026-10-25T09:00Z; with no answer by then you are resumed without one |
| `options` | array of string |  | 2 to 20 distinct answers to choose from, each one line of at most 200 bytes; omit for a free answer |
| `question` | string | yes | the question, at most 2000 bytes |

### Introspection (`introspection`)

Lets agents report defects in Open Conduit and log corrections and problems, and runs the daily sweep, triage and fixes that act on them.

#### `introspection.correction`

Log the lesson of a correction you were given, so the daily sweep folds it into the project's rules.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `area` | string |  | what the correction is about: writing, design, data, code or workflow; default workflow |
| `body` | string | yes | the theme in one sentence, a blank line, then the rule a future agent should follow; at most 8192 bytes |

#### `introspection.evidence`

Gather the open reports and unhandled notes a sweep or triage run acts on, grouped, with its settings.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `for` | string | yes | the run the evidence is for: sweep (corrections) or triage (reports and problems) |

#### `introspection.fix`

Request Work that fixes the cause of the named reports and notes.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes | what to change and why, for the Work that makes the fix, at most 16384 bytes |
| `notes` | array of string |  | the ids of up to 100 notes the fix addresses; name at least one report or note |
| `reports` | array of string |  | the ids of up to 100 open reports the fix addresses; name at least one report or note |
| `title` | string | yes | the fix in one line of at most 200 bytes |

#### `introspection.notes.resolve`

Mark corrections or problem notes handled so later sweeps and triages leave them out.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `notes` | array of string | yes | the ids of 1 to 500 notes handled, as introspection.evidence gives them |
| `summary` | string | yes | how the notes were handled, at most 2000 bytes |

#### `introspection.problem`

Log a problem you worked around, so the daily triage fixes or files it.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes | what you tried in one line, then the exact error, your workaround and where the fix belongs; at most 8192 bytes |
| `kind` | string | yes | what went wrong: env (a missing variable, tool or credential), docs (a wrong or stale skill or rule), tooling (a toolbelt operation failed or is missing), service (the tracker, code host or deploy service misbehaving) or other |

#### `introspection.report-issue`

Report a defect in Open Conduit itself, such as a toolbelt operation or playbook that misbehaved.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes | what you tried, the exact error, your workaround and where the fix belongs, at most 8192 bytes |
| `kind` | string | yes | the kind of defect: env, docs, tooling, service, runtime or other |
| `title` | string | yes | the defect in one line of at most 200 bytes |

#### `introspection.report.resolve`

Mark one of this scope's defect reports resolved, saying how it was handled.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `id` | string | yes | the report's id, as introspection.reports or introspection.evidence gives it |
| `link` | string |  | a link to the fix, issue or write-up, at most 500 bytes |
| `summary` | string | yes | how the report was handled, at most 2000 bytes |

#### `introspection.reports`

List this scope's defect reports in a given state, oldest first.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `state` | string |  | which reports to list: open, fixing (a fix has been requested), resolved or all; default open |

### Jira (`jira`)

Works Jira issues: ingests issues and comments, gives each claimed issue Work, and projects its state back to Jira.

#### `jira.context`

Show the tracker and where the rules are and, when this Work is an issue's, the issue and its URL, the branch to push, how a PR refers to the issue and the status finishing moves the issue to.

Takes no input.

#### `jira.issue.comment`

Comment on this Work's issue, another of this project's or, with project, another project's; a retried call never posts twice.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes | the comment, in Markdown; must not be empty |
| `key` | string |  | the issue to comment on, such as ABC-123; defaults to this Work's own, when it has one |
| `project` | string |  | another Open Conduit project (its ID or name) whose tracker the issue is in; this project must be allowed to file there |

#### `jira.issue.create`

Open an issue in this project's tracker or, with project, another project's; a retried call never opens it twice.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string |  | the new issue's description, in Markdown |
| `labels` | array of string |  | label names to put on the new issue; Linear skips names it does not have and Jira refuses names with spaces |
| `project` | string |  | another Open Conduit project (its ID or name) to open the issue in; this project must be allowed to file there, and that project's own routes decide whether it is worked |
| `title` | string | yes | the new issue's title; must not be empty |

#### `jira.issue.list`

List the open issues of this project's tracker or, with project, another project's (up to 200), to check for one before opening another.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `project` | string |  | another Open Conduit project (its ID or name) whose open issues to list; this Work's project if omitted |

#### `jira.issue.view`

Read an issue with its status, labels and every comment, saying which are by people outside the organisation: this Work's, another of this project's or, with project, another project's.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `key` | string |  | the issue to read, such as ABC-123; defaults to this Work's own, when it has one |
| `project` | string |  | another Open Conduit project (its ID or name) whose tracker the issue is in; this project must be allowed to read there |

### Linear (`linear`)

Works Linear issues: ingests issues and comments, gives each claimed issue Work, and projects its state back to Linear.

#### `linear.context`

Show the tracker and where the rules are and, when this Work is an issue's, the issue and its URL, the branch to push, how a PR refers to the issue and the status finishing moves the issue to.

Takes no input.

#### `linear.issue.comment`

Comment on this Work's issue, another of this project's or, with project, another project's; a retried call never posts twice.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes | the comment, in Markdown; must not be empty |
| `key` | string |  | the issue to comment on, such as ABC-123; defaults to this Work's own, when it has one |
| `project` | string |  | another Open Conduit project (its ID or name) whose tracker the issue is in; this project must be allowed to file there |

#### `linear.issue.create`

Open an issue in this project's tracker or, with project, another project's; a retried call never opens it twice.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string |  | the new issue's description, in Markdown |
| `labels` | array of string |  | label names to put on the new issue; Linear skips names it does not have and Jira refuses names with spaces |
| `project` | string |  | another Open Conduit project (its ID or name) to open the issue in; this project must be allowed to file there, and that project's own routes decide whether it is worked |
| `title` | string | yes | the new issue's title; must not be empty |

#### `linear.issue.list`

List the open issues of this project's tracker or, with project, another project's (up to 200), to check for one before opening another.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `project` | string |  | another Open Conduit project (its ID or name) whose open issues to list; this Work's project if omitted |

#### `linear.issue.view`

Read an issue with its status, labels and every comment, saying which are by people outside the organisation: this Work's, another of this project's or, with project, another project's.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `key` | string |  | the issue to read, such as ABC-123; defaults to this Work's own, when it has one |
| `project` | string |  | another Open Conduit project (its ID or name) whose tracker the issue is in; this project must be allowed to read there |

### Observe (`observe`)

Lets an agent watching an outside source record each item it sees, so a thread becomes Work and its later items join it.

#### `observe.record`

Record an item you saw in an outside source so it becomes Work or joins its thread's Work.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `item` | string | yes | the source's own stable ID for the item, such as a message timestamp or row ID; at most 256 bytes |
| `revision` | string |  | only for an edited item, the source's own mark of the edit, such as an edit timestamp; at most 128 bytes |
| `source` | string |  | the outside source the item is from; needed only when you report for more than one |
| `text` | string |  | the item's content as you saw it, at most 16384 bytes |
| `thread` | string | yes | the ID of the thread the item belongs to, its own ID if it starts one; at most 256 bytes |

### setup (`setup`)

The web setup assistant: a Claude Code session that looks at this machine and proposes config for the operator to approve and apply.

#### `setup.ask`

Ask the operator a question on the Setup page, then end your turn: their answer resumes you.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `choices` | array of string |  | Between 2 and 20 likely answers, each one line; the operator may still answer in their own words. Leave out for a free answer. |
| `context` | string |  | Why you ask, or what the answer changes, shown with the question. |
| `question` | string | yes | The question to ask the operator. Required. |

#### `setup.ask_secret`

Ask the operator to store a named secret in the page, then end your turn; you get back only that it is stored.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `name` | string | yes | The secret's name: lower-case letters, digits, - and _, starting with a letter (github-token). Propose stored:NAME once it is stored. |
| `why` | string | yes | What the secret is for and where to find it, shown to the operator with the field that takes it. |

#### `setup.await_apply`

Wait for the operator to approve and apply your changes, then end your turn: their apply, a rejection, a validation or a message resumes you; an approval alone doesn't. Takes no arguments.

Takes no input.

#### `setup.probe`

Run a read-only probe on the operator's machine. args is an object of strings; setup.read lists every probe and the args it takes.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `args` | object |  | The probe's arguments by name, as an object whose values are all strings, never a list: {"type": "github", "flags": "--repo OWNER/NAME --scope ID"}. Leave out for a probe that takes none. |
| `probe` | string | yes | The probe's full name, such as setup.tools or open-conduit.init. setup.read lists every probe under probes, with its arguments. |
| `why` | string | yes | Why you run it, in one line the operator reads. |

#### `setup.propose`

Propose one change for the operator to approve or reject: one thing they would recognise, with a title in their words and every config edit it needs.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `edits` | array of object | yes | Every edit the change needs, made in order and approved or rejected together. A later edit may address what an earlier one added. |
| `title` | string | yes | What the change does, in one line of the operator's own words: Let the Slack agent hand code work to acme/web. No pointers or config terms. |
| `why` | string | yes | Why, and what it means for them, for the operator who approves or rejects it. |

#### `setup.read`

Read the config with the approved changes: an outline, and in full each scope or connection you name. Read a scope before proposing a change to it. Also lists your executor, credentials and probes.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `connections` | array of string |  | IDs of connections to show in full, from the outline. |
| `scopes` | array of string |  | IDs of scopes to show in full, from the outline: every scope you are about to propose a change to, or whose settings you need. Leave out for the outline and the scopes your changes touch. |

#### `setup.say`

Show the operator a message on the Setup page: the only way they see what you write.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `text` | string | yes | The message to show the operator, in Markdown. Required. |

#### `setup.trace`

Trace one of a scope's samples against the config with the approved changes; with no sample, list the scope's samples.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `sample` | string |  | The ID of one of the scope's samples; leave out to list them. |
| `scope` | string | yes | The ID of the scope to trace. |
| `why` | string | yes | Why you trace it, in one line the operator reads. |

#### `setup.validate`

Validate the approved changes together and record the result on the session, once the operator has approved one. Takes no arguments.

Takes no input.

#### `setup.withdraw`

Take back a change you proposed that the operator hasn't decided yet.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `change` | string | yes | The ID of a change you proposed that the operator hasn't decided yet. |
| `reason` | string |  | Why you take it back. |

### Slack (`slack`)

Works support conversations in Slack channels over Socket Mode or the Events API, each thread its own Work.

#### `slack.context`

Show the Slack thread this Work serves and how to read it, reply in it and wait for the next message.

Takes no input.

#### `slack.file`

Open a file someone attached in this Work's Slack thread (a screenshot, a log) of up to 100 MiB: saved to a path you choose or, if you have no disk, shown to you.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `file_id` | string | yes | the file's ID (F…), as slack.thread and the message it came with give it |
| `save_to` | string |  | the path the os client saves the file to; without it the file isn't saved |
| `thread_ts` | string |  | the thread the file is in, of those this Work holds; default the thread of the message that led to this turn, or the latest this Work posted when none did |

#### `slack.post`

Post a new message to a Slack channel; its thread becomes this Work's, so replies there reach it.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `blocks` | array of any |  | Block Kit blocks shown after the text: markdown, section, header, divider, context, image, rich_text, table, data_table, data_visualization or card, with no buttons, selects or other interactive elements |
| `channel` | string | yes | the Slack channel ID (C… or G…) to post in; it must be one your binding may post in |
| `text` | string | yes | the message, not blank and at most 40000 bytes; written in markdown, unless the Slack entry is set to Slack's own mrkdwn |

#### `slack.reply`

Post a reply in this Work's Slack thread; a retried call posts it once.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `blocks` | array of any |  | Block Kit blocks shown after the text: markdown, section, header, divider, context, image, rich_text, table, data_table, data_visualization or card, with no buttons, selects or other interactive elements |
| `broadcast` | boolean |  | also post the reply to the channel, not only the thread; default false |
| `feedback` | boolean |  | false leaves the feedback buttons off this reply when the Slack entry puts them below your replies; default true |
| `text` | string | yes | the reply, not blank and at most 40000 bytes; written in markdown, unless the Slack entry is set to Slack's own mrkdwn |
| `thread_ts` | string |  | the thread to reply in, of those this Work holds; default the thread of the message that led to this turn, or the latest this Work posted when none did |

#### `slack.thread`

Read the messages of this Work's Slack thread, oldest first, saying which are by people outside the organisation and how to read the files attached.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `limit` | integer |  | how many of the latest messages to return, 1 to 1000; default (and any value outside that range) 200 |
| `thread_ts` | string |  | the thread to read, of those this Work holds; default the thread of the message that led to this turn, or the latest this Work posted when none did |

#### `slack.upload`

Put a file from your directory (a screenshot, a log) into this Work's Slack thread; a retried call uploads it once.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `content_base64` | string |  | the file's content, base64, up to 10 MiB, instead of file |
| `file` | object |  | the file, as the host holds it; pass file_path instead and the os client sends the file and fills this in |
| `name` | string |  | the file's name in Slack; file_path's base name when the os client sends it |
| `thread_ts` | string |  | the thread to put the file in, of those this Work holds; default the thread of the message that led to this turn, or the latest this Work posted when none did |
| `title` | string |  | the title Slack shows for the file, at most 255 characters; default its name |

### Webhook (`webhook`)

Signed webhooks where each delivery is Work of its own, deduplicated by a delivery key and threaded by a correlation key.

#### `webhook.delivery.read`

Read a webhook delivery of this Work in full, body included.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `event` | string | yes | the delivery's Event ID, as your turn names it (Event: …) |

## Installable packages

Packages installed with `open-conduit extension install` declare their operations in their manifests, with the input each takes.

### pagerduty

PagerDuty incidents as Work, with operations to read the incident, add a note and (when allowed) acknowledge it.

#### `pagerduty.incident.acknowledge`

Takes no input.

#### `pagerduty.incident.note`

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes |  |

#### `pagerduty.incident.view`

Takes no input.

### sentry

Sentry issues and issue alerts as Work, with operations to read, comment on and resolve the issue.

#### `sentry.issue.comment`

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `body` | string | yes |  |

#### `sentry.issue.resolve`

Takes no input.

#### `sentry.issue.view`

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `issue` | string |  |  |

### slack

Works support conversations in Slack channels over Socket Mode or the Events API, each thread its own Work.

#### `slack.context`

Show the Slack thread this Work serves and how to read it, reply in it and wait for the next message.

Takes no input.

#### `slack.file`

Open a file someone attached in this Work's Slack thread (a screenshot, a log) of up to 100 MiB: saved to a path you choose or, if you have no disk, shown to you.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `file_id` | string | yes | the file's ID (F…), as slack.thread and the message it came with give it |
| `save_to` | string |  | the path the os client saves the file to; without it the file isn't saved |
| `thread_ts` | string |  | the thread the file is in, of those this Work holds; default the thread of the message that led to this turn, or the latest this Work posted when none did |

#### `slack.post`

Post a new message to a Slack channel; its thread becomes this Work's, so replies there reach it.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `blocks` | array of any |  | Block Kit blocks shown after the text: markdown, section, header, divider, context, image, rich_text, table, data_table, data_visualization or card, with no buttons, selects or other interactive elements |
| `channel` | string | yes | the Slack channel ID (C… or G…) to post in; it must be one your binding may post in |
| `text` | string | yes | the message, not blank and at most 40000 bytes; written in markdown, unless the Slack entry is set to Slack's own mrkdwn |

#### `slack.reply`

Post a reply in this Work's Slack thread; a retried call posts it once.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `blocks` | array of any |  | Block Kit blocks shown after the text: markdown, section, header, divider, context, image, rich_text, table, data_table, data_visualization or card, with no buttons, selects or other interactive elements |
| `broadcast` | boolean |  | also post the reply to the channel, not only the thread; default false |
| `feedback` | boolean |  | false leaves the feedback buttons off this reply when the Slack entry puts them below your replies; default true |
| `text` | string | yes | the reply, not blank and at most 40000 bytes; written in markdown, unless the Slack entry is set to Slack's own mrkdwn |
| `thread_ts` | string |  | the thread to reply in, of those this Work holds; default the thread of the message that led to this turn, or the latest this Work posted when none did |

#### `slack.thread`

Read the messages of this Work's Slack thread, oldest first, saying which are by people outside the organisation and how to read the files attached.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `limit` | integer |  | how many of the latest messages to return, 1 to 1000; default (and any value outside that range) 200 |
| `thread_ts` | string |  | the thread to read, of those this Work holds; default the thread of the message that led to this turn, or the latest this Work posted when none did |

#### `slack.upload`

Put a file from your directory (a screenshot, a log) into this Work's Slack thread; a retried call uploads it once.

| Input | Type | Required | Meaning |
| --- | --- | --- | --- |
| `content_base64` | string |  | the file's content, base64, up to 10 MiB, instead of file |
| `file` | object |  | the file, as the host holds it; pass file_path instead and the os client sends the file and fills this in |
| `name` | string |  | the file's name in Slack; file_path's base name when the os client sends it |
| `thread_ts` | string |  | the thread to put the file in, of those this Work holds; default the thread of the message that led to this turn, or the latest this Work posted when none did |
| `title` | string |  | the title Slack shows for the file, at most 255 characters; default its name |
