---
title: Management HTTP API
description: "The daemon's local management API: its socket and credential, envelopes, idempotency, IDs in paths, lists and every endpoint."
---

This page is generated from the management server's route table (`management.APIRoutes`) by `make docs-gen`; `make docs-check` fails when it falls behind. Edit the source, not this page.

The CLI, the terminal UI and the web view are clients of one local HTTP API that the daemon serves. A tool of your own can call it the same way. The [CLI reference](../cli/) covers the same operations as commands; the [architecture pages](../../architecture/config-management/) describe what each does. The API is also published as an [OpenAPI 3.1 document](../../openapi/management-v1.json) generated from the same route table, with a typed [TypeScript client](https://github.com/open-conduit/open-conduit/tree/main/sdk/management) built from it.

## Reaching it

The API is served over a Unix socket that only its owner can open: `<state>/management.sock`, where `<state>` is `--data-dir`, else `$XDG_STATE_HOME/open-conduit`, else `~/.local/state/open-conduit`. `--socket` or `OPEN_CONDUIT_SOCKET` moves it. Every request carries an operator credential as `Authorization: Bearer <token>`. The owner's credential is the `token` field of `<state>/private/operator.token`, a private (0600) JSON file of `{"token_id", "token"}`. `open-conduit auth add NAME --role view|operate|configure|admin --out FILE` issues one for another operator; `--ttl 8h` (or `"ttl"` in `POST /v1/auth/operators`) makes it expire, after which it is `401 unauthenticated`. A trusted identity provider's token is accepted too: `PUT /v1/auth/issuers/{id}` (admin) trusts an issuer with its credential verifier `type` (such as `oidc`), that verifier's `config` and `groups`, a table of the issuer's groups to roles, and its tokens then act as `operator:<id>:<subject>` with the highest role their groups map to.

```sh
TOKEN=$(jq -r .token ~/.local/state/open-conduit/private/operator.token)
curl --unix-socket ~/.local/state/open-conduit/management.sock \
  -H "Authorization: Bearer $TOKEN" http://localhost/v1/health
```

The host name in the URL is not used. A dev server or proxy that forwards to the socket must add the header itself; never hand the token to a browser.

## Roles

Each operator has a role, checked where the request is served, before anything is read or written: `view` reads, `operate` also runs controls and sends Events, `configure` also applies the fragment of a submitted include, and `admin` also applies and exports the whole configuration, stores and removes secrets, resolves them on request, lists and issues credentials, lists and trusts identity provider issuers, and reads the audit ledger. A request the role doesn't allow is refused with `403 forbidden_role`. The table below gives each endpoint's least role. `GET /v1/doctor` needs `admin` when it asks for `check_secrets=true`, which resolves every secret reference the config makes (running each `cmd:` one and reading the keyring); without it, it reports the secrets check as `not_checked` and needs `view`. `GET /v1/work/{id}/config-candidate` needs `view`, and has `config_text` and `candidate_hash` only for `admin`, the role that can apply them.

A role can also be granted at a scope instead of daemon-wide: `--grants team-a=operate` on `auth add` (`"grants": [{"scope", "role"}]` in `POST /v1/auth/operators`), or `grants` rows of `{"group", "scope", "role"}` on a trusted issuer. A grant is `view`, `operate` or `configure` and covers its scope and every scope beneath it; `admin` is only ever daemon-wide. An operator may hold a daemon-wide role and grants together. The table's *Target* column says what each endpoint acts on, and so which scope a grant must cover. For a record named in the path (`scope`, `work`, `execution`, `event`, `wait`, `artifact`, or an `include`, whose scope is the parent the config file attaches it under) or the body's `scope_id`, the host resolves its scope before the handler runs and refuses one outside every grant with `403 forbidden_scope` (a record that doesn't exist is `404`). A `list` holds only what the operator's grants cover, whatever its filters ask for. A `daemon` endpoint needs its role daemon-wide, and `any` needs it anywhere. The `/v1/toolbelt` endpoints are not for operators: an execution reaches them with its own token, on the socket the host gives that execution, and an operator credential is refused there (`403 wrong_credential_class`). Everything an operator does is recorded as theirs (`operator:<name>`), from the credential, never from the request.

## Acting for someone

A client that serves many people, such as a company's own UI or the web view behind a sign-in proxy, can hold one credential and act for whoever is signed in to it. Signing them in stays the client's. Issue the credential with `--act-for KIND` on `auth add` (`"act_for"` in `POST /v1/auth/operators`) and name the person on each request in an `Open-Conduit-Subject: KIND:ID` header. The host checks the credential may act for that kind, records the person as the actor of every Event the request makes, and the credential as `via`, the client it came through. It authorises the request as both, and nothing a subject sends falls back to the client's own authority.

- **A person of the client's own kind** (`acme-ui:alice` from a credential with `act_for` `acme-ui`) holds no operator role or grants. They may invoke actions (`POST …/actions/{provider}/{action}`), which the provider authorises as it would any caller, so a `human` gate's `responders` can name them. Any other route is `403 subject_not_permitted`: the client reads and lists as itself, without the header. A kind an installed package acts for itself (`slack`, say) can't be taken (`409 act_for_taken`).
- **An operator**, from a credential trusted to assert operator identities (`act_for` `operator`), is named as `operator:NAME`, with the highest role and every grant of that operator's active credentials, or sends their own credential (one the host issued, or an identity provider's token) in `Open-Conduit-Subject-Token` in place of a name. They may do what both they and the client may: the role is the lower of the two, and a grant reaches only scopes both cover. The owner's own `operator:local` is never a subject, and an operator with no active credential, or a token that doesn't authenticate, is refused (`403 forbidden_subject`, `401 subject_unauthenticated`).

A credential without `act_for`, a kind other than its own, or an execution's token, naming a subject is `403 forbidden_subject`. Rotating or revoking the client's own credential takes no subject. A subject's `Idempotency-Key`s are its own through that client: two people's equal keys are two requests.

## Envelopes

A success is `{"data": …}`. A failure is `{"error": {"code", "message", "request_id", "details"?}}` with an HTTP status to match: `400 malformed` or `invalid_filter`, `401 unauthenticated`, `403 forbidden_role`, `forbidden_scope`, `forbidden_subject` or `subject_not_permitted`, `404 not_found`, `409 revision_conflict`, `state_conflict` or `idempotency_conflict`, `422 invalid_request` or `invalid_config` (with `details`: each diagnostic's `path`, `code` and `message`), `503 unavailable` (retry), and `503 starting` from a daemon that holds its state but doesn't serve yet, whose message says what it is doing. Every response has an `X-Request-Id` header, the same as the error's `request_id`. Messages never carry a backend's or provider's own error text. When a `503` says only `storage or runtime unavailable`, the daemon's log has the error, under the same `request_id`.

## Requests that change something

A `POST` or `PUT` takes a JSON body (`Content-Type: application/json`, at most 1 MiB, or 14 MiB for an extension operation on `POST /v1/toolbelt/call`) and no query string. Unknown, duplicate and `null` fields are refused as `400 malformed`. A `DELETE` needs no body.

- **Idempotency.** An `Idempotency-Key` header (1 to 128 printable ASCII characters) makes a request safe to retry: the same key with the same body, within 30 days, returns the first response (with an `Idempotency-Expires-At` header) rather than doing it again, and the same key with another body is `409 idempotency_conflict`. A key belongs to one target as well: the same control or action under a used key on another Work, execution, Event or scope is `409 state_conflict` and does nothing, so give each target its own. Where the table says *required*, a request without one is `400 idempotency_key_required`. A named operator's keys are their own: two operators' equal keys are two requests.
- **Revisions.** A control on Work, an execution or a scope takes an optional `expected_revision` (a decimal string, from the record's `revision`). Given, the control acts only while the record is still at that revision (`409 revision_conflict` otherwise); omitted, it acts on the current one.
- **New Work.** `POST /v1/work` with `scope_id`, `kind`, `binding` and optional `context` starts Work, for example `{"scope_id": "eng", "kind": "manual.task", "binding": "claude", "context": {"schema": "operator.task.v1", "data": {"task": "Fix the login test"}}}`. A `kind` and a `schema` are names of your own with a namespace before a dot and no spaces, and a `context` needs both its `schema` and its `data`. A field that breaks this is `422 invalid_request`, with a message that names it.
- **Input to Work.** `POST /v1/events` with `scope_id`, a namespaced `type`, a `delivery_id` and optional `data` (`{"schema", "data"}`, both required, with a namespaced `schema`), `correlation_key`, `work_id` or `causation_id` sends an operator Event. Sending a used `delivery_id` again with the same scope, type, `work_id` and `correlation_key` is a retry and returns the first Event; with any of them different it is `409 state_conflict` and nothing is sent. Give `work_id` or `correlation_key`: with both, the Work must own the key, and one that no Work or another Work owns is `409 identity_conflict`. The scope's routes decide where it goes, and an Event with `work_id` that no route takes is that Work's next input all the same, so Work made with `POST /v1/work` takes follow-up input this way. Its `core.work.created` Event carries its `kind` and `context`, and an agent's turn shows the context, whole, as the task the operator gave: its `task`, else its `body` or `text`, else its data. It shows any other Event's `data.data`: its `body` or `text` as plain text, otherwise its fields as compact JSON. A message sent while a turn runs reaches that turn when the binding injects. See [routing](../../architecture/routing-lifecycle/).
- **Submitted includes.** `GET /v1/config/includes/{name}` reads a submitted include the config file declares (`{"name", "parent"}` in its `includes`): its `parent`, its `fragment_text` and its `hash`. `POST /v1/config/includes/{name}/apply` with `fragment_text` (or `fragment` as JSON) and that `expected_hash` replaces the include's scopes and publishes a new generation, within the executors, extension types and secret names the include allows (`not_allowed` otherwise), or answers `409 fragment_conflict` when someone applied to the include first. Applies to two includes never conflict, and neither stales a `POST /v1/config/apply`. `POST /v1/config/includes/{name}/validate` with the same fragment checks it without applying it, and lists as `ends_work` the unfinished Work the apply would end. A diagnostic at `fragment/…` is in the fragment; one at `config/…` is in the rest of the configuration, which the fragment may still have caused (by clashing with a scope ID, say). See [submitted includes](../../architecture/config-management/#submitted-includes).
- **Secrets.** `PUT /v1/secrets/{name}` with `{"value": "…"}` stores or replaces a value in the daemon's secret store and answers with the `reference` a config reads it with in `secret_refs` (`keyring:NAME`, `file:NAME` or a provider store's reference such as `aws-sm:open-conduit/NAME`; `stored:NAME` reads the same value without naming the store). It goes where `settings.secret_store` says; without it, in the platform keyring, or the owner-only secrets file beside the config when no keyring is usable (`fell_back`). `"store": "keyring"`, `"file"` or a writable provider scheme picks one; a provider store is written through the package that serves the scheme, which decides where the name goes. The daemon policy's `secret_schemes` hold for writes (`422 policy_denied`). `stored:NAME` reads the secrets file, then a provider store, then the keyring, so a write one of them would shadow is refused (`409 secret_in_file`, `409 secret_in_provider`) and a default write of a name the file or a provider holds goes there. A provider that can't store answers `503 provider_unavailable`, `422 provider_read_only` or `502 provider_refused` with its safe code. `GET /v1/secrets` lists each name with its `store`, `reference`, whether it `resolves` now (else its `failure` code), the `referenced_by` pointers in the active config that read it, what each belongs to (`used_by`: a connection or scope, its ID and name, and the name it reads the secret as) and whether `DELETE` would remove it (`removable`), with the `default_store` (`settings.secret_store`'s scheme, `""` for the keyring with the file as fallback). It knows the secrets file's names, the names stored in the keyring or a provider through the API, and every `stored`, keyring, file or provider reference the active config makes (a `stored:` reference is listed against the entry it reads, or on its own row until a value exists); a keyring entry stored only by `open-conduit secret set` and not referenced is not listed. `DELETE /v1/secrets/{name}` removes the name from every store, a provider's through its package, and is refused with `409 secret_in_use` (each referencing pointer in `details`) while the active config reads it. A secret an extension keeps as part of a [sign-in](#sign-in-to-a-service) says so in `kept_by`, and can't be written here (`409 secret_kept`). `POST /v1/secrets/{name}/refresh` with `{}` tells the daemon the value was changed other than through it, in the keyring or the secrets file, so it reads it afresh instead of answering with one it holds; `open-conduit secret set` does so after it writes either. A value is never logged, kept for replay or returned, so these routes take no `Idempotency-Key`; each call is recorded by name in the daemon's log as an `operator.*` record ([observability](../../architecture/observability-history/)).

## Where to send webhooks

`GET /v1/addresses` lists where an outside service sends what each configured entry takes: the URL a person pastes into it. Each item has the `extension`, the `source` (the entry, such as `sentry/ops/errors`), its `scope_id`, a `name` when the entry has several, the `url`, and the `path` the daemon's webhook listener serves. `url` is absent while the daemon knows no public address for the listener. `senders` are who is connected, each an `id` and `since` when: absent when the extension can't tell, and empty when nobody is yet. `unavailable` names the extensions that couldn't be asked just now.

An address with `"secret": true` is enough on its own to send to, so the list leaves out its `url` and `path`. `POST /v1/addresses/{source}/reveal` (admin) with `{}`, or the item's `{"name": "…"}`, answers with that one address. The daemon writes the audit record before it answers, keeps no copy of the answer, and works the address out again each time it is asked. `422 secret_unavailable` means the entry's secret doesn't resolve.

## What a field can name

Some fields of an extension entry's config name things by the outside service's own IDs. `GET /v1/scopes/{scope}/extensions/{type}/{name}/choices/{field}` lists what one of them can name, so a client can offer a person the names. `{type}` and `{name}` are the entry's in the scope's config, so `/v1/scopes/support/extensions/slack/helpdesk/choices/channels` lists the channels the bot of the `slack` entry `helpdesk` is in, whether or not the entry's `channels` has them yet. It answers `{"items": [{"value", "name", "private"}], "truncated"}`: `value` is what the field takes, `name` what people call it (`""` when it has no name), and `private` whether the service shows it only to some of its people. The answer isn't paged: it holds at most 1000, and `truncated` is true when there are more.

The extension asks the service each time, with the entry's own credential, which never leaves the daemon. The read changes nothing. An empty `items` means there is nothing to name; a service that couldn't be read is always an error:

| Answer | When |
| --- | --- |
| `404 not_found` | The scope has no such entry, or the extension can't list that field |
| `409 scope_inactive` | The scope is disabled |
| `502` with the extension's own code | The service refused or couldn't be reached. For Slack: `slack_<error>` with Slack's error name (`slack_missing_scope`), `credential` for a bot token that can't be read or was refused, `rate_limited`, `http_<status>` and `slack_unreachable` |
| `503 unavailable` | The extension didn't answer in time. Retry |

## Run a probe

An extension can offer read-only probes that find out what a configuration needs to know. `POST /v1/probes/{probe}` (admin) runs one by its full name with `{"args": {…}, "secrets": {…}}` and answers `{"command", "output"}`, where `output` has the probe's own shape. `args` are strings. `secrets` maps a name the arguments use to a reference such as `stored:crm_token`, for a probe that takes them; the daemon resolves each for that one run, and a value in its place is `422 not_a_reference`. `scope_id` is for a probe that reads through a connection, and is the scope that is granted it.

`mcp.server` lists what an MCP server offers. For a server no entry names yet, give `url`, and optionally `bearer_secret` (the name of a secret in `secrets`), or `oauth_secret` for one that holds a [sign-in](#sign-in-to-a-service), and `headers` and `secret_headers` (each a JSON object, as text, of what an `mcp-http` entry takes there). For an entry that exists, give `scope` and `entry` alone. Its `output` has:

- `version`, the MCP revision the server speaks;
- `tools` and `events`, each as an entry's `tools` and `events` take it, with an `operation` when the server's name can't be one and, for an existing entry, the settings it already has;
- `unusable`, `[{"kind", "name", "reason"}]`: what no entry can take, and why;
- `changes`, for an existing entry alone: `[{"kind", "name", "change", "approved", "current"}]`, what the server has `added`, `removed` or `reworded` since the entry was approved. `approved` and `current` each have the `description`, `input_schema` and, for an event, `payload_schema`, and are absent where there is none.

| Answer | When |
| --- | --- |
| `404 not_found` | No installed extension offers the probe |
| `422 invalid_input` | An argument is missing or wrong |
| `422 secret_unavailable` | A reference in `secrets` doesn't resolve |
| `502` with the probe's own code | It ran and failed. For `mcp.server`: `no_answer`; `token_refused`; `token_needed` (it was sent no credential and wants one); `needs_oauth` (it was sent none and offers an OAuth sign-in, though it may take a token too); `not_mcp`; `sign_in_needed` (the sign-in it was given has ended); `redirected` (no redirect is followed); `address_refused` (`url` leads to a private address); and `failed` for anything else |

## Sign in to a service

An extension can act as a person who signed in to an outside service, such as an MCP server that takes only OAuth. An application has people sign in at its own web address with three calls, all `admin`:

1. `POST /v1/sign-ins/{name}` with `{"kind", "args", "redirect_uri"}` starts one, and answers `{"name", "url", "state", "expires_at"}`. `{name}` is the stored secret to keep it under. `redirect_uri` is a page of yours, `https` or a loopback address, with no query. Send the person's browser to `url`, and remember `state` in their session.
2. The browser comes back to `redirect_uri` with a query. Check that its `state` is the one in that person's session: without that, somebody could have another person finish a sign-in they started.
3. `POST /v1/sign-ins/{name}/complete` with `{"query": "…"}`, the query string as it came, finishes it. A config then reads the sign-in as `stored:NAME`.

`GET /v1/sign-ins` lists each with its `state` (`pending`, `signed_in` or `ended`, with the `reason`), the `service` it is to, `signed_in_by`, `signed_in_at` and what in the active config uses it (`used_by`). `signed_in_by` is the operator whose token made the call, or [who they act for](#acting-for-someone). To sign in again, start one under the same name: the one in use goes on working until the new one is completed. `DELETE /v1/sign-ins/{name}` revokes it where the service allows that, and forgets it. No answer holds a token.

For `mcp.server`, `args` takes the server's `url`, and optionally `client_id`, `client_secret` (the name of a secret in `secrets`, which maps it to a reference) and `scopes`. Leave `args` out to sign in again to the same server. An `mcp-http` entry uses the sign-in through `oauth_secret`, and so does the `mcp.server` [probe](#run-a-probe). A sign-in stays when the entry that used it leaves the config, so offer people a way to disconnect one, with `DELETE`. One that no entry has named for 28 days is revoked and forgotten.

| Answer | When |
| --- | --- |
| `404 not_found` | No installed extension offers that `kind`, or keeps a sign-in of that name |
| `409 secret_exists` | Another stored secret has the name |
| `409 secret_in_use` | The active config reads the sign-in, so it can't be deleted |
| `422 invalid_redirect` | `redirect_uri` is neither `https` nor a loopback address, or has a query |
| `422 invalid_input` | An argument is missing or wrong |
| `502` with the extension's own code | The service refused or couldn't be used. For `mcp.server`: `no_sign_in` (the server offers none); `sign_in_unsupported`; `needs_client` (register a client for your `redirect_uri` at the service, and give its `client_id`); `sign_in_expired` (no sign-in under way matches the query, so start again); `sign_in_declined` (the person said no); `sign_in_failed`; and the codes of its [probe](#run-a-probe) |
| `503 unavailable` | The extension didn't answer in time. Retry |

## What doctor found

`GET /v1/doctor` answers `{"state", "checks"}`: `state` is the worst check's status, and each check has a `name`, a `status` (`ok`, `info`, `warn` or `fail`) and a stable `code`, with a `detail` and `items` in words for a person. An extension's check may add `data`, `{"schema", "data"}`, for a program: the extension defines the schema, and the daemon passes it on as it is. With `check_secrets=true`, `chat-completions-auth` gives [the spending limit each OpenRouter key has now](../../guides/chat-completions/#check-the-key) that way.

## Audit ledger

The daemon keeps a durable audit ledger of administrative calls: who made each, what it acted on and how it ended. Every call that changes something (`POST`, `PUT` and `DELETE`, except a route trace, config validate and an execution's toolbelt calls) is recorded with its outcome, `ok` or the error code it was refused with. So is every operator request refused for its role, scope or subject (`403`), reads included. A request refused for its credential (`401`) on any route, the toolbelt's included, is recorded as that refusal, up to 10 a minute for each client, execution socket and the owner's socket, and 100 a minute across them all. Past those 100, one `core.auth.refusals` record at the end of the minute says how many more there were (`detail` has `count`, and `since`, the time of the first). A throttled request (`429`) has no record of its own, only its place in that count. A control or action is recorded with the Event it made, by that Event's type and ID. A config apply is recorded in the transaction that publishes its generation, and a credential issued, rotated or revoked in the transaction that changes it. A secret stored or a release installed is recorded once the call returns. Successful reads are not recorded.

`GET /v1/audit` (admin) reads it in sequence order: `after` a sequence (0 from the start) and `limit` (1 to 1000, 1000 by default) give `{"records": [{"sequence", "at", "actor"?, "via"?, "action", "target"?, "outcome", "event_id"?, "detail"?, "prev"?, "hash"}], "next_after"}`. Sequences are decimal strings and run 1, 2, 3 with no gaps. `action` is the route (`POST /v1/config/apply`) or the Event's type, `target` is what the call acted on (`work/ID`, `credential/TOKEN_ID`, `secrets/NAME`), and `detail` holds facts that are never secret, such as the generation an apply made, or the ID of a revoked credential someone tried. A record whose credential was refused has no `actor`. An exporter streams the ledger by asking again with `after` set to `next_after`, and resumes from the last sequence it holds after a restart. Each record's `prev` is the `hash` of the record before it, and its `hash` is a SHA-256 over every other field. A copy can then show a missing, reordered or rewritten record (`domain.VerifyAuditChain` checks a page).

## IDs in paths

IDs are opaque and often contain `/` (`manual/…`, `work/…`, `manual/…/attempt/1`). Percent-encode the whole ID as one path segment: `GET /v1/work/manual%2F3f2a…`. An unencoded `/` makes another path, usually `404 not_found`.

## Lists

A list returns `{"items": […], "next_cursor": …}` (the Work list adds `total`). `limit` is 1 to 200 (50 by default). Pass `next_cursor` back as `cursor`, with the same filters, for the next page, until it is empty. A cursor is opaque, belongs to its list and filters, and expires after 15 minutes (`410 cursor_expired`: start again). Each filter is given at most once; an unknown or repeated one is `400 invalid_filter`. `with` adds to each item what its own endpoint returns: `GET /v1/work?with=actions,panels,runs` (any of the three; `limit` at most 50 with it) and `GET /v1/events?with=route`. `GET /v1/scopes?may=ROLE` (`view`, `operate`, `configure` or `admin`) keeps only the scopes the caller holds that role in, through a daemon-wide role or a grant, so a client can offer what the daemon would allow: the web view's Start Work form lists `may=operate`. It narrows the list and grants nothing; each call is still checked.

To follow what runs use, read `GET /v1/events?type=core.execution.usage&after_sequence=N` and keep the last `sequence` you read. Unlike a `cursor`, that number never expires and survives a restart, and each record is read exactly once. Each record's `data` (schema `core.execution.usage.v1`) is what one landed result added: `work`, `execution`, `scope`, `binding`, `executor`, `segment`, `started_at`, `ended_at`, `container` (for a containerised segment: `provider`, `image`, `digest`, `id`, its planned `cpus` and `memory` as its binding wrote them, absent when unset, and its machine's `size`: `cpus`, `memory_bytes` and a `source` of `provider` (what the provider reported it provisioned), `requested` (the binding's limits) or `unknown` (neither)), `amounts` by unit, and the executor's `attribution`: the `model`, and `billing`, which is `plan` for a turn on a subscription (its cost is an estimate at API prices that nobody was charged), `metered` for one on a key, and absent when the executor can't tell; and `price`, whose prices its cost is worked out from: `provider` for those the model's provider lists, `provider-max` for the most that list allows when the price depends on something about a request that isn't known, and `agent` for those the agent itself knows. An attempt's records sum to its `usage`. A `cost` amount is the executor's own figure and may not be what anyone is billed.

## Endpoints

| Method | Path | Role | Target | Idempotency-Key | Filters |
| --- | --- | --- | --- | --- | --- |
| `GET` | `/v1/health` | view | any | – | – |
| `GET` | `/v1/capacity` | view | daemon | – | – |
| `GET` | `/v1/plan-usage` | view | list | – | – |
| `GET` | `/v1/usage` | view | list | – | – |
| `GET` | `/v1/quiescence` | view | daemon | – | – |
| `POST` | `/v1/quiescence/stop` | operate | daemon | optional | – |
| `GET` | `/v1/drain` | view | daemon | – | – |
| `GET` | `/v1/portability` | admin | daemon | – | – |
| `POST` | `/v1/drain` | operate | daemon | optional | – |
| `DELETE` | `/v1/drain` | operate | daemon | optional | – |
| `POST` | `/v1/backups` | admin | daemon | optional | – |
| `GET` | `/v1/backups/{id}` | view | daemon | – | – |
| `GET` | `/v1/schema` | view | any | – | – |
| `GET` | `/v1/scopes` | view | list | – | `parent_id`, `enabled`, `may` |
| `GET` | `/v1/scopes/{id}` | view | scope | – | – |
| `GET` | `/v1/work` | view | list | – | `scope_id`, `state`, `kind`, `parent_id`, `key`, `source`, `executor`, `updated_after`, `q`, `sort`, `with` |
| `GET` | `/v1/work/facets` | view | list | – | `scope_id`, `state`, `kind` |
| `GET` | `/v1/work/{id}` | view | work | – | – |
| `GET` | `/v1/work/{id}/actions` | view | work | – | – |
| `GET` | `/v1/scopes/{id}/actions` | view | scope | – | – |
| `GET` | `/v1/work/{id}/panels` | view | work | – | – |
| `GET` | `/v1/work/{id}/flow` | view | work | – | – |
| `GET` | `/v1/work/{id}/continuity` | view | work | – | – |
| `GET` | `/v1/work/{id}/terminal` | operate | work | – | – |
| `GET` | `/v1/work/{id}/config-candidate` | view | daemon | – | – |
| `GET` | `/v1/pages` | view | daemon | – | – |
| `GET` | `/v1/extensions` | view | any | – | – |
| `GET` | `/v1/addresses` | view | list | – | `scope_id` |
| `POST` | `/v1/addresses/{id}/reveal` | admin | daemon | – | – |
| `POST` | `/v1/probes/{probe}` | admin | daemon | optional | – |
| `GET` | `/v1/sign-ins` | admin | daemon | – | – |
| `POST` | `/v1/sign-ins/{id}` | admin | daemon | – | – |
| `POST` | `/v1/sign-ins/{id}/complete` | admin | daemon | – | – |
| `DELETE` | `/v1/sign-ins/{id}` | admin | daemon | – | – |
| `GET` | `/v1/scopes/{id}/panels` | view | scope | – | – |
| `GET` | `/v1/scopes/{id}/extensions/{type}/{name}/choices/{field}` | view | scope | – | – |
| `GET` | `/v1/scopes/{id}/route/samples` | view | scope | – | – |
| `GET` | `/v1/events` | view | list | – | `scope_id`, `work_id`, `key`, `type`, `after_sequence`, `sort`, `with` |
| `GET` | `/v1/events/{id}` | view | event | – | – |
| `GET` | `/v1/events/{id}/route` | view | event | – | – |
| `GET` | `/v1/executions` | view | list | – | `scope_id`, `work_id`, `state` |
| `GET` | `/v1/executions/{id}` | view | execution | – | – |
| `GET` | `/v1/waits` | view | list | – | `scope_id`, `work_id`, `execution_id`, `state` |
| `GET` | `/v1/waits/{id}` | view | wait | – | – |
| `GET` | `/v1/runs` | view | list | – | `scope_id`, `work_id`, `state`, `executor_binding`, `executor`, `work_kind`, `outcome`, `sort` |
| `GET` | `/v1/runs/{id}` | view | execution | – | – |
| `GET` | `/v1/runs/{id}/live` | view | execution | – | – |
| `GET` | `/v1/doctor` | view | daemon | – | – |
| `GET` | `/v1/config` | view | daemon | – | – |
| `GET` | `/v1/config/export` | admin | daemon | – | – |
| `GET` | `/v1/artifacts` | view | list | – | `work_id`, `execution_id`, `kind` |
| `GET` | `/v1/artifacts/{id}/content` | view | artifact | – | – |
| `POST` | `/v1/events` | operate | body scope_id | required | – |
| `POST` | `/v1/work` | operate | body scope_id | required | – |
| `POST` | `/v1/work/{id}/cancel` | operate | work | required | – |
| `POST` | `/v1/work/{id}/retry` | operate | work | required | – |
| `POST` | `/v1/work/{id}/wake` | operate | work | required | – |
| `POST` | `/v1/work/{id}/rebind` | operate | work | required | – |
| `POST` | `/v1/work/{id}/hold` | operate | work | required | – |
| `POST` | `/v1/work/{id}/interrupt` | operate | work | required | – |
| `POST` | `/v1/work/{id}/release` | operate | work | required | – |
| `POST` | `/v1/work/{id}/attach` | operate | work | required | – |
| `POST` | `/v1/work/{id}/clear-continuity` | operate | work | required | – |
| `POST` | `/v1/work/{id}/erase` | admin | work | optional | – |
| `POST` | `/v1/work/{id}/container-attach` | operate | work | required | – |
| `POST` | `/v1/work/{id}/container-detach` | operate | work | required | – |
| `POST` | `/v1/work/{id}/actions/{provider}/{action}` | operate | work | required | – |
| `POST` | `/v1/scopes/{id}/reconcile` | operate | scope | required | – |
| `POST` | `/v1/scopes/{id}/route/trace` | view | scope | optional | – |
| `POST` | `/v1/scopes/{id}/actions/{provider}/{action}` | operate | scope | required | – |
| `POST` | `/v1/executions/{id}/cancel` | operate | execution | required | – |
| `POST` | `/v1/events/{id}/skip` | operate | event | required | – |
| `POST` | `/v1/events/{id}/reroute` | operate | event | required | – |
| `POST` | `/v1/config/validate` | view | daemon | optional | – |
| `POST` | `/v1/config/apply` | admin | daemon | required | – |
| `GET` | `/v1/config/includes/{id}` | view | include | – | – |
| `POST` | `/v1/config/includes/{id}/validate` | configure | include | optional | – |
| `POST` | `/v1/config/includes/{id}/apply` | configure | include | required | – |
| `GET` | `/v1/audit` | admin | daemon | – | `after` |
| `GET` | `/v1/secrets` | admin | daemon | – | – |
| `PUT` | `/v1/secrets/{id}` | admin | daemon | – | – |
| `DELETE` | `/v1/secrets/{id}` | admin | daemon | – | – |
| `POST` | `/v1/secrets/{id}/refresh` | admin | daemon | – | – |
| `POST` | `/v1/releases/install` | admin | daemon | optional | – |
| `POST` | `/v1/auth/rotate` | operate | any | optional | – |
| `GET` | `/v1/auth/operators` | admin | daemon | – | – |
| `POST` | `/v1/auth/operators` | admin | daemon | optional | – |
| `POST` | `/v1/auth/revoke` | operate | any | required | – |
| `GET` | `/v1/auth/issuers` | admin | daemon | – | – |
| `PUT` | `/v1/auth/issuers/{id}` | admin | daemon | optional | – |
| `DELETE` | `/v1/auth/issuers/{id}` | admin | daemon | optional | – |
| `POST` | `/v1/toolbelt/call` | execution | execution token | optional | – |
| `GET` | `/v1/toolbelt/guidance` | execution | execution token | – | – |
| `GET` | `/v1/toolbelt/serving` | execution | execution token | – | – |
| `POST` | `/v1/toolbelt/files` | execution | execution token | – | – |
| `GET` | `/v1/toolbelt/files/{id}` | execution | execution token | – | – |
| `POST` | `/v1/toolbelt/git` | execution | execution token | optional | – |
| `DELETE` | `/v1/toolbelt/git/{id}` | execution | execution token | optional | – |
| `GET` | `/v1/toolbelt/git/{id}/{id}` | execution | execution token | – | – |
| `POST` | `/v1/toolbelt/git/{id}/{id}` | execution | execution token | – | – |
