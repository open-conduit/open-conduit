// The wire messages this SDK uses, as protocol/messages.go, protocol/wire.go
// and protocol/manifest.go encode them. Each is a schema and a type of the
// same name: the SDK decodes what the host sends through the schema, so a
// malformed message is refused instead of reaching extension code as a lie.
//
// protocol/typescript_parity_test.go checks every field here against the Go
// type's JSON fields, so a renamed or removed Go field fails the Go tests.
//
// Times are RFC 3339 strings. Bytes ([]byte in Go: KV values, artifact
// chunks) are base64 strings; the Host client converts them. Go sends a nil
// slice or map as null, hence the t.nullable on the ones the SDK decodes.

import { type Infer, t } from "./schema.ts";

// A newer host may add fields; ignoring them is what keeps old extensions working.
const open = { open: true };

/** A versioned payload: data is any JSON value, schema names its shape. */
export const Payload = t.object(
  {
    schema: t.optional(t.string()),
    data: t.optional(t.any()),
  },
  open,
);
export type Payload = Infer<typeof Payload>;

export const Key = t.object(
  {
    source: t.string(),
    external_id: t.string(),
  },
  open,
);
export type Key = Infer<typeof Key>;

export const Event = t.object(
  {
    id: t.optional(t.string()),
    type: t.string(),
    source: t.optional(t.string()),
    delivery_id: t.optional(t.string()),
    occurred_at: t.optional(t.string()),
    received_at: t.optional(t.string()),
    correlation_key: t.optional(Key),
    causation_id: t.optional(t.string()),
    work_id: t.optional(t.string()),
    execution_id: t.optional(t.string()),
    data: t.optional(Payload),
    // Who caused the Event, as kind:id, when the host knows. The host sets
    // it; an Event an extension submits never carries one.
    actor: t.optional(t.string()),
    // The client the actor acted through, as kind:id, when a client
    // credential acted for the actor (a person signed in to it).
    via: t.optional(t.string()),
    // The W3C traceparent of the request that caused the Event, when the
    // host accepted one with it.
    trace_parent: t.optional(t.string()),
    // Whether the Event observes an item the host accepted another version of
    // before under the same correlation key; absent, this is the first the
    // host heard of the item there. The host sets it.
    revises: t.optional(t.boolean()),
    // Whether only a route may make the Event a Work's input: one that no
    // route takes stays in its Work's history and ends no Wait. The source
    // sets it on what its Work shouldn't hear unless a route says so, such as
    // words by someone its config doesn't let in.
    route_only: t.optional(t.boolean()),
  },
  open,
);
export type Event = Infer<typeof Event>;

/** Who erased a record's words, and when. The record and its place stay. */
export const Erasure = t.object(
  {
    by: t.string(),
    at: t.string(),
  },
  open,
);
export type Erasure = Infer<typeof Erasure>;

export const AcceptedEvent = t.object(
  {
    event: Event,
    sequence: t.integer(),
    routed: t.boolean(),
    routed_work_id: t.optional(t.string()),
    disposition: t.optional(t.string()),
    scope_id: t.optional(t.string()),
    // A tombstone: the Event's payload has left the live log, so empty data
    // says nothing about what it carried.
    retired: t.optional(t.boolean()),
    erased: t.optional(Erasure),
  },
  open,
);
export type AcceptedEvent = Infer<typeof AcceptedEvent>;

export const DisplayLink = t.object(
  {
    label: t.string(),
    url: t.string(),
  },
  open,
);
export type DisplayLink = Infer<typeof DisplayLink>;

export const Display = t.object(
  {
    title: t.optional(t.string()),
    ref: t.optional(t.string()),
    requester: t.optional(t.string()),
    links: t.optional(t.array(DisplayLink)),
  },
  open,
);
export type Display = Infer<typeof Display>;

export const Work = t.object(
  {
    id: t.string(),
    kind: t.string(),
    scope_id: t.string(),
    state: t.string(),
    correlation_keys: t.nullable(t.array(Key)),
    context: Payload,
    parent_id: t.optional(t.string()),
    display: t.optional(Display),
    // The name of the route that created the Work, when one did.
    route: t.optional(t.string()),
    // The person who asked for the Work, as kind:id, when somebody did.
    requested_by: t.optional(t.string()),
    // The executor of the Work's latest attempt, when recorded.
    latest_executor: t.optional(t.string()),
    erased: t.optional(Erasure),
    revision: t.integer(),
    created_at: t.string(),
    updated_at: t.string(),
  },
  open,
);
export type Work = Infer<typeof Work>;

/** One Event for a Work that no attempt of it has read yet: queued, or accepted and not yet routed (unrouted). */
export const PendingInput = t.object(
  {
    event_id: t.string(),
    sequence: t.integer(),
    type: t.string(),
    binding: t.optional(t.string()),
    unrouted: t.optional(t.boolean()),
  },
  open,
);
export type PendingInput = Infer<typeof PendingInput>;

/**
 * What the runtime will do about a Work's latest failed attempt. While
 * blocked, no attempt starts until eligible_at, or without one until
 * something renews the Work. Exhausted: its automatic retries are spent, or
 * trying again can't help.
 */
export const RetryStatus = t.object(
  {
    execution_id: t.string(),
    failures: t.integer(),
    blocked: t.optional(t.boolean()),
    exhausted: t.optional(t.boolean()),
    eligible_at: t.optional(t.string()),
  },
  open,
);
export type RetryStatus = Infer<typeof RetryStatus>;

/**
 * What keeps a Work from starting, state.hold's answer (null for Work nothing
 * holds). kind is what placed the hold: usage_limit for Work whose account is
 * at its usage limit, outage for Work that a service it can't run without
 * didn't answer, secret for Work whose binding needs a secret that isn't stored
 * yet, budget, gate, admission or capacity, or absent for a person's.
 * With until, the Work is tried by itself then (for an outage, it or other Work
 * held for it, and past while one is trying); without, something else has to end
 * the hold. resets_at is, for a usage limit, the reset the provider gave, and
 * for capacity when the cause ends, if who refused the launch said. reason_code
 * is, for capacity, that refusal's own word for why, and detail its text, fit to
 * show to the person who asked (reason is for an operator); a refusal that named
 * no code has neither. An outage's are provider_unavailable and which service
 * isn't answering, and a secret's are secret_unavailable and which one isn't
 * stored, by its name in the config. A budget's are person_budget and that
 * limit, as "50 usd per month", when it is the one of the person who asked for
 * the Work (requested_by), whose count starts again at resets_at; any other
 * budget's hold has neither.
 */
export const HoldStatus = t.object(
  {
    kind: t.optional(t.string()),
    reason: t.optional(t.string()),
    at: t.string(),
    until: t.optional(t.string()),
    resets_at: t.optional(t.string()),
    reason_code: t.optional(t.string()),
    detail: t.optional(t.string()),
  },
  open,
);
export type HoldStatus = Infer<typeof HoldStatus>;

/**
 * Why ready Work that nothing holds hasn't started, state.start_delay's answer
 * (null when nothing is known to keep it back). code is the host's own code for
 * what kept its last start back, such as capacity_scope, finish_first or
 * scope_inactive. Queued Work only waits its turn and starts by itself once
 * there is room; otherwise something else has to change first.
 */
export const StartDelay = t.object(
  {
    code: t.string(),
    queued: t.optional(t.boolean()),
  },
  open,
);
export type StartDelay = Infer<typeof StartDelay>;

export const LeaseRef = t.object(
  {
    execution_id: t.string(),
    owner: t.string(),
    epoch: t.integer(),
  },
  open,
);
export type LeaseRef = Infer<typeof LeaseRef>;

/** A binding's workspace resource: its provider and that provider's config, as the operator wrote them. */
export const BindingResource = t.object(
  {
    provider: t.string(),
    config: t.optional(t.any()),
    // In an operation's authority, the version of the resource the Work is at: a read that names none is of this one.
    snapshot: t.optional(t.string()),
    // And what the Work's own changes to it go on, as the provider named it (a branch, say).
    line: t.optional(t.string()),
  },
  open,
);
export type BindingResource = Infer<typeof BindingResource>;

/** One way of reaching what a resource provider makes (extension.ResourceAccess). Accesses of one kind share an instance. */
export const ResourceAccess = t.object(
  {
    name: t.string(),
    kind: t.string(),
    summary: t.optional(t.string()),
  },
  open,
);
export type ResourceAccess = Infer<typeof ResourceAccess>;

/** A resource a binding grants its runs by name, made only when one asks (extension.ResourceGrant). */
export const ResourceGrant = t.object(
  {
    name: t.string(),
    provider: t.string(),
    config: t.optional(t.any()),
    access: t.nullable(t.array(ResourceAccess)),
    belongs_to: t.string(),
    limit: t.integer(),
  },
  open,
);
export type ResourceGrant = Infer<typeof ResourceGrant>;

/** The authority an operation call runs under: its scope, Work and grant. */
export const Authority = t.object(
  {
    scope_id: t.string(),
    work_id: t.string(),
    execution_id: t.string(),
    lease: LeaseRef,
    expires_at: t.string(),
    operations: t.optional(t.array(t.string())),
    event_types: t.optional(t.array(t.string())),
    trigger_id: t.optional(t.string()),
    // The connection the execution's binding names, whose secrets the operation may resolve.
    connection: t.optional(t.string()),
    // The workspace resource the execution's binding declares: its provider and that provider's config, passed on unread.
    resource: t.optional(BindingResource),
    // What the binding grants it besides, made when the run asks.
    resources: t.optional(t.array(ResourceGrant)),
    // The binding's access config for the extension called, which is then all the binding has of what the extension reaches.
    access: t.optional(t.any()),
    // The kinds of child Work the execution may ask for, each with what to ask it for.
    work_kinds: t.optional(
      t.array(
        t.object(
          { kind: t.string(), description: t.optional(t.string()) },
          open,
        ),
      ),
    ),
  },
  open,
);
export type Authority = Infer<typeof Authority>;

// Lifecycle.

export const HostInfo = t.object(
  {
    name: t.string(),
    version: t.string(),
  },
  open,
);
export type HostInfo = Infer<typeof HostInfo>;

export const InitializeParams = t.object(
  {
    protocol_versions: t.nullable(t.array(t.integer())),
    host: HostInfo,
    state_dir: t.string(),
    // The state directories of the container provider types the
    // extension declares, by type.
    container_dirs: t.optional(t.record(t.string())),
    // The host's container label (extension.ContainerLabelHost).
    container_host: t.optional(t.string()),
    // Labels the host made containers under before: listed as the host's
    // too, never put on a new container.
    container_former_hosts: t.optional(t.array(t.string())),
    // The state directories of the executors the extension declares, by
    // name: an executor keeps its runs under its own.
    executor_dirs: t.optional(t.record(t.string())),
    // The state directories of the resource provider types the extension
    // declares, by type: a provider keeps its leases and workspaces there.
    resource_dirs: t.optional(t.record(t.string())),
    // The directory of the operator's config file, against which a
    // relative path in a config object resolves ("" without a file).
    config_dir: t.optional(t.string()),
  },
  open,
);
export type InitializeParams = Infer<typeof InitializeParams>;

export const InitializeResult = t.object(
  {
    protocol_version: t.integer(),
    manifest: t.any(),
  },
  open,
);
export type InitializeResult = Infer<typeof InitializeResult>;

export const ConnectionEntry = t.object(
  {
    id: t.string(),
    type: t.string(),
    config: t.optional(t.any()),
    secrets: t.optional(t.array(t.string())),
  },
  open,
);
export type ConnectionEntry = Infer<typeof ConnectionEntry>;

/** One configured scope entry of one of the extension's types. */
export const ConfigEntry = t.object(
  {
    scope_id: t.string(),
    type: t.string(),
    config: t.optional(t.any()),
    secrets: t.optional(t.array(t.string())),
    name: t.optional(t.string()),
    connection: t.optional(ConnectionEntry),
    binding_connections: t.optional(t.array(ConnectionEntry)),
  },
  open,
);
export type ConfigEntry = Infer<typeof ConfigEntry>;

/** The connections one scope's bindings name, of the extension's connection types, whether or not the scope has one of its entries. */
export const ScopeConnections = t.object(
  {
    scope_id: t.string(),
    connections: t.nullable(t.array(ConnectionEntry)),
  },
  open,
);
export type ScopeConnections = Infer<typeof ScopeConnections>;

export const KVState = t.object(
  {
    stored: t.integer(),
    declared: t.integer(),
  },
  open,
);
export type KVState = Infer<typeof KVState>;

/** One binding's container: its scope and name, the provider and the binding's whole container config. */
export const ContainerUse = t.object(
  {
    scope_id: t.string(),
    binding: t.string(),
    provider: t.string(),
    config: t.any(),
  },
  open,
);
export type ContainerUse = Infer<typeof ContainerUse>;

export const ConfigureParams = t.object(
  {
    generation: t.string(),
    entries: t.optional(t.array(ConfigEntry)),
    disabled: t.optional(t.array(ConfigEntry)),
    public_url: t.optional(t.string()),
    dry_run: t.optional(t.boolean()),
    kv: KVState,
    // The enabled scopes' bindings whose container provider is one the
    // extension declares, in config order.
    containers: t.optional(t.array(ContainerUse)),
    // For each enabled scope, entry or not, the connections of the
    // extension's connection types its bindings name.
    binding_connections: t.optional(t.array(ScopeConnections)),
  },
  open,
);
export type ConfigureParams = Infer<typeof ConfigureParams>;

export const SandboxNeeds = t.object(
  {
    read: t.optional(t.array(t.string())),
    write: t.optional(t.array(t.string())),
    read_only: t.optional(t.array(t.string())),
    deny: t.optional(t.array(t.string())),
    hosts: t.optional(t.array(t.string())),
    sockets: t.optional(t.array(t.string())),
    terminal: t.optional(t.boolean()),
    loopback: t.optional(t.boolean()),
  },
  open,
);
export type SandboxNeeds = Infer<typeof SandboxNeeds>;

export const ValidateParams = t.object(
  {
    kind: t.string(),
    type: t.string(),
    config: t.optional(t.any()),
    secret_names: t.optional(t.array(t.string())),
    // The resource mode the binding's executor requests, for kind resource_sandbox only ("" for the config's default).
    mode: t.optional(t.string()),
    // The included folder a binding comes from (kind executor_folder), and whether it has a resource (that kind and executor).
    folder: t.optional(t.string()),
    resource: t.optional(t.boolean()),
    // For kind sources only: the entry as configure would send it.
    entry: t.optional(ConfigEntry),
    // For kind sandbox only: asks what should change in a valid policy as well.
    warnings: t.optional(t.boolean()),
    // For kind sandbox only: asks which of these a valid policy could never satisfy as well.
    needs: t.optional(SandboxNeeds),
    // For kind executor_needs only: the names in the binding's pass_env.
    pass_env: t.optional(t.array(t.string())),
  },
  open,
);
export type ValidateParams = Infer<typeof ValidateParams>;

// Operations, tasks and checks.

export const OperationParams = t.object(
  {
    operation: t.string(),
    authority: Authority,
    input: Payload,
    request_id: t.optional(t.string()),
  },
  open,
);
export type OperationParams = Infer<typeof OperationParams>;

export const OperationResult = t.object(
  {
    output: Payload,
  },
  open,
);
export type OperationResult = Infer<typeof OperationResult>;

export const TaskRunParams = t.object(
  {
    task: t.string(),
  },
  open,
);
export type TaskRunParams = Infer<typeof TaskRunParams>;

/** What runs a sleeping task before its time. */
export const TaskWake = t.object(
  {
    families: t.optional(t.array(t.string())),
    work: t.optional(t.boolean()),
  },
  open,
);
export type TaskWake = Infer<typeof TaskWake>;

/** What a task says about its next run; empty keeps its declared interval. */
export const TaskRunResult = t.object(
  {
    next_run_at: t.optional(t.string()),
    wake: t.optional(TaskWake),
    /** Nothing to do until the package (`task.wake`) or the host wakes it. */
    idle: t.optional(t.boolean()),
  },
  open,
);
export type TaskRunResult = Infer<typeof TaskRunResult>;

export const CheckRunParams = t.object(
  {
    check: t.string(),
    deep: t.optional(t.boolean()),
    config: t.any(),
  },
  open,
);
export type CheckRunParams = Infer<typeof CheckRunParams>;

export const CheckRunResult = t.object(
  {
    ok: t.boolean(),
    detail: t.optional(t.string()),
    status: t.optional(t.string()),
    code: t.optional(t.string()),
    items: t.optional(t.array(t.string())),
    data: t.optional(Payload),
  },
  open,
);
export type CheckRunResult = Infer<typeof CheckRunResult>;

// Extension-to-host calls.

export const KVGetParams = t.object(
  {
    namespace: t.string(),
    key: t.string(),
  },
  open,
);
export type KVGetParams = Infer<typeof KVGetParams>;

export const KVEntry = t.object(
  {
    key: t.string(),
    value: t.nullable(t.string()),
    version: t.string(),
  },
  open,
);
export type KVEntry = Infer<typeof KVEntry>;

export const KVGetResult = t.object(
  {
    found: t.boolean(),
    entry: KVEntry,
  },
  open,
);
export type KVGetResult = Infer<typeof KVGetResult>;

export const KVListParams = t.object(
  {
    namespace: t.string(),
    prefix: t.optional(t.string()),
    paged: t.optional(t.boolean()),
    after: t.optional(t.string()),
  },
  open,
);
export type KVListParams = Infer<typeof KVListParams>;

export const KVListResult = t.object(
  {
    entries: t.nullable(t.array(KVEntry)),
    next: t.optional(t.string()),
  },
  open,
);
export type KVListResult = Infer<typeof KVListResult>;

