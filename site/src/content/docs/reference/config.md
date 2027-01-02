---
title: Configuration
description: "Every field of the version 1 config file: its type, default and meaning, and the fields each integration takes."
---

This page is generated from [the configuration schema](https://github.com/open-conduit/open-conduit/blob/main/docs/architecture/config.schema.json) and the integrations' catalog (`open-conduit adapters --json`) by `make docs-gen`; `make docs-check` fails when it falls behind. Edit the source, not this page.

The config file is JSON, by default at `~/.config/open-conduit/config.json`. `open-conduit config check` validates it offline; [configuration and secrets](../../guides/configuration/) walks through writing one, and [decision B05](../../architecture/config-management/) records how inheritance, reload and secrets work.

## Top level

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `connections` | array of [connection](#connections) | yes |  | Credentials and endpoints for the services integrations talk to. |
| `includes` | array of object |  |  | Includes that add scopes beneath parent, a scope of this file: a folder (path) whose .open-conduit/config.json holds them, absolute or relative to this file's directory, or a submitted include (name) whose fragment an operator granted configure on parent applies through the management API. |
| `scopes` | array of [scope](#scopes) | yes |  | The tree of scopes: what each watches, how its Work runs and what it may do. |
| `settings` | [settings](#settings) | yes |  | Daemon-wide limits and timing. |
| `version` | `1` | yes |  | Config format version; always 1. |

## settings

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `admission_limit` | integer |  |  | Most open Work each scope has admitted at once, counting its descendants' Work. No default: unset, no scope is capped. Work beyond it is created as usual and held until admitted Work in the scope finishes; ready, running and waiting Work all hold a place. A scope's limits.admission_limit can only narrow it. Takes effect when the next config generation is applied with open-conduit config apply; editing the file or restarting serve alone changes nothing. |
| `archive_finished_days` | integer |  |  | Days after a Work finishes before its Events may move from the live database to the event archive, where they stay readable and are covered by backups. Unset, nothing is archived. Takes effect when the next config generation is applied with open-conduit config apply; editing the file or restarting serve alone changes nothing. |
| `archive_unmatched_days` | integer |  |  | Days before an Event that opened no Work may move to the event archive. Needs archive_finished_days and can't be longer; unset, it is archive_finished_days. Takes effect when the next config generation is applied with open-conduit config apply; editing the file or restarting serve alone changes nothing. |
| `backup` | object |  |  | How backup bundles are signed and checked. |
| `budgets` | array of object |  |  | Usage limits the host enforces before it starts a turn: at most max of unit per Work, per scope, per person who asks for Work or across every scope, over the Work's life or each UTC day, week or calendar month. Work over a limit is held with the reason. |
| `causal_max_depth` | integer |  | `32` | How many Events one chain of causes may reach (an Event caused by an execution that an Event started, and so on). The Event past it is refused with a depth_limit diagnostic, which stops feedback loops without the extension's cooperation. Takes effect when the next config generation is applied with open-conduit config apply; editing the file or restarting serve alone changes nothing. |
| `causal_per_minute` | integer |  | `128` | How many Events one causal chain may add per minute; a burst past it is refused. Takes effect when the next config generation is applied with open-conduit config apply; editing the file or restarting serve alone changes nothing. |
| `concurrency` | integer |  | `4` | Most agent turns (claude-code and installed extension executors) running at once across every scope. A scope's limits.concurrency can only narrow it. Takes effect when the next config generation is applied with open-conduit config apply; editing the file or restarting serve alone changes nothing. |
| `extension_trust` | object |  |  | Which installed extension packages may run: those a listed publisher signed, or whose digest is pinned. Present, even empty, it is enforced at install and at every start, and a package it doesn't admit is refused; without it every package is admitted. Bundled packages are the release's and are not subject to it. extension install and update read it from the config file; serve reads the committed generation's at each start (the file's on a first start), so a change reaches the daemon once applied with open-conduit config apply and serve restarts. |
| `extensions` | object |  |  | Grants to installed or bundled extension packages, by package name. A name no package has is a warning, not an error. Takes effect at a package's next start after the generation holding it is applied with open-conduit config apply: a serve restart, or the package's restart after a crash; a running package keeps the environment it started with. |
| `job_concurrency` | integer |  | `4` | Most job attempts (the shell and github-hold executors) running at once, counted apart from concurrency so a busy agent pool never holds a due job back. Takes effect when the next config generation is applied with open-conduit config apply; editing the file or restarting serve alone changes nothing. |
| `kept_executions` | integer |  | `20` | Executions per Work whose content (logs, transcripts, outputs) is kept; older ones are released by the retention sweep. Their coordination history (trigger, timing, outcome, usage) is never deleted. Takes effect when the next config generation is applied with open-conduit config apply; editing the file or restarting serve alone changes nothing. |
| `kept_finished_days` | integer |  | `14` | Days a finished Work keeps its attempts' content (logs, transcripts, outputs) after it last changed; the retention sweep then releases all of it. Coordination history is never deleted. Takes effect when the next config generation is applied with open-conduit config apply; editing the file or restarting serve alone changes nothing. |
| `reconcile_seconds` | integer |  |  | How often each source (a repository, a tracker, a Slack workspace) is reconciled against its service, so missed webhooks cost only this much latency. It applies to every source whose entry sets no interval of its own. Unset, that is every 900 seconds, or as often as a source asks while serve has no webhook listener: GitHub asks for every 60. Set it to 900 to slow that down for a token near its rate limit. Sources added by a later generation (open-conduit config apply) use the new value; bundled sources already running keep theirs until serve restarts on that generation. |
| `retry_delays_seconds` | array of integer |  | `[300,600]` | The wait before each retry of a failed attempt, in order; once they are used up automatic retries stop and the Work stays open for an operator to retry. Usage-limit retries wait for the reported reset instead. Takes effect when the next config generation is applied with open-conduit config apply; editing the file or restarting serve alone changes nothing. |
| `secret_store` | object |  |  | Where the daemon's secret store writes a value given no store of its own (PUT /v1/secrets/{name}, the Secrets page, setup): keyring, file, or a writable secret scheme a package provides, such as aws-sm, whose package then decides where the name goes and answers its reference. Without it, the keyring with the secrets file as fallback. The daemon policy's secret_schemes must allow the scheme. |
| `start_first` | array of object |  |  | Work to start before the rest when slots are short, in order: Work matching an earlier entry starts before Work matching a later one, and Work matching none starts last. Within each, the Work whose unread input has waited longest starts first, which is the whole order when this is unset. It reorders only what is ready and never stops a running turn; a steady flow of Work named here can keep the rest waiting, so bound it with limits.concurrency where that matters. Takes effect when the next config generation is applied with open-conduit config apply; editing the file or restarting serve alone changes nothing. |
| `timeout_seconds` | integer |  | `3600` | The time limit of one turn: how long an attempt (an Execution) may run from its start, or from each resume after a wake, before the host stops it. Each turn gets the full limit, however many turns the attempt has had. An attempt whose executor can be interrupted and resumed has its turn ended at the limit and carries on in its next attempt, using no retry; any other attempt fails under retry policy. A binding's own timeout_seconds replaces it for that binding. Takes effect when the next config generation is applied with open-conduit config apply; editing the file or restarting serve alone changes nothing. A turn already running keeps the deadline it started with. |
| `webhooks` | object |  |  | The webhook listener and tunnel serve starts with; serve flags override it for one run. Without it the daemon is reconcile-only. Takes effect at the next serve start after the generation holding it is applied with open-conduit config apply. |

### settings.webhooks

The webhook listener and tunnel serve starts with; serve flags override it for one run. Without it the daemon is reconcile-only. Takes effect at the next serve start after the generation holding it is applied with open-conduit config apply.

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `addr` | string | yes |  | Local address the listener binds, such as 127.0.0.1:8787. |
| `forwarder` | object |  |  | A forwarder in front of the listener (a queue, an API gateway, an ingress tier) that receives deliveries, holds them while the daemon is down and forwards them with its MAC. When set, the listener accepts only requests the forwarder signed, judges each sender's freshness at the time the forwarder attests it received the delivery, and gives a package the forwarder's delivery ID. |
| `probe` | boolean |  | `true` | Whether the host probes the public URL every minute to check it reaches the listener. false is only for a static public_url: the daemon then makes no request through it, and whatever routes it is the operator's to watch. |
| `public_url` | string |  |  | A URL that already reaches the listener (no tunnel runs); services deliver webhooks to it. Can't be combined with tunnel. |
| `tunnel` | object |  |  | A tunnel that exposes the listener: provider is a tunnel type an installed or bundled package declares (ngrok, cloudflared or another), and config is that package's tunnel config, which the package checks and runs as written. Can't be combined with public_url. |

### settings.extensions

Grants to installed or bundled extension packages, by package name. A name no package has is a warning, not an error. Takes effect at a package's next start after the generation holding it is applied with open-conduit config apply: a serve restart, or the package's restart after a crash; a running package keeps the environment it started with.

The grant to each package, under its name.

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `pass_env` | array of string |  |  | Variables of the daemon's environment added to this package's own process environment (SSH_AUTH_SOCK, DOCKER_HOST). They reach no other package. Never OS_* or OPEN_CONDUIT_*, nor one an env: secret reference names. |

### settings.extension_trust

Which installed extension packages may run: those a listed publisher signed, or whose digest is pinned. Present, even empty, it is enforced at install and at every start, and a package it doesn't admit is refused; without it every package is admitted. Bundled packages are the release's and are not subject to it. extension install and update read it from the config file; serve reads the committed generation's at each start (the file's on a first start), so a change reaches the daemon once applied with open-conduit config apply and serve restarts.

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `pinned` | object |  |  | Digests admitted for each package by name, whoever published it: the package tree's (open-conduit extension list and inspect show it) or its release archive's SHA-256. |
| `publishers` | array of object |  |  | Trusted publishers, each a Sigstore identity: install verifies the signature bundle published beside a package's release archive against them. |

Each of `publishers` names exactly one of `subject` or `subject_regexp`.

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `issuer` | string | yes |  | The OIDC issuer that vouched for the identity: https://token.actions.githubusercontent.com for GitHub Actions. |
| `packages` | array of string |  |  | The only packages this publisher is trusted for; every package when unset. |
| `subject` | string |  |  | The signing certificate's identity, matched exactly: for a GitHub Actions workflow, its URL at a ref (https://github.com/OWNER/REPO/.github/workflows/release.yml@refs/heads/main). |
| `subject_regexp` | string |  |  | In place of subject, a regular expression the whole identity must match, for a workflow that signs at each release tag. |

## connections

Each entry of `connections`.

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `config` | object | yes |  | The integration's connection fields (open-conduit adapters TYPE). |
| `id` | string | yes |  | Stable ID that scopes, bindings and extension entries name. |
| `secret_refs` | object |  |  | Secret name to reference (stored:NAME, keyring:NAME, file:NAME, env:VAR, cmd:COMMAND, or SCHEME:REFERENCE for a scheme an installed package provides, such as a Vault path); values never appear in the config. |
| `type` | string | yes |  | The integration that owns it (open-conduit adapters lists them). |

## scopes

Each entry of `scopes`.

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `authorization` | [authorization](#authorization) |  |  | What executions in the scope may do. Omitted, a child inherits its parent's; given, each list must be a subset of the parent's. |
| `bindings` | array of [binding](#bindings) |  |  | Executor bindings. |
| `enabled` | boolean |  | `true` | false stops new Work and attempts in the scope and its descendants. |
| `extensions` | array of [extension](#extensions) |  |  | Extension entries. |
| `finish_first` | boolean |  | `false` | true makes the scope and its descendants finish what they have started before they start anything new: Work that has never had a turn waits while started Work there has unread input that could run now. Held, paused, retrying, over-budget and waiting Work holds nothing up, and jobs and standing Work neither count nor wait. A descendant can't turn it off. open-conduit work release starts one new Work past it. |
| `id` | string | yes |  | Stable scope ID. |
| `limits` | object |  |  | Limits that narrow the parent's. |
| `name` | string | yes |  | Display name. |
| `parent` | string |  |  | Parent scope; a child inherits its bindings, routes, extensions and authorization, and can only narrow them. An entry that brings a source's events in (a GitHub repository, a Slack workspace, a schedule) stays with the parent. |
| `routes` | array of [route](#routes) |  |  | Event routes. |
| `secret_refs` | object |  |  | Scope secret name to reference. |

### limits

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `admission_limit` | integer |  |  | Most open Work admitted in this scope and its descendants at once, at most the parent's when the parent or settings sets one. |
| `concurrency` | integer |  |  | Most attempts running in this scope at once, at most the parent's. |
| `finishing_slots` | integer |  |  | How many more turns than concurrency may run in this scope when they only have to finish started Work, such as an agent reading that its pull request was approved or passed its checks. No default: unset, concurrency is the most that ever runs. Needs concurrency beside it, and the two together may be at most what the parent (or settings.concurrency) allows, which still holds for every turn. |

## authorization

A scope's `authorization`.

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `connections` | array of string | yes |  | Connection IDs this scope (and its bindings) may use. |
| `file_scopes` | array of string |  |  | Other scopes whose trackers this scope's agents may file issues in and comment on. |
| `isolation` | one of `required` |  |  | `required`: every binding in the scope must run in a sandbox or a container, unless its executor declares that it runs no process the agent controls (no_process). Config check refuses one that doesn't, and a launch or recovery that would run unconfined fails closed. Descendant scopes inherit it and can't drop it, even when they write their own authorization. Omitted, nothing is required. |
| `operations` | array of string | yes |  | Toolbelt operations executions in this scope may call (see the operations reference): an operation, a toolset an extension publishes as `@<name>` (every operation it has in the running release), or either denied with a leading `!`. A binding may call only what its own operations list too. |
| `read_scopes` | array of string |  |  | Other scopes whose Events this scope's executions may wait on. |
| `work_kinds` | array of string |  |  | Kinds of child Work this scope's bindings may be granted to ask for with create_work (a binding's work_kinds). Empty grants none. |

## bindings

How Work is executed: an executor and what it is given. {"name", "disabled": true} turns off an inherited binding.

Each entry of a scope's `bindings`.

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `access` | object |  |  | What the binding's runs may use of what an extension reaches, by extension name, each in that extension's own terms (the github extension's lists repositories and the operations allowed in each). It is then all they have there, whatever the scope's entries give the other bindings, and no other binding has it. A change applies at a run's next call. Refused for an extension that doesn't take one. |
| `config` | object |  |  | The executor's own config (open-conduit adapters TYPE). |
| `connection` | string |  |  | Connection the executor's tools act through. |
| `container` | object |  |  | Container provider and its config, pinned to an image digest. |
| `executor` | string | yes |  | The registered executor that runs attempts. |
| `grants` | array of object |  |  | Named sets of extra operations, secrets and config a Work can opt into. |
| `name` | string | yes |  | Name routes and Work refer to. |
| `operations` | array of string |  |  | What the binding's runs may call, out of the scope's authorization.operations. Left out, they may call none. It lists operations, toolsets as `@<name>` and denials with a leading `!`, as there. A toolset is narrowed to what the scope grants. |
| `pass_env` | array of string |  |  | Variables of the daemon's environment this binding's runs see (a proxy, CLAUDE_CONFIG_DIR). Never OS_* or OPEN_CONDUIT_*, nor one an env: secret reference names. |
| `requires` | [requires](#requires) |  |  | Capabilities the executor must declare; binding fails closed otherwise. |
| `resource` | object |  |  | Resource provider and its config (such as a git workspace). |
| `resources` | array of object |  |  | What runs may have made while they keep going, by asking with resource.acquire, which operations must then include (a branch of a database, say). Nothing is made until a run asks. |
| `sandbox` | object |  |  | Process sandbox provider and its config. |
| `secret_names` | array of string |  |  | Scope secrets the executor may resolve. |
| `timeout_seconds` | integer |  |  | Replaces settings.timeout_seconds, the time limit of one turn, for this binding's attempts. |
| `work_kinds` | array of string |  |  | Kinds of child Work the binding's runs may ask for with create_work, within the scope's authorization.work_kinds, each bound by an enabled route of the scope (a work route that lists it). Needs create_work in operations. The host refuses any other kind. |

## requires

A binding's `requires`.

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `inject` | boolean |  | `false` | The executor must accept messages into a running attempt. |
| `interrupt` | boolean |  | `false` | The executor must support interrupting a running attempt. |
| `resume` | boolean |  | `false` | The executor must resume a parked attempt's session. |
| `toolbelt` | one of `none`, `cli`, `mcp`, `sdk` |  |  | How the executor reaches the toolbelt. |
| `workspace` | boolean |  | `false` | The executor must run in a workspace. |

## routes

Which Events start or reach Work, and with which binding. {"name", "disabled": true} turns off an inherited route.

Each entry of a scope's `routes`.

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `active_policy` | one of `queue`, `drop`, `inject`, `interrupt` | yes |  | What a matching Event does while the Work already has an attempt running: queue it for the next attempt, drop it, inject it into the running attempt, or interrupt the attempt. |
| `binding` | string | yes |  | Binding new Work runs with. |
| `config` | object |  |  | The handler's own config (open-conduit adapters TYPE). |
| `error_fallback` | one of `queue`, `drop` |  |  | What to do when injecting or interrupting fails. |
| `handler` | string | yes |  | The registered route handler that matches Events. |
| `name` | string | yes |  | Stable route name. |
| `unsupported_fallback` | one of `queue`, `drop` |  |  | What to do when the executor cannot inject or interrupt as active_policy asks. |

## extensions

An extension entry: an integration watching a source for this scope. {"name", "disabled": true} turns off an inherited entry.

Each entry of a scope's `extensions`.

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `config` | object |  |  | The entry's fields (open-conduit adapters TYPE). |
| `connection` | string |  |  | Connection it reads and writes through. |
| `name` | string | yes |  | Stable entry name. |
| `sandbox` | object |  |  | Process sandbox provider and its config, for the processes the entry's package runs for it (a type that declares one). |
| `secret_names` | array of string |  |  | Scope secrets it may resolve. |
| `type` | string | yes |  | The registered extension type (open-conduit adapters). |

## includes

Each entry of `includes`.

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |

Includes that add scopes beneath parent, a scope of this file: a folder (path) whose .open-conduit/config.json holds them, absolute or relative to this file's directory, or a submitted include (name) whose fragment an operator granted configure on parent applies through the management API.

## Integration fields

The `config` objects of connections, extension entries, routes, bindings, binding resources and the webhook tunnel belong to the package that registers each type, which checks them and describes their fields in its manifest. `open-conduit adapters TYPE` prints the same list.

### Antigravity (`antigravity`)

Runs agent turns on Google's Antigravity CLI, with the toolbelt over MCP. Registers: executor.
Set up with `open-conduit init antigravity`.

Binding `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `binary` | `agy` |  |
| `model` |  | passed as --model, a name agy models lists; empty keeps the CLI's own default |
| `effort` |  | passed as --effort, for a model whose name doesn't say its own |
| `permission_mode` | `always-proceed` | what the agent may do unasked; nobody is there to approve the rest, so the CLI refuses it and ends the turn One of always-proceed, accept-edits, auto. |
| `allow` |  | the CLI's permission rules, such as command(git), for what accept-edits or auto would ask about; they take the place of the allow rules in its own settings.json |
| `deny` |  | the CLI's permission rules, such as command(git push), for what the agent may never do, whatever the mode; the deny rules in its own settings.json hold too |
| `playbook` |  | the playbook a turn starts on; none (or -) starts it on the rendered Work alone |
| `plugin_dir` |  | holds the playbooks as <dir>/skills/<playbook>/SKILL.md; the host's own by default |
| `args` | `{number}` | the playbook's argument template |
| `structured` | `true` | ask for the turn status with --json-schema |
| `asks` |  | which turn statuses leave the Work with a person, and for what, as {status: words}, over the default of help: an answer and review: a review; an empty value asks for nothing |
| `branch` |  | the workspace branch template, of {key}, {number} and {work} |
| `workspace_mode` | `work` | the mode asked of the binding's resource; git has work, fresh, shared and clone |
| `dir` |  | an absolute folder a workspace-free binding runs in |
| `env` |  |  |
| `pass_env` |  |  |
| `secret_env` |  |  |
| `extra_args` |  | added to every launch of the CLI; may not set the prompt, conversation, output, permissions, settings or model |
| `timeout_seconds` |  | ends a turn sooner than the binding's own timeout_seconds, which is the setting for how long one may run |
| `handoff_minutes` | `55` |  |
| `cold_turns` | `handoff` | what a turn does once the conversation is handoff_minutes old One of handoff, resume. |
| `handoff_tokens` | `200000` | a turn after one that ended with more context starts afresh from the handoff note; 0 turns it off |

### AWS (`aws`)

Short-lived AWS credentials for a named IAM role, issued by the host to a run when it asks, with the run named in CloudTrail, and secrets read from AWS Secrets Manager. Registers: connection, extension.

Connection `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `region` |  | Required. the AWS region STS is called in, which every profile the run gets uses too, such as eu-west-2 |
| `endpoint` |  | an endpoint the host calls instead of STS's regional one (an STS VPC endpoint, an emulator); the run never calls it |
| `run_endpoint` |  | an endpoint the run's profiles send every AWS call to (endpoint_url), for an emulator such as LocalStack that serves every service at one address; leave it unset for real AWS |
| `profile` |  | the AWS CLI profile that gives the daemon's own identity when the connection has no key pair (default: the AWS SDKs' default chain, read without the CLI: environment, web identity, shared config, container endpoint, instance metadata) |

Connection `secret_refs`:

| Field | Default | Meaning |
| --- | --- | --- |
| `access_key_id` |  | the base identity's access key ID (with secret_access_key); without both, the daemon's own AWS identity |
| `secret_access_key` |  | the base identity's secret access key |

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `accounts` |  | Required. the 12-digit AWS account IDs a role may be in; a role in any other account is refused, at validation and at the call |
| `roles` |  | Required. [{"name": "read", "arn": "arn:aws:iam::111122223333:role/agent-read", "for_bindings": ["helper"]}]: the roles a run may get credentials for, each only for the bindings it names. Optional: duration, 15m (default) to 12h; tag_session, sends scope, binding and Work as session tags (needs sts:TagSession); external_id; models, the Bedrock models doctor --check-secrets calls once each |

### AWS (aws-s3) (`aws-s3`)

Short-lived AWS credentials for a named IAM role, issued by the host to a run when it asks, with the run named in CloudTrail, and secrets read from AWS Secrets Manager. Registers: backup destination.

### Bitbucket Cloud (`bitbucket`)

Works Bitbucket Cloud pull requests: ingests pull requests, comments and build statuses, and correlates each with its tracker issue's Work. `open-conduit init linear` or `init jira` adds it with --bitbucket. Registers: connection, extension, route.

Connection `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `api_url` | `https://api.bitbucket.org/2.0` |  |
| `auth` | `basic` | One of basic, bearer. |
| `username` |  | the Atlassian account email (basic) |

Connection `secret_refs`:

| Field | Default | Meaning |
| --- | --- | --- |
| `token` |  | Required. API token (basic) or access token (bearer) |

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `namespace` |  | Required. stable source identity and correlation-key source |
| `scope` |  | the containing scope's id, which it is when left out |
| `repo` |  | Required. workspace/slug |
| `tracker` |  | {namespace, keys}: the tracker entry and its key prefixes |
| `admit` | `member` | {"authors": ["member", …], "forks": true}: whose comments an issue's agent hears and whose pull requests join the issue, of member (anyone in the repository's workspace), external, app, or "*" for anyone; member is required. forks also lets their pull requests from a fork join (default false) |
| `branch_pattern` | `^agent/issue/([A-Za-z][A-Za-z0-9_]*-[0-9]+)(?:/\|$)` |  |
| `preview_pattern` | `preview\|deploy` |  |
| `issue_ref` | `{key}` | Closes {key} for Linear |
| `closed_horizon_hours` | `168` | how long closed pull requests stay observed |
| `reconcile_seconds` |  | this entry's reconcile interval, up to closed_horizon_hours (default settings.reconcile_seconds); longer means a lost delivery stays lost longer |
| `base_branch` |  |  |
| `webhook_secret` |  | names a selected scope secret that verifies deliveries |
| `manage_webhook` |  | create or re-point the repository webhook at the listener's public URL (needs admin) |
| `dry_run` |  |  |

### Chat Completions (`chat-completions`)

Runs toolbelt-only turns as a Chat Completions tool loop against an OpenAI-compatible endpoint. Registers: executor.

Binding `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `base_url` |  | Required. the endpoint's API root; requests go to <base_url>/chat/completions |
| `model` |  | Required. the request's model |
| `models` |  | models a Work may pick with model in its context; any other Work uses model |
| `api_key_secret` |  | a selected secret sent as the bearer token |
| `headers` |  | added to every request; may not carry credentials |
| `playbook` |  | the playbook a turn starts on; none (or -) starts it on the rendered Work alone |
| `plugin_dir` |  | holds the playbooks as <dir>/skills/<playbook>/SKILL.md; the host's own by default |
| `args` | `{number}` | the playbook's argument template |
| `asks` |  | which turn statuses leave the Work with a person, and for what, as {status: words}, over the default of help: an answer and review: a review; an empty value asks for nothing |
| `operations` |  | narrows which granted operations become tools: names, name.* for a namespace, or either with ! before it to leave it out |
| `max_rounds` | `30` | the most requests one attempt makes |
| `timeout_seconds` | `300` | one request's time limit |
| `handoff_tokens` | `100000` | a turn after one whose last request carried more prompt tokens starts afresh from the note; 0 turns it off |
| `request` |  | passed through in every request's body (temperature, max_tokens); the executor's own fields are reserved |

### Claude Code (`claude-code`)

Runs Claude Code turns with sessions, handoff, attach and the MCP toolbelt. Registers: executor.
Set up with `open-conduit init claude-code`.

Binding `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `binary` | `claude` |  |
| `model` | `opus` |  |
| `permission_mode` | `bypassPermissions` |  |
| `playbook` |  | the playbook skill turns start on, as the extension's setup writes it; none (or -) starts them on the rendered Work alone |
| `plugin_dir` |  |  |
| `args` | `{number}` | a template of {key}, {number} and {work} |
| `structured` | `true` | end each turn with a status, which the outcome comes from; without one, a turn that ends completes the Work |
| `status_schema` | `core.turn.v1` |  |
| `asks` |  | which turn statuses leave the Work with a person, and for what, as {status: words}, over the default of help: an answer and review: a review; an empty value asks for nothing |
| `reply` |  | text: a turn's final text is its reply, and a turn that ends without one is asked for it once One of text. |
| `branch` |  | the workspace branch template, of {key}, {number} and {work} |
| `workspace_mode` | `work` | the mode asked of the binding's resource; git has work, fresh, shared and clone |
| `dir` |  | a folder a workspace-free binding runs in, as-is |
| `handoff_minutes` | `55` | how long after a turn the session counts as cold |
| `cold_turns` | `handoff` | what a turn does once the session is handoff_minutes old One of handoff, resume. |
| `handoff_tokens` | `400000` | a turn after one that ended with more context starts afresh from the handoff note; 0 turns it off |
| `auto_compact_tokens` | `600000` | where Claude Code compacts mid-turn (CLAUDE_CODE_AUTO_COMPACT_WINDOW); 0 leaves its own |
| `env` |  |  |
| `pass_env` |  |  |
| `secret_env` |  |  |
| `extra_args` |  |  |
| `builtin_tools` |  | the only built-in tools offered; [] turns them all off |
| `strict_mcp` | `false` | the toolbelt is the only MCP server: none of the operator's, a project's or claude.ai's load |
| `models` |  | models a Work may pick with model in its context |
| `provider` |  | an Anthropic-compatible endpoint other than Anthropic's: base_url, and auth_token_secret, a selected secret sent as the bearer token |
| `usage` | `false` | doctor reads the subscription usage windows of this binding's Claude login; not with a provider |
| `home_seed` |  | a folder copied into a container binding's home for a Work on its first use, without its .credentials.json |

### Cloudflare tunnel (`cloudflared`)

Exposes the webhook listener at a public URL through a quick or named Cloudflare tunnel. Registers: tunnel.

Tunnel `config` (`settings.webhooks.tunnel.config`):

| Field | Default | Meaning |
| --- | --- | --- |
| `name` |  | a named Cloudflare tunnel (a quick tunnel without it); needs hostname |
| `hostname` |  | the named tunnel's public https URL |
| `binary` | `cloudflared` | the cloudflared executable |

### Codex (`codex`)

Runs agent turns on the Codex CLI, with the toolbelt over MCP. Registers: executor.
Set up with `open-conduit init codex`.

Binding `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `binary` | `codex` |  |
| `model` |  | passed as --model; empty keeps Codex's own default |
| `sandbox` | `danger-full-access` | Codex's own sandbox_mode for the commands the agent runs One of read-only, workspace-write, danger-full-access. |
| `playbook` |  | the playbook a turn starts on; none (or -) starts it on the rendered Work alone |
| `plugin_dir` |  | holds the playbooks as <dir>/skills/<playbook>/SKILL.md; the host's own by default |
| `args` | `{number}` | the playbook's argument template |
| `structured` | `true` | end each turn with a status, which the outcome comes from; without one, a turn that ends completes the Work |
| `asks` |  | which turn statuses leave the Work with a person, and for what, as {status: words}, over the default of help: an answer and review: a review; an empty value asks for nothing |
| `branch` |  | the workspace branch template, of {key}, {number} and {work} |
| `workspace_mode` | `work` | the mode asked of the binding's resource; git has work, fresh, shared and clone |
| `dir` |  | an absolute folder a workspace-free binding runs in |
| `env` |  |  |
| `pass_env` |  |  |
| `secret_env` |  |  |
| `extra_args` |  | added to every codex exec; may not set the session, output files, sandbox, approvals, model or toolbelt |
| `provider` |  | a model provider other than Codex's default, speaking the Responses API: id, base_url, and api_key_secret, a selected secret sent as its key |
| `timeout_seconds` |  | ends a turn sooner than the binding's own timeout_seconds, which is the setting for how long one may run |
| `handoff_minutes` | `55` |  |
| `cold_turns` | `handoff` | what a turn does once the thread is handoff_minutes old One of handoff, resume. |
| `handoff_tokens` | `200000` | a turn after one that ended with more context starts afresh from the handoff note; 0 turns it off |
| `auto_compact_tokens` | `250000` | where Codex compacts mid-turn (model_auto_compact_token_limit); 0 leaves its own |

### Email (`email`)

Works the mail sent to an address, each thread its own Work, answered in the thread, over IMAP and SMTP or a hosted platform's mail service. Registers: connection, extension, route.
Set up with `open-conduit init email`.

Connection `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `username` |  | what the mailbox signs in as, usually its address |
| `imap` |  | the server mail is read from: {"host": "imap.example.com", "port": 993, "security": "tls", "folder": "INBOX"}, of which only host is required, and "username" when IMAP signs in as something else; security is tls, starttls, or none for a server on this machine |
| `smtp` |  | the server answers are sent through: {"host": "smtp.example.com", "port": 465, "security": "tls"}; port 587 starts with starttls |
| `platform` |  | {"url": "https://…"}: a hosted platform's own mail service, in place of username, imap and smtp |

Connection `secret_refs`:

| Field | Default | Meaning |
| --- | --- | --- |
| `password` |  | the mailbox's password, or the app password its provider gives out; needed with imap and smtp |
| `signing_secret` |  | signs the requests between the daemon and a platform, both ways; needed with platform |

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `namespace` |  | Required. stable source identity and correlation-key source |
| `scope` |  | the containing scope's id, which it is when left out |
| `addresses` |  | Required. every address the entry answers for: the mailbox's own first, then its aliases and any address forwarded to it. Mail to any other address in the mailbox is ignored |
| `admit` |  | Required. {"authors": ["ana@example.com", "example.com"]}: whose messages start conversations and are heard in them, by address or by domain ("*" is anyone), once DKIM or SPF ties the message to the From address's domain. "lists": true also hears mail through a mailing list or group; "automatic": true, mail a system sent (an invoice, an alert), which is never answered |
| `authentication_results` |  | the mail server whose SPF and DKIM verdicts to trust: the first word of the Authentication-Results header it adds, such as mx.google.com. Without it, only a DKIM signature the daemon checks itself counts |
| `daily_limit` | `100` | how many messages from one sender are heard in a day |
| `acknowledge` |  | {"enabled": true, "text": "…"}: a short answer, once a day, to people who aren't admitted; never to automatic mail |
| `reply_all` | `true` | whether an answer is copied to everyone on the message it answers; false answers its sender alone |
| `failure_replies` |  | {"enabled": true, "text": "…", "reasons": {"auth": "…"}}: one answer, to its sender alone, for a message whose run failed and isn't retried within a minute, by the failure's reason, else text; or that waits, by usage_limit, secret_unavailable, provider_unavailable (an outage), person_budget (told even without this) or a runner's refusal code. {resets_at} is when that ends, in UTC |
| `send` |  | [{"binding": "agent", "to": ["ana@example.com"]}]: the bindings whose agent may write a new email (email.send), and the addresses each may write to; without it, only answers are sent |
| `read` |  | [{"binding": "sales", "addresses": ["sales@example.com"]}]: the only bindings whose agent may read mail outside its own thread (email.list, email.read, email.file), and to which of the entry's addresses (all of them without addresses). Without it, every binding granted those may read all the entry's mail; [] lets none |
| `history_hours` | `336` | how long the log of mail is kept, and how far back email.list reads, up to 2160 |
| `reconcile_seconds` | `60, or 600 while the server says so (IDLE)` | how often the mailbox is read besides when its server says there is new mail |
| `projection` |  | {"dry_run": true}: send nothing |

Route `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `addresses` |  | the addresses whose conversations the route takes, each one of an entry of the scope (every address of theirs without it); a conversation stays on the route it began on |

### Git workspaces (`git`)

Gives a binding's runs a git workspace: the checkout itself, a worktree per Work or per run, or a clone. Registers: resource.

Resource `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `checkout` |  | the main checkout; or name a repository |
| `repository` |  | a repository URL cloned where the run executes, in place of a checkout |
| `clone_filter` |  | what a repository's clone leaves out until a git command needs it, so a large one starts sooner: blob:none (old file contents) suits most agents, blob:limit=1m only those over a size, and tree:0 old directory listings too, which makes a path's history very slow to read; by default nothing |
| `mode` | `shared` | the mode when an executor requests none One of shared, work, fresh, clone. |
| `remote` | `origin` |  |
| `base_branch` |  | where new branches and fresh checkouts start; the remote's HEAD by default |
| `branch_template` | `agent/work-{work}` | a work-mode branch, with {work} and {scope} |
| `sign` | `false` | keep commit signing as the checkout configures it |
| `copy` |  | checkout-relative files (such as .env) copied into every workspace |
| `setup` |  | a command run in a workspace when it or a setup_when file changed |
| `setup_when` |  |  |
| `setup_timeout_seconds` | `1800` |  |
| `dotenv` |  | the checkout's .env as the provider environment layer |
| `retain_failed_seconds` | `86400` | how long a failed run's workspace is kept for inspection; 0 removes it once the run is over |
| `disk_full_percent` | `90` | a new workspace may not leave the disk fuller; 100 turns the check off |
| `disk_reserve_bytes` |  | the most kept free, default 10 GiB |

### GitHub (`github`)

Issues, pull requests, comments, reviews and checks of a repository; the engineering tools. Registers: connection, extension, route, route:github-hold, executor:github-hold, binding access.
Set up with `open-conduit init github`.

Connection `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `api_url` | `https://api.github.com` | or an Enterprise /api/v3 |
| `auth` | `token` | One of token, app. |
| `app_id` |  | for auth app |
| `bot_app_id` |  | an App that performs writes |
| `app_api_url` |  | a broker that holds the App's key and answers its App calls; the key secrets are then the daemon's own |
| `git` | `owner` | who git works as in the runs: owner (your own credentials) or bot (tokens the App mints) One of owner, bot. |
| `git_permissions` |  | with git bot, GitHub permissions added to every git token the connection mints, beyond contents: write and what the binding's operations need, such as {"workflows": "write"}; each only while the App's installation holds it |
| `attribution` | `true` | end each comment, review, issue and PR description written as this connection with a line saying an agent on Open Conduit wrote it; false leaves the line out |

Connection `secret_refs`:

| Field | Default | Meaning |
| --- | --- | --- |
| `token` |  | token auth (cmd:gh auth token for the gh login) |
| `app_private_key` |  | app auth (with app_api_url, the daemon's key the broker registered) |
| `bot_private_key` |  | the bot App (with app_api_url, the daemon's key the broker registered) |
| `webhook_secret` |  | verifies the connection's webhook (POST /github/<connection>), such as the App's |

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `namespace` |  | Required. stable source identity and correlation-key source |
| `scope` |  | the containing scope's id, which it is when left out |
| `repo` |  | Required. owner/name |
| `tracker` |  | shared tracker {repo, namespace} |
| `track_issues` | `true` | false reads only pull requests, for a repository whose issues are elsewhere |
| `track_pull_requests` | `false` | also read each pull request for an agent of its own, which a route with claim pull_requests gives it |
| `acknowledge_issues` | `false` | also read new issues from people admit.authors doesn't admit, for a route with claim acknowledgements to answer |
| `admit` |  | who may start work and whose comments are heard: authors[], GitHub author associations or "*" (default OWNER, MEMBER, COLLABORATOR); forks, whether a pull request from a fork may; commenters[], logins heard besides |
| `labels` |  | claimed, help, review, done, scheduled, skip[], require[] (defaults agent-in-progress, agent-needs-help, ready-for-review, might-be-done, scheduled; skip backlog, human, milestone) |
| `closed_horizon_hours` | `1` | how long after closing an issue or PR stays observed |
| `reconcile_seconds` |  | this entry's reconcile interval, 1-31536000 (default settings.reconcile_seconds, or 60 when that is unset too and there is no webhook listener); longer means a lost webhook delivery stays lost longer |
| `branch_pattern` | `^agent/issue-(\d+)$` | a pattern whose first group is the issue number, by which a branch is an issue's |
| `preview_pattern` | `deploy-preview` | a pattern of check names: the link of one that passed is given to the agent as the preview |
| `projection` |  | disabled, verify_seconds (default 900), dry_run |
| `failure_comment` |  | the comment left when an agent failed and won't try again: {"text": "…"} for your own words, {"reasons": {"auth": "…"}} for others by the failure's reason, {"disabled": true} for none. reasons' secret_unavailable and person_budget, and disabled, also cover the comments that say it waits for a missing secret or its person's budget |
| `webhook_secret` |  | names a selected scope secret that verifies deliveries |
| `manage_webhook` |  | create or re-point the repository webhook at the listener's public URL (needs admin) |
| `base_branch` |  | the branch pull requests are opened into (default the repository's); the git resource's own base_branch is where work starts |
| `no_checks_minutes` | `10` | -1 disables |
| `workflows` |  | workflow files github.workflow.run may start, such as release.yml (none by default) |
| `read_repos` |  | other repositories, as owner/name, that this repository's runs may read and never write, with their git (git bot) and with the operations that read files, commits and branches; the connection's App must be installed on each (none by default) |

Route `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `claim` | `issues` | what it gives an agent: issues, pull_requests (needs track_pull_requests on the entry) or acknowledgements (needs acknowledge_issues) One of issues, pull_requests, acknowledgements. |
| `match` |  | {"labels": ["docs"]} claims only issues or pull requests with one of these labels; the rest go to the next route |
| `authors` |  | logins, such as dependabot[bot]: claims only what they opened, and admits them by name |
| `drafts` | `false` | with claim pull_requests, claim drafts too |

Binding `access`:

| Field | Default | Meaning |
| --- | --- | --- |
| `repos` |  | Required. the repositories this binding's runs may use, and no others, each {"repo": "owner/name", "operations": [...]} with the GitHub operations (or @toolsets) allowed there, which the binding must have too; github.git.read lets git fetch and github.git.credential push; "workflows": [...] are what github.workflow.run may start there, in place of the entry's |

### Human (`human`)

Lets an agent ask a person a question, or ask approval for a call or a start, parks its Work until they answer, and announces each request so the people who decide can be told. Registers: extension, route.

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `responders` | `["operator:local"]` | who may answer, each kind:id or a bare kind |
| `surfaces` |  | does nothing, and can be removed: its only value is ["tui"], and a question is shown wherever it can be answered |
| `gates` |  | [{"operations": ["github.pr.create"]}]: what needs approval. operations to run, which for_bindings and input narrow and valid_for approves for a while; or Work to start, by kinds or bindings. Who answers, and by when: responders, timeout (default 24h), escalate {responders, timeout}. How the request reads: label, fields, confirm |

### Introspection (`introspection`)

Lets agents report defects in Open Conduit and log corrections and problems, and runs the daily sweep, triage and fixes that act on them. Registers: extension, route.

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `notes` |  |  |
| `sweep` |  | {cron, time_zone, rules, guide, land, remote} |
| `triage` |  | {cron, time_zone, file_issues, land, remote} |
| `host_watch` |  | {interval_seconds, load, memory, disk, disks} |
| `telemetry` |  | write telemetry events (and send them to PostHog entries) |

Route `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `work` | `report` | One of report, sweep, triage, fix. |

### Jira (`jira`)

Works Jira issues: ingests issues and comments, gives each claimed issue Work, and projects its state back to Jira. Registers: connection, extension, route.
Set up with `open-conduit init jira`.

Connection `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `base_url` |  | Required. https://acme.atlassian.net |
| `auth` | `basic` | basic: email + API token (Cloud); bearer: a personal access token One of basic, bearer. |
| `email` |  | for basic auth |
| `agent_account` |  | a user whose comments always count as an agent's |

Connection `secret_refs`:

| Field | Default | Meaning |
| --- | --- | --- |
| `token` |  | Required. API token or personal access token |

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `namespace` |  | Required. stable source identity and correlation-key source |
| `scope` |  | the containing scope's id, which it is when left out |
| `labels` |  | claimed, help, review, done, skip[], require[] (defaults agent-in-progress, agent-needs-help, ready-for-review, might-be-done; skip backlog, human, milestone) |
| `admit` | `atlassian` | {"authors": ["atlassian", …]}: whose issues start Work and whose comments its agent hears, of atlassian, customer, app, or "*" for anyone; atlassian is required |
| `transitions` |  | workflow status per state: claimed, building, review, help, done, finished (missing leaves it alone) |
| `closed_horizon_hours` | `168` | how long closed issues stay observed |
| `reconcile_seconds` |  | this entry's reconcile interval, up to closed_horizon_hours (default settings.reconcile_seconds); longer means a lost delivery stays lost longer |
| `projection` |  | disabled, verify_seconds (default 900), dry_run |
| `failure_comment` |  | the comment left when an agent failed and won't try again: {"text": "…"} for your own words, {"reasons": {"auth": "…"}} for others by the failure's reason, {"disabled": true} for none. reasons' secret_unavailable and person_budget, and disabled, also cover the comments that say it waits for a missing secret or its person's budget |
| `webhook_secret` |  | names a selected scope secret that verifies deliveries |
| `manage_webhook` |  | create or re-point the service webhook at the listener's public URL (needs admin) |
| `projects` |  | Required. project keys (PROJ) |
| `jql` |  | ANDed with the project and open filter; it decides which issues start Work however they arrive, by scan or by webhook |
| `fields` |  | extra field ids routes match on (customfield_10010) |

Route `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `match` |  | attribute -> values the route claims (labels, status, title, project, issuetype, priority, assignee, parent, components, fixversions and what the entry's fields lists); one entry per scope for multi-scope routing |

### Linear (`linear`)

Works Linear issues: ingests issues and comments, gives each claimed issue Work, and projects its state back to Linear. Registers: connection, extension, route.
Set up with `open-conduit init linear`.

Connection `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `api_url` | `https://api.linear.app/graphql` |  |
| `agent_account` |  | a user whose comments always count as an agent's |

Connection `secret_refs`:

| Field | Default | Meaning |
| --- | --- | --- |
| `token` |  | Required. a personal API key, or an OAuth token (lin_oauth_…) |

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `namespace` |  | Required. stable source identity and correlation-key source |
| `scope` |  | the containing scope's id, which it is when left out |
| `labels` |  | claimed, help, review, done, skip[], require[] (defaults agent-in-progress, agent-needs-help, ready-for-review, might-be-done; skip backlog, human, milestone) |
| `admit` | `member` | {"authors": ["member", …]}: whose issues start Work and whose comments its agent hears, of member, guest, external, app, or "*" for anyone; member is required |
| `transitions` |  | workflow status per state: claimed, building, review, help, done, finished (missing leaves it alone) |
| `closed_horizon_hours` | `168` | how long closed issues stay observed |
| `reconcile_seconds` |  | this entry's reconcile interval, up to closed_horizon_hours (default settings.reconcile_seconds); longer means a lost delivery stays lost longer |
| `projection` |  | disabled, verify_seconds (default 900), dry_run |
| `failure_comment` |  | the comment left when an agent failed and won't try again: {"text": "…"} for your own words, {"reasons": {"auth": "…"}} for others by the failure's reason, {"disabled": true} for none. reasons' secret_unavailable and person_budget, and disabled, also cover the comments that say it waits for a missing secret or its person's budget |
| `webhook_secret` |  | names a selected scope secret that verifies deliveries |
| `manage_webhook` |  | create or re-point the service webhook at the listener's public URL (needs admin) |
| `teams` |  | Required. team keys (ENG) |
| `states` | `unstarted, started` | state types or names issues are claimed from; others wait |

Route `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `match` |  | attribute -> values the route claims (labels, status, title, creator, team, project, statetype, priority, estimate, cycle, assignee, parent); one entry per scope for multi-scope routing |

### MCP bridge (`mcp`)

Bridges the tools an operator lists from MCP servers into toolbelt operations.

### MCP bridge (mcp-event) (`mcp-event`)

Bridges the tools an operator lists from MCP servers into toolbelt operations. Registers: route.

Route `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `entries` |  | the entries whose standing subscriptions the route takes (every one of the scope's when empty) |
| `events` |  | the events the route takes, as the server names them (every one when empty) |

### MCP bridge (mcp-http) (`mcp-http`)

Bridges the tools an operator lists from MCP servers into toolbelt operations. Registers: extension.

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `url` |  | Required. The server's streamable HTTP endpoint (https). |
| `headers` |  | Headers sent with every request. |
| `secret_headers` |  | Headers set from the entry's secrets: header to secret name. |
| `bearer_secret` |  | A secret the entry selects, sent as the bearer token. |
| `oauth_secret` |  | In place of bearer_secret, a secret the entry selects that holds a person's OAuth sign-in to the server (open-conduit extension sign-in), which the bridge keeps renewed. |
| `timeout_seconds` | `60` | How long one call, or the server's start, may take. |
| `tools` |  | The tools taken from the server, each with name, its description and input_schema exactly as the server lists them, and optionally operation, summary, toolset (default tools), retry_safe (default false) and task (default false: true lets a server that offers MCP tasks run a call as a task, and gives the tool the wait operation <operation>_wait for its result). An entry lists tools, events or both. |
| `events` |  | The event types taken from the server (MCP 2026-07-28 with the events extension), each with name, its description, input_schema and payload_schema exactly as events/list gives them, and optionally operation (default the name with dots as underscores), summary, toolset (default events) and delivery (webhook, poll or both, the default). Each becomes the wait operation <operation>_wait. |
| `subscriptions` |  | Standing subscriptions, [{"event": "email.received", "arguments": {}, "correlation_key": "/thread_id"}]: each names one of the entry's events, with arguments checked against its input schema and an optional JSON pointer into an occurrence's data naming the Work it joins. An mcp-event route turns them into Work. |

### MCP bridge (mcp-stdio) (`mcp-stdio`)

Bridges the tools an operator lists from MCP servers into toolbelt operations. Registers: extension.

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `command` |  | Required. The server's argv, run in the entry's sandbox. |
| `env` |  | Variables the server sees, besides PATH, HOME and LANG. |
| `secret_env` |  | Variables set from the entry's secrets: variable to secret name. |
| `timeout_seconds` | `60` | How long one call, or the server's start, may take. |
| `tools` |  | The tools taken from the server, each with name, its description and input_schema exactly as the server lists them, and optionally operation, summary, toolset (default tools), retry_safe (default false) and task (default false: true lets a server that offers MCP tasks run a call as a task, and gives the tool the wait operation <operation>_wait for its result). An entry lists tools, events or both. |
| `events` |  | The event types taken from the server (MCP 2026-07-28 with the events extension), each with name, its description, input_schema and payload_schema exactly as events/list gives them, and optionally operation (default the name with dots as underscores), summary, toolset (default events) and delivery (webhook, poll or both, the default). Each becomes the wait operation <operation>_wait. |
| `subscriptions` |  | Standing subscriptions, [{"event": "email.received", "arguments": {}, "correlation_key": "/thread_id"}]: each names one of the entry's events, with arguments checked against its input schema and an optional JSON pointer into an occurrence's data naming the Work it joins. An mcp-event route turns them into Work. |

### ngrok tunnel (`ngrok`)

Exposes the webhook listener at a public URL through ngrok. Registers: tunnel.

Tunnel `config` (`settings.webhooks.tunnel.config`):

| Field | Default | Meaning |
| --- | --- | --- |
| `domain` |  | a reserved ngrok domain, for a stable URL (a random one without it) |
| `binary` | `ngrok` | the ngrok executable |

### Observe (`observe`)

Lets an agent watching an outside source record each item it sees, so a thread becomes Work and its later items join it. Registers: extension, route.

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `sources` |  | Required. [{"name": "slack-help", "reporters": ["watcher"]}]: each source and the bindings that may report for it |

Route `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `source` |  | Required. the source whose threads the route takes |

### OpenID Connect (`oidc`)

Verifies the signed tokens an OpenID Connect identity provider issues, so the company's directory decides who can reach the management API. Registers: verifier.

### OpenTelemetry (OTLP) (`otlp`)

Sends the daemon's metrics (lifecycle, capacity, backlog, reconcile lag, loop timings), and its trace spans (one for each lifecycle transition) when an entry asks, to an OpenTelemetry collector over OTLP/HTTP. Registers: extension.

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `endpoint` |  | the collector's OTLP/HTTP base URL, such as https://collector:4318 (/v1/metrics, and /v1/traces when spans are on, are added when it has no path; with a path it is the metrics URL, and spans go to its /v1/traces); empty takes OTEL_EXPORTER_OTLP_METRICS_ENDPOINT, OTEL_EXPORTER_OTLP_TRACES_ENDPOINT or OTEL_EXPORTER_OTLP_ENDPOINT from the package's pass_env, else http://localhost:4318 |
| `traces` | `false` | also send the daemon's trace spans, one for each lifecycle transition, which carry every scope's identifiers; traces_endpoint or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT in pass_env turns them on too |
| `traces_endpoint` |  | the whole URL spans go to, when it isn't the one endpoint gives (/v1/traces is added when it has no path); setting it sends spans |
| `headers` |  | {"Authorization": "otlp-token"}: headers sent with each export, each value the name of one of the entry's secret_names |
| `insecure` | `false` | allow a plain http:// endpoint other than a loopback one, whether from endpoint or the environment |

### PostHog (`posthog`)

Sends an agent_turn event per finished execution, the lifecycle records an entry selects and the host's telemetry events to PostHog. Registers: connection, extension.

Connection `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `host` | `https://us.i.posthog.com` | ingestion host One of https://us.i.posthog.com, https://eu.i.posthog.com. |
| `distinct_id` | `open-conduit@<hostname>` |  |

Connection `secret_refs`:

| Field | Default | Meaning |
| --- | --- | --- |
| `token` |  | Required. the project API key (phc_…) |

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `turns` | `true` | agent_turn events of the entry's scope |
| `telemetry_events` | `true` | forward introspection telemetry events |
| `records` |  | lifecycle records of the entry's scope to send, each as an event named after it: names, families such as "execution.*", or "*" |

### Scheduled jobs (`schedule`)

Runs jobs on a timetable, on a webhook or on code-host events, each as its own standing Work, and announces each finished run. Registers: extension, route.

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `namespace` |  | Required. stable source identity and correlation-key source |
| `scope` |  | the containing scope's id, which it is when left out |
| `webhook_secret` |  | names a selected scope secret that verifies webhook triggers |
| `jobs` |  | Required. name, prompt (what an agent is told to do), every_minutes \| at \| cron, time_zone (of at and cron, UTC by default), on {events, branches, paths, conclusions, webhook} |

Route `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `jobs` |  | job names the route takes |
| `triggers` |  | trigger kinds |

### setup (`setup`)

The web setup assistant: a Claude Code session that looks at this machine and proposes config for the operator to approve and apply. Registers: extension, route.
Set up with `open-conduit init setup`.

### Shell (`shell`)

Runs a binding's shell command as a Work's execution, with the os toolbelt CLI on its PATH. Registers: executor.

Binding `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `command` |  | a shell command |
| `argv` |  | or an argument vector |
| `dir` |  |  |
| `env` |  |  |
| `secret_env` |  |  |
| `timeout_seconds` |  |  |

### Slack (`slack`)

Works support conversations in Slack channels over Socket Mode or the Events API, each thread its own Work. Registers: connection, extension, route.
Set up with `open-conduit init slack`.

Connection `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `api_url` | `https://slack.com/api` |  |

Connection `secret_refs`:

| Field | Default | Meaning |
| --- | --- | --- |
| `bot_token` |  | Required. xoxb-… |
| `app_token` |  | xapp-… for Socket Mode |
| `signing_secret` |  | verifies the connection's Events API and interactivity Request URLs (POST /slack/<connection>, POST /slack/<connection>/interactivity) for its receiver http entries |

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `namespace` |  | Required. stable source identity and correlation-key source |
| `scope` |  | the containing scope's id, which it is when left out |
| `team` |  | Required. the ID of the workspace the app is installed in (T…) |
| `channels` |  | 1-100 channel IDs to observe; none needs direct_messages |
| `admit` | `member` | {"authors": ["member", "external"]}: whose messages start conversations and are heard in them. member is anyone of the workspace the entry is installed in, and is required; external is someone of another workspace, in a shared channel or a direct message; "*" is everyone |
| `direct_messages` |  | {"users": ["U…"]} or {"anyone": true}: a direct message with the app starts Work, from those people only; anyone is anyone of the workspace the entry is installed in |
| `start` | `all` | what starts a conversation in a channel: all is any person's top-level message, mention only a message that mentions the app, which needs bot_user_id. A route can set its own for its channels; neither applies to direct messages One of all, mention. |
| `bot_user_id` |  | the app's bot user (U…), which a mention is of; needed for start mention, and to open a thread again once its conversation has ended |
| `start_window_hours` | `24` | how old a message may be when it is first received and still start a conversation, up to history_hours |
| `claim_from` | `registration` | registration (threads begun since this daemon first registered the channel), all, or an RFC 3339 time |
| `earlier_daemon_stopped_at` |  | when an earlier daemon that ran the app stopped for good with its state lost, as an RFC 3339 time: a message written after it may claim a thread that daemon replied in, as claim_from allows. Never set it while that daemon may still run, or both answer |
| `history_hours` | `336` | how far back a reconcile reads, up to 2160 |
| `refresh_minutes` | `60` | how long an unchanged thread isn't read again, and so how late a reconcile may see an edited reply, 1-1440 |
| `reconcile_seconds` |  | this entry's reconcile interval, up to history_hours (default settings.reconcile_seconds); longer means a lost delivery stays lost longer |
| `history_page_size` | `200` | messages per history or replies call, 1-200; 15 for a commercially distributed non-Marketplace app |
| `receiver` | `socket` | how messages and button presses arrive: Socket Mode, the HTTP Request URLs, or neither (reconcile only, and no buttons: a prompt is answered by a reply in its thread) One of socket, http, none. |
| `signing_secret` |  | names a selected scope secret that verifies the entry's own routes (POST /slack/<scope>/<entry> and its /interactivity); without it, receiver http takes the connection's |
| `projection` |  | {"disabled", "dry_run", "format": "markdown" (default, text read as standard markdown) or "mrkdwn" (Slack's own syntax)} |
| `post` |  | [{"binding": "nightly", "channels": ["C…"], "follow_up": {"grants": ["…"]}}]: the bindings whose agent may post a new message (slack.post), and the entry's channels each may post in; with follow_up, a reply to the post once its Work has finished starts new Work on that binding, with only the grants named |
| `progress` |  | {"enabled": true, "after_seconds": 60, "stop": ["slack:U…"], "titles": {"done": "…"}}: a reaction on each person's message that follows its run, and one live progress message in the thread for a run that hands off work, waits on something or goes on for after_seconds (default 60; 0 for every run at once), with a Stop button for those listed; titles sets your own words by state |
| `identities` |  | a binding's own name and icon: [{binding, username, icon_emoji or icon_url}] |
| `request_messages` |  | {"enabled": true}: a direct message to each Slack person a request names as a responder, with its buttons, changed to the result once it settles |
| `uploads` |  | turns slack.upload on: {max_bytes (default and at most 1 GiB, what Slack takes), media_types: ["image/png", "image/*" or "*/*"]}, checked before anything is sent |
| `feedback` |  | {"enabled": true, "bindings": ["…"]}: thumbs up and down below replies, of the bindings listed or of every binding |
| `failure_replies` |  | {"enabled": true, "text": "…", "reasons": {"auth": "…"}}: one reply in the thread for a person's message whose run failed and isn't retried within a minute, by the failure's reason, else text; or waits, by usage_limit, secret_unavailable, provider_unavailable (an outage), person_budget (told even without this) or a runner's refusal code. {resets_at} is when that ends, in the reader's time zone |
| `child_requests` | `false` | true shows the requests of a conversation's child Work (an approval, a question) in its thread, with buttons when a Slack person may answer |

Route `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `channels` |  | the channel IDs the route takes, each one an entry of the scope watches; without channels or direct_messages it takes everything its entries do |
| `direct_messages` | `false` | true takes direct messages with the app, besides any channels listed |
| `start` |  | all or mention: what starts a conversation in the channels the route takes, in place of the entry's start. The first route that takes a channel decides, so a later one never starts what it refused One of all, mention. |
| `users` |  | the only Slack user IDs (U… or W…) whose messages start a conversation on the route, where anyone the entry admits does without it; anyone else's goes on to the next route. It lets in nobody the entry doesn't, and anyone the entry admits is heard in a conversation that is open |

### Amazon SNS (`sns`)

CloudWatch alarms from an SNS topic as Work, one for each alarm, with a playbook that files them as issues. Registers: extension, route.
Set up with `open-conduit init sns`.

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `scope` |  | the containing scope's id, which it is when left out |
| `webhook_secret` |  | Required. names a selected scope secret, any long random value, that the token in the entry's URL is derived from; rotating it revokes the URL |

Route `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `triggers` | `["alarm"]` | what opens Work: alarm (a CloudWatch alarm going into ALARM) and message (any other notification, such as a budget's) |

### srt sandbox (`srt`)

Runs a sandboxed binding's launches under Anthropic's sandbox runtime (srt), with the operator's filesystem and network policy. Registers: sandbox.

### Webhook listener (`tunnel`)

Exposes the webhook listener through a tunnel a package provides, or at a public URL that already reaches it (settings.webhooks; serve's --webhook-addr, --tunnel, --tunnel-config and --public-url override it for one run). Registers: serve.

Binding `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `addr` |  | Required. the listener, for example 127.0.0.1:8787 |
| `tunnel` |  | an object: provider, a tunnel type a package provides, and config, that package's tunnel config (its fields are under the package); provided here: cloudflared, ngrok |
| `public_url` |  | a URL that already reaches the listener (no tunnel) |

### Webhook (`webhook`)

Signed webhooks where each delivery is Work of its own, deduplicated by a delivery key and threaded by a correlation key. Registers: extension, route.

Extension entry `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `scope` |  | the containing scope's id, which it is when left out |
| `webhook_secret` |  | Required. names a selected scope secret the hooks' URL tokens are derived from; rotating it revokes every hook's URL |
| `hooks` |  | Required. [{"name": "tickets", "correlation_key": "body:/ticket/id"}]: each hook. Optional: delivery_key and correlation_key (header:<name> or body:<JSON pointer>), fan_out (targets), version (signed into its URL) and the sender's signature {secret, header, prefix, algorithm (hmac-sha256, -sha1 or -sha512), encoding (hex or base64), signed (default {body}), timestamp, tolerance_seconds (default 300)} |

Route `config`:

| Field | Default | Meaning |
| --- | --- | --- |
| `hooks` |  | the hooks the route takes (every hook of the scope's webhook entries when empty) |
| `targets` |  | the fan-out targets the route takes (every target when empty) |
