---
title: "Toolbelt authority and local management"
description: "Who may do what: how Open Conduit authorizes an execution's toolbelt calls and an operator's management calls."
---

The toolbelt is how a running execution asks Open Conduit for outcomes, and the management API is how an operator controls the daemon.
This page describes who may do what through each.
Together they implement the toolbelt authority of [B03](../extensions/) and the configuration, secrets and management API of [B05](../config-management/).

## Toolbelt authority

An execution calls the toolbelt with a token of its own.

- **A token is one turn's authority.**
  Each start, recovery and resume issues a fresh token and revokes the execution's older ones.
  It expires by the attempt's deadline.
  Only its digest is stored.
- **Every call is checked where it is served, reads included.**
  The token must be live, and the call must name only its own Scope, Work and execution.
  The execution must hold its lease, and it and its Work must be running.
  The operation must be registered and in the grant the attempt started with.
- **The current configuration can only narrow a grant.**
  It is asked on every call, so disabling a Scope or removing an operation takes effect at once, on runs already going.
- **A run speaks only for itself.**
  The host sets an emitted Event's source, Work and cause, and refuses a forged one or an Event family the run isn't granted.
  A run can create child Work only of the kinds its binding grants, and cancel only its own Work's unfinished children ([child Work](../routing-lifecycle/#child-work)).
- **Extensions see who is calling, never the token.**
  An operation's handler is given the authority the host has checked.

A call that only reads doesn't wait for the store's writer, however busy it is, unless its answer has to be kept for a request ID.

### Refusals

A refused call tells an executor only what it can act on:

