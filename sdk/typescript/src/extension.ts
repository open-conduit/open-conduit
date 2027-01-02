// Declaring each surface once, and serving it.
//
// extension() starts an Extension whose manifest is derived from what is
// registered on it, as the Go SDK's sdk.New does: operation, check, task,
// entryType and family each register a handler and the declaration that
// enables it, so the two cannot disagree. main() answers the packaging
// subcommands (package-manifest, package-certification) and otherwise
// serves protocol version 1 on stdin and stdout until stdin closes.

import { randomBytes } from "node:crypto";
import {
  type ActionsHandler,
  type ActionsSpec,
  type AnnotateFn,
  type PageSpec,
  actionsHandler,
  pageDecl,
} from "./actions.ts";
import { type ProbeHandler, type ProbeSpec, probeHandler } from "./probe.ts";
import { signInDecls, signInPage, type SignInSpec } from "./signin.ts";
import type {
  DependencyFilterFn,
  OperationGateFn,
  RecurrenceFn,
  DescribeFn,
  RenderFn,
  SegmentEndFn,
  WorkErasedFn,
  StartGateFn,
  TargetFn,
} from "./hooks.ts";
import {
  type ResourceHandler,
  type ResourceProviderSpec,
  resourceHandler,
  site,
} from "./resources.ts";
import {
  type SandboxHandler,
  type SandboxProviderSpec,
  sandboxHandler,
} from "./sandbox.ts";
import {
  type ConfigCandidateFn,
  SetupNoInput,
  type SetupSpec,
  candidateResult,
  setupHost,
  setupResult,
} from "./setup.ts";
import {
  type ExporterSpec,
  type MetricsFn,
  type RunEnvironmentFn,
  type SinkFn,
  type TracesFn,
} from "./telemetry.ts";
import {
  type TunnelHandler,
  type TunnelProviderSpec,
  tunnelHandler,
} from "./tunnel.ts";
import {
  type BackupDestinationSpec,
  type BackupHandler,
  BackupUploads,
  backupHandler,
} from "./backup.ts";
import { type Readable, Writable } from "node:stream";
import {
  Code,
  ConfigError,
  CredentialRefusal,
  OperationError,
  ProtocolError,
  SecretRefusal,
  wireDiagnostic,
} from "./errors.ts";
import { type DeliveryInput, Host, type Put, base64, toBytes } from "./host.ts";
import {
  type ExecutorHandler,
  ExecutorRuns,
  type ExecutorSpec,
  executorHandler,
} from "./executor.ts";
import { Conn, laneOf } from "./jsonrpc.ts";
import {
  type Infer,
  type Type,
  check,
  diagnose,
  isRecord,
  matches,
  t,
} from "./schema.ts";
import {
  type AcceptedEvent,
  type Authority,
  BackupAbortParams,
  BackupDeleteParams,
  BackupFilesParams,
  BackupListParams,
  BackupReadParams,
  BackupStoredParams,
  BackupWriteParams,
  type CertificationFile,
  CheckRunParams,
  type CheckRunResult,
  type ConfigEntry,
  ConfigureParams,
  type ConfigureResult,
  type ConnectionEntry,
  type ContainerCreated,
  type ContainerPin,
  type ContainerPlan,
  ContainerProviderCreateParams,
  ContainerProviderForwardParams,
  ContainerProviderDeliverForwardParams,
  ContainerProviderListParams,
  ContainerProviderPlaceParams,
  ContainerProviderPlanParams,
  ContainerProviderReattachParams,
  ContainerProviderRefParams,
  ContainerProviderSiteRunParams,
  ContainerProviderStoreRunParams,
  type ContainerRef,
  type ContainerState,
  type ContainerUse,
  CredentialVerifyParams,
  type CredentialVerifyResult,
  type Dependency,
  EmitCommitParams,
  type Emitted,
  type Event,
  type Family,
  type FieldDecl,
  IngressPushParams,
  IngressReconcileParams,
  InitializeParams,
  type Manifest,
  type OperationDecl,
  OperationParams,
  type Placement,
  type PushResult,
  type ResourceOwner,
  type Route,
  type RouteDecision,
  type RouteInput,
  RouteMatchParams,
  type RouteSample,
  RouteSamplesParams,
  RunEnvironmentParams,
  SetupRunParams,
  ConfigCandidateParams,
  type RunEnvironmentResult,
  SecretDeleteParams,
  type SecretDeleteResult,
  SecretServeParams,
  type SecretServeResult,
  SecretStoreParams,
  type SecretStoreResult,
  type SandboxLaunch,
  type SandboxNeeds,
  type SandboxPaths,
  type Scan,
  type Scope,
  type Snapshot,
  type SiteCommand,
  type SiteResult,
  type SourceDecl,
  TaskRunParams,
  type TaskRunResult,
  TelemetryEvent,
  TelemetryExportParams,
  TelemetryMetricsParams,
  TelemetryTracesParams,
  ValidateParams,
  ViewRenderParams,
  type WaitRequest,
  WebhookHandleParams,
  AddressRevealParams,
  ChoiceListParams,
  type ChoiceListResult,
  type DeliveryAddress,
  type WebhookHandleResult,
  WorkActParams,
  WorkActionsParams,
  WorkAnnotateParams,
  WorkKindTriggerParams,
  WorkRequestsParams,
  ProbeRunParams,
  SignInCompleteParams,
  SignInForgetParams,
  SignInStartParams,
  DependencyFilterParams,
  EventDescribeParams,
  EventRenderParams,
  OperationGateParams,
  RecurrenceNextParams,
  SegmentEndedParams,
  WorkErasedParams,
  TargetResolveParams,
  WorkAdmitParams,
} from "./wire.ts";

/**
 * The labels the host gives a container it asks a provider to create
 * (extension.ContainerLabel*): list a container by them, and never act on
 * one that doesn't carry the host's.
 */
export const ContainerLabel = {
  /** The host's container label (ContainerContext.hostLabel). */
  Host: "dev.open-conduit.host",
  Execution: "dev.open-conduit.execution",
  Work: "dev.open-conduit.work",
  Segment: "dev.open-conduit.segment",
  Digest: "dev.open-conduit.digest",
} as const;

/** The protocol versions this SDK speaks. */
export const ProtocolVersions = [1];

/** What a handler can reach besides its input. */
export interface Context {
  host: Host;
  /** Aborts when the host cancels the request. */
  signal: AbortSignal;
}

export interface CallContext extends Context {
  /** The scope, Work and grant the call runs under. */
  authority: Authority;
  /** The caller's idempotency key: a retried call carries the same one. */
  requestId: string;
}

export interface OperationSpec<S extends Type<unknown>, Out> {
  /** The input's schema (t.object({}) for none); the handler receives what it accepts. */
  input: S;
  /** What the operation does, in one line (at most 200 bytes). */
  summary?: string;
  /** When an agent should call the operation, in Markdown. */
  guidance?: string;
  /**
   * What a call does in a person's words, for whoever is asked to approve
   * it: a phrase that follows "wants to", with {field} for a top-level
   * input value (e.g. "deploy {service} to {env}"; one line, at most 200
   * bytes).
   */
  wants?: string;
  /** A capability the operation answers, routed by name (e.g. "git.credential"). */
  serves?: string;
  /** With serves: what the operation answers lets a run read and change nothing, such as a git sign-in that can't push. */
  readOnly?: boolean;
  /**
   * The Event types a call answers, sending what the agent says to whoever
   * wrote one (e.g. "chat.message"), so that an executor can tell its agent
   * before a turn ends that nobody has been answered.
   */
  answers?: string[];
  /** The payload schema the output is sent as (default "<operation>.v1"). */
  output?: string;
  /** Returns the output's data, or throws OperationError to refuse. */
  handler: (input: Infer<S>, ctx: CallContext) => Out | Promise<Out>;
}

/** The fields every kind of operation declares. */
interface OperationDoc<S extends Type<unknown>> {
  /** The input's schema (t.object({}) for none); the handler receives what it accepts. */
  input: S;
  /** What the operation does, in one line (at most 200 bytes). */
  summary?: string;
  /** When an agent should call the operation, in Markdown. */
  guidance?: string;
  /** What a call does in a person's words, as for OperationSpec.wants. */
  wants?: string;
  /** The Event types a call answers, as for OperationSpec.answers. */
  answers?: string[];
  /** The payload schema the output is sent as (default "<operation>.v1"). */
  output?: string;
}

/** What a wait operation's handler returns: what the Work waits for, and what the caller is told. */
export interface WaitOut {
  /** The Events (and time) that end the wait; keys left out mean every key the Work owns, and with no types either only the time ends it. */
  wait: WaitRequest;
  /** Events on keys the Work doesn't own (another Work's, or one no Work owns yet) to alias into it. */
  dependencies?: Dependency[];
  /** The output's data, returned to the caller as the operation's output. */
  output?: unknown;
}

/** What a wait operation's handler returns when there is nothing to wait for: the call is answered, and the run goes on. */
export interface WaitAnswer {
  answered: true;
  /** The output's data, returned to the caller as the operation's output. */
  output?: unknown;
}

export interface WaitSpec<S extends Type<unknown>> extends OperationDoc<S> {
  /** Turns a call into a wait the host parks the Work on, or answers it; throws OperationError to refuse. */
  handler: (
    input: Infer<S>,
    ctx: CallContext,
  ) => WaitOut | WaitAnswer | Promise<WaitOut | WaitAnswer>;
}

/** What an emission's commit writes and returns. It must be pure and deterministic: the host may run it again. */
export interface CommitOut {
  /** KV writes in the extension's own namespaces, committed with the Event. */
  records?: Put[];
  /** The output's data, returned to the caller. */
  output?: unknown;
}

/** What an emit operation's handler returns: the one Event to emit, of a family the extension declares. */
export interface EmitOut {
  event: Event;
  /** An accepted Event in the source's namespace the emission derives from, instead of the attempt's trigger. */
  cause?: string;
  /** The emission's identity across executions: at most one Event is accepted per scope and once. */
  once?: string;
  /** Runs in the accepting transaction once the Event is accepted (declare the operation with commit: true). */
  commit?: (emitted: Emitted) => CommitOut;
}

export interface EmitSpec<S extends Type<unknown>> extends OperationDoc<S> {
  /** The handler's plans may carry a commit that writes records with the Event. */
  commit?: boolean;
  /** Turns a call into the Event to emit; throws OperationError to refuse. */
  handler: (input: Infer<S>, ctx: CallContext) => EmitOut | Promise<EmitOut>;
}

/** One scope's entry of an entry type, with its config decoded. */
export interface EntryOf<C> {
  scopeId: string;
  name: string;
  config: C;
  /** The secret names the entry may resolve with host.secrets. */
  secrets: string[];
  connection?: ConnectionEntry;
}

/**
 * Lists what a config field of an entry can name, as the outside service has
 * it now, asked of the service each time. An empty list says there is nothing
 * to name: when the service refuses or can't be reached, throw an
 * OperationError that says which. It reaches whoever asked, so it must carry
 * no secret.
 */
export type ChoicesFn<C> = (
  entry: EntryOf<C>,
  ctx: Context,
) => ChoiceListResult | Promise<ChoiceListResult>;

export interface EntryTypeSpec<S extends Type<unknown>> {
  /** The connection type every entry needs: config check refuses one without it. */
  connection?: string;
  /** The entry's config schema. A config it refuses is invalid before the daemon applies it. */
  config: S;
  /**
   * Checks the schema can't express; throw to refuse the config. Throw a
   * ConfigError to say which field is wrong and why: the host reports
   * each of its diagnostics at the field's full path. Anything else
   * thrown is reported only as invalid.
   */
  validate?: (config: Infer<S>) => void | Promise<void>;
  /** Receives every entry of the type on each configuration generation. */
  configure?: (
    entries: EntryOf<Infer<S>>[],
    ctx: Context,
  ) => void | Promise<void>;
  /**
   * The config fields that name things in the outside service, each with what
   * lists them, so any client can offer a person their names.
   */
  choices?: Record<string, ChoicesFn<Infer<S>>>;
}

/** A source an ingress entry registers, with whatever the extension keeps for it. */
export interface SourceSpec<D = unknown> {
  /** Its registration name: the extension's name, or that and "/" and more (as "<name>/<scope>/<entry>"). */
  name: string;
  /** Its correlation keys' source: the extension's name, or that and "/" and more. */
  namespace: string;
  scopeId: string;
  /**
   * How often the host reconciles it, in whole seconds (at least one).
   * Leave it out for the host to pace it: at the operator's
   * settings.reconcile_seconds, or else pollIntervalSeconds or the host's
   * default. A source with no re-derivable family is never reconciled.
   */
  intervalSeconds?: number;
  /**
   * How often it asks to be reconciled, in whole seconds (at least one), on
   * a host with no webhook listener, where reconcile is the only way in.
   * intervalSeconds and the operator's settings.reconcile_seconds win over it.
   */
  pollIntervalSeconds?: number;
  /** Serve the type's webhook for it at /<name> (default: whenever the type has one). */
  webhook?: boolean;
  /** What the handlers need for it: a client, its settings. */
  data?: D;
}

/** A delivery the host pushes to a source, with its body as bytes. */
export interface PushDelivery {
  id: string;
  receivedAt: string;
  contentType?: string;
  body: Uint8Array;
}

/** One HTTP request on a source's webhook path. */
export interface WebhookRequest {
  path: string;
  method: string;
  query: string;
  headers: Headers;
  body: Uint8Array;
  /** When the delivery was first received, by the listener or a forwarder in front of it. */
  receivedAt: string;
  /** The forwarder's delivery ID, when one is configured ("" otherwise). */
  forwardId: string;
}

export interface WebhookResponse {
  /** Default 200. A 2xx tells the sender its delivery is durably accepted. */
  status?: number;
  headers?: Record<string, string | string[]>;
  body?: Uint8Array | string;
}

export interface WebhookContext extends Context {
  /**
   * Hands a verified delivery to this source: the host calls push with it
   * and answers once its Events are durably accepted. receivedAt defaults
   * to the request's.
   */
  deliver: (
    delivery: DeliveryInput,
  ) => Promise<{ accepted: AcceptedEvent[]; added: boolean[] }>;
}

/** One place an outside service sends what a source takes (extension.DeliveryAddress). */
export interface SourceAddress {
  /** Tells a source's several addresses apart (one for each of its hooks, say). */
  name?: string;
  /** Where on the webhook listener the service sends, at or beneath the source's webhook path (default: that path, /<source name>). */
  path?: string;
  /**
   * Whoever knows the address can send to it (it carries a token). Leave
   * path out: reveal answers with it when an admin asks for this one.
   */
  secret?: boolean;
  /**
   * Who is connected, where the extension can tell: leave it out when it
   * can't, and give an empty list when nobody is yet. An id must not be
   * secret.
   */
  senders?: { id: string; since?: string }[];
}