/** A precondition: the key holds version, or is absent. */
export const KVCheck = t.object(
  {
    namespace: t.string(),
    key: t.string(),
    version: t.optional(t.string()),
    absent: t.optional(t.boolean()),
  },
  open,
);
export type KVCheck = Infer<typeof KVCheck>;

export const KVPut = t.object(
  {
    namespace: t.string(),
    key: t.string(),
    value: t.string(),
  },
  open,
);
export type KVPut = Infer<typeof KVPut>;

export const KVDelete = t.object(
  {
    namespace: t.string(),
    key: t.string(),
  },
  open,
);
export type KVDelete = Infer<typeof KVDelete>;

/** An item an operation made for a Work (extension.Opened). */
export const Opened = t.object(
  {
    id: t.string(),
    work_id: t.string(),
    execution_id: t.optional(t.string()),
    keys: t.optional(t.array(Key)),
    scope_id: t.optional(t.string()),
    display: t.optional(Display),
    at: t.optional(t.string()),
  },
  open,
);
export type Opened = Infer<typeof Opened>;

export const KVCommitParams = t.object(
  {
    lease: t.optional(LeaseRef),
    checks: t.optional(t.array(KVCheck)),
    puts: t.optional(t.array(KVPut)),
    deletes: t.optional(t.array(KVDelete)),
    opened: t.optional(t.array(Opened)),
  },
  open,
);
export type KVCommitParams = Infer<typeof KVCommitParams>;

/** A Work's position in a state.works order: the next page starts after it. */
export const WorkCursor = t.object(
  {
    at: t.string(),
    id: t.string(),
  },
  open,
);
export type WorkCursor = Infer<typeof WorkCursor>;

export const StateParams = t.object(
  {
    id: t.optional(t.string()),
    scope_id: t.optional(t.string()),
    after: t.optional(t.integer()),
    limit: t.optional(t.integer()),
    states: t.optional(t.array(t.string())),
    kind: t.optional(t.string()),
    parent_id: t.optional(t.string()),
    sources: t.optional(t.array(t.string())),
    executor: t.optional(t.string()),
    correlation: t.optional(Key),
    updated_since: t.optional(t.string()),
    order: t.optional(t.string()),
    cursor: t.optional(WorkCursor),
    key_prefix: t.optional(Key),
    source: t.optional(t.string()),
    delivery_id: t.optional(t.string()),
    type: t.optional(t.string()),
    scopes: t.optional(t.array(t.string())),
    paged: t.optional(t.boolean()),
  },
  open,
);
export type StateParams = Infer<typeof StateParams>;

/** A page of Events: next, when set, is the after of the next one. */
export const EventsPage = t.object(
  {
    events: t.nullable(t.array(AcceptedEvent)),
    next: t.optional(t.integer()),
  },
  open,
);
export type EventsPage = Infer<typeof EventsPage>;

/** A page of Work: next, when set, is the cursor of the next one. */
export const WorksPage = t.object(
  {
    works: t.nullable(t.array(Work)),
    next: t.optional(WorkCursor),
  },
  open,
);
export type WorksPage = Infer<typeof WorksPage>;

export const EventAcceptParams = t.object(
  {
    scope_id: t.string(),
    parent: t.string(),
    event: Event,
    checks: t.optional(t.array(KVCheck)),
    records: t.optional(t.array(KVPut)),
    deletes: t.optional(t.array(KVDelete)),
  },
  open,
);
export type EventAcceptParams = Infer<typeof EventAcceptParams>;

export const EventAcceptResult = t.object(
  {
    event: AcceptedEvent,
    // False when the host already had this Event: accepting is idempotent.
    added: t.boolean(),
  },
  open,
);
export type EventAcceptResult = Infer<typeof EventAcceptResult>;

export const SecretResolveParams = t.object(
  {
    scope_id: t.string(),
    connection: t.optional(t.string()),
    // A binding in the scope whose executor is one of the extension's own.
    binding: t.optional(t.string()),
    // The grant probe.serve carried, for the secrets of the connection that probe runs through.
    probe_grant: t.optional(t.string()),
    // The values are what a webhook delivery is checked against, so the host may answer with what it resolved up to a minute ago.
    delivery: t.optional(t.boolean()),
    names: t.array(t.string()),
  },
  open,
);
export type SecretResolveParams = Infer<typeof SecretResolveParams>;

export const SecretResolveResult = t.object(
  {
    values: t.nullable(t.record(t.string())),
  },
  open,
);
export type SecretResolveResult = Infer<typeof SecretResolveResult>;

// secret.unresolved: which secrets a binding one of the extension's routes binds selects for its runs, with the named grants applied, don't resolve now. Names and safe codes, never values.
export const SecretUnresolvedParams = t.object(
  {
    scope_id: t.string(),
    binding: t.string(),
    grants: t.optional(t.array(t.string())),
  },
  open,
);
export type SecretUnresolvedParams = Infer<typeof SecretUnresolvedParams>;

export const UnresolvedSecret = t.object(
  {
    name: t.string(),
    code: t.string(),
  },
  open,
);
export type UnresolvedSecret = Infer<typeof UnresolvedSecret>;

export const SecretUnresolvedResult = t.object(
  {
    secrets: t.nullable(t.array(UnresolvedSecret)),
  },
  open,
);
export type SecretUnresolvedResult = Infer<typeof SecretUnresolvedResult>;

// secret.keep, secret.kept and secret.drop: a secret the extension keeps for itself in the daemon's secret store (extension.KeptSecrets).
export const SecretKeepParams = t.object(
  {
    name: t.string(),
    value: t.string(),
  },
  open,
);
export type SecretKeepParams = Infer<typeof SecretKeepParams>;

export const SecretKeptParams = t.object(
  {
    name: t.string(),
  },
  open,
);
export type SecretKeptParams = Infer<typeof SecretKeptParams>;

export const SecretKeptResult = t.object(
  {
    value: t.string(),
  },
  open,
);
export type SecretKeptResult = Infer<typeof SecretKeptResult>;

// credential.verify (protocol/surfaces.go): the host asks a credential
// verifier package about one bearer credential it didn't issue itself,
// offered to one trusted issuer. The package answers who it names, or
// refuses; the host decides what that subject may do.

export const CredentialVerifyParams = t.object(
  {
    // The declared verifier type.
    type: t.string(),
    // The host's ID for the trusted issuer.
    issuer: t.string(),
    // The issuer's config (schema core.auth.issuer.v1), as the admin gave it.
    config: Payload,
    // The bearer credential exactly as the request carried it.
    token: t.string(),
  },
  open,
);
export type CredentialVerifyParams = Infer<typeof CredentialVerifyParams>;

export const CredentialVerifyResult = t.object(
  {
    subject: t.string(),
    // What the issuer calls the person, for views to show.
    name: t.optional(t.string()),
    groups: t.optional(t.array(t.string())),
    // When the credential stops being valid (RFC 3339, required).
    expires_at: t.string(),
  },
  open,
);
export type CredentialVerifyResult = Infer<typeof CredentialVerifyResult>;

// container_provider.* (protocol/surfaces.go): the host binds a container
// provider package to an attempt (extension.BindContainer), which merges
// the protected set into the needs, pins the plan's digest and the
// container, and keeps stop, reconcile and removal; the package plans,
// creates and reports containers, and, as it declares, names the
// toolbelt forward's address, places launches and runs commands at the
// placement, collects an exited run's output, and reattaches a recovered
// run.

export const ResourceOwner = t.object(
  {
    scope_id: t.string(),
    work_id: t.string(),
    execution_id: t.string(),
  },
  open,
);
export type ResourceOwner = Infer<typeof ResourceOwner>;

export const SandboxLaunch = t.object(
  {
    argv: t.nullable(t.array(t.string())),
    dir: t.optional(t.string()),
    env: t.optional(t.array(t.string())),
    wrapper_env: t.optional(t.array(t.string())),
    run_dir: t.optional(t.string()),
    secrets: t.optional(t.array(t.string())),
    tty: t.optional(t.boolean()),
  },
  open,
);
export type SandboxLaunch = Infer<typeof SandboxLaunch>;

/** One attempt's host-set paths (extension.SandboxPaths). */
export const SandboxPaths = t.object(
  {
    workspace: t.optional(t.string()),
    run: t.optional(t.string()),
    toolbelt: t.optional(t.string()),
    records: t.optional(t.string()),
    home: t.optional(t.string()),
    // Set when the workspace is at the launch's site, not on the host.
    site: t.optional(t.string()),
  },
  open,
);
export type SandboxPaths = Infer<typeof SandboxPaths>;

export const ContainerRef = t.object(
  {
    id: t.string(),
    labels: t.optional(t.record(t.string())),
  },
  open,
);
export type ContainerRef = Infer<typeof ContainerRef>;

export const ContainerState = t.object(
  {
    ref: ContainerRef,
    daemon: t.optional(t.string()),
    image: t.optional(t.string()),
    running: t.optional(t.boolean()),
    gone: t.optional(t.boolean()),
    exit_code: t.optional(t.integer()),
    // RFC 3339; left out until the container has started.
    started_at: t.optional(t.string()),
    mounts: t.optional(t.array(t.string())),
  },
  open,
);
export type ContainerState = Infer<typeof ContainerState>;

export const ContainerPlan = t.object(
  {
    image: t.string(),
    // The host computes the digest itself from image and data.
    digest: t.optional(t.string()),
    summary: t.optional(t.string()),
    data: Payload,
  },
  open,
);
export type ContainerPlan = Infer<typeof ContainerPlan>;

/** A machine's size (extension.ContainerSize): CPUs, which may be fractional, and memory in bytes. */
export const ContainerSize = t.object(
  {
    cpus: t.optional(t.number()),
    memory_bytes: t.optional(t.integer()),
  },
  open,
);
export type ContainerSize = Infer<typeof ContainerSize>;

export const ContainerCreated = t.object(
  {
    ref: ContainerRef,
    daemon: t.optional(t.string()),
    argv: t.nullable(t.array(t.string())),
    env: t.optional(t.array(t.string())),
    // The provider's own record of the container, which the host pins and
    // hands back to container_provider.reattach.
    record: t.optional(Payload),
    // The machine the provider actually provisioned (its rounding, its
    // instance type, its default), absent when it can't tell. The host
    // pins it and the usage record carries it in place of the limits.
    size: t.optional(ContainerSize),
    // On container_provider.reattach's answer only: the new wrapper writes
    // the run's whole output from its start, so an executor starts its copy
    // afresh. Absent, it relays only what the run writes from the reattach
    // on, and an executor adds that to the copy it has.
    replays: t.optional(t.boolean()),
  },
  open,
);
export type ContainerCreated = Infer<typeof ContainerCreated>;

/** A segment's pinned container (extension.ContainerPin). */
export const ContainerPin = t.object(
  {
    provider: t.optional(t.string()),
    digest: t.string(),
    summary: t.optional(t.string()),
    image: t.string(),
    daemon: t.string(),
    id: t.string(),
    run: t.string(),
    at: t.string(),
    workspace: t.optional(t.string()),
    site: t.optional(t.string()),
    cpus: t.optional(t.number()),
    memory: t.optional(t.string()),
    size: t.optional(ContainerSize),
    paths: t.optional(SandboxPaths),
    token_file: t.optional(t.string()),
    record: t.optional(Payload),
    instance: t.optional(t.string()),
  },
  open,
);
export type ContainerPin = Infer<typeof ContainerPin>;

export const ContainerProviderPlanParams = t.object(
  {
    type: t.string(),
    owner: ResourceOwner,
    // The binding's whole container config (schema open-conduit.container.v1).
    config: Payload,
    paths: SandboxPaths,
    needs: SandboxNeeds,
    launch: SandboxLaunch,
    // Where a provider declared with place placed the execution.
    placement: t.optional(t.string()),
  },
  open,
);
export type ContainerProviderPlanParams = Infer<
  typeof ContainerProviderPlanParams
>;

export const ContainerProviderCreateParams = t.object(
  {
    type: t.string(),
    plan: ContainerPlan,
    labels: t.nullable(t.record(t.string())),
  },
  open,
);
export type ContainerProviderCreateParams = Infer<
  typeof ContainerProviderCreateParams
>;

/** Names one container: signal, stop, inspect, remove and collect. */
export const ContainerProviderRefParams = t.object(
  {
    type: t.string(),
    ref: ContainerRef,
    signal: t.optional(t.string()),
    grace_millis: t.optional(t.integer()),
  },
  open,
);
export type ContainerProviderRefParams = Infer<
  typeof ContainerProviderRefParams
>;

export const ContainerProviderListParams = t.object(
  {
    type: t.string(),
    // An owner with no execution_id lists every container of the host.
    owner: ResourceOwner,
  },
  open,
);
export type ContainerProviderListParams = Infer<
  typeof ContainerProviderListParams
>;

export const ContainerList = t.object(
  {
    containers: t.array(ContainerState),
  },
  open,
);
export type ContainerList = Infer<typeof ContainerList>;

export const ContainerProviderForwardParams = t.object(
  {
    type: t.string(),
    config: Payload,
  },
  open,
);
export type ContainerProviderForwardParams = Infer<
  typeof ContainerProviderForwardParams
>;

export const ContainerForward = t.object(
  {
    // A literal loopback or private IP; empty when the provider's
    // containers reach the toolbelt's socket itself.
    address: t.optional(t.string()),
  },
  open,
);
export type ContainerForward = Infer<typeof ContainerForward>;

/** The forward's material (extension.ForwardMaterial): where it is served, under which CA, the execution's client certificate and key, and its current token. */
export const ForwardMaterial = t.object(
  {
    host: t.string(),
    port: t.string(),
    ca: t.string(),
    client: t.string(),
    token: t.string(),
  },
  open,
);
export type ForwardMaterial = Infer<typeof ForwardMaterial>;

/** Hands a provider declared with deliver_forward the forward's material for a running container (container_provider.deliver_forward). */
export const ContainerProviderDeliverForwardParams = t.object(
  {
    type: t.string(),
    ref: ContainerRef,
    material: ForwardMaterial,
  },
  open,
);
export type ContainerProviderDeliverForwardParams = Infer<
  typeof ContainerProviderDeliverForwardParams
>;

export const ContainerProviderPlaceParams = t.object(
  {
    type: t.string(),
    owner: ResourceOwner,
    config: Payload,
    // The placement the Work last ran at.
    prefer: t.optional(t.string()),
  },
  open,
);
export type ContainerProviderPlaceParams = Infer<
  typeof ContainerProviderPlaceParams
>;

export const Placement = t.object(
  {
    id: t.string(),
    daemon: t.string(),
    summary: t.optional(t.string()),
    // The store the placement reaches, from a provider declared with store.
    store: t.optional(t.string()),
  },
  open,
);
export type Placement = Infer<typeof Placement>;

/** A command to run at a placement; stdin, like the result's output, is base64. */
export const SiteCommand = t.object(
  {
    argv: t.nullable(t.array(t.string())),
    dir: t.optional(t.string()),
    env: t.optional(t.array(t.string())),
    stdin: t.optional(t.string()),
    timeout_millis: t.optional(t.integer()),
    toolbelt: t.optional(t.string()),
    token_file: t.optional(t.string()),
  },
  open,
);
export type SiteCommand = Infer<typeof SiteCommand>;

export const SiteResult = t.object(
  {
    exit_code: t.integer(),
    stdout: t.optional(t.string()),
    stderr: t.optional(t.string()),
    truncated: t.optional(t.boolean()),
  },
  open,
);
export type SiteResult = Infer<typeof SiteResult>;

export const ContainerProviderSiteRunParams = t.object(
  {
    type: t.string(),
    placement: t.string(),
    command: SiteCommand,
  },
  open,
);
export type ContainerProviderSiteRunParams = Infer<
  typeof ContainerProviderSiteRunParams
>;

/** One use of a site's store: from runs there, and to at the site with what it wrote. */
export const StoreCommand = t.object(
  {
    key: t.string(),
    from: SiteCommand,
    to: t.optional(SiteCommand),
  },
  open,
);
export type StoreCommand = Infer<typeof StoreCommand>;

export const StoreResult = t.object(
  {
    from: SiteResult,
    to: t.optional(SiteResult),
  },
  open,
);
export type StoreResult = Infer<typeof StoreResult>;

export const ContainerProviderStoreRunParams = t.object(
  {
    type: t.string(),
    placement: t.string(),
    command: StoreCommand,
  },
  open,
);
export type ContainerProviderStoreRunParams = Infer<
  typeof ContainerProviderStoreRunParams
>;

export const ContainerProviderReattachParams = t.object(
  {
    type: t.string(),
    ref: ContainerRef,
    pin: ContainerPin,
    // This host's paths for the run.
    paths: SandboxPaths,
    token_file: t.optional(t.string()),
    // Whether this host is the one that launched the run.
    same_host: t.optional(t.boolean()),
  },
  open,
);
export type ContainerProviderReattachParams = Infer<
  typeof ContainerProviderReattachParams
>;

// secret.serve, secret.store and secret.delete (protocol/surfaces.go): the
// host asks a secret provider package for the value a reference of a
// scheme it declares names, and a writable scheme's package to store or
// remove one. A result carries the value or reference, or a safe refusal
// code, never both.

export const SecretServeParams = t.object(
  {
    scheme: t.string(),
    // The reference text after "<scheme>:", as the operator wrote it.
    reference: t.string(),
  },
  open,
);
export type SecretServeParams = Infer<typeof SecretServeParams>;

export const SecretServeResult = t.object(
  {
    value: t.optional(t.string()),
    code: t.optional(t.string()),
  },
  open,
);
export type SecretServeResult = Infer<typeof SecretServeResult>;

export const SecretStoreParams = t.object(
  {
    scheme: t.string(),
    // The operator's name for the value in the daemon's secret store.
    name: t.string(),
    value: t.string(),
    // The operator's opaque config for the scheme's store (settings.secret_store.config).
    config: t.optional(t.any()),
    // The secret store's stable identity: every host sharing one installation's state has the same.
    owner: t.string(),
  },
  open,
);
export type SecretStoreParams = Infer<typeof SecretStoreParams>;

