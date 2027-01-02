---
title: "Slack ingress, conversations and marked replies"
description: "How Slack threads become Work: the app and its setup, who may start a conversation, how replies are posted once, and what people see in the thread."
---

The Slack extension turns threads into conversations.
A person's message starts a `slack.conversation` Work, an agent replies in the thread, and later messages reach the same Work.
It is a package bundled with the release, built only on the public contracts, and needs no repository or workspace.

[Slack](../../workflows/slack/) walks through setting it up.

## The Slack app

`open-conduit init slack` creates the app from a manifest the extension ships, so the manifest always matches what the extension calls.

| Setting | Value |
| --- | --- |
| Socket Mode | On, or off for an app that receives over HTTP |
| Interactivity | On, for button presses |
| App Home | The messages tab on and writable, for [direct messages](#direct-messages) |
| Bot token scopes | `channels:history`, `groups:history`, `channels:read`, `groups:read`, `chat:write`, `chat:write.customize`, `metadata.message:read`, `reactions:write`, `users:read`, `app_mentions:read`, `files:write`, `files:read`, `im:history`, `im:read` |
| Bot events | `message.channels`, `message.groups`, `message.im`, `app_mention` |
| App-level token | `connections:write`, for Socket Mode only |

**Decision: the manifest requests `metadata.message:read`.**
Each reply carries a hidden marker, which is how a lost reply is found instead of posted twice.
Without the scope the marker may be unreadable, and the search falls back to matching the bot and the exact text, which can confuse two identical replies in one thread.
The scope is read-only and covers only channels the app is in.

`open-conduit doctor --check-secrets` runs `slack-auth`, which checks that the token belongs to the entry's team and bot user and has the manifest's scopes.
A missing scope is reported as `scopes_missing`, with what it costs.
It fails the entry when the entry can't work without it, such as `chat:write`, `files:write` with `uploads` on, or the `im:` scopes with direct messages on.

### Setup: `init slack`

`open-conduit init slack`:

1. opens the page that creates the app from the manifest (`--no-open` prints it, `--name` names the app, and `--via slack-cli` uses the Slack CLI);
2. asks for the bot token and the app-level token, and verifies both before it stores anything;
3. asks which channel to watch, from those the app is in;
4. asks for an optional folder of instructions and knowledge for the agent;
5. stores the tokens in the secret store and writes the connection, a scope with an agent binding, a `slack` route and the entry.

Slack has no API to create an app-level token.
Make one under Basic Information → App-Level Tokens with `connections:write`.

**Without Socket Mode**, use `--receiver http`.
It needs a public `https` URL, from `--public-url` or `settings.webhooks.public_url`, and asks for the app's signing secret instead of an app-level token.
Nothing can check a signing secret but the first signed request.
Slack checks the Request URL when the app is created, before the daemon is up, so retry it from the app's Event Subscriptions page once `serve` runs.

**Without prompts**, pass `--bot-token REF --app-token REF --team T… --channel C…` (`--signing-secret REF` in place of `--app-token` with `--receiver http`).
Nothing is verified then, so run `doctor --check-secrets`.
`--dir`, `--scope`, `--connection` and `--start` set the rest.

## Configuration

The [configuration reference](../../reference/config/#slack-slack) lists the fields.
These need more than a line, or have a default it leaves out:

| Entry field | Meaning |
| --- | --- |
| `start` | `all` (default): a person's top-level message starts a conversation. `mention`: a message starts one only if it mentions the app, whose `bot_user_id` is then required, in a thread no Work owns. Either way, a mention [opens a thread again](#after-a-conversation-ends) once its conversation has ended. A route can [set its own](../../workflows/slack/#give-one-channel-its-own-start-or-its-own-people) for its channels. |
| `start_window_hours` | Default 24. A message starts a conversation only if it was received within this time of being written, so a first reconcile doesn't turn history into Work. |
| `history_hours` | Default 336, at most 2160. How far back reconcile reads. |
| `refresh_minutes` | Default 60. How long an unchanged thread isn't read again, and so how late reconcile may see an edited reply. |
| `post` | Which bindings may [post](#posting-from-other-work), and where: `[{"binding": "nightly", "channels": ["C0123"], "follow_up": {"grants": ["…"]}}]`. Each channel must be one of the entry's `channels`. |
| `progress` | `after_seconds` (default 60, at most 86400) is how long a run with nothing to show goes on before it gets a [progress message](#progress-messages); 0 posts one for every run at once. `stop` lists who may press **Stop**, each as `slack:<user ID>`. |

A route uses the handler `slack`.
Its config may list `channels`, or set `direct_messages: true`, to claim only those, so one entry can serve several bindings.
A route with neither claims everything the entry observes, and one with only `channels` claims no direct messages.

- **Secrets are read when needed**, and again after Slack refuses one, so a rotated token needs no restart.
  A failure never shows the reference or its value.
- **An entry's `channels`, `post`, `admit`, `failure_replies` and `earlier_daemon_stopped_at` change at the apply**, as does an entry that is removed, renamed, moved to another scope or given another `namespace`.
  Any other change to an entry, such as its `start` or its connection, reports `restart_required` until the daemon restarts.
- **A channel taken off the list is left alone from the apply on.**
  Nothing there is read, claimed or posted.
  Work with a thread there isn't ended, but its calls to read or post there are refused as `channel_not_watched`, and a reply its run ends with is dropped.
  If the channel is added back, the Work hears its thread again, and a question still open is asked then.
- **A client can offer channels by name.**
  `GET /v1/scopes/{scope}/extensions/slack/{entry}/choices/channels` lists the public and private channels the entry's bot is in, each with its ID, its name and whether it is private ([HTTP API](../../reference/http-api/#what-a-field-can-name)).
  Slack is asked each time, so a channel the bot has just been invited to is there before the entry's `channels` lists it.
  It needs `view` on the entry's scope, and the bot token stays in the daemon.
  It lists at most 1,000 channels, and says so when there are more.

## Identity and event families

A thread is keyed `channel/<C>/thread/<ts>`, and every top-level message is a thread of its own.

| Family | Meaning |
| --- | --- |
| `slack.message.human` | A person's message, including an edit |
| `slack.message.bot` | Another integration's message |
| `slack.message.agent` | This app's own message |
| `slack.message.deleted` | A deleted message Slack still shows a placeholder for |
| `slack.message.removed` | A message that is gone. Announced only by push, so one missed is lost |
| `slack.thread.opened` | A Work [posted](#posting-from-other-work) and owns the thread |
| `slack.feedback` | A press of a [feedback button](#feedback-buttons) |
| `slack.refused` | Slack [refused a message](#marked-replies) that no agent's call was waiting on, with its error |

No executor can emit the last three, because they give a thread to Work, say who pressed and say what Slack answered.
A new reply never changes its parent's Event.
File names are kept, but file contents are never read.

A conversation's title names who asked, as the workspace shows them, or by user ID when the name can't be read.
The name isn't part of the message's Event, because a rename would make one message look like two.

## Direct messages

With `direct_messages` set, a person can start a conversation by messaging the app.

- **The entry says who may.**
  Either `users` lists them or `anyone` is true, which is anyone in the workspace the entry is installed in.
  Somebody from [another workspace](#people-from-another-workspace) needs listing, or `admit`.
  The check is on the entry, so no route can take a message it refused; a route's `users` only narrows who starts a conversation there.
  The route trace gives the reason for a refusal.
  Slack doesn't say whether a sender is a guest, so list the users if guests matter.
- **Each top-level message is a new conversation**, whatever `start` says.
  A reply in its thread carries it on.
- **The app never opens a conversation**, except for [request messages](#request-messages).
- **Cost.**
  Reconcile reads the direct messages of the people admitted and those live Work owns, so prefer `users` in a large workspace.
  It lists at most 10,000; past that, only push brings a message, unless live Work owns the conversation.

## Push: Socket Mode (default) and the Events API

**Socket Mode** needs no public endpoint.
A message is acknowledged only once it is durably accepted, so Slack sends an unacknowledged one again, up to three times, and reconcile recovers what is still missed.
Doctor's `slack` check says whether the socket is connected.

**The Events API** (`receiver: http`) is served at `POST /slack/<scope>/<entry>` for an entry with its own `signing_secret`, or for the whole connection as below.
The signature, and a timestamp within five minutes of receipt, are checked before the body is parsed.

| Answer | When |
| --- | --- |
| 200 | Every entry the callback is for has durably accepted it |
| 400 | The body is malformed |
| 401 | The signature is wrong or the timestamp is stale |
| 421 | No entry is for the workspace and channel. Slack is told not to retry |
| 422 | The callback is invalid and always would be. Slack is told not to retry |
| 503 | An entry didn't accept it. Slack retries |

### One Request URL for a connection

A Slack app has one Request URL for all its workspaces and channels.
That is `POST /slack/<connection>`, served when the connection names a `signing_secret`, and the entries then need none.

- **A callback goes to every `receiver: http` entry of the connection that watches its channel.**
  If one fails, the rest are still tried, and Slack's retry completes it without repeating the others.
- **A callback for no entry** is answered 421 and counted in the `slack` check.
  Slack turns off an app's events when nearly all deliveries fail for an hour, so a URL that mostly answers 421 means the config and the app's subscriptions disagree.
- **An `http` entry with no signing secret of its own or its connection's** has no route, and doctor warns `receiver_unmounted`.

### Button presses over HTTP

Set the app's interactivity Request URL to the same URL followed by `/interactivity`.
Requests are verified in the same way.

A press is answered at once, because Slack allows three seconds, and acted on afterwards.
With too many in hand it is answered 503, so the person sees it fail and can press again.
A press Slack sends twice acts once.
A press from a workspace or channel no entry observes is ignored and counted in the `slack` check.

### No buttons without a receiver

An entry on `receiver: none` can't receive a press, so it posts no buttons.

- **A prompt asks for a reply instead**, such as "Reply in this thread with **Approve** or **Refuse**".
  A reply that says one of the choices and nothing else answers as its author, and is also delivered to the Work like any message.
- **An ambiguous reply answers nothing.**
  When it could answer more than one prompt open in the thread, its author is told what to write for each, with the prompt's code (**Approve 3f2a**).
- **Stop, feedback buttons and request messages are left out**, and doctor warns `presses_unreceived` if the entry turns them on.

## Reconcile

Reconcile reads each channel's messages within the window, their replies, and then the threads live Work owns that are older.
A conversation that has waited for weeks therefore still recovers a missed reply.
The window is `history_hours`, or back to the start of the last complete scan when that is earlier, within a limit of 168 hours, `history_hours` or two `reconcile_seconds`, whichever is longest.

What it can't recover:

- **Deletions**, beyond the message being absent.
- **Replies in a thread that is older than the window** and that no live Work owns.
- **History the workspace's retention or plan hides.**
- **Reactions, topic changes and file contents**, which are never observed.

**A channel or thread Slack won't return doesn't stop the others.**
The scan accepts what it read, and doctor warns `channels_unread` with what to do about each, such as inviting the bot back.
What was written there in the meantime is found once it can be read again, as far back as the window goes.

**Rate limits pace a scan and don't fail it.**
Slack limits a commercially distributed app outside its Marketplace to one request a minute for each method, and 15 messages a request.
For such an app set `history_page_size` to 15, keep `history_hours` short and rely on push.

Order is the order of acceptance, so a pushed message can come before an older one that reconcile finds.

## Route policy

**A person's message starts a conversation** when no Work owns its thread, `start` and `start_window_hours` allow it, and the [start point](#start-points) does.
The first route that takes the channel and the person (its `channels`, `direct_messages` and `users`) decides, by its own `start` or else the entry's, so a later route never starts what it refused.
In a direct message, `direct_messages` must admit its sender instead of `start`.
Either way, its author must be in the entry's workspace or [admitted from another](#people-from-another-workspace).

**An open conversation hears** people's messages, including edits, and replies by other Works.
It never hears its own replies, other bots, deletions or the app's unmarked messages, so a reply can't start a loop.
One that a mention started partway through a thread hears only what was written from that mention on.
Its own replies and the thread's earlier messages stay in its history, and `slack.thread` shows the whole thread.
Any app could send the same marker, so a marked message is an agent's only when the app of one of this daemon's Slack entries posted it, under whatever name.
Any other app's is another bot's.
It is shown as the Work's own only when the Work's own record says it posted it.

### After a conversation ends

**A person's new message that mentions the app opens a new conversation in the same thread**, whether the last one finished, failed or was cancelled, and whatever `start` says.
In a direct message any new message does, because nobody mentions the app there.

- **Who may open one is who may start one**: the author must be admitted, `direct_messages` must admit a direct message's sender, the route's `users` must list them if it has any, and `start_window_hours` applies.
- **Nothing else opens one**: a channel message without a mention, an edit of a message seen before (even one that adds a mention), or another agent's reply.
- **It succeeds the Work that ended**, on the binding the route gives a new conversation, with none of that Work's context or grants.
- **It starts as one that a mention started partway through does.**
  Its agent reads the thread with `slack.thread`, hears only what was written from that message on, and needs no mention for later replies.
- **It needs `bot_user_id` in a channel.**
  An entry with `start` `all` and no `bot_user_id` can't tell who was mentioned, so there a finished thread stays finished and people start a new one.

A thread that a job [posted](#posting-from-other-work) goes by `follow_up` instead.

### People from another workspace

A channel shared through Slack Connect, and a direct message, can hold people from another workspace.
By default they start nothing and aren't heard: `admit.authors` with `external`, or `"*"`, admits them.

- **Their reply in an open conversation is kept in its history.**
  It starts no turn, ends no wait and renews no retries.
  `slack.thread` marks it `outside_organisation` and `not_admitted`.
- **The author's workspace is read from the message**: its `user_team`, or `team` when it has none.
  A callback about such a person names their workspace in `team_id`, so an entry takes one whose `context_team_id` or `authorizations` name its own.
- **A message that says neither is a member's.**
- **On Enterprise Grid**, somebody from another workspace of the same organisation is external when Slack names their workspace, and a member when it names only the organisation.

### Start points

A new daemon, entry or channel would otherwise claim every recent thread, and answer people a second time after a move to another host.
Two rules prevent that, for threads no Work here owns:

- **A thread is claimed only if it began after its channel's start point.**
  By default (`claim_from` `registration`) that is when this daemon first registered the channel, and a restart, config change or restore never moves it.
  `all` claims threads of any age, and an RFC 3339 time claims from then.
  A channel added to a running entry is registered at the apply.
  If a message was refused there (421) in the five minutes before, the start point is when that message was written, so it starts a conversation once it is delivered again or a scan finds it.
- **A thread with a reply by Work this daemon has no record of isn't claimed**, whatever `claim_from` says, because another daemon owned it and may still run.
  Reconcile finds these and records them before it passes the thread on.
  Before a pushed message can join a thread that no Work here owns, the extension reads the thread from Slack, usually in one `conversations.replies` call.
  If Slack can't answer in time, because of a rate limit for example, the message is taken anyway and the log says so. Both daemons could then answer in that thread.
  Only [`earlier_daemon_stopped_at`](#when-the-old-state-is-gone) lifts this, for a daemon that is gone for good.
- **A mention is refused only for replies by the app it names.**
  So two daemons can run different apps in one channel, and either app can be asked into a thread where the other replied.
  A top-level message that doesn't mention the app is refused for any app's replies.

A start point is recorded before the entry takes any message.
An entry that can't record it reports `slack_state_unavailable` and isn't registered, and a channel added to a running entry isn't watched until a later apply records it.

The `slack` check says from when each entry claims threads, and how many it left alone.
It warns `state_not_moved` when threads carry an earlier daemon's replies ([moving to a new host](#moving-to-a-new-host)).

## Posting from other Work

Work that didn't start in Slack, such as a scheduled job, can post with `slack.post {channel, text}`.
The thread then belongs to that Work, so the agent that wrote the post answers the replies.

- **The host decides where a binding may post.**
  The binding comes from the stored attempt and never from the call.
  A channel `post` doesn't list for it is refused as `channel_not_allowed`.
- **A post is made once**, even if the call is retried with its request ID or its answer is lost.
- **Replies run on the binding that posted**, not the route's.
  The scope still needs a `slack` route, whatever binding it names.
- **A thread can't be claimed by pretending.**
  Only the extension can publish the Event that gives a thread to Work.

**After the Work finishes**, a reply starts nothing unless the posting binding's `post` entry has `follow_up`, because being allowed to post doesn't let people in the channel start that binding.
With it:

- A person's new message opens a successor Work on the same binding, and the next question after that one finishes opens another.
  An edit, a deletion or another Work's reply doesn't.
- **The successor has only the grants `follow_up` names**, never the finished run's.
- It starts a new session and learns what was asked from `slack.thread`, so the binding's playbook should say how to handle a reply.

## Thread execution and conversation lifecycle

**Decision: the playbook covers the thread and leaves out its purpose.**
`slack-thread` says how to read, reply, wait and finish.
What the thread is for comes from the binding's `dir`, its `CLAUDE.md` or the project's rules, because the operator binds behaviour to a scope.

**Decision: a conversation waits while it is open and completes only when it is resolved.**

- After replying, the agent waits for the next message for up to seven days, and the same session resumes.
- When that time runs out the turn ends, but the Work stays open and the next message starts a new attempt.
- Only a person's confirmation that the matter is resolved completes the Work.
  After that, the thread is answered again [when somebody asks the app](#after-a-conversation-ends).

**A message during a turn** is injected into the running session, and doesn't also wake the wait that follows ([inject](../runtime-semantics/#generic-inject-acknowledgement)).
A binding on an executor without inject needs an explicit `unsupported_fallback`.

**After a failure**, a person's next message starts a fresh attempt with fresh retries, so fixing the cause and writing again is enough ([retries](../execution-scheduling/#outcomes-handoff-and-retry)).
It takes the authority to start the Work: anyone the entry admits has it in a watched channel, `direct_messages` must admit a direct message's sender, a route with `users` must list them, and a posted thread needs `follow_up`.
Without it the message is still input, but waits for a manual retry.

## Binding identities

`identities` gives a binding's messages a name and icon of their own, so people see which agent wrote each one.

- **An agent can't post as another.**
  The binding comes from the stored attempt and never from the call.
- **It is refused and never shown as the app.**
  Slack ignores the name when the token lacks `chat:write.customize`, so the scope is checked first.
  Without it the call and doctor both fail with `identity_scope_missing`, and a message no call is waiting on, such as an outcome's reply, a failure reply or a prompt, waits until the scope is granted.
- **The name is display only.**
  The marker says whose message it is.

## Marked replies

**A reply is posted once.**
It comes from `slack.reply`, or from an outcome that declares `slack.reply.v1` `{text, broadcast?}`.
Each is recorded before it is sent.
If Slack's answer is lost, or Slack reports a fault of its own, the extension waits 30 seconds, looks for the marker in the thread, and posts again only if it isn't there.

- **A refusal** is final: nothing was posted, and the tool reports `slack_refused` with Slack's reason.
  When no call is waiting to be told, doctor warns `messages_refused` for a day with Slack's error, and the Work's history says so.
  That covers a reply an outcome declares, a [failure reply](#replies-for-failed-runs), a [prompt](#prompts-and-button-answers), a [request message](#request-messages), and a tool's reply, post or upload that was left to a later pass.
- **A rate limit or a refused credential** leaves the reply to a later pass.
- **The same request with different content** is refused as `intent_conflict`.

**A reply goes to the thread it answers.**
Work holds every thread it posted, so a nightly job's one Work holds a thread for each report.
`slack.reply`, `slack.thread`, `slack.context`, `slack.file` and `slack.upload` act only on threads the Work holds:

- A turn that a message led to acts on that message's thread, also when a wait's timeout or a child's result comes in between.
- Any other turn, such as a job's next slot, acts on the latest thread the Work posted.
  A conversation acts on its own.
- `thread_ts` on `slack.reply`, `slack.thread`, `slack.file` and `slack.upload` names another.
  Each message the agent is given says which thread it came from, and a thread the Work doesn't hold is refused as `thread_not_held`.

Prompts, failure replies and the reply an outcome declares follow the same rule.

## Uploads

`slack.upload` puts a file in the thread a reply would go to.
It is off until the entry's `uploads` sets the media types it accepts and, optionally, the largest size.

- **The host checks before anything is sent**: `uploads_off`, `too_large`, `media_type_not_allowed`, or `upload_scope_missing` without `files:write`.
- **The media type is what the content looks like, not its name**, so a name can't pass one kind of file off as another.
  Markdown and JSON look like `text/plain`, so list that to accept them.
- **A file is shared once**, like a reply.

## Message layout

Text is standard Markdown by default, so agents needn't learn Slack's own syntax.
`projection.format` `mrkdwn` posts it in Slack's syntax instead.
`slack.reply` and `slack.post` also take Block Kit `blocks` for tables, charts and cards.
With blocks after it, the text may be at most 12,000 characters, or 3,000 as `mrkdwn` (`text_too_long`).

**Decision: agents may send display blocks only.**
Nothing would handle a press on an agent's own button, so interactive parts are refused as `block_interactive`, and any other type as `block_not_allowed`.
A message takes at most 49 blocks and 100,000 bytes of them.
Everything else about a block is Slack's to judge, and its reason goes back to the agent.

## Prompts and button answers

When a conversation waits on an approval or a question, or is held for approval before it starts, the request is posted in the thread with a button for each choice.

- **It is worded for people.**
  It says who asks for what, mentions the Slack people who can answer, and shows an approval's values as fields.
  People outside Slack are only counted, never shown by ID.
- **The provider decides who may answer.**
  A press is passed on as `slack:<user id>`, and the presser is told the result in a message only they see.
- **It closes when the request does**, wherever it was answered: the buttons give way to who answered and when.
- **Free text has no buttons**, so such a question isn't posted as a prompt.

If the host refuses to list a Work's requests or actions, the thread shows nothing, and doctor warns `replies_failing`.
An app created before prompts needs **Interactivity** turned on in its settings.

### Child requests

With `child_requests` on, the requests of a conversation's child Work, at any depth, show in the conversation's thread.

**Decision: the thread shows the state, and buttons only where they help.**
Every request shows in the [progress message](#progress-messages) when that is on.
It is posted as a prompt only when a Slack person may answer it, since nobody else could press the button.
A press answers the child, and doesn't wake the conversation.

### Request messages

With `request_messages` enabled, each Slack person a request names (`slack:<user id>`) gets a direct message with the request and its buttons, for any Work in the scope.
Use it for Work with no thread, or for approvers who aren't in the conversation.

- **One message for each person and request**, which links to the conversation when there is one and is changed to the result when the request ends.
- **A bare `slack` responder names nobody**, so nobody is messaged.
- **Without `im:read` and `im:history`**, a message whose answer was lost may be sent twice.

**Decision: messages follow the provider's open requests, not its Events**, so they work for any provider and a restart picks up what is open now.

## Progress messages

With `progress` enabled, each message a conversation hears from a person gets a reaction, and a run with something to show gets one message in the thread that shows what it is doing.
A run starts with a person's message and takes in any others waiting with it, so messages sent close together share a run and change reaction together.
A message written while a run is going gets `eyes`, then goes with the run that takes it in: that one, if the executor takes messages mid-turn, or the next.

| Reaction | The run |
| --- | --- |
| `eyes` | is starting, working, or waiting for an approval, a child or a timer |
| `white_check_mark` | is done, or waits only for a reply in the thread |
| `x` | failed, or has only a failed hand-off left to wait for, and that isn't tried again within a minute |
| `octagonal_sign` | was cancelled |

The progress message's title says more:

| Title | State | The run |
| --- | --- | --- |
| Starting | `starting` | is about to start |
| Working | `working` | is working |
| Waiting | `waiting` | waits for an approval, an answer from someone it named, a timer or another system |
| Waiting for hand-offs | `waiting_for_hand_offs` | waits for child Work that hasn't [reported back](../../workflows/delegation/#what-the-agents-do), is working again or holds an open [request](#child-requests), or all of it has reported and the agent waits only for more news of it |
| Hand-off failed | `hand_off_failed` | has nothing left to wait for but child Work whose run failed and isn't tried again within a minute. Once the agent has [heard of that](../../workflows/delegation/#what-the-agents-do) and gone on another way, the title says how its own turn ended instead. If the child is retried, the title is **Waiting for hand-offs** again |
| Waiting for a usage limit to lift | `usage_limit` | is held at a [usage limit](../execution-scheduling/#usage-limits) |
| Waiting: … isn't answering | `provider_unavailable` | is held for an [outage](../execution-scheduling/#outages) of the service it names |
| Waiting for a secret to be stored | `secret_unavailable` | is held for a [missing secret](../execution-scheduling/#missing-secrets) |
| On hold: a limit is used up | `person_budget` | is held because the person who asked for it has used up their [budget](../../guides/budgets/) |
| Waiting for a runner | `waiting_for_runner` | is held because its launch was [refused for capacity](../execution-scheduling/#container-capacity) |
| Waiting for your reply | `waiting_for_reply` | has handed back, and its last turn asked a person for something |
| Done | `done` | has handed back and asked for nothing, or is over |
| Failed | `failed` | failed, and isn't tried again within a minute |
| Stopped | `stopped` | was cancelled |

`titles` replaces a title with your own words, by its state.
A state it doesn't name keeps the title above:

```json
"progress": {
  "enabled": true,
  "titles": {
    "working": "In Arbeit",
    "waiting_for_reply": "Wartet auf deine Antwort",
    "done": "Fertig"
  }
}
```

Each is plain text, one line of at most 150 characters.
Your words replace the whole title, so those for `provider_unavailable` don't name the service.
A run with nothing else to show has one task, which takes the title too.
Other tasks, the Stop button and the notification for a new message ("Working on it") keep their words.

**Decision: an agent has asked when its turn declares it**, in the `asks` of its [turn status](../execution-scheduling/#turn-status).
The model executors declare it for the statuses their binding's `asks` lists: `help` and `review` unless it says otherwise.
The words of a reply are never read, and waiting for the thread's next message isn't asking.
An agent that asks without declaring it reads as Done.

- **The reaction comes first, on every message**, and doesn't depend on the progress message.
- **The progress message appears once it says more than the reaction**: when the run hands work to child Work, waits on an approval or a question, or waits on something its wait describes.
  Any other run gets one after it has been going for `after_seconds`, a minute by default, counted again from each retry of a run that failed.
  A run that ends before then gets none, so a quick answer, people talking among themselves and a run that fails at once add no message to the thread.
- **It shows a task for each child Work and each thing waited on**, and is changed in place.
  A child is named by its title, which for Work a [`work` route](../../workflows/delegation/) takes is the title its context gives, else the kind's `description`.
  Its task is in progress while a reason for **Waiting for hand-offs** above holds for it.
  After that it is ticked off, though its Work may still be open, or marked as an error if its Work failed or was cancelled, or if its run failed as in **Hand-off failed** above.
  A wait described only by when it ends adds no task.
- **It costs the agent nothing and survives a restart**, because it is worked out from durable state.
- **Stop is checked by the extension.**
  The button is on the progress message, so a run without one has none.
  Only people in `stop` may press it, and only for a conversation of this entry in that channel.
  The history records who stopped it.
- **If Slack refuses the message or a change to it**, doctor warns `progress_refused` for a day with Slack's error, and the Work's history says so.
  The reaction and the replies aren't affected.
- **Turning it on leaves runs that are already over alone**, except for an `x` on the messages of one that failed within the last day.

## Replies for failed runs

When a run fails because of its model (no key, a refused key, no credit), the agent can't say so.
With `failure_replies` enabled, the extension does.

```json
"failure_replies": {
  "enabled": true,
  "text": "Something went wrong. We're looking into it.",
  "reasons": {
    "secret_unavailable": "Connect a model first: https://example.com/connect",
    "auth": "Your model key was refused. Reconnect it: https://example.com/connect",
    "no_credit": "Your model account is out of credit or at its spending limit.",
    "usage_limit": "I'm at my usage limit. I'll carry on {resets_at}."
  }
}
```

- **Only your words are posted for a failure.**
  The text is `reasons`' for the failure's [reason code](../execution-scheduling/#outcomes-handoff-and-retry), else `text`, else a built-in sentence.
  The run's own error never is.
- **Once for each message a person writes**, however many attempts fail for it.
- **A message that waits on a [usage limit](../execution-scheduling/#usage-limits) is told too**, with the `usage_limit` text, whether its run met the limit or it arrived while the account was already at it.
  `{resets_at}` in the text becomes the reset in each reader's own time zone, or "when the limit resets" when it isn't known.
  The progress message shows the run as waiting, not failed.
- **So is a message whose run needs a [secret that isn't stored yet](../execution-scheduling/#missing-secrets)**, with the text for `secret_unavailable`, the one a run that fails on a secret gets.
  The run starts by itself once the secret is stored.
- **So is a message that waits out an [outage](../execution-scheduling/#outages)** of the model provider or the Git host, once the next try is more than a minute off.
  The text is `reasons`' for `provider_unavailable`, or a built-in sentence that names the service, never `text`.
- **So is a message whose run a container provider [refused to start](../execution-scheduling/#container-capacity) with a reason code**, such as a quota used up.
  The text is `reasons`' for that code, where `{resets_at}` is when the cause ends, or "when that changes" when it isn't known.
  With no text for the code, it is a built-in sentence with the provider's reason and that time, never `text`, since nothing went wrong.
  A refusal with no code, such as a busy pool, gets no reply.
- **So is a message held for the [budget of the person who asked](../../guides/budgets/#give-each-person-a-limit)**, even without `failure_replies`: to that person by name, with the limit and when its count starts again.
  Work the conversation handed on is told of in the conversation's thread.
  The text is `reasons`' for `person_budget`, or a built-in sentence, never `text`.
- **Not for a failure that is retried within a minute**, that no person's message led to, whose outcome declared its own reply, or that is over a day old.

## Feedback buttons

With `feedback` enabled, replies carry a thumbs up and a thumbs down, for the bindings `feedback.bindings` names or for all.
An agent can leave them off one reply with `"feedback": false`, and can't add them where the entry doesn't.
Prompts, progress messages and posts have none, nor does a reply with no room for another block.

**Decision: feedback is history and never input.**
A press is recorded on the Work as `slack.feedback`, with who pressed, which reply, and `positive` or `negative`.
It wakes nothing and reopens nothing.
Each press is its own Event, so a person's latest press on a reply is the one that counts.

## Moving to a new host

Move the state as well as the config: stop the daemon, `backup create` a bundle, and `backup restore` it on the new host ([backups](../../guides/backups/#move-to-a-new-host)).
Waiting conversations then continue in their threads, and nothing is claimed twice.

A new host with an empty state directory claims no thread from before its first start, and a reply in a conversation the old daemon held open reaches nobody.
Doctor's `state_not_moved` counts those threads.
To continue them, stop the new daemon and restore the old state.
To claim recent history anyway, set `claim_from`; threads an earlier daemon replied in still aren't claimed.

If the new host runs a new Slack app, a message that mentions the new app is answered even in a thread the old app replied in, as far as `claim_from` allows.
A top-level message that doesn't mention it, and that the old app answered, isn't answered again.

### When the old state is gone

If the old daemon has stopped for good and its state can't be restored, say when it stopped, on the Slack entry:

```json
"claim_from": "all",
"earlier_daemon_stopped_at": "2026-12-20T09:00:00Z"
```

A person's message written after that time can then start a new conversation in a thread the old daemon replied in.
It is new Work, whose agent reads the thread but has none of the old one's session.

- **Never set it while the old daemon may still run**, on another host or from a copy of its state.
  Both would answer in the same threads.
- **Set `claim_from` too.**
  Those threads began before the new daemon's start point, so by default they stay unclaimed for that reason.
- **What was written before that time isn't answered**, so nobody gets a late reply to something they asked the old daemon.
- **A reply by unknown Work posted since still keeps its thread unclaimed** (for a mention, a reply by the same app), because it shows that another daemon runs.
  Doctor's `state_not_moved` counts only those threads once the setting is there.
- **The entry's other rules hold.**
  With `start` `all`, and in a direct message, only a new top-level message starts a conversation, so there people start a new thread.
- **Leave it set.**
  Without it, the threads nobody has written in since are refused again.

## Limitations

- **Real Slack.**
  Short runs in a real workspace have covered Socket Mode, and the titles, reactions and finished tasks of progress messages.
  The HTTP receiver, rate limits, `--via slack-cli`, `slack.post`, identities, how a progress message's tasks look while they run, its **Stop** button, and feedback buttons have only been tested against a fake.
- **A successor answers one thread.**
  Work that posted several threads owns them all while it is open, but its successor answers only the thread whose question opened it.
  Of the threads a conversation held, only its own can be opened again, not one it posted.
- **A name without its marker.**
  If Slack withholds metadata, a message posted under a binding's own name is read as another bot's.
  It is still never input.
- **Volume.**
  Each pass reads the scope's live Work, which suits a support channel; nothing is claimed about high volume.