export interface IngressTypeSpec<S extends Type<unknown>, D> {
  /** The connection type every entry needs: config check refuses one without it. */
  connection?: string;
  /** The entry's config schema, as for entryType. */
  config: S;
  /** Checks the schema can't express, as for entryType. */
  validate?: (config: Infer<S>) => void | Promise<void>;
  /** The families its sources observe (declared in the manifest, at least one). */
  families: [Family, ...Family[]];
  /** Each configuration generation: the sources the type's entries register. */
  sources: (
    entries: EntryOf<Infer<S>>[],
    ctx: Context,
  ) => SourceSpec<D>[] | Promise<SourceSpec<D>[]>;
  /**
   * The namespaces sources would give one entry, told from the entry alone.
   * The entry may belong to a config nobody has applied, so this must start,
   * store, reach and change nothing. The host uses it to tell an operator
   * what a config would change before they apply it, which certification
   * requires (ingress.sources).
   */
  namespaces?: (entry: EntryOf<Infer<S>>) => string[];
  /** Maps a delivery to observations (and events of families that aren't re-derivable). */
  push?: (
    source: SourceSpec<D>,
    delivery: PushDelivery,
    ctx: Context,
  ) => PushResult | Promise<PushResult>;
  /**
   * Reads one page of what the source holds now. Without it every scan is
   * an empty partial page, which never says anything is gone.
   */
  reconcile?: (
    source: SourceSpec<D>,
    scan: Scan,
    ctx: Context,
  ) => Snapshot | Promise<Snapshot>;
  /**
   * Serves a request on a source's webhook path: verify it (the vendor's
   * own signature), then ctx.deliver it before answering.
   */
  webhook?: (
    source: SourceSpec<D>,
    request: WebhookRequest,
    ctx: WebhookContext,
  ) => WebhookResponse | Promise<WebhookResponse>;
  /** The largest webhook body the host reads, in bytes (default 1 MiB). */
  webhookMaxBytes?: number;
  /** The config fields whose choices it lists, as for entryType. */
  choices?: Record<string, ChoicesFn<Infer<S>>>;
  /**
   * Says where an outside service should send for a source that takes a
   * webhook, so any client can show a person what to paste into it. It is
   * asked whenever a client lists them, so it is quick and resolves no
   * secret.
   */
  addresses?: (
    source: SourceSpec<D>,
    ctx: Context,
  ) => SourceAddress[] | Promise<SourceAddress[]>;
  /**
   * The path of one of those addresses marked secret, for an admin who
   * asked to see it. Resolve only this source's secrets. An OperationError
   * reaches the admin, so it must not carry the path.
   */
  reveal?: (
    source: SourceSpec<D>,
    name: string,
    ctx: Context,
  ) => string | Promise<string>;
}

/** A route's call: the Event, its scope, the Work it already reaches, the route, and the route's config decoded. */
export interface RouteCall<C> extends RouteInput {
  config: C;
}

export interface SampleCall<C> {
  scope: Scope;
  route: Route;
  /** The host's clock, for samples whose data carries a time. */
  now: string;
  config: C;
}

export interface RouteSpec<S extends Type<unknown>> {
  /** The route config's schema; checked before the daemon applies a config. */
  config?: S;
  /** Decides what an Event does: open Work, reach the Work it has, or nothing. No side effects. */
  match: (
    call: RouteCall<Infer<S>>,
    ctx: Context,
  ) => RouteDecision | Promise<RouteDecision>;
  /**
   * Sample Events for a route trace, built from the route's and scope's
   * config so they trace as written; IDs are stable. No side effects.
   */
  samples?: (
    call: SampleCall<Infer<S>>,
    ctx: Context,
  ) => RouteSample[] | Promise<RouteSample[]>;
}

export interface WorkKindSpec {
  /** Its Work stays open across triggers. */
  standing?: boolean;
  /** Its Work runs on a clock: a dry run starts none of it. */
  timed?: boolean;
  /** Its Work does all its work in one attempt: a handoff completes it. */
  runOnce?: boolean;
  /** Picks, from a Work's pending inputs, the index of the one that triggers its next execution. */
  trigger?: (inputs: Event[]) => number;
}

export interface CheckContext extends Context {
  deep: boolean;
  /** The read-only view of the configuration (protocol.CheckConfig). */
  config: unknown;
}

/**
 * A check returns its detail line, or a whole result (a status, a code,
 * items, and data for a program to read), and throws to fail with the
 * error's message as detail.
 */
export type CheckFn = (
  ctx: CheckContext,
) => string | CheckRunResult | Promise<string | CheckRunResult>;

/**
 * A task may return when it next has something to do and what wakes it
 * sooner (at most an hour off); returning nothing keeps its interval.
 */
export type TaskFn = (
  ctx: Context,
) => void | TaskRunResult | Promise<void | TaskRunResult>;

/** One reference the host asks a secret scheme to resolve (extension.SecretRequest). */
export interface SecretRequest {
  scheme: string;
  /** The reference text after "<scheme>:", as the operator wrote it (a vault path and field). */
  reference: string;
}

/** One value the host asks a writable secret scheme to store (extension.SecretWrite). */
export interface SecretWrite {
  scheme: string;
  /** The operator's name for the value in the daemon's secret store ([a-z][a-z0-9_-]*). */
  name: string;
  value: string;
  /** The operator's opaque config for the scheme's store (settings.secret_store.config), or undefined. */
  config: unknown;
  /** The secret store's stable identity: every host sharing one installation's state has the same. */
  owner: string;
}

/** What the host asks a writable secret scheme to remove (extension.SecretDelete). */
export interface SecretDeleteRequest {
  scheme: string;
  /** Reference text the scheme's store returned. */
  reference: string;
  owner: string;
}

/**
 * A secret reference scheme the package resolves (extension.SecretProvider),
 * and, with store and delete, stores values of (extension.SecretWriter).
 *
 * serve returns the value, or throws SecretRefusal with a safe code when
 * the reference names nothing it can serve. store returns the reference
 * text that reads the value back, which must not carry the value, and
 * refuses with SecretUnowned a name another owner stored; delete removes
 * what a reference it stored names, succeeds when it is already gone, and
 * refuses another owner's. Anything else thrown is reported to the
 * operator as the provider failing, its text discarded, so an error can't
 * carry a value out; the SDK logs nothing of a request either.
 */
export interface SecretSchemeSpec {
  /** One line for the operator: what a reference of the scheme names ("a Vault KV path and field"). */
  summary?: string;
  serve: (r: SecretRequest, ctx: Context) => string | Promise<string>;
  store?: (w: SecretWrite, ctx: Context) => string | Promise<string>;
  /** The store's config schema (settings.secret_store.config): validate (kind secret_store) refuses a config it doesn't match, before a value is stored. */
  storeConfig?: Type<unknown>;
  delete?: (d: SecretDeleteRequest, ctx: Context) => void | Promise<void>;
}

/** One bearer credential the host asks a verifier about (extension.CredentialCheck). */
export interface CredentialCheck<C = unknown> {
  /** The declared verifier type. */
  type: string;
  /**
   * The host's ID for the trusted issuer. The host records the operator
   * as operator:<issuer>:<subject>, so the verifier never names the actor.
   */
  issuer: string;
  /** The issuer's config, as the admin gave it and validate accepted it. */
  config: C;
  /** The bearer credential exactly as the request carried it. */
  token: string;
}

/** Who a credential the verifier accepted names, as its issuer signed it (extension.VerifiedCredential). */
export interface VerifiedCredential {
  /** The issuer's stable ID for the person: 1 to 256 printable characters, no spaces. */
  subject: string;
  /** What the issuer calls the person, when the credential says. Views show it in place of the subject; it decides nothing. */
  name?: string;
  /** The groups the issuer says the person is in; the issuer's group table, which only an admin sets, maps them to a role. */
  groups?: string[];
  /** When the credential stops being valid. Required: the host stops accepting it then, even if never asked again. */
  expiresAt: Date;
}

/**
 * A credential verifier type (extension.CredentialVerifier), which an admin
 * names when trusting an issuer (PUT /v1/auth/issuers/{id}).
 *
 * The package owns the protocol: signatures, keys and their rotation, the
 * issuer's own claims. The host owns what follows: the actor, the role the
 * groups map to, enforcing expiresAt and refusing the request on any
 * error. verify returns who an accepted credential names, or throws
 * CredentialRefusal for one its issuer didn't sign or that isn't valid
 * now; anything else thrown crosses as internal, which the host refuses
 * too. The host may offer one credential to several issuers in turn, so a
 * credential that is merely not this issuer's is an ordinary refusal.
 * verify must not call the network on every request: cache what the
 * issuer publishes (its signing keys) and fetch again when it rotates.
 */
export interface VerifierSpec<S extends Type<unknown>> {
  /** The issuer config's schema: validate (kind verifier) refuses a config it doesn't match, before the host stores it. */
  config?: S;
  /** The issuer config's fields, for adapters and the config editor (manifest verifiers[].fields). */
  fields?: FieldDecl[];
  /**
   * Checks the schema can't express; throw to refuse the config. A
   * ConfigError says which field is wrong and why; anything else thrown is
   * reported only as invalid.
   */
  validate?: (config: Infer<S>) => void | Promise<void>;
  verify: (
    c: CredentialCheck<Infer<S>>,
    ctx: Context,
  ) => VerifiedCredential | Promise<VerifiedCredential>;
}

interface VerifierHandler {
  validate: (config: unknown) => Promise<void>;
  verify: (
    p: CredentialVerifyParams,
    ctx: Context,
  ) => Promise<CredentialVerifyResult>;
}

/**
 * A binding's whole container config (extension.ContainerConfig), as the
 * host checked it, with the provider's own settings (its provider field)
 * decoded by the provider's settings schema.
 */
export interface ContainerConfig<P = unknown> {
  /** The image, pinned by digest (name@sha256:…). */
  image: string;
  /** The connection whose credential the provider uses, if any. */
  connection?: string;
  /** Host paths the run may write and read: absolute, under ~, or starting with {workspace} or {run}. */
  write?: string[];
  read?: string[];
  network?: { allow?: string[] };
  limits?: { cpus?: number; memory?: string; pids?: number };
  /** The provider's own settings. */
  provider: P;
}

/** The context of a container provider's call: the host's container directory and label for the type, and the bindings that use it. */
export interface ContainerContext extends Context {
  /** The type's state directory the host named at initialize ("" when it named none). */
  dir: string;
  /** The host's container label (extension.ContainerLabelHost): label what it creates with it, and list only what carries it or a former one. */
  hostLabel: string;
  /** Labels the host made containers under before: listed as the host's too, never put on a new container. */
  formerHosts: string[];
  /** The enabled bindings whose container provider is this type, from the last configure, in config order. */
  uses: ContainerUse[];
}

/** One launch to plan (extension.ContainerProvider.Plan). */
export interface ContainerPlanRequest<P> {
  type: string;
  owner: ResourceOwner;
  config: ContainerConfig<P>;
  /** This attempt's host-set paths. */
  paths: SandboxPaths;
  /** The launch's needs, the resource's and the host's protected set already merged in. */
  needs: SandboxNeeds;
  launch: SandboxLaunch;
  /** Where place put the execution ("" when the provider places nothing). */
  placement: string;
}

/** A provider's view of one container (extension.ContainerState). */
export type ContainerStatus = Omit<ContainerState, "started_at"> & {
  /** When the container started; left out until it has. */
  started_at?: Date | string;
};

/** A command to run at a placement (extension.SiteCommand). */
export interface SiteRun {
  argv: string[];
  dir: string;
  env: string[];
  stdin: Uint8Array;
  /** 0 for none. */
  timeoutMs: number;
  toolbelt: string;
  tokenFile: string;
}

/** What a command run at a placement did (extension.SiteResult). A command that ran and failed is its exit code, not an error. */
export interface SiteOutcome {
  exitCode: number;
  stdout?: Uint8Array | string;
  stderr?: Uint8Array | string;
  truncated?: boolean;
}

/**
 * One use of a site's store (extension.StoreCommand). from runs in the
 * store, in the directory kept for key, and names no directory; to, when
 * set, runs at the site with what from writes to its standard output as its
 * standard input. They are the ends of a pipe and may run at once, so what
 * to made is good only when both exited with 0.
 */
export interface StoreRun {
  /** 64 hex digits: the host makes it the scope's and the resource provider's own. */
  key: string;
  from: SiteRun;
  to?: SiteRun;
}

/** What each command of a StoreRun did (extension.StoreResult): with a to, from's stdout is left out, and to is absent when from failed first. */
export interface StoreOutcome {
  from: SiteOutcome;
  to?: SiteOutcome;
}

/** A recovered segment the host asks a provider declared with reattach to give a new wrapper (extension.ContainerReattach). */
export interface ContainerReattach {
  pin: ContainerPin;
  /** This host's paths for the run. */
  paths: SandboxPaths;
  tokenFile: string;
  /** Whether this host is the one that launched the run. */
  sameHost: boolean;
}

/** The forward's material a provider declared with deliverForward is handed for a running container (extension.ForwardMaterial). */
export interface ForwardMaterial {
  /** The address the forward is served at (ForwardHostFile) and its port (ForwardPortFile). */
  host: string;
  port: string;
  /** The PEM certificate of the CA that signed the forward's (ForwardCAFile). */
  ca: string;
  /** The execution's PEM client certificate and key (ForwardCertFile). */
  client: string;
  /** The execution's current toolbelt token, for the run's token file. */
  token: string;
}

/**
 * A container provider type (extension.ContainerProvider), which a
 * binding's container config names. The host binds it to an attempt: it
 * merges the protected set into the needs, pins the plan's digest and the
 * container, and keeps stop, reconcile and removal, so the provider only
 * plans, creates and reports containers.
 *
 * plan applies the binding's config and checks every need against it,
 * never widening it; create creates the plan's container with the labels
 * and never starts it, answering the argv and env the executor's wrapper
 * runs to start it and wait for its exit; inspect reports one container,
 * gone when the daemon that answered holds none; list reports every
 * container carrying the owner's execution label, or every one of the
 * host's for an owner without one; remove removes a container and what
 * the provider made for it, a gone one included. A listing or inspection
 * that fails must throw, never answer empty or gone: the host acts on
 * both.
 *
 * Refuse with a ProtocolError of the confinement codes, whose message
 * crosses to the executor: Code.SandboxDenied for a need outside the
 * policy, Code.SandboxUnavailable when the provider can't run the launch,
 * a NoCapacityError (with resetAt when known, inUse when removing one of the
 * host's containers may make room, and reasonCode and endsAt for a cause worth
 * telling the person who asked) when it has no room now, an OutageError naming
 * the engine the containers run on when that didn't answer (from any call), and
 * Code.SiteUnavailable from siteRun for a placement it can't name or
 * reach, or Code.SiteGone, from then on, for one whose machine it knows was
 * destroyed. When signal, stop, inspect, list, remove or collect fails, throw
 * Code.ContainerFailed with the reason on one line: the daemon's log and doctor
 * show it to the operator, so it is never a credential. Anything else thrown
 * crosses as internal with no reason, which the host treats as the container
 * being unavailable, so nothing runs.
 *
 * The optional capabilities are declared by being given: forward names
 * the loopback or private IP the host serves the execution's toolbelt on,
 * over mutual TLS under its own CA (dialForward reaches it); place and
 * siteRun (both or neither) choose the machine and run commands there;
 * storeRun, with them, runs commands in storage no run can reach, which a
 * placement's store names (extension.ContainerStorer has what it must hold);
 * collect brings back what an exited container wrote when its wrapper
 * didn't; reattach gives a recovered run a new wrapper; deliverForward,
 * with forward, puts the forward's material where a run that shares no
 * filesystem with the host reads it (forwardFiles), each time the host
 * serves the forward again.
 */