export const SecretStoreResult = t.object(
  {
    reference: t.optional(t.string()),
    code: t.optional(t.string()),
  },
  open,
);
export type SecretStoreResult = Infer<typeof SecretStoreResult>;

export const SecretDeleteParams = t.object(
  {
    scheme: t.string(),
    reference: t.string(),
    owner: t.string(),
  },
  open,
);
export type SecretDeleteParams = Infer<typeof SecretDeleteParams>;

export const SecretDeleteResult = t.object(
  {
    code: t.optional(t.string()),
  },
  open,
);
export type SecretDeleteResult = Infer<typeof SecretDeleteResult>;

export const ArtifactCreateParams = t.object(
  {
    media_type: t.string(),
  },
  open,
);
export type ArtifactCreateParams = Infer<typeof ArtifactCreateParams>;

export const ArtifactCreateResult = t.object(
  {
    writer: t.string(),
  },
  open,
);
export type ArtifactCreateResult = Infer<typeof ArtifactCreateResult>;

export const ArtifactWriteParams = t.object(
  {
    writer: t.string(),
    chunk: t.string(),
  },
  open,
);
export type ArtifactWriteParams = Infer<typeof ArtifactWriteParams>;

export const ArtifactTarget = t.object(
  {
    writer: t.string(),
  },
  open,
);
export type ArtifactTarget = Infer<typeof ArtifactTarget>;

export const ArtifactRef = t.object(
  {
    id: t.string(),
    size: t.integer(),
    media_type: t.optional(t.string()),
    // The content's SHA-256; return the ref artifact.commit gave unchanged.
    sha256: t.optional(t.string()),
  },
  open,
);
export type ArtifactRef = Infer<typeof ArtifactRef>;

// artifact.read: up to length bytes (at most MaxChunkBytes) of content the
// host lets the extension read, a file a toolbelt call it is serving names
// (its input's `file`), only while it serves that call. The chunk is base64.
export const ArtifactReadParams = t.object(
  {
    artifact: ArtifactRef,
    offset: t.integer(),
    length: t.integer(),
  },
  open,
);
export type ArtifactReadParams = Infer<typeof ArtifactReadParams>;

export const ArtifactReadResult = t.object(
  {
    chunk: t.string(),
    eof: t.boolean(),
  },
  open,
);
export type ArtifactReadResult = Infer<typeof ArtifactReadResult>;

/**
 * A toolbelt file (extension.File): content the host holds for a call, by
 * reference. An operation's input names the file an agent sent as `file`
 * (the os client sends a file_path and fills it in); an output with
 * FileSchema hands one back as `file`, written with Host.artifact.
 */
export const ToolbeltFile = t.object(
  {
    id: t.string(),
    size: t.integer(),
    media_type: t.optional(t.string()),
    sha256: t.optional(t.string()),
    name: t.optional(t.string()),
  },
  open,
);
export type ToolbeltFile = Infer<typeof ToolbeltFile>;

/** The schema of an output that hands the caller a file (extension.FileSchema). */
export const FileSchema = "open-conduit.toolbelt.file.v1";

// backup_destination.* (protocol/surfaces.go): the host stores a backup
// bundle's files with a package's destination and fetches them back, a
// file at a time in chunks of at most MaxChunkBytes. Chunks are base64.

export const BackupTargetParams = t.object(
  {
    // The declared destination type.
    type: t.string(),
    // The operator's name for the destination.
    name: t.string(),
    // Its config (schema core.config.backup_destination.v1), as the operator wrote it.
    config: Payload,
  },
  open,
);
export type BackupTargetParams = Infer<typeof BackupTargetParams>;

export const BackupWriteParams = t.object(
  {
    target: BackupTargetParams,
    bundle: t.string(),
    path: t.string(),
    // The whole file's size.
    size: t.integer(),
    // The host's ID for this put.
    upload: t.string(),
    offset: t.integer(),
    chunk: t.optional(t.string()),
    // The last chunk: the answer says the file is stored.
    final: t.optional(t.boolean()),
  },
  open,
);
export type BackupWriteParams = Infer<typeof BackupWriteParams>;

export const BackupAbortParams = t.object(
  {
    upload: t.string(),
  },
  open,
);
export type BackupAbortParams = Infer<typeof BackupAbortParams>;

export const BackupListParams = t.object(
  {
    target: BackupTargetParams,
  },
  open,
);
export type BackupListParams = Infer<typeof BackupListParams>;

export const BackupListResult = t.object(
  {
    bundles: t.nullable(t.array(t.string())),
  },
  open,
);
export type BackupListResult = Infer<typeof BackupListResult>;

export const BackupFilesParams = t.object(
  {
    target: BackupTargetParams,
    bundle: t.string(),
  },
  open,
);
export type BackupFilesParams = Infer<typeof BackupFilesParams>;

export const BackupFileEntry = t.object(
  {
    path: t.string(),
    size: t.integer(),
  },
  open,
);
export type BackupFileEntry = Infer<typeof BackupFileEntry>;

export const BackupFilesResult = t.object(
  {
    files: t.nullable(t.array(BackupFileEntry)),
  },
  open,
);
export type BackupFilesResult = Infer<typeof BackupFilesResult>;

export const BackupStoredParams = t.object(
  {
    target: BackupTargetParams,
  },
  open,
);
export type BackupStoredParams = Infer<typeof BackupStoredParams>;

export const BackupStoredEntry = t.object(
  {
    name: t.string(),
    // When the newest of its files was stored, RFC 3339.
    modified: t.string(),
  },
  open,
);
export type BackupStoredEntry = Infer<typeof BackupStoredEntry>;

export const BackupStoredResult = t.object(
  {
    stored: t.nullable(t.array(BackupStoredEntry)),
  },
  open,
);
export type BackupStoredResult = Infer<typeof BackupStoredResult>;

export const BackupDeleteParams = t.object(
  {
    target: BackupTargetParams,
    bundle: t.string(),
    path: t.string(),
  },
  open,
);
export type BackupDeleteParams = Infer<typeof BackupDeleteParams>;

export const BackupReadParams = t.object(
  {
    target: BackupTargetParams,
    bundle: t.string(),
    path: t.string(),
    offset: t.integer(),
    // At most MaxChunkBytes.
    length: t.integer(),
  },
  open,
);
export type BackupReadParams = Infer<typeof BackupReadParams>;

export const BackupReadResult = t.object(
  {
    chunk: t.optional(t.string()),
    // The part reaches the file's end.
    eof: t.optional(t.boolean()),
  },
  open,
);
export type BackupReadResult = Infer<typeof BackupReadResult>;

// The artifact provider protocol (protocol/artifactstore): not the
// extension protocol, but a store process the state directory's
// storage.json names, which the host starts and speaks JSON-RPC to.
// Chunks are base64, at most ArtifactStoreChunk bytes.

export const ArtifactStoreInitializeParams = t.object(
  {
    version: t.integer(),
    // The store to open, in the provider's own terms.
    location: t.string(),
  },
  open,
);
export type ArtifactStoreInitializeParams = Infer<
  typeof ArtifactStoreInitializeParams
>;

export const ArtifactStoreInitializeResult = t.object(
  {
    version: t.integer(),
    // Whether another host can reach what the store holds; left out, no claim either way.
    shared: t.optional(t.boolean()),
  },
  open,
);
export type ArtifactStoreInitializeResult = Infer<
  typeof ArtifactStoreInitializeResult
>;

export const ArtifactStoreRef = t.object(
  {
    id: t.string(),
    size: t.integer(),
    media_type: t.string(),
    sha256: t.optional(t.string()),
  },
  open,
);
export type ArtifactStoreRef = Infer<typeof ArtifactStoreRef>;

export const ArtifactStoreCreateParams = t.object(
  {
    media_type: t.string(),
  },
  open,
);
export type ArtifactStoreCreateParams = Infer<typeof ArtifactStoreCreateParams>;

export const ArtifactStoreHandle = t.object(
  {
    handle: t.string(),
  },
  open,
);
export type ArtifactStoreHandle = Infer<typeof ArtifactStoreHandle>;

export const ArtifactStoreChunkParams = t.object(
  {
    handle: t.string(),
    chunk: t.nullable(t.string()),
  },
  open,
);
export type ArtifactStoreChunkParams = Infer<typeof ArtifactStoreChunkParams>;

export const ArtifactStoreReadResult = t.object(
  {
    chunk: t.optional(t.string()),
    eof: t.optional(t.boolean()),
  },
  open,
);
export type ArtifactStoreReadResult = Infer<typeof ArtifactStoreReadResult>;

export const ArtifactStoreClaimParams = t.object(
  {
    // The claiming installation's ID.
    installation: t.string(),
    // Replace another installation's claim (an operator's forced takeover).
    take_over: t.optional(t.boolean()),
  },
  open,
);
export type ArtifactStoreClaimParams = Infer<typeof ArtifactStoreClaimParams>;

export const ArtifactStoreCheckOwnerParams = t.object(
  {
    installation: t.string(),
  },
  open,
);
export type ArtifactStoreCheckOwnerParams = Infer<
  typeof ArtifactStoreCheckOwnerParams
>;

export const ArtifactStoreListParams = t.object(
  {
    after: t.optional(t.string()),
    limit: t.integer(),
  },
  open,
);
export type ArtifactStoreListParams = Infer<typeof ArtifactStoreListParams>;

export const ArtifactStoreListItem = t.object(
  {
    ref: ArtifactStoreRef,
    // When it was committed (RFC 3339).
    published_at: t.string(),
  },
  open,
);
export type ArtifactStoreListItem = Infer<typeof ArtifactStoreListItem>;

export const ArtifactStoreListResult = t.object(
  {
    items: t.nullable(t.array(ArtifactStoreListItem)),
  },
  open,
);
export type ArtifactStoreListResult = Infer<typeof ArtifactStoreListResult>;

// Ingress: sources, deliveries, push and reconcile (protocol.Source and on).

/** A source's namespace (its correlation keys' source) in a scope. */
export const Source = t.object(
  {
    namespace: t.string(),
    scope_id: t.string(),
  },
  open,
);
export type Source = Infer<typeof Source>;

/** One delivery of a push (a webhook's body); body is base64. */
export const Delivery = t.object(
  {
    id: t.string(),
    received_at: t.string(),
    content_type: t.optional(t.string()),
    body: t.optional(t.string()),
  },
  open,
);
export type Delivery = Infer<typeof Delivery>;

export const EventFamily = t.object(
  {
    type: t.string(),
    re_derivable: t.boolean(),
    loss: t.optional(t.string()),
  },
  open,
);
export type EventFamily = Infer<typeof EventFamily>;

/** What a source holds of one object now: its ID, version and the Event it maps to. */
export const Observation = t.object(
  {
    id: t.string(),
    version: t.string(),
    event: Event,
  },
  open,
);
export type Observation = Infer<typeof Observation>;

export const PushResult = t.object(
  {
    observations: t.optional(t.array(Observation)),
    // Only for families declared not re-derivable.
    events: t.optional(t.array(Event)),
  },
  open,
);
export type PushResult = Infer<typeof PushResult>;

export const Scan = t.object(
  {
    source: Source,
    scan_id: t.optional(t.string()),
    cursor: t.optional(t.string()),
    checkpoint: t.optional(t.string()),
  },
  open,
);
export type Scan = Infer<typeof Scan>;

/**
 * An item a reconcile page could not read. id names it as an observation's
 * id does; code and message say why, and must be free of secrets.
 */
export const UnreadItem = t.object(
  {
    id: t.string(),
    code: t.optional(t.string()),
    message: t.optional(t.string()),
  },
  open,
);
export type UnreadItem = Infer<typeof UnreadItem>;

/**
 * One page of a reconcile. complete certifies the scan covered the whole
 * source across its pages; false with no next_cursor is a partial scan,
 * never proof that anything is gone. not_before (an RFC 3339 time) says the
 * provider can't answer this page yet, a rate limit say: such a page has no
 * observations, is not complete and repeats the scan's cursor as next_cursor,
 * and the host asks for it again at that time without counting a failure.
 * unread names items the page came to but could not read: the host accepts
 * the rest, reports nothing absent and scans again after a backoff.
 */
export const Snapshot = t.object(
  {
    scan_id: t.string(),
    observations: t.optional(t.array(Observation)),
    next_cursor: t.optional(t.string()),
    complete: t.boolean(),
    checkpoint: t.optional(t.string()),
    not_before: t.optional(t.string()),
    unread: t.optional(t.array(UnreadItem)),
  },
  open,
);
export type Snapshot = Infer<typeof Snapshot>;

/** A source an entry registers at configure. */
export const SourceDecl = t.object(
  {
    name: t.string(),
    source: Source,
    interval_seconds: t.integer(),
    // For a host with no webhook listener.
    poll_interval_seconds: t.optional(t.integer()),
    families: t.array(EventFamily),
  },
  open,
);
export type SourceDecl = Infer<typeof SourceDecl>;

export const ConfigureResult = t.object(
  {
    sources: t.optional(t.array(SourceDecl)),
    // Each under /<name>/; a path covers the paths beneath it.
    webhook_paths: t.optional(t.array(t.string())),
    kv_version: t.integer(),
  },
  open,
);
export type ConfigureResult = Infer<typeof ConfigureResult>;

export const IngressPushParams = t.object(
  {
    name: t.string(),
    source: Source,
    delivery: Delivery,
  },
  open,
);
export type IngressPushParams = Infer<typeof IngressPushParams>;

export const IngressReconcileParams = t.object(
  {
    name: t.string(),
    scan: Scan,
  },
  open,
);
export type IngressReconcileParams = Infer<typeof IngressReconcileParams>;

export const IngressDeliverParams = t.object(
  {
    name: t.string(),
    delivery: Delivery,
  },
  open,
);
export type IngressDeliverParams = Infer<typeof IngressDeliverParams>;

/** A delivery's accepted Events; added[i] is false for one already accepted (a retry). */
export const IngressDeliverResult = t.object(
  {
    accepted: t.nullable(t.array(AcceptedEvent)),
    added: t.nullable(t.array(t.boolean())),
  },
  open,
);
export type IngressDeliverResult = Infer<typeof IngressDeliverResult>;

/** One HTTP request on a webhook path the extension registered; body is base64. */
export const WebhookHandleParams = t.object(
  {
    path: t.string(),
    method: t.string(),
    query: t.optional(t.string()),
    header: t.optional(t.record(t.array(t.string()))),
    body: t.optional(t.string()),
    received_at: t.string(),
    forward_id: t.optional(t.string()),
  },
  open,
);
export type WebhookHandleParams = Infer<typeof WebhookHandleParams>;

export const WebhookHandleResult = t.object(
  {
    status: t.integer(),
    header: t.optional(t.record(t.array(t.string()))),
    body: t.optional(t.string()),
  },
  open,
);
export type WebhookHandleResult = Infer<typeof WebhookHandleResult>;

/** Who is connected to a delivery address: the service's own ID for it, never secret, and since when. */
export const AddressSender = t.object(
  {
    id: t.string(),
    since: t.optional(t.string()),
  },
  open,
);
export type AddressSender = Infer<typeof AddressSender>;

/** Where an outside service sends what a source takes; a secret one goes without its path. */
export const DeliveryAddress = t.object(
  {
    source: t.string(),
    name: t.optional(t.string()),
    path: t.optional(t.string()),
    secret: t.optional(t.boolean()),
    senders: t.optional(t.array(AddressSender)),
  },
  open,
);
export type DeliveryAddress = Infer<typeof DeliveryAddress>;

export const AddressListResult = t.object(
  {
    addresses: t.optional(t.array(DeliveryAddress)),
  },
  open,
);
export type AddressListResult = Infer<typeof AddressListResult>;

export const AddressRevealParams = t.object(
  {
    source: t.string(),
    name: t.optional(t.string()),
  },
  open,
);
export type AddressRevealParams = Infer<typeof AddressRevealParams>;

export const AddressRevealResult = t.object(
  {
    path: t.string(),
  },
  open,
);
export type AddressRevealResult = Infer<typeof AddressRevealResult>;

/** The field of an entry's config that choice.list asks about. */
export const ChoiceListParams = t.object(
  {
    scope_id: t.string(),
    type: t.string(),
    entry: t.string(),
    field: t.string(),
  },
  open,
);
export type ChoiceListParams = Infer<typeof ChoiceListParams>;

/** One thing a config field can name: what the field takes, what people call it, and whether the service shows it only to some of its people. */
export const Choice = t.object(
  {
    value: t.string(),
    name: t.optional(t.string()),
    private: t.optional(t.boolean()),
  },
  open,
);
export type Choice = Infer<typeof Choice>;

/** What a config field can name, as the outside service has it now; truncated when it has more than this holds. */
export const ChoiceListResult = t.object(
  {
    choices: t.optional(t.array(Choice)),
    truncated: t.optional(t.boolean()),
  },
  open,
);
export type ChoiceListResult = Infer<typeof ChoiceListResult>;

// Routing.

export const Route = t.object(
  {
    name: t.string(),
    handler: t.string(),
    binding: t.string(),
    active_policy: t.optional(t.string()),
    config: Payload,
  },
  open,
);
export type Route = Infer<typeof Route>;

/** A scope as an extension sees it: never its secret references. */
export const Scope = t.object(
  {
    id: t.string(),
    name: t.string(),
    parent_id: t.optional(t.string()),
    bindings: t.optional(t.array(t.any())),
    routes: t.optional(t.array(Route)),
    config: Payload,
    revision: t.integer(),
    created_at: t.string(),
    updated_at: t.string(),
  },
  open,
);
export type Scope = Infer<typeof Scope>;