| Answer | Meaning |
| --- | --- |
| `403 authority_released` | The run already declared a wait or its outcome, so its turn is over. |
| `503 authority_recovering` | The host slept or stalled past the lease and is restoring this run's authority. The call did not run, so make it again with the current token. |
| `422` with a code of its own | The operation or a [gate](#gates) refused, and says why. |
| `422 capability_only` | The operation answers only the host's own calls, such as [git's sign-in](#git-transport). |
| `403 undeclared` | The operation or Event family isn't registered, or the run may not emit it. |
| `403 forbidden` | Any other refusal of authority. |

The `os` command retries `authority_recovering` by itself for up to 30 seconds, with the same request ID.
It also waits up to 10 minutes for a daemon that is restarting, so a call made during an upgrade is answered by the next daemon.
An executor whose agent gives up on a tool call sooner than that must raise its limit (`extension.MaxToolCall`).
One whose agent can end its turn with a call still unanswered must fail that turn, because the call may never have reached the host.
The host never says "recovering" once an extension's handler has started, because its effect may have happened.

Each refusal of a genuine token is recorded as `toolbelt.rejected`.
Its `toolbelt.result` is `refused` when the operation refused with a code of its own, and `failed` only for an unexpected error.
The daemon's log has that error, or names the extension's log that does.
For a refusal of authority, `toolbelt.refusal` says which check refused it:

- `config_drift`: the binding's own playbook uses the operation but the configuration doesn't grant it, which is the operator's to fix.
- `not_granted`: the run reached outside its grant.
- `lease_lost`, `token_ended` or `not_running`: the run's authority had ended.

### Retrying a call

- **A request ID makes a retry safe.**
  The same ID, operation and input from the same execution returns the first result, and different input is refused.
  Results are kept while the execution can still ask.
  A result that holds a credential is never kept.
- **An extension's handler can run twice.**
  If the host crashes between the handler's effect and recording its result, the retry runs it again.
  Handlers must therefore be idempotent on the request ID ([extension protocol](../extension-protocol/#operation-handlers-and-request-ids)).
- **A wait or an outcome ends the run's authority, and only that same call is answered after it.**
  Made again with the same input, it returns the first answer, so a caller that lost the answer learns that it landed.
  A `wait` with a timeout needs the same request ID too.
- **A call made again without a request ID says so, with `"retry": true`.**
  The host makes it only where that can't do anything twice.
  Otherwise it refuses with `422 call_interrupted`, because it can't tell whether the first one finished.

A declared wait or outcome is only a request.
It takes effect when the host sees the executor finish or suspend its turn, because the request doesn't prove that a process stopped ([timers and waits](../timers-waits/#waits)).

### Gates

An extension can put an operator's policy, such as a person's approval, in the host's path.
The host asks every gate before it runs another extension's operation.
Builtin operations pass no gate, and an extension's gate isn't asked about its own operations.

An installed package needs the `operation.gate` permission, which the operator sees at install.
It is asked only about calls in the Scopes it is configured for.

A gate gives one of three answers:

- **Let the call through.**
  The operation runs once every gate has agreed.
- **Park the caller.**
  The operation doesn't run, the turn ends, and the Work waits for what the gate named.
  When it resumes, it makes the call again.
- **Refuse.**
  The caller sees the gate's reason and keeps its authority for other calls.

**Gates fail closed.**
A gate that crashes, times out or answers with nonsense refuses the call as `gate_failed`.
The call's record names the gate that parked or refused it.

The `human` extension's [approval gates](../../workflows/human-decisions/#approval-gates) work this way.
A [start gate](../execution-scheduling/#start-gates) is asked before a Work's first attempt starts, by the scheduler.

### Execution endpoints

Each execution that uses the toolbelt has a run directory of its own, holding a Unix socket and its current token.

- **A socket serves one execution.**
  Another execution's token is refused there, and so is an operator's credential.
  Only toolbelt routes exist on it; any other path is `404`.
- **Only the daemon's own user can open it.**
  The socket and its directory are owner-only, and the host refuses a directory that isn't.
- **A token is replaced in place.**
  The file is swapped by a rename, so mount the token's directory into a sandbox, never the file: a mount of the file keeps the old token.
- **A run can be refused on the record until it has stopped.**
  The run directory outlives a timeout or cancel until the host confirms that the process stopped.
  A call made in between reaches the host and is refused there.
- **It survives a restart.**
  The next daemon serves the socket again, with a fresh token, when it adopts the attempt.

The run request gives the executor the endpoint and the token file, along with the directories that hold `os` and the playbooks, so an executor needn't guess where they are.
An executor that speaks to the endpoint itself uses these routes:

| Route | Purpose |
| --- | --- |
| `POST /v1/toolbelt/call` | Call an operation. |
| `GET /v1/toolbelt/guidance` | The granted operations: `granted` names each one the model may call, beside the guidance, summary, input and `answers` of those that have them. |
| `GET /v1/toolbelt/serving?capability=` | Which granted operations serve a capability. |
| `POST /v1/toolbelt/files?name=`, `GET /v1/toolbelt/files/{id}` | Send a file to name in a call, or read one the execution holds, up to 1 GiB ([toolbelt files](../extension-protocol/#toolbelt-files)). |
| `/v1/toolbelt/git` and below | The [git transport](#git-transport), which `os git-remote` speaks. |

A Unix socket's path is limited to about 100 bytes.
When the state directory's path is too long, the socket goes under `/tmp/open-conduit-<uid>` instead, owner-only too.
If that is too long as well, the attempt fails with `toolbelt endpoint unavailable`, and the error asks for a shorter state directory.

### Git transport

A run's git never holds a credential for a host that an extension serves this way.
The daemon signs git's requests in itself, over the execution's socket, so git works the same on the host, in a sandbox and in a container.

- **The credential stays in the daemon's memory.**
  The daemon asks the operations the run is granted that serve `git.credential`, and keeps the answer until the git command ends, the credential expires or an hour passes.
  Git is given only an opaque session.
- **The run can't ask for the credential itself.**
  Only the host can make the call that is answered with it.
  Any toolbelt request that asks for a capability is refused.
- **One sign-in serves one git command.**
  [Gates](#gates) apply to it, so an approval covers that command and no other.
  While a gate holds the sign-in, git prints the gate's instruction.
- **The daemon is not a proxy.**
  It forwards only git's fetch and push, only to the repository the session was opened for, and follows no redirect.
  On each request it checks again that the token is live and the grant still stands.
- **Without a credential, git goes direct.**
  A repository no granted operation gives a credential for is reached unsigned, by git itself, within whatever network the sandbox allows.
  If that fails, git also prints why there was no credential, in the extension's words: for GitHub, how an operator can [let the run read it](../github-extension/#git-as-the-bot).
- **SSH addresses mostly stay on SSH.**
  An extension names the repositories whose `git@host:` and `ssh://git@host/` addresses come through the transport too, and the daemon signs in to those over `https`.
  Git matches only the start of an address, so `acme/shared` also brings `acme/shared-tools`; without a credential, `os` connects it with git's own SSH command, as git would have.

If the daemon is slow to answer, `os git-remote` asks again for the session and the repository's refs, which change nothing.
If the daemon restarts, it opens a new session and goes on.
It never sends a push again once that push may have reached the repository.

A run launched before 6.3.0 and adopted after an upgrade still has the old git configuration.
Its git command fails to sign in, and the error gives the options to run it again with.

### Registered operations

- **An extension owns its namespace.**
  Every operation it registers is `<its name>.<something>`, and any other is refused, whatever order extensions load in.
  One extension therefore can't take the calls meant for another.
- **A clash registers nothing.**
  A repeated name, or a builtin's, refuses the whole registration and names the operation.
- **A sealed Event can be trusted.**
  An extension can seal an Event family so that only its own operations emit it, after their checks.
  A run can't forge one with the builtin `emit`.
- **An entry's operations exist only where the entry is in effect.**
  From any other Scope they are undeclared, whatever the grant says ([entry operations](../extension-protocol/#entry-operations)).
- **Disabling an extension doesn't break a binding that grants its operations.**
  The binding keeps running, and calls to those operations are refused.

### Toolsets

An extension publishes toolsets: named sets of its operations for one role, such as `github.author`.
Granting the toolset rather than a copied list means that an upgrade which adds an operation to the role grants it too.

- **Granting.**
  An operations list takes an operation's name, a toolset as `@github.author`, or either with a leading `!` to take it back out.
- **An upgrade changes the next attempt.**
  The configuration keeps what the operator wrote, and each start of the daemon resolves it against the running release.
  Running attempts keep the grant they started with.
- **A typo fails.**
  A name that isn't registered is refused as `unknown_reference`, in a grant or a denial.
- **A toolset never widens a ceiling.**
  It is narrowed to what the Scope grants, and a child Scope's to its parent's.
  An operation named outright beyond the ceiling is refused.
- **A toolset only gains operations.**
  It holds only its own extension's operations and builtins.

The [operations reference](../../reference/operations/#toolsets) lists the bundled ones.

A playbook declares the operations it relies on.
`config check`, `config validate`, `config apply` and doctor's `grants` check warn, without failing the configuration, about three gaps:

- A binding whose playbook uses operations that the binding or its Scope doesn't grant.
- A list that names a toolset's earlier operations one by one, and so lacks what the toolset has gained.
  The warning gives the `open-conduit config set` command that grants the toolset.
- A binding that leaves `operations` out, so its agent may call nothing its Scope grants.
  An empty list says that is meant.

## Configuration and secrets

**Only an apply changes what runs.**
Editing the file does nothing until it is applied.
An apply checks the candidate's hash and the generation it was based on, saves the file, then publishes the new generation in one transaction.
A refused publish puts the file back, and a crash before the commit keeps the old generation.

**A Scope with open Work can't be removed or moved under another parent.**
The apply is refused as `scope_in_use`, which names the Work.

**At start, the committed generation wins over the file.**
If a new release can no longer validate that generation, a valid file replaces it and the daemon logs that; otherwise the daemon doesn't start.
The file is not used by itself when the daemon's policy refuses the generation, or when several hosts share the state: the daemon doesn't start, and says what the operator can do.
With no generation and no file, the daemon starts on the [default configuration](../setup-sessions/#a-fresh-install).

**Diagnostics never quote values.**
They give a place, a code and a remedy, and never a value or a secret's reference.

**A run gets only the secrets its binding selects.**
They are resolved just before each launch, and only if the current configuration still grants them.
A secret that can't be resolved blocks the attempt with a safe code.
A `cmd:` reference runs for at most 10 seconds, without Open Conduit's variables or a toolbelt, and its stderr is discarded.
[B05](../config-management/#secrets-and-process-environment) has the rules.

## Local management API

The daemon serves the API on a Unix socket that only its own user can open.
One daemon at a time holds the state directory, which must be owner-only.
The [HTTP API reference](../../reference/http-api/) lists each route with its role and target.

### Credentials

- **Every request needs a credential, and the two kinds never cross.**
  An execution's token is refused on the management socket, and an operator's on an execution's.
- **The owner's credential is always `admin` and never expires.**
  The daemon writes it to `private/operator.token` in the state directory, and it acts as `operator:local`.
  No other operator can revoke it, so nobody can lock the owner out.
- **`open-conduit auth recover` is the way back in.**
  With the daemon stopped, it revokes every operator credential the daemon issued and writes a new one for the owner.
- **`open-conduit auth add` issues a credential for a named operator.**
  The token is shown once and only its digest is stored.
  `--ttl` makes it expire.
  A name can have one active credential that never expires, and any number that do.
- **Rotating keeps what a credential may do.**
  It revokes the old one and returns a replacement with the same name, role, grants and expiry.
- **Revoking someone else's credential needs `admin`.**
  Rotating or revoking your own needs `operate`, daemon-wide or at any Scope.

### Roles and grants

| Role | Allows |
| --- | --- |
| `view` | Reads, route traces and configuration checks. |
| `operate` | Also controls and actions, sending Events, creating Work and opening a terminal. |
| `configure` | Also applying the fragment of a [submitted include](../config-management/#submitted-includes). |
| `admin` | Also applying and exporting the whole configuration, secrets, other operators, trusted issuers, the audit ledger, the portability report, backups and installing a release. |

- **The host checks the role where it serves the route**, before it reads or changes anything.
  A refusal is `403 forbidden_role`.
- **A role can be granted at a Scope.**
  It then covers that Scope and those beneath it, and nothing else.
  `admin` is only ever daemon-wide, because the configuration, secrets and operators belong to the daemon and not to a Scope.
- **A grant can't be stretched.**
  The host finds the Scope of what a request names before it acts, and before it replays an earlier answer.
  A record outside every grant is `403 forbidden_scope`, and one whose Scope isn't known yet is refused too.
  A list holds only what the grants cover, whatever its filters ask for.
  Work never changes Scope.
- **No configuration can grant a role.**
  Roles and grants are kept with the credentials, never in the configuration.

### Trusted issuers

An admin can trust an identity provider, so that its tokens are accepted as credentials (`open-conduit auth issuer set`).
A package verifies them; the bundled `oidc` package verifies signed OpenID Connect tokens.

- **The issuer says who; the admin says what.**
  A table maps the issuer's groups to roles and grants.
  Someone whose groups map to nothing is authenticated and may do nothing.
- **Names can't collide.**
  The operator is `operator:<issuer>:<subject>`.
- **It fails closed.**
  A token that no verifier accepts within five seconds, or that has no expiry, is `401`.
  The owner's own credential depends on no issuer, so it still works while the identity provider is down.
- **A change applies from the next request.**
  An accepted token is remembered until it expires, but changing or removing its issuer forgets it.
  Revoking a token at the provider may therefore take effect here only when the token expires.
- **Such a credential is renewed at its issuer.**
  Rotating it here is `409 not_rotatable`.

Why a verifier refused a token is recorded as `auth.credential_refused`; the caller sees only `401`.

### Acting for someone

A client that serves many people can hold one credential and name, on each request, the person it acts for ([how to](../../reference/http-api/#acting-for-someone)).

- **The credential must allow it.**
  `act_for` names the one kind of person it may act for.
  It can't be a kind that an installed package speaks for, so a client can never vouch for a Slack user, for example.
- **A person of the client's own kind has no role.**
  They may only invoke actions, which the action's provider authorises.
- **An operator acts with the lesser of two authorities.**
  A client trusted with `act_for: operator` can do only what both it and that operator may.
  The owner's `operator:local` can never be named, nor can an operator with no active credential.
- **Nothing falls back to the client's own authority** once a request names a person.
- **The client signs people in.**
  The daemon never runs a login.

### On the record

- **Only the host says who did something.**
  It takes the actor from the credential, and the client a person came through, and drops any such claim made elsewhere.
- **Every administrative call that changes something is in the [audit ledger](../observability-history/#audit-ledger)**, and so are refusals.

### Requests

- **An `Idempotency-Key` makes a control safe to retry for 30 days.**
  The same request returns the first answer, and a different one under the same key is refused.
  Keys belong to the operator, or to the person a client acts for, so equal keys from two people never meet.
- **Bodies are strict.**
  Unknown, duplicate and null fields are refused, and a body is limited to 1 MiB.
  An extension's operation takes up to 14 MiB on the toolbelt.
- **Errors carry safe codes**, never a backend's own text.
- **Cancelling fences first.**
  A cancelled execution loses its authority at once, and its Work is held until an operator retries it.
  Its process counts as stopped only once the host has confirmed it.

`open-conduit route --trace TYPE|SAMPLE --scope S` shows how the router would handle an Event now, and records nothing.
It gives each route's verdict and reason, the Work the Event would reach, and what else it would wake.
`route --samples --scope S` lists example Events to try.

[Operator setup](../operator-setup/#operator-controls) describes the controls.

### Clients

The API is published as an [OpenAPI 3.1 document](https://open-conduit.github.io/open-conduit/openapi/management-v1.json), generated from the routes and attached to each release.
[`@open-conduit/management`](https://github.com/open-conduit/open-conduit/tree/main/sdk/management) is a typed TypeScript client built from it.

The Go client and the CLI send a credential only to the endpoint they were given.
They use no proxy, follow no redirect and refuse plain `http://`.

A profile names a daemon for the CLI: its endpoint, where its token comes from and its TLS files, but never the token itself.
Naming another endpoint sets the whole profile aside, so one daemon's credential is never sent to another.
No flag takes a token's value, so it never shows in a process list.
The [CLI reference](../../reference/cli/) gives the flags, the environment variables and their order.

### Management listener

The daemon can also serve the API over TCP, for clients on other machines: `serve --management-addr HOST:PORT`.
It is off unless that is given.

**It never serves plaintext to the network.**
A half-configured listener, or a certificate that can't be read, stops the daemon at start.

- `--management-tls-cert` and `--management-tls-key` serve TLS 1.2 or later.
  A renewed certificate is picked up without a restart, and a half-written one leaves the last good one in use.
- `--management-client-ca` also requires a client certificate.
  It is a second factor and names nobody: a request still needs an operator's credential.
- `--management-trusted-proxy`, on `127.0.0.1` or `::1` only, serves plaintext to a proxy on the same machine that terminates TLS.
  The last address in its `X-Forwarded-For` is taken as the client.

Every check on the socket applies here too, with these differences:

- **The toolbelt isn't served.**
  Executions keep their own sockets.
- **What acts on the daemon's machine is refused** as `409 local_only`: attaching to Work or its container, and installing a release.
  Over `https://`, `open-conduit work attach` streams a terminal from the daemon instead.
  Run `open-conduit upgrade` on the machine itself.
- **Failed sign-ins are limited.**
  After 10 failures in a minute, a client's further failures are `429` until the minute ends, and the daemon logs it.
  A credential that authenticates is always served, so an attacker behind the same address can't lock an operator out.
- **Requests have time limits.**
  A request must arrive within a minute.
  A response has five minutes, except a download of an artifact, which lasts as long as its client keeps reading.
  A terminal is a WebSocket with a ping every 20 seconds, so a load balancer must pass upgrades and allow idle connections longer than that.

The listener doesn't make the daemon multi-tenant: what a request may do is its credential's role and grants.
The web view stays a client of the socket and binds only loopback; put it behind a proxy to reach it from elsewhere ([team guide](../../guides/team/#4-the-web-view-behind-your-own-sign-in)).