export interface ContainerSpec<S extends Type<unknown>> {
  /** The schema of the container config's provider settings: validate (kind container) refuses settings it doesn't match, at /provider. */
  settings?: S;
  /**
   * Checks the schema can't express; throw to refuse the config. A
   * ConfigError says which field is wrong and why; anything else thrown is
   * reported only as invalid.
   */
  validate?: (config: ContainerConfig<Infer<S>>) => void | Promise<void>;
  /** Its doctor check runs each of its bindings' version probes in the binding's container (manifest probe). */
  probe?: boolean;
  plan: (
    r: ContainerPlanRequest<Infer<S>>,
    ctx: ContainerContext,
  ) => ContainerPlan | Promise<ContainerPlan>;
  create: (
    r: { plan: ContainerPlan; labels: Record<string, string> },
    ctx: ContainerContext,
  ) => ContainerCreated | Promise<ContainerCreated>;
  signal: (
    ref: ContainerRef,
    signal: string,
    ctx: ContainerContext,
  ) => void | Promise<void>;
  /** Stops a container within graceMs, then kills it; an exited one is no error. */
  stop: (
    ref: ContainerRef,
    graceMs: number,
    ctx: ContainerContext,
  ) => void | Promise<void>;
  inspect: (
    ref: ContainerRef,
    ctx: ContainerContext,
  ) => ContainerStatus | Promise<ContainerStatus>;
  list: (
    owner: ResourceOwner,
    ctx: ContainerContext,
  ) => ContainerStatus[] | Promise<ContainerStatus[]>;
  remove: (ref: ContainerRef, ctx: ContainerContext) => void | Promise<void>;
  /** The address the host serves the toolbelt on for a binding's config, or "" when its containers reach the socket. */
  forward?: (
    config: ContainerConfig<Infer<S>>,
    ctx: ContainerContext,
  ) => string | Promise<string>;
  /** Where an execution runs, before anything is acquired for it; prefer is where the Work last ran. */
  place?: (
    r: {
      owner: ResourceOwner;
      config: ContainerConfig<Infer<S>>;
      prefer: string;
    },
    ctx: ContainerContext,
  ) => Placement | Promise<Placement>;
  siteRun?: (
    placement: string,
    command: SiteRun,
    ctx: ContainerContext,
  ) => SiteOutcome | Promise<SiteOutcome>;
  storeRun?: (
    placement: string,
    command: StoreRun,
    ctx: ContainerContext,
  ) => StoreOutcome | Promise<StoreOutcome>;
  /** Brings back what an exited container wrote; collecting again changes nothing, and one with nothing to collect is no error. */
  collect?: (ref: ContainerRef, ctx: ContainerContext) => void | Promise<void>;
  /**
   * Gives a recovered run whose wrapper is gone a new one
   * (extension.ContainerReattacher). The new wrapper relays what the run
   * writes from the reattach on; one that writes everything the run has
   * written since its start first answers replays: true, and executors
   * then start their copy of the output afresh.
   */
  reattach?: (
    ref: ContainerRef,
    at: ContainerReattach,
    ctx: ContainerContext,
  ) => ContainerCreated | Promise<ContainerCreated>;
  /**
   * Puts the forward's material where the running container's client reads
   * it, replacing what was there, before it returns: the files beside the
   * run's toolbelt path (forwardFiles) and the token at its token file.
   * Called once the container is created and on each recovery that adopts
   * or reattaches it. Never in argv, env or the container's record.
   */
  deliverForward?: (
    ref: ContainerRef,
    material: ForwardMaterial,
    ctx: ContainerContext,
  ) => void | Promise<void>;
}

interface ContainerHandler {
  validate: (config: unknown) => Promise<void>;
  serve: (
    method: string,
    raw: unknown,
    ctx: ContainerContext,
  ) => Promise<unknown>;
}

export type MigrateFn = (
  from: number,
  to: number,
  ctx: Context,
) => void | Promise<void>;

export interface Options {
  /** The extension's own version (required). */
  version: string;
  /** The display name operators read (default: the name). */
  title?: string;
  summary?: string;
  /** The package's command (default ["<name>-extension"]). */
  command?: string[];
  /** Host services beyond the extension's own surfaces it uses. */
  permissions?: string[];
  /** The layout version of the extension's own KV namespaces. */
  kvVersion?: number;
  /** A directory of playbooks, relative to the package's manifest, the host offers agents. */
  playbooks?: string;
}

type Kind = "handler" | "wait" | "emit";

interface Op {
  kind: Kind;
  run: (data: unknown, ctx: CallContext) => Promise<unknown>;
}

/** A registered source, with the handlers of its type. */
interface Registered {
  spec: SourceSpec<unknown>;
  type: IngressHandlers;
}

interface IngressHandlers {
  push?: (
    s: SourceSpec<unknown>,
    d: PushDelivery,
    ctx: Context,
  ) => PushResult | Promise<PushResult>;
  reconcile?: (
    s: SourceSpec<unknown>,
    scan: Scan,
    ctx: Context,
  ) => Snapshot | Promise<Snapshot>;
  webhook?: (
    s: SourceSpec<unknown>,
    r: WebhookRequest,
    ctx: WebhookContext,
  ) => WebhookResponse | Promise<WebhookResponse>;
  addresses?: (
    s: SourceSpec<unknown>,
    ctx: Context,
  ) => SourceAddress[] | Promise<SourceAddress[]>;
  reveal?: (
    s: SourceSpec<unknown>,
    name: string,
    ctx: Context,
  ) => string | Promise<string>;
}

interface EntryType {
  /** Throws ConfigError (or a bare refusal) for a config it refuses. */
  validate: (config: unknown) => Promise<void>;
  /** An ingress type returns the sources its entries register. */
  configure: (entries: ConfigEntry[], ctx: Context) => Promise<Registered[]>;
  /** An ingress type's namespaces for an entry, when it says them. */
  namespaces?: (entry: ConfigEntry) => string[];
  /** Lists a field's choices for an entry, undefined for a field it can't. */
  choices: (
    entry: ConfigEntry,
    field: string,
    ctx: Context,
  ) => Promise<ChoiceListResult | undefined>;
}

interface RouteHandler {
  validate: (config: unknown) => Promise<void>;
  match: (input: RouteInput, ctx: Context) => Promise<RouteDecision>;
  samples: (p: RouteSamplesParams, ctx: Context) => Promise<RouteSample[]>;
}

/** Decodes config through schema, reporting what it refuses at each field. */
async function validateConfig(
  schema: Type<unknown>,
  config: unknown,
  extra?: (config: never) => void | Promise<void>,
): Promise<void> {
  const c = config ?? {};
  if (!matches(schema, c)) {
    const diagnostics = diagnose(schema, c);
    if (diagnostics.length > 0) throw new ConfigError(diagnostics);
    throw new ProtocolError(Code.Invalid, "invalid extension config");
  }
  try {
    await extra?.(c as never);
  } catch (err) {
    if (err instanceof ConfigError) throw err;
    throw new ProtocolError(Code.Invalid, "invalid extension config");
  }
}

/** Starts an extension named name whose manifest its registrations fill in. */
export function extension(name: string, o: Options): Extension {
  return new Extension(name, o);
}

export class Extension {
  readonly manifest: Manifest;
  readonly #operations = new Map<string, Op>();
  readonly #checks = new Map<string, CheckFn>();
  readonly #tasks = new Map<string, TaskFn>();
  readonly #entryTypes = new Map<string, EntryType>();
  /** The connection type an entry of each type needs, if any. */
  readonly #entryConnections = new Map<string, string | undefined>();
  readonly #routes = new Map<string, RouteHandler>();
  readonly #triggers = new Map<string, (inputs: Event[]) => number>();
  readonly #secrets = new Map<string, SecretSchemeSpec>();
  readonly #verifiers = new Map<string, VerifierHandler>();
  readonly #containers = new Map<string, ContainerHandler>();
  readonly #resources = new Map<string, ResourceHandler>();
  readonly #sandboxes = new Map<string, SandboxHandler>();
  readonly #tunnels = new Map<string, TunnelHandler>();
  readonly #backups = new Map<string, BackupHandler>();
  readonly #executors = new Map<string, ExecutorHandler>();
  readonly #probes = new Map<string, ProbeHandler>();
  #signIns: SignInSpec | undefined;
  #actions: ActionsHandler | undefined;
  #annotate: AnnotateFn | undefined;
  #exporter: ExporterSpec | undefined;
  #metrics: MetricsFn | undefined;
  #traces: TracesFn | undefined;
  #sink: SinkFn | undefined;
  #runEnvironment: RunEnvironmentFn | undefined;
  #access: ((config: unknown) => void | Promise<void>) | undefined;
  #configCandidate: ConfigCandidateFn | undefined;
  #setup: SetupSpec | undefined;
  readonly #recurrences = new Map<string, RecurrenceFn>();
  readonly #targets = new Map<string, TargetFn>();
  #filter: DependencyFilterFn | undefined;
  #gate: OperationGateFn | undefined;
  #startGate: StartGateFn | undefined;
  #segmentEnd: SegmentEndFn | undefined;
  #workErased: WorkErasedFn | undefined;
  #render: RenderFn | undefined;
  #describe: DescribeFn | undefined;
  #migrate: MigrateFn | undefined;
  #certification: CertificationFile | undefined;

  constructor(name: string, o: Options) {
    // In the Go manifest's field order, so the written file reads the same.
    this.manifest = {
      protocol: [...ProtocolVersions],
      name,
      version: o.version,
      ...(o.title === undefined ? {} : { title: o.title }),
      ...(o.summary === undefined ? {} : { summary: o.summary }),
      command: o.command ?? [`${name}-extension`],
      ...(o.kvVersion ? { kv_version: o.kvVersion } : {}),
      ...(o.permissions?.length ? { permissions: [...o.permissions] } : {}),
      provides: o.playbooks ? { playbooks: o.playbooks } : {},
    };
  }