export const RouteInput = t.object(
  {
    event: AcceptedEvent,
    scope: Scope,
    work: t.optional(Work),
    route: Route,
  },
  open,
);
export type RouteInput = Infer<typeof RouteInput>;

/**
 * A route's answer for one Event. On a match with no work, create_id and
 * kind open new Work; attach_keys add correlation keys to it; display
 * replaces what the Work shows. deliver is absent to queue the Event on
 * the route's binding, "none" to only attach, "current" to queue it on the
 * binding the Work runs on. wake wakes waiting Work whatever it waits for.
 * finishing says the Event asks for no more work, so its turn may use one of
 * the scope's finishing slots; never set it for input that may ask for changes.
 * topic names what the Event is about, and settles the topics this Event says
 * need no more work: the Work's input on one of them is then finishing too,
 * whichever of the two Events comes first. requested_by is the person who asked
 * for the Work the match creates, whom a budget on each person counts it
 * against: "<your extension's name>:<their ID>", or the Event's actor. The host
 * refuses a decision that names anybody else. Leave it out when nobody asked.
 */
export const RouteDecision = t.object(
  {
    match: t.boolean(),
    create_id: t.optional(t.string()),
    kind: t.optional(t.string()),
    attach_keys: t.optional(t.array(Key)),
    reason: t.optional(t.string()),
    display: t.optional(Display),
    context: t.optional(Payload),
    grants: t.optional(t.array(t.string())),
    requested_by: t.optional(t.string()),
    successor: t.optional(t.boolean()),
    deliver: t.optional(t.string()),
    renew: t.optional(t.boolean()),
    wake: t.optional(t.boolean()),
    finishing: t.optional(t.boolean()),
    topic: t.optional(t.string()),
    settles: t.optional(t.array(t.string())),
  },
  open,
);
export type RouteDecision = Infer<typeof RouteDecision>;

/** A sample Event a route handler offers for a route trace (routes.decisions). */
export const RouteSample = t.object(
  {
    id: t.string(),
    title: t.string(),
    event: Event,
  },
  open,
);
export type RouteSample = Infer<typeof RouteSample>;

export const RouteMatchParams = t.object(
  {
    handler: t.string(),
    input: RouteInput,
  },
  open,
);
export type RouteMatchParams = Infer<typeof RouteMatchParams>;

export const RouteSamplesParams = t.object(
  {
    handler: t.string(),
    scope: Scope,
    route: Route,
    now: t.string(),
  },
  open,
);
export type RouteSamplesParams = Infer<typeof RouteSamplesParams>;

export const RouteSamplesResult = t.object(
  {
    samples: t.array(RouteSample),
  },
  open,
);
export type RouteSamplesResult = Infer<typeof RouteSamplesResult>;

export const WorkKindTriggerParams = t.object(
  {
    kind: t.string(),
    inputs: t.nullable(t.array(Event)),
  },
  open,
);
export type WorkKindTriggerParams = Infer<typeof WorkKindTriggerParams>;

export const WorkKindTriggerResult = t.object(
  {
    index: t.integer(),
  },
  open,
);
export type WorkKindTriggerResult = Infer<typeof WorkKindTriggerResult>;

// Executors (protocol/wire.go, protocol/messages.go, protocol/surfaces.go):
// the host starts an attempt with executor.run (or adopts one with
// executor.recover, or carries one on with executor.resume), observes it
// through executor.wait on the handle the start returned, and drives it
// with the controls the executor declares. The attempt persists its
// continuity state through execution.persist_recovery, and says its account's
// service has answered through execution.answered, both addressed by the run ID
// of the call that started it.

export const Lease = t.object(
  {
    owner: t.string(),
    epoch: t.integer(),
    expires_at: t.string(),
  },
  open,
);
export type Lease = Infer<typeof Lease>;

/** How an attempt ended: completed, failed, waiting or handoff. */
export const Outcome = t.object(
  {
    kind: t.string(),
    summary: t.optional(t.string()),
    data: Payload,
  },
  open,
);
export type Outcome = Infer<typeof Outcome>;

/** One attempt of a Work (domain.Execution). */
export const Execution = t.object(
  {
    id: t.string(),
    work_id: t.string(),
    executor_binding: t.string(),
    executor: t.optional(t.string()),
    attempt: t.integer(),
    state: t.string(),
    trigger_id: t.string(),
    lease: Lease,
    outcome: t.optional(Outcome),
    artifacts: t.optional(t.array(ArtifactRef)),
    // The artifacts the attempt's earlier turns published.
    earlier_artifacts: t.optional(t.array(ArtifactRef)),
    trace_id: t.optional(t.string()),
    started_at: t.optional(t.string()),
    finished_at: t.optional(t.string()),
    erased: t.optional(Erasure),
    revision: t.integer(),
    created_at: t.string(),
    updated_at: t.string(),
  },
  open,
);
export type Execution = Infer<typeof Execution>;

/** What an attempt runs with: its binding's config and secrets, and the host's brokers and toolbelt (extension.ExecutionContext). */
export const ExecutionContext = t.object(
  {
    config: Payload,
    secrets: t.optional(t.record(t.string())),
    // The binding declares a resource provider: resource.acquire and
    // resource.lookup under the run's ID reach it.
    resources: t.optional(t.boolean()),
    sandbox: t.optional(t.boolean()),
    container: t.optional(t.boolean()),
    container_home: t.optional(t.string()),
    toolbelt_endpoint: t.optional(t.string()),
    toolbelt_token: t.optional(t.string()),
    // The host-kept file holding the current toolbelt token, which the host
    // rotates on recovery: read it at each call rather than keeping a copy.
    toolbelt_token_file: t.optional(t.string()),
    toolbelt_dir: t.optional(t.string()),
    playbook_dir: t.optional(t.string()),
    env: t.optional(t.record(t.string())),
    host_env: t.optional(t.record(t.string())),
  },
  open,
);
export type ExecutionContext = Infer<typeof ExecutionContext>;

export const RunRequest = t.object(
  {
    work: Work,
    execution: Execution,
    trigger: Event,
    // The acceptance-ordered batch, context preceding a wake included.
    inputs: t.optional(t.array(Event)),
    context: ExecutionContext,
  },
  open,
);
export type RunRequest = Infer<typeof RunRequest>;

export const ExecutorRunParams = t.object(
  {
    executor: t.string(),
    run_id: t.string(),
    request: RunRequest,
    // The persisted continuity state, for executor.recover and executor.resume.
    state: t.optional(Payload),
  },
  open,
);
export type ExecutorRunParams = Infer<typeof ExecutorRunParams>;

export const ExecutorRunResult = t.object(
  {
    handle: t.string(),
  },
  open,
);
export type ExecutorRunResult = Infer<typeof ExecutorRunResult>;

export const ExecutorWaitParams = t.object(
  {
    executor: t.string(),
    handle: t.string(),
  },
  open,
);
export type ExecutorWaitParams = Infer<typeof ExecutorWaitParams>;

/** The target of executor.interrupt, inject, stop, forget, attach, live, taken_in, continuity and clear_continuity. */
export const ExecutorTargetParams = t.object(
  {
    executor: t.string(),
    execution_id: t.optional(t.string()),
    work_id: t.optional(t.string()),
    epoch: t.optional(t.integer()),
    event: t.optional(Event),
    // executor.live's and executor.continuity's limit: at most the last tail bytes of each output.
    tail: t.optional(t.integer()),
  },
  open,
);
export type ExecutorTargetParams = Infer<typeof ExecutorTargetParams>;

export const PersistRecoveryParams = t.object(
  {
    run_id: t.string(),
    state: Payload,
  },
  open,
);
export type PersistRecoveryParams = Infer<typeof PersistRecoveryParams>;

export const ExecutionAnsweredParams = t.object(
  {
    run_id: t.string(),
  },
  open,
);
export type ExecutionAnsweredParams = Infer<typeof ExecutionAnsweredParams>;

/** What one segment of an attempt consumed, as its executor counts it (extension.Usage). */
export const Usage = t.object(
  {
    input_tokens: t.optional(t.integer()),
    output_tokens: t.optional(t.integer()),
    cached_tokens: t.optional(t.integer()),
    cost: t.optional(t.number()),
    currency: t.optional(t.string()),
    // Amounts in named units ("usd", "minutes", ...) that budgets are charged in.
    units: t.optional(t.record(t.number())),
    // The executor's opaque description of what did the work.
    attribution: t.optional(t.record(t.string())),
  },
  open,
);
export type Usage = Infer<typeof Usage>;

// Telemetry: exporters (telemetry.export), metrics (telemetry.metrics),
// traces (telemetry.traces) and
// the named telemetry events log (telemetry.capture, telemetry.sink).

/** What a lifecycle record is about: its Work, Event, Execution, scope, binding and trace (observability.Correlation). */
export const Correlation = t.object(
  {
    work_id: t.optional(t.string()),
    event_id: t.optional(t.string()),
    execution_id: t.optional(t.string()),
    scope_id: t.optional(t.string()),
    executor_binding: t.optional(t.string()),
    trace_id: t.optional(t.string()),
    // The W3C traceparent of the request that caused the causal chain.
    trace_parent: t.optional(t.string()),
  },
  open,
);
export type Correlation = Infer<typeof Correlation>;

/** One lifecycle record of the host's telemetry pipeline (observability.Record). */
export const TelemetryRecord = t.object(
  {
    name: t.string(),
    // An RFC 3339 time.
    at: t.string(),
    correlation: Correlation,
    // A transition's states, from and to.
    from: t.optional(t.string()),
    to: t.optional(t.string()),
    attributes: t.optional(t.record(t.string())),
    usage: t.optional(Usage),
  },
  open,
);
export type TelemetryRecord = Infer<typeof TelemetryRecord>;

/** One batch of lifecycle records for an exporter (telemetry.export). */
export const TelemetryExportParams = t.object(
  {
    records: t.nullable(t.array(TelemetryRecord)),
  },
  open,
);
export type TelemetryExportParams = Infer<typeof TelemetryExportParams>;

/**
 * One series of a Metric (observability.MetricPoint): value for a sum or
 * gauge, and count, sum, bounds (explicit bucket upper bounds) and buckets
 * (one more count than bounds) for a histogram.
 */
export const MetricPoint = t.object(
  {
    attributes: t.optional(t.record(t.string())),
    // When a sum or histogram started accumulating (RFC 3339).
    start: t.optional(t.string()),
    time: t.string(),
    value: t.optional(t.number()),
    count: t.optional(t.integer()),
    sum: t.optional(t.number()),
    bounds: t.optional(t.array(t.number())),
    buckets: t.optional(t.array(t.integer())),
    min: t.optional(t.number()),
    max: t.optional(t.number()),
  },
  open,
);
export type MetricPoint = Infer<typeof MetricPoint>;

/**
 * One instrument's data at one collection of the host's meter
 * (observability.Metric). Sums and histograms are cumulative from each
 * point's start; point attributes never carry an identifier.
 */
export const Metric = t.object(
  {
    name: t.string(),
    description: t.optional(t.string()),
    unit: t.optional(t.string()),
    // "sum", "gauge" or "histogram"; monotonic marks a sum that only grows.
    kind: t.string(),
    monotonic: t.optional(t.boolean()),
    points: t.nullable(t.array(MetricPoint)),
  },
  open,
);
export type Metric = Infer<typeof Metric>;

/** One collection of the host's meter (telemetry.metrics). */
export const TelemetryMetricsParams = t.object(
  {
    metrics: t.nullable(t.array(Metric)),
  },
  open,
);
export type TelemetryMetricsParams = Infer<typeof TelemetryMetricsParams>;

/** One attribute's value, typed: exactly one field is set (observability.AttributeValue). */
export const AttributeValue = t.object(
  {
    string: t.optional(t.string()),
    int: t.optional(t.integer()),
    double: t.optional(t.number()),
    bool: t.optional(t.boolean()),
  },
  open,
);
export type AttributeValue = Infer<typeof AttributeValue>;

/** A span a Span links to, by its hex trace and span IDs (observability.SpanLink). */
export const SpanLink = t.object(
  {
    trace_id: t.string(),
    span_id: t.string(),
    trace_state: t.optional(t.string()),
    sampled: t.optional(t.boolean()),
  },
  open,
);
export type SpanLink = Infer<typeof SpanLink>;

/**
 * One finished span of the host's tracer (observability.Span). IDs are
 * lower-case hex (32, 16 and 16 characters); start and end are RFC 3339
 * times. Attributes carry the record's correlation and attributes, so a
 * span can carry an identifier.
 */
export const Span = t.object(
  {
    trace_id: t.string(),
    span_id: t.string(),
    parent_span_id: t.optional(t.string()),
    name: t.string(),
    // "internal", "server", "client", "producer" or "consumer"; empty is internal.
    kind: t.optional(t.string()),
    start: t.string(),
    end: t.string(),
    attributes: t.optional(t.record(AttributeValue)),
    links: t.optional(t.array(SpanLink)),
    // "error" for a failed transition, "ok" or empty otherwise.
    status: t.optional(t.string()),
    status_message: t.optional(t.string()),
  },
  open,
);
export type Span = Infer<typeof Span>;

/** One batch of the host's finished spans (telemetry.traces). */
export const TelemetryTracesParams = t.object(
  {
    spans: t.nullable(t.array(Span)),
  },
  open,
);
export type TelemetryTracesParams = Infer<typeof TelemetryTracesParams>;

/**
 * One named event of the host's telemetry events log: telemetry.capture
 * writes one and telemetry.sink hands one to an extension. scope_id is the
 * scope it belongs to, absent for one about the machine; properties never
 * carry it.
 */
export const TelemetryEvent = t.object(
  {
    scope_id: t.optional(t.string()),
    name: t.string(),
    // An RFC 3339 time.
    at: t.string(),
    properties: t.optional(t.record(t.any())),
  },
  open,
);
export type TelemetryEvent = Infer<typeof TelemetryEvent>;

// Run environments (run.environment).

/** Asks for the extension's environment layer for one run of a Work in a scope that uses it. */
export const RunEnvironmentParams = t.object(
  {
    owner: ResourceOwner,
    // The connection the run's binding names.
    connection: t.optional(t.string()),
    // The run's executor binding.
    binding: t.optional(t.string()),
    // The workspace resource the run's binding declares.
    resource: t.optional(BindingResource),
    // The toolbelt operations the run is granted.
    operations: t.optional(t.array(t.string())),
    // The binding's access config for the extension.
    access: t.optional(t.any()),
    // Where the host writes the result's files; absent when the run has no directory for them.
    files_dir: t.optional(t.string()),
  },
  open,
);
export type RunEnvironmentParams = Infer<typeof RunEnvironmentParams>;

export const RunEnvironmentResult = t.object(
  {
    env: t.optional(t.record(t.string())),
    // Files for the host to write into files_dir, by name.
    files: t.optional(t.record(t.string())),
  },
  open,
);
export type RunEnvironmentResult = Infer<typeof RunEnvironmentResult>;

// The host's config service (config.*, permission config.read). The host
// keeps config text behind handles and answers only copies with every
// secret_refs value "[redacted]"; nothing here applies a configuration.

/** The configuration now: its generation and hash, a handle on its file text, the text redacted, and the scopes from included folders. */
export const ConfigBaseResult = t.object(
  {
    generation: t.string(),
    hash: t.string(),
    handle: t.string(),
    text: t.string(),
    folders: t.optional(t.array(t.string())),
  },
  open,
);
export type ConfigBaseResult = Infer<typeof ConfigBaseResult>;

/** One RFC 6902 edit (add, replace or remove) to the text behind handle. */
export const ConfigEditParams = t.object(
  {
    handle: t.string(),
    op: t.string(),
    pointer: t.string(),
    value: t.optional(t.any()),
  },
  open,
);
export type ConfigEditParams = Infer<typeof ConfigEditParams>;

/** The candidate an edit built: its handle, its text redacted and the value the edit replaced, redacted. */
export const ConfigEditResult = t.object(
  {
    handle: t.string(),
    text: t.string(),
    before: t.optional(t.any()),
  },
  open,
);
export type ConfigEditResult = Infer<typeof ConfigEditResult>;

export const ConfigHandleParams = t.object(
  {
    handle: t.string(),
  },
  open,
);
export type ConfigHandleParams = Infer<typeof ConfigHandleParams>;

/** One validation problem, as `config validate` prints it. */
export const ConfigDiagnostic = t.object(
  {
    path: t.string(),
    code: t.string(),
    message: t.string(),
  },
  open,
);
export type ConfigDiagnostic = Infer<typeof ConfigDiagnostic>;

/** The candidate's hash when it is valid, its diagnostics when not. */
export const ConfigValidateResult = t.object(
  {
    hash: t.optional(t.string()),
    diagnostics: t.optional(t.array(ConfigDiagnostic)),
  },
  open,
);
export type ConfigValidateResult = Infer<typeof ConfigValidateResult>;

/** Traces one of a scope's named samples against the candidate behind handle; with no sample it lists the scope's samples. */
export const ConfigTraceParams = t.object(
  {
    handle: t.string(),
    scope: t.string(),
    sample: t.optional(t.string()),
  },
  open,
);
export type ConfigTraceParams = Infer<typeof ConfigTraceParams>;

export const ConfigTraceSample = t.object(
  {
    id: t.string(),
    title: t.string(),
  },
  open,
);
export type ConfigTraceSample = Infer<typeof ConfigTraceSample>;

/** What routing would do with the sample, route by route, or the trace's reason (error) when it can't run. */
export const ConfigTraceResult = t.object(
  {
    samples: t.optional(t.array(ConfigTraceSample)),
    sample: t.optional(t.string()),
    routes: t.optional(t.array(t.record(t.any()))),
    effect: t.optional(t.record(t.any())),
    error: t.optional(t.string()),
  },
  open,
);
export type ConfigTraceResult = Infer<typeof ConfigTraceResult>;

