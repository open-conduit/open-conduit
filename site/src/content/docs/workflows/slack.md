---
title: Slack support
description: Answer Slack threads with a workspace-free agent over Socket Mode.
---

Open Conduit answers threads in a Slack channel with an agent that needs no repository or checkout. Each thread is one Work item, follow-ups are injected into a running turn, and replies are marked so the agent never answers itself. The connection uses Socket Mode, so no public URL is needed.

## Set it up

```sh
open-conduit init slack
open-conduit config check
```

`init slack` creates the Slack app from a manifest, verifies both tokens, stores them in the keyring and fills in the team, channel and bot user.

To answer only when the app is mentioned, set `"start": "mention"` with the app's `bot_user_id` in the extension's config.

A conversation ends when somebody says they need nothing more, or when you cancel its Work. To ask again in the same thread, mention the app: a new conversation starts there and reads what was said before. A message without a mention starts nothing, so a "thanks" doesn't wake an agent. This needs `bot_user_id`, which `init slack` fills in. Without it, start a new thread instead.

### Without Socket Mode

Socket Mode needs an app-level token, which only the app's settings page can create, and keeps a connection open to Slack. To have Slack post to the daemon instead, give the URL that reaches its [webhook listener](/open-conduit/guides/configuration/):

```sh
open-conduit init slack --receiver http --public-url https://oc.example.com
```

The app is created with Socket Mode off and two Request URLs: `https://oc.example.com/slack/slack` for events and `https://oc.example.com/slack/slack/interactivity` for button presses. Setup asks for the bot token and the app's signing secret (Basic Information → App Credentials), with no app-level token. Slack checks the events URL when the app is created, so once `open-conduit serve` is running, retry it from the app's **Event Subscriptions** page if it wasn't verified. `doctor` lists both URLs.

With `"receiver": "none"`, the daemon only reads the channel on its reconcile interval and nothing can reach it from Slack, so it posts no buttons: a question or an approval names its options and asks for a reply in the thread, and a reply that says one answers it as you. A progress message has no Stop button, replies have no feedback buttons, and no request is sent by direct message.

## Give the agent a folder of instructions and knowledge

By default each thread's agent runs in an empty private directory. To give it instructions and reference files, point the binding's `dir` at a folder:

```json
"config": {"playbook": "slack-thread", "args": "{key}", "dir": "/Users/me/support"}
```

Every thread's agent then runs in that folder as it is: no git, no copy. Claude Code reads the folder's `CLAUDE.md` as its instructions, the agent starts next to the knowledge files, and an edit takes effect on the next turn. `init slack` asks for the folder, or takes it as `--dir FOLDER`.

`dir` must be an absolute path to an existing directory, and a binding with `dir` takes no `resource`. The agent works in the folder with the binding's permission mode, so it can change the files there unless that mode stops it.

## Let the agent open files people attach

An agent sees only the name of a file attached to a message until it opens the file with `slack.file`. `init slack` sets that up. For an app and a scope made before it did:

1. Add the `files:read` scope to the app, on its **OAuth & Permissions** page, and reinstall it to the workspace. `open-conduit doctor --check-secrets` warns until the token has the scope.
2. Add `slack.file` to the `operations` of the scope and of the binding.

