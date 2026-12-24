---
title: "Webhook extension"
description: "How a signed HTTP POST becomes Work of its own: hooks, token URLs, sender signatures, delivery keys, correlation keys and routing."
---

The `webhook` extension turns each POST to a signed URL into Work of its own.
It is a package bundled with the release, built only on the public contracts.

Use it when each delivery is a task, such as an alert for each failed deploy.
Each then has its own history, retries and outcome, and deliveries run in parallel up to the binding's capacity.
Use a [job webhook](../schedule-extension/) instead when POSTs should trigger one recurring task: those that arrive during a run join one batch, which sees only the newest body.

## Configuration

```json
{"name": "inbox", "type": "webhook", "secret_names": ["hook"], "config": {
  "scope": "ops", "webhook_secret": "hook",
  "hooks": [
    {"name": "tickets", "delivery_key": "header:Idempotency-Key", "correlation_key": "body:/ticket/id"},
    {"name": "forms"}
  ]}}
```

| Field | Meaning |
| --- | --- |
| `scope` | The scope the entry is in. |
| `webhook_secret` | A selected secret name. Every hook's URL token is derived from it, so rotating it revokes every URL of the entry. |
| `hooks[].name` | Lower case letters, digits, `_` and `-`, at most 64. It is in the URL and the Work's title. |
| `hooks[].delivery_key` | Optional. Where a delivery's identity is read. |
| `hooks[].correlation_key` | Optional. Where a delivery's thread is read. Best a value that names something that ends and may start again, such as a ticket or an incident. |
| `hooks[].version` | Optional, 0 by default. Changing it revokes this hook's URL alone and keeps its Work and threads. |
| `hooks[].fan_out` | Optional. Up to 4 targets that each delivery goes to ([fan-out](#fan-out)). |
| `hooks[].signature` | Optional. The sender's own signature, checked as well as the URL token ([sender signatures](#sender-signatures)). |

A key is `header:<name>`, or `body:<pointer>` with an RFC 6901 pointer to a string, number or boolean in a JSON body.
Its value is at most 256 bytes.

The route's handler is `webhook`.
Its config may list `hooks` and `targets` to take only those; empty takes all.

`open-conduit doctor --check-secrets` prints each hook's URL (`webhook-urls`), and fails when the entry's secret or a hook's signature secret is unavailable.
Run it after you change a hook's `version` or the secret, to get the new URLs.
Hooks and entries follow `config apply` with no restart.

## Ingress

A hook is served at `POST /webhook/<scope>/<entry>/<hook>/<token>`.

| Answer | When |
| --- | --- |
| 202 | The delivery is durably accepted |
| 400 | The delivery key is missing, or a key's value is over 256 bytes |
| 401 | The sender's signature doesn't verify, or its timestamp is outside the tolerance |
| 404 | The hook is unknown or the token is wrong |
| 413 | The body is over 1 MiB, or too large for the hook's [fan-out](#fan-out) |
| 422 | The delivery is invalid and always would be, such as a body [nested too deep](../domain-storage/#identifier-and-payload-limits) |
| 503 | It wasn't accepted, or a secret is unavailable. The body gives the host's code when it has one, such as `not accepted: overloaded` |

The 202's body is a receipt, which lists the delivery's Events, one for each fan-out target:

```json
{"events": [{"id": "<id>", "target": "triage", "duplicate": false}], "duplicate": false}
```

`target` is left out without fan-out.
The top-level `duplicate` is true only when every Event was already accepted, so a retrying sender can stop.
The receipt can't name the Work, because routing happens later; an operator follows an Event with `GET /v1/events/{id}/route`.

- **A retry is one delivery, if the hook has a delivery key.**
  The first body is kept, even when the retry's differs.
- **Without a delivery key, each POST is a new delivery.**
  Only one that came through your [forwarder](../operator-setup/#behind-a-forwarder) is recognised, by the forwarder's own delivery ID.
  A sender that retries by itself needs a delivery key.
- **A missing correlation value isn't an error.**
  That delivery is a thread of its own.
- **A POST can't be read back.**
  One sent while the listener or tunnel is down is lost, though the sender sees the failure and may retry.

### Sender signatures

The URL token proves only that the sender was given the URL.
Many senders also sign each body with a secret of their own, and checking that too means a leaked URL alone can't send a delivery:

```json
{"name": "github", "delivery_key": "header:X-GitHub-Delivery",
 "signature": {"secret": "github_hook", "header": "X-Hub-Signature-256", "prefix": "sha256="}}
```

| Field | Meaning |
| --- | --- |
| `secret` | Required. The secret the sender signs with, one of the entry's `secret_names`. |
| `header` | Required. The header the signature is in. It is split on commas and spaces, and one item that starts with `prefix` must verify, so a sender that sends several while it rolls its secret is taken. |
| `algorithm` | `hmac-sha256` (the default), `hmac-sha1` or `hmac-sha512`. |
| `encoding` | `hex` (the default) or `base64`. |
| `prefix` | What comes before each signature, such as `sha256=` or `v1=`. |
| `signed` | What the sender signs, from `{body}`, `{timestamp}`, `{header:<name>}` and literal text. `{body}` by default, and it must hold `{body}` once. |
| `timestamp` | Where the time of sending is read: `header:<name>`, `body:<JSON pointer>` or `signature:<prefix>` for an item of the signature header. Unix seconds, or milliseconds when over 10^11. It must be signed, as `{timestamp}` in `signed` or in the body. |
| `tolerance_seconds` | How far the timestamp may be from receipt, either way: 300 by default, at most 86400. Needs `timestamp`. |

Settings for some senders, each with its `secret` added:

| Sender | `signature` |
| --- | --- |
| GitHub | `{"header": "X-Hub-Signature-256", "prefix": "sha256="}` |
| Jira | `{"header": "X-Hub-Signature", "prefix": "sha256="}` |
| Shopify | `{"header": "X-Shopify-Hmac-Sha256", "encoding": "base64"}` |
| Slack | `{"header": "X-Slack-Signature", "prefix": "v0=", "signed": "v0:{timestamp}:{body}", "timestamp": "header:X-Slack-Request-Timestamp"}` |
| Stripe | `{"header": "Stripe-Signature", "prefix": "v1=", "signed": "{timestamp}.{body}", "timestamp": "signature:t="}` |
| Linear | `{"header": "Linear-Signature", "timestamp": "body:/webhookTimestamp", "tolerance_seconds": 600}` |

- **A delivery that fails the check leaves no Event.**
- **The timestamp is judged at receipt.**
  Behind a [forwarder](../operator-setup/#behind-a-forwarder) that is when the forwarder first received it, so a delivery held while the daemon was down still passes.
- **`secret` belongs to whoever signs the request the listener receives.**
  A forwarder normally passes on the sender's signature.
  One that verifies the sender and signs again uses a secret it shares with the daemon.
- **Without a signed timestamp, a captured delivery can be sent again** under a fresh delivery ID.
  GitHub, Jira and Shopify sign none.
- **Standard Webhooks' `whsec_` secrets aren't supported**, nor any other secret that isn't the raw HMAC key.

### Fan-out

A delivery goes to the first route that takes it, so a second route for the same hook never sees it.
To start Work on several bindings, list them as targets and give each a route:

```json
{"name": "tickets", "delivery_key": "header:Idempotency-Key", "correlation_key": "body:/ticket/id", "fan_out": ["triage", "audit"]}
```

```json
{"name": "triage", "handler": "webhook", "binding": "triage", "config": {"hooks": ["tickets"], "targets": ["triage"]}},
{"name": "audit", "handler": "webhook", "binding": "audit", "config": {"hooks": ["tickets"], "targets": ["audit"]}}
```

- **Every target's Event is accepted together**, so the 202 covers them all.
- **Each target is separate from there.**
  It has its own Work, retries and threads.
- **Every delivery goes to every target.**
  When the choice depends on what a delivery says, bind the hook to one agent that hands the rest on as child Work.
- **The body is copied for each target**, and the copies may encode to at most 7 MiB together.
  Plain text or JSON of 1 MiB fits four targets.
  Markup can encode to six times its size, so a body that is all markup fits about 1.1 MiB divided by the number of targets.

## Routing and Work

What a delivery does depends on its thread, which is its correlation value or else itself:

- **A new thread** opens `webhook.delivery` Work.
- **A thread with live Work** gives it the delivery as input.
- **A thread whose Work has finished** opens a successor linked to it, with its own history and outcome.
  A reopened ticket, or an alert that fires again, therefore starts new Work and isn't dropped.
- **A thread some other kind of Work owns** is skipped.

A value that names something long-lived, such as a service, still opens a successor each time the last Work finishes.

## The run

An agent's turn shows the delivery: its hook, Event ID, target, key values, content type and body.
A body over 8 KiB is cut, with a note saying how to read the rest.

`webhook.delivery.read {event}` returns a delivery whole.
It reads only deliveries routed to the calling Work, so Work can't read another's.
Grant it in the binding's `operations` and the scope's `authorization.operations`.
A shell binding already has the whole Event in `OS_INPUT_FILE`.

The Event is `webhook.delivery` with the payload `webhook.delivery.v1`: `{hook, target?, delivery?, correlation?, content_type?, body | text}`.
`body` is a JSON body kept as JSON, and `text` is any other.