// Config candidates (config.candidate, manifest config_candidate).

export const ConfigCandidateParams = t.object(
  {
    work: Work,
  },
  open,
);
export type ConfigCandidateParams = Infer<typeof ConfigCandidateParams>;

/** One edit of a change: an op at a JSON pointer, with the redacted value before and after. */
export const CandidateEdit = t.object(
  {
    op: t.string(),
    pointer: t.string(),
    before: t.optional(t.any()),
    after: t.optional(t.any()),
  },
  open,
);
export type CandidateEdit = Infer<typeof CandidateEdit>;

/** One proposed change: an edit at a JSON pointer, or several as edits (op and pointer are then empty), its state, title and reason, the redacted value before and after, its problems and the actions that decide it. */
export const CandidateChange = t.object(
  {
    id: t.string(),
    op: t.string(),
    pointer: t.string(),
    state: t.string(),
    title: t.optional(t.string()),
    why: t.optional(t.string()),
    before: t.optional(t.any()),
    after: t.optional(t.any()),
    edits: t.optional(t.array(CandidateEdit)),
    problems: t.optional(t.array(t.string())),
    approve: t.optional(t.string()),
    reject: t.optional(t.string()),
  },
  open,
);
export type CandidateChange = Infer<typeof CandidateChange>;

export const ConfigCandidateResult = t.object(
  {
    // False for a Work with nothing proposed.
    found: t.boolean(),
    handle: t.optional(t.string()),
    base_generation: t.optional(t.string()),
    hash: t.optional(t.string()),
    changes: t.optional(t.array(CandidateChange)),
    approve_all: t.optional(t.string()),
    validate: t.optional(t.string()),
  },
  open,
);
export type ConfigCandidateResult = Infer<typeof ConfigCandidateResult>;

// Setup flows (setup.run, manifest setup): the extension drives the
// operator through the setup.* callbacks while it runs, each quoting the
// run's ID.

export const SetupRunParams = t.object(
  {
    run: t.string(),
    type: t.string(),
    args: t.optional(t.array(t.string())),
    // The config file's bytes, base64, when there is one.
    config: t.optional(t.string()),
    cwd: t.string(),
    state_dir: t.string(),
    dry_run: t.optional(t.boolean()),
  },
  open,
);
export type SetupRunParams = Infer<typeof SetupRunParams>;

export const SetupRunResult = t.object(
  {
    connections: t.optional(t.array(t.any())),
    scope: t.optional(t.any()),
    summary: t.optional(t.array(t.string())),
    next: t.optional(t.array(t.string())),
  },
  open,
);
export type SetupRunResult = Infer<typeof SetupRunResult>;

export const SetupPrintParams = t.object(
  {
    run: t.string(),
    text: t.string(),
  },
  open,
);
export type SetupPrintParams = Infer<typeof SetupPrintParams>;

export const SetupPromptParams = t.object(
  {
    run: t.string(),
    question: t.string(),
    default: t.optional(t.string()),
    secret: t.optional(t.boolean()),
  },
  open,
);
export type SetupPromptParams = Infer<typeof SetupPromptParams>;

/** A setup callback's answer: a prompt's value, a choice's index, a stored secret's reference or a found path. */
export const SetupAnswer = t.object(
  {
    value: t.optional(t.string()),
    index: t.optional(t.integer()),
    found: t.optional(t.boolean()),
  },
  open,
);
export type SetupAnswer = Infer<typeof SetupAnswer>;

export const SetupChooseParams = t.object(
  {
    run: t.string(),
    question: t.string(),
    options: t.array(t.string()),
  },
  open,
);
export type SetupChooseParams = Infer<typeof SetupChooseParams>;

export const SetupURLParams = t.object(
  {
    run: t.string(),
    url: t.string(),
  },
  open,
);
export type SetupURLParams = Infer<typeof SetupURLParams>;

export const SetupSecretParams = t.object(
  {
    run: t.string(),
    name: t.string(),
    value: t.string(),
  },
  open,
);
export type SetupSecretParams = Infer<typeof SetupSecretParams>;

export const SetupLookPathParams = t.object(
  {
    run: t.string(),
    name: t.string(),
  },
  open,
);
export type SetupLookPathParams = Infer<typeof SetupLookPathParams>;

export const SetupCommandParams = t.object(
  {
    run: t.string(),
    dir: t.string(),
    name: t.string(),
    args: t.optional(t.array(t.string())),
  },
  open,
);
export type SetupCommandParams = Infer<typeof SetupCommandParams>;

/** The resource an attempt ran in, for history (extension.WorkspaceRecord). */
export const WorkspaceRecord = t.object(
  {
    kind: t.string(),
    ref: t.string(),
    dir: t.optional(t.string()),
    summary: t.optional(t.string()),
    data: Payload,
  },
  open,
);
export type WorkspaceRecord = Infer<typeof WorkspaceRecord>;

/** Says a failed turn's account is at its usage limit (extension.UsageLimit). */
export const UsageLimit = t.object(
  {
    resets_at: t.optional(t.string()),
    class: t.optional(t.string()),
  },
  open,
);
export type UsageLimit = Infer<typeof UsageLimit>;

/** Says the service a failed turn's account is with didn't answer (extension.Outage). */
export const Outage = t.object(
  {
    service: t.optional(t.string()),
  },
  open,
);
export type Outage = Infer<typeof Outage>;

/** One limit of a plan and how much of it is used (extension.PlanWindow). */
export const PlanWindow = t.object(
  {
    id: t.string(),
    name: t.optional(t.string()),
    class: t.optional(t.string()),
    used_percent: t.optional(t.number()),
    resets_at: t.optional(t.string()),
    length_seconds: t.optional(t.integer()),
  },
  open,
);
export type PlanWindow = Infer<typeof PlanWindow>;

/** How much of its account's plan a turn was told is used (extension.PlanUsage). */
export const PlanUsage = t.object(
  {
    read_at: t.string(),
    windows: t.optional(t.array(PlanWindow)),
  },
  open,
);
export type PlanUsage = Infer<typeof PlanUsage>;

/** An attempt's result, executor.wait's answer (extension.Result). */
export const Result = t.object(
  {
    outcome: Outcome,
    usage: Usage,
    artifacts: t.optional(t.array(ArtifactRef)),
    // What the attempt wrote that artifacts leaves out, and why.
    output_error: t.optional(t.string()),
    retry_after: t.optional(t.boolean()),
    retry_reset_at: t.optional(t.string()),
    limit: t.optional(UsageLimit),
    outage: t.optional(Outage),
    // How much of its account's plan the turn was told is used.
    plan: t.optional(PlanUsage),
    permanent: t.optional(t.boolean()),
    // The injected Events the attempt has evidence it took in.
    consumed_inputs: t.optional(t.array(t.string())),
    workspace: t.optional(WorkspaceRecord),
  },
  open,
);
export type Result = Infer<typeof Result>;

export const ExecutorSweepParams = t.object(
  {
    executor: t.string(),
    // Quoted in executor.known while the sweep runs.
    sweep: t.string(),
  },
  open,
);
export type ExecutorSweepParams = Infer<typeof ExecutorSweepParams>;

/** Asks which of executions the host holds, at most MaxKnownBatch of them. */
export const ExecutorKnownParams = t.object(
  {
    sweep: t.string(),
    executions: t.array(t.string()),
  },
  open,
);
export type ExecutorKnownParams = Infer<typeof ExecutorKnownParams>;

export const ExecutorKnown = t.object(
  {
    known: t.optional(t.array(t.string())),
  },
  open,
);
export type ExecutorKnown = Infer<typeof ExecutorKnown>;

/** State a sweep kept: its execution when known, the executor's own reference to it, and why (in_use, unmapped, remove_failed). */
export const StateKept = t.object(
  {
    execution_id: t.optional(t.string()),
    ref: t.optional(t.string()),
    kept: t.string(),
  },
  open,
);
export type StateKept = Infer<typeof StateKept>;

export const StateSweepReport = t.object(
  {
    removed: t.optional(t.array(t.string())),
    kept: t.optional(t.array(StateKept)),
  },
  open,
);
export type StateSweepReport = Infer<typeof StateSweepReport>;

/** One output of a running execution, executor.live's answer; content is base64. */
export const LiveOutput = t.object(
  {
    name: t.string(),
    media_type: t.string(),
    size: t.integer(),
    content: t.optional(t.string()),
  },
  open,
);
export type LiveOutput = Infer<typeof LiveOutput>;

/** The injected Events a running attempt has taken in, executor.taken_in's answer. */
export const TakenInResult = t.object(
  {
    events: t.array(t.string()),
  },
  open,
);
export type TakenInResult = Infer<typeof TakenInResult>;

/** Asks which account a binding's runs sign in with. key is the host's key for the executor's account IDs. */
export const ExecutorAccountParams = t.object(
  {
    executor: t.string(),
    work: Work,
    config: Payload,
    secrets: t.optional(t.record(t.string())),
    host_env: t.optional(t.record(t.string())),
    container: t.optional(t.boolean()),
    // Base64.
    key: t.string(),
  },
  open,
);
export type ExecutorAccountParams = Infer<typeof ExecutorAccountParams>;

/** executor.account's answer (extension.Account): an ID made with the host's key, never a credential, part of one or a plain hash of one. */
export const AccountResult = t.object(
  {
    id: t.string(),
    name: t.optional(t.string()),
    agent: t.optional(t.string()),
    class: t.optional(t.string()),
  },
  open,
);
export type AccountResult = Infer<typeof AccountResult>;

export const LiveResult = t.object(
  {
    outputs: t.array(LiveOutput),
  },
  open,
);
export type LiveResult = Infer<typeof LiveResult>;

/** The command an operator's takeover runs (executor.attach). */
export const AttachSpec = t.object(
  {
    argv: t.array(t.string()),
    dir: t.optional(t.string()),
  },
  open,
);
export type AttachSpec = Infer<typeof AttachSpec>;

/** A resource a run acquired through its binding's provider (extension.Resource). */
export const Resource = t.object(
  {
    kind: t.string(),
    ref: t.string(),
    dir: t.optional(t.string()),
    env: t.optional(t.record(t.string())),
    data: Payload,
    summary: t.optional(t.string()),
    sandbox: t.optional(SandboxNeeds),
    site: t.optional(t.string()),
    files: t.optional(t.record(t.string())),
    // The provider made it just now; the host says the Work had it before and lost it.
    created: t.optional(t.boolean()),
    remade: t.optional(t.boolean()),
    // The provider's: what goes when it is lost, for an agent to read.
    remade_note: t.optional(t.string()),
    // The provider's: the version of its resource this one holds.
    snapshot: t.optional(t.string()),
    // The provider's: what the Work's own changes to it go on.
    line: t.optional(t.string()),
    // The host's: the version the Work's last turn started with, when that was another.
    moved_from: t.optional(t.string()),
    // The newest version upstream, from a provider that has just been there or found out by the host.
    latest: t.optional(t.string()),
    // The host's: the Work's earlier turns were told of latest.
    latest_told: t.optional(t.boolean()),
    // The host's: the Work has no resource now, its agent asked for one since a turn last ended normally, and why that couldn't be made.
    unmade: t.optional(t.boolean()),
    asked: t.optional(t.boolean()),
    problem: t.optional(t.string()),
    // The host's too: the files asked for couldn't be read.
    unread: t.optional(t.boolean()),
  },
  open,
);
export type Resource = Infer<typeof Resource>;

export const ResourceAcquireParams = t.object(
  {
    run_id: t.string(),
    mode: t.optional(t.string()),
    params: Payload,
    files: t.optional(t.array(t.string())),
  },
  open,
);
export type ResourceAcquireParams = Infer<typeof ResourceAcquireParams>;

export const ResourceLookupParams = t.object(
  {
    run_id: t.string(),
    ref: t.string(),
  },
  open,
);
export type ResourceLookupParams = Infer<typeof ResourceLookupParams>;

export const ResourceResult = t.object(
  {
    resource: Resource,
    // The provider's progress for this acquisition.
    log: t.optional(t.string()),
    // The resource exists, returned for inspection, but its setup failed.
    setup_failed: t.optional(t.boolean()),
  },
  open,
);
export type ResourceResult = Infer<typeof ResourceResult>;

// Resource, sandbox and tunnel providers: provider.*, sandbox_provider.*
// and tunnel.run (protocol/surfaces.go). The host binds a resource provider
// to an attempt (extension.BindResources) and drives its reconcile and
// sweep from durable owner state, which the package reads back through
// provider.owner_status; a sandbox provider wraps one launch, the host
// pinning the plan's digest; a tunnel provider holds tunnel.run open while
// the host wants the tunnel, reporting each public URL through tunnel.url.

/** The site of one acquisition: its ID, the call ID site.run quotes to run a command there, and the store it reaches. */
export const AcquireSite = t.object(
  {
    id: t.string(),
    call: t.string(),
    store: t.optional(t.string()),
  },
  open,
);
export type AcquireSite = Infer<typeof AcquireSite>;

export const ProviderAcquireParams = t.object(
  {
    type: t.string(),
    owner: ResourceOwner,
    config: Payload,
    mode: t.optional(t.string()),
    params: Payload,
    // The host's values of the variables the binding's resource names in its pass_env.
    host_env: t.optional(t.record(t.string())),
    files: t.optional(t.array(t.string())),
    // Names this acquisition for provider.step and provider.owner_status, while it runs.
    call: t.optional(t.string()),
    // Given only to a provider declared with sites.
    site: t.optional(AcquireSite),
    // The version to make the resource at, by the provider's own naming.
    version: t.optional(t.string()),
    // The run is signed in only to read, so nothing it makes in the resource is to be kept.
    read_only: t.optional(t.boolean()),
  },
  open,
);
export type ProviderAcquireParams = Infer<typeof ProviderAcquireParams>;

/** What the provider.acquire that gave call is doing now (provider.step). */
export const ProviderStepParams = t.object(
  {
    type: t.string(),
    call: t.string(),
    step: t.string(),
  },
  open,
);
export type ProviderStepParams = Infer<typeof ProviderStepParams>;

export const ProviderLookupParams = t.object(
  {
    type: t.string(),
    owner: ResourceOwner,
    ref: t.string(),
  },
  open,
);
export type ProviderLookupParams = Infer<typeof ProviderLookupParams>;

/** Asks a provider declared with refresh for the newest version of a resource, the one an owner's lease ref holds or one it has none of yet. */
export const ProviderRefreshParams = t.object(
  {
    type: t.string(),
    owner: ResourceOwner,
    config: Payload,
    host_env: t.optional(t.record(t.string())),
    ref: t.optional(t.string()),
    // A launch is waiting: only say what the newest version is.
    look: t.optional(t.boolean()),
    // That launch's site, as an acquisition's.
    site: t.optional(AcquireSite),
  },
  open,
);
export type ProviderRefreshParams = Infer<typeof ProviderRefreshParams>;

/** provider.refresh's answer (extension.ResourceVersion). */
export const ResourceVersion = t.object(
  {
    snapshot: t.optional(t.string()),
    latest: t.optional(t.string()),
    next: t.optional(t.string()),
  },
  open,
);
export type ResourceVersion = Infer<typeof ResourceVersion>;

/** Asks a provider declared with read for files of its resource at a version, with none made (extension.ResourceRead). */
export const ProviderReadParams = t.object(
  {
    type: t.string(),
    owner: ResourceOwner,
    config: Payload,
    host_env: t.optional(t.record(t.string())),
    version: t.string(),
    files: t.optional(t.array(t.string())),
    // The site of the launch that waits, as an acquisition's.
    site: t.optional(AcquireSite),
  },
  open,
);
export type ProviderReadParams = Infer<typeof ProviderReadParams>;

/** provider.read's answer: the contents of the files there are, by name. */
export const ProviderReadResult = t.object(
  {
    // Absent when none of them is there.
    files: t.optional(t.record(t.string())),
  },
  open,
);
export type ProviderReadResult = Infer<typeof ProviderReadResult>;

/** Names an instance a provider declared with accesses is to make (provider.make), say how to reach (provider.reach) or remove (provider.remove). */
export const ProviderInstanceParams = t.object(
  {
    type: t.string(),
    // The host's, the same each time one instance is asked about.
    id: t.string(),
    kind: t.string(),
    ref: t.optional(t.string()),
    owner: ResourceOwner,
    config: Payload,
    host_env: t.optional(t.record(t.string())),
    // The way to reach it, for provider.reach.
    access: t.optional(t.string()),
  },
  open,
);
export type ProviderInstanceParams = Infer<typeof ProviderInstanceParams>;

/** provider.make's answer (extension.Instance). */
export const ProviderMakeResult = t.object(
  {
    ref: t.optional(t.string()),
  },
  open,
);
export type ProviderMakeResult = Infer<typeof ProviderMakeResult>;

/** provider.reach's answer (extension.InstanceReach). */
export const ProviderReachResult = t.object(
  {
    handle: t.optional(t.record(t.string())),
    secrets: t.optional(t.record(t.string())),
    note: t.optional(t.string()),
  },
  open,
);
export type ProviderReachResult = Infer<typeof ProviderReachResult>;

/** A command a resource provider runs at a site (site.run): at its acquisition's site under call, or at a site it names. */
export const SiteRunParams = t.object(
  {
    type: t.string(),
    call: t.optional(t.string()),
    site: t.optional(t.string()),
    command: SiteCommand,
  },
  open,
);
export type SiteRunParams = Infer<typeof SiteRunParams>;

/** A command a resource provider runs in the store of its acquisition's site (site.store_run). */
export const SiteStoreRunParams = t.object(
  {
    type: t.string(),
    call: t.string(),
    command: StoreCommand,
  },
  open,
);
export type SiteStoreRunParams = Infer<typeof SiteStoreRunParams>;