  /** Registers a request/response toolbelt operation and declares it. */
  operation<S extends Type<unknown>, Out>(
    name: string,
    spec: OperationSpec<S, Out>,
  ): this {
    if (spec.readOnly && spec.serves === undefined)
      throw new Error(
        `sdk: operation ${name}: only an operation that serves a capability is read-only`,
      );
    const output = spec.output ?? `${name}.v1`;
    return this.#operation(
      name,
      "handler",
      spec,
      async (input, ctx) => ({
        schema: output,
        data: (await spec.handler(input as Infer<S>, ctx)) ?? null,
      }),
      {
        ...(spec.serves === undefined ? {} : { serves: spec.serves }),
        ...(spec.readOnly ? { read_only: true } : {}),
      },
    );
  }

  /**
   * Registers an operation that suspends the calling Work until an Event
   * (or a time) comes, and declares it with kind wait: "wait until this
   * ticket is resolved". A call that needn't wait may be answered instead.
   */
  wait<S extends Type<unknown>>(name: string, spec: WaitSpec<S>): this {
    const output = spec.output ?? `${name}.v1`;
    return this.#operation(name, "wait", spec, async (input, ctx) => {
      const plan = await spec.handler(input as Infer<S>, ctx);
      if ("answered" in plan)
        return {
          wait: {},
          answered: true,
          output: { schema: output, data: plan.output ?? null },
        };
      return {
        wait: plan.wait,
        ...(plan.dependencies?.length
          ? { dependencies: plan.dependencies }
          : {}),
        output: { schema: output, data: plan.output ?? null },
      };
    });
  }

  /**
   * Registers an operation that emits one Event of a family the extension
   * declares, and declares it with kind emit (and commit, when spec.commit).
   */
  emit<S extends Type<unknown>>(name: string, spec: EmitSpec<S>): this {
    const output = spec.output ?? `${name}.v1`;
    return this.#operation(
      name,
      "emit",
      spec,
      async (input, ctx) => {
        const plan = await spec.handler(input as Infer<S>, ctx);
        if (plan.commit !== undefined && !spec.commit)
          throw new Error(
            `sdk: operation ${name} returned a commit but is not declared with commit: true`,
          );
        return {
          plan: {
            event: plan.event,
            ...(plan.cause ? { cause: plan.cause } : {}),
            ...(plan.once ? { once: plan.once } : {}),
          },
          commit:
            plan.commit === undefined
              ? undefined
              : (emitted: Emitted) => {
                  const c = plan.commit!(emitted);
                  return {
                    ...(c.records?.length
                      ? {
                          records: c.records.map((r) => ({
                            namespace: r.namespace,
                            key: r.key,
                            value: base64(toBytes(r.value)),
                          })),
                        }
                      : {}),
                    output: { schema: output, data: c.output ?? null },
                  };
                },
        };
      },
      spec.commit ? { commit: true } : {},
    );
  }

  #operation<S extends Type<unknown>>(
    name: string,
    kind: Kind,
    spec: OperationDoc<S>,
    run: (input: unknown, ctx: CallContext) => Promise<unknown>,
    extra: Partial<OperationDecl> = {},
  ): this {
    if (this.#operations.has(name))
      throw new Error(`sdk: operation ${name} is registered twice`);
    const input = spec.input;
    this.#operations.set(name, {
      kind,
      run: async (data, ctx) => {
        // Refused before the handler runs, so it only ever sees what its type says.
        if (!matches(input, data))
          throw new OperationError(
            "bad_request",
            `${name}: ${check(input, data)}`,
          );
        return run(data, ctx);
      },
    });
    // In the Go declaration's field order, so the written manifest reads the same.
    const decl: OperationDecl = {
      name,
      kind,
      ...(extra.commit ? { commit: true } : {}),
      ...(spec.summary === undefined ? {} : { summary: spec.summary }),
      ...(spec.guidance === undefined ? {} : { guidance: spec.guidance }),
      input: json(input),
      ...(spec.wants === undefined ? {} : { wants: spec.wants }),
      ...(extra.serves === undefined ? {} : { serves: extra.serves }),
      ...(extra.read_only ? { read_only: true } : {}),
      ...(spec.answers === undefined ? {} : { answers: spec.answers }),
    };
    (this.manifest.provides.operations ??= []).push(decl);
    return this;
  }

  /** Declares a scope entry type: an "extensions" entry in a scope's config. */
  entryType<S extends Type<unknown>>(
    type: string,
    spec: EntryTypeSpec<S>,
  ): this {
    this.#entryConnections.set(type, spec.connection);
    return this.#entryType(
      type,
      spec.config,
      spec.validate,
      async (entries, ctx) => {
        await spec.configure?.(entries, ctx);
        return [];
      },
      spec.choices,
    );
  }

  /**
   * Declares a scope entry type whose entries own event sources, with the
   * families they observe. Each configuration generation, sources names
   * the sources the entries register; the host then reconciles each every
   * intervalSeconds through reconcile, pushes deliveries to it through
   * push, and sends requests on its webhook path (/<source name>) to
   * webhook. addresses says where a person should point the service.
   */
  ingressType<S extends Type<unknown>, D>(
    type: string,
    spec: IngressTypeSpec<S, D>,
  ): this {
    const name = this.manifest.name;
    if (spec.addresses !== undefined && spec.webhook === undefined)
      throw new Error(`sdk: ${type}: addresses needs webhook`);
    this.#entryConnections.set(type, spec.connection);
    const families = spec.families.map((f) => ({
      type: f.type,
      re_derivable: f.re_derivable,
      ...(f.loss ? { loss: f.loss } : {}),
    }));
    const handlers = spec as unknown as IngressHandlers;
    this.#entryType(
      type,
      spec.config,
      spec.validate,
      async (entries, ctx) => {
        const sources = await spec.sources(entries, ctx);
        return sources.map((s) => {
          if (!inNamespace(name, s.name))
            throw new ProtocolError(
              Code.Invalid,
              `source ${s.name} must be named ${name} or begin with ${name}/`,
            );
          if (!inNamespace(name, s.namespace))
            throw new ProtocolError(
              Code.Invalid,
              `source ${s.name}: namespace ${s.namespace} must be ${name} or begin with ${name}/`,
            );
          for (const field of [
            "intervalSeconds",
            "pollIntervalSeconds",
          ] as const)
            if (s[field] !== undefined && !(s[field] >= 1))
              throw new ProtocolError(
                Code.Invalid,
                `source ${s.name}: ${field} must be at least one`,
              );
          const webhook = spec.webhook !== undefined && s.webhook !== false;
          if (webhook && !s.name.startsWith(`${name}/`))
            throw new ProtocolError(
              Code.Invalid,
              `source ${s.name}: a source with a webhook must be named ${name}/<more>, so its path is under /${name}/`,
            );
          return {
            spec: { ...s, webhook } as SourceSpec<unknown>,
            type: handlers,
            decl: {
              name: s.name,
              source: { namespace: s.namespace, scope_id: s.scopeId },
              interval_seconds: Math.floor(s.intervalSeconds ?? 0),
              ...(s.pollIntervalSeconds !== undefined
                ? { poll_interval_seconds: Math.floor(s.pollIntervalSeconds) }
                : {}),
              families,
            },
          };
        });
      },
      spec.choices,
      true,
      spec.namespaces,
    );
    const provides = this.manifest.provides;
    // A family two ingress types share is declared once.
    for (const f of spec.families)
      if (!provides.families?.some((x) => x.type === f.type))
        (provides.families ??= []).push(f);
    if (spec.webhook !== undefined) {
      provides.webhooks = true;
      if (spec.webhookMaxBytes !== undefined)
        provides.webhook_max_bytes = Math.max(
          provides.webhook_max_bytes ?? 0,
          Math.floor(spec.webhookMaxBytes),
        );
      if (spec.addresses !== undefined) provides.addresses = true;
    }
    return this;
  }

  #entryType<S extends Type<unknown>>(
    type: string,
    config: S,
    validate: ((config: Infer<S>) => void | Promise<void>) | undefined,
    configure: (
      entries: EntryOf<Infer<S>>[],
      ctx: Context,
    ) => Promise<(Registered & { decl?: SourceDecl })[]>,
    choices: Record<string, ChoicesFn<Infer<S>>> = {},
    ingress = false,
    namespaces?: (entry: EntryOf<Infer<S>>) => string[],
  ): this {
    if (this.#entryTypes.has(type))
      throw new Error(`sdk: entry type ${type} is registered twice`);
    const decode = (e: ConfigEntry): EntryOf<Infer<S>> => {
      // An absent config is an empty one, as Go reads it.
      const c = e.config ?? {};
      if (!matches(config, c))
        throw new ProtocolError(
          Code.Invalid,
          `${type} entry in scope ${e.scope_id}: ${check(config, c)}`,
        );
      return {
        scopeId: e.scope_id,
        name: e.name ?? "",
        config: c,
        secrets: e.secrets ?? [],
        ...(e.connection ? { connection: e.connection } : {}),
      };
    };
    this.#entryTypes.set(type, {
      validate: (c) => validateConfig(config, c, validate as never),
      // Decoded even with no hook, so a bad config fails configure rather than passing silently.
      configure: (entries, ctx) =>
        configure(entries.filter((e) => e.type === type).map(decode), ctx),
      ...(namespaces ? { namespaces: (e) => namespaces(decode(e)) } : {}),
      choices: async (entry, field, ctx) =>
        Object.hasOwn(choices, field)
          ? choices[field]!(decode(entry), ctx)
          : undefined,
    });
    const fields = Object.keys(choices);
    const connection = this.#entryConnections.get(type);
    (this.manifest.provides.extensions ??= []).push({
      type,
      ...(connection === undefined ? {} : { connection }),
      ...(ingress ? { ingress: true } : {}),
      ...(namespaces ? { sources: true } : {}),
      ...(fields.length > 0 ? { choices: fields } : {}),
    });
    return this;
  }

  /**
   * Registers a route handler and declares it: what an Event does (open
   * Work, reach the Work it already has, or nothing). A spec with samples
   * is declared as offering them, so route traces and the routes.decisions
   * certification apply; one with config has its routes' config checked.
   */
  route<S extends Type<unknown> = Type<Record<string, unknown>>>(
    handler: string,
    spec: RouteSpec<S>,
  ): this {
    if (this.#routes.has(handler))
      throw new Error(`sdk: route handler ${handler} is registered twice`);
    const schema = spec.config;
    const decode = (p: { data?: unknown }): Infer<S> => {
      const c = p.data ?? {};
      if (schema !== undefined && !matches(schema, c))
        throw new ProtocolError(
          Code.Invalid,
          `route config: ${check(schema, c)}`,
        );
      return c as Infer<S>;
    };
    this.#routes.set(handler, {
      validate: async (c) => {
        if (schema !== undefined) await validateConfig(schema, c);
      },
      match: async (input, ctx) =>
        spec.match({ ...input, config: decode(input.route.config) }, ctx),
      samples: async (p, ctx) =>
        spec.samples === undefined
          ? []
          : spec.samples(
              {
                scope: p.scope,
                route: p.route,
                now: p.now,
                config: decode(p.route.config),
              },
              ctx,
            ),
    });
    (this.manifest.provides.routes ??= []).push({
      handler,
      ...(schema === undefined ? {} : { config: true }),
      ...(spec.samples === undefined ? {} : { samples: true }),
    });
    return this;
  }

  /** Declares a kind of Work the extension's routes create, with its lifecycle. */
  workKind(kind: string, spec: WorkKindSpec = {}): this {
    if (spec.trigger !== undefined) this.#triggers.set(kind, spec.trigger);
    (this.manifest.provides.work_kinds ??= []).push({
      kind,
      ...(spec.standing ? { standing: true } : {}),
      ...(spec.trigger ? { trigger: true } : {}),
      ...(spec.timed ? { timed: true } : {}),
      ...(spec.runOnce ? { run_once: true } : {}),
    });
    return this;
  }

  /**
   * Registers a secret reference scheme and declares it (manifest
   * secret_schemes): config may then name a secret as
   * "<scheme>:<reference>", and the host asks serve for its value only
   * when the slot's authorised consumer needs it. A spec with store and
   * delete declares the scheme writable, so the daemon's secret store can
   * write to it (settings.secret_store).
   */
  secretScheme(scheme: string, spec: SecretSchemeSpec): this {
    if (this.#secrets.has(scheme))
      throw new Error(`sdk: secret scheme ${scheme} is registered twice`);
    const writable = spec.store !== undefined;
    if (writable !== (spec.delete !== undefined))
      throw new Error(
        `sdk: secret scheme ${scheme} needs both store and delete to be writable`,
      );
    this.#secrets.set(scheme, spec);
    (this.manifest.provides.secret_schemes ??= []).push({
      scheme,
      ...(spec.summary === undefined ? {} : { summary: spec.summary }),
      ...(writable ? { writable: true } : {}),
      ...(writable && spec.storeConfig ? { store_config: true } : {}),
    });
    return this;
  }

  /**
   * Registers a credential verifier type and declares it (manifest
   * verifiers): an admin may then trust an issuer of the type, whose
   * config validate (kind verifier) checks against spec.config and
   * spec.validate, and the host asks verify, through credential.verify,
   * about each bearer credential it didn't issue itself.
   */
  verifier<S extends Type<unknown> = Type<Record<string, unknown>>>(
    type: string,
    spec: VerifierSpec<S>,
  ): this {
    if (this.#verifiers.has(type))
      throw new Error(`sdk: verifier type ${type} is registered twice`);
    const schema = spec.config;
    this.#verifiers.set(type, {
      validate: async (c) => {
        if (schema === undefined) {
          try {
            await spec.validate?.((c ?? {}) as Infer<S>);
          } catch (err) {
            if (err instanceof ConfigError) throw err;
            throw new ProtocolError(Code.Invalid, "invalid extension config");
          }
          return;
        }
        await validateConfig(schema, c, spec.validate as never);
      },
      verify: async (p, ctx) => {
        const config = p.config.data ?? {};
        // A stored issuer config passed validate; one that no longer
        // matches (a package upgrade changed the schema) verifies nothing.
        if (schema !== undefined && !matches(schema, config))
          throw new CredentialRefusal();
        let got: VerifiedCredential;
        try {
          got = await spec.verify(
            {
              type: p.type,
              issuer: p.issuer,
              config: config as Infer<S>,
              token: p.token,
            },
            ctx,
          );
        } catch (err) {
          // Neither the credential nor the verifier's reason crosses: the
          // host answers 401 whatever it was.
          if (err instanceof CredentialRefusal)
            throw new ProtocolError(Code.Unauthorized, "credential refused");
          throw new ProtocolError(Code.Internal, "credential verifier failed");
        }
        const at = got?.expiresAt;
        if (!(at instanceof Date) || Number.isNaN(at.getTime()))
          throw new ProtocolError(
            Code.Internal,
            "credential verifier answered without a valid expiresAt",
          );
        return {
          subject: got.subject,
          ...(got.name ? { name: got.name } : {}),
          ...(got.groups && got.groups.length > 0
            ? { groups: [...got.groups] }
            : {}),
          expires_at: at.toISOString(),
        };
      },
    });
    (this.manifest.provides.verifiers ??= []).push({
      type,
      ...(spec.fields && spec.fields.length > 0 ? { fields: spec.fields } : {}),
    });
    return this;
  }

  /**
   * Registers a container provider type and declares it (manifest
   * containers), with forward, place, collect, reattach and
   * deliverForward as the spec
   * gives them: a binding's container config may then name the type, the
   * host checks it through validate (kind container) against
   * spec.settings and spec.validate, and binds it to each attempt through
   * container_provider.*.
   */
  containerProvider<S extends Type<unknown> = Type<Record<string, unknown>>>(
    type: string,
    spec: ContainerSpec<S>,
  ): this {
    if (this.#containers.has(type))
      throw new Error(
        `sdk: container provider type ${type} is registered twice`,
      );
    if (spec.deliverForward !== undefined && spec.forward === undefined)
      throw new Error(
        `sdk: container provider type ${type} delivers a forward but has no forward`,
      );
    if ((spec.place === undefined) !== (spec.siteRun === undefined))
      throw new Error(
        `sdk: container provider type ${type} needs both place and siteRun to place launches`,
      );
    if (spec.storeRun !== undefined && spec.place === undefined)
      throw new Error(
        `sdk: container provider type ${type} keeps a store but places no launches`,
      );
    this.#containers.set(type, containerHandler(spec));
    (this.manifest.provides.containers ??= []).push({
      type,
      ...(spec.forward ? { forward: true } : {}),
      ...(spec.probe ? { probe: true } : {}),
      ...(spec.place ? { place: true } : {}),
      ...(spec.storeRun ? { store: true } : {}),
      ...(spec.collect ? { collect: true } : {}),
      ...(spec.reattach ? { reattach: true } : {}),
      ...(spec.deliverForward ? { deliver_forward: true } : {}),
    });
    return this;
  }

  /**
   * Registers a resource provider type and declares it (manifest
   * resources), with mode_default, sandbox, sweep, unsaved, refresh and
   * sites as the spec gives them: a binding's resource config may then name the
   * type, the host checks it through validate (kind resource, and the
   * resource_mode, resource_sandbox and resource_site checks) and binds it
   * to each attempt through provider.*. With instances it declares accesses,
   * and a binding may grant its runs what they reach, to be made when one asks.
   */
  resourceProvider<S extends Type<unknown> = Type<Record<string, unknown>>>(
    type: string,
    spec: ResourceProviderSpec<S>,
  ): this {
    if (this.#resources.has(type))
      throw new Error(
        `sdk: resource provider type ${type} is registered twice`,
      );
    const h = resourceHandler(type, spec, params);
    this.#resources.set(type, h);
    (this.manifest.provides.resources ??= []).push({ type, ...h.decl });
    return this;
  }

  /**
   * Registers a process sandbox provider type and declares it (manifest
   * sandboxes): a binding's sandbox config may then name the type, the
   * host checks it through validate (kind sandbox) against spec.config and
   * spec.validate, and binds it to each attempt through
   * sandbox_provider.plan and adopt.
   */
  sandboxProvider<S extends Type<unknown> = Type<Record<string, unknown>>>(
    type: string,
    spec: SandboxProviderSpec<S>,
  ): this {
    if (this.#sandboxes.has(type))
      throw new Error(`sdk: sandbox provider type ${type} is registered twice`);
    this.#sandboxes.set(type, sandboxHandler(type, spec, params));
    (this.manifest.provides.sandboxes ??= []).push({ type });
    return this;
  }

  /**
   * Registers a tunnel provider type and declares it (manifest tunnels):
   * settings.webhooks.tunnel may then name the type, its config checked
   * through validate (kind tunnel) against spec.config and spec.validate,
   * and the host runs it through tunnel.run for as long as it wants the
   * tunnel.
   */
  tunnelProvider<S extends Type<unknown> = Type<Record<string, unknown>>>(
    type: string,
    spec: TunnelProviderSpec<S>,
  ): this {
    if (this.#tunnels.has(type))
      throw new Error(`sdk: tunnel provider type ${type} is registered twice`);
    this.#tunnels.set(type, tunnelHandler(type, spec, params));
    (this.manifest.provides.tunnels ??= []).push({
      type,
      ...(spec.fields && spec.fields.length > 0 ? { fields: spec.fields } : {}),
    });
    return this;
  }

  /**
   * Registers a backup destination type and declares it (manifest
   * backup_destinations): settings.backup.destinations may then name the
   * type, whose config validate (kind backup_destination) checks against
   * spec.config and spec.validate, and the host stores bundles with it
   * through backup_destination.*. With spec.stored and spec.delete it is
   * declared prunable (manifest prune).
   */
  backupDestination<S extends Type<unknown> = Type<Record<string, unknown>>>(
    type: string,
    spec: BackupDestinationSpec<S>,
  ): this {
    if (this.#backups.has(type))
      throw new Error(
        `sdk: backup destination type ${type} is registered twice`,
      );
    const prune = spec.stored !== undefined;
    if (prune !== (spec.delete !== undefined))
      throw new Error(
        `sdk: backup destination type ${type} needs both stored and delete to prune`,
      );
    this.#backups.set(type, backupHandler(spec, validateConfig));
    (this.manifest.provides.backup_destinations ??= []).push({
      type,
      ...(spec.fields && spec.fields.length > 0 ? { fields: spec.fields } : {}),
      ...(prune ? { prune: true } : {}),
    });
    return this;
  }

  /**
   * Registers an executor and declares it (manifest executors), with the
   * capabilities spec.capabilities names and the controls (stop, forget,
   * sweep, live, attach, container_attach, interactive_launch,
   * continuity) and
   * answers (resource_mode, playbook, version_probe, launch_needs,
   * folder_config) its
   * handlers give: a binding may then name it, its config checked through
   * validate (kind executor) against spec.config and spec.validate, and
   * the host runs, recovers, resumes, observes and drives its attempts
   * through executor.*. A capability whose handler is missing is refused
   * here, as the host would refuse the binding.
   */
  executor<S extends Type<unknown> = Type<Record<string, unknown>>>(
    name: string,
    spec: ExecutorSpec<S>,
  ): this {
    if (this.#executors.has(name))
      throw new Error(`sdk: executor ${name} is registered twice`);
    const h = executorHandler(name, spec, validateConfig);
    const names = (x: ExecutorHandler) => [
      x.decl.name,
      ...(x.decl.launch_names ?? []),
    ];
    for (const other of this.#executors.values())
      for (const n of names(h))
        if (names(other).includes(n))
          throw new Error(
            `sdk: executor ${name}: ${n} repeats an executor name or launch name`,
          );
    this.#executors.set(name, h);
    (this.manifest.provides.executors ??= []).push(h.decl);
    return this;
  }

  /**
   * Registers the extension's actions, requests and panels on scopes and
   * Work and declares them (manifest actions, panels, secret_actions,
   * entry_named): list offers actions on a target, act authorises one
   * invocation as the Event the host accepts under core.action, requests
   * reports what a person is asked to decide, and panels shows documents
   * whose buttons name the listed actions. list and act come together;
   * panels may stand alone, without buttons.
   */
  actions(spec: ActionsSpec): this {
    if (this.#actions !== undefined)
      throw new Error("sdk: actions are registered twice");
    if ((spec.list === undefined) !== (spec.act === undefined))
      throw new Error("sdk: actions need both list and act");
    if (spec.list === undefined && spec.panels === undefined)
      throw new Error("sdk: actions need list and act, or panels");
    if (spec.requests !== undefined && spec.list === undefined)
      throw new Error("sdk: requests need the actions that answer them");
    if (spec.secretActions && spec.list === undefined)
      throw new Error("sdk: secretActions needs actions");
    this.#actions = actionsHandler(spec);
    const provides = this.manifest.provides;
    if (spec.list !== undefined) provides.actions = true;
    if (spec.secretActions) provides.secret_actions = true;
    if (spec.panels !== undefined) provides.panels = true;
    if (spec.entryNamed) provides.entry_named = true;
    return this;
  }

  /** Registers the extension's Work annotations, name/value lines on each Work's view, and declares them (manifest annotate). */
  annotate(fn: AnnotateFn): this {
    if (this.#annotate !== undefined)
      throw new Error("sdk: annotate is registered twice");
    this.#annotate = fn;
    this.manifest.provides.annotate = true;
    return this;
  }

  /**
   * Registers the extension's telemetry exporter and declares it (manifest
   * exporters): the host sends it batches of its lifecycle records through
   * telemetry.export, and shutdown when it shuts the extension down.
   */
  exporter(spec: ExporterSpec): this {
    if (this.#exporter !== undefined)
      throw new Error("sdk: an exporter is registered twice");
    this.#exporter = spec;
    this.manifest.provides.exporters = true;
    return this;
  }

  /**
   * Registers what receives each collection of the host's meter, and asks
   * for the permission that sends it (telemetry.metrics).
   */
  metrics(fn: MetricsFn): this {
    if (this.#metrics !== undefined)
      throw new Error("sdk: metrics are registered twice");
    this.#metrics = fn;
    this.#permit("telemetry.metrics");
    return this;
  }

  /**
   * Registers what receives each batch of the host's finished spans, and
   * asks for the permission that sends them (telemetry.traces).
   */
  traces(fn: TracesFn): this {
    if (this.#traces !== undefined)
      throw new Error("sdk: traces are registered twice");
    this.#traces = fn;
    this.#permit("telemetry.traces");
    return this;
  }

  /**
   * Registers the extension's telemetry sink, and asks for the permission
   * that sends it every named telemetry event the host records
   * (telemetry.sink). Capturing one is host.capture, under the
   * telemetry.capture permission, which Options.permissions asks for.
   */
  sink(fn: SinkFn): this {
    if (this.#sink !== undefined)
      throw new Error("sdk: a sink is registered twice");
    this.#sink = fn;
    this.#permit("telemetry.sink");
    return this;
  }

  /**
   * Declares that the extension holds a binding's runs to the binding's
   * access config for it (manifest access), which its operations find as
   * the call's authority.access and its run environment as access. It is
   * then all the binding has of what the extension reaches, and the host
   * gives it as the config is at each call. validate throws for a config
   * that is wrong, as an entry type's does.
   */
  access(
    validate: (config: unknown) => void | Promise<void>,
    fields: FieldDecl[] = [],
  ): this {
    if (this.#access !== undefined)
      throw new Error("sdk: access is registered twice");
    this.#access = validate;
    this.manifest.provides.access = fields.length > 0 ? { fields } : {};
    return this;
  }

  /**
   * Registers the extension's run environment and declares it (manifest
   * run_environment): the host asks it for a layer of environment
   * variables and files for each run of a Work in a scope that uses the
   * extension, through run.environment.
   */
  runEnvironment(fn: RunEnvironmentFn): this {
    if (this.#runEnvironment !== undefined)
      throw new Error("sdk: a run environment is registered twice");
    this.#runEnvironment = fn;
    this.manifest.provides.run_environment = true;
    return this;
  }

  /**
   * Registers what the extension's Work proposes for the operator to
   * review and apply, and declares it (manifest config_candidate): the
   * host asks fn about a Work of a kind the extension owns through
   * config.candidate. It asks for the config.read permission, without
   * which the extension has no handles to propose and the host never asks,
   * and which serves the host's config service (host.configBase,
   * configEdit, configValidate and configTrace). edits says some of the
   * changes hold several edits (manifest candidate_edits), so a host too
   * old to draw them all refuses the package; without it such a candidate
   * is refused, as the host refuses it.
   */
  configCandidate(fn: ConfigCandidateFn, o: { edits?: boolean } = {}): this {
    if (this.#configCandidate !== undefined)
      throw new Error("sdk: a config candidate is registered twice");
    this.#configCandidate = fn;
    this.manifest.provides.config_candidate = true;
    if (o.edits) this.manifest.provides.candidate_edits = true;
    this.#permit("config.read");
    return this;
  }

  /**
   * Registers the extension's `open-conduit init <type>` flow and declares
   * it (manifest setup): the host runs it through setup.run, and answers
   * the setup.* callbacks its SetupHost makes while it lasts. A package
   * declares at most one.
   */
  setup(spec: SetupSpec): this {
    if (this.#setup !== undefined)
      throw new Error("sdk: a setup flow is registered twice");
    this.#setup = spec;
    this.manifest.provides.setup = {
      type: spec.type,
      summary: spec.summary,
      ...(spec.usage ? { usage: spec.usage } : {}),
      ...(spec.flags?.length ? { flags: spec.flags } : {}),
      ...(spec.firstRun ? { first_run: true } : {}),
      ...(spec.trial ? { trial: true } : {}),
    };
    return this;
  }

  /**
   * Registers a calendar recurrence kind and declares it (manifest
   * recurrences): host.armTimer arms a timer of the kind, and each time it
   * fires the host asks fn for the occurrence and the next timer
   * (recurrence.next), inside the transaction that fires it. fn is
   * synchronous and gets no host (see RecurrenceFn).
   */
  recurrence(kind: string, fn: RecurrenceFn): this {
    if (this.#recurrences.has(kind))
      throw new Error(`sdk: recurrence ${kind} is registered twice`);
    this.#recurrences.set(kind, fn);
    (this.manifest.provides.recurrences ??= []).push(kind);
    return this;
  }

  /**
   * Registers the filter of the extension's wait operations' dependencies
   * and declares it (manifest dependency_filter; it needs a wait
   * operation): the host asks fn whether an Event on a dependency matches
   * the filter the wait put on it (dependency.filter), inside its
   * transaction. fn is synchronous and gets no host.
   */
  dependencyFilter(fn: DependencyFilterFn): this {
    if (this.#filter !== undefined)
      throw new Error("sdk: a dependency filter is registered twice");
    this.#filter = fn;
    this.manifest.provides.dependency_filter = true;
    return this;
  }

  /**
   * Registers the extension's gate on other extensions' operations and
   * declares it (manifest operation_gate), asking for the operation.gate
   * permission, which the operator consents to at install and without
   * which the host never asks: the host asks fn about every toolbelt call
   * to another extension's operation in the extension's scopes
   * (operation.gate), and it may let the call through, park the caller or
   * refuse it.
   */
  operationGate(fn: OperationGateFn): this {
    if (this.#gate !== undefined)
      throw new Error("sdk: an operation gate is registered twice");
    this.#gate = fn;
    this.manifest.provides.operation_gate = true;
    this.#permit("operation.gate");
    return this;
  }

  /**
   * Registers the extension's start gate and declares it (manifest
   * start_gate), asking for the work.start_gate permission, which the
   * operator consents to at install and without which the host never
   * asks: the host asks fn before the first attempt of any Work in the
   * extension's scopes starts (work.admit), and it may hold the Work until
   * host.settleHold admits or cancels it.
   */
  startGate(fn: StartGateFn): this {
    if (this.#startGate !== undefined)
      throw new Error("sdk: a start gate is registered twice");
    this.#startGate = fn;
    this.manifest.provides.start_gate = true;
    this.#permit("work.start_gate");
    return this;
  }

  /**
   * Registers the resolver of a wait target kind ("job" for a
   * `job:<name>` condition another extension's wait operation names) and
   * declares it (manifest targets): the host asks fn through
   * target.resolve. The Event types it answers must be the extension's own
   * families.
   */
  target(kind: string, fn: TargetFn): this {
    if (this.#targets.has(kind))
      throw new Error(`sdk: target kind ${kind} is registered twice`);
    this.#targets.set(kind, fn);
    (this.manifest.provides.targets ??= []).push(kind);
    return this;
  }

  /**
   * Registers what the extension does when an execution's container
   * segment ends, revoking what it issued for it, and declares it
   * (manifest segment_end; segment.ended).
   */
  onSegmentEnd(fn: SegmentEndFn): this {
    if (this.#segmentEnd !== undefined)
      throw new Error("sdk: a segment end is registered twice");
    this.#segmentEnd = fn;
    this.manifest.provides.segment_end = true;
    return this;
  }

  /**
   * Registers how the extension takes the words out of what it keeps of
   * ended Work an operator had erased, and declares it (manifest
   * work_erased; work.erased). One that keeps none registers a function that
   * does nothing: the host names each running package that isn't told.
   */
  onWorkErased(fn: WorkErasedFn): this {
    if (this.#workErased !== undefined)
      throw new Error("sdk: a Work erasure is registered twice");
    this.#workErased = fn;
    this.manifest.provides.work_erased = true;
    return this;
  }

  /**
   * Registers how the extension renders Events of its own families for an
   * agent's prompt and declares it (manifest render; event.render). The
   * host bounds each call and falls back to its generic rendering when fn
   * answers undefined, throws or is slow.
   */
  render(fn: RenderFn): this {
    if (this.#render !== undefined)
      throw new Error("sdk: render is registered twice");
    this.#render = fn;
    this.manifest.provides.render = true;
    return this;
  }

  /**
   * Registers what Events of the extension's own families say to a person
   * reading a Work's history and declares it (manifest describe_events;
   * event.describe). It is called when a view is read, so it is quick and
   * writes nothing.
   */
  describe(fn: DescribeFn): this {
    if (this.#describe !== undefined)
      throw new Error("sdk: describe is registered twice");
    this.#describe = fn;
    this.manifest.provides.describe_events = true;
    return this;
  }

  #permit(permission: string): void {
    const permissions = (this.manifest.permissions ??= []);
    if (!permissions.includes(permission)) permissions.push(permission);
  }

  /**
   * Declares a page of the extension's own in the operator's web view
   * (manifest pages): a session of one of its Work kinds, started from a
   * scope with one of its entries, drawn by core from the entry's actions
   * and the session's panels. It needs actions, and the entry type, work
   * kind and route it names declared too, which the host checks.
   */
  page(id: string, spec: PageSpec): this {
    const pages = (this.manifest.provides.pages ??= []);
    if (pages.some((p) => p.id === id))
      throw new Error(`sdk: page ${id} is declared twice`);
    if (pages.length >= 4) throw new Error("sdk: more than 4 pages");
    pages.push(pageDecl(id, spec));
    return this;
  }

  /**
   * Registers a read-only setup probe and declares it (manifest probes):
   * the host lists it as "<extension>.<name>" to setup sessions and runs
   * it through probe.serve, with its declared arguments only.
   */
  probe(name: string, spec: ProbeSpec): this {
    if (this.#probes.has(name))
      throw new Error(`sdk: probe ${name} is registered twice`);
    const h = probeHandler(name, spec);
    this.#probes.set(name, h);
    (this.manifest.provides.probes ??= []).push(h.info);
    return this;
  }

  /**
   * Serves the sign-ins a person makes in their browser for the extension to
   * act with, and declares their kinds (manifest sign_ins). Keep what each
   * gives with Host.keepSecret.
   */
  signIns(spec: SignInSpec): this {
    if (this.#signIns !== undefined)
      throw new Error("sdk: signIns is registered twice");
    this.manifest.provides.sign_ins = signInDecls(spec);
    this.#signIns = spec;
    return this;
  }

  /**
   * Registers a doctor check and declares it. With `config` it reads nothing
   * but `ctx.config`, so `open-conduit config check` runs it too and shows
   * each of a `warn` result's `items` as a warning.
   */
  check(
    name: string,
    fn: CheckFn,
    o: { deep?: boolean; config?: boolean } = {},
  ): this {
    this.#checks.set(name, fn);
    (this.manifest.provides.checks ??= []).push({
      name,
      ...(o.deep ? { deep: true } : {}),
      ...(o.config ? { config: true } : {}),
    });
    return this;
  }

  /** Registers a task the host runs every intervalSeconds (at least one) and declares it. */
  task(name: string, intervalSeconds: number, fn: TaskFn): this {
    this.#tasks.set(name, fn);
    (this.manifest.provides.tasks ??= []).push({
      name,
      interval_seconds: Math.floor(intervalSeconds),
    });
    return this;
  }

  /** Declares event families the extension derives through host.accept or emits (an ingress type's come with it). */
  family(...families: Family[]): this {
    (this.manifest.provides.families ??= []).push(...families);
    return this;
  }

  /**
   * Declares a payload schema the extension writes and reads, named
   * <extension>.<thing> and written as <name>.v<N>: the versions it can
   * read, ascending, the highest being the one it writes. The host refuses
   * an Event (ingress, event.accept or emitted) whose data names any other.
   */
  schema(name: string, ...versions: number[]): this {
    if (
      versions.length === 0 ||
      versions.some(
        (v, i) =>
          !Number.isInteger(v) || v < 1 || (i > 0 && v <= versions[i - 1]!),
      )
    )
      throw new Error(
        `sdk: schema ${name} needs positive, strictly increasing versions`,
      );
    (this.manifest.provides.schemas ??= []).push({
      name,
      versions: [...versions],
    });
    return this;
  }

  /** Upgrades the extension's KV namespaces to kvVersion. It must be idempotent: a crash mid-way retries it. */
  onMigrate(fn: MigrateFn): this {
    this.#migrate = fn;
    return this;
  }

  /** Sets the package's certification.json content (package-certification). */
  certification(file: CertificationFile): this {
    this.#certification = file;
    return this;
  }

  /** Serves the extension on input and output (tests pass a pair of in-memory streams). */
  serve(input: Readable, output: Writable): Server {
    return new Server(this, input, output);
  }

  /**
   * The entry point of a packaged extension: `package-manifest` prints the
   * manifest, `package-certification` the certification file, and anything
   * else serves on stdin and stdout until stdin closes, then exits.
   */
  async main(argv: string[] = process.argv.slice(2)): Promise<void> {
    if (argv.length === 1 && argv[0] === "package-manifest")
      return print(this.manifest);
    if (argv.length === 1 && argv[0] === "package-certification")
      return this.#certification === undefined
        ? undefined
        : print(this.#certification);
    // stdout carries the protocol, so a stray console.log would corrupt it: send those to stderr.
    const stdout = process.stdout;
    const protocolWrite = stdout.write.bind(stdout);
    stdout.write = process.stderr.write.bind(process.stderr);
    const out = new Writable({
      write(chunk, _encoding, done) {
        protocolWrite(chunk, done);
      },
    });
    await this.serve(process.stdin, out).done;
    // An extension never outlives its host, whatever timers it left running.
    process.exit(0);
  }

  /** @internal */
  _served(): {
    operations: Map<string, Op>;
    checks: Map<string, CheckFn>;
    tasks: Map<string, TaskFn>;
    entryTypes: Map<string, EntryType>;
    routes: Map<string, RouteHandler>;
    triggers: Map<string, (inputs: Event[]) => number>;
    secrets: Map<string, SecretSchemeSpec>;
    verifiers: Map<string, VerifierHandler>;
    containers: Map<string, ContainerHandler>;
    resources: Map<string, ResourceHandler>;
    sandboxes: Map<string, SandboxHandler>;
    tunnels: Map<string, TunnelHandler>;
    backups: Map<string, BackupHandler>;
    executors: Map<string, ExecutorHandler>;
    probes: Map<string, ProbeHandler>;
    signIns: SignInSpec | undefined;
    actions: ActionsHandler | undefined;
    annotate: AnnotateFn | undefined;
    exporter: ExporterSpec | undefined;
    metrics: MetricsFn | undefined;
    traces: TracesFn | undefined;
    sink: SinkFn | undefined;
    runEnvironment: RunEnvironmentFn | undefined;
    access: ((config: unknown) => void | Promise<void>) | undefined;
    configCandidate: ConfigCandidateFn | undefined;
    setup: SetupSpec | undefined;
    recurrences: Map<string, RecurrenceFn>;
    targets: Map<string, TargetFn>;
    filter: DependencyFilterFn | undefined;
    gate: OperationGateFn | undefined;
    startGate: StartGateFn | undefined;
    segmentEnd: SegmentEndFn | undefined;
    workErased: WorkErasedFn | undefined;
    render: RenderFn | undefined;
    describe: DescribeFn | undefined;
    migrate: MigrateFn | undefined;
  } {
    return {
      operations: this.#operations,
      checks: this.#checks,
      tasks: this.#tasks,
      entryTypes: this.#entryTypes,
      routes: this.#routes,
      triggers: this.#triggers,
      secrets: this.#secrets,
      verifiers: this.#verifiers,
      containers: this.#containers,
      resources: this.#resources,
      sandboxes: this.#sandboxes,
      tunnels: this.#tunnels,
      backups: this.#backups,
      executors: this.#executors,
      probes: this.#probes,
      signIns: this.#signIns,
      actions: this.#actions,
      annotate: this.#annotate,
      exporter: this.#exporter,
      metrics: this.#metrics,
      traces: this.#traces,
      sink: this.#sink,
      runEnvironment: this.#runEnvironment,
      access: this.#access,
      configCandidate: this.#configCandidate,
      setup: this.#setup,
      recurrences: this.#recurrences,
      targets: this.#targets,
      filter: this.#filter,
      gate: this.#gate,
      startGate: this.#startGate,
      segmentEnd: this.#segmentEnd,
      workErased: this.#workErased,
      render: this.#render,
      describe: this.#describe,
      migrate: this.#migrate,
    };
  }
}

/** protocol.SourceNamespace: the name itself, or it and "/" and more. */
function inNamespace(name: string, ns: string): boolean {
  return (
    ns === name || (ns.startsWith(`${name}/`) && ns.length > name.length + 1)
  );
}

function json(schema: Type<unknown>): Record<string, unknown> {
  // A round trip through JSON gives the schema exactly as the manifest file holds it.
  const plain: unknown = JSON.parse(JSON.stringify(schema));
  return isRecord(plain) ? plain : {};
}

function print(v: unknown): Promise<void> {
  return new Promise((resolve) =>
    process.stdout.write(JSON.stringify(v, null, 2) + "\n", () => resolve()),
  );
}

function notFound(method: string): ProtocolError {
  return new ProtocolError(Code.MethodNotFound, `no such method ${method}`);
}

/**
 * Writes why a handler failed to stderr, which the host keeps as the
 * extension's log, in the form the Go SDK uses (protocol/sdk NewServer): the
 * host hears only "internal". The time is what matches the line to the host's
 * own about the call. Nothing of a secret request is ever logged.
 */
function logUnauthored(method: string, err: unknown): void {
  if (method.startsWith("secret.")) return;
  process.stderr.write(
    `${new Date().toISOString()} open-conduit extension: ${method} failed: ${reasonOf(err)}\n`,
  );
}

/**
 * What err says, on one line, with what caused it, as a wrapped Go error
 * reads: fetch throws only "fetch failed" and keeps the reason in its cause.
 */
function reasonOf(err: unknown): string {
  const said: string[] = [];
  try {
    // Bounded, as a cause may lead back to its error.
    for (let e = err, i = 0; i < 5 && (i === 0 || e !== undefined); i++) {
      said.push(e instanceof Error ? e.message || e.name : String(e));
      e = e instanceof Error ? e.cause : undefined;
    }
  } catch {
    // Anything can be thrown, even what has no text. The call is still answered.
    said.push("a thrown value with no text");
  }
  return said
    .join(": ")
    .replace(/\s*[\r\n]+\s*/g, " ")
    .trim();
}

/**
 * Runs a secret scheme's handler: a SecretRefusal answers its code, and
 * anything else thrown crosses as a fixed internal error, so neither the
 * provider's error text nor a value it carries reaches the host, a log or
 * the operator. A cancelled request still answers as cancelled.
 */
async function secretCall<R>(
  fn: () => Promise<R>,
): Promise<R | { code: string }> {
  try {
    return await fn();
  } catch (err) {
    if (err instanceof SecretRefusal) return { code: err.code };
    throw new ProtocolError(Code.Internal, "secret provider failed");
  }
}

const typed = t.object({ type: t.string() }, { open: true });
const named = t.object({ executor: t.optional(t.string()) }, { open: true });

/** The container config's provider settings, decoded, or undefined when they don't match the schema. */
function containerConfig(
  schema: Type<unknown> | undefined,
  raw: unknown,
): ContainerConfig | undefined {
  const c = isRecord(raw) ? raw : {};
  const provider = c.provider ?? {};
  if (schema !== undefined && !matches(schema, provider)) return undefined;
  return { ...(c as Omit<ContainerConfig, "provider">), provider };
}

function containerState(s: ContainerStatus): ContainerState {
  const { started_at, ...rest } = s;
  const out: ContainerState = { ...rest, ref: containerRef(s.ref) };
  const at =
    started_at instanceof Date
      ? Number.isNaN(started_at.getTime())
        ? ""
        : started_at.toISOString()
      : (started_at ?? "");
  if (at !== "") out.started_at = at;
  return out;
}

function containerRef(r: ContainerRef): ContainerRef {
  return r.labels && Object.keys(r.labels).length > 0
    ? { id: r.id, labels: { ...r.labels } }
    : { id: r.id };
}

function containerCreated(c: ContainerCreated): ContainerCreated {
  const out: ContainerCreated = {
    ref: containerRef(c.ref),
    argv: [...(c.argv ?? [])],
  };
  if (c.daemon) out.daemon = c.daemon;
  if (c.env && c.env.length > 0) out.env = [...c.env];
  if (c.record !== undefined) out.record = c.record;
  if (c.size !== undefined) out.size = { ...c.size };
  if (c.replays === true) out.replays = true;
  return out;
}

function outputBytes(b: Uint8Array | string | undefined): string | undefined {
  if (b === undefined) return undefined;
  const bytes = typeof b === "string" ? new TextEncoder().encode(b) : b;
  return bytes.length === 0 ? undefined : base64(bytes);
}

function siteRun(c: SiteCommand): SiteRun {
  return {
    argv: [...(c.argv ?? [])],
    dir: c.dir ?? "",
    env: [...(c.env ?? [])],
    stdin: bytes(c.stdin),
    timeoutMs: c.timeout_millis ?? 0,
    toolbelt: c.toolbelt ?? "",
    tokenFile: c.token_file ?? "",
  };
}

function siteResult(r: SiteOutcome): SiteResult {
  const out: SiteResult = { exit_code: r.exitCode };
  const stdout = outputBytes(r.stdout);
  const stderr = outputBytes(r.stderr);
  if (stdout !== undefined) out.stdout = stdout;
  if (stderr !== undefined) out.stderr = stderr;
  if (r.truncated) out.truncated = true;
  return out;
}

/** A container provider type's validate and container_provider.* methods, as protocol/sdk serves sdk.Extension.Containers. */
function containerHandler<S extends Type<unknown>>(
  spec: ContainerSpec<S>,
): ContainerHandler {
  const schema = spec.settings;
  // A stored binding passed validate; one whose settings no longer match
  // (a package upgrade changed the schema) runs nothing.
  const config = (raw: unknown): ContainerConfig<Infer<S>> => {
    const c = containerConfig(schema, raw);
    if (c === undefined)
      throw new ProtocolError(
        Code.SandboxUnavailable,
        "the binding's container settings don't match the provider's",
      );
    return c as ContainerConfig<Infer<S>>;
  };
  return {
    validate: async (raw) => {
      const c = isRecord(raw) ? raw : {};
      if (schema !== undefined) {
        const provider = c.provider ?? {};
        if (!matches(schema, provider)) {
          const diagnostics = diagnose(schema, provider).map((d) => ({
            ...d,
            path: `/provider${d.path}`,
          }));
          if (diagnostics.length > 0) throw new ConfigError(diagnostics);
          throw new ProtocolError(Code.Invalid, "invalid container config");
        }
      }
      try {
        await spec.validate?.(config(c));
      } catch (err) {
        if (err instanceof ConfigError) throw err;
        throw new ProtocolError(Code.Invalid, "invalid container config");
      }
    },
    serve: async (method, raw, ctx) => {
      switch (method) {
        case "container_provider.plan": {
          const p = params(ContainerProviderPlanParams, raw);
          const plan = await spec.plan(
            {
              type: p.type,
              owner: p.owner,
              config: config(p.config.data),
              paths: p.paths,
              needs: p.needs,
              launch: p.launch,
              placement: p.placement ?? "",
            },
            ctx,
          );
          const out: ContainerPlan = { image: plan.image, data: plan.data };
          if (plan.summary) out.summary = plan.summary;
          return out;
        }
        case "container_provider.create": {
          const p = params(ContainerProviderCreateParams, raw);
          return containerCreated(
            await spec.create({ plan: p.plan, labels: p.labels ?? {} }, ctx),
          );
        }
        case "container_provider.signal": {
          const p = params(ContainerProviderRefParams, raw);
          await spec.signal(p.ref, p.signal ?? "", ctx);
          return {};
        }
        case "container_provider.stop": {
          const p = params(ContainerProviderRefParams, raw);
          await spec.stop(p.ref, p.grace_millis ?? 0, ctx);
          return {};
        }
        case "container_provider.inspect": {
          const p = params(ContainerProviderRefParams, raw);
          return containerState(await spec.inspect(p.ref, ctx));
        }
        case "container_provider.list": {
          const p = params(ContainerProviderListParams, raw);
          const states = await spec.list(p.owner, ctx);
          return { containers: states.map(containerState) };
        }
        case "container_provider.remove": {
          const p = params(ContainerProviderRefParams, raw);
          await spec.remove(p.ref, ctx);
          return {};
        }
        case "container_provider.forward": {
          if (spec.forward === undefined) break;
          const p = params(ContainerProviderForwardParams, raw);
          const address = await spec.forward(config(p.config.data), ctx);
          return address ? { address } : {};
        }
        case "container_provider.place": {
          if (spec.place === undefined) break;
          const p = params(ContainerProviderPlaceParams, raw);
          const at = await spec.place(
            {
              owner: p.owner,
              config: config(p.config.data),
              prefer: p.prefer ?? "",
            },
            ctx,
          );
          const out: Placement = { id: at.id, daemon: at.daemon };
          if (at.summary) out.summary = at.summary;
          if (at.store) out.store = at.store;
          return out;
        }
        case "container_provider.site_run": {
          if (spec.siteRun === undefined) break;
          const p = params(ContainerProviderSiteRunParams, raw);
          return siteResult(
            await spec.siteRun(p.placement, siteRun(p.command), ctx),
          );
        }
        case "container_provider.store_run": {
          if (spec.storeRun === undefined) break;
          const p = params(ContainerProviderStoreRunParams, raw);
          const c = p.command;
          const r = await spec.storeRun(
            p.placement,
            {
              key: c.key,
              from: siteRun(c.from),
              ...(c.to ? { to: siteRun(c.to) } : {}),
            },
            ctx,
          );
          return {
            from: siteResult(r.from),
            ...(r.to ? { to: siteResult(r.to) } : {}),
          };
        }
        case "container_provider.deliver_forward": {
          if (spec.deliverForward === undefined) break;
          const p = params(ContainerProviderDeliverForwardParams, raw);
          await spec.deliverForward(p.ref, p.material, ctx);
          return {};
        }
        case "container_provider.collect": {
          if (spec.collect === undefined) break;
          const p = params(ContainerProviderRefParams, raw);
          await spec.collect(p.ref, ctx);
          return {};
        }
        case "container_provider.reattach": {
          if (spec.reattach === undefined) break;
          const p = params(ContainerProviderReattachParams, raw);
          return containerCreated(
            await spec.reattach(
              p.ref,
              {
                pin: p.pin,
                paths: p.paths,
                tokenFile: p.token_file ?? "",
                sameHost: p.same_host === true,
              },
              ctx,
            ),
          );
        }
      }
      throw notFound(method);
    },
  };
}

/** Decodes a request's params, refusing malformed ones as jsonrpc.Params does in Go. */
function params<S extends Type<unknown>>(schema: S, raw: unknown): Infer<S> {
  const p = raw ?? {};
  if (!matches(schema, p))
    throw new ProtocolError(Code.Invalid, "malformed params");
  return p;
}

/** One served connection. */
export class Server {
  readonly host: Host;
  readonly #ext: Extension;
  readonly #conn: Conn;
  #ready = false;
  #draining = false;
  #stateDir = "";
  #configDir = "";
  #containerDirs: Record<string, string> = {};
  #executorDirs: Record<string, string> = {};
  #resourceDirs: Record<string, string> = {};
  /** The handles of the attempts this connection started. */
  readonly #runs = new ExecutorRuns(() => randomBytes(8).toString("hex"));
  #containerHost = "";
  #formerHosts: string[] = [];
  /** The container bindings the last configure named. */
  #containerUses: ContainerUse[] = [];
  /** The sources the last configure registered, by name. */
  #sources = new Map<string, Registered>();
  /** The last generation's entries (choice.list). */
  #entries: ConfigEntry[] = [];
  /** Emissions' commits, by commit ID, until the host has had its chance to call them. */
  readonly #commits = new Map<string, (emitted: Emitted) => unknown>();
  /** The backup uploads in progress. */
  readonly #uploads: BackupUploads;

  constructor(ext: Extension, input: Readable, output: Writable) {
    this.#ext = ext;
    this.#conn = new Conn(
      input,
      output,
      (method, raw, signal) => this.#handle(method, raw, signal),
      {
        lane: laneOf,
        onProtocolError: (reason) =>
          process.stderr.write(`open-conduit sdk: ${reason}\n`),
        onUnauthored: logUnauthored,
      },
    );
    this.host = new Host(
      (method, p, signal) => this.#conn.call(method, p, signal),
      () => ({ stateDir: this.#stateDir, configDir: this.#configDir }),
    );
    this.#uploads = new BackupUploads(
      (type) => ext._served().backups.get(type),
      this.host,
    );
    void this.#conn.done.then(() => this.#uploads.close());
  }

  /** Resolves when the connection ends. */
  get done(): Promise<void> {
    return this.#conn.done;
  }

  /** The private state directory the host gave at initialize. */
  get stateDir(): string {
    return this.#stateDir;
  }

  /** The operator's config file's directory the host named at initialize ("" for none), against which a relative path in a config resolves. */
  get configDir(): string {
    return this.#configDir;
  }

  /** Ends the connection. */
  close(): void {
    this.#conn.close();
  }

  async #validate(p: ValidateParams): Promise<unknown> {
    const served = this.#ext._served();
    if (p.kind === "sources") {
      const of = served.entryTypes.get(p.type)?.namespaces;
      if (of === undefined || p.entry?.type !== p.type)
        throw new ProtocolError(Code.Invalid, "no sources for this entry");
      const scope_id = p.entry.scope_id;
      return {
        sources: of(p.entry).map((namespace) => ({ namespace, scope_id })),
      };
    }
    // The host shows the operator a ConfigError's diagnostics; of any
    // other refusal, only that the config is invalid.
    if (p.kind === "extension")
      await served.entryTypes.get(p.type)?.validate(p.config);
    if (p.kind === "access" && p.type === this.#ext.manifest.name)
      await served.access?.(p.config);
    if (p.kind === "route") await served.routes.get(p.type)?.validate(p.config);
    if (p.kind === "verifier")
      await served.verifiers.get(p.type)?.validate(p.config);
    if (p.kind === "container")
      await served.containers.get(p.type)?.validate(p.config);
    if (
      p.kind === "resource" ||
      p.kind === "resource_mode" ||
      p.kind === "resource_sandbox" ||
      p.kind === "resource_site"
    ) {
      const r = served.resources.get(p.type);
      return r === undefined ? {} : r.validate(p);
    }
    if (p.kind === "sandbox")
      return (await served.sandboxes.get(p.type)?.validate(p)) ?? {};
    if (p.kind === "secret_store") {
      const schema = served.secrets.get(p.type)?.storeConfig;
      if (schema !== undefined) await validateConfig(schema, p.config);
    }
    if (p.kind === "tunnel")
      await served.tunnels.get(p.type)?.validate(p.config);
    if (p.kind === "backup_destination")
      await served.backups.get(p.type)?.validate(p.config);
    if (p.kind === "executor")
      await served.executors.get(p.type)?.validate(p.config);
    if (
      p.kind === "executor_mode" ||
      p.kind === "executor_playbook" ||
      p.kind === "executor_probe" ||
      p.kind === "executor_needs" ||
      p.kind === "executor_folder"
    ) {
      const x = served.executors.get(p.type);
      if (x !== undefined) return x.answer(p);
      // As a type without the hook answers: no mode, playbook, probe
      // or needs, and the folder's config unchanged.
      return p.kind === "executor_folder" ? { config: p.config ?? {} } : {};
    }
    return {};
  }

  async #handle(
    method: string,
    raw: unknown,
    signal: AbortSignal,
  ): Promise<unknown> {
    if (method === "initialize")
      return this.#initialize(params(InitializeParams, raw));
    // The host must know the manifest before anything else is served.
    if (!this.#ready) throw new ProtocolError(Code.Invalid, "initialize first");
    if (this.#draining)
      throw new ProtocolError(Code.ShuttingDown, "shutting down");
    const served = this.#ext._served();
    switch (method) {
      case "configure":
        return this.#configure(params(ConfigureParams, raw), signal);
      case "shutdown":
        this.#draining = true;
        // As the Go SDK shuts its Exporter down: what it throws is ignored.
        try {
          await served.exporter?.shutdown?.({ host: this.host, signal });
        } catch {
          // The host is shutting the extension down either way.
        }
        return {};
      case "validate": {
        const p = params(ValidateParams, raw);
        try {
          return await this.#validate(p);
        } catch (err) {
          // Refused only by rules added later: the host says what comes of it.
          if (
            err instanceof ConfigError &&
            err.diagnostics.length > 0 &&
            err.diagnostics.every((d) => d.later === true)
          )
            return { later_refusals: err.diagnostics.map(wireDiagnostic) };
          throw err;
        }
      }
      case "operation.call":
      case "operation.wait":
      case "operation.emit": {
        const p = params(OperationParams, raw);
        const op = served.operations.get(p.operation);
        if (op === undefined)
          throw new ProtocolError(Code.Undeclared, "unknown operation");
        if (method !== `operation.${op.kind === "handler" ? "call" : op.kind}`)
          throw new ProtocolError(Code.Undeclared, "operation kind mismatch");
        const out = await op.run(p.input.data ?? {}, {
          host: this.host,
          authority: p.authority,
          requestId: p.request_id ?? "",
          signal,
        });
        if (op.kind === "handler") return { output: out };
        if (op.kind === "wait") return out;
        const { plan, commit } = out as {
          plan: Record<string, unknown>;
          commit?: (emitted: Emitted) => unknown;
        };
        if (commit === undefined) return plan;
        // Random, as Go's newID: a restarted process must never answer an ID the host holds from before with another emission's commit.
        const id = randomBytes(12).toString("hex");
        this.#commits.set(id, commit);
        // Dropped oldest first, whether the host called them or never did
        // (its transaction failed before acceptance).
        for (const old of this.#commits.keys()) {
          if (this.#commits.size <= 1024) break;
          this.#commits.delete(old);
        }
        return { ...plan, commit_id: id };
      }
      case "emit.commit": {
        const p = params(EmitCommitParams, raw);
        // It stays callable: the host may ask again when its transaction
        // runs again, possibly over a different acceptance.
        const commit = this.#commits.get(p.commit_id);
        if (commit === undefined)
          throw new ProtocolError(Code.NotFound, "unknown commit");
        return commit(p.emitted);
      }
      case "ingress.push": {
        const p = params(IngressPushParams, raw);
        const s = this.#source(p.name);
        if (s.type.push === undefined) throw notFound(method);
        const d = p.delivery;
        return s.type.push(
          s.spec,
          {
            id: d.id,
            receivedAt: d.received_at,
            ...(d.content_type ? { contentType: d.content_type } : {}),
            body: bytes(d.body),
          },
          { host: this.host, signal },
        );
      }
      case "ingress.reconcile": {
        const p = params(IngressReconcileParams, raw);
        const s = this.#source(p.name);
        if (s.type.reconcile === undefined)
          return { scan_id: p.scan.scan_id || "none", complete: false };
        return s.type.reconcile(s.spec, p.scan, { host: this.host, signal });
      }
      case "webhook.handle":
        return this.#webhook(params(WebhookHandleParams, raw), signal);
      case "address.list": {
        const addresses: DeliveryAddress[] = [];
        for (const [source, s] of this.#sources) {
          if (!s.spec.webhook || s.type.addresses === undefined) continue;
          const ctx = { host: this.host, signal };
          for (const a of await s.type.addresses(s.spec, ctx))
            addresses.push({
              source,
              ...(a.name ? { name: a.name } : {}),
              // A secret address goes without its path whatever was given.
              ...(a.secret
                ? { secret: true }
                : { path: a.path ?? `/${source}` }),
              ...(a.senders === undefined ? {} : { senders: a.senders }),
            });
        }
        return { addresses };
      }
      case "address.reveal": {
        const p = params(AddressRevealParams, raw);
        const s = this.#source(p.source);
        if (!s.spec.webhook || s.type.reveal === undefined)
          throw notFound(method);
        const ctx = { host: this.host, signal };
        return { path: await s.type.reveal(s.spec, p.name ?? "", ctx) };
      }
      case "choice.list": {
        const p = params(ChoiceListParams, raw);
        const entry = this.#entries.find(
          (e) =>
            e.scope_id === p.scope_id &&
            e.type === p.type &&
            (e.name ?? "") === p.entry,
        );
        if (entry === undefined)
          throw new ProtocolError(Code.NotFound, "unknown entry");
        const ctx = { host: this.host, signal };
        const type = served.entryTypes.get(p.type);
        const list = await type?.choices(entry, p.field, ctx);
        if (list === undefined) throw notFound(method);
        return list;
      }
      case "route.match": {
        const p = params(RouteMatchParams, raw);
        const route = served.routes.get(p.handler);
        if (route === undefined) throw notFound(method);
        return route.match(p.input, { host: this.host, signal });
      }
      case "route.samples": {
        const p = params(RouteSamplesParams, raw);
        const route = served.routes.get(p.handler);
        if (route === undefined) throw notFound(method);
        return { samples: await route.samples(p, { host: this.host, signal }) };
      }
      case "work_kind.trigger": {
        const p = params(WorkKindTriggerParams, raw);
        const trigger = served.triggers.get(p.kind);
        if (trigger === undefined) throw notFound(method);
        return { index: trigger(p.inputs ?? []) };
      }
      case "recurrence.next": {
        const p = params(RecurrenceNextParams, raw);
        const fn = served.recurrences.get(p.kind);
        if (fn === undefined) throw notFound(method);
        const next = fn({ spec: p.spec ?? null, fired: p.fired, now: p.now });
        return {
          ...(next?.occurrence ? { occurrence: next.occurrence } : {}),
          ...(next?.next ? { next: next.next } : {}),
        };
      }
      case "dependency.filter": {
        const p = params(DependencyFilterParams, raw);
        if (served.filter === undefined) throw notFound(method);
        return { match: served.filter(p.filter, p.event) === true };
      }
      case "operation.gate": {
        const p = params(OperationGateParams, raw);
        if (served.gate === undefined) throw notFound(method);
        const plan = await served.gate(
          {
            operation: p.operation,
            owner: p.owner,
            authority: p.authority,
            input: p.input,
            capability: p.capability ?? "",
            wants: p.wants ?? "",
          },
          { host: this.host, signal },
        );
        if (plan === undefined) return {};
        return {
          wait: {
            wait: plan.wait,
            ...(plan.dependencies?.length
              ? { dependencies: plan.dependencies }
              : {}),
            output: plan.output,
          },
        };
      }
      case "work.admit": {
        const p = params(WorkAdmitParams, raw);
        if (served.startGate === undefined) throw notFound(method);
        const hold = await served.startGate(
          { work: p.work, binding: p.binding, event: p.event },
          { host: this.host, signal },
        );
        if (hold === undefined) return {};
        return { hold: hold.reason ? { reason: hold.reason } : {} };
      }
      case "target.resolve": {
        const p = params(TargetResolveParams, raw);
        const fn = served.targets.get(p.kind);
        if (fn === undefined) throw notFound(method);
        const found = await fn(
          { scopeId: p.scope_id, name: p.name },
          { host: this.host, signal },
        );
        if (found === undefined)
          return { key: { source: "", external_id: "" }, ok: false };
        return {
          key: found.key,
          ...(found.types.length > 0 ? { types: [...found.types] } : {}),
          ok: true,
        };
      }
      case "segment.ended": {
        const p = params(SegmentEndedParams, raw);
        if (served.segmentEnd === undefined) throw notFound(method);
        await served.segmentEnd(p.execution_id, { host: this.host, signal });
        return {};
      }
      case "work.erased": {
        const p = params(WorkErasedParams, raw);
        if (served.workErased === undefined) throw notFound(method);
        const out = await served.workErased(
          {
            workId: p.work_id,
            scopeId: p.scope_id,
            keys: p.keys ?? [],
            executionIds: p.execution_ids ?? [],
          },
          { host: this.host, signal },
        );
        return out ? { events_on: out.eventsOn } : {};
      }
      case "event.render": {
        const p = params(EventRenderParams, raw);
        if (served.render === undefined) throw notFound(method);
        const text = await served.render(p.event, { host: this.host, signal });
        return text === undefined ? { ok: false } : { text, ok: true };
      }
      case "event.describe": {
        const p = params(EventDescribeParams, raw);
        if (served.describe === undefined) throw notFound(method);
        const descriptions = [];
        for (const event of p.events ?? []) {
          const d = await served.describe(event, p.work, {
            host: this.host,
            signal,
          });
          if (d !== undefined) descriptions.push({ event_id: event.id, ...d });
        }
        return { descriptions };
      }
      case "task.run": {
        const fn = served.tasks.get(params(TaskRunParams, raw).task);
        if (fn === undefined) throw notFound(method);
        return (await fn({ host: this.host, signal })) ?? {};
      }
      case "secret.serve": {
        const p = params(SecretServeParams, raw);
        const spec = served.secrets.get(p.scheme);
        if (spec === undefined) throw notFound(method);
        const ctx = { host: this.host, signal };
        return secretCall<SecretServeResult>(async () => {
          const value = await spec.serve(
            { scheme: p.scheme, reference: p.reference },
            ctx,
          );
          // An empty value is no value: the host refuses it as empty.
          return typeof value === "string" && value !== ""
            ? { value }
            : { code: "empty" };
        });
      }
      case "secret.store": {
        const p = params(SecretStoreParams, raw);
        const store = served.secrets.get(p.scheme)?.store;
        if (store === undefined) throw notFound(method);
        const ctx = { host: this.host, signal };
        return secretCall<SecretStoreResult>(async () => {
          const reference = await store(
            {
              scheme: p.scheme,
              name: p.name,
              value: p.value,
              config: p.config ?? undefined,
              owner: p.owner,
            },
            ctx,
          );
          return typeof reference === "string" && reference !== ""
            ? { reference }
            : { code: "no_reference" };
        });
      }
      case "secret.delete": {
        const p = params(SecretDeleteParams, raw);
        const del = served.secrets.get(p.scheme)?.delete;
        if (del === undefined) throw notFound(method);
        const ctx = { host: this.host, signal };
        return secretCall<SecretDeleteResult>(async () => {
          await del(
            { scheme: p.scheme, reference: p.reference, owner: p.owner },
            ctx,
          );
          return {};
        });
      }
      case "backup_destination.write":
        return this.#uploads.write(params(BackupWriteParams, raw));
      case "backup_destination.abort":
        return this.#uploads.abort(params(BackupAbortParams, raw));
      case "backup_destination.list":
        return this.#uploads.list(params(BackupListParams, raw), {
          host: this.host,
          signal,
        });
      case "backup_destination.files":
        return this.#uploads.files(params(BackupFilesParams, raw), {
          host: this.host,
          signal,
        });
      case "backup_destination.read":
        return this.#uploads.read(params(BackupReadParams, raw), {
          host: this.host,
          signal,
        });
      case "backup_destination.stored":
        return this.#uploads.stored(params(BackupStoredParams, raw), {
          host: this.host,
          signal,
        });
      case "backup_destination.delete":
        return this.#uploads.delete(params(BackupDeleteParams, raw), {
          host: this.host,
          signal,
        });
      case "credential.verify": {
        const p = params(CredentialVerifyParams, raw);
        const v = served.verifiers.get(p.type);
        if (v === undefined) throw notFound(method);
        return v.verify(p, { host: this.host, signal });
      }
      case "container_provider.plan":
      case "container_provider.create":
      case "container_provider.signal":
      case "container_provider.stop":
      case "container_provider.inspect":
      case "container_provider.list":
      case "container_provider.remove":
      case "container_provider.forward":
      case "container_provider.place":
      case "container_provider.site_run":
      case "container_provider.store_run":
      case "container_provider.collect":
      case "container_provider.deliver_forward":
      case "container_provider.reattach": {
        const type = params(typed, raw).type;
        const c = served.containers.get(type);
        if (c === undefined) throw notFound(method);
        return c.serve(method, raw, {
          host: this.host,
          signal,
          dir: this.#containerDirs[type] ?? "",
          hostLabel: this.#containerHost,
          formerHosts: [...this.#formerHosts],
          uses: this.#containerUses.filter((u) => u.provider === type),
        });
      }
      case "provider.acquire":
      case "provider.lookup":
      case "provider.refresh":
      case "provider.read":
      case "provider.make":
      case "provider.reach":
      case "provider.remove":
      case "provider.reconcile":
      case "provider.sweep":
      case "provider.unsaved": {
        const type = params(typed, raw).type;
        const r = served.resources.get(type);
        if (r === undefined) throw notFound(method);
        const ctx = { host: this.host, signal };
        return r.serve(method, raw, {
          ...ctx,
          dir: this.#resourceDirs[type] ?? "",
          stateDir: this.#stateDir,
          site: (id: string) => site(ctx, type, id),
        });
      }
      case "sandbox_provider.plan":
      case "sandbox_provider.adopt": {
        const type = params(typed, raw).type;
        const sb = served.sandboxes.get(type);
        if (sb === undefined) throw notFound(method);
        return sb.serve(method, raw, {
          host: this.host,
          signal,
          stateDir: this.#stateDir,
        });
      }
      case "tunnel.run": {
        const type = params(typed, raw).type;
        const tn = served.tunnels.get(type);
        if (tn === undefined) throw notFound(method);
        return tn.run(raw, { host: this.host, signal });
      }
      case "executor.run":
      case "executor.recover":
      case "executor.resume":
      case "executor.wait":
      case "executor.sweep":
      case "executor.interrupt":
      case "executor.inject":
      case "executor.stop":
      case "executor.forget":
      case "executor.attach":
      case "executor.live":
      case "executor.taken_in":
      case "executor.continuity":
      case "executor.clear_continuity":
      case "executor.container_attach":
      case "executor.account":
      case "executor.interactive_launch": {
        const name = params(named, raw).executor ?? "";
        const x = served.executors.get(name);
        if (x === undefined) throw notFound(method);
        return x.serve(
          method,
          raw,
          {
            host: this.host,
            signal,
            stateDir: this.#executorDirs[name] || this.#stateDir,
          },
          this.#runs,
        );
      }
      case "work.actions": {
        const list = served.actions?.list;
        if (list === undefined) throw notFound(method);
        return list(params(WorkActionsParams, raw).target, {
          host: this.host,
          signal,
        });
      }
      case "work.act": {
        const act = served.actions?.act;
        if (act === undefined) throw notFound(method);
        return act(params(WorkActParams, raw), { host: this.host, signal });
      }
      case "work.requests": {
        const requests = served.actions?.requests;
        if (requests === undefined) throw notFound(method);
        return requests(params(WorkRequestsParams, raw).target, {
          host: this.host,
          signal,
        });
      }
      case "view.render": {
        const panels = served.actions?.panels;
        if (panels === undefined) throw notFound(method);
        return panels(params(ViewRenderParams, raw).target, {
          host: this.host,
          signal,
        });
      }
      case "telemetry.export": {
        const p = params(TelemetryExportParams, raw);
        const exporter = served.exporter;
        if (exporter === undefined) throw notFound(method);
        await exporter.export(p.records ?? [], { host: this.host, signal });
        return {};
      }
      case "telemetry.metrics": {
        const p = params(TelemetryMetricsParams, raw);
        const metrics = served.metrics;
        if (metrics === undefined) throw notFound(method);
        await metrics(p.metrics ?? [], { host: this.host, signal });
        return {};
      }
      case "telemetry.traces": {
        const p = params(TelemetryTracesParams, raw);
        const traces = served.traces;
        if (traces === undefined) throw notFound(method);
        await traces(p.spans ?? [], { host: this.host, signal });
        return {};
      }
      case "telemetry.sink": {
        const p = params(TelemetryEvent, raw);
        const sink = served.sink;
        if (sink === undefined) throw notFound(method);
        await sink(p, { host: this.host, signal });
        return {};
      }
      case "run.environment": {
        const p = params(RunEnvironmentParams, raw);
        const fn = served.runEnvironment;
        if (fn === undefined) throw notFound(method);
        const layer = await fn(
          {
            owner: p.owner,
            connection: p.connection ?? "",
            binding: p.binding ?? "",
            ...(p.resource !== undefined ? { resource: p.resource } : {}),
            operations: [...(p.operations ?? [])],
            ...(p.access !== undefined ? { access: p.access } : {}),
            filesDir: p.files_dir ?? "",
          },
          { host: this.host, signal },
        );
        const out: RunEnvironmentResult = {};
        if (layer.env !== undefined && Object.keys(layer.env).length > 0)
          out.env = { ...layer.env };
        if (layer.files !== undefined && Object.keys(layer.files).length > 0)
          out.files = { ...layer.files };
        return out;
      }
      case "work.annotate": {
        const annotate = served.annotate;
        if (annotate === undefined) throw notFound(method);
        const lines = await annotate(params(WorkAnnotateParams, raw).work, {
          host: this.host,
          signal,
        });
        return lines.length > 0
          ? {
              annotations: lines.map((a) => ({ name: a.name, value: a.value })),
            }
          : {};
      }
      case "config.candidate": {
        const p = params(ConfigCandidateParams, raw);
        const fn = served.configCandidate;
        if (fn === undefined) throw notFound(method);
        const c = await fn(p.work, { host: this.host, signal });
        if (
          !this.#ext.manifest.provides.candidate_edits &&
          c?.changes?.some((x) => x.edits !== undefined && x.edits.length > 0)
        )
          throw new ProtocolError(
            Code.Internal,
            "a change holds several edits, but configCandidate was registered without edits",
          );
        return candidateResult(c);
      }
      case "setup.run": {
        const p = params(SetupRunParams, raw);
        const setup = served.setup;
        if (setup === undefined || setup.type !== p.type)
          throw notFound(method);
        const ctx = { host: this.host, signal };
        try {
          return setupResult(
            await setup.run(
              [...(p.args ?? [])],
              setupHost(this.host, p, signal),
              ctx,
            ),
          );
        } catch (err) {
          // A question the host couldn't ask crosses with the flow's text,
          // as the Go SDK's ErrSetupNoInput does.
          if (err instanceof SetupNoInput)
            throw new ProtocolError(Code.Unsupported, err.message);
          throw err;
        }
      }
      case "probe.serve": {
        const p = params(ProbeRunParams, raw);
        const probe = served.probes.get(p.name);
        if (probe === undefined) throw notFound(method);
        return probe.serve(p, { host: this.host, signal });
      }
      case "signin.start": {
        const p = params(SignInStartParams, raw);
        if (served.signIns === undefined) throw notFound(method);
        return signInPage(
          await served.signIns.start(
            {
              kind: p.kind,
              name: p.name,
              args: p.args ?? {},
              secrets: p.secrets ?? {},
              redirect: p.redirect,
              caller: p.caller,
            },
            { host: this.host, signal },
          ),
        );
      }
      case "signin.complete": {
        const p = params(SignInCompleteParams, raw);
        if (served.signIns === undefined) throw notFound(method);
        return served.signIns.complete(p.name, p.query, {
          host: this.host,
          signal,
        });
      }
      case "signin.list":
        if (served.signIns === undefined) throw notFound(method);
        return {
          sign_ins: await served.signIns.list({ host: this.host, signal }),
        };
      case "signin.forget": {
        const p = params(SignInForgetParams, raw);
        if (served.signIns === undefined) throw notFound(method);
        await served.signIns.forget(p.name, { host: this.host, signal });
        return {};
      }
      case "check.run": {
        const p = params(CheckRunParams, raw);
        const fn = served.checks.get(p.check);
        if (fn === undefined) throw notFound(method);
        try {
          const out = await fn({
            host: this.host,
            deep: p.deep === true,
            config: p.config,
            signal,
          });
          return typeof out === "string" ? result(true, out) : out;
        } catch (err) {
          return result(
            false,
            err instanceof Error ? err.message : String(err),
          );
        }
      }
    }
    throw notFound(method);
  }

  #initialize(p: InitializeParams): unknown {
    const offered = p.protocol_versions ?? [];
    const common = offered.filter((v) =>
      this.#ext.manifest.protocol.includes(v),
    );
    if (common.length === 0)
      throw new ProtocolError(
        Code.UnsupportedVersion,
        "no common protocol version",
      );
    this.#ready = true;
    this.#stateDir = p.state_dir;
    this.#configDir = p.config_dir ?? "";
    this.#containerDirs = { ...(p.container_dirs ?? {}) };
    this.#executorDirs = { ...(p.executor_dirs ?? {}) };
    this.#resourceDirs = { ...(p.resource_dirs ?? {}) };
    this.#containerHost = p.container_host ?? "";
    this.#formerHosts = [...(p.container_former_hosts ?? [])];
    return {
      protocol_version: Math.max(...common),
      manifest: this.#ext.manifest,
    };
  }

  async #configure(p: ConfigureParams, signal: AbortSignal): Promise<unknown> {
    const { entryTypes, migrate } = this.#ext._served();
    const ctx = { host: this.host, signal };
    if (p.kv.stored < p.kv.declared) {
      // From layout 0 there is nothing stored to migrate, so no migration is needed.
      if (migrate === undefined && p.kv.stored !== 0)
        throw new ProtocolError(Code.Unsupported, "no KV migration");
      await migrate?.(p.kv.stored, p.kv.declared, ctx);
    }
    const sources = new Map<string, Registered>();
    const decls: SourceDecl[] = [];
    const paths: string[] = [];
    for (const entryType of entryTypes.values())
      for (const r of await entryType.configure(p.entries ?? [], ctx)) {
        const { decl, ...registered } = r as Registered & { decl: SourceDecl };
        if (sources.has(decl.name))
          throw new ProtocolError(
            Code.Invalid,
            `source ${decl.name} is registered twice`,
          );
        sources.set(decl.name, registered);
        decls.push(decl);
        if (registered.spec.webhook) paths.push(`/${decl.name}`);
      }
    // Replaced only once the whole generation is read, so a refused one keeps the last.
    this.#sources = sources;
    this.#entries = [...(p.entries ?? [])];
    this.#containerUses = [...(p.containers ?? [])];
    const out: ConfigureResult = {
      kv_version: this.#ext.manifest.kv_version ?? 0,
    };
    if (decls.length > 0) out.sources = decls;
    if (paths.length > 0) out.webhook_paths = paths;
    return out;
  }

  #source(name: string): Registered {
    const s = this.#sources.get(name);
    if (s === undefined)
      throw new ProtocolError(Code.NotFound, "unknown source");
    return s;
  }

  async #webhook(
    p: WebhookHandleParams,
    signal: AbortSignal,
  ): Promise<WebhookHandleResult> {
    // The source whose path is the request's, or the deepest one above it.
    let found: Registered | undefined;
    for (const [name, s] of this.#sources) {
      const path = `/${name}`;
      if (
        s.spec.webhook &&
        s.type.webhook !== undefined &&
        (p.path === path || p.path.startsWith(`${path}/`)) &&
        (found === undefined || name.length > found.spec.name.length)
      )
        found = s;
    }
    if (found === undefined) return { status: 404 };
    const source = found;
    const headers = new Headers();
    for (const [k, vs] of Object.entries(p.header ?? {}))
      for (const v of vs) headers.append(k, v);
    const request: WebhookRequest = {
      path: p.path,
      method: p.method,
      query: p.query ?? "",
      headers,
      body: bytes(p.body),
      receivedAt: p.received_at,
      forwardId: p.forward_id ?? "",
    };
    try {
      const r = await source.type.webhook!(source.spec, request, {
        host: this.host,
        signal,
        deliver: (d) =>
          this.host.deliver(
            source.spec.name,
            { ...d, receivedAt: d.receivedAt ?? p.received_at },
            signal,
          ),
      });
      const out: WebhookHandleResult = { status: r.status ?? 200 };
      if (r.headers !== undefined)
        out.header = Object.fromEntries(
          Object.entries(r.headers).map(([k, v]) => [
            k,
            Array.isArray(v) ? v : [v],
          ]),
        );
      if (r.body !== undefined) out.body = base64(toBytes(r.body));
      return out;
    } catch (err) {
      // The sender retries a 5xx; nothing is accepted until deliver answers.
      process.stderr.write(
        `open-conduit sdk: webhook ${p.path}: ${err instanceof Error ? err.message : String(err)}\n`,
      );
      return { status: 500 };
    }
  }
}

function bytes(b64: string | undefined): Uint8Array {
  return b64 === undefined
    ? new Uint8Array()
    : new Uint8Array(Buffer.from(b64, "base64"));
}

function result(ok: boolean, detail: string): CheckRunResult {
  return detail === "" ? { ok } : { ok, detail };
}
