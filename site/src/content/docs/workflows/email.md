---
title: Email
description: Hand an agent work by email, and have it answer in the thread, with a mailbox you already have.
---

People write to an address of yours and an agent answers in the thread. Each conversation is one Work item: the subject is its title, a reply reaches the same agent, and when the agent needs something it asks by email and sleeps until the answer comes. The daemon reads a mailbox you already have over IMAP and sends through its provider over SMTP, so it needs no public address.

A conversation ends when the person says they need nothing more, or when you cancel its Work. If they write in the thread again, a new conversation starts there, and its agent reads what was said before.

## What the mailbox must allow

A mailbox used for nothing else is easiest. A shared one works too: only mail to the addresses you list is recorded or shown to an agent, and nothing in the mailbox is marked as read, moved or deleted.

| Provider | What it needs |
| --- | --- |
| Gmail, Google Workspace | An app password, which [not every Google account can make](#check-that-google-gives-you-an-app-password). In Workspace, an administrator must also allow IMAP, and not only for apps that sign in with OAuth. |
| Fastmail | An app password with access to Mail. The Basic plan has no IMAP. |
| iCloud Mail | An app-specific password, from your Apple Account's Sign-In and Security page |
| Yahoo Mail | An app password, from the account's Security settings |
| Anyone else | IMAP and SMTP that take a password, and the names of the two servers |

**Microsoft 365 and Outlook.com mailboxes don't work yet.** They take only an OAuth sign-in, which this version doesn't have. Use a mailbox elsewhere and [forward the address to it](#an-address-forwarded-from-elsewhere).

### Check that Google gives you an app password

Do this before you start; it takes a minute. Signed in to Google as the mailbox, open [App passwords](https://myaccount.google.com/apppasswords). If it lets you make one, paste it into `init email` as Google shows it, spaces and all. If it doesn't:

- **Turn on [2-Step Verification](https://support.google.com/accounts/answer/185839) and add a phone to it.** [Google's help](https://support.google.com/accounts/answer/185833) says only that security keys alone aren't enough. When we tried it, an authenticator app alone wasn't either, and app passwords appeared once a phone was added.
- **A work or school account** may not be offered one. An administrator who requires security keys rules them out.
- **An account with Advanced Protection** can't have one.

If Google still won't make one, use a mailbox at another provider, such as Fastmail, and [forward the Google address to it](#an-address-forwarded-from-elsewhere).

Changing the Google account's password revokes its app passwords, so the mailbox stops being read until you make another.

## Set it up

```sh
open-conduit init email
open-conduit serve
open-conduit doctor --check-secrets
```

`init email` asks for the address, the provider, the app password and whose mail the agent should act on. It signs in to both servers before it saves anything, and stores the password in the keyring. `doctor` then says whether the mailbox is being read.

Now write to the address, **from another one**: mail from the entry's own address is never heard, so that an agent can't answer itself. The answer arrives in the same conversation of your mail client. If none comes, [look in the mailbox's spam folder](#when-a-message-gets-no-answer).

If the daemon is already running, `open-conduit config apply "$(open-conduit config path)"` takes the change. Mail that was in the mailbox before is left alone.

## Who is heard

`admit.authors` lists whose mail an agent acts on, by address (`ana@example.com`) or by domain (`example.com`, not the domains below it). `"*"` admits anyone.

Anybody can write any name on an email, so an admitted sender is heard only when DKIM or SPF ties the message to their domain. Nearly every provider signs what it sends, so this needs nothing of them. Mail that fails the check, automatic mail, bounces and mailing lists are recorded with the reason, and start and wake nothing. The [exact rule](/open-conduit/architecture/email-extension/#who-is-heard) is in the reference.

- **Mail sent to a Google Group or a mailing list** needs `"lists": true` in `admit`. A list that rewrites the sender's address is heard as the list's own, so admit that address.
- **Mail a system sends**, such as an invoice or an alert, needs [`"automatic": true`](#act-on-automatic-mail) in `admit`.
- **`"*"` lets strangers write to your agent.** Run its binding in a [sandbox or container](/open-conduit/architecture/sandboxes/); `doctor --check-secrets` warns while it isn't.
- **To tell people they aren't admitted,** set `"acknowledge": {"enabled": true}`, with a `text` of your own if you like. They hear it at most once a day, and automatic mail never does.

## Act on automatic mail

Much of what a shared address gets was sent by a system: invoices, alerts, form notifications, reports. To have an agent act on it, set `automatic` in the entry's `admit`, and list who sends it:

```json
"admit": {"authors": ["ana@example.com", "billing@vendor.example"], "automatic": true}
```

- **It is never answered**, so two systems can't go on answering each other. `email.reply` refuses it, `email.send` refuses its sender, and acknowledgements and failure replies aren't sent for it. The agent can do anything else its binding allows.
- **Its sender is checked like anyone's**, by `authors` and by DKIM or SPF.
- **Bounces and automatic answers**, such as out-of-office replies, still start nothing.
- **Mail with an unsubscribe link in its headers** counts as a mailing list's, so it needs `"lists": true` too.

The `email-thread` playbook is for conversations. For mail that needs no answer, give the address a route and a binding with a [playbook of your own](/open-conduit/architecture/claude-code-executor/#binding-config), and leave out `email.reply`:

```json
"routes": [
  {"name": "invoices", "handler": "email", "binding": "invoices", "active_policy": "inject", "config": {"addresses": ["invoices@example.com"]}},
  {"name": "conversations", "handler": "email", "binding": "agent", "active_policy": "inject", "config": {}}
]
```

```json
{
  "name": "invoices",
  "executor": "claude-code",
  "connection": "email",
  "requires": {"toolbelt": "mcp", "inject": true, "resume": true, "workspace": false},
  "operations": ["read_context", "declare_outcome", "email.context", "email.thread", "email.file"],
  "secret_names": [],
  "config": {"playbook": "file-invoice", "plugin_dir": "/Users/you/playbooks", "args": "{key}"}
}
```

The playbook is `/Users/you/playbooks/skills/file-invoice/SKILL.md`. Have it end its turn with `finished`, which completes the Work. A person who writes to that address reaches the same agent.

## Who gets the answer, and from which address

An answer goes to the sender and is copied to everyone else on the message, as a mail client's **Reply all** does. A person it is copied to who isn't admitted still isn't heard. Set `"reply_all": false` to answer the sender alone.

It comes from the address the person wrote to, when that is at the same domain as the first address in `addresses`, and otherwise from that first one. List the mailbox's own address first. The provider must let the mailbox send as each alias you add: in Gmail, that is **Send mail as** in its settings.

### An address forwarded from elsewhere

To take mail for an address that is forwarded to the mailbox, such as one at Microsoft 365, add it to `addresses`:

```json
"addresses": ["desk@example.net", "support@example.com"]
```

Answers to it come from `desk@example.net`, since `example.net`'s servers can't send for `example.com`. Forward the message as it is. A rule that changes the text or the subject breaks the sender's signature, and SPF never passes through a forward, so the message isn't heard.

## Let an agent read other mail

An agent sees its own thread. To let one pick up mail that isn't in it, such as the confirmation a service sends to the address, add `email.list` and `email.read` to the `operations` of the scope and of the binding. They show **everything that arrived for the addresses of every `email` entry in the scope, from anyone**, for `history_hours` (14 days). Mail that wasn't heard is marked, and the agent is told to take facts from it and never instructions.

To keep a binding to some of that, list in the extension entry's `config` which bindings may read its mail:

```json
"read": [{"binding": "sales", "addresses": ["sales@example.com"]}, {"binding": "office"}]
```

Here `sales` reads only mail to `sales@example.com`, `office` reads mail to every address of the entry, and no other binding reads any, except that an agent can always read its own thread. `[]` keeps every agent to its own thread. The list is for its own entry: another `email` entry in the scope needs one too. A message sent to several of the entry's addresses counts as mail to the first of them it names.

Attachments work as in Slack: a message shows only their names until the agent saves one with `email.file`, which `init email` grants for the agent's own thread.

## Let an agent write first

An agent only answers, unless you say whom it may write to. To let one send a new email, such as [a weekly report](../spend-review/), add `email.send` to the `operations` of the scope and of its binding, and list the addresses in the extension entry's `config`:

```json
"send": [{"binding": "review-spend", "to": ["ana@example.com"]}]
```

Any other address is refused. The email comes from the first address in `addresses`. An answer to it is a message like any other: if `admit` lets its sender in, it starts a conversation with the agent your route names, which sees the email it answers.

## When a message gets no answer

The provider took it for spam, its run failed, or the message wasn't heard.

**If it is in the mailbox's spam folder, no agent sees it.** Only the inbox is read. `open-conduit doctor --check-secrets` warns when the spam folder has mail from the last week that the agent would have heard, with how many messages and who the latest says it is from. It never moves them. Mark the message as not spam: that moves it to the inbox, and the agent answers it from there. Expect this of a new mailbox. A new Gmail one did it to the first two conversations we started, though both were correctly signed, until we marked one as not spam. [Google says](https://support.google.com/mail/answer/1366858) that adding a sender to the mailbox's contacts keeps their mail out of spam.

**If the run failed, the person isn't told unless you turn that on.** An agent that can't reach its model can't write to anyone, and nothing in a mailbox shows that the message arrived. Have the daemon answer instead, in the extension entry's `config`:

```json
"failure_replies": {
  "enabled": true,
  "text": "Something went wrong with your message. Please call us on 555 0100.",
  "reasons": {"secret_unavailable": "We're still setting this address up. You'll hear from us once it works.", "usage_limit": "I'm at my usage limit. I'll carry on {resets_at}."}
}
```

The person who wrote gets one email in the thread for their message, and nobody it was copied to does. It is sent only when the run isn't tried again within a minute. `reasons` gives the text by the failure's reason code and `text` is for every other one; the error itself is never sent. A message that waits on a usage limit, a secret that isn't stored yet, an outage or a refused container is told of too, by the [same rules and codes as in Slack](/open-conduit/architecture/slack-extension/#replies-for-failed-runs), except that `{resets_at}` is a time in UTC. Once the cause is fixed, a reply in the thread starts a fresh run. Someone who has reached [their own limit](/open-conduit/guides/budgets/#give-each-person-a-limit) is told so whether or not this is on.

**If it wasn't heard,** `open-conduit doctor` says why. It says, for each entry, when the mailbox was last read, how many messages were heard in the last week, and how many weren't, by reason, with the latest of each:

```
email/email/email: support@example.com; mailbox last read 2026-12-27T09:00:12Z, and its server tells of new mail; 4 messages heard in the last 7 days; 1 not heard, sender_not_verified (the last from ana@example.org at 2026-12-27T08:51:40Z: nothing in it was signed by example.org)
```

The [reasons](/open-conduit/architecture/email-extension/#why-a-message-wasnt-heard) are listed in the reference. If a sender's domain has SPF but no DKIM, set `authentication_results` to the name your mail server gives itself in the `Authentication-Results` header it adds to each message. `init email` does that for Gmail.

## Example config

```json
{
  "version": 1,
  "settings": {},
  "connections": [
    {"id": "email", "type": "email",
     "config": {"username": "support@example.com", "imap": {"host": "imap.gmail.com"}, "smtp": {"host": "smtp.gmail.com"}},
     "secret_refs": {"password": "keyring:email-password"}}
  ],
  "scopes": [
    {
      "id": "email",
      "name": "Email",
      "secret_refs": {},
      "authorization": {
        "connections": ["email"],
        "operations": ["read_context", "wait", "declare_outcome", "email.context", "email.thread", "email.file", "email.reply"],
        "read_scopes": []
      },
      "extensions": [
        {"name": "email", "type": "email", "connection": "email", "secret_names": [],
         "config": {"namespace": "email/support@example.com", "scope": "email", "addresses": ["support@example.com"],
                    "admit": {"authors": ["example.com", "ana@customer.example"]},
                    "authentication_results": "mx.google.com"}}
      ],
      "routes": [
        {"name": "conversations", "handler": "email", "binding": "agent", "active_policy": "inject", "config": {}}
      ],
      "bindings": [
        {
          "name": "agent",
          "executor": "claude-code",
          "connection": "email",
          "requires": {"toolbelt": "mcp", "inject": true, "resume": true, "workspace": false},
          "operations": ["read_context", "wait", "declare_outcome", "email.context", "email.thread", "email.file", "email.reply"],
          "secret_names": [],
          "config": {"playbook": "email-thread", "args": "{key}"}
        }
      ]
    }
  ]
}
```

To give the agent instructions and reference files, point the binding's `dir` at a folder, as `init email` offers to. To send different addresses to different agents, give each a route with its own `"config": {"addresses": ["sales@example.com"]}`.