/** Asks the host for a lease owner's durable status while a reconcile or sweep runs. */
export const OwnerStatusParams = t.object(
  {
    reconcile: t.string(),
    owner: ResourceOwner,
  },
  open,
);
export type OwnerStatusParams = Infer<typeof OwnerStatusParams>;

export const OwnerStatus = t.object(
  {
    known: t.boolean(),
    execution_done: t.boolean(),
    execution_succeeded: t.boolean(),
    work_done: t.boolean(),
    work_succeeded: t.boolean(),
    // Host paths live containers hold.
    mounts: t.optional(t.array(t.string())),
    // The owner's container at a site is about to be removed, and the site
    // may go with it.
    site_leaving: t.optional(t.boolean()),
  },
  open,
);
export type OwnerStatus = Infer<typeof OwnerStatus>;

/** The reconcile (or sweep) ID provider.owner_status quotes while the pass runs. */
export const ProviderReconcileParams = t.object(
  {
    type: t.string(),
    reconcile: t.string(),
  },
  open,
);
export type ProviderReconcileParams = Infer<typeof ProviderReconcileParams>;

export const ResourceLeaseReport = t.object(
  {
    ref: t.string(),
    mode: t.string(),
    state: t.string(),
    code: t.optional(t.string()),
    // RFC 3339; Go's zero time when there is none.
    retain_until: t.string(),
  },
  open,
);
export type ResourceLeaseReport = Infer<typeof ResourceLeaseReport>;

/** Work that went with a resource's site. */
export const ResourceLoss = t.object(
  {
    owner: ResourceOwner,
    ref: t.string(),
    mode: t.string(),
    site: t.string(),
    reason: t.string(),
    summary: t.optional(t.string()),
  },
  open,
);
export type ResourceLoss = Infer<typeof ResourceLoss>;

/** A resource a pass couldn't look at before its site goes. */
export const ResourceUnsettled = t.object(
  {
    owner: ResourceOwner,
    ref: t.string(),
    site: t.string(),
    cause: t.string(),
  },
  open,
);
export type ResourceUnsettled = Infer<typeof ResourceUnsettled>;

export const ResourceReport = t.object(
  {
    active: t.integer(),
    released: t.integer(),
    removed: t.integer(),
    retained: t.integer(),
    attention: t.optional(t.array(ResourceLeaseReport)),
    lost: t.optional(t.array(ResourceLoss)),
    gone: t.optional(t.array(t.string())),
    unsettled: t.optional(t.array(ResourceUnsettled)),
    // The pass also failed for some leases.
    failed: t.optional(t.boolean()),
  },
  open,
);
export type ResourceReport = Infer<typeof ResourceReport>;

export const ResourceSpare = t.object(
  {
    ref: t.string(),
    mode: t.optional(t.string()),
    spare: t.string(),
    kept: t.optional(t.string()),
  },
  open,
);
export type ResourceSpare = Infer<typeof ResourceSpare>;

export const ResourceSweepReport = t.object(
  {
    removed: t.optional(t.array(ResourceSpare)),
    kept: t.optional(t.array(ResourceSpare)),
  },
  open,
);
export type ResourceSweepReport = Infer<typeof ResourceSweepReport>;

export const ResourceUnsaved = t.object(
  {
    ref: t.string(),
    mode: t.optional(t.string()),
    path: t.optional(t.string()),
    site: t.optional(t.string()),
    kept: t.string(),
  },
  open,
);
export type ResourceUnsaved = Infer<typeof ResourceUnsaved>;

export const ProviderUnsavedParams = t.object(
  {
    type: t.string(),
  },
  open,
);
export type ProviderUnsavedParams = Infer<typeof ProviderUnsavedParams>;

export const ProviderUnsavedResult = t.object(
  {
    resources: t.optional(t.array(ResourceUnsaved)),
  },
  open,
);
export type ProviderUnsavedResult = Infer<typeof ProviderUnsavedResult>;

/** A wrapped launch (extension.SandboxPlan); the host computes the digest itself from argv and data. */
export const SandboxPlan = t.object(
  {
    argv: t.nullable(t.array(t.string())),
    env: t.optional(t.array(t.string())),
    digest: t.optional(t.string()),
    // What an interrupt can promise: term or kill.
    signals: t.optional(t.string()),
    summary: t.optional(t.string()),
    data: t.optional(Payload),
    // Where the wrapper runs the plan's argv, when not the launch's directory.
    dir: t.optional(t.string()),
    // On container.reattach's answer only: the new wrapper writes the run's
    // whole output from its start (ContainerCreated.replays).
    replays: t.optional(t.boolean()),
  },
  open,
);
export type SandboxPlan = Infer<typeof SandboxPlan>;

/** A path held read-only for every confined launch (extension.HeldPath). */
export const HeldPath = t.object(
  {
    path: t.string(),
    folder: t.optional(t.string()),
    liftable: t.optional(t.boolean()),
    unread: t.optional(t.string()),
  },
  open,
);
export type HeldPath = Infer<typeof HeldPath>;

export const SandboxProviderPlanParams = t.object(
  {
    type: t.string(),
    owner: ResourceOwner,
    config: Payload,
    paths: SandboxPaths,
    needs: SandboxNeeds,
    launch: SandboxLaunch,
    held: t.optional(t.array(HeldPath)),
  },
  open,
);
export type SandboxProviderPlanParams = Infer<typeof SandboxProviderPlanParams>;

export const SandboxProviderAdoptParams = t.object(
  {
    type: t.string(),
    plan: SandboxPlan,
    parent: t.integer(),
    root: t.integer(),
  },
  open,
);
export type SandboxProviderAdoptParams = Infer<
  typeof SandboxProviderAdoptParams
>;

/** One run of a tunnel, held open until the host cancels it; tunnel.url quotes run. */
export const TunnelRunParams = t.object(
  {
    type: t.string(),
    run: t.string(),
    addr: t.string(),
    config: Payload,
  },
  open,
);
export type TunnelRunParams = Infer<typeof TunnelRunParams>;

/** A running tunnel's public URL, "" while it is down. */
export const TunnelURLParams = t.object(
  {
    run: t.string(),
    url: t.string(),
  },
  open,
);
export type TunnelURLParams = Infer<typeof TunnelURLParams>;

/** An executor's version probe: the argv to run and the variables it runs with in a container (protocol.Probe). */
export const VersionProbe = t.object(
  {
    argv: t.nullable(t.array(t.string())),
    env: t.optional(t.array(t.string())),
  },
  open,
);
export type VersionProbe = Infer<typeof VersionProbe>;

/**
 * The answer to validate for the kinds that answer more than a refusal:
 * the mode (resource_mode, executor_mode), whether a config can only be
 * made at a site (resource_site), the playbook (executor_playbook), the
 * version probe (executor_probe), the launch needs (executor_needs) and the
 * adapted config (executor_folder).
 */
export const ValidateResult = t.object(
  {
    mode: t.optional(t.string()),
    site: t.optional(t.boolean()),
    playbook: t.optional(t.string()),
    probe: t.optional(VersionProbe),
    needs: t.optional(SandboxNeeds),
    config: t.optional(t.any()),
    // For kind sandbox, when asked with needs: those the policy could never satisfy.
    shortfall: t.optional(t.array(t.string())),
    // What refuses the object by rules added later alone (ConfigDiagnostic.later).
    later_refusals: t.optional(t.array(ConfigDiagnostic)),
  },
  open,
);
export type ValidateResult = Infer<typeof ValidateResult>;

/** Plans one launch (sandbox.plan) or creates its container (container.launch). */
export const LaunchParams = t.object(
  {
    run_id: t.string(),
    needs: SandboxNeeds,
    launch: SandboxLaunch,
  },
  open,
);
export type LaunchParams = Infer<typeof LaunchParams>;

/** Proves a recovered segment's wrapper, pid parent, still runs in its sandbox (sandbox.adopt). */
export const SandboxAdoptParams = t.object(
  {
    run_id: t.string(),
    parent: t.integer(),
  },
  open,
);
export type SandboxAdoptParams = Infer<typeof SandboxAdoptParams>;

/** Proves a recovered segment's container is the one pinned; alive says its wrapper still runs (container.adopt). */
export const ContainerAdoptParams = t.object(
  {
    run_id: t.string(),
    alive: t.boolean(),
  },
  open,
);
export type ContainerAdoptParams = Infer<typeof ContainerAdoptParams>;

/** Asks for a new wrapper for a recovered segment's pinned container; run is the executor's run directory (container.reattach). */
export const ContainerReattachParams = t.object(
  {
    run_id: t.string(),
    run: t.string(),
  },
  open,
);
export type ContainerReattachParams = Infer<typeof ContainerReattachParams>;

/** How an adopted container's segment ended (extension.ContainerExit). */
export const ContainerExit = t.object(
  {
    exited: t.optional(t.boolean()),
    exit_code: t.optional(t.integer()),
    interrupted: t.optional(t.boolean()),
  },
  open,
);
export type ContainerExit = Infer<typeof ContainerExit>;

/** executor.container_attach's params: the Work, its binding's config and secrets, and the Work's container home. */
export const ContainerAttachParams = t.object(
  {
    executor: t.string(),
    work: Work,
    config: Payload,
    secrets: t.optional(t.record(t.string())),
    home: t.string(),
  },
  open,
);
export type ContainerAttachParams = Infer<typeof ContainerAttachParams>;

/** The interactive launch executor.container_attach answers, for the host's container broker to plan. */
export const ContainerAttachSpec = t.object(
  {
    needs: SandboxNeeds,
    launch: SandboxLaunch,
  },
  open,
);
export type ContainerAttachSpec = Infer<typeof ContainerAttachSpec>;

/** executor.interactive_launch's params: what the session starts on (extension.InteractiveLaunchRequest). */
export const InteractiveLaunchParams = t.object(
  {
    executor: t.string(),
    playbook: t.string(),
    name: t.string(),
    summary: t.optional(t.string()),
    allow: t.optional(t.array(t.string())),
    dir: t.optional(t.string()),
    files_dir: t.string(),
    program: t.optional(t.string()),
  },
  open,
);
export type InteractiveLaunchParams = Infer<typeof InteractiveLaunchParams>;

/** The command executor.interactive_launch answers for the host to exec. */
export const InteractiveLaunchSpec = t.object(
  {
    argv: t.nullable(t.array(t.string())),
    dir: t.optional(t.string()),
    set_env: t.optional(t.record(t.string())),
  },
  open,
);
export type InteractiveLaunchSpec = Infer<typeof InteractiveLaunchSpec>;

// Wait and emit operations.

/**
 * What a wait suspends the Work until: an Event of one of types (any, when
 * empty) on one of keys (every key the Work owns, when empty), or timeout.
 * With neither types nor keys it is timeout alone, which is then required.
 */
export const WaitRequest = t.object(
  {
    keys: t.optional(t.array(Key)),
    types: t.optional(t.array(t.string())),
    timeout: t.optional(t.string()),
    after_sequence: t.optional(t.integer()),
    description: t.optional(t.string()),
  },
  open,
);
export type WaitRequest = Infer<typeof WaitRequest>;

/**
 * A subscription to Events on another key (another Work's, or one no Work
 * owns yet), aliased into the waiting Work as alias_type Events.
 */
export const Dependency = t.object(
  {
    id: t.string(),
    source_scope_id: t.optional(t.string()),
    source_key: Key,
    // What it is about, when source_key carries news of more than that.
    item_key: t.optional(Key),
    types: t.optional(t.array(t.string())),
    alias_type: t.string(),
    filter: Payload,
    label: t.optional(t.string()),
    from_now: t.optional(t.boolean()),
  },
  open,
);
export type Dependency = Infer<typeof Dependency>;

export const WaitPlan = t.object(
  {
    wait: WaitRequest,
    dependencies: t.optional(t.array(Dependency)),
    output: Payload,
    // There is nothing to wait for: output is the answer.
    answered: t.optional(t.boolean()),
  },
  open,
);
export type WaitPlan = Infer<typeof WaitPlan>;

export const EmitPlan = t.object(
  {
    event: Event,
    cause: t.optional(t.string()),
    once: t.optional(t.string()),
    commit_id: t.optional(t.string()),
  },
  open,
);
export type EmitPlan = Infer<typeof EmitPlan>;

/** The Event an emission accepted, as its commit receives it. */
export const Emitted = t.object(
  {
    event: AcceptedEvent,
    added: t.boolean(),
    root: t.string(),
    depth: t.integer(),
  },
  open,
);
export type Emitted = Infer<typeof Emitted>;

/** A KV write an emission's commit makes; value is base64. */
export const EmitRecord = t.object(
  {
    namespace: t.string(),
    key: t.string(),
    value: t.string(),
  },
  open,
);
export type EmitRecord = Infer<typeof EmitRecord>;

export const EmitCommit = t.object(
  {
    records: t.optional(t.array(EmitRecord)),
    output: Payload,
  },
  open,
);
export type EmitCommit = Infer<typeof EmitCommit>;

export const EmitCommitParams = t.object(
  {
    commit_id: t.string(),
    emitted: Emitted,
  },
  open,
);
export type EmitCommitParams = Infer<typeof EmitCommitParams>;

// The manifest (open-conduit-extension.json): the fields this SDK writes.

export const Family = t.object(
  {
    type: t.string(),
    // Whether a lost Event can be derived again, which tells the host how to recover.
    re_derivable: t.boolean(),
    loss: t.optional(t.string()),
    // Only the extension's own emit operations may emit it; the builtin emit refuses it.
    sealed: t.optional(t.boolean()),
  },
  open,
);
export type Family = Infer<typeof Family>;

/** A payload schema the extension writes and reads: the versions it reads, the highest being the one it writes. */
export const SchemaDecl = t.object(
  {
    name: t.string(),
    versions: t.array(t.integer()),
  },
  open,
);
export type SchemaDecl = Infer<typeof SchemaDecl>;

export const ExtensionDecl = t.object(
  {
    type: t.string(),
    // The entry registers ingress sources at configure.
    ingress: t.optional(t.boolean()),
    // It says which sources an entry declares before it is configured (validate kind sources).
    sources: t.optional(t.boolean()),
    // The connection type every entry of the type needs.
    connection: t.optional(t.string()),
    // The config fields whose values the extension can list (choice.list).
    choices: t.optional(t.array(t.string())),
  },
  open,
);
export type ExtensionDecl = Infer<typeof ExtensionDecl>;

export const OperationDecl = t.object(
  {
    name: t.string(),
    kind: t.enum(["handler", "wait", "emit"]),
    commit: t.optional(t.boolean()),
    summary: t.optional(t.string()),
    guidance: t.optional(t.string()),
    input: t.optional(t.record(t.any())),
    wants: t.optional(t.string()),
    serves: t.optional(t.string()),
    read_only: t.optional(t.boolean()),
    answers: t.optional(t.array(t.string())),
  },
  open,
);
export type OperationDecl = Infer<typeof OperationDecl>;

export const RouteDecl = t.object(
  {
    handler: t.string(),
    // Its routes carry config, checked through validate with kind route.
    config: t.optional(t.boolean()),
    // It offers sample Events for a route trace through route.samples.
    samples: t.optional(t.boolean()),
  },
  open,
);
export type RouteDecl = Infer<typeof RouteDecl>;

export const WorkKindDecl = t.object(
  {
    kind: t.string(),
    standing: t.optional(t.boolean()),
    trigger: t.optional(t.boolean()),
    timed: t.optional(t.boolean()),
    run_once: t.optional(t.boolean()),
  },
  open,
);
export type WorkKindDecl = Infer<typeof WorkKindDecl>;

export const ToolsetOperation = t.object(
  {
    name: t.string(),
    // The toolset version the operation joined in (1 when left out).
    since: t.optional(t.integer()),
  },
  open,
);
export type ToolsetOperation = Infer<typeof ToolsetOperation>;

// A toolset config grants as "@<name>": the operations (the extension's own
// or builtins) an agent playing one of its roles is given.
export const ToolsetDecl = t.object(
  {
    name: t.string(),
    summary: t.optional(t.string()),
    operations: t.array(ToolsetOperation),
  },
  open,
);
export type ToolsetDecl = Infer<typeof ToolsetDecl>;

export const TaskDecl = t.object(
  {
    name: t.string(),
    interval_seconds: t.integer(),
  },
  open,
);
export type TaskDecl = Infer<typeof TaskDecl>;

export const CheckDecl = t.object(
  {
    name: t.string(),
    // Deep checks run only on doctor --deep, so they may be slow or call out.
    deep: t.optional(t.boolean()),
    // Reads nothing but the configuration, so config check runs it too.
    config: t.optional(t.boolean()),
  },
  open,
);
export type CheckDecl = Infer<typeof CheckDecl>;

/** One field of a config a manifest declaration describes (protocol.FieldDecl), for adapters and the config editor. */
export const FieldDecl = t.object(
  {
    name: t.string(),
    help: t.optional(t.string()),
    default: t.optional(t.string()),
    required: t.optional(t.boolean()),
    options: t.optional(t.array(t.string())),
    secret: t.optional(t.boolean()),
    // An executor's field naming the directory its playbooks are read from.
    playbooks: t.optional(t.boolean()),
    // An extension type's field that holds JSON from elsewhere as it is, nulls included.
    verbatim: t.optional(t.boolean()),
  },
  open,
);
export type FieldDecl = Infer<typeof FieldDecl>;

export const VerifierDecl = t.object(
  {
    type: t.string(),
    // The trusted issuer config's fields.
    fields: t.optional(t.array(FieldDecl)),
  },
  open,
);
export type VerifierDecl = Infer<typeof VerifierDecl>;

export const SecretSchemeDecl = t.object(
  {
    scheme: t.string(),
    // One line for the operator: what a reference of the scheme names.
    summary: t.optional(t.string()),
    // The package also stores values of the scheme (secret.store and secret.delete).
    writable: t.optional(t.boolean()),
    // validate (kind secret_store) checks the store's config.
    store_config: t.optional(t.boolean()),
  },
  open,
);
export type SecretSchemeDecl = Infer<typeof SecretSchemeDecl>;