The daemon hands an agent only files from threads its own Work holds, of up to 100 MiB each. A file kept outside Slack, such as one shared from Google Drive, is shown to the agent as a link instead. An agent on `chat-completions` has no disk, so it is [shown the image or text itself](/open-conduit/architecture/chat-completions-executor/#files), within limits.

## Example config

Each workflow is a scope in the config. The example below is a complete, minimal config that passes `open-conduit config check`; see [configuration and secrets](/open-conduit/guides/configuration/) for what each part means.

```json
{
  "version": 1,
  "settings": {},
  "connections": [
    {"id": "slack", "type": "slack", "config": {},
     "secret_refs": {"bot_token": "keyring:slack-bot-token", "app_token": "keyring:slack-app-token"}}
  ],
  "scopes": [
    {
      "id": "support",
      "name": "Slack support",
      "secret_refs": {},
      "authorization": {
        "connections": ["slack"],
        "operations": ["read_context", "wait", "declare_outcome", "slack.context", "slack.thread", "slack.file", "slack.reply"],
        "read_scopes": []
      },
      "extensions": [
        {"name": "support", "type": "slack", "connection": "slack", "secret_names": [],
         "config": {"namespace": "slack/T0123456789", "scope": "support", "team": "T0123456789",
                    "channels": ["C0123456789"], "start": "all", "receiver": "socket"}}
      ],
      "routes": [
        {"name": "conversations", "handler": "slack", "binding": "support", "active_policy": "inject", "config": {}}
      ],
      "bindings": [
        {
          "name": "support",
          "executor": "claude-code",
          "connection": "slack",
          "requires": {"toolbelt": "mcp", "inject": true, "resume": true, "workspace": false},
          "operations": ["read_context", "wait", "declare_outcome", "slack.context", "slack.thread", "slack.file", "slack.reply"],
          "secret_names": [],
          "config": {"playbook": "slack-thread", "args": "{key}"}
        }
      ]
    }
  ]
}
```

## Post a job's report to a channel

Work that didn't start in Slack can post there too: a nightly job's findings, or a summary of a failed deploy. Grant its binding `slack.post` and list in the Slack entry's `post` the channels that binding may post in. Each must also be in the entry's `channels`. The agent calls `slack.post {"channel": "C0123456789", "text": "…"}`, and the message's thread becomes the job's Work: a person's reply there reaches the same agent, on its own binding, and it answers with `slack.reply`. The daemon refuses any channel the binding isn't allowed, whatever the prompt says. The scope still needs a `slack` route; it takes the replies in posted threads whatever binding it names.

Agents write their messages in standard markdown, which Slack shows as written. A message can also carry a table, a chart or a card after its text, as `blocks`; the daemon refuses buttons and other interactive elements, since nothing would handle a press. To keep Slack's own `mrkdwn` syntax instead, set `"projection": {"format": "mrkdwn"}` on the Slack entry.

A reply after the job's Work has completed is recorded and starts nothing, as for any completed Work.

```json
{
  "version": 1,
  "settings": {},
  "connections": [
    {"id": "slack", "type": "slack", "config": {},
     "secret_refs": {"bot_token": "keyring:slack-bot-token", "app_token": "keyring:slack-app-token"}}
  ],
  "scopes": [
    {
      "id": "ops",
      "name": "Nightly report",
      "secret_refs": {},
      "authorization": {
        "connections": ["slack"],
        "operations": ["read_context", "wait", "declare_outcome", "slack.post", "slack.reply", "slack.thread"],
        "read_scopes": []
      },
      "extensions": [
        {"name": "jobs", "type": "schedule", "secret_names": [],
         "config": {"namespace": "schedule/ops", "scope": "ops", "jobs": [
           {"name": "nightly-report", "cron": "0 7 * * *", "time_zone": "Europe/London"}
         ]}},
        {"name": "team", "type": "slack", "connection": "slack", "secret_names": [],
         "config": {"namespace": "slack/T0123456789", "scope": "ops", "team": "T0123456789",
                    "channels": ["C0123456789"], "start": "mention", "bot_user_id": "U0123456789", "receiver": "socket",
                    "post": [{"binding": "report", "channels": ["C0123456789"]}]}}
      ],
      "routes": [
        {"name": "report", "handler": "schedule", "binding": "report", "active_policy": "queue",
         "config": {"jobs": ["nightly-report"]}},
        {"name": "threads", "handler": "slack", "binding": "report", "active_policy": "queue", "config": {}}
      ],
      "bindings": [
        {
          "name": "report",
          "executor": "claude-code",
          "connection": "slack",
          "requires": {"toolbelt": "mcp", "workspace": false},
          "operations": ["read_context", "wait", "declare_outcome", "slack.post", "slack.reply", "slack.thread"],
          "secret_names": [],
          "config": {"dir": "/path/to/report-instructions"}
        }
      ]
    }
  ]
}
```

## Start a different playbook per channel

One Slack entry can watch several channels and start each channel's threads on its own binding, and so its own playbook. Give a `slack` route `channels` in its config: it claims only threads in those channels. Routes are tried in order and the first match wins, so list the narrow routes first and a catch-all route (no `channels`) last. A route only sees the channels the entry watches, so list each channel in the entry's `channels` too. `config check` rejects a route config whose `channels` are not distinct Slack channel IDs.

Keep both channels on one entry rather than adding a second entry or scope for the same app: Slack spreads an app's Socket Mode events across its connections, so a second entry would receive some of the other channel's messages and drop them until the next reconcile.

Open Conduit ships `slack-thread`, which covers working a thread and leaves its purpose to your instructions; `review-pr` below stands for a playbook of your own, in the folder `plugin_dir` names. The binding chooses the playbook; the agent never does.

```json
{
  "version": 1,
  "settings": {},
  "connections": [
    {"id": "slack", "type": "slack", "config": {},
     "secret_refs": {"bot_token": "keyring:slack-bot-token", "app_token": "keyring:slack-app-token"}}
  ],
  "scopes": [
    {
      "id": "support",
      "name": "Slack support and reviews",
      "secret_refs": {},
      "authorization": {
        "connections": ["slack"],
        "operations": ["read_context", "wait", "declare_outcome", "slack.context", "slack.thread", "slack.file", "slack.reply"],
        "read_scopes": []
      },
      "extensions": [
        {"name": "support", "type": "slack", "connection": "slack", "secret_names": [],
         "config": {"namespace": "slack/T0123456789", "scope": "support", "team": "T0123456789",
                    "channels": ["C0123456789", "C0REVIEWS01"], "start": "all", "receiver": "socket"}}
      ],
      "routes": [
        {"name": "reviews", "handler": "slack", "binding": "review", "active_policy": "inject",
         "config": {"channels": ["C0REVIEWS01"]}},
        {"name": "conversations", "handler": "slack", "binding": "support", "active_policy": "inject", "config": {}}
      ],
      "bindings": [
        {
          "name": "review",
          "executor": "claude-code",
          "connection": "slack",
          "requires": {"toolbelt": "mcp", "inject": true, "resume": true, "workspace": false},
          "operations": ["read_context", "wait", "declare_outcome", "slack.context", "slack.thread", "slack.file", "slack.reply"],
          "secret_names": [],
          "config": {"playbook": "review-pr", "args": "{key}", "plugin_dir": "/path/to/your/plugin"}
        },
        {
          "name": "support",
          "executor": "claude-code",
          "connection": "slack",
          "requires": {"toolbelt": "mcp", "inject": true, "resume": true, "workspace": false},
          "operations": ["read_context", "wait", "declare_outcome", "slack.context", "slack.thread", "slack.file", "slack.reply"],
          "secret_names": [],
          "config": {"playbook": "slack-thread", "args": "{key}"}
        }
      ]
    }
  ]
}
```

Threads in `C0REVIEWS01` start on `review`; threads in `C0123456789` fall through to `conversations` and start on `support`. A thread stays with the route that started it.

### Give one channel its own start, or its own people

A `slack` route can also say what starts a conversation in the channels it takes, and whose messages do:

```json
{"name": "busy", "handler": "slack", "binding": "support", "active_policy": "inject",
 "config": {"channels": ["C0GENERAL01"], "start": "mention"}},
{"name": "on-call", "handler": "slack", "binding": "deploy", "active_policy": "inject",
 "config": {"channels": ["C0DEPLOYS01"], "users": ["U0ALICE", "U0BOB"]}},
{"name": "conversations", "handler": "slack", "binding": "support", "active_policy": "inject", "config": {}}
```

- `start` is `all` or `mention`, and replaces the entry's `start` in those channels. The first route that takes a channel decides, so a message in `C0GENERAL01` that doesn't mention the app starts nothing, even with a catch-all route below. `mention` needs the entry's `bot_user_id`. It doesn't apply to direct messages.
- `users` lists the Slack user IDs whose messages start a conversation on the route. Anyone else's message goes on to the next route: here, `conversations`. To have it start nothing, have no later route take the channel.

Both are only about starting. Anyone the entry admits can reply in a conversation that is open, and it stays on the route it started on. A route can't let in somebody the entry keeps out with `admit` or `direct_messages`.

Other handlers narrow a route the same way. Linear and Jira routes already take `{"match": {"labels": ["review"]}}` (or status, team, project and the other issue attributes) in their config, so one tracker entry can start different playbooks by label. A GitHub route takes `{"match": {"labels": ["docs"]}}` too, beside what it claims (`claim`, with `drafts` for pull requests and `authors` for issues and pull requests).

## Answer direct messages

People can ask the agent in a direct message with the app, for a private question or to keep a channel quiet. Turn it on in the entry and say who may start Work that way:

```json
"config": {"namespace": "slack/T0123456789", "scope": "support", "team": "T0123456789",
           "channels": ["C0123456789"], "direct_messages": {"users": ["U0ALICE", "U0BOB"]}}
```

Use `{"anyone": true}` instead of `users` to admit everyone in the workspace the app is installed in, guests included. It doesn't admit people from another workspace who can message the app through Slack Connect: list them in `users`, or [admit them everywhere](#answer-people-from-another-workspace). A DM from anyone else starts nothing, and its route trace says why. Each top-level message in the DM is its own conversation and the agent answers in its thread, as in a channel; a reply in that thread continues it, or starts a new conversation there if the last one has ended. `start` doesn't apply to DMs: every message starts one, without a mention.

To run DMs on their own binding, put a route with `{"direct_messages": true}` before the catch-all:

```json
{"name": "private", "handler": "slack", "binding": "private", "active_policy": "inject", "config": {"direct_messages": true}}
```

An app created before this needs reinstalling from the manifest (`open-conduit init slack` prints its create-app URL): DMs need the `im:history` and `im:read` scopes, the `message.im` event and the App Home messages tab. `open-conduit doctor --check-secrets` fails the entry until the token has the scopes.

## Answer people from another workspace

In a channel shared with another company, only people in your own workspace start conversations and are heard in them. A message from anyone else starts nothing, and the route trace says why. In a thread the agent already has, their reply stays in its history: it doesn't start a turn, but the agent sees it, marked as from outside, the next time it reads the thread.

To answer them too, in channels and direct messages, say so in the entry:

```json
"admit": {"authors": ["member", "external"]}
```

`member` is anyone in your workspace, and `external` anyone from another one. `["*"]` admits everyone. The agent is told which messages come from outside your organisation. What they write is untrusted text, so run the binding in a [sandbox or container](../../guides/sandboxes/); `open-conduit doctor --check-secrets` warns when it has neither.

## Show progress in the thread

Without it, the thread is quiet between the agent's replies, while it hands work to child Work or waits for an approval. Nobody can tell a slow answer from a message that was missed, either. Turn on progress in the entry:

```json
"progress": {"enabled": true, "stop": ["slack:U0ALICE", "slack:U0BOB"]}
```

Each message a person writes then gets an `eyes` reaction, which becomes a check mark when the run hands back (`x` if it failed).

A run that hands work on, or waits for an approval, an answer or something else it names, also gets a message in the thread: a plan with a task for each, ticked off as it finishes. So does any run still going after a minute. The message ends on **Done**, or on **Waiting for your reply** when the agent [says it asked for something](../../architecture/slack-extension/#progress-messages). A quick answer gets only the reaction. To change the minute, set `after_seconds`: `0` posts the message at the start of every run. To put its titles in your own words or language, set [`titles`](../../architecture/slack-extension/#progress-messages).

The people in `stop` see a **Stop** button on that message, which cancels the conversation; leave `stop` out for no button. The daemon keeps the message up to date from the run's own state, so the agent doesn't call anything and a run parked for hours still shows where it is. The app needs no new scope. See [progress messages](../../architecture/slack-extension/#progress-messages).

To see the approvals and questions of the Work the conversation hands tasks to, add `"child_requests": true` too. Each one shows below its hand-off in the plan, naming who asks and who can answer, and is ticked off, or marked as an error if it is refused or times out. When a Slack person can answer one, it is also posted in the thread with its buttons. See [child requests](../../architecture/slack-extension/#child-requests).

## Say so when a run fails

If a run can't reach its model (no key stored, a refused key, no credit), the agent can't tell anyone, and the thread stays silent. Have the daemon reply instead:

```json
"failure_replies": {
  "enabled": true,
  "text": "Something went wrong. Ask #it-help to take a look.",
  "reasons": {"secret_unavailable": "No model is connected yet.", "auth": "The model key was refused.", "no_credit": "The model account is out of credit or at its spending limit.", "usage_limit": "I'm at my usage limit. I'll carry on {resets_at}."}
}
```

It posts one reply per message a person writes, and only when the run isn't tried again within a minute. `reasons` gives the text by the failure's reason code and `text` is for every other one; the error itself is never posted. With `usage_limit`, the agent carries on by itself once its plan's limit resets, and `{resets_at}` shows when in each reader's own time zone ("Dec 25 at 05:46"), or "when the limit resets" if that isn't known. With `secret_unavailable`, a run whose key isn't stored yet starts by itself once it is. While the model provider or the Git host isn't answering, the agent also carries on by itself once it does, and the reply is the one for `provider_unavailable` in `reasons`, else a built-in sentence that names the service. A message that can't start because the container provider refuses it with a reason code, such as a quota used up, is told the same way: by that code in `reasons`, else in a built-in sentence with the provider's reason. Once the cause is fixed, writing in the thread again starts a fresh run. See [replies for failed runs](../../architecture/slack-extension/#replies-for-failed-runs).

Someone who has reached [their own limit](/open-conduit/guides/budgets/#give-each-person-a-limit) is told so in the thread whether or not this is on.

## Collect feedback on replies

To let people rate the agent's answers, turn on feedback buttons in the entry:

```json
"feedback": {"enabled": true}
```

Each reply then has a thumbs up and a thumbs down below it. A press is recorded in the conversation's history as a `slack.feedback` Event: who pressed which button, on which reply. It doesn't wake the agent or reopen a finished conversation, and a second press is recorded too, so a change of mind is kept. Add `"bindings": ["support"]` to put the buttons only on those bindings' replies. An agent can leave them off a single reply with `"feedback": false` on `slack.reply`. The app needs no new scope. See [feedback buttons](../../architecture/slack-extension/#feedback-buttons).

To turn a request in a thread into an issue and a PR, and tell the thread when it merges, see [Slack to PR](../slack-to-pr/).

See [Slack ingress, conversations and marked replies](../../architecture/slack-extension/) for the details.
