---
title: "Configuration, secrets and local management"
description: "Decision B05: the version 1 config format, inheritance and reload, secret references, and the authenticated local management API."
---

This page records decision B05: the version 1 configuration format with its inheritance, reload and execution snapshots, secret references and how they resolve, and the local management transport, authentication and API.
It sits alongside [B02](../domain-storage/), [B03](../extensions/) and [B04](../runtime-semantics/).

The [JSON Schema](https://github.com/open-conduit/open-conduit/blob/main/docs/architecture/config.schema.json) specifies version 1, with [examples](https://github.com/open-conduit/open-conduit/tree/main/docs/architecture/examples/config).
Each extension package declares its own config types in its manifest, and the host validates their config through the package, offline as well as in the daemon.
For everyday use see the [configuration guide](../../guides/configuration/), the [HTTP API reference](../../reference/http-api/) and [toolbelt and management](../toolbelt-management/).

## Names, paths and precedence

**Binaries and paths.**
The operator binary is `open-conduit`, and the execution toolbelt binary is `os`.
On macOS and Linux alike:

| | Order of precedence | Default |
| --- | --- | --- |
| Config | `--config`, `OPEN_CONDUIT_CONFIG`, default | `${XDG_CONFIG_HOME:-$HOME/.config}/open-conduit/config.json` |
| State | `--data-dir`, `OPEN_CONDUIT_DATA_DIR`, default | `${XDG_STATE_HOME:-$HOME/.local/state}/open-conduit` |
| Socket | `--socket`, `OPEN_CONDUIT_SOCKET`, default | `management.sock` in the selected state directory |

- Config can't change the storage location on reload.
- Relative explicit paths resolve against the invoking process's startup directory and are canonicalised once.
- Extension path fields resolve against the config directory, unless their own documented schema explicitly uses an optional resource directory.
- There is no implicit checkout search: a folder's config is read only when the config file includes it ([included folders](#included-folders)).

**Files.**
State contains `conduit.db`, `artifacts/`, `private/`, `management.sock` and `runs/` (each execution's own toolbelt socket and token directory; see [execution endpoints](../toolbelt-management/#execution-endpoints)).

- Config, state and private directories are owner-only `0700`.
  Config, secret, auth and database files are `0600`, and so is the management socket.
- Unsafe ownership, symlinked private files or socket paths, and group or world access are refused, never silently trusted.
- State can't be shared with another instance.
  The daemon takes an exclusive lock before it touches the socket or database, and removes a stale socket only after the lock and ownership checks.
- If the default Unix socket path exceeds the platform limit, an explicit shorter absolute `--socket` is required.
  TCP is never bound silently.
- Unix is the only local transport, on macOS and Linux.
  Another platform needs an explicit equivalent contract before support is claimed.

**Fixed identifiers.**
The keyring service is `open-conduit`.
`file:name` indexes the config directory's `secrets.json`.
`OS_ENDPOINT`, `OS_TOKEN` and `os` are fixed toolbelt identifiers, independent of product naming.

**IDs.**
IDs and entry names in config are stable, secret-free identifiers matching `[a-z][a-z0-9_-]{0,62}`.
Scope IDs are persisted identity, not paths.
A Scope's `name` is a nonempty, secret-free display label, not restricted to that pattern, and may change without moving Work.
Renaming an ID is a remove and an add, subject to the live-reference rules below.
No ID, route, binding or artifact ID is interpolated into an unchecked filesystem path.

## Version 1 schema and inheritance

**Strictness.**
The config is JSON, with no YAML implicit types.

- All core objects reject unknown fields.
  Extension and executor `config` objects are opaque to core and strictly checked by their registered owner.
- Credentials belong only in `secret_refs`.
- Missing required fields, duplicate JSON keys or named list entries, bad types and explicit `null` are errors.
- A binding needs only `name` and `executor`; a route `name`, `handler`, `binding` and `active_policy`; an extension `name` and `type`.
  Their `requires`, `operations`, `secret_names` and `config` default to empty.
- Each diagnostic names its remedy: the nearest or allowed names for an unknown field, what is registered for an unregistered type, executor or provider, and the line and column for invalid JSON.
- Ordinary strings get no environment interpolation.
- An omitted optional field takes the schema default, and defaults are materialised before hashing and validation.
  Arrays keep their order; the order of object keys has no meaning.
- `version` must be exactly 1.
  Future unknown versions fail, and conversion is handled explicitly.

| Object | Meaning |
| --- | --- |
| `settings` | Concurrency of agent turns (default 4) and, separately, of jobs (`job_concurrency`, default 4; [scheduling](../execution-scheduling/#capacity-pools)); per-scope limit of open Work admitted (`admission_limit`, no default: unset is no cap; [admission](../execution-scheduling/#admission)); reconcile interval seconds (no default: unset, a source is read every 900, or as often as it asks while there is no webhook listener); execution timeout seconds (default 3600); kept executions per Work (default 20); days a finished Work's runs keep their content (`kept_finished_days`, default 14; [retention](../observability-history/#retention)); retry delays seconds (default `[300,600]`, giving three failed attempts in total; `[300,600,900]` explicitly selects four); positive causal depth and rate limits (defaults 32 and 128 per minute); usage `budgets` (none by default; [budgets](../execution-scheduling/#budgets)); and the Work to start before the rest when slots are short (`start_first`, none by default: the longest waiting starts first; [start order](../execution-scheduling/#start-order)). Timeout and retention are one model for all executors. |
| `connections[]` | Stable `id`, registered `type`, opaque nonsecret `config`, named `secret_refs`. Credentials never determine source identity. |
| `scopes[]` | Stable `id`, display `name`, optional parent, `enabled` (default true), optional stricter limits, optional `finish_first` (default false: whether the scope and its descendants finish started Work before they start new Work; [finish first](../execution-scheduling/#finish-first)), authorization ceiling, named bindings, routes and extension entries, and secret-reference overlays. At least one scope; no implicit root or executor. |
| `authorization` | Explicit connection IDs, operations (names, an extension's [toolsets](../toolbelt-management/#toolsets) as `@<name>`, and `!` denials), optional cross-scope `read_scopes` (waiting on another scope's events) and the optional `file_scopes` (filing issues in, and commenting on, another scope's tracker; `read_scopes` doesn't grant it). Root scopes default to empty grants. Omitted child authorization inherits; explicit child lists must be subsets of the parent's effective lists. It is a ceiling, never a grant to every execution. No wildcard or implicit sibling access. The optional `isolation: "required"` makes every binding in the scope run in a sandbox or container unless its executor runs no process ([requiring isolation](../sandboxes/#requiring-isolation)). Unlike the lists, a child keeps it even when it writes its own authorization, so neither a descendant nor an included folder drops it. |
| `bindings[]` | Name, registered executor, optional connection (granted by the scope authorization; its executions' toolbelt operations may act as it, through the extension that owns its type), mechanical `requires`, exact operation allowlist, names of scope secrets, optional resource descriptor (`provider`, opaque `config`) and optional `timeout_seconds` (1 to 2147483647), which replaces `settings.timeout_seconds` for its attempts with every executor. Optional `grants`: what the binding offers a Work beyond that, each a `name`, an optional `label`, `operations` within the scope authorization and executor `config` whose top-level fields replace the binding config's own ([binding grants](#binding-grants)). Executor config is replaced as a whole entry; there is no default agent. |
| `routes[]` | Name, registered deterministic handler, binding, active policy, optional explicit unsupported and error fallbacks (`queue` or `drop`), opaque handler config. No `coalesce` and no policy references or cycles. Drop still has an explicit binding, for auditable configuration. |
| `extensions[]` | Name, registered type, optional connection, opaque config, selected scope secret names. Ingress entries declare their source namespace inside their owner's schema. They bring events to the scope they are in, and its descendants don't inherit them. Resources are optional and acquired only for bindings requesting them. |

**Inheritance.**

- Parent references must exist and be acyclic.
- Effective `enabled` is the AND of a scope and its ancestors, and effective `finish_first` the OR.
- Scope limits may only narrow ancestors'.
  Global and all ancestor concurrency limits apply together, and so do a scope's and all its ancestors' admission limits.
- Bindings inherit by name, and the nearest **whole entry** wins.
- Routes use B04's stable slots: root to leaf, a same-name override replaces the whole route in its ancestor's slot, new names append, and the first match wins.
- Named extension config and scope `secret_refs` overlay by name, replacing the whole value and never merging recursively.
- Connection IDs are global definitions, usable only within the effective ceiling.
- An inherited extension or binding resolves against the descendant's effective secret names and ceiling, and must revalidate there.

**Disabling.**
Any named binding, route or extension can instead be `{ "name": "...", "disabled": true }`.
This tombstone masks the inherited entry without shifting its slot, and a descendant can explicitly replace that name again in the original slot.
Disabling a nonexistent name is refused, and so is a route that references a disabled binding.
A secret overlay value of `false` removes that secret name, and a descendant can explicitly restore it.
Effective config maps onto `domain.Scope` and adds no primitive.

**Validation** runs without network access, secret resolution or command execution, in this order: strict parse and schema, defaults, scope graph, inheritance, registration and owner schema checks, references and authorization, capabilities.

- It covers bindings, the optional interfaces they advertise, transport requirements, active policy controls and fallbacks, and resource providers.
- Workspace requires both the mechanical capability and a bound resource provider.
  No workspace, repo or agent is required otherwise.
- A missing capability with an explicit queue or drop fallback is valid only for the route's active policy.
  An explicit binding `requires.inject` still fails.
- Every requested operation must be registered and within the scope ceiling, and a route handler's requirements must be included in its binding.
- Connection and secret selection must be explicit.
- Owner validation must reject undeclared secret fields and literals in opaque config, and must not infer secret fields from string prefixes alone.

**Diagnostics.**
Owners (executors, route handlers, extension types, and resource, sandbox, container, tunnel and backup destination providers) validate their opaque config at load and apply.

- An owner that refuses with an `*extension.ConfigError` has each of its diagnostics reported at the field's full path, with its own code and message (`scopes/0/extensions/0/config/jobs/1/cron: invalid_cron: …`).
  [Config diagnostics](../extension-protocol/#config-diagnostics) gives the contract and its limits.
- Any other refusal is reported as `invalid_config` at the object, without echoing values.
- A binding config refused only with a grant applied is reported at the grant's `config` for a top-level field the grant sets, else at the binding's own `config`.
  Each message starts "with grant <name> applied".
- Errors contain safe JSON pointers, stable codes and remedies, for example `scopes/0/bindings/0/requires/inject: unsupported_capability: executor shell has no inject; select an inject executor or remove the requirement and set route unsupported_fallback=queue`.
- All independent failures are returned, in deterministic pointer and code order.
- Field values, the command text of secret references and underlying credential-provider errors are never echoed.

## Included folders

The config file's optional `includes` list names folders, each as `{ "path": "...", "parent": "<scope id>" }`.
`path` is absolute or relative to the config file's directory (no `~`), and `parent` is a scope defined in the config file itself.
Each folder keeps its scopes in `<folder>/.open-conduit/config.json`, as `{ "version": 1, "scopes": [...] }`.

That fragment has no `connections` or `settings` (so no package grant), its scopes carry no `secret_refs`, and its bindings no `pass_env`, so its references (and any `cmd:` they run) and the daemon variables a run may see stay in the config file.
It must be a regular file of at most 1 MiB, owned by the daemon's user, that no one else can write.
Others may read it.

The file and its folders are composed into one document before validation:

- **Scopes are appended.**
  A folder scope without a `parent` gets the include's parent.
  One with a `parent` must name the include's parent or another scope of the same folder.
  Every folder scope therefore inherits the ceiling, connections, secret names and any `isolation` requirement of a config file scope, and can only narrow them.
  A config file scope may not sit under a folder's scope.
- **A stored generation is self-contained.**
  It records each folder scope's folder as `source` and not the `includes` entry, so restoring it reads no folder.
  `source` is accepted only in a stored generation, never in the config file.
- **Executors adapt folder bindings.**
  An executor that declares it (`executors[].folder_config`; [extension protocol](../extension-protocol/)) is asked once for each binding from a folder, and the stored generation keeps the adapted config.
  A refusal, or a package that can't answer, rejects the binding config rather than storing it unadapted.
  The [Claude Code executor](../claude-code-executor/) runs a workspace-free binding in the folder and resolves relative `dir` and `plugin_dir` against it.
- **A missing folder doesn't invalidate the config.**
  When a folder or its config file doesn't exist, the committed generation's scopes from it are carried over with `enabled: false`: ingress, claims and timers stop, and Work, waits and history are kept.
  The rest of the configuration still validates and applies, and the fragment is read again on the next apply after the folder returns.
  A folder that was never applied, or one missing during an offline check, contributes nothing.
  `config check` warns about every missing folder.
- **Removing an include** drops its scopes, subject to the usual drain rule (`scope_in_use`).
- **Folder scopes route only their own entries' Events.**
  An Event is routed in the scope of the extension entry that observed it, with that scope's own and inherited routes.
  A folder scope's routes therefore never see a repository whose entry is in the config file's scope.
  To act on it (a review bot, say), the folder scope declares its own entry under its own namespace; for GitHub see [which scope routes an entry's events](../github-extension/#which-scope-routes-an-entrys-events).
- **Diagnostics point into the include.**
  Problems in a folder's scopes are reported at `includes/<i>/scopes/<j>/...`, and problems reading its file at `includes/<i>/path`.

## Submitted includes

Only an admin's apply reads a folder.
A **submitted include** delegates the authority to apply as well.
The config file declares one as `{ "name": "<name>", "parent": "<scope id>" }` in `includes`, in place of a `path`.
An include is a folder or submitted, never both, so its scopes have one authoritative source.
Its fragment is what a folder's would be, under the same rules: no connections, settings, `secret_refs` or `pass_env`, and every scope beneath the include's parent, which it can only narrow.
A team that needs a connection or secret asks the config file's owner for one, as a folder does.

- **What a fragment may use.**
  A submitted fragment comes from a team, and its bindings and entries can run what the team wrote as the daemon's user, with the secrets they select.
  A folder's fragment needs no such limit, because only an admin's apply reads it.
  So the include says what its fragments may use beyond what they inherit, and each list defaults to none:
  - `executors`: the executors its bindings may name;
  - `extension_types`: the types its extension entries may be;
  - `secret_names`: the inherited secret names those bindings and entries may select.

  By default, then, a fragment holds only routes to its parent's bindings, limits, a narrower ceiling and tombstones, which only narrow.
  Validation checks every submitted scope against its include (`not_allowed`), in the stored generation as well, so narrowing an include under a fragment that uses more refuses the config file until one of them changes.
  A route handler's config is the handler's to check, as it is anywhere.
  A folder include takes none of the three.
- **Who may apply it.**
  An operator holding `configure` on a scope covering the include's parent, daemon-wide or as a scoped grant ([toolbelt and management](../toolbelt-management/#local-management-api)).
  The config file's owner controls where a team attaches and its ceiling by choosing the parent, and who may apply there by issuing grants.
  A grant on the parent covers every include under it, so two teams that mustn't apply each other's fragments get a parent each.
- **Applying a fragment.**
  `POST /config/includes/{name}/apply` takes the fragment and `expected_hash`, the hash `GET /config/includes/{name}` gives for the include's current fragment.
  The host starts from the committed generation and not the config file on disk, so no folder is read and no unapplied edit goes live.
  It replaces the include's scopes with the fragment's, runs the full validation and publishes the result as the next generation, like any apply.
  The config file isn't written.
  Optimistic concurrency is per include: the apply is refused with `409 fragment_conflict` only when the include's fragment hash has moved, and if another apply commits while it validates, it composes again against that one.
  Two teams never conflict.
- **A config file apply keeps them.**
  Each submitted include's scopes are carried over from the committed generation, with its top scopes moved under the include's parent if the file has moved it.
  Removing the include drops its scopes.
  The drain rule (`scope_in_use`) holds for both: a scope a fragment drops, or that a removed include took with it, must have no nonterminal Work.
  A config file apply still sets everything else, and a fragment apply doesn't stale it:
  - Its `candidate_hash` (from `POST /config/validate`, or a setup session's candidate) is the generation's hash without the submitted includes' scopes, the same as its hash when there are none.
  - Its `expected_generation` still counts when the generations published since were fragment applies alone.
    Only a config file apply since then is `409 generation_conflict`.
  - It composes again over the latest fragments under the publication lock, so it never undoes a team's apply.
- **The stored generation stays self-contained.**
  It records each submitted include's `name`, `parent` and what it allows, and marks each of their scopes `source: "submitted:<name>"`.
  A generation without a submitted include keeps its hash.
  `GET /config/export` writes a submitted include back as its declaration and leaves its scopes in the daemon, so the export composes back to the same generation.
  A submitted binding is stored as given, because there is no folder for an executor to adapt it to.
- **Diagnostics say whose they are.**
  A problem in the fragment is at `fragment/...`, its path in the fragment.
  Validation is global, so a fragment can fail on something outside it.
  A problem anywhere else, such as a budget naming a scope the fragment dropped, is at `config/...`, its path in the committed configuration, for the config file's owner to resolve.
  A fragment scope whose ID another scope already has is reported in the fragment.
- **The trail.**
  Each fragment apply, refused or not, is recorded in the operator trail as `operator.include_applied` under the caller, with the include's name ([observability](../observability-history/)).
  The generation it publishes is in the config history, and its [audit record](../observability-history/#audit-ledger), committed with that generation, names its caller, generation and hash.

The commands:

- `open-conduit config include add --name NAME --parent SCOPE` and `config include remove --name NAME` declare and remove a submitted include in the config file.
  Add `executors`, `extension_types` or `secret_names` to the entry if its fragments are to define bindings or entries.
- `config include show NAME` reads one from the running daemon.
- `config include apply NAME FILE` applies a fragment over the current one, or with `--hash H` only over that one.
  It first prints the unfinished Work the apply ends, of the scopes you may read.

## Daemon policy

The person running a daemon isn't always the person configuring it.
A policy is the running operator's layer above the config: a JSON file named at start by `--policy` or `OPEN_CONDUIT_POLICY`, read once, and written by no management route.
With no policy nothing changes, and Open Conduit ships none of its own.

It is a separate file because a root `admin` can change anything in the config, and per-scope roles can't express a limit that holds against whoever is admin of all of it.
The policy is the root scope's parent: every config must fit inside it, as a child's authorization fits inside its parent's.

```jsonc
{
  "version": 1,
  "secret_schemes": ["file", "env"],
  "executors": ["claude-code", "shell"],
  "entry_types": ["github"],
  "pass_env": ["HTTPS_PROXY"],
  "included_folders": false,
  "limits": { "concurrency": 8, "job_concurrency": 4, "scope_concurrency": 4, "admission_limit": 100 },
  "budgets": [{ "unit": "usd", "per": "all", "period": "day", "max": 200 }],
  "isolation": "required",
  "extension_trust": { "publishers": [], "pinned": {} }
}
```

- Only `version` is required.
  A list that is absent leaves that thing unrestricted, and an empty list allows none of it.
  Unknown fields are errors, so a typo can't loosen a rule.
- `scope_concurrency` caps what a scope runs, so its `limits.finishing_slots` count towards it.
- A `stored:` reference is judged by the store it reads: it is allowed when the policy allows `settings.secret_store`'s scheme, or the keyring or the file when that is unset.
  A policy allowing only `aws-sm` therefore accepts `stored:` references only while `settings.secret_store` is `aws-sm`.
- Listing `stored` grants the keyring and the file to `stored:` references, for reading and for a write that names no store, so leave it out to keep them to the stores listed.
  A write naming `keyring` or `file` still needs that scheme.
- The file may belong to another user and be read-only.
  It is refused if it isn't a regular file or if its group or others can write it.
  A path that can't be read stops the start rather than meaning no policy.

The host enforces it in three places, failing closed:

- **Validation.**
  `config validate`, apply, first start, adoption, setup candidates and fragment applies report one `policy_denied` diagnostic for each offending pointer.
  Commands that run without a daemon read `OPEN_CONDUIT_POLICY`.
  A restore checks the restored or start config against the policy, from `serve --policy` or the variable alike, and an unreadable policy refuses it before anything changes.
- **Use.**
  A disallowed scheme is refused with the safe code `policy_denied` on every resolve path, whichever generation the reference came from.
- **Start.**
  A stored generation that breaks a rule doesn't start and says why.
  Unlike a generation that stopped validating for another reason, it isn't replaced from the config file: that would decide for the operator what the daemon runs next.
  To replace it, start once under a policy that allows it, apply a config that fits, then put the policy back.
  Package `pass_env` grants are filtered before packages start, and an installed package must pass the policy's `extension_trust` as well as any in the config.

**Ceilings.**
A ceiling refuses a value the config writes and clamps one it doesn't: a default above a ceiling, or a stored generation above a lowered one, runs at the ceiling without its text or hash changing, and doctor's `policy` check lists it.
A team's submitted fragment answers only for its own scopes' limits, so lowering a ceiling doesn't block a root apply on a team's fragment or the reverse.
`isolation: "required"` holds [`authorization.isolation`](#version-1-schema-and-inheritance) at every root scope.
Doctor shows the file's path and SHA-256 digest.

**What it can't do.**
Inside one OS account a policy guards against a config author, not against code already running as the daemon's user, which could rewrite a file it owns.
Doctor warns when the daemon's user could change what the path reads, by writing the file or by replacing it, a symlink on the way to it, or a directory above them.
Run it under another user, and pin `isolation`, so that agents can't reach it.
Package processes aren't confined at all, so the policy can only admit or refuse them through `extension_trust`.

## Reload and execution snapshots

**Applying.**
`config validate` is free of side effects and returns normalised, redacted diagnostics and a candidate hash.
It also lists, as `ends_work`, the unfinished Work the apply would end because it [moves an entry to another scope](../event-ingress/#registration-canonical-identities-and-push), and as `unheard_work` the Work that goes on without news it follows.
`POST /config/apply` requires the current generation and the candidate hash.
`open-conduit config apply FILE` reads the current generation itself, unless `--generation N` asks to apply only over N.

- **Edits on disk change nothing by themselves**, whether to the config file or an included folder's.
  An explicit apply performs the full validation, composing includes from their folders relative to the daemon's config file.
  There is no file watcher; one would have to call the same operation.
- **Saves are atomic.**
  The entire candidate is read once.
  A save uses a same-directory temporary `0600` file, fsync, rename and parent-directory fsync, and keeps a last-good backup with the same protections.
  An apply refused after the save, such as one removing a scope with open Work, puts the file and its last-good backup back.
- **Layout is kept on request.**
  A file applied as `config` is saved in compact form.
  One applied as `config_text`, the file's text as a JSON string, is validated as parsed and saved byte for byte, keeping the operator's layout and key order.
  `open-conduit config apply FILE` sends `config_text`.
- **Invalid edits leave the last good generation active.**
- **Some settings need a restart.**
  Transport paths, storage paths and registration availability are startup-only.
  Changing them returns `restart_required`, not a partial apply.

**Generations.**
One immutable generation is published atomically with its durable activation record.
No generation is split across scopes, bindings or ingress ownership.

- A crash before publication keeps the old generation.
  After it, restart restores the committed generation or, when that no longer validates against the running release, publishes the config file over it if the file validates.
- On [shared state](../domain-storage/#instance-lease) the daemon never does that by itself, because a generation that doesn't validate may mean only that this host lacks a package the others have, and the file is one host's.
  It refuses to serve and leaves the generation in place, until the host has what it names, an operator [publishes another offline](../recovery/#a-stored-config-the-daemon-refuses), or `serve --adopt-config GENERATION` names that generation.
  Either replacement is in the audit ledger, as `core.config.applied_offline` or `core.config.adopted`.
- A failed publication can't acknowledge success.
- Nonsecret normalised snapshots and references are retained while Work, attempts or decisions need them.
  Resolved secrets are never persisted.
- Reconcile cursors stay keyed by stable source namespace, not by credential or generation.
- Ingress ownership moves only at the generation boundary, stopping the old dispatch and starting one owner.
  A source never has two owners.

**What a decision and an attempt use.**

- New uncommitted routing decisions use the current generation.
  Committed decisions replay their stored generation and result.
- A newly scheduled attempt pins binding, executor, resource, config and operation grant from its committed decision.
  If that pinned configuration is no longer authorised or enabled, it defers safely with a diagnostic until explicitly rebound.
- An operator's rebind uses revision checking, only while the Work is ready with no live or parked attempt, and records a causally linked event.
  Work never changes scope.
- Retries resolve a fresh binding at their new scheduling decision, and that generation is recorded explicitly.
- A parked, resumed or adopted attempt keeps its original executor and connection identity and its snapshot.
  Removed implementations required for recovery can't be unloaded.
- Normal binding, route and secret changes affect future attempts.
  Active and parked attempts keep their pinned behaviour, but **authority only narrows**: each call checks the pinned grant intersected with the current scope and ancestor ceiling, enabled state and current token and lease validity.
  Revoked operations, connections and secrets are denied immediately, and new grants require a new attempt.

**Disabling a scope** stops ingress delivery, new attempts and execution calls.
Its Work, history and timers are kept.

- **Nothing new lands on the wrong side of an activation.**
  The transaction that activates a generation also records each stored scope's state: active, disabled, or removed once the generation no longer contains it.
  Ingress, routing, Work creation and the start of an attempt read that state inside their own transactions, whichever packages are still running.
- **Ingress.**
  An inactive scope's source isn't scanned, its deliveries are answered without being accepted (the provider isn't asked), and it isn't counted as due or lagging.
- **Routing** opens no new Work there.
  A disabled scope's Event stays unrouted until the scope is enabled again, and a removed scope's is routed `unmatched` with reason `scope_removed`.
- **Operator Work creation** is refused with `409 scope_inactive`.
- **Input to Work that already exists** is still routed, so that Work can be drained or cancelled.
  Read-only management history remains available.
- **Starting Work.**
  No attempt starts or resumes in a disabled scope, so none fails and no retry is spent.
  A retry that comes due, or an event or time limit that ends a Wait, leaves the Work ready.
  It starts when the scope is enabled, in its usual order and with the retries it had.
  Until then its page and `open-conduit doctor` (`disabled_scopes`) say that its scope is disabled.
- **Running processes.**
  Explicit cancellation is required to stop an existing process.
  Disabling fences its token but can't erase external credentials or actions already issued.
  On re-enable a fenced lease or token is never revived: recover or reclaim, and issue fresh authority.
- **Removing or reparenting a scope** is allowed only after draining its nonterminal Work, waits, attempts and ingress ownership; otherwise it returns `scope_in_use`.
  Terminal history retains its scope and snapshot.

### Binding grants

A binding's `grants` let one Work have more operations, config or secrets than the binding gives every Work, without a second binding.
A route that creates Work names the grants it opts into, and the Work keeps them: they are set at creation and never changed.
For example, the [setup scope](../setup-sessions/) offers `shell` and `connectors`, which the operator ticks when starting a session.

- **Ceiling.**
  The config file is still the ceiling.
  A grant's operations must sit within the scope authorization, as the binding's own do, and the executor checks each grant's config as the binding with that grant alone applied.
  A Work can take only what the binding offers, and a name it doesn't offer is ignored.
- **When an attempt starts.**
  Each grant the binding offers under one of the Work's names, in the binding's order, replaces the binding config's top-level fields with its own.
  The attempt records the names it applied.
  The toolbelt grant is then the binding's operations plus those grants' operations, intersected with the current ceiling as always.
  The executor sees only the resulting config and never needs to know about grants.
- **Secrets.**
  A grant's `secret_names` select more of the scope's secrets for the runs of a Work that took it, so a credential not stored yet [holds](../execution-scheduling/#missing-secrets) only the Work that asked for it.
  Each name needs a reference in the scope, a submitted include's `secret_names` limit them as they limit a binding's, and the executor checks the grant's config with them selected.
  A grant's secret is resolved when an attempt starts, and only if both the attempt's pinned generation and the current one still offer it, so withdrawing it applies from the next attempt.
  Doctor's credential check covers each secret-selecting grant, which the executor can use to supply a credential the binding lacks.
- **Route checks.**
  A route handler's binding check sees the grants too, so an extension can decide what its route's binding may offer.

## Secrets and process environment

### Reference forms

Declared secret slots accept only these forms.
Literals, empty names and unknown schemes fail.

| Form | Reads |
| --- | --- |
| `stored:name` | whatever the daemon's secret store holds under the name ([stored values](#stored-values)) |
| `keyring:name` | the `open-conduit` keyring |
| `file:name` | a key in the owner-only `secrets.json`, never an arbitrary path |
| `env:NAME` | the daemon's environment; `NAME` matches `[A-Za-z_][A-Za-z0-9_]*` |
| `cmd:command` | a command's output |
| `<scheme>:<reference>` | an installed or bundled package that provides the scheme ([provider schemes](#provider-schemes)) |

`stored`, `keyring` and `file` names use safe configured secret IDs.
Reference text is treated as sensitive in views, errors and telemetry.

**Commands.**
`cmd:` explicitly runs `sh -c` under the daemon account with a 10-second deadline, output bounded to 64 KiB, a minimal environment and no toolbelt token.

- `PATH` is the system directories, then the usual Homebrew prefixes `/opt/homebrew/bin`, `/usr/local/bin` and `/home/linuxbrew/.linuxbrew/bin`.
- A command the shell can't find fails `command_not_found`.
  Doctor names the program (never its arguments) and the PATH searched, and `config check` and `init` warn when a `cmd:` reference's program isn't on that PATH.
- Config is trusted local executable input.
  Requests can't supply arbitrary secret references or commands.
- One trailing LF or CRLF is trimmed from the output and other whitespace is preserved.
  An empty result is rejected, stderr is discarded and failures are sanitised.

### Resolving

**Each consumer gets only its own secrets**, resolved lazily when it needs them:

- Ingress gets its connection and its selected extension secrets.
- An extension also gets the connections that bindings name, in a scope with one of its entries, when they are of one of its connection types.
  Its toolbelt operations can then act as the calling binding's connection (the operation's authority names it).
- An executor gets its connection and the scope names its binding selects.
- A resource provider gets its declared subset.

Secrets are resolved immediately before a new Run, Recover or Resume, or an ingress client's refresh, outside coordination transactions.
Shape validation resolves nothing, and `doctor --check-secrets` explicitly requests scoped provider access.
A missing or failed secret blocks that consumer with a safe diagnostic, and never falls back to a literal, an empty value or another scope.
Connection credentials aren't automatically copied into an executor's environment.

**Caching and revocation.**
A value is cached only within one consumer acquisition or attempt epoch, never globally across generations.
There are two exceptions: a provider's answers ([below](#provider-schemes)), and a secret that webhook deliveries are checked against.

An extension checks a delivery's signature before it knows the delivery is genuine, so anyone who can reach the listener can cause a lookup.
The host therefore holds what such a lookup resolved to, whatever the reference's scheme, as it holds a provider's answers: in memory only, for one minute, or ten seconds when it failed.
A value changed through Open Conduit, or by a config apply, is used at once, and one changed elsewhere (in the keychain, say) within a minute.
A forwarder's secret is held in the same way.
Nothing a run is launched with is, so a `cmd:` reference that mints a short-lived token mints one for each run.
An apply or rotation invalidates future resolution, while current processes may keep values already supplied until they are cancelled or restarted.
Revocation prevents new resolution and use through core, but an external credential must also be revoked at its provider when it has to stop working at once.
A secret write drops what the host holds for that name and for the provider reference it went to, for every consumer.
The CLI writes the keyring and the secrets file itself, then tells a running daemon (`POST /v1/secrets/{name}/refresh`).

**Redaction.**
Redacted config and history omit reference text, return secret names with `[redacted]`, and never return resolved values.
Resolved values are registered with B03 redaction before logging or launch, and errors are sanitised at source.
Artifacts require redaction by their producer and can't be assumed safe merely because management is authenticated.
No HTTP response includes executor-private recovery metadata, or raw tokens except when a token is issued, once, over the local authenticated channel.

### Provider schemes

A package resolves the references of the schemes its manifest declares (`secret_schemes`).
The bundled `aws` package serves `aws-sm:<secret>[#key]` from AWS Secrets Manager ([AWS](../aws-extension/#secrets-manager-references)); a Vault or GCP adapter is another package of the same kind.

- **Names.**
  A scheme is the package's name or begins with it and `-`, so two packages can't claim one, and none is a built-in form.
  Its reference text is one token of at most 1024 bytes, with no spaces or control characters, which the package parses as its own.
- **Validation** accepts `<scheme>:…` only while a package declares the scheme (`unknown_registration` otherwise, without echoing the reference).
  It refuses a provider whose own credentials resolve through a scheme it serves, directly or through other providers (`provider_cycle`): the secrets of connections of its types and the scope secrets its entries select.
- **The provider's own identity** comes from its process environment (`settings.extensions.<name>.pass_env`) or an `env:` or `file:` reference.
- **Asking.**
  When the authorised consumer needs the value, the host asks the package with `secret.serve` (the scheme and the text after it), under the same 10-second deadline and 64 KiB bound as `cmd:`.
  The package answers with the value or a safe refusal code (`not_found`, `denied`).
  Everything else stays the host's: it resolves lazily for that consumer alone, registers the value for redaction like any other, and fails closed with no fallback.
- **Holding answers.**
  Some consumers resolve on every request.
  So the host holds a provider's answers, in memory only, keyed by consumer and reference: a value for one minute, and a refusal or failure for ten seconds.
  Concurrent resolutions of one reference share one call, and every entry is dropped when a config generation is applied.
  A rotation in the secrets manager therefore reaches consumers within a minute.
  Doctor and `GET /v1/secrets` always ask the provider afresh.
- **Failures.**
  A refusal shows as its code, an invalid code as `provider_refused`, any other error as `provider_failed` with its text discarded, a scheme no running package serves as `provider_unavailable`, and a package asked, at run time, for a credential of its own through its own scheme as `provider_cycle`.
- **The trail.**
  Each call to a provider (not an answer the host already holds) is a `secret.resolved` or `secret.refused` record by name, a digest of the reference and outcome, never value ([observability](../observability-history/)).
  Doctor and `GET /v1/secrets` report a provider reference by its name and whether it resolves now.

### Stored values

Setup stores values in the daemon's secret store and persists only the resulting reference.
The store is the `open-conduit` keyring, a `0600` file fallback it reports, or the provider store `settings.secret_store` names.

**Reading `stored:name`** gives what the store holds under the name without saying where.
It is for a config written before the value exists, or by something that doesn't choose the store (a setup session, a package's first-run config).

- It reads the secrets file if the file has the name, else the provider reference the store wrote the name to, else the keyring, and fails as `stored_missing` when none does.
- It reads only the stores the daemon policy allows.
  With `file` or `keyring` left out of its `secret_schemes`, and `stored` not listed, that store is never read, and a name it holds neither keeps a write there nor shadows one elsewhere.
- A secrets file that exists but can't be read fails, and so does a record of provider writes that can't be read (`stored_unavailable`), rather than falling through.
- The provider reference resolves as any other, so the policy's schemes and the provider cache hold for it.
- The copy read is always the current one.
  A default write of a name the file or a provider holds goes there.
  A write that a store earlier in the order would shadow is refused: `secret_in_file` for the keyring or a provider when the file holds the name, `secret_in_provider` for the keyring when a provider does, or for another provider.

The CLI's `secret set` and `init`'s prompts follow the same rules.
They write where the config file's `settings.secret_store` says: a provider's store through the running daemon, and the keyring or the file locally under `OPEN_CONDUIT_POLICY`.

**Writing to a secrets manager.**
A package whose scheme is declared `writable` stores values as well as serving them ([protocol](../extension-protocol/)).
The daemon can then keep what it is given in the operator's secrets manager rather than on its own disk, which a container's restart would lose.

- **Choosing the store.**
  `settings.secret_store` (`{"scheme": "aws-sm", "config": {…}}`) names where a write that names no store goes: `keyring`, `file` or a writable provider scheme.
  The host hands the package its opaque `config` with each write (for `aws-sm`, the name prefix; [AWS](../aws-extension/#storing-secrets-in-secrets-manager)).
  A write may also name the scheme itself (`"store": "aws-sm"`).
  The Secrets page and setup (`setup.ask_secret`) name no store, so they write to the provider when it is the default, and setup's agent goes on proposing `stored:NAME`.
- **Validation** refuses a scheme no package stores (`unknown_registration`) or one whose package only reads it, `config` on `keyring` or `file`, and a scheme the policy doesn't allow (`policy_denied`).
- **What the host keeps.**
  The package decides where the name goes and answers the reference, which `PUT /v1/secrets/{name}` returns for `secret_refs`.
  The host keeps the name, the scheme, the reference and who stored it when, never the value.
  The record is in the coordination store, so every host sharing the state reads the same names and `stored:name` resolves on each.
- **Ownership.**
  The same record keeps the store's identity, made on first use, which each write and removal hands the package.
  The package replaces or removes only what this installation stored, and refuses (`exists_unowned`) a value of the same name that another installation, or the operator's own tooling, put there.
- **The host owns the rest**, as for its own stores.
  Only the `admin` role writes.
  The policy's `secret_schemes` hold for every write, explicit or by default (`policy_denied`).
  Each call is bounded by 10 seconds.
  A refusal shows as the package's safe code (`provider_refused` for an invalid one, `provider_failed` for any other error, with its text discarded).
  Nothing falls back to another store, and the value is never logged, recorded, returned or kept for replay.
- **Removing.**
  `DELETE /v1/secrets/{name}` asks the package to remove a name it stored, under the same `secret_in_use` check, which then covers the provider reference too.

**Over the API.**
An admin stores values through the management API as well as the CLI, so a client that reaches the socket through a relay can add an integration, store its credential and apply the config that refers to it.
All three routes need the `admin` role, listing included, and each call is an `operator.*` record in the operator trail ([observability](../observability-history/)), by name and outcome only.

- `PUT /v1/secrets/{name}` writes the value from its body to the store the body names, else `settings.secret_store`'s, else the `open-conduit` keyring, or the owner-only `secrets.json` when the keyring refuses or the body asks for `"store": "file"`.
  It answers with the `keyring:`, `file:` or provider reference to put in `secret_refs`; `stored:name` reads the same value without naming the store.
  The value is never logged, returned, recorded in telemetry or kept for idempotent replay.
  The route takes no `Idempotency-Key`, because storing again has the same effect.
- `GET /v1/secrets` lists the names it can know of: the file's, those the daemon stored in the keyring or a provider, and every `keyring:`, `file:` or provider reference the active generation makes, a provider reference listed with its scheme as its store.
  Each comes with whether it resolves now and the JSON pointers in the active config that read it.
  The keyring can't list its names without reading every value, so the daemon keeps the names it stored there (and who stored them, when), never the values.
  A keyring entry stored only by `open-conduit secret set` and not referenced isn't listed.
- `DELETE /v1/secrets/{name}` removes the name from every store that holds it.
  It is refused with `409 secret_in_use`, naming each pointer, while the active generation reads it, and no apply can commit between that check and the removal.

`env:` and `cmd:` references read from outside the store and are neither listed nor written.
A provider reference the config makes is listed, and written only when the store wrote it, through a writable scheme's package.

### Process environment

An execution's environment is built in this order:

1. the sanitised process baseline;
2. the optional resource provider's environment, including an explicitly opted-in checkout `.env`;
3. the binding's explicit `config.env`;
4. the binding's `secret_names`, mapped by the executor's schema;
5. the trusted `OS_ENDPOINT` and `OS_TOKEN`.

Reserved toolbelt variables can't be overridden at any earlier layer, and a binding whose toolbelt is `none` receives neither.
The baseline removes unrelated credentials and toolbelt variables and exposes only safe variables the executor declares.
With no workspace there is no `.env` layer.
The [shell executor](../shell-executor/) and [workspaces](../workspaces/) apply this order; with a workspace, the attempt pins its generation's resource descriptor, the opted-in `.env` is followed by the signing policy and never sets `OS_*`, and the Git provider resolves no secrets.

**Passing on the daemon's own variables.**
The host owns these lists, not the executor or package.
It refuses `OS_*` and `OPEN_CONDUIT_*` (`pass_env_reserved`) and any variable an `env:` secret reference in the document names (`pass_env_secret`), since secrets reach a run only through `secret_names`.
It then passes the values it has set.

- **A binding's `pass_env`** names variables its runs see (a proxy, say), which the executor adds to its baseline.
  An executor out of process has a sanitised environment of its own, so this is how the daemon's variables reach it.
- **`resource.pass_env`** is for the variables the resource provider's commands and setup need (an ssh agent or proxy for git's fetch).
  They never reach the run, so the operator can let git fetch over an ssh agent without handing the agent to the executor.
- **`settings.extensions.<package name>.pass_env`** grants a package a daemon variable it needs outside any binding (an ssh container provider's agent, `DOCKER_HOST`).
  The host adds them to that package's own process environment when it starts the package, and to no other.
  A running package takes a change at its next start ([process environment](../extension-packaging/#process-environment)).
  A name no installed or bundled package has is a warning, so a config survives removing a package.

## Local transport, discovery and authority

**Transport.**
Management and toolbelt use HTTP/1.1 JSON over the owner-only Unix socket.

- By default there is no management TCP listener.
  The opt-in [management listener](../toolbelt-management/#management-listener) serves the same API over TLS to other machines.
  There is no cookie login or CORS.
- Endpoints are `unix:///absolute/path/management.sock` or `https://host[:port][/path]`.
  A client dials the socket with the fixed HTTP host `localhost`, or the https endpoint.
  It never uses proxy environment variables or follows redirects, and refuses `http://`.
- Requests use `Content-Type: application/json`, and responses are UTF-8.
  Times are UTC RFC3339Nano and durations are integer seconds.
  Opaque IDs are strings, and sequences, revisions and generations are unsigned decimal **strings**, to avoid JSON precision loss.
- A JSON request body is at most 1 MiB (413 above it), or 14 MiB for a toolbelt call to an extension operation.
  Individual event payloads keep any stricter B02 limit.
- The server rejects unknown request fields, duplicate keys, unsupported content types, queries on mutation routes and path traversal.
- List cursors are signed with a key kept in `private/cursor.key`, or in the store on state several hosts share.
  A cursor therefore survives a restart, and on shared state a takeover, until it expires 15 minutes after it was issued.

**Discovery.**
`open-conduit` clients find the endpoint from `--endpoint`, then `OPEN_CONDUIT_ENDPOINT`, then the socket discovery above.
They find the operator token from `--token-file`, then `OPEN_CONDUIT_TOKEN` (the token, or a token file's contents, as CI hands over a secret), then `OPEN_CONDUIT_TOKEN_FILE`, then `state/private/operator.token`.
No argument or query string takes a token, and the CLI never prints it, even when it is malformed.

**The operator token.**
Bootstrap, under the exclusive lock, creates a random 256-bit bearer token, writes its private file atomically and persists only a cryptographic digest and ID plus generation.

- An existing credential is never replaced implicitly.
  If it is lost, recovery or rotation is a local locked CLI action, and the old token becomes invalid atomically.
- A lost bootstrap or rotation response is recovered through the exclusive local CLI, which revokes any ambiguous replacement before it generates and atomically writes a fresh credential.
- The token file is a UTF-8 JSON object `{ "token_id": "opaque-id", "token": "base64url-token" }` with one final newline and no other fields.
  Tokens are unpadded base64url encoding of 32 random bytes, never derived from paths or usernames.

**Authority.**
Every endpoint, including health and reads, authenticates `Authorization: Bearer ...`.

- Operator credentials authorise explicit control-plane APIs.
- Per-execution credentials authorise **only** `/v1/toolbelt/call` (and its `guidance` and `serving` reads) on their execution's own `toolbelt.sock`.
  The management socket is operator-only, so an execution credential is `403 wrong_credential_class` on every route there, and an operator credential can't masquerade as an execution.
- CLI, MCP and SDK all call the same B03 authority path, and the SDK has no shortcut around the guard.
- The server checks credential class before dispatch.
  On every toolbelt call it then validates scope, Work and Execution, exact operation, token revocation and expiry, and the current lease epoch.
- Root manual events are only an explicit operator operation.
  Execution emission always derives trusted ancestry.
- A webhook listener, including tunnels, is a separate TCP server that serves only registered ingress routes.
  It never mounts `/v1` or forwards management credentials.
  The [probe listener](#probes) is another, serving only `/livez` and `/readyz`.

**Rotation and revocation.**
Rotation atomically revokes the previous operator token, issues one replacement and returns it once, and the CLI saves the private file atomically.
Revocation is immediate on every request, including a streaming reconnect; streams revalidate periodically and close on revocation.
Revoking an execution token explicitly uses its ID and fences only that attempt.
Fresh tokens require a current lease claim, recovery or resume, never a generic target an operator supplies.
Execution credentials expire no later than lease authority, and B03 invalidation on park, release or outcome still applies.
Revoking a token can't roll back external commands already running.

## API version 1

All paths below are under `/v1`.
The [HTTP API reference](../../reference/http-api/) lists every endpoint with its role, target and filters, and links to the OpenAPI document with every field.

- A success is `{ "data": ... }`.
  List data is `{ "items": [...], "next_cursor": "..." }`, and an empty cursor means the end.
- `GET` is read-only.
- No payload contains secrets, bearer tokens or recovery blobs.
- Wire fields use snake_case with the B02 primitive field names.
  The typed, endpoint-specific request shapes below reject all other fields.
  Optional fields are omitted, not null.
- Outcomes are B03's structured kind, summary and data.
  Event data, Work context and owner config remain opaque JSON.
- `GET /schema` returns the exact registered request, config and extension schemas and operation declarations.
  Private values are never part of schema discovery.

| Method/path | Request / returned data and semantics |
| --- | --- |
| `GET /health` | State, version, instance ID, committed config generation and `components`, each `ready` or a short code: `database` (`unavailable`), `host_loop` (`stalled` when no pass completed within the stall window), `configuration` (`not_activated` when the committed generation failed to build here), `packages` (`not_started`, `stopped`) and `reconcile` (`lagging`, `failing`; doctor's `reconcile_lag` lists the sources). The state is `starting` until the host loop's first pass, `stopping` once shutdown begins, and between them `ready` with every component ready and `degraded` otherwise. Auth required even when degraded; the [probe listener](#probes) answers without it. `open-conduit health` prints it and exits 1 unless the state is `ready`. |
| `GET /capacity` | Each capacity pool (`agents`, `jobs`): its setting, `limit` (zero: unbounded), the [daemon policy's](#daemon-policy) `ceiling` when it sets one, attempts holding a slot (`in_use`) and ready Work its limit held back at the last start pass (`waiting`). |
| `GET /plan-usage` | For each account that bindings in the scopes you may read sign in with, and whose provider has given figures: its name, those bindings, when it was last read (`read_at`) and its plan's `windows`. A binding that a scope inherits is listed under the scope above only, unless that one isn't on the same account or isn't yours to read. Each window has the provider's `id`, a `name`, `used_percent`, `resets_at`, `length_seconds`, and the `class` it is limited to, such as a model family. What the provider didn't say is left out, and a window that has reset since isn't listed. |
| `GET /usage` | What the turns that ended from one UTC day (`from`) to another (`to`) used, in the scopes you may read: a row for each day, scope, binding, executor and `attribution`, with its `turns` and their `amounts` by unit. The last 30 days by default, and at most a year. `behind` is `true` while older turns are still being counted, as after an upgrade. `budgets` are the limits as they stand now, whatever the days asked for: each has its `counts`, the most used first (`counts_left_out` says how many more there are, and a count's `uncounted` how many turns gave their tokens and nothing in the budget's unit, such as no cost), and `resets_at` unless it never resets. A budget across every scope, or on each person across every scope, is `withheld`, with no count, from a caller who may not read every scope, and one with `include_children` from a caller who may not read every scope it counts. `person` (`github:octocat`), which goes with no other parameter, gives only the budgets that person has, with what they have used, and no days. |
| `GET /quiescence` | Whether anything is in flight and, if not, when the daemon is next due and why, with the last stop ([when the daemon next needs to be awake](../timers-waits/#when-the-daemon-next-needs-to-be-awake)). |
| `POST /quiescence/stop` | Stops the daemon only if it is quiescent, judged with every other write held off, and records the stop. Not quiescent, it stays up and the answer carries the reasons ([stopping only while quiescent](../timers-waits/#stopping-only-while-quiescent)). |
| `GET /scopes`, `/scopes/{id}` | Effective scope with its enabled status, limits, routes, bindings and redacted config. |
| `GET /work`, `/work/{id}` | Primitive Work and safe context, with its source's `display`, operator `hold`, count of `inputs` no run has read yet (ready Work with none is idle, waiting for its next event rather than a slot) and `annotations`; `/work/{id}?annotations=runtime` leaves out the extensions'. The list filters and sorts (oldest created first by default) and gives the `total` that match. `with=actions,panels,runs` adds what those reads return for each Work (its latest 200 runs, oldest first), on pages of at most 50 Work. See [provider calls](#provider-calls). |
| `GET /events`, `/events/{id}` | Accepted Event, acceptance sequence, routing checkpoint, result and generation. `with=route` adds its route. On the list, `with=description` adds the `description` its extension gives it, or the host for its own: `speaker` (`person`, `work` for the Work itself, `other`, or absent), `author`, `summary`, `text` (untrusted Markdown) and `links`. It is absent when nobody describes the Event. |
| `GET /events/{id}/route` | How an accepted Event was routed: its disposition and the durable route decision (route, binding, generation, policy, reason). For an Event no route took, `refusals` lists each route that declined it and the reason its handler gave. For an Event routed as `failed`, or one whose route has failed and is still to answer, `error` and `attempts` say why and how often ([route failures](../routing-lifecycle/#route-failures)). |
| `GET /executions`, `/executions/{id}` | Shared attempt record, trigger and wake links, lease epoch and state (no token), outcome and usage. Never a separate job history. |
| `GET /waits`, `/waits/{id}` | Predicate and boundary, timer and winner link, state, its owner's `description` and its timer's `due_at` ([wait descriptions](../extension-protocol/#work-display-and-wait-descriptions)). |
| `GET /runs`, `/runs/{id}` | Unified history: one record per attempt for every executor, with trigger, executor and generation, timeout, active time, usage, retry, retention and artifacts. |
| `GET /runs/{id}/live` | A running run's outputs so far (`tail` bytes each) from its executor; `409 not_live` once it has ended. |
| `GET /doctor` | Checks (`ok/info/warn/fail` with safe codes): storage, leases, resource holds, retention, reconcile lag, non-re-derivable families, config, bindings, connections, pinned executors and extension checks. `check_secrets=true` explicitly resolves references and reports names and codes only, and also runs extension deep checks (for example GitHub credential verification). |
| `GET /config/export` | Admin role only. The committed generation as config file text, with each included folder's scopes turned back into the `includes` entry that brought them in, and secret references as reference text, never values. It composes back to the same generation, so applying it changes nothing. `open-conduit config export [FILE]` writes it, to the daemon's config file by default, for a daemon whose file is missing (doctor's `disk_missing`) or out of step. It never replaces an existing file, and `-` prints it. |
| `GET /config` | The committed generation's wiring: connections by ID and type, and for each effective scope its included folder (`source`), extensions, authorization ceiling, routes and bindings, with the grants a binding offers by name, label and operations, never their config. Extension, executor and resource config shows through its type's allowlist: the fields the type declares safe with their effective, typed values, defaults included, then every other top-level field by name alone with `set: true`. A type that declares nothing shows only field names, so a command, URL, header or argument is never shown. No other opaque config and no secret references. |
| `GET /artifacts/{id}/content` | Authenticated byte stream (`application/octet-stream`), one optional standard byte Range, 206/416 as appropriate. Resolve via metadata, never caller path; return 404 after retention deletion, preserve metadata/tombstone. No JSON envelope for content. |
| `POST /events` | `{scope_id,type,delivery_id,data,correlation_key?,work_id?,causation_id?}`. Operator must select scope. Server supplies ID, received/occurred time, trace/source (`core.manual`), operator identity and root causal limits; a supplied parent must be accepted/readable and then this is a derived event. No execution_id or forged source. Verify identity agreement/declared event family; commit through normal B02 acceptance before 201. A used `delivery_id` with the same scope, type, `work_id` and `correlation_key` is a retry and returns 200/original; with any of them different it is `409 state_conflict` and nothing is accepted. With `work_id` and no matching route, the Event is that Work's input on the binding it runs on ([routing](../routing-lifecycle/), reason `addressed`). |
| `POST /work` | `{scope_id,kind,context,correlation_keys?,parent_id?,binding}`. Explicit user binding required. Atomically create ready Work and accepted `core.work.created` Event with stable delivery identity; routing/checkpoint/scheduling follows B04. Parent must be authorized and same scope; cross-scope manual root creation omits parent. Return Work/Event IDs after commit; never launch directly. |
| `GET /work/{id}/config-candidate` | What the Work proposes for the operator to review and apply, from the package that owns its kind: each change with every one of its edits and the actions that decide it, and `ready` once the approved changes make a candidate. Only an admin, who can apply it, also gets the `config_text` and `candidate_hash` for `POST /config/apply`, since the text holds reference text; `no-store`. 404 when the Work proposes nothing. |
| `POST /work/{id}/cancel` | `{expected_revision,reason}`. Atomically terminalize Work, cancel waits/timers/pending input, fence attempts and record a control Event; process interrupt follows outside transaction. Return 202 with control Event/Work IDs; inspect execution state to confirm process stop. Duplicate key returns same operation. |
| `POST /work/{id}/interrupt` | `{expected_revision,reason}`. Interrupt the running attempt without ending the Work: record a `core.manual.interrupt` control Event and an interrupt intent against the attempt and epoch, fence it and keep the Work ready with its pending input ([B04](../runtime-semantics/#active-event-policies-and-acknowledgements)). `422 interrupt_unsupported` unless the attempt's executor supports interrupt. Return 202 with the control Event, Work and Execution IDs. |
| `POST /events/{id}/skip` | `{reason}`. Route an unrouted Event as `skipped`, so the Work it holds takes its later input (skipping a due retry leaves its Work blocked with no `eligible_at`, for an operator to run again); record a `core.manual.skip_event` control Event. A routed Event is refused (409). Return 202 with the control Event and `routed_event_id`. |
| `POST /events/{id}/reroute` | `{reason}`. Route an Event again: forget an unrouted Event's route failures so the next pass tries it now, or accept a `failed` or `skipped` Event again as a copy (`routed_event_id`); record a `core.manual.reroute_event` control Event. Any other routed Event is refused (409). Return 202. |
| `POST /executions/{id}/cancel` | `{expected_revision,reason}`. Cancel/fence that attempt and record control Event; leave nonterminal Work ready with scheduling held until an explicit manual retry or new eligible Event clears the hold. Do not automatically retry this operator cancellation. Cancelling parked work also cancels its Wait/timer atomically. Work cancellation uses the Work endpoint. Return 202/control Event. |
| `POST /work/{id}/retry` | `{expected_revision,reason}`. Only nonterminal ready Work with no live/parked attempt, after a failed/exhausted or operator-cancelled attempt. Accept `core.manual.retry` through normal path, clearing retry hold under policy; no direct claim or terminal resurrection. Return 202/control Event; reject duplicate pending retry. |
| `POST /work/{id}/rebind` | `{expected_revision,binding,reason}`. Ready/no live or parked attempt only; validate current scope binding, record current generation and causal control Event. No scope move. |
| `POST /work/{id}/hold`, `/work/{id}/release` | `{expected_revision,reason}`. An operator scheduling hold that lets input queue, and its release. |
| `POST /work/{id}/attach` | `{}`. Held Work only; returns the executor's local attach command. |
| `GET /work/{id}/continuity` | What the Work's executor keeps for it between attempts (`tail` bytes of each output); `409 no_continuity` when it keeps nothing, `422 continuity_unsupported` when it doesn't show it. |
| `POST /work/{id}/clear-continuity` | `{expected_revision,reason}`. Discard it, so the next attempt starts as the first did; record a `core.manual.clear_continuity` control Event. No pending or running attempt. |
| `POST /work/{id}/erase` | `{shared?}`. Admin role only. Erase every word and file the daemon holds for ended Work and keep its records ([what goes and what stays](../observability-history/#erasing-one-piece-of-work)). Return 200 once it is done, or 202 while it is still going, with `state`, what it is `waiting` for and the extensions `not_asked`. `409 work_not_ended`, `events_shared` (without `shared`, names the other Work) or `archive_cannot_erase`, with nothing erased. Erasing again is no error. |
| `POST /work/{id}/wake` | `{expected_revision,type,delivery_id,data,correlation_key}`. Accept an ordinary declared event for this Work. It must match the active Wait to wake; return accepted Event plus match status. No force-state transition, lowered watermark or wall-clock wake. |
| `POST /scopes/{id}/reconcile` | `{expected_revision}`. Accept an operator reconcile-request event; asynchronous normal scan, return 202/event ID. |
| `POST /config/validate` | `{config}`. No resolution/activation; normalized redacted candidate/hash and safe diagnostics. Only an admin's reads any included folder. For every other role, a folder the active config has no scopes from is refused (`forbidden`). |
| `POST /config/apply` | `{config,candidate_hash,expected_generation}`, or `config_text` (the file text, saved as given) in place of `config`. Full revalidation then atomic activation; return generation/hash, or conflict/restart_required. No partial application. |
| `GET /config/includes/{name}` | A submitted include: its `name`, `parent`, the committed `generation`, `fragment_text` (its scopes as a fragment, as apply takes them back) and `hash`. Needs `view` covering the parent. `404` for an include the committed generation doesn't declare. |
| `POST /config/includes/{name}/validate` | `{fragment_text}` or `{fragment}`. Needs what the apply needs. Changes nothing; returns `valid` and, as `ends_work`, the unfinished Work the apply would end in scopes the caller may read, or `422 invalid_config`. |
| `POST /config/includes/{name}/apply` | `{fragment_text,expected_hash}`, or `fragment` (JSON) in place of `fragment_text`. Needs `configure` covering the include's parent, checked again against the parent when it composes. Replaces the include's scopes and publishes a generation ([submitted includes](#submitted-includes)); returns `generation` and the new fragment `hash`, or `409 fragment_conflict`, `scope_in_use` or `422 invalid_config`. |
| `POST /auth/rotate` | `{expected_token_id}`. Operator only; immediate old-credential revocation and one-time replacement issuance. This endpoint uses special rotation recovery below. |
| `POST /auth/revoke` | `{token_id,reason}`. Operator only; idempotently revoke a known execution token or own operator credential. Return ID/revocation time, never token material. |
| `POST /toolbelt/call` | `{operation,input,request_id?,scope_id?,work_id?,execution_id?}`. B03 Call/Authority, optional target fields only narrow authority. Successful response contains operation output; waiting/outcome invalidate authority even if the HTTP response is lost. |

### Provider calls

Reading Work asks extensions for its actions, panels and annotations.
A slow extension costs a read a bounded time and never fails it.

- Each call has a 2 second timeout, and a request's calls together have 4 seconds, after which the Work not yet decorated gets empty lists.
- A provider whose actions or panels call fails or times out is asked for them once per page, and contributes none of them to the page.
- A timeout is remembered across requests: until the call answers again, every view skips it at once.
  One probe off the request asks it again after 30 seconds, doubling to at most 5 minutes while it still times out.
  An annotator that times out is remembered and skipped the same way.
- Doctor's `providers` check names each call timing out now.

### Lists

Lists accept `limit` from 1 to 200 (default 50) and an opaque `cursor`.
There is no unbounded list or global payload dump, and scope filters never widen authority.

- **Order** is ascending by acceptance sequence for events, and by `(created_at,id)` for other primitives.
  One traversal has a captured upper bound, so concurrent new items wait for the next traversal.
- **Cursors** bind endpoint, normalised filters, bound, last key and expiry (15 minutes), and the server authenticates them.
  An altered or mismatched cursor returns `invalid_cursor`, and an expired one 410.
- **Membership can change between pages.**
  Traversal is by bounded keyset, not a materialised ID snapshot.
  A row that changes to match after its key was passed can be omitted, and one that changes out of the filter can disappear.
  Clients deduplicate IDs, use revision fields and restart the traversal to converge.
  Only immutable event sequence traversal has stable filtered membership.
- **Unknown or repeated filter parameters** are invalid.

### Idempotency, revisions and credentials

**Idempotency.**
All mutating POSTs require `Idempotency-Key` (1–128 printable ASCII characters, secret-free), except validate.

- A key is bound to the credential principal, method, path and canonical request hash.
  Replacing the token for the same attempt keeps the principal's identity but doesn't bypass fresh auth.
- The mutation's result and its key are persisted atomically with coordination state.
  An equal retry returns the original status and result, and a changed request returns 409 `idempotency_conflict`.
- Keys are retained for the lifetime of the corresponding coordination or history record (at least 30 days), and `Idempotency-Expires-At` discloses the expiry.
  A forgotten externally consequential operation is never silently repeated.
- Toolbelt keys map to B03 request and delivery identity.
  Stale credentials still fail, even for a duplicate.
- External writes remain based on markers and reconcile, with no exactly-once promise.

**Lost rotation responses.**
Rotation never stores its plaintext response in the generic idempotency history, nor a replacement token or a reversible encrypted response.
Server state stores only the digest and ID.
After a lost response or an interrupted credential-file save, the locked local bootstrap command revokes any ambiguous replacement, generates another token and atomically writes its private credential file.
An old credential can't fetch its replacement after revocation.

**Revisions.**
Revisioned mutation requests require `expected_revision`, and a mismatch is 409 `revision_conflict` with the current revision only.
Config uses `expected_generation`.
Reads expose revision or generation and an ETag, and `If-None-Match` supports 304.
Races between cancellation and retry are revalidated inside the same fenced transaction.

**What a response proves.**
Success is never reported before commit.
A 202 acknowledges durable acceptance, not that an execution or process completed.
A request that timed out or disconnected may have committed: retry the identical idempotency key, then inspect the Event, Work or attempt.

### Errors

Errors use `{ "error": { "code": "...", "message": "safe summary", "request_id": "...", "details": [{ "path": "...", "code": "...", "message": "safe remedy" }] } }`.

| Status | Meaning |
| --- | --- |
| 400 | malformed, unknown fields or cursor |
| 401 | missing, invalid, expired or revoked token |
| 403 | wrong credential class, operation, scope or lease authority |
| 404 | unknown authorised target |
| 409 | revision, idempotency, state or scope-in-use conflict |
| 410 | expired cursor |
| 413 | body limit |
| 415 | media type |
| 422 | semantic, config, unsupported capability or restart-required |
| 429 | causal or rate bound (`Retry-After` where known) |
| 503 | not ready, or a retryable storage failure |

An unauthorised target's existence and raw backend or provider errors are never disclosed.
Request IDs are secret-free IDs the server generates, and only safe correlation appears in logs.

## Probes

`serve --probe-addr HOST:PORT` opens a probe listener for an orchestrator, which can't present a bearer token over a Unix socket.
It is off without the flag.

- It is a separate TCP server, like the webhook listener, and serves `GET` and `HEAD` on `/livez` and `/readyz` with no credential.
  Each answers with one word and no other detail.
  Every other path is `404`, and the listener never mounts `/v1`.
- A daemon parked after a stop while quiescent (`serve --after-stop park`, [staying stopped](../timers-waits/#staying-stopped)) also serves `/stopped`.
- It binds before the daemon waits for the state, so it answers from the beginning, including on a standby.
  It closes only after the daemon has stopped, or once a parked daemon is ended.

| Path | `200` when | `503` body |
| --- | --- | --- |
| `/livez` | the daemon is a standby, starting, stopping or parked, or its host loop completed a pass within the stall window (2 minutes); body `ok` | `stalled`: the loop is stuck, for instance behind a call that ignores its bound |
| `/readyz` | the daemon is running and storage answers within 2 seconds, so it can accept and persist what it is sent; body `ready` | `standby` (another instance holds the state), `starting`, `stopping`, `parked` (stopped while quiescent, holding nothing) or `not_ready` (storage doesn't answer) |
| `/stopped` | the daemon is parked; the record of its stop as an `open-conduit.last-stop.v1` document (times and duty names only) | `404` until it parks |

**A degraded daemon is still ready.**
A package that failed to start, a generation that didn't build in this process, reconcile lag and a slow host loop all leave it accepting webhooks durably and serving everything else.
Taking it out of service would only refuse deliveries at the load balancer, and a restart forced by a startup probe would end the runs the rest of the daemon was serving without fixing, say, a missing binary.
`/v1/health` (`degraded`) and doctor report each of them.

**Startup probes.**
Point one at `/readyz` to catch a start that never finishes, since `/livez` passes while the daemon starts.
A standby is never ready, so where one is expected point the startup probe at `/livez`, or the orchestrator restarts the standby when the probe's threshold runs out.
That gives up the check on a start that never finishes.

## Local setup and editing

`init`, `config path|show|get|set|unset|check`, `config include add|remove` and `secret set` edit the config file locally and validate it offline against the daemon's registry ([operator setup](../operator-setup/)).

`secret set` reads a terminal line without echo, or all of piped input (up to 64 KiB, less one trailing newline), so a multi-line value such as a PEM key goes in with `secret set NAME < key.pem`.
Where it is stored is under [stored values](#stored-values); with `settings.secret_store` unset, that is the keyring first, then a reported `0600` `secrets.json`, and only the reference is persisted.