export const BackupDestinationDecl = t.object(
  {
    type: t.string(),
    // The destination config's fields.
    fields: t.optional(t.array(FieldDecl)),
    // It serves backup_destination.stored and backup_destination.delete.
    prune: t.optional(t.boolean()),
  },
  open,
);
export type BackupDestinationDecl = Infer<typeof BackupDestinationDecl>;

/** A resource config field safe to show the operator, with its type and default (protocol.SettingDecl). */
export const SettingDecl = t.object(
  {
    field: t.string(),
    type: t.string(),
    default: t.optional(t.any()),
  },
  open,
);
export type SettingDecl = Infer<typeof SettingDecl>;

export const ResourceDecl = t.object(
  {
    type: t.string(),
    modes: t.array(t.string()),
    // The ways of reaching what it makes while a run keeps going (provider.make, provider.reach and provider.remove).
    accesses: t.optional(t.array(ResourceAccess)),
    // It names the mode a resource config sets as its default (validate resource_mode).
    mode_default: t.optional(t.boolean()),
    // It refuses a resource config a sandboxed executor can't use (validate resource_sandbox).
    sandbox: t.optional(t.boolean()),
    // It removes spare resources no lease release covers (provider.sweep).
    sweep: t.optional(t.boolean()),
    // It reports the resources holding work that exists only there (provider.unsaved).
    unsaved: t.optional(t.boolean()),
    // It finds out the newest version of its resources when a run asks (provider.refresh).
    refresh: t.optional(t.boolean()),
    // It can read files of its resource without making one (provider.read).
    read: t.optional(t.boolean()),
    // It makes resources at the site a launch is placed at (site.run, validate resource_site).
    sites: t.optional(t.boolean()),
    settings: t.optional(t.array(SettingDecl)),
    fields: t.optional(t.array(FieldDecl)),
  },
  open,
);
export type ResourceDecl = Infer<typeof ResourceDecl>;

export const SandboxDecl = t.object(
  {
    type: t.string(),
  },
  open,
);
export type SandboxDecl = Infer<typeof SandboxDecl>;

export const TunnelDecl = t.object(
  {
    type: t.string(),
    // The tunnel config's fields (settings.webhooks.tunnel.config).
    fields: t.optional(t.array(FieldDecl)),
  },
  open,
);
export type TunnelDecl = Infer<typeof TunnelDecl>;

export const ContainerDecl = t.object(
  {
    type: t.string(),
    // Its containers reach the toolbelt through an address the host serves (container_provider.forward).
    forward: t.optional(t.boolean()),
    // Its doctor check runs each of its bindings' version probes in the binding's container.
    probe: t.optional(t.boolean()),
    // It chooses the machine a launch runs on and runs commands there (container_provider.place and site_run).
    place: t.optional(t.boolean()),
    // It keeps storage out of every run's reach for its placements (container_provider.store_run).
    store: t.optional(t.boolean()),
    // It brings back what an exited container wrote when its wrapper didn't (container_provider.collect).
    collect: t.optional(t.boolean()),
    // Its containers outlive their wrapper, and a recovered run gets a new one (container_provider.reattach).
    reattach: t.optional(t.boolean()),
    // Its runs share no filesystem with the host and are handed the forward's material when it changes (container_provider.deliver_forward).
    deliver_forward: t.optional(t.boolean()),
  },
  open,
);
export type ContainerDecl = Infer<typeof ContainerDecl>;

/** The mechanical labels a binding's requires is checked against (protocol.Capabilities). */
export const Capabilities = t.object(
  {
    interrupt: t.optional(t.boolean()),
    inject: t.optional(t.boolean()),
    resume: t.optional(t.boolean()),
    workspace: t.optional(t.boolean()),
    // How the attempt reaches the toolbelt: none, cli, mcp or sdk.
    toolbelt: t.string(),
    sandbox: t.optional(t.boolean()),
    container: t.optional(t.boolean()),
    // It runs no process the agent controls, so a scope that requires
    // isolation accepts its bindings without a sandbox or container.
    no_process: t.optional(t.boolean()),
    // It starts a run whose resource isn't made yet, and carries its session
    // into it later. It needs resume, workspace and a toolbelt.
    on_demand: t.optional(t.boolean()),
  },
  open,
);
export type Capabilities = Infer<typeof Capabilities>;

/** The optional host-driven executor methods it serves (protocol.Controls). */
export const Controls = t.object(
  {
    stop: t.optional(t.boolean()),
    forget: t.optional(t.boolean()),
    sweep: t.optional(t.boolean()),
    attach: t.optional(t.boolean()),
    container_attach: t.optional(t.boolean()),
    live: t.optional(t.boolean()),
    interactive_launch: t.optional(t.boolean()),
    continuity: t.optional(t.boolean()),
    taken_in: t.optional(t.boolean()),
    account: t.optional(t.boolean()),
  },
  open,
);
export type Controls = Infer<typeof Controls>;

export const ExecutorDecl = t.object(
  {
    name: t.string(),
    capabilities: Capabilities,
    controls: t.optional(Controls),
    // It names, through validate, the resource mode a binding config
    // requests (executor_mode), the playbook it starts its turns on
    // (executor_playbook), the command that shows it is installed
    // (executor_probe), what every confined launch of a binding config
    // needs (executor_needs), and a binding config adapted to the included
    // folder it comes from (executor_folder).
    resource_mode: t.optional(t.boolean()),
    playbook: t.optional(t.boolean()),
    version_probe: t.optional(t.boolean()),
    launch_needs: t.optional(t.boolean()),
    folder_config: t.optional(t.boolean()),
    // What under a Work's container home holds its session, kept by the host.
    session_paths: t.optional(t.array(t.string())),
    // Its runs count against settings.job_concurrency ("jobs") rather than settings.concurrency.
    pool: t.optional(t.string()),
    // Other names an operator may launch it by interactively (interactive_launch).
    launch_names: t.optional(t.array(t.string())),
    // The binding config's fields.
    fields: t.optional(t.array(FieldDecl)),
  },
  open,
);
export type ExecutorDecl = Infer<typeof ExecutorDecl>;

// work.actions, work.act, work.requests and view.render
// (protocol/surfaces.go): an extension lists the actions available on a
// target now, authorises one invocation as the one Event the host accepts
// under core.action, reports the requests its actions answer, and shows
// panels whose buttons name those actions (extension.ActionProvider,
// RequestProvider and PanelProvider).

export const ActionTarget = t.object(
  {
    scope: Scope,
    work: t.optional(Work),
  },
  open,
);
export type ActionTarget = Infer<typeof ActionTarget>;

export const Caller = t.object(
  {
    kind: t.string(),
    id: t.string(),
  },
  open,
);
export type Caller = Infer<typeof Caller>;

export const WorkActionsParams = t.object(
  {
    target: ActionTarget,
  },
  open,
);
export type WorkActionsParams = Infer<typeof WorkActionsParams>;

export const Action = t.object(
  {
    id: t.string(),
    label: t.string(),
    prompt: t.optional(t.string()),
    choices: t.optional(t.array(t.string())),
    // A regular expression (RE2) the whole of any input the action takes matches, so a person who names an action and not its provider reaches the one that takes what they gave. act still checks the input.
    pattern: t.optional(t.string()),
    detail: t.optional(t.string()),
    // The Work waits for a person to take this action.
    awaited: t.optional(t.boolean()),
    // The action asks a person for a secret stored under this name, and is invoked with the name, never the value.
    secret: t.optional(t.string()),
    // The action also takes an opening message, and this asks for it.
    opening: t.optional(t.string()),
  },
  open,
);
export type Action = Infer<typeof Action>;

export const WorkActionsResult = t.object(
  {
    actions: t.optional(t.array(Action)),
  },
  open,
);
export type WorkActionsResult = Infer<typeof WorkActionsResult>;

export const WorkActParams = t.object(
  {
    target: ActionTarget,
    action: t.string(),
    input: t.optional(t.string()),
    opening: t.optional(t.string()),
    caller: Caller,
  },
  open,
);
export type WorkActParams = Infer<typeof WorkActParams>;

export const WorkActResult = t.object(
  {
    // Only type, correlation key and data: the host assigns everything else.
    event: Event,
    message: t.optional(t.string()),
  },
  open,
);
export type WorkActResult = Infer<typeof WorkActResult>;

export const WorkRequestsParams = t.object(
  {
    target: ActionTarget,
  },
  open,
);
export type WorkRequestsParams = Infer<typeof WorkRequestsParams>;

export const WordingField = t.object(
  {
    name: t.string(),
    value: t.string(),
  },
  open,
);
export type WordingField = Infer<typeof WordingField>;

export const ChoiceWording = t.object(
  {
    choice: t.string(),
    label: t.optional(t.string()),
    tone: t.optional(t.string()),
    confirm: t.optional(t.string()),
  },
  open,
);
export type ChoiceWording = Infer<typeof ChoiceWording>;

export const Wording = t.object(
  {
    wants: t.optional(t.string()),
    question: t.optional(t.string()),
    fields: t.optional(t.array(WordingField)),
    input: t.optional(t.string()),
    note: t.optional(t.string()),
    choices: t.optional(t.array(ChoiceWording)),
  },
  open,
);
export type Wording = Infer<typeof Wording>;

export const Request = t.object(
  {
    id: t.string(),
    label: t.string(),
    detail: t.optional(t.string()),
    action: t.optional(t.string()),
    responders: t.optional(t.array(t.string())),
    state: t.string(),
    by: t.optional(t.string()),
    settled_at: t.optional(t.string()),
    wording: t.optional(Wording),
  },
  open,
);
export type Request = Infer<typeof Request>;

export const WorkRequestsResult = t.object(
  {
    requests: t.optional(t.array(Request)),
  },
  open,
);
export type WorkRequestsResult = Infer<typeof WorkRequestsResult>;

export const ViewRenderParams = t.object(
  {
    target: ActionTarget,
  },
  open,
);
export type ViewRenderParams = Infer<typeof ViewRenderParams>;

export const PanelField = t.object(
  {
    name: t.string(),
    value: t.string(),
  },
  open,
);
export type PanelField = Infer<typeof PanelField>;

export const PanelTable = t.object(
  {
    columns: t.array(t.string()),
    rows: t.optional(t.array(t.array(t.string()))),
  },
  open,
);
export type PanelTable = Infer<typeof PanelTable>;

export const PanelMessage = t.object(
  {
    from: t.string(),
    by: t.optional(t.string()),
    label: t.optional(t.string()),
    text: t.string(),
    at: t.optional(t.string()),
    choices: t.optional(t.array(t.string())),
    chosen: t.optional(t.string()),
  },
  open,
);
export type PanelMessage = Infer<typeof PanelMessage>;

export const PanelLink = t.object(
  {
    label: t.string(),
    url: t.string(),
  },
  open,
);
export type PanelLink = Infer<typeof PanelLink>;

export const PanelSection = t.object(
  {
    title: t.optional(t.string()),
    text: t.optional(t.string()),
    fields: t.optional(t.array(PanelField)),
    table: t.optional(PanelTable),
    messages: t.optional(t.array(PanelMessage)),
    links: t.optional(t.array(PanelLink)),
    actions: t.optional(t.array(t.string())),
  },
  open,
);
export type PanelSection = Infer<typeof PanelSection>;

export const Panel = t.object(
  {
    id: t.string(),
    title: t.string(),
    sections: t.array(PanelSection),
  },
  open,
);
export type Panel = Infer<typeof Panel>;

export const ViewRenderResult = t.object(
  {
    panels: t.optional(t.array(Panel)),
  },
  open,
);
export type ViewRenderResult = Infer<typeof ViewRenderResult>;

// work.annotate (protocol/surfaces.go): name/value lines an extension adds to a Work's view.

export const WorkAnnotateParams = t.object(
  {
    work: Work,
  },
  open,
);
export type WorkAnnotateParams = Infer<typeof WorkAnnotateParams>;

export const Annotation = t.object(
  {
    name: t.string(),
    value: t.string(),
  },
  open,
);
export type Annotation = Infer<typeof Annotation>;

export const WorkAnnotateResult = t.object(
  {
    annotations: t.optional(t.array(Annotation)),
  },
  open,
);
export type WorkAnnotateResult = Infer<typeof WorkAnnotateResult>;

// probe.serve (protocol/surfaces.go): one run of a read-only setup probe
// the extension declares, through a connection when an argument names one.

export const ProbeArg = t.object(
  {
    name: t.string(),
    summary: t.optional(t.string()),
    required: t.optional(t.boolean()),
    // The argument's value is a connection ID.
    connection: t.optional(t.boolean()),
  },
  open,
);
export type ProbeArg = Infer<typeof ProbeArg>;

export const ProbeInfo = t.object(
  {
    name: t.string(),
    summary: t.string(),
    args: t.optional(t.array(ProbeArg)),
    // An operator may give a run of it secrets (extension.SetupProbe.Secrets).
    secrets: t.optional(t.boolean()),
  },
  open,
);
export type ProbeInfo = Infer<typeof ProbeInfo>;

// signin.* (protocol/surfaces.go): a person's sign-in to an outside service, which the extension runs and keeps.

export const SignInDecl = t.object(
  {
    name: t.string(),
    summary: t.string(),
    args: t.optional(t.array(ProbeArg)),
  },
  open,
);
export type SignInDecl = Infer<typeof SignInDecl>;

export const SignInStartParams = t.object(
  {
    kind: t.string(),
    name: t.string(),
    args: t.optional(t.record(t.string())),
    // Values the host resolved from references an operator gave.
    secrets: t.optional(t.record(t.string())),
    redirect: t.string(),
    caller: Caller,
  },
  open,
);
export type SignInStartParams = Infer<typeof SignInStartParams>;

export const SignInStartResult = t.object(
  {
    url: t.string(),
    state: t.string(),
    expires_at: t.string(),
  },
  open,
);
export type SignInStartResult = Infer<typeof SignInStartResult>;

export const SignInCompleteParams = t.object(
  {
    name: t.string(),
    query: t.string(),
  },
  open,
);
export type SignInCompleteParams = Infer<typeof SignInCompleteParams>;

export const SignIn = t.object(
  {
    name: t.string(),
    kind: t.string(),
    // What it is a sign-in to, such as a server's URL.
    service: t.optional(t.string()),
    // pending, signed_in or ended.
    state: t.string(),
    // Why an ended one ended, with no secret in it.
    reason: t.optional(t.string()),
    at: t.optional(t.string()),
    by: t.optional(Caller),
  },
  open,
);
export type SignIn = Infer<typeof SignIn>;

export const SignInListResult = t.object(
  {
    sign_ins: t.nullable(t.array(SignIn)),
  },
  open,
);
export type SignInListResult = Infer<typeof SignInListResult>;

export const SignInForgetParams = t.object(
  {
    name: t.string(),
  },
  open,
);
export type SignInForgetParams = Infer<typeof SignInForgetParams>;

export const ProbeRunParams = t.object(
  {
    name: t.string(),
    args: t.optional(t.record(t.string())),
    scope_id: t.optional(t.string()),
    // The connection a run through one goes through, without reference text, and the grant secret.resolve reads its secrets under until the run ends.
    connection: t.optional(ConnectionEntry),
    grant: t.optional(t.string()),
    // The names of the secrets an operator gave the run, which secret.resolve reads under grant with no connection.
    secrets: t.optional(t.array(t.string())),
  },
  open,
);
export type ProbeRunParams = Infer<typeof ProbeRunParams>;

export const ProbeRunResult = t.object(
  {
    command: t.optional(t.string()),
    output: t.optional(t.any()),
    // A probe that ran and failed: its fixed, secret-free reason.
    error: t.optional(t.string()),
    // What kind of failure error is (extension.ProbeCode): invalid_input,
    // needs_input, timeout, failed or the probe's own; none with an error means failed.
    code: t.optional(t.string()),
  },
  open,
);
export type ProbeRunResult = Infer<typeof ProbeRunResult>;

/** A page the extension contributes to the operator's web view (extension.Page). */
export const PageDecl = t.object(
  {
    id: t.string(),
    title: t.string(),
    summary: t.optional(t.string()),
    entry: t.string(),
    work_kind: t.string(),
    start: t.string(),
    compose: t.optional(t.array(t.string())),
    route: t.optional(t.string()),
  },
  open,
);
export type PageDecl = Infer<typeof PageDecl>;

/** A flag a setup flow takes: its name without dashes, what stands for its value, and what it does. */
export const SetupFlag = t.object(
  {
    name: t.string(),
    value: t.optional(t.string()),
    summary: t.string(),
  },
  open,
);
export type SetupFlag = Infer<typeof SetupFlag>;

/** An `open-conduit init <type>` flow (manifest setup). */
export const SetupDecl = t.object(
  {
    type: t.string(),
    summary: t.string(),
    usage: t.optional(t.string()),
    flags: t.optional(t.array(SetupFlag)),
    // The setup whose result, with no flags, is the configuration a daemon with no config runs on.
    first_run: t.optional(t.boolean()),
    // A setup that needs no service, which `open-conduit try` runs.
    trial: t.optional(t.boolean()),
  },
  open,
);
export type SetupDecl = Infer<typeof SetupDecl>;

/** A binding's access config for the extension, and its fields for the operator's catalogue. */
export const AccessDecl = t.object(
  {
    fields: t.optional(t.array(FieldDecl)),
  },
  open,
);
export type AccessDecl = Infer<typeof AccessDecl>;

