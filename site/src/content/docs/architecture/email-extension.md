---
title: "Email: threads, senders and platforms"
description: "How email becomes Work: how a thread is matched, exactly whose mail is heard, why no loop can form, and the interface a hosted platform builds against."
---

The email extension turns threads into conversations.
A message to one of an entry's addresses starts an `email.conversation` Work, the agent answers in the thread, and later messages reach the same Work.
It is a package bundled with the release, built only on the public contracts.

[Email](../../workflows/email/) walks through setting it up.
The [configuration reference](../../reference/config/#email-email) lists the fields.

Mail comes and goes over one of two transports, behind the same source and the same rules:

- **A mailbox**, read over IMAP and sent from over SMTP submission.
  The daemon keeps one connection to read with, and one that waits for the server to say there is new mail (IDLE).
  Without IDLE, the mailbox is read every `reconcile_seconds`.
- **A hosted platform's own mail service**, which [hands each message over and sends the answers](#the-interface-for-a-hosted-platform).

## Which thread a message belongs to

The first of these that holds:

1. It is in the thread of the nearest message it says it answers that the entry knows (`In-Reply-To`, then `References` from the last).
2. Its subject begins as an answer's does (`Re:`, `AW:` and so on), and its sender was heard within 30 days in a thread of the same subject.
   It is in the latest such thread.
3. It begins a thread, called after the first message it names, or after itself.

A thread is remembered for 180 days after its last message.
A later answer still finds its Work when it names the thread's first message, as mail clients do.

### After a conversation ends

**A message that is [heard](#who-is-heard) opens a new conversation in the same thread**, whether the last one finished, failed or was cancelled.
Nobody mentions an agent in an email, so any heard message does, even a "thanks".
What isn't heard, such as an automatic answer, opens nothing.

- **It succeeds the Work that ended**, with none of that Work's session, context or grants.
  Its agent reads the thread with `email.thread`, as far back as `history_hours` keeps mail, and hears what is written there next.
- **It stays on the route the last one began on**, whichever of the entry's addresses the message was sent to.
  If the config no longer has that route, the address chooses one, as for a new thread.

## Who is heard

A message starts Work, or wakes it, only if all of these hold.
Each is checked as the message arrives, and the first to fail is the reason it wasn't heard.

1. It isn't from one of the entry's own addresses.
2. It isn't a bounce or a report: it isn't a `multipart/report`, and its return path isn't empty.
   Out-of-office replies have an empty return path too, so a message that also fails rule 3 is recorded as `automatic`.
3. It doesn't say a system sent it: no `Auto-Submitted` but `no`, no `Precedence` of `bulk`, `junk` or `auto_reply`, and none of the older headers automatic replies carry.
   With `admit.automatic` on, only an [automatic answer](#automatic-mail) fails this.
4. It didn't come through a mailing list (`List-Id`, `List-Post`, `List-Unsubscribe`, `Precedence: list`), unless `admit.lists` is on.
5. Its headers say one thing: one `From`, naming one address, and no field twice that a message has once.
   A signature covers the last of two fields and readers show the first.
6. **Its sender is tied to the domain in `From`**, by either of:
   - a **DKIM** signature that verifies, by that domain;
   - **SPF** that passed for the domain in the envelope's `MAIL FROM`, when that is that domain.

   "That domain" is DMARC's relaxed alignment: both have the same organisational domain by the public suffix list, so `mail.example.com` may sign for `example.com`, and `other.co.uk` never for `example.co.uk`.
7. `admit.authors` lists the sender's address or the exact domain of it.
8. One of the entry's addresses is in `To` or `Cc`, or `admit.lists` is on and the message came through a list.
   Otherwise a message its sender signed for somebody else could be sent on to the entry by whoever has a copy.
9. Its `Date` is within 30 days of when it arrived.
10. It wasn't heard before.
11. The sender hasn't been heard `daily_limit` times in the last day.

**The daemon checks DKIM itself**, against the keys in DNS.
It checks no SPF, since only the server that took the message saw where it came from.
With `authentication_results` set, it also takes the DKIM and SPF verdicts of that server from the topmost `Authentication-Results` header, and from no other.
Name only a server that removes such a header when a message arrives with one, as [RFC 8601](https://www.rfc-editor.org/rfc/rfc8601#section-5) requires.

A DKIM signature vouches for the fields it covers.
Nearly all cover `To`, `Cc`, `Subject` and `Date`, which is what rules 8 and 9 rest on.
A domain that leaves them out lets whoever has one of its messages change them and send it on, once.

**While DNS doesn't answer, the message waits.**
The check is made again every minute, for up to four hours, and `doctor` counts the messages that wait.
Past that the message is recorded as `sender_check_failed`.

**A message is never heard twice.**
It is known by its `Message-ID` and by its sender's DKIM signatures, so a copy sent again under another `Message-ID` is known too.
Both are remembered for 180 days, which the 30 days of rule 9 fall well within.
A copy that wasn't heard, such as a forged one that came first, doesn't stop the real one from being heard.

What isn't heard is kept in the thread's history, and is never handed to an agent as a message to act on.

### Automatic mail

With `admit.automatic` on, mail that says a system sent it starts and wakes Work like a person's, by every other rule above.
Its events are `email.message.auto`, and the `wait` that `email.context` gives includes them.

An automatic answer still isn't heard.
Automatic mail is one if any of these holds:

- `Auto-Submitted` is `auto-replied`, `Precedence` is `auto_reply`, or it has an `X-Autoreply`, `X-Autorespond` or `X-Autoresponse` header.
- Its return path is empty.
- It names a message the entry sent in `In-Reply-To` or `References`.
- It names no message, and its subject puts it in a thread the entry has written in.

**Nothing answers automatic mail:**

- `email.reply` refuses it. In a thread where a person wrote too, the agent can answer the person.
- `email.send` refuses an address whose automatic mail was heard in the Work's thread, or in the thread of Work it was handed on from.
- Its sender gets no acknowledgement and no failure reply.

### Why a message wasn't heard

| Reason | Meaning |
| --- | --- |
| `own_message` | It is from one of the entry's own addresses |
| `bounce`, `automatic`, `mailing_list` | Rules 2, 3 and 4 |
| `malformed` | Rule 5, or no headers that can be read |
| `too_large` | Over 50 MiB, so its signature can't be checked |
| `sender_not_verified` | Nothing ties it to its `From` domain. The detail says who did sign it |
| `sender_check_failed` | DNS didn't answer for four hours |
| `not_admitted` | `admit.authors` doesn't list the sender |
| `not_addressed` | None of the entry's addresses is in `To` or `Cc`: a blind copy, or an address forwarded to the mailbox that isn't in `addresses` |
| `misdated` | Rule 9 |
| `already_heard` | Rule 10 |
| `over_daily_limit` | Rule 11. `doctor` warns |

Mail that names none of the entry's addresses at all is ignored, and nothing of it is kept.

## Why no loop can form

A loop needs each of two systems to answer the other's mail as a person's.

- **Everything the daemon sends says it is automatic** (`Auto-Submitted`), and nothing that says so is answered, or even heard unless [`admit.automatic`](#automatic-mail) is on.
  Two daemons, or a daemon and any system that keeps to [RFC 3834](https://www.rfc-editor.org/rfc/rfc3834), stop at the first message.
- **A system that neither marks its mail nor minds the mark looks like a person**, and one sender is heard only `daily_limit` times in a day (default 100).
  The message past the limit isn't answered, so the other system has nothing to answer either: the loop ends.
  The limit counts automatic mail too, so it also ends a loop that goes by way of a third address.

## Answers

An answer goes to the message's `From`, which was checked, and never to a `Reply-To`, which a signature may not cover.
It is sent as HTML made from the agent's Markdown, with a plain text copy, and quotes the message it answers.

**An answer is sent once.**
It is recorded before it is handed over, so a retried call, or a daemon that stops, sends it no second time.
When the SMTP server takes a message and its answer is lost, nobody can tell whether the message went.
It is then never sent again, the agent is told, and `doctor` says so.
One the server asks to try later is tried for a day.

## Event families

| Family | Meaning |
| --- | --- |
| `email.message.human` | A person's message, heard or not |
| `email.message.auto` | An invoice or an alert, an automatic answer, a bounce, a mailing list's message |
| `email.message.agent` | The entry's own: an agent's answer, or anything else from one of its addresses |

No executor can emit them.
An event of a message that wasn't heard is route-only: no route starts Work for it and no wait takes it.

## The interface for a hosted platform

A platform that runs its own mail service gives a workspace an address, hands the daemon each message, and sends the answers.
The entry's connection names it in place of a mailbox:

```json
{"id": "email", "type": "email",
 "config": {"platform": {"url": "https://mail.platform.example/v1"}},
 "secret_refs": {"signing_secret": "env:EMAIL_SIGNING_SECRET"}}
```

### Signing

Every request, either way, carries two headers.

| Header | Value |
| --- | --- |
| `X-Open-Conduit-Timestamp` | When the request was signed, in seconds since 1970 |
| `X-Open-Conduit-Signature` | `v1=` and the hex HMAC-SHA256, keyed with `signing_secret`, of the lines below |

```
v1
<method>
<path>
<timestamp>
<body>
```

The lines are joined by a single `\n`, with none after the body.
`path` is the path of the request's URL, such as `/email/desk/support`, without a query.
Refuse a timestamp more than five minutes from now, as the daemon does.

### A message arrives: `POST /email/<scope>/<entry>`

On the daemon's [webhook listener](../operator-setup/#webhooks-tunnels-and-reconcile-only-operation), with at most 10 MiB of JSON, which is a message of about 7 MiB:

| Field | Value |
| --- | --- |
| `id` | The platform's own ID for the message, up to 200 letters, digits, `.`, `_` and `-`. The same on every retry |
| `rcpt_to` | The address the message was taken at (the envelope's `RCPT TO`). Answers come from it |
| `mail_from` | The envelope's `MAIL FROM`, `""` for a bounce |
| `received_at` | When it was taken, in RFC 3339 |
| `spf` | `{"result": "pass", "domain": "example.com"}`: the result, and the domain it was checked for, which is `MAIL FROM`'s |
| `dkim` | `[{"result": "pass", "domain": "example.com"}]`: each signature's result and signing domain (`d=`) |
| `message` | The whole message as it came, headers and all, in base64 |

The platform's verdicts are the only ones on this transport: the daemon makes no check of its own, and trusts no header.
Leave `spf` or `dkim` out when that check wasn't made.
Every other rule above holds as it does for a mailbox.

| Answer | Meaning |
| --- | --- |
| `202` | The message is kept. The body says what became of it: `{"message": "m-…", "heard": false, "reason": "not_admitted", "detail": "…"}` |
| `400`, `413` | It isn't a request as above, or is too large. Sending it again won't help |
| `401` | The signature or the timestamp is wrong |
| `404` | There is no such entry on a platform |
| `421` | The entry doesn't list `rcpt_to` |
| `503` | It couldn't be kept now. Hand it over again, with the same `id` |

Hand a message over until it is answered with `202`.
Handed over twice, it is one message.

### The daemon sends: `POST <url>/messages`

| Field | Value |
| --- | --- |
| `id` | The same each time the daemon asks for this message to be sent. **Send it once** |
| `from`, `to` | The envelope: the address to send from, and every recipient, copies included |
| `message` | The message to send as it is, in base64. Sign it for `from`'s domain |

| Answer | Meaning |
| --- | --- |
| `2xx` | It was taken. When the mail service gives the message another `Message-ID`, answer `{"message_id": "…"}`, so that a reply to it is known |
| `429`, `5xx`, `401`, `403` | Not now. The daemon asks again, for up to a day |
| Any other `4xx` | It won't be sent, for the reason in `{"error": "…"}`, which the agent is told |

### The daemon reads a message again: `GET <url>/messages/<id>`

Answer with the raw message, by the `id` it was handed over with, for as long as an agent may want its attachments.
Answer `404` once it is gone, and the agent is told so.