export const Provides = t.object(
  {
    extensions: t.optional(t.array(ExtensionDecl)),
    families: t.optional(t.array(Family)),
    schemas: t.optional(t.array(SchemaDecl)),
    routes: t.optional(t.array(RouteDecl)),
    work_kinds: t.optional(t.array(WorkKindDecl)),
    operations: t.optional(t.array(OperationDecl)),
    toolsets: t.optional(t.array(ToolsetDecl)),
    tasks: t.optional(t.array(TaskDecl)),
    webhooks: t.optional(t.boolean()),
    webhook_max_bytes: t.optional(t.integer()),
    // Says where outside services send what its entries take (address.list); it needs webhooks.
    addresses: t.optional(t.boolean()),
    checks: t.optional(t.array(CheckDecl)),
    verifiers: t.optional(t.array(VerifierDecl)),
    secret_schemes: t.optional(t.array(SecretSchemeDecl)),
    resources: t.optional(t.array(ResourceDecl)),
    sandboxes: t.optional(t.array(SandboxDecl)),
    containers: t.optional(t.array(ContainerDecl)),
    tunnels: t.optional(t.array(TunnelDecl)),
    backup_destinations: t.optional(t.array(BackupDestinationDecl)),
    executors: t.optional(t.array(ExecutorDecl)),
    // A telemetry exporter (telemetry.export).
    exporters: t.optional(t.boolean()),
    // Contributes an environment layer to runs in scopes that use it (run.environment).
    run_environment: t.optional(t.boolean()),
    annotate: t.optional(t.boolean()),
    actions: t.optional(t.boolean()),
    // Some actions ask a person for a secret (Action.secret); it needs actions.
    secret_actions: t.optional(t.boolean()),
    panels: t.optional(t.boolean()),
    // On a scope, the extension goes by the name of its first entry there.
    entry_named: t.optional(t.boolean()),
    pages: t.optional(t.array(PageDecl)),
    // A directory, relative to the manifest, of prompt material the host offers agent executors.
    playbooks: t.optional(t.string()),
    probes: t.optional(t.array(ProbeInfo)),
    // The kinds of sign-in it offers a person (signin.*); the package runs while it keeps one.
    sign_ins: t.optional(t.array(SignInDecl)),
    // The `open-conduit init <type>` flow (setup.run).
    setup: t.optional(SetupDecl),
    // Its Work proposes configuration for the operator to review (config.candidate); it needs config.read.
    config_candidate: t.optional(t.boolean()),
    // Some of those changes hold several edits, which a host too old to draw them all refuses; it needs config_candidate.
    candidate_edits: t.optional(t.boolean()),
    // Calendar recurrence kinds for timer.arm (recurrence.next).
    recurrences: t.optional(t.array(t.string())),
    // Its wait operations' dependencies carry a filter it decides (dependency.filter); it needs a wait operation.
    dependency_filter: t.optional(t.boolean()),
    // It holds a binding's runs to the binding's access config for it (validate access); it needs operations.
    access: t.optional(AccessDecl),
    // Asked about other extensions' operation calls (operation.gate); it needs the operation.gate permission.
    operation_gate: t.optional(t.boolean()),
    // Asked before any Work's first attempt starts (work.admit); it needs the work.start_gate permission.
    start_gate: t.optional(t.boolean()),
    // Renders its own families for agent prompts (event.render).
    render: t.optional(t.boolean()),
    // Says what its own families' Events are to a person reading a Work's history (event.describe).
    describe_events: t.optional(t.boolean()),
    // Wait target kinds it resolves (target.resolve).
    targets: t.optional(t.array(t.string())),
    // Told when an execution's container segment ends (segment.ended).
    segment_end: t.optional(t.boolean()),
    // Told when an operator has a piece of Work erased (work.erased).
    work_erased: t.optional(t.boolean()),
  },
  open,
);
export type Provides = Infer<typeof Provides>;

export const Manifest = t.object(
  {
    protocol: t.array(t.integer()),
    name: t.string(),
    version: t.string(),
    title: t.optional(t.string()),
    summary: t.optional(t.string()),
    command: t.array(t.string()),
    kv_version: t.optional(t.integer()),
    permissions: t.optional(t.array(t.string())),
    provides: Provides,
  },
  open,
);
export type Manifest = Infer<typeof Manifest>;

export const OperationCase = t.object(
  {
    operation: t.string(),
    input: Payload,
    output: t.optional(Payload),
    // The refusal code expected instead of an output.
    error: t.optional(t.string()),
  },
  open,
);
export type OperationCase = Infer<typeof OperationCase>;

/**
 * An issuer config of a declared credential verifier type and whether
 * validate (kind verifier) must refuse it; under an accepted one,
 * credential.verify must refuse each of refused_tokens, and the runner adds
 * one that is no credential at all (verifiers.policy).
 */
export const VerifierCase = t.object(
  {
    type: t.string(),
    config: t.optional(t.any()),
    refused: t.optional(t.boolean()),
    refused_tokens: t.optional(t.array(t.string())),
  },
  open,
);
export type VerifierCase = Infer<typeof VerifierCase>;

/** A whole container config of a declared container type and whether validate (kind container) must refuse it (containers.policy). */
export const ContainerCase = t.object(
  {
    type: t.string(),
    config: t.optional(t.any()),
    refused: t.optional(t.boolean()),
  },
  open,
);
export type ContainerCase = Infer<typeof ContainerCase>;

/**
 * A resource config and the answers config check must get for it
 * (resources.workspace): mode_default, the mode validate resource_mode
 * names, and sandbox_refused, whether validate resource_sandbox refuses it
 * for a binding whose executor requests mode.
 */
export const ResourceCase = t.object(
  {
    type: t.string(),
    config: t.optional(t.any()),
    mode_default: t.optional(t.string()),
    mode: t.optional(t.string()),
    sandbox_refused: t.optional(t.boolean()),
  },
  open,
);
export type ResourceCase = Infer<typeof ResourceCase>;

/** A sandbox config of a declared sandbox type and whether validate (kind sandbox) must refuse it (sandboxes.policy). */
export const SandboxCase = t.object(
  {
    type: t.string(),
    config: t.optional(t.any()),
    refused: t.optional(t.boolean()),
  },
  open,
);
export type SandboxCase = Infer<typeof SandboxCase>;

/** A tunnel config of a declared tunnel type and whether validate (kind tunnel) must refuse it (tunnels.policy). */
export const TunnelCase = t.object(
  {
    type: t.string(),
    config: t.optional(t.any()),
    refused: t.optional(t.boolean()),
  },
  open,
);
export type TunnelCase = Infer<typeof TunnelCase>;

/** The binding config an attempt of executor.conformance runs with; it must finish on its own. */
export const ExecutorCase = t.object(
  {
    executor: t.string(),
    config: Payload,
  },
  open,
);
export type ExecutorCase = Infer<typeof ExecutorCase>;

/**
 * The binding config executor.inject runs an attempt with: it runs until
 * the runner creates finish_file, and takes input once ready_file exists
 * ({state} is the extension's state directory).
 */
export const InjectCase = t.object(
  {
    executor: t.string(),
    config: Payload,
    ready_file: t.optional(t.string()),
    finish_file: t.string(),
  },
  open,
);
export type InjectCase = Infer<typeof InjectCase>;

export const Fixture = t.object(
  {
    entries: t.optional(t.array(ConfigEntry)),
    secrets: t.optional(t.record(t.string())),
    scopes: t.optional(t.array(t.string())),
    operations: t.optional(t.array(OperationCase)),
    executor: t.optional(ExecutorCase),
    inject: t.optional(InjectCase),
    resources: t.optional(t.array(ResourceCase)),
    sandboxes: t.optional(t.array(SandboxCase)),
    containers: t.optional(t.array(ContainerCase)),
    tunnels: t.optional(t.array(TunnelCase)),
    verifiers: t.optional(t.array(VerifierCase)),
  },
  open,
);
export type Fixture = Infer<typeof Fixture>;

/** A package's certification.json: the fixture `extension certify` runs. */
export const CertificationFile = t.object(
  {
    fixture: t.optional(Fixture),
    command: t.optional(t.array(t.string())),
  },
  open,
);
export type CertificationFile = Infer<typeof CertificationFile>;

// In-transaction and routing hooks (recurrence.next, dependency.filter,
// operation.gate, work.admit, target.resolve, segment.ended, event.render)
// and the host calls that go with them.

/** A one-shot or recurring timer (domain.Timer). */
export const Timer = t.object(
  {
    id: t.string(),
    fire_at: t.string(),
    event: Event,
    revision: t.optional(t.integer()),
    created_at: t.optional(t.string()),
    updated_at: t.optional(t.string()),
  },
  open,
);
export type Timer = Infer<typeof Timer>;

export const RecurrenceNextParams = t.object(
  {
    kind: t.string(),
    // The recurrence's spec as timer.arm gave it: any JSON value.
    spec: t.optional(t.any()),
    fired: Timer,
    now: t.string(),
  },
  open,
);
export type RecurrenceNextParams = Infer<typeof RecurrenceNextParams>;

export const RecurrenceNextResult = t.object(
  {
    occurrence: t.optional(Event),
    next: t.optional(Timer),
  },
  open,
);
export type RecurrenceNextResult = Infer<typeof RecurrenceNextResult>;

export const DependencyFilterParams = t.object(
  {
    filter: Payload,
    event: Event,
  },
  open,
);
export type DependencyFilterParams = Infer<typeof DependencyFilterParams>;

export const DependencyFilterResult = t.object(
  {
    match: t.boolean(),
  },
  open,
);
export type DependencyFilterResult = Infer<typeof DependencyFilterResult>;

export const OperationGateParams = t.object(
  {
    operation: t.string(),
    owner: t.string(),
    authority: Authority,
    input: Payload,
    // The capability a client made the call for, absent for the agent's own call.
    capability: t.optional(t.string()),
    // The called operation's sentence for a person, absent when it declares none.
    wants: t.optional(t.string()),
  },
  open,
);
export type OperationGateParams = Infer<typeof OperationGateParams>;

export const OperationGateResult = t.object(
  {
    wait: t.optional(WaitPlan),
  },
  open,
);
export type OperationGateResult = Infer<typeof OperationGateResult>;

export const WorkAdmitParams = t.object(
  {
    work: Work,
    binding: t.string(),
    event: Event,
  },
  open,
);
export type WorkAdmitParams = Infer<typeof WorkAdmitParams>;

export const StartHold = t.object(
  {
    reason: t.optional(t.string()),
  },
  open,
);
export type StartHold = Infer<typeof StartHold>;

export const WorkAdmitResult = t.object(
  {
    hold: t.optional(StartHold),
  },
  open,
);
export type WorkAdmitResult = Infer<typeof WorkAdmitResult>;

export const WorkSettleHoldParams = t.object(
  {
    work_id: t.string(),
    admit: t.boolean(),
    reason: t.optional(t.string()),
    key: t.string(),
  },
  open,
);
export type WorkSettleHoldParams = Infer<typeof WorkSettleHoldParams>;

export const WorkSettleHoldResult = t.object(
  {
    event_id: t.string(),
  },
  open,
);
export type WorkSettleHoldResult = Infer<typeof WorkSettleHoldResult>;

export const TargetResolveParams = t.object(
  {
    scope_id: t.string(),
    kind: t.string(),
    name: t.string(),
  },
  open,
);
export type TargetResolveParams = Infer<typeof TargetResolveParams>;

export const TargetResolveResult = t.object(
  {
    key: Key,
    types: t.optional(t.array(t.string())),
    ok: t.boolean(),
  },
  open,
);
export type TargetResolveResult = Infer<typeof TargetResolveResult>;

export const SegmentEndedParams = t.object(
  {
    execution_id: t.string(),
  },
  open,
);
export type SegmentEndedParams = Infer<typeof SegmentEndedParams>;

export const WorkErasedParams = t.object(
  {
    work_id: t.string(),
    scope_id: t.string(),
    keys: t.optional(t.array(Key)),
    execution_ids: t.optional(t.array(t.string())),
  },
  open,
);
export type WorkErasedParams = Infer<typeof WorkErasedParams>;

export const WorkErasedResult = t.object(
  {
    // The keys, which no Work owns, of the extension's Events about the Work.
    events_on: t.optional(t.array(Key)),
  },
  open,
);
export type WorkErasedResult = Infer<typeof WorkErasedResult>;

export const EventRenderParams = t.object(
  {
    event: Event,
  },
  open,
);
export type EventRenderParams = Infer<typeof EventRenderParams>;

export const EventRenderResult = t.object(
  {
    text: t.optional(t.string()),
    ok: t.boolean(),
  },
  open,
);
export type EventRenderResult = Infer<typeof EventRenderResult>;

export const EventDescribeParams = t.object(
  {
    work: Work,
    events: t.nullable(t.array(Event)),
  },
  open,
);
export type EventDescribeParams = Infer<typeof EventDescribeParams>;

/** How an Event leaves an item, for a view of the item (extension.ItemNews). */
export const ItemNews = t.object(
  {
    key: Key,
    word: t.optional(t.string()),
    over: t.optional(t.boolean()),
  },
  open,
);
export type ItemNews = Infer<typeof ItemNews>;

export const EventDescription = t.object(
  {
    event_id: t.string(),
    speaker: t.optional(t.string()),
    author: t.optional(t.string()),
    summary: t.string(),
    text: t.optional(t.string()),
    links: t.optional(t.array(PanelLink)),
    item: t.optional(ItemNews),
  },
  open,
);
export type EventDescription = Infer<typeof EventDescription>;

export const EventDescribeResult = t.object(
  {
    descriptions: t.optional(t.array(EventDescription)),
  },
  open,
);
export type EventDescribeResult = Infer<typeof EventDescribeResult>;

export const EventRenderOwnedParams = t.object(
  {
    event: Event,
  },
  open,
);
export type EventRenderOwnedParams = Infer<typeof EventRenderOwnedParams>;

export const ScopeAuthorizeParams = t.object(
  {
    kind: t.string(),
    from: t.string(),
    to: t.string(),
  },
  open,
);
export type ScopeAuthorizeParams = Infer<typeof ScopeAuthorizeParams>;

export const ScopeAuthorizeResult = t.object(
  {
    allowed: t.boolean(),
    reason: t.optional(t.string()),
  },
  open,
);
export type ScopeAuthorizeResult = Infer<typeof ScopeAuthorizeResult>;

export const TimerArmParams = t.object(
  {
    scope_id: t.string(),
    timer: Timer,
    expected: t.integer(),
    kind: t.string(),
    spec: t.any(),
  },
  open,
);
export type TimerArmParams = Infer<typeof TimerArmParams>;

export const TimerCancelParams = t.object(
  {
    id: t.string(),
    expected: t.integer(),
  },
  open,
);
export type TimerCancelParams = Infer<typeof TimerCancelParams>;

export const WorkCancelParams = t.object(
  {
    work_id: t.string(),
    expected: t.integer(),
    reason: t.string(),
    key: t.string(),
  },
  open,
);
export type WorkCancelParams = Infer<typeof WorkCancelParams>;

export const WorkCancelResult = t.object(
  {
    event_id: t.string(),
  },
  open,
);
export type WorkCancelResult = Infer<typeof WorkCancelResult>;

// Actions an extension takes for a person on its own surface (action.*,
// request.list; permission action.submit).

export const ActionSubmitParams = t.object(
  {
    scope_id: t.string(),
    work_id: t.optional(t.string()),
    provider: t.optional(t.string()),
    action: t.string(),
    input: t.optional(t.string()),
    caller: t.string(),
    key: t.string(),
  },
  open,
);
export type ActionSubmitParams = Infer<typeof ActionSubmitParams>;

export const ActionSubmitResult = t.object(
  {
    event: AcceptedEvent,
    added: t.boolean(),
    message: t.optional(t.string()),
  },
  open,
);
export type ActionSubmitResult = Infer<typeof ActionSubmitResult>;

export const ActionListParams = t.object(
  {
    scope_id: t.string(),
    work_id: t.optional(t.string()),
  },
  open,
);
export type ActionListParams = Infer<typeof ActionListParams>;

export const ActionOffer = t.object(
  {
    provider: t.string(),
    id: t.string(),
    label: t.string(),
    prompt: t.optional(t.string()),
    choices: t.optional(t.array(t.string())),
    detail: t.optional(t.string()),
    awaited: t.optional(t.boolean()),
  },
  open,
);
export type ActionOffer = Infer<typeof ActionOffer>;

export const ActionListResult = t.object(
  {
    actions: t.nullable(t.array(ActionOffer)),
  },
  open,
);
export type ActionListResult = Infer<typeof ActionListResult>;

export const RequestListParams = t.object(
  {
    scope_id: t.string(),
    work_id: t.string(),
  },
  open,
);
export type RequestListParams = Infer<typeof RequestListParams>;

export const RequestOffer = t.object(
  {
    provider: t.string(),
    id: t.string(),
    label: t.string(),
    detail: t.optional(t.string()),
    action: t.optional(t.string()),
    responders: t.optional(t.array(t.string())),
    state: t.string(),
    by: t.optional(t.string()),
    settled_at: t.optional(t.string()),
    wording: t.optional(Wording),
  },
  open,
);
export type RequestOffer = Infer<typeof RequestOffer>;

export const RequestListResult = t.object(
  {
    requests: t.nullable(t.array(RequestOffer)),
  },
  open,
);
export type RequestListResult = Infer<typeof RequestListResult>;

export const ProbeListResult = t.object(
  {
    probes: t.nullable(t.array(ProbeInfo)),
  },
  open,
);
export type ProbeListResult = Infer<typeof ProbeListResult>;

export const EntrySandboxParams = t.object(
  {
    scope: t.string(),
    entry: t.string(),
    needs: SandboxNeeds,
    launch: SandboxLaunch,
  },
  open,
);
export type EntrySandboxParams = Infer<typeof EntrySandboxParams>;

export const EntrySandboxResult = t.object(
  {
    plan: SandboxPlan,
    dir: t.string(),
  },
  open,
);
export type EntrySandboxResult = Infer<typeof EntrySandboxResult>;
